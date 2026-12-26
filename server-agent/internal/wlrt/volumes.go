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
	"op-ai-server-agent/internal/wlrt/docker"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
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
	// agent keeps no area working copies (no workload_areas_dir, Windows) or
	// may not read and own the containers' files (VolumeCapable).
	ReasonVolumesUnsupported = "volumes_unsupported"
	// ReasonVolumeUnpauseFailed: a container paused for a volume snapshot
	// could not be unpaused; it is stopped (and restarted by the backoff)
	// rather than left frozen.
	ReasonVolumeUnpauseFailed = "volume_unpause_failed"
)

// Problems of a volume as its sync state reports them (AreaSyncState.Error;
// a copy's own sync problem shows when the volume has none).
const (
	// codeVolumeStageFailed: the changed files could not all be copied into
	// the staging tree (an unreadable file or directory); nothing is pushed
	// until a staging copy succeeds.
	codeVolumeStageFailed = "volume.stage_failed"
	// codeVolumePreSnapshotFailed: the pre_snapshot command could not run or
	// exited non-zero; the snapshot went on.
	codeVolumePreSnapshotFailed = "volume.pre_snapshot_failed"
	// codeVolumePreSnapshotRunning: the previous pre_snapshot command still
	// runs (it outlived its timeout); no new one is started, the snapshot
	// goes on without it.
	codeVolumePreSnapshotRunning = "volume.pre_snapshot_running"
	// codeVolumePauseFailed: the container could not be paused; the
	// snapshot is marked torn.
	codeVolumePauseFailed = "volume.pause_failed"
)

// codeVolumeRetained logs a volume directory kept past the grace period.
const codeVolumeRetained = "volume.retained"

// codeVolumeRetainedDropped is the volume's problem after a start dropped
// its kept working copy because the area was restored since (the kept
// changes are gone; the restored state is what runs).
const codeVolumeRetainedDropped = "volume.retained_dropped"

// errVolumeStage is a final push refused because the staging copy failed:
// pushing a partial staging tree could delete what was not staged.
var errVolumeStage = errors.New("wlrt: the volume could not be staged")

// retainedMarker, in a volume's area directory, keeps the directory past
// the grace period: its working copy may hold changes that were never pushed
// (it is written when the copy opens and refreshed at every interval, and
// only a clean final close removes it; a final push that could not be made
// or a lost lease keeps it when the copy holds changes). The next start
// of the instance -- or another instance of the same definition that gets
// the same volume area -- continues from it; it goes only once its
// definition left the document.
const retainedMarker = ".opvol-retained"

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
	// volumePreSnapshotTimeout bounds a volume's pre_snapshot command (and
	// so does the volume's interval, whichever is shorter).
	volumePreSnapshotTimeout = 10 * time.Minute
	// volumeRetainMax is how long a retained volume directory stays at
	// most (the gateway's purge window of a deleted area): kept longer, it
	// may hold the plaintext of an area that no longer exists.
	// retainSweepInterval is how often the agent looks for retained
	// directories past it.
	volumeRetainMax     = 7 * 24 * time.Hour
	retainSweepInterval = time.Hour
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
	// keepOwners: the agent may chown, so the copy keeps each entry's
	// owner (areasync.Spec.KeepOwners) and the mirrors carry it.
	keepOwners bool
	// seenRestored is the generation of the newest "restored" mark of the area
	// when the copy was opened with the lease held (0: none), set before the
	// loop and the final push run.
	seenRestored uint64

	// markDue: the last mark could not be put; the next interval puts one
	// even without a push. preExec: the pre_snapshot process that outlived
	// its timeout, still running when last asked. Only the loop and close
	// (after the loop stopped) touch them.
	markDue bool
	preExec string

	// problem is the volume's own problem for the sync state ("" = none).
	problem atomic.Value // string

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
// removes from work/ what vol/ no longer has). An error means work/ is not
// a full copy: it must not be pushed (what could not be read is kept in
// work/ as it was, never removed).
func (v *volumeCopy) stage() error { return mirrorTree(v.vol, v.work, v.keepOwners) }

