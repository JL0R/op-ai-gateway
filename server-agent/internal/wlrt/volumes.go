// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package wlrt

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"op-ai-server-agent/internal/areaclient"
	"op-ai-server-agent/internal/areasync"
	"op-ai-server-agent/internal/fsx"
	"os"
	"path"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"
)

// Persistent volumes of workload containers (feature workload_volumes, spec
// §6.6). A container definition may declare volumes; each is an exclusive
// file area of its instance (the definition, or one per-user instance of
// it). A single-instance definition carries its volumes in the workload
// document (ContainerSpec.Volumes), a per-user instance gets them in
// X-OP-Instance-Areas as entries of kind "volume". Both become InstanceAreas
// of kind AreaKindVolume and are opened with the instance's other areas.
//
// One volume is two trees below <AreasDir>/<instance id>/<area id>/:
//
//   - vol/ is what the container sees: it is bind-mounted at the volume's
//     mount path and nothing but the container writes it while it runs;
//   - work/ is the working copy's tree (internal/areasync) and doubles as
//     the staging copy: every push reads it, never vol/.
//
// The start acquires the volume's lease (holder <server id>/<owner id>,
// stable across an agent restart), restores work/ from the latest checkpoint
// plus the journal (an ordinary pull; whatever an earlier run left in vol/
// is staged first, so nothing it wrote is lost), copies it into vol/, gives
// vol/ the image's numeric user (if any) and mounts it. The lease is renewed
// every 10 s; a lease that lapses (renewals failing for its 30 s TTL) or that
// someone else takes is never taken back: the container is stopped with
// reason volume_lease_lost.
//
// Every SyncIntervalSeconds the volume takes a snapshot: the pre_snapshot
// command runs in the container (a non-zero exit is logged and the snapshot
// goes on), the container is paused (unless the volume opts out), the files
// changed since the last snapshot are copied from vol/ into work/ (a reflink
// where the file system can), the container is unpaused, and only then is
// work/ pushed and the pushed head marked as an auto snapshot, state paused
// (torn when the volume does not pause or the pause failed). The mark goes in
// before the next interval's push starts; a mark that fails is logged and
// put at the next interval, it never holds the container up. A stop stops the
// container first, then stages, pushes, marks the head clean, releases the
// lease and only then removes the container.

// AreaKindVolume is the kind of a workload volume in X-OP-Instance-Areas.
const AreaKindVolume = "volume"

// Reasons of a container whose volume could not be provided.
const (
	// ReasonVolumeLeased: another holder (the instance on another server,
	// another run) holds a volume's lease; the start is refused.
	ReasonVolumeLeased = "volume_leased"
	// ReasonVolumeUnavailable: a volume could not be opened or restored (its
	// storage server unreachable, its area unknown), or the gateway sent no
	// usable entry for it.
	ReasonVolumeUnavailable = "volume_unavailable"
	// ReasonVolumeLeaseLost: a running container's volume lease lapsed or
	// was taken; the container is stopped.
	ReasonVolumeLeaseLost = "volume_lease_lost"
	// ReasonVolumesUnsupported: the definition declares volumes but this
	// agent keeps no area working copies (no workload_areas_dir, Windows).
	ReasonVolumesUnsupported = "volumes_unsupported"
)

// Volume bounds (the gateway refuses more).
const (
	maxVolumes             = 16
	maxPreSnapshotArgs     = 64
	maxPreSnapshotBytes    = 16 << 10
	defaultVolumeInterval  = 60
	volumeWriterNamePrefix = "volume "
)

var (
	// volumeIntervalUnit is one second of a volume's sync interval (tests
	// shrink it).
	volumeIntervalUnit = time.Second
	// volumePreSnapshotTimeout bounds a volume's pre_snapshot command.
	volumePreSnapshotTimeout = 10 * time.Minute
	// volumeUnpauseTries and volumeUnpauseWait: a failed unpause is retried
	// before the container is left paused (and logged).
	volumeUnpauseTries = 5
	volumeUnpauseWait  = 500 * time.Millisecond
)

var volumeNameRe = regexp.MustCompile(`^[a-z0-9][a-z0-9_-]{0,62}$`)