func (v *volumeCopy) setProblem(code string) { v.problem.Store(code) }

// Problem is the volume's own problem code, "" for none.
func (v *volumeCopy) Problem() string {
	s, _ := v.problem.Load().(string)
	return s
}

// dir is the volume's area directory (<AreasDir>/<iid>/<area id>).
func (v *volumeCopy) dir() string { return filepath.Dir(v.vol) }

// retain keeps the volume's directory past the grace period (retainedMarker).
// The marker holds the generation of the newest "restored" mark the copy saw
// when it was opened (0: none): an admin restore marked after that, with a
// higher generation, makes the kept changes stale (dropStaleRetained). A
// no-op restore is a new mark too, so it counts. The marker must outlive a
// crash of the agent or the host (the data it keeps returns with the next
// document): the file and its directory are synced to disk.
func (v *volumeCopy) retain() {
	if err := writeSynced(filepath.Join(v.dir(), retainedMarker), []byte(strconv.FormatUint(v.seenRestored, 10))); err != nil {
		slog.Warn("workload: a volume with unpushed changes could not be marked to be kept", "volume", v.name, "code", areasync.CodeLocalIO)
	}
}

// writeSynced writes data to name (mode 0600) through a temporary file that
// is synced and renamed into place, and syncs the directory, so the file is
// on disk, whole, when it returns.
func writeSynced(name string, data []byte) error {
	dir := filepath.Dir(name)
	tmp, err := os.CreateTemp(dir, ".opvol-marker-")
	if err != nil {
		return err
	}
	_, werr := tmp.Write(data)
	if werr == nil {
		werr = tmp.Chmod(0o600)
	}
	if werr == nil {
		werr = tmp.Sync()
	}
	if err := tmp.Close(); werr == nil {
		werr = err
	}
	if werr == nil {
		werr = os.Rename(tmp.Name(), name)
	}
	if werr != nil {
		_ = os.Remove(tmp.Name())
		return werr
	}
	syncDir(dir)
	return nil
}

// syncDir makes a rename in dir durable, best effort: a file system or
// platform that cannot sync a directory has its own way (Windows journals
// renames), and the file itself was synced already.
func syncDir(dir string) {
	d, err := os.Open(dir)
	if err != nil {
		return
	}
	_ = d.Sync()
	_ = d.Close()
}

// release lets the volume's directory go with the grace period again (its
// changes were pushed).
func (v *volumeCopy) release() { _ = os.Remove(filepath.Join(v.dir(), retainedMarker)) }

// keepIf retains the volume's directory when unpushed, and releases it
// otherwise: only a copy that holds changes the area lacks outlives the
// grace period.
func (v *volumeCopy) keepIf(unpushed bool) {
	if unpushed {
		v.retain()
	} else {
		v.release()
	}
}

// unpushed reports whether the volume holds changes its area lacks: what a
// stage brings from vol/ into work/, or what work/ has that was never
// pushed (cp's pending changes). A stage or scan that fails counts as
// unpushed. A freshly restored volume has none.
func (v *volumeCopy) unpushed(cp *areasync.Copy) bool {
	if err := v.stage(); err != nil {
		return true
	}
	return pendingIn(cp)
}

// pendingIn reports whether cp's working tree holds changes the area lacks
// (or could not be scanned).
func pendingIn(cp *areasync.Copy) bool {
	n, err := cp.PendingChanges()
	return err != nil || n > 0
}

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
// as root and chowns its data itself). An entry whose area entry carries an
// owner keeps it (the mirror into the tree set it, ADR-191). The copy learns
// that owner as its fallback, so a scan adopts an older entry owned by it
// instead of pushing its owner.
func (ia *instanceAreas) ownVolumes(user string) {
	o := numericOwner(user)
	for i, v := range ia.vols {
		if v == nil {
			continue
		}
		var cp *areasync.Copy
		if i < len(ia.copies) {
			cp = ia.copies[i]
		}
		if cp != nil {
			cp.SetFallbackOwner(o)
		}
		if o == nil {
			continue
		}
		var owned map[string]bool
		if cp != nil {
			owned = cp.OwnedNames()
		}
		chownTree(v.vol, o, owned)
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
// the start pipeline swept the instance's containers before. A new vol/ is
// 0755 whatever the agent's umask (Mkdir applies it), so a non-root image
// user can reach the mount point; an existing one keeps the mode the
// container gave it.
func openVolumeTree(v *volumeCopy) error {
	switch err := os.Mkdir(v.vol, 0o755); {
	case err == nil:
		if err := os.Chmod(v.vol, 0o755); err != nil {
			return err
		}
	case !errors.Is(err, fs.ErrExist):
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
// push takes over), but a paused container is always unpaused. A container
// that cannot be unpaused is stopped (volume_unpause_failed) instead of
// being left frozen.
func (r *Runtime) volumeSnapshot(ctx context.Context, ia *instanceAreas, i int) {
	v, cp, id := ia.vol(i), ia.copies[i], ia.container()
	if id == "" || ia.isStopped() || ia.volumeLeaseLost() {
		return
	}
	d := r.o.Docker
	// A container an earlier cycle could not thaw is thawed first (an
	// unpause of a running container is no error).
	if v.pause && !r.unpauseVolume(id, ia.iid) {
		r.volumeUnpauseFailed(ia, v)
		return
	}
	problem := ""
	if len(v.pre) > 0 {
		if problem = r.preSnapshot(ctx, ia, v, id); ctx.Err() != nil {
			return
		}
	}
	paused := false
	if v.pause {
		var ok bool
		if paused, ok = pauseForSnapshot(ctx, d, ia, v, id); !ok {
			return
		}
		if !paused {
			problem = codeVolumePauseFailed
		}
	}
	err := v.stage()
	if paused && !r.unpauseVolume(id, ia.iid) {
		r.volumeUnpauseFailed(ia, v)
		return
	}
	if err != nil {
		// A partial staging tree is never pushed: it could carry the
		// deletion of what could not be read. Its changes are kept past a
		// crash of the agent (retain).
		v.setProblem(codeVolumeStageFailed)
		v.retain()
		slog.Warn("workload: a volume's changed files could not be staged; nothing is pushed until they can", "instance", ia.iid, "volume", v.name, "code", codeVolumeStageFailed, "cause", fsx.PathFree(err))
		return
	}
	v.setProblem(problem)
	pushVolumeSnapshot(ctx, ia, v, cp, paused)
}

// pauseForSnapshot pauses container id for v's snapshot: paused reports
// that it is paused; ok is false when ctx ended. A container that could not
// be paused is logged, and the snapshot goes on torn.
func pauseForSnapshot(ctx context.Context, d dockerAPI, ia *instanceAreas, v *volumeCopy, id string) (paused, ok bool) {
	if err := d.Pause(ctx, id); err != nil {
		if ctx.Err() != nil {
			return false, false
		}
		slog.Warn("workload: a volume's container could not be paused; its snapshot may be torn", "instance", ia.iid, "volume", v.name, "code", codeVolumePauseFailed)
		return false, true
	}
	return true, true
}

// pushVolumeSnapshot pushes v's staged copy cp and marks a snapshot (paused
// or torn) when something was pushed or an earlier mark is due.
func pushVolumeSnapshot(ctx context.Context, ia *instanceAreas, v *volumeCopy, cp *areasync.Copy, paused bool) {
	res, err := cp.Push(ctx)
	// The marker written at the open stays while the copy runs, so a crash
	// of the agent or the host keeps what was written after this push too;
	// each interval refreshes it (the age cap counts from the last refresh,
	// volumeRetainMax) and only a clean final close removes it.
	v.retain()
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

// preSnapshot runs v's pre_snapshot command in container id, bounded by
// the shorter of volumePreSnapshotTimeout and the interval, and answers the
// problem to report ("" when it ran and exited 0). A command that outlived
// its bound keeps running in the container (an exec cannot be stopped): it
// is remembered, and no new one starts while it still runs, so hung
// commands never pile up.
func (r *Runtime) preSnapshot(ctx context.Context, ia *instanceAreas, v *volumeCopy, id string) string {
	d := r.o.Docker
	if v.preExec != "" {
		// Not knowing counts as running: never a second command next to
		// one that may still run.
		running, err := d.ExecRunning(ctx, v.preExec)
		if err != nil || running {
			slog.Warn("workload: a volume's previous pre_snapshot command still runs; the snapshot goes on without a new one", "instance", ia.iid, "volume", v.name, "code", codeVolumePreSnapshotRunning)
			return codeVolumePreSnapshotRunning
		}
		v.preExec = ""
	}
	pctx, cancel := context.WithTimeout(ctx, min(volumePreSnapshotTimeout, v.interval))
	execID, code, err := d.Exec(pctx, id, v.pre)
	cancel()
	switch {
	case ctx.Err() != nil:
		return ""
	case errors.Is(err, context.DeadlineExceeded):
		v.preExec = execID
		slog.Warn("workload: a volume's pre_snapshot command outlived its time; the snapshot goes on", "instance", ia.iid, "volume", v.name, "code", codeVolumePreSnapshotRunning)
		return codeVolumePreSnapshotRunning
	case err != nil:
		slog.Warn("workload: a volume's pre_snapshot command could not run; the snapshot goes on", "instance", ia.iid, "volume", v.name, "code", codeVolumePreSnapshotFailed)
		return codeVolumePreSnapshotFailed
	case code != 0:
		slog.Warn("workload: a volume's pre_snapshot command failed; the snapshot goes on", "instance", ia.iid, "volume", v.name, "exit_code", code, "code", codeVolumePreSnapshotFailed)
		return codeVolumePreSnapshotFailed
	}
	return ""
}

// unpauseVolume thaws container id, retrying a failed unpause a few times;
// false when it stayed paused. An unpause of a container that is not paused
// succeeds.
func (r *Runtime) unpauseVolume(id, iid string) bool {
	for try := range volumeUnpauseTries {
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		err := r.o.Docker.Unpause(ctx, id)
		cancel()
		if err == nil || docker.ReasonOf(err) == docker.ReasonNotFound {
			return true
		}
		if try < volumeUnpauseTries-1 {
			time.Sleep(volumeUnpauseWait)
		}
	}
	slog.Error("workload: a container paused for a volume snapshot could not be unpaused; it is stopped", "instance", iid, "code", ReasonVolumeUnpauseFailed)
	return false
}

// volumeUnpauseFailed stops the container a volume snapshot left paused
// (on the owner): a crash the backoff restarts, never a frozen container.
func (r *Runtime) volumeUnpauseFailed(ia *instanceAreas, v *volumeCopy) {
	v.setProblem(ReasonVolumeUnpauseFailed)
	r.post(func() { r.volumeStop(ia, ReasonVolumeUnpauseFailed) })
}

// closeVolume makes copy i's final staging, push and clean mark, once the
// container writes no more. A staging copy that fails is never pushed
// (errVolumeStage: the set stays pending and the next try stages again). A
// lease lost for good gives the copy up (gone true): what it held stays in
// the working tree -- kept past the grace period (retain) when it holds
// changes the area lacks -- and the next start of the instance continues
// from it. A failed mark is logged only.
func (ia *instanceAreas) closeVolume(ctx context.Context, i int) (gone bool, err error) {
	v, cp := ia.vol(i), ia.copies[i]
	giveUp := func(stageFailed bool) (bool, error) {
		unpushed := stageFailed || pendingIn(cp)
		_ = cp.Abort()
		v.keepIf(unpushed)
		v.setProblem(areasync.CodeLeaseLost)
		if unpushed {
			slog.Warn("workload: a volume whose lease was lost keeps its last changes in the working copy, past the grace period", "instance", ia.iid, "volume", v.name, "code", areasync.CodeLeaseLost)
		}
		return true, nil
	}
	l := ia.lease(i)
	lost := l != nil && closed(l.Lost())
	if err := v.stage(); err != nil {
		if lost {
			return giveUp(true)
		}
		v.setProblem(codeVolumeStageFailed)
		slog.Warn("workload: a stopped volume's files could not all be staged; nothing is pushed until they can", "instance", ia.iid, "volume", v.name, "code", codeVolumeStageFailed, "cause", fsx.PathFree(err))
		return false, fmt.Errorf("%w: %w", errVolumeStage, err)
	}
	if lost {
		return giveUp(false)
	}
	if _, err := cp.Push(ctx); err != nil {
		if errors.Is(err, areasync.ErrLeaseLost) && l != nil && closed(l.Lost()) {
			return giveUp(false)
		}
		return false, err
	}
	v.setProblem("")
	// A clean final close: nothing is left that the area lacks.
	v.keepIf(pendingIn(cp))
	if _, err := cp.Mark(ctx, areaclient.SnapshotAuto, areaclient.SnapshotClean); err != nil {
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
// symbolic links (never followed). A file whose size and modification time
// already match is left alone (its mode and owner set in place when they
// differ), so a repeated mirror copies only what changed since the last one;
// a changed file is copied to a temporary name
// (a reflink where the file system can, else a byte copy) and renamed into
// place. What dst has that src lacks is removed; devices, FIFOs and sockets
// are not copied. Everything goes through os.Root on both trees, so no link
// in either can make it read or write outside them. Every directory and file
// gets its source's mode, setuid, setgid and sticky included, and with
// keepOwners its numeric owner (ADR-191). An entry that vanished while a running
// container rewrote the tree is skipped (and goes from dst); one that cannot
// be read or copied otherwise is kept in dst as it was, never pruned, and the
// first such failure returned after the whole tree was mirrored (fail).
func mirrorTree(src, dst string, keepOwners bool) error {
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
	m := &mirror{src: sr, dst: dr, keepOwners: keepOwners, seen: map[string]bool{".": true}}
	_ = fs.WalkDir(sr.FS(), ".", func(name string, d fs.DirEntry, err error) error {
		if err != nil {
			// What could not be read is kept in dst as it was: nothing
			// below name is pruned.
			m.fail(name, err)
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
	m.setDirMetas()
	return m.err
}

type mirror struct {
	src, dst   *os.Root
	keepOwners bool
	seen       map[string]bool
	// kept are the source entries that could not be read or mirrored:
	// they and everything below them stay in dst untouched by prune.
	kept []string
	// dirs are the directories whose mode or owner is set once the walk is
	// done (setDirMetas), in walk order.
	dirs []dirMeta
	err  error
}

// dirMeta is a directory of dst and the source info whose mode and owner
// it gets.
type dirMeta struct {
	name string
	info fs.FileInfo
}

// fail records that source entry name could not be mirrored. One that
// vanished since the walk listed it (a running container removed it) is
// simply gone: prune removes it from dst. Any other failure keeps name and
// everything below it in dst as it was and fails the mirror.
func (m *mirror) fail(name string, err error) {
	if name != "." && errors.Is(err, fs.ErrNotExist) {
		return
	}
	m.keep(err)
	m.protect(name)
}

// protect keeps name and everything below it in dst.
func (m *mirror) protect(name string) { m.kept = append(m.kept, name) }

// isKept reports whether name is, or lies below, a protected entry.
func (m *mirror) isKept(name string) bool {
	for _, k := range m.kept {
		if k == "." || name == k || strings.HasPrefix(name, k+"/") {
			return true
		}
	}
	return false
}

func (m *mirror) keep(err error) {
	if err != nil && m.err == nil {
		m.err = err
	}
}

// metaBits are the mode bits the mirror keeps: permissions, setuid, setgid
// and sticky.
const metaBits = fs.ModePerm | fs.ModeSetuid | fs.ModeSetgid | fs.ModeSticky

// sameMeta reports whether the dst entry di already has the mode (and,
// with keepOwners, the owner) of the source entry info.
func (m *mirror) sameMeta(di, info fs.FileInfo) bool {
	if di.Mode()&metaBits != info.Mode()&metaBits {
		return false
	}
	if !m.keepOwners {
		return true
	}
	a, aok := areasync.FileOwner(di)
	b, bok := areasync.FileOwner(info)
	return aok == bok && a == b
}

// meta gives dst's name the owner (with keepOwners) and then the mode of the
// source entry info: a chown clears setuid and setgid. Failures are
// ignored, as the agent checked it may chown and set modes.
func (m *mirror) meta(name string, info fs.FileInfo) {
	if m.keepOwners {
		if o, ok := areasync.FileOwner(info); ok {
			_ = m.dst.Lchown(name, o.UID, o.GID)
		}
	}
	_ = m.dst.Chmod(name, info.Mode()&metaBits)
}

// entry mirrors one source entry; fs.SkipDir for a directory that could
// not be made.
func (m *mirror) entry(name string, d fs.DirEntry) error {
	info, err := d.Info()
	if err != nil {
		m.fail(name, err)
		if d.IsDir() {
			return fs.SkipDir
		}
		return nil
	}
	switch {
	case info.IsDir():
		if err := m.dir(name, info); err != nil {
			m.fail(name, err)
			return fs.SkipDir
		}
	case info.Mode().IsRegular():
		if err := m.file(name, info); err != nil {
			m.fail(name, err)
		}
	case info.Mode()&fs.ModeSymlink != 0:
		if err := m.link(name); err != nil {
			m.fail(name, err)
		}
	default:
		return nil // a device, FIFO or socket is not copied
	}
	m.seen[name] = true
	return nil
}

// dir makes name a directory in dst; a non-directory in its place goes.
// It gets src's mode (and owner) after the walk (setDirMetas): set now, a
// mode without write permission would keep the mirror from filling it.
func (m *mirror) dir(name string, info fs.FileInfo) error {
	if di, err := m.dst.Lstat(name); err == nil {
		if di.IsDir() {
			if !m.sameMeta(di, info) {
				m.dirs = append(m.dirs, dirMeta{name, info})
			}
			return nil
		}
		if err := m.dst.RemoveAll(name); err != nil {
			return err
		}
	}
	if err := m.dst.Mkdir(name, 0o700); err != nil {
		return err
	}
	m.dirs = append(m.dirs, dirMeta{name, info})
	return nil
}

// setDirMetas gives the directories the walk recorded their source's mode
// and owner, children before parents. One whose source could not be read
// (kept) stays as it was.
func (m *mirror) setDirMetas() {
	for i := len(m.dirs) - 1; i >= 0; i-- {
		if d := m.dirs[i]; !m.isKept(d.name) {
			m.meta(d.name, d.info)
		}
	}
}

// file copies the regular file name unless dst holds it unchanged; one
// whose mode or owner alone differs gets them in place.
func (m *mirror) file(name string, info fs.FileInfo) error {
	if di, err := m.dst.Lstat(name); err == nil {
		if di.Mode().IsRegular() && di.Size() == info.Size() && di.ModTime().Equal(info.ModTime()) {
			if !m.sameMeta(di, info) {
				m.meta(name, info)
			}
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
// its mode (and owner) and modification time and returns the temporary name.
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
	m.meta(tmp, info)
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
	return m.dst.Symlink(target, name)
}

// prune removes what dst has that the source walk did not mirror.
func (m *mirror) prune() {
	var gone []string
	_ = fs.WalkDir(m.dst.FS(), ".", func(name string, d fs.DirEntry, err error) error {
		if err != nil || name == "." {
			return nil
		}
		remove, step := m.pruneVisit(name, d)
		if remove {
			gone = append(gone, name)
		}
		return step
	})
	for _, name := range gone {
		if err := m.dst.RemoveAll(name); err != nil {
			m.keep(fmt.Errorf("wlrt: remove a staged entry: %w", err))
		}
	}
}

// pruneVisit decides over the staged entry name: a kept one stays, with
// everything below it; one the mirror did not see is removed (nothing below
// it is visited). step is the walk's answer.
func (m *mirror) pruneVisit(name string, d fs.DirEntry) (remove bool, step error) {
	if m.isKept(name) {
		return false, skipBelow(d)
	}
	if m.seen[name] {
		return false, nil
	}
	return true, skipBelow(d)
}

// skipBelow is fs.SkipDir for a directory: its entries are not visited.
func skipBelow(d fs.DirEntry) error {
	if d.IsDir() {
		return fs.SkipDir
	}
	return nil
}

// volumeStop stops, as a crash with reason, the container whose volume
// lease was lost or that a snapshot could not unpause (on the owner). A
// start still in flight sees a lease loss when it reports back (startDone);
// a stop in flight finishes as it is.
func (r *Runtime) volumeStop(ia *instanceAreas, reason string) {
	c := r.ctrs[ia.iid]
	if c == nil || c.areaSet != ia || c.busy || c.dockerID == "" {
		return
	}
	r.failWaiters(c, ErrUnavailable{Reason: reason})
	r.beginStop(c, stopWhy{reason: reason, failure: true, kind: StateCrashed})
}

// moveRetained moves the retained volume directory of area areaID from
// instance directory other to instance iid's, under other's directory lock
// (the marker is checked again there: a grace delete that ran first leaves
// nothing to move). It reports whether the area's directory was handled
// (moved, or a move that failed -- no other copy is tried then).
func (r *Runtime) moveRetained(iid, other, areaID string) bool {
	unlock := r.areas.lockDir(other)
	defer unlock()
	from := filepath.Join(r.o.AreasDir, other, areaID)
	if _, err := os.Lstat(filepath.Join(from, retainedMarker)); err != nil || len(r.areas.setsOf(other)) > 0 {
		return false
	}
	if err := os.MkdirAll(filepath.Join(r.o.AreasDir, iid), 0o700); err != nil {
		return true
	}
	if err := os.Rename(from, filepath.Join(r.o.AreasDir, iid, areaID)); err != nil {
		slog.Warn("workload: a kept volume of another instance could not be moved over", "instance", iid, "from", other, "code", areasync.CodeLocalIO)
		return true
	}
	slog.Info("workload: a kept volume of another instance was moved over; its changes are pushed now", "instance", iid, "from", other, "code", codeVolumeRetained)
	return true
}

// takeOverVolume prepares the start of instance iid (of definition parent)
// with volume area areaID that another instance of the same definition had
// (the same user under a new instance key: the gateway keys volumes by user,
// instances also by credentials and identity). A set of that instance still
// waiting for its final push is given up, its lease released so this start
// can take it, and its working copy kept; then, when iid has no working
// copy of the area yet, a kept one of another instance is moved over, so
// this start pushes what that one could not. The live instance itself was
// stopped before (ensureInstance). Off the owner.
func (r *Runtime) takeOverVolume(ctx context.Context, iid, parent, areaID string) {
	for _, set := range r.areas.openSets() {
		if set.iid == iid || set.parent != parent || !set.isStopped() || !set.holdsVolume(areaID) {
			continue
		}
		rctx, cancel := context.WithTimeout(ctx, 10*time.Second)
		set.giveUp(rctx, true)
		cancel()
		r.areas.setOpen(set, false)
		slog.Info("workload: another instance's volume waiting for its final push was taken over", "instance", iid, "from", set.iid, "code", codeVolumeRetained)
	}
	own := filepath.Join(r.o.AreasDir, iid, areaID)
	if _, err := os.Lstat(own); err == nil {
		return
	}
	entries, err := os.ReadDir(r.o.AreasDir)
	if err != nil {
		return
	}
	for _, e := range entries {
		other := e.Name()
		if other == iid || !e.IsDir() || definitionOf(other) != parent || other == parent {
			continue
		}
		if r.moveRetained(iid, other, areaID) {
			return
		}
	}
}