// VolumeSpec is one volume of a single-instance container in the workload
// document (portal.AgentWorkloadVolumeDTO, same JSON names): its settings,
// and the area behind it with the data key (DEK, base64) and the bearer
// (Secret) in plaintext -- the cached document seals both (cache_seal.go),
// and the String forms of the spec redact them. A per_user definition's
// volumes carry the settings only; its instances get their areas in
// X-OP-Instance-Areas.
type VolumeSpec struct {
	Name                string       `json:"name"`
	MountPath           string       `json:"mount_path"`
	Pause               bool         `json:"pause"`
	PreSnapshot         []string     `json:"pre_snapshot"`
	SyncIntervalSeconds int          `json:"sync_interval_seconds"`
	AreaID              string       `json:"area_id,omitempty"`
	DEK                 string       `json:"dek,omitempty"`
	Secret              string       `json:"secret,omitempty"`
	Targets             []AreaTarget `json:"targets,omitempty"`
	RelayURL            string       `json:"relay_url,omitempty"`
	LeaseHolder         string       `json:"lease_holder,omitempty"`
}

// area is v as an instance area of kind volume.
func (v VolumeSpec) area() InstanceArea {
	return InstanceArea{
		AreaID: v.AreaID, Access: areaAccessRW, DEK: v.DEK, Targets: v.Targets, RelayURL: v.RelayURL, Secret: v.Secret,
		Mode: areasync.ModeInterval, IntervalSeconds: v.SyncIntervalSeconds, Writer: volumeWriterNamePrefix + v.Name,
		Kind: AreaKindVolume, MountPath: v.MountPath, LeaseHolder: v.LeaseHolder,
		VolumeName: v.Name, Pause: v.Pause, PreSnapshot: v.PreSnapshot,
	}
}

// documentVolumeAreas are the areas of a single-instance container's
// volumes.
func documentVolumeAreas(s ContainerSpec) []InstanceArea {
	out := make([]InstanceArea, 0, len(s.Volumes))
	for _, v := range s.Volumes {
		out = append(out, v.area())
	}
	return out
}

// volumesCovered reports whether areas carry a volume entry for every volume
// the definition declares (a per-user instance must never start with a
// declared volume missing: what the container writes there would be lost
// with it).
func volumesCovered(declared []VolumeSpec, areas []InstanceArea) bool {
	have := map[string]bool{}
	for _, a := range areas {
		if a.Kind == AreaKindVolume {
			have[a.VolumeName] = true
		}
	}
	for _, v := range declared {
		if !have[v.Name] {
			return false
		}
	}
	return true
}

// validVolumeMount: where a volume may be mounted in the container: a valid
// absolute path that is not "/" and not in the kernel's file systems.
func validVolumeMount(p string) bool {
	if !validAreaRoot(p) {
		return false
	}
	for _, reserved := range []string{"/proc", "/sys", "/dev"} {
		if p == reserved || strings.HasPrefix(p, reserved+"/") {
			return false
		}
	}
	return true
}

// validPreSnapshot bounds a pre_snapshot command: at most
// maxPreSnapshotArgs arguments, maxPreSnapshotBytes together, no control
// characters but tab and newline.
func validPreSnapshot(cmd []string) bool {
	if len(cmd) > maxPreSnapshotArgs {
		return false
	}
	total := 0
	for _, a := range cmd {
		total += len(a)
		if !ValidInstanceEnvValue(a) || strings.ContainsRune(a, '\r') {
			return false
		}
	}
	return total <= maxPreSnapshotBytes && (len(cmd) == 0 || cmd[0] != "")
}

// validVolumeArea checks what is particular to a volume entry.
func validVolumeArea(a InstanceArea) bool {
	return a.Root == "" && validVolumeMount(a.MountPath) && a.Access == areaAccessRW && validLeaseHolder(a.LeaseHolder) &&
		volumeNameRe.MatchString(a.VolumeName) && a.Mode == areasync.ModeInterval && validPreSnapshot(a.PreSnapshot)
}

func validLeaseHolder(h string) bool {
	return h != "" && len(h) <= maxLeaseHolder && printableASCII(h)
}

// volumeCopy is the volume side of one working copy: the mounted tree, the
// staging tree (the copy's work/), its settings and its snapshot loop.
type volumeCopy struct {
	name     string
	vol      string // <dir>/vol, mounted in the container
	work     string // <dir>/work, the copy's tree and the staging copy
	pause    bool
	pre      []string
	interval time.Duration

	// markDue: the last mark could not be put; the next interval puts one
	// even without a push. Only the loop and close (after the loop stopped)
	// touch it.
	markDue bool

	// The loop: stop asks it to end, done closes once it ended. started
	// and stopped (guarded by mu) make a stop before the start final and
	// let stopLoop wait only for a loop that runs.
	mu      sync.Mutex
	started bool
	stopped bool
	stop    chan struct{}
	done    chan struct{}
}

func newVolumeCopy(dir string, a InstanceArea) *volumeCopy {
	secs := a.IntervalSeconds
	if secs <= 0 {
		secs = defaultVolumeInterval
	}
	return &volumeCopy{
		name: a.VolumeName, vol: dir + string(os.PathSeparator) + "vol", work: dir + string(os.PathSeparator) + "work",
		pause: a.Pause, pre: append([]string(nil), a.PreSnapshot...), interval: time.Duration(secs) * volumeIntervalUnit,
		stop: make(chan struct{}), done: make(chan struct{}),
	}
}

// startLoop reports whether the loop may start (false once stopped) and
// records that it runs.
func (v *volumeCopy) startLoop() bool {
	v.mu.Lock()
	defer v.mu.Unlock()
	if v.stopped {
		return false
	}
	v.started = true
	return true
}

// stopLoop ends the snapshot loop and waits for a cycle in flight (it
// unpauses before it returns). Safe to call more than once, and before the
// loop ever ran (it then never will).
func (v *volumeCopy) stopLoop() {
	v.mu.Lock()
	if !v.stopped {
		v.stopped = true
		close(v.stop)
	}
	started := v.started
	v.mu.Unlock()
	if started {
		<-v.done
	}
}

// stage copies what changed in vol/ since the last stage into work/ (and
// removes from work/ what vol/ no longer has).
func (v *volumeCopy) stage() error { return mirrorTree(v.vol, v.work, nil) }

// hasVolumes reports whether the set has a volume.
func (ia *instanceAreas) hasVolumes() bool {
	for _, v := range ia.vols {
		if v != nil {
			return true
		}
	}
	return false
}

// vol is copy i's volume side, nil for an area that is no volume.
func (ia *instanceAreas) vol(i int) *volumeCopy {
	if i < len(ia.vols) {
		return ia.vols[i]
	}
	return nil
}

// stopVolumeLoops ends every volume's snapshot loop: nothing pauses the
// container or pushes a volume afterwards but the final close.
func (ia *instanceAreas) stopVolumeLoops() {
	for _, v := range ia.vols {
		if v != nil {
			v.stopLoop()
		}
	}
}

// markVolumeLeaseLost records that a volume's lease was lost; true for the
// first loss.
func (ia *instanceAreas) markVolumeLeaseLost() bool { return ia.volumeLost.CompareAndSwap(false, true) }

// volumeLeaseLost reports whether a volume's lease was lost.
func (ia *instanceAreas) volumeLeaseLost() bool { return ia.volumeLost.Load() }

// ownVolumes gives every volume tree the container's numeric user (user is
// the configured "uid" or "uid:gid"; a name or no user leaves the trees as
// they are -- the agent's own, usually root -- for an entrypoint that starts
// as root and chowns its data itself).
func (ia *instanceAreas) ownVolumes(user string) {
	o := numericOwner(user)
	if o == nil {
		return
	}
	for _, v := range ia.vols {
		if v != nil {
			chownTree(v.vol, o)
		}
	}
}

// numericOwner parses a numeric "uid" or "uid:gid" (a missing gid keeps the
// group: -1); nil for anything else.
func numericOwner(user string) *areasync.Owner {
	u, g, hasGroup := strings.Cut(user, ":")
	uid, err := strconv.Atoi(u)
	if err != nil || uid < 0 {
		return nil
	}
	gid := -1
	if hasGroup {
		if gid, err = strconv.Atoi(g); err != nil || gid < 0 {
			return nil
		}
	}
	return &areasync.Owner{UID: uid, GID: gid}
}

// openVolumeTree prepares a volume's trees before its copy pulls: vol/
// exists, and whatever an earlier run left in it is staged into work/ first,
// so the pull keeps it as local changes (pushed later; a path the area
// changed meanwhile keeps a conflict copy). No container runs on vol/ now:
// the start pipeline swept the instance's containers before.
func openVolumeTree(v *volumeCopy) error {
	if err := os.Mkdir(v.vol, 0o755); err != nil && !errors.Is(err, fs.ErrExist) {
		return err
	}
	if fi, err := os.Lstat(v.vol); err != nil || !fi.IsDir() {
		return errors.New("wlrt: the volume tree is not a directory")
	}
	entries, err := os.ReadDir(v.vol)
	if err != nil {
		return err
	}
	if len(entries) == 0 {
		return nil
	}
	return v.stage()
}

// runVolume is the snapshot loop of copy i: one cycle every interval while
// the container runs, until stopLoop or the agent stops. The caller holds a
// count of r.wg.
func (r *Runtime) runVolume(ia *instanceAreas, i int) {
	v := ia.vol(i)
	if !v.startLoop() {
		return
	}
	defer close(v.done)
	ctx, cancel := context.WithCancel(r.ctx)
	defer cancel()
	go func() {
		select {
		case <-v.stop:
			cancel()
		case <-ctx.Done():
		}
	}()
	for {
		t := time.NewTimer(v.interval)
		select {
		case <-ctx.Done():
			t.Stop()
			return
		case <-t.C:
		}
		r.volumeSnapshot(ctx, ia, i)
	}
}

// volumeSnapshot is one interval snapshot of copy i (see the file comment).
// ctx ends when the loop is stopped: the push is cut short then (the final
// push takes over), but a paused container is always unpaused.
func (r *Runtime) volumeSnapshot(ctx context.Context, ia *instanceAreas, i int) {
	v, cp, id := ia.vol(i), ia.copies[i], ia.container()
	if id == "" || ia.isStopped() || ia.volumeLeaseLost() {
		return
	}
	d := r.o.Docker
	if len(v.pre) > 0 {
		pctx, cancel := context.WithTimeout(ctx, volumePreSnapshotTimeout)
		code, err := d.Exec(pctx, id, v.pre)
		cancel()
		switch {
		case ctx.Err() != nil:
			return
		case err != nil:
			slog.Warn("workload: a volume's pre_snapshot command could not run; the snapshot goes on", "instance", ia.iid, "volume", v.name, "code", "volume.pre_snapshot_failed")
		case code != 0:
			slog.Warn("workload: a volume's pre_snapshot command failed; the snapshot goes on", "instance", ia.iid, "volume", v.name, "exit_code", code, "code", "volume.pre_snapshot_failed")
		}
	}
	paused := false
	if v.pause {
		if err := d.Pause(ctx, id); err != nil {
			if ctx.Err() != nil {
				return
			}
			slog.Warn("workload: a volume's container could not be paused; its snapshot may be torn", "instance", ia.iid, "volume", v.name, "code", "volume.pause_failed")
		} else {
			paused = true
		}
	}
	err := v.stage()
	if paused {
		r.unpauseVolume(id, ia.iid)
	}
	if err != nil {
		slog.Warn("workload: a volume's changed files could not be staged", "instance", ia.iid, "volume", v.name, "code", areasync.CodeLocalIO+": "+fsx.PathFree(err))
		return
	}
	res, err := cp.Push(ctx)
	if err != nil {
		if ctx.Err() == nil {
			slog.Warn("workload: a volume's interval push failed", "instance", ia.iid, "volume", v.name, "code", areaErrorCode(err, cp))
		}
		return
	}
	if res.Pushed == 0 && !v.markDue {
		return
	}
	state := areaclient.SnapshotTorn
	if paused {
		state = areaclient.SnapshotPaused
	}
	if _, err := cp.Mark(ctx, areaclient.SnapshotAuto, state); err != nil {
		v.markDue = true
		if ctx.Err() == nil {
			slog.Warn("workload: a volume's snapshot mark failed; it is put at the next interval", "instance", ia.iid, "volume", v.name, "code", areaErrorCode(err, cp))
		}
		return
	}
	v.markDue = false
}

// unpauseVolume thaws container id after a staging copy, whatever ended the
// cycle, retrying a failed unpause a few times.
func (r *Runtime) unpauseVolume(id, iid string) {
	for try := range volumeUnpauseTries {
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		err := r.o.Docker.Unpause(ctx, id)
		cancel()
		if err == nil {
			return
		}
		if try < volumeUnpauseTries-1 {
			time.Sleep(volumeUnpauseWait)
		}
	}
	slog.Error("workload: a container paused for a volume snapshot could not be unpaused", "instance", iid, "code", "volume.unpause_failed")
}

// closeVolume makes copy i's final staging, push and clean mark, once the
// container writes no more. A push refused because the lease is lost for
// good gives the copy up (gone true): what it held stays in the working tree,
// and the next start of the instance continues from it. A failed mark is
// logged only.
func (ia *instanceAreas) closeVolume(ctx context.Context, i int) (gone bool, err error) {
	v, cp := ia.vol(i), ia.copies[i]
	clean := true
	if err := v.stage(); err != nil {
		clean = false
		slog.Warn("workload: a stopped volume's files could not all be staged; they stay in the working copy", "instance", ia.iid, "volume", v.name, "code", areasync.CodeLocalIO+": "+fsx.PathFree(err))
	}
	if _, err := cp.Push(ctx); err != nil {
		if l := ia.lease(i); errors.Is(err, areasync.ErrLeaseLost) && l != nil && closed(l.Lost()) {
			_ = cp.Abort()
			slog.Warn("workload: a volume whose lease was lost keeps its last changes in the working copy", "instance", ia.iid, "volume", v.name, "code", areasync.CodeLeaseLost)
			return true, nil
		}
		return false, err
	}
	if !clean && !v.markDue {
		return false, nil
	}
	state := areaclient.SnapshotClean
	if !clean {
		state = areaclient.SnapshotTorn
	}
	if _, err := cp.Mark(ctx, areaclient.SnapshotAuto, state); err != nil {
		slog.Warn("workload: a stopped volume's snapshot mark failed", "instance", ia.iid, "volume", v.name, "code", areaErrorCode(err, cp))
	}
	return false, nil
}

func closed(ch <-chan struct{}) bool {
	select {
	case <-ch:
		return true
	default:
		return false
	}
}

// ---- the staging copy ----

// mirrorPrefix names mirrorTree's temporary files (never left behind: the
// next mirror removes one that a crash left, the source has none).
const mirrorPrefix = ".opvol-tmp-"

// mirrorTree makes the tree at dst a copy of the tree at src: directories,
// regular files (content, permission bits and modification time) and
// symbolic links (never followed). A file whose size, mode and modification
// time already match is left alone, so a repeated mirror copies only what
// changed since the last one; a changed file is copied to a temporary name
// (a reflink where the file system can, else a byte copy) and renamed into
// place. What dst has that src lacks is removed; devices, FIFOs and sockets
// are not copied. Everything goes through os.Root on both trees, so no link
// in either can make it read or write outside them. own, when set, owns every
// entry the mirror creates in dst. An entry that cannot be copied (it
// vanished while a running container rewrote it) is skipped and the first
// such failure returned after the whole tree was mirrored.
func mirrorTree(src, dst string, own *areasync.Owner) error {
	sr, err := os.OpenRoot(src)
	if err != nil {
		return err
	}
	defer func() { _ = sr.Close() }()
	dr, err := os.OpenRoot(dst)
	if err != nil {
		return err
	}
	defer func() { _ = dr.Close() }()
	m := &mirror{src: sr, dst: dr, own: own, seen: map[string]bool{".": true}}
	_ = fs.WalkDir(sr.FS(), ".", func(name string, d fs.DirEntry, err error) error {
		if err != nil {
			m.keep(err)
			if d != nil && d.IsDir() {
				return fs.SkipDir
			}
			return nil
		}
		if name == "." || strings.HasPrefix(path.Base(name), mirrorPrefix) {
			return nil
		}
		return m.entry(name, d)
	})
	m.prune()
	return m.err
}

type mirror struct {
	src, dst *os.Root
	own      *areasync.Owner
	seen     map[string]bool
	err      error
}

func (m *mirror) keep(err error) {
	if err != nil && m.err == nil {
		m.err = err
	}
}

func (m *mirror) chown(name string) {
	if m.own != nil {
		_ = m.dst.Lchown(name, m.own.UID, m.own.GID)
	}
}

// entry mirrors one source entry; fs.SkipDir for a directory that could
// not be made.
func (m *mirror) entry(name string, d fs.DirEntry) error {
	info, err := d.Info()
	if err != nil {
		m.keep(err)
		if d.IsDir() {
			return fs.SkipDir
		}
		return nil
	}
	switch {
	case info.IsDir():
		if err := m.dir(name, info); err != nil {
			m.keep(err)
			return fs.SkipDir
		}
	case info.Mode().IsRegular():
		m.keep(m.file(name, info))
	case info.Mode()&fs.ModeSymlink != 0:
		m.keep(m.link(name))
	default:
		return nil // a device, FIFO or socket is not copied
	}
	m.seen[name] = true
	return nil
}

// dir makes name a directory in dst (with src's permission bits when it is
// new); a non-directory in its place goes.
func (m *mirror) dir(name string, info fs.FileInfo) error {
	if di, err := m.dst.Lstat(name); err == nil {
		if di.IsDir() {
			return nil
		}
		if err := m.dst.RemoveAll(name); err != nil {
			return err
		}
	}
	if err := m.dst.Mkdir(name, info.Mode().Perm()); err != nil {
		return err
	}
	_ = m.dst.Chmod(name, info.Mode().Perm())
	m.chown(name)
	return nil
}

// file copies the regular file name unless dst holds it unchanged.
func (m *mirror) file(name string, info fs.FileInfo) error {
	if di, err := m.dst.Lstat(name); err == nil {
		if di.Mode().IsRegular() && di.Size() == info.Size() && di.ModTime().Equal(info.ModTime()) && di.Mode().Perm() == info.Mode().Perm() {
			return nil
		}
		if di.IsDir() {
			if err := m.dst.RemoveAll(name); err != nil {
				return err
			}
		}
	}
	tmp, err := m.copyToTemp(name, info)
	if err != nil {
		return err
	}
	if err := m.dst.Rename(tmp, name); err != nil {
		_ = m.dst.Remove(tmp)
		return err
	}
	return nil
}

// copyToTemp copies src's name to a temporary file next to dst's name with
// its permission bits and modification time and returns the temporary name.
func (m *mirror) copyToTemp(name string, info fs.FileInfo) (string, error) {
	in, err := m.src.Open(name)
	if err != nil {
		return "", err
	}
	defer func() { _ = in.Close() }()
	var rnd [8]byte
	_, _ = rand.Read(rnd[:])
	tmp := path.Join(path.Dir(name), mirrorPrefix+hex.EncodeToString(rnd[:]))
	out, err := m.dst.OpenFile(tmp, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return "", err
	}
	if err := cloneFile(out, in); err != nil {
		if _, err = io.Copy(out, in); err != nil {
			_ = out.Close()
			_ = m.dst.Remove(tmp)
			return "", err
		}
	}
	if err := out.Close(); err != nil {
		_ = m.dst.Remove(tmp)
		return "", err
	}
	_ = m.dst.Chmod(tmp, info.Mode().Perm())
	m.chown(tmp)
	if err := m.dst.Chtimes(tmp, info.ModTime(), info.ModTime()); err != nil {
		_ = m.dst.Remove(tmp)
		return "", err
	}
	return tmp, nil
}

// link makes name in dst a link with src's target.
func (m *mirror) link(name string) error {
	target, err := m.src.Readlink(name)
	if err != nil {
		return err
	}
	if di, err := m.dst.Lstat(name); err == nil {
		if di.Mode()&fs.ModeSymlink != 0 {
			if cur, err := m.dst.Readlink(name); err == nil && cur == target {
				return nil
			}
		}
		if err := m.dst.RemoveAll(name); err != nil {
			return err
		}
	}
	if err := m.dst.Symlink(target, name); err != nil {
		return err
	}
	m.chown(name)
	return nil
}

// prune removes what dst has that the source walk did not mirror.
func (m *mirror) prune() {
	var gone []string
	_ = fs.WalkDir(m.dst.FS(), ".", func(name string, d fs.DirEntry, err error) error {
		if err != nil || name == "." {
			return nil
		}
		if !m.seen[name] {
			gone = append(gone, name)
			if d.IsDir() {
				return fs.SkipDir
			}
		}
		return nil
	})
	for _, name := range gone {
		if err := m.dst.RemoveAll(name); err != nil {
			m.keep(fmt.Errorf("wlrt: remove a staged entry: %w", err))
		}
	}
}

// volumeLeaseLost stops the container whose volume lease was lost (on the
// owner). A start still in flight sees the loss when it reports back
// (startDone); a stop in flight finishes as it is.
func (r *Runtime) volumeLeaseLost(ia *instanceAreas) {
	c := r.ctrs[ia.iid]
	if c == nil || c.areaSet != ia || c.busy || c.dockerID == "" {
		return
	}
	r.failWaiters(c, ErrUnavailable{Reason: ReasonVolumeLeaseLost})
	r.beginStop(c, stopWhy{reason: ReasonVolumeLeaseLost, failure: true, kind: StateCrashed})
}
