// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package wlrt

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"net/http"
	"net/url"
	"op-ai-server-agent/internal/areaclient"
	"op-ai-server-agent/internal/areacrypt"
	"op-ai-server-agent/internal/areasync"
	"op-ai-server-agent/internal/wlrt/docker"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// Area working copies of agent instances (feature area_sync). The gateway
// names the file areas an agent session's chat sees in X-OP-Instance-Areas
// when the router creates the session's instance. Before the container is
// created the runtime opens one working copy per area under
// <AreasDir>/<instance id>/<area id>/ (internal/areasync), pulls it and
// bind-mounts its work/ tree at /workspace<root> (read-only for a read-only
// root). While the instance runs, each copy syncs in its mode; on stop the
// container is stopped first (killed when the stop fails), then every copy
// makes its final push, and only then is the container removed. A copy
// never pushes while its container may still write. A final push that fails
// keeps the copy and is retried with backoff; meanwhile the instance's
// status carries sync.final_push_failed and a stop of it is answered
// final_push_failed, so the gateway keeps the session's keys. When the
// agent itself stops, the containers with copies are stopped and the copies
// push. The directory stays for the grace period (workload_area_grace_seconds)
// and is deleted unless the same instance id comes back; copies still
// waiting for their push are given up then. The areas -- data keys and
// bearer secrets included -- are held in memory only, never logged, cached
// or put into the container's environment.

// HeaderInstanceAreas is the request header carrying the areas of an agent
// instance to create (base64 of a JSON array of InstanceArea). Like
// X-OP-Instance-Env it is used only to create, never forwarded or logged.
const HeaderInstanceAreas = "X-OP-Instance-Areas"

// maxInstanceAreasBytes bounds the decoded X-OP-Instance-Areas document;
// maxInstanceAreas the areas in it.
const (
	maxInstanceAreasBytes = 256 << 10
	maxInstanceAreas      = 64
)

// workspaceDir is where an instance sees its areas: each at
// workspaceDir+root.
const workspaceDir = "/workspace"

// Area access values.
const (
	areaAccessRW = "rw"
	areaAccessRO = "ro"
)

// ReasonAreaSyncFailed: an area of the instance could not be opened or
// pulled before the start. ReasonMountRefused: a mount failed the mount
// policy (policyMounts).
const (
	ReasonAreaSyncFailed = "area_sync_failed"
	ReasonMountRefused   = "mount_refused"
	// ReasonAreaLeased: the instance's state area is leased by another live
	// holder (another run of the session elsewhere); the start is refused
	// rather than writing beside it.
	ReasonAreaLeased = "area_leased"
)

// codeChownFailed is logged once when the working trees cannot be given the
// workspace owner (the agent does not run as root).
const codeChownFailed = "sync.chown_failed"

// areaShutdownTimeout bounds the container stops and final pushes when the
// agent itself stops.
var areaShutdownTimeout = 45 * time.Second

// areaFinalPushTimeout bounds one final push of an instance's copies. The
// gateway's wait for an instance stop covers stopGrace, this bound and the
// removal.
var areaFinalPushTimeout = 60 * time.Second

// A final push that failed is retried with backoff, from areaRetryFirst
// doubling up to areaRetryMax, until it succeeds, the grace delete gives the
// copies up, or the agent stops.
var (
	areaRetryFirst = 5 * time.Second
	areaRetryMax   = 5 * time.Minute
)

// codeFinalPushFailed is the sync code of an instance whose working copies
// could not make their final push yet (instance status, log).
// ReasonFinalPushFailed is the router's answer to a stop of such an
// instance: it is gone, but its copies still hold work the area lacks.
const (
	codeFinalPushFailed   = "sync.final_push_failed"
	ReasonFinalPushFailed = "final_push_failed"
)

// The lease of a state area: renewed every areaLeaseRenew for areaLeaseTTL
// (spec §6.6; variables for tests).
var (
	areaLeaseTTL   = areasync.LeaseTTL
	areaLeaseRenew = areasync.LeaseRenewEvery
)

// areaPullWindow bounds the retries of a working copy's first pull while the
// storage server refuses or cannot be reached: the gateway mints the
// session's key just before the start, and the storage server learns it with
// its next document a moment later. areaPullFirstWait is the first pause
// (doubling up to areaPullMaxWait).
var (
	areaPullWindow    = 30 * time.Second
	areaPullFirstWait = 250 * time.Millisecond
	areaPullMaxWait   = 4 * time.Second
)

// InstanceArea is one area of an agent instance as the gateway sends it
// (portal.InstanceAreaDTO, same JSON names). DEK (base64 of the 32-byte data
// key) and Secret (the area bearer) are secrets: the String, GoString and
// LogValue forms redact them.
type InstanceArea struct {
	Root            string       `json:"root"`
	AreaID          string       `json:"area_id"`
	Access          string       `json:"access"`
	DEK             string       `json:"dek"`
	Targets         []AreaTarget `json:"targets"`
	RelayURL        string       `json:"relay_url"`
	Secret          string       `json:"secret"`
	Mode            string       `json:"mode"`
	IntervalSeconds int          `json:"interval_seconds"`
	// Writer names the session in entries and conflict copies
	// ("agent <session id prefix>").
	Writer string `json:"writer"`
	// WorkspaceUID and WorkspaceGID own the working tree (the template's
	// workspace_uid and workspace_gid).
	WorkspaceUID int `json:"workspace_uid"`
	WorkspaceGID int `json:"workspace_gid"`
	// Kind is "" for a visible root and AreaKindState for the session's
	// hidden state area: it has no Root, is mounted at MountPath (the
	// template's state_dir) and is exclusive, written under the lease of
	// LeaseHolder (stable across a restart of this agent, so the next run of
	// the session takes the lease over).
	Kind        string `json:"kind,omitempty"`
	MountPath   string `json:"mount_path,omitempty"`
	LeaseHolder string `json:"lease_holder,omitempty"`
	// A workload volume (Kind AreaKindVolume, volumes.go) is exclusive like
	// the state area and mounted at MountPath; VolumeName names it, Pause
	// pauses the container around each interval's staging copy and
	// PreSnapshot runs in the container before it. IntervalSeconds is its
	// snapshot interval.
	VolumeName  string   `json:"volume_name,omitempty"`
	Pause       bool     `json:"pause,omitempty"`
	PreSnapshot []string `json:"pre_snapshot,omitempty"`
}

// AreaKindState is the kind of an agent session's state area (the agent's
// own home, for example CODEX_HOME): hidden, exclusive, one per instance.
const AreaKindState = "state"

// maxLeaseHolder bounds a state area's lease holder (the storage server's
// limit).
const maxLeaseHolder = 256

// AreaTarget is one direct way to an area's storage server listener.
type AreaTarget struct {
	BaseURL    string `json:"base_url"`
	ServerName string `json:"server_name"`
	TLS        bool   `json:"tls"`
}

type plainArea InstanceArea // no methods: avoids recursion in String

func (a InstanceArea) redacted() plainArea {
	p := plainArea(a)
	if p.DEK != "" {
		p.DEK = "[redacted]"
	}
	if p.Secret != "" {
		p.Secret = "[redacted]"
	}
	return p
}

// String redacts DEK and Secret for %v, %+v and %s.
func (a InstanceArea) String() string { return fmt.Sprintf("%+v", a.redacted()) }

// GoString redacts DEK and Secret for %#v.
func (a InstanceArea) GoString() string { return fmt.Sprintf("%#v", a.redacted()) }

// LogValue redacts DEK and Secret for slog.
func (a InstanceArea) LogValue() slog.Value { return slog.StringValue(a.String()) }

var (
	areaIDRe = regexp.MustCompile(`^far_[0-9a-f]{32}$`)
	// areaDirName is the shape of an instance directory below AreasDir: a
	// container id (an agent or per-user instance's <id>-u-<key>, or a
	// single-instance container's own id, which holds volumes).
	areaDirName = regexp.MustCompile(`^[a-z0-9][a-z0-9_-]{0,159}$`)
)

// parseInstanceAreas decodes an X-OP-Instance-Areas value. An absent header
// is (nil, true); a present one must be base64 of a JSON array of valid areas
// within the limits, else false.
func parseInstanceAreas(h string) ([]InstanceArea, bool) {
	if h == "" {
		return nil, true
	}
	if base64.StdEncoding.DecodedLen(len(h)) > maxInstanceAreasBytes+3 {
		return nil, false
	}
	raw, err := base64.StdEncoding.DecodeString(h)
	if err != nil || len(raw) > maxInstanceAreasBytes {
		return nil, false
	}
	var areas []InstanceArea
	dec := json.NewDecoder(strings.NewReader(string(raw)))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&areas); err != nil || dec.More() {
		return nil, false
	}
	if areas == nil {
		areas = []InstanceArea{}
	}
	return areas, validInstanceAreas(areas)
}

// validInstanceAreas checks every area, that ids, roots, volume names and
// the mount paths of the state area and the volumes are unique, and that
// there is at most one state area and at most maxVolumes volumes.
func validInstanceAreas(areas []InstanceArea) bool {
	if len(areas) > maxInstanceAreas {
		return false
	}
	set := instanceAreaSet{ids: map[string]bool{}, roots: map[string]bool{}, mounts: map[string]bool{}, volumes: map[string]bool{}}
	for _, a := range areas {
		if !set.add(a) {
			return false
		}
	}
	return set.states <= 1
}

// instanceAreaSet is what validInstanceAreas has seen so far: the ids,
// roots, mount paths and volume names taken, and the number of state areas.
type instanceAreaSet struct {
	ids, roots, mounts, volumes map[string]bool
	states                      int
}

// add checks the area a and that it takes nothing taken already (nor a
// volume beyond maxVolumes), then records it.
func (set *instanceAreaSet) add(a InstanceArea) bool {
	if !validInstanceArea(a) || set.ids[a.AreaID] {
		return false
	}
	set.ids[a.AreaID] = true
	if a.Kind == AreaKindState || a.Kind == AreaKindVolume {
		if set.mounts[a.MountPath] {
			return false
		}
		set.mounts[a.MountPath] = true
	}
	switch a.Kind {
	case AreaKindState:
		set.states++
		return true
	case AreaKindVolume:
		if set.volumes[a.VolumeName] || len(set.volumes) == maxVolumes {
			return false
		}
		set.volumes[a.VolumeName] = true
		return true
	}
	if set.roots[a.Root] {
		return false
	}
	set.roots[a.Root] = true
	return true
}

// validAreaKind checks what depends on the kind: a visible root has a root
// and neither mount path nor lease holder; the state area has no root, a
// valid state directory, a lease holder and read-write access; a volume
// (validVolumeArea) likewise, with a valid mount path, a name and the
// interval mode. Only a volume has volume fields.
func validAreaKind(a InstanceArea) bool {
	if a.Kind == AreaKindVolume {
		return validVolumeArea(a)
	}
	if a.VolumeName != "" || a.Pause || len(a.PreSnapshot) > 0 {
		return false // the volume fields belong to a volume
	}
	switch a.Kind {
	case "":
		return validAreaRoot(a.Root) && a.MountPath == "" && a.LeaseHolder == ""
	case AreaKindState:
		return a.Root == "" && validStateDir(a.MountPath) && a.Access == areaAccessRW && validLeaseHolder(a.LeaseHolder)
	}
	return false
}

func validInstanceArea(a InstanceArea) bool {
	dek, err := base64.StdEncoding.DecodeString(a.DEK)
	switch {
	case !areaIDRe.MatchString(a.AreaID), !validAreaKind(a), err != nil, len(dek) != 32:
		return false
	case a.Access != areaAccessRW && a.Access != areaAccessRO:
		return false
	case a.Secret == "" || len(a.Secret) > 256 || !printableASCII(a.Secret):
		return false
	case len(a.Writer) > 128 || !ValidInstanceEnvValue(a.Writer) || strings.ContainsAny(a.Writer, "\t\r\n"):
		return false
	case a.IntervalSeconds < 0 || a.IntervalSeconds > 86400 || a.WorkspaceUID < 0 || a.WorkspaceGID < 0:
		return false
	case len(a.Targets) == 0 && a.RelayURL == "", len(a.Targets) > 8:
		return false
	case a.RelayURL != "" && !validRelayPath(a.RelayURL):
		return false
	}
	switch a.Mode {
	case areasync.ModeAuto, areasync.ModeLive, areasync.ModeInterval, areasync.ModeStartEnd:
	default:
		return false
	}
	for _, t := range a.Targets {
		if !validAreaTarget(t) {
			return false
		}
	}
	return true
}

// validAreaRoot: an absolute, clean path below "/" without control
// characters, at most 1024 bytes (a visible root such as /me/groups/<name>).
func validAreaRoot(root string) bool {
	if len(root) < 2 || len(root) > 1024 || root[0] != '/' || path.Clean(root) != root {
		return false
	}
	for _, c := range root {
		if c < 0x20 || c == 0x7f || c == '\\' {
			return false
		}
	}
	return true
}

// validStateDir: where a state area may be mounted in the container (the
// template's state_dir): a valid absolute path that is not "/" and lies
// neither in /workspace (the roots' mounts) nor in the kernel's file systems.
func validStateDir(p string) bool {
	if !validAreaRoot(p) {
		return false
	}
	for _, reserved := range []string{workspaceDir, "/proc", "/sys", "/dev"} {
		if p == reserved || strings.HasPrefix(p, reserved+"/") {
			return false
		}
	}
	return true
}

// validRelayPath: the gateway relay's path, joined to the agent's own
// gateway URL (never a URL of its own, so the bearer only ever goes to the
// configured gateway).
func validRelayPath(p string) bool {
	return len(p) <= 256 && strings.HasPrefix(p, "/") && path.Clean(p) == p && !strings.ContainsAny(p, "?#%\\") && printableASCII(p)
}

func validAreaTarget(t AreaTarget) bool {
	u, err := url.Parse(t.BaseURL)
	if err != nil || u.Host == "" || u.User != nil || (u.Path != "" && u.Path != "/") || u.RawQuery != "" || u.Fragment != "" {
		return false
	}
	want := "http"
	if t.TLS {
		want = "https"
	}
	return u.Scheme == want && len(t.ServerName) <= 253 && printableASCII(t.ServerName)
}

func printableASCII(s string) bool {
	for i := 0; i < len(s); i++ {
		if s[i] < 0x21 || s[i] > 0x7e {
			return false
		}
	}
	return true
}

// areaRegistry is what the runtime knows about working copies off the
// owner: the work/ directories it created itself (the mount policy's
// allowlist) and every instance's copies that are not finished yet (open,
// or waiting for their final push).
type areaRegistry struct {
	mu      sync.Mutex
	created map[string]bool
	// fixedTargets: the one container path each state area's work/
	// directory (its state_dir) or volume's vol/ directory (its mount path)
	// may be mounted at.
	fixedTargets map[string]fixedTarget
	open         map[*instanceAreas]bool
	// dirLocks serialize the moves out of an instance directory
	// (takeOverVolume) with its grace delete (deleteAreaDir), per instance
	// id: a retained volume is either moved whole or deleted, never both.
	dirLocks map[string]*sync.Mutex
}

// lockDir locks instance directory iid against moves and deletes; the
// answer unlocks it.
func (g *areaRegistry) lockDir(iid string) func() {
	g.mu.Lock()
	if g.dirLocks == nil {
		g.dirLocks = map[string]*sync.Mutex{}
	}
	l := g.dirLocks[iid]
	if l == nil {
		l = &sync.Mutex{}
		g.dirLocks[iid] = l
	}
	g.mu.Unlock()
	l.Lock()
	return l.Unlock
}

// fixedTarget is where a state area's or a volume's tree may be mounted.
type fixedTarget struct {
	path   string
	volume bool
}

func (g *areaRegistry) addCreated(dir string) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.created == nil {
		g.created = map[string]bool{}
	}
	g.created[dir] = true
}

// addFixed records dir as created, mounted at target only (a volume's
// tree when volume is set, else a state area's).
func (g *areaRegistry) addFixed(dir, target string, volume bool) {
	g.addCreated(dir)
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.fixedTargets == nil {
		g.fixedTargets = map[string]fixedTarget{}
	}
	g.fixedTargets[dir] = fixedTarget{path: target, volume: volume}
}

func (g *areaRegistry) isCreated(dir string) bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.created[dir]
}

// fixedTarget is where dir may be mounted; a zero path when dir is no state
// area's or volume's tree.
func (g *areaRegistry) fixedTarget(dir string) fixedTarget {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.fixedTargets[dir]
}

// forgetBelow drops every created directory below dir.
func (g *areaRegistry) forgetBelow(dir string) {
	g.mu.Lock()
	defer g.mu.Unlock()
	prefix := dir + string(filepath.Separator)
	for d := range g.created {
		if strings.HasPrefix(d, prefix) {
			delete(g.created, d)
			delete(g.fixedTargets, d)
		}
	}
}

func (g *areaRegistry) setOpen(ia *instanceAreas, open bool) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.open == nil {
		g.open = map[*instanceAreas]bool{}
	}
	if open {
		g.open[ia] = true
	} else {
		delete(g.open, ia)
	}
}

func (g *areaRegistry) openSets() []*instanceAreas {
	g.mu.Lock()
	defer g.mu.Unlock()
	out := make([]*instanceAreas, 0, len(g.open))
	for ia := range g.open {
		out = append(out, ia)
	}
	return out
}

// setsOf are the unfinished sets of instance iid.
func (g *areaRegistry) setsOf(iid string) []*instanceAreas {
	var out []*instanceAreas
	for _, ia := range g.openSets() {
		if ia.iid == iid {
			out = append(out, ia)
		}
	}
	return out
}

// pendingFor reports whether instance iid has copies waiting for their final
// push.
func (g *areaRegistry) pendingFor(iid string) bool {
	for _, ia := range g.setsOf(iid) {
		if ia.pending() {
			return true
		}
	}
	return false
}

// pendingSets are the sets waiting for their final push.
func (g *areaRegistry) pendingSets() []*instanceAreas {
	var out []*instanceAreas
	for _, ia := range g.openSets() {
		if ia.pending() {
			out = append(out, ia)
		}
	}
	return out
}

// instanceAreas is the working copies of one instance and their mounts.
// The final push (close) is made once the container writes no more; a push
// that fails keeps the copies open and the set pending, so a later close
// retries what is left.
type instanceAreas struct {
	iid, parent, key string
	copies           []*areasync.Copy
	// leases (per copy, nil for a shared area) keep the exclusive areas'
	// leases; roots and kinds name each copy for the sync state.
	leases []*areasync.LeaseKeeper
	roots  []string
	kinds  []string
	mounts []docker.Mount
	// vols (per copy, nil for an area that is no volume) are the volume
	// sides; volumeLost is set once a volume's lease is lost.
	vols       []*volumeCopy
	volumeLost atomic.Bool

	pushMu sync.Mutex // serializes close and abandon
	done   []bool     // per copy: closed, guarded by pushMu

	mu       sync.Mutex
	be       backend // the backend dockerID runs on
	dockerID string  // the instance's container, once known
	stopped  bool    // the container writes no more (stopped, killed or removed)
	failed   bool    // a final push failed or could not be made yet
	// pushFailed: a final push was made (close) and failed; unlike failed,
	// not set for a set whose container is not known to be stopped, which
	// was never pushed (markFailed).
	pushFailed bool
	finished   bool // every copy is closed (pushed or given up)
}

// setContainer records the instance's container id on backend be, once
// known ("" leaves the set as it is).
func (ia *instanceAreas) setContainer(be backend, id string) {
	ia.mu.Lock()
	defer ia.mu.Unlock()
	if id != "" {
		ia.be, ia.dockerID = be, id
	}
}

// containerOn is the instance's container and the backend it runs on
// (nil, "" while none is known).
func (ia *instanceAreas) containerOn() (backend, string) {
	ia.mu.Lock()
	defer ia.mu.Unlock()
	return ia.be, ia.dockerID
}

func (ia *instanceAreas) markStopped() {
	ia.mu.Lock()
	defer ia.mu.Unlock()
	ia.stopped = true
}

func (ia *instanceAreas) isStopped() bool {
	ia.mu.Lock()
	defer ia.mu.Unlock()
	return ia.stopped
}

// markFailed marks the set pending for a container not known to be
// stopped: no final push was made (and none may be until it is gone), so
// the set is not pushFailing.
func (ia *instanceAreas) markFailed() {
	ia.mu.Lock()
	defer ia.mu.Unlock()
	if !ia.finished {
		ia.failed = true
	}
}

func (ia *instanceAreas) pending() bool {
	ia.mu.Lock()
	defer ia.mu.Unlock()
	return ia.failed && !ia.finished
}

// pushFailing reports a set whose final push was made and failed, and is
// not finished yet: the container-level sync.final_push_failed. A set that
// is pending only because its container could not be stopped is not.
func (ia *instanceAreas) pushFailing() bool {
	ia.mu.Lock()
	defer ia.mu.Unlock()
	return ia.pushFailed && !ia.finished
}

func (ia *instanceAreas) isFinished() bool {
	ia.mu.Lock()
	defer ia.mu.Unlock()
	return ia.finished
}

// policyMounts is the mount policy (ADR-161 amendment): every mount must be
// a bind mount of a directory this runtime created itself below AreasDir (a
// copy's work/, a volume's vol/), at a target below /workspace -- or, for a
// state area's directory, at exactly the state_dir it was opened for, and
// for a volume's, at exactly its mount path. Anything else -- a
// host path such as /etc, a directory under AreasDir the runtime did not
// create, a path that climbs out, a state directory mounted elsewhere -- is
// refused before Docker is asked.
func (r *Runtime) policyMounts(mounts []docker.Mount) error {
	if len(mounts) == 0 {
		return nil
	}
	root := r.o.AreasDir
	if root == "" || !filepath.IsAbs(root) {
		return startRefusal{reason: ReasonMountRefused}
	}
	root = filepath.Clean(root)
	for _, m := range mounts {
		src := filepath.Clean(m.Source)
		rel, err := filepath.Rel(root, src)
		if m.Type != docker.MountTypeBind || src != m.Source || err != nil || rel == "." || rel == ".." ||
			strings.HasPrefix(rel, ".."+string(filepath.Separator)) || filepath.IsAbs(rel) || !r.areas.isCreated(src) ||
			!r.mountTargetAllowed(src, m.Target) {
			return startRefusal{reason: ReasonMountRefused}
		}
	}
	return nil
}

// mountTargetAllowed: a root's tree mounts below /workspace, a state area's
// tree at its own state_dir only, a volume's tree at its own mount path only.
func (r *Runtime) mountTargetAllowed(src, target string) bool {
	if path.Clean(target) != target {
		return false
	}
	if want := r.areas.fixedTarget(src); want.path != "" {
		if want.volume {
			return target == want.path && validVolumeMount(target)
		}
		return target == want.path && validStateDir(target)
	}
	return strings.HasPrefix(target, workspaceDir+"/")
}

// startRefusal is a start the runtime refused itself; reason is reported
// like a Docker reason. holderServer is, for volume_leased, the server id of
// the lease's holder (leaseHolderServer).
type startRefusal struct{ reason, holderServer string }

// leaseHolderServer is the server id of a volume lease's holder
// (<server id>/<owner id>): the part before the first slash, "" when the
// holder has no such part or it is not a short printable token. The rest
// (a container id, for a per-user volume also the user) is never reported.
func leaseHolderServer(holder string) string {
	id, _, ok := strings.Cut(holder, "/")
	if !ok || id == "" || len(id) > maxHolderServerID {
		return ""
	}
	for _, r := range id {
		if (r < 'a' || r > 'z') && (r < 'A' || r > 'Z') && (r < '0' || r > '9') && r != '_' && r != '-' && r != '.' {
			return ""
		}
	}
	return id
}

// maxHolderServerID bounds the server id leaseHolderServer reports.
const maxHolderServerID = 128

func (e startRefusal) Error() string { return "workload start refused: " + e.reason }

// openAreas opens and pulls the working copy of every area of instance iid
// (key of container parent) and returns them with their mounts. On failure
// the copies opened so far are closed again without a push and the error is
// a startRefusal.
func (r *Runtime) openAreas(ctx context.Context, iid, parent, key string, areas []InstanceArea) (*instanceAreas, error) {
	// A set of an earlier incarnation still waiting for its final push is
	// given up: the copies opened now continue from the same working trees
	// and push what it could not.
	r.abandonAreas(iid)
	ia := &instanceAreas{iid: iid, parent: parent, key: key}
	if !areaDirName.MatchString(iid) {
		return nil, startRefusal{reason: ReasonAreaSyncFailed}
	}
	owner := r.areaOwner(iid, areas)
	for _, a := range areas {
		if a.Kind == AreaKindVolume && !validInstanceArea(a) {
			// A document volume the gateway could not give an area (files
			// off, no storage server): never start without it.
			ia.done = make([]bool, len(ia.copies))
			ia.abandon()
			return nil, startRefusal{reason: ReasonVolumeUnavailable}
		}
		oc, err := r.openArea(ctx, iid, a, areas, owner, ia)
		if err != nil {
			slog.Warn("workload: area working copy could not be opened", "instance", iid, "area", a.AreaID, "code", areaErrorCode(err, oc.cp))
			oc.abort()
			ia.done = make([]bool, len(ia.copies))
			ia.abandon()
			return nil, openRefusal(a, err)
		}
		ia.copies = append(ia.copies, oc.cp)
		ia.leases = append(ia.leases, oc.lease)
		ia.roots = append(ia.roots, a.Root)
		ia.kinds = append(ia.kinds, a.Kind)
		ia.mounts = append(ia.mounts, oc.mount)
		ia.vols = append(ia.vols, oc.vol)
	}
	ia.done = make([]bool, len(ia.copies))
	sort.Slice(ia.mounts, func(i, j int) bool { return ia.mounts[i].Target < ia.mounts[j].Target })
	r.areas.setOpen(ia, true)
	for i, cp := range ia.copies {
		if ia.vols[i] != nil {
			r.wg.Add(1)
			go func() {
				defer r.wg.Done()
				r.runVolume(ia, i)
			}()
			continue // a volume pushes from its staging copy, in its own loop
		}
		if areas[i].Mode == areasync.ModeStartEnd {
			continue // pulled above; the push is Close's
		}
		r.wg.Add(1)
		go func() {
			defer r.wg.Done()
			cp.Run(r.ctx)
		}()
	}
	return ia, nil
}

// openRefusal is the start refusal of area a that could not be opened:
// another holder's lease is area_leased (volume_leased for a volume, with
// the holder's server id), any other failure area_sync_failed
// (volume_unavailable).
func openRefusal(a InstanceArea, err error) startRefusal {
	leased := errors.Is(err, areaclient.ErrLeased)
	switch {
	case a.Kind == AreaKindVolume && leased:
		refused := startRefusal{reason: ReasonVolumeLeased}
		if le, ok := errors.AsType[*areaclient.LeasedError](err); ok {
			refused.holderServer = leaseHolderServer(le.Holder)
		}
		return refused
	case a.Kind == AreaKindVolume:
		return startRefusal{reason: ReasonVolumeUnavailable}
	case leased:
		return startRefusal{reason: ReasonAreaLeased}
	}
	return startRefusal{reason: ReasonAreaSyncFailed}
}

// openedCopy is one area's working copy as openArea opened it: the copy, the
// lease keeper of an exclusive (state or volume) area, its mount and, for a
// volume, its volume side.
type openedCopy struct {
	cp    *areasync.Copy
	lease *areasync.LeaseKeeper
	mount docker.Mount
	vol   *volumeCopy
}

// abort closes what a failed openArea left open, without a push.
func (oc openedCopy) abort() {
	if oc.lease != nil {
		oc.lease.Stop()
	}
	if oc.cp != nil {
		_ = oc.cp.Abort()
	}
}

// areaErrorCode names a failure without a path or secret.
func areaErrorCode(err error, cp *areasync.Copy) string {
	if cp != nil {
		if code := cp.State().Error; code != "" {
			return code
		}
	}
	if errors.Is(err, areasync.ErrSpec) {
		return "sync.invalid_spec"
	}
	if errors.Is(err, areaclient.ErrLeased) {
		return ReasonAreaLeased
	}
	return areasync.CodeLocalIO
}

// areaOwner prepares the instance's directory and tries to give it the
// workspace owner of the areas (the template's workspace_uid:gid): the
// owner every working tree gets, or nil when the agent may not chown (it
// does not run as root), logged once as sync.chown_failed. Volumes have no
// workspace owner (their trees take the image's user, ownVolumes): a set of
// volumes only gets nil.
func (r *Runtime) areaOwner(iid string, areas []InstanceArea) *areasync.Owner {
	if len(areas) == 0 {
		return nil
	}
	dir := filepath.Join(r.o.AreasDir, iid)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil
	}
	first := slices.IndexFunc(areas, func(a InstanceArea) bool { return a.Kind != AreaKindVolume })
	if first < 0 {
		return nil
	}
	o := &areasync.Owner{UID: areas[first].WorkspaceUID, GID: areas[first].WorkspaceGID}
	probe := filepath.Join(dir, ".owner-probe")
	_ = os.Remove(probe)
	if err := os.Mkdir(probe, 0o700); err != nil {
		return nil
	}
	defer func() { _ = os.Remove(probe) }()
	if err := os.Lchown(probe, o.UID, o.GID); err != nil {
		if r.chownWarned.CompareAndSwap(false, true) {
			slog.Warn("workload: the area working copies keep the agent's own owner", "code", codeChownFailed)
		}
		return nil
	}
	return o
}

// openArea opens and pulls one area's working copy in
// <AreasDir>/<iid>/<area id>/ and returns it with its mount. A state area's
// lease is acquired (or taken over from an earlier run of the same holder)
// before the pull, and its epoch fences every append of the copy.
func (r *Runtime) openArea(ctx context.Context, iid string, a InstanceArea, all []InstanceArea, owner *areasync.Owner, ia *instanceAreas) (openedCopy, error) {
	dir, work, err := r.prepareAreaDir(ctx, iid, a, ia)
	if err != nil {
		return openedCopy{}, err
	}
	var oc openedCopy
	spec, target, err := r.areaCopySpec(a, all, owner, dir, &oc)
	if err != nil {
		return openedCopy{}, err
	}
	if oc.cp, err = areasync.Open(dir, spec, r.o.Now); err != nil {
		return oc, err
	}
	switch {
	case oc.vol != nil:
		if err := r.startVolumeCopy(ctx, iid, a, ia, dir, spec, &oc); err != nil {
			return oc, err
		}
	case oc.lease != nil:
		if err := startStateLease(ctx, iid, &oc); err != nil {
			return oc, err
		}
	}
	if err := retryUnavailable(ctx, func() error { return oc.cp.Pull(ctx) }); err != nil {
		return oc, err
	}
	if owner != nil {
		chownTree(work, owner, nil)
	}
	if err := r.mountArea(a, spec.ReadOnly, work, target, &oc); err != nil {
		return oc, err
	}
	return oc, nil
}

// prepareAreaDir makes the area's directory <AreasDir>/<iid>/<area id>/
// and its working tree work/ in it, after taking a per-user instance's
// volume over from an earlier instance of the same user.
func (r *Runtime) prepareAreaDir(ctx context.Context, iid string, a InstanceArea, ia *instanceAreas) (dir, work string, err error) {
	if a.Kind == AreaKindVolume && ia.parent != "" {
		r.takeOverVolume(ctx, iid, ia.parent, a.AreaID)
	}
	dir = filepath.Join(r.o.AreasDir, iid, a.AreaID)
	work = filepath.Join(dir, "work")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return "", "", err
	}
	if err := os.Mkdir(work, 0o755); err != nil && !errors.Is(err, fs.ErrExist) {
		return "", "", err
	}
	if fi, err := os.Lstat(work); err != nil || !fi.IsDir() {
		return "", "", errors.New("wlrt: the working tree is not a directory")
	}
	return dir, work, nil
}

// areaCopySpec builds the working copy spec of area a and the path it is
// mounted at; an exclusive (state or volume) area gets its lease keeper in
// oc, whose epoch fences the copy's appends, and a volume its volume side.
func (r *Runtime) areaCopySpec(a InstanceArea, all []InstanceArea, owner *areasync.Owner, dir string, oc *openedCopy) (areasync.Spec, string, error) {
	dek, _ := base64.StdEncoding.DecodeString(a.DEK)
	keys, err := areacrypt.Derive(a.AreaID, dek)
	if err != nil {
		return areasync.Spec{}, "", err
	}
	spec := areasync.Spec{
		AreaID: a.AreaID, Root: a.Root, ReadOnly: a.Access == areaAccessRO, Keys: keys,
		Mode: a.Mode, IntervalSeconds: a.IntervalSeconds, Writer: a.Writer, Owner: owner,
	}
	target := workspaceDir + a.Root
	switch a.Kind {
	case AreaKindState, AreaKindVolume:
		target = a.MountPath
		oc.lease = areasync.NewLeaseKeeper(a.LeaseHolder, areaLeaseTTL, areaLeaseRenew)
		spec.Epoch = oc.lease.Epoch
	default:
		spec.Exclude = nestedRoots(a.Root, all)
	}
	if a.Kind == AreaKindVolume {
		spec.Owner, spec.NoDefaultIgnores = nil, true
		// A volume keeps its modes, and its owners where the agent may
		// chown (ADR-191).
		spec.KeepModes, spec.KeepOwners = true, canChown()
		oc.vol = newVolumeCopy(dir, a)
		oc.vol.keepOwners = spec.KeepOwners
		// A volume's lapsed lease ends the run: never taken back.
		oc.lease.NoRegain = true
	}
	if spec.Writer == "" {
		spec.Writer = "agent"
	}
	for _, t := range a.Targets {
		spec.Targets = append(spec.Targets, areaclient.Target{BaseURL: strings.TrimSuffix(t.BaseURL, "/"), ServerName: t.ServerName, Secret: a.Secret, TLS: t.TLS})
	}
	if relay, ok := r.relayTarget(a); ok {
		spec.Relay, spec.RelayClient = []areaclient.Target{relay}, noRedirectClient(r.o.GatewayClient)
	}
	return spec, target, nil
}

// startVolumeCopy acquires the lease of the volume copy oc.cp opened in dir,
// drops a kept copy that predates an admin restore of the area, and opens
// the volume's tree.
func (r *Runtime) startVolumeCopy(ctx context.Context, iid string, a InstanceArea, ia *instanceAreas, dir string, spec areasync.Spec, oc *openedCopy) error {
	// The lease goes through whichever copy is current: a kept copy
	// dropped below is replaced by a fresh one under the same lease.
	leaser := &copyLeaser{}
	leaser.set(oc.cp)
	oc.lease.OnLost = func() {
		leaser.get().LeaseLost()
		slog.Warn("workload: the lease of a volume was lost: its container is stopped", "instance", iid, "volume", a.VolumeName, "code", ReasonVolumeLeaseLost)
		if ia.markVolumeLeaseLost() {
			r.post(func() { r.volumeStop(ia, ReasonVolumeLeaseLost) })
		}
	}
	// The volume's previous holder may still be making its final push (a
	// container moved from another server): its lease is released or
	// runs out within the window; a holder that stays is volume_leased.
	if err := retryLeased(ctx, func() error { return oc.lease.Start(ctx, leaser) }); err != nil {
		return err
	}
	if err := r.dropRestoredKeptCopy(ctx, iid, dir, spec, oc, leaser); err != nil {
		return err
	}
	return openVolumeTree(oc.vol)
}

// dropRestoredKeptCopy reads the area's newest restored mark, with the
// volume's lease held, and replaces a kept copy that has not seen it by a
// fresh one (oc.cp, through leaser).
func (r *Runtime) dropRestoredKeptCopy(ctx context.Context, iid, dir string, spec areasync.Spec, oc *openedCopy, leaser *copyLeaser) error {
	// With the lease held no restore can run: the newest restored mark is
	// the one this copy starts from, and a kept copy later records it.
	// Read only now, under the lease, it also sees a restore that ran
	// while this start waited for the lease.
	var marks []areaclient.Snapshot
	if err := retryUnavailable(ctx, func() (err error) {
		marks, err = areasync.ReadSnapshots(ctx, spec)
		return err
	}); err != nil {
		return err
	}
	restored := restoredGen(marks)
	if seen, ok := keptCopySeen(dir); ok && restored > seen {
		_ = oc.cp.Abort()
		if err := resetVolumeDir(dir); err != nil {
			return err
		}
		var err error
		if oc.cp, err = areasync.Open(dir, spec, r.o.Now); err != nil {
			return err
		}
		leaser.set(oc.cp)
		oc.vol.setProblem(codeVolumeRetainedDropped)
		slog.Warn("workload: a kept volume copy predates an admin restore of its area and is dropped instead of merged", "instance", iid, "seen_generation", seen, "restored_generation", restored, "code", codeVolumeRetainedDropped)
	}
	oc.vol.seenRestored = restored
	return nil
}

// startStateLease acquires the lease of the state area copy oc.cp: a lost
// lease stops its pushes until it is taken again.
func startStateLease(ctx context.Context, iid string, oc *openedCopy) error {
	oc.lease.OnLost = func() {
		oc.cp.LeaseLost()
		slog.Warn("workload: the lease of an instance's state area was lost: it pushes no more until it is taken again", "instance", iid, "code", areasync.CodeLeaseLost)
	}
	oc.lease.OnRegained = func(ctx context.Context, epoch uint64) error {
		err := oc.cp.LeaseRegained(ctx, func() bool { return oc.lease.HeldAt(epoch) })
		if err == nil {
			slog.Info("workload: the lease of an instance's state area was taken again: it pushes again", "instance", iid)
		}
		return err
	}
	return retryUnavailable(ctx, func() error { return oc.lease.Start(ctx, oc.cp) })
}

// mountArea registers the pulled copy's tree with the runtime's area dirs
// and sets oc's mount at target: a volume's own tree, into which the
// restored state goes first, or the working tree work.
func (r *Runtime) mountArea(a InstanceArea, readOnly bool, work, target string, oc *openedCopy) error {
	switch a.Kind {
	case AreaKindVolume:
		// The restored state goes into the tree the container sees.
		if err := mirrorTree(oc.vol.work, oc.vol.vol, oc.vol.keepOwners); err != nil {
			return err
		}
		// Marked from the open on: should the agent or the host die while
		// the container runs, the next agent process keeps the directory
		// past the grace period, whatever was written since the last push.
		// Only a clean final close unmarks it (closeVolume).
		oc.vol.retain()
		r.areas.addFixed(oc.vol.vol, target, true)
		oc.mount = docker.Mount{Type: docker.MountTypeBind, Source: oc.vol.vol, Target: target}
		return nil
	case AreaKindState:
		r.areas.addFixed(work, target, false)
	default:
		r.areas.addCreated(work)
	}
	oc.mount = docker.Mount{Type: docker.MountTypeBind, Source: work, Target: target, ReadOnly: readOnly}
	return nil
}

// retryUnavailable runs op (the first pull of a copy, or its lease
// acquire), retrying within areaPullWindow while the area is unavailable
// (areaclient.ErrUnavailable: a refused key the storage server does not know
// yet, or no way through right now). Any other error, and the last one once
// the window is over, is returned.
func retryUnavailable(ctx context.Context, op func() error) error {
	deadline := time.Now().Add(areaPullWindow)
	wait := areaPullFirstWait
	for {
		err := op()
		if err == nil || !errors.Is(err, areaclient.ErrUnavailable) || time.Now().Add(wait).After(deadline) {
			return err
		}
		t := time.NewTimer(wait)
		select {
		case <-ctx.Done():
			t.Stop()
			return err
		case <-t.C:
		}
		wait = min(wait*2, areaPullMaxWait)
	}
}

// volumeLeasedWindow bounds how long a volume's start waits for another
// holder's lease (areaclient.ErrLeased) to be released or to run out: the
// previous run of a moved container, still making its final push. Longer
// than the lease's TTL, so an instance that died without a release is
// waited out too; a holder that is still there after it is volume_leased.
var volumeLeasedWindow = 2 * areaLeaseTTL

// retryLeased is retryUnavailable that also retries a lease another holder
// has (areaclient.ErrLeased), within volumeLeasedWindow.
func retryLeased(ctx context.Context, op func() error) error {
	start := time.Now()
	wait := areaPullFirstWait
	for {
		err := op()
		var window time.Duration
		switch {
		case errors.Is(err, areaclient.ErrLeased):
			window = volumeLeasedWindow
		case errors.Is(err, areaclient.ErrUnavailable):
			window = areaPullWindow
		default:
			return err
		}
		if time.Since(start)+wait > window {
			return err
		}
		t := time.NewTimer(wait)
		select {
		case <-ctx.Done():
			t.Stop()
			return err
		case <-t.C:
		}
		wait = min(wait*2, areaPullMaxWait)
	}
}

// restoredGen is the generation of the newest "restored" mark in marks (0
// when there is none, or the storage server issues no generations). Since
// 0.41.1 the store keeps a superseded restore as an auto mark that is still
// in the "restored" state with its old generation; the newest restore's
// generation is higher, so the maximum over the state (not over named marks
// only) still names the newest restore, and the store never thins that
// mark at its limit.
func restoredGen(marks []areaclient.Snapshot) uint64 {
	var g uint64
	for _, m := range marks {
		if m.State == areaclient.SnapshotRestored && m.Gen > g {
			g = m.Gen
		}
	}
	return g
}

// keptCopySeen reads the marker of a kept volume working copy in dir
// (retainedMarker): the copy holds changes its run never pushed, and the
// start would merge them into the area. The marker records the generation of
// the newest "restored" mark the copy saw when it was opened. When the area
// has a restored mark the copy did not see (a higher generation: an admin
// restored the area since, even to the very state the copy started from),
// merging would push the pre-restore state on top of the restore and defeat
// it: the start drops the copy and pulls the restored state afresh. A copy
// opened after the restore saw its mark and keeps its changes. ok is false
// without a kept copy, and for a marker without a generation (an older,
// empty one), which cannot be judged and keeps the copy.
func keptCopySeen(dir string) (seen uint64, ok bool) {
	raw, err := os.ReadFile(filepath.Join(dir, retainedMarker))
	if err != nil {
		return 0, false
	}
	seen, err = strconv.ParseUint(strings.TrimSpace(string(raw)), 10, 64)
	return seen, err == nil
}

// resetVolumeDir drops the kept working copy in dir (its trees, its index
// and its marker) and leaves an empty work/ tree for a fresh copy.
func resetVolumeDir(dir string) error {
	if err := os.RemoveAll(dir); err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Join(dir, "work"), 0o700); err != nil {
		return err
	}
	return os.Chmod(filepath.Join(dir, "work"), 0o755)
}

// copyLeaser is the areasync.Leaser of a volume's lease: the copy it goes
// through can be replaced (a dropped kept copy) while the lease is held.
type copyLeaser struct{ cp atomic.Pointer[areasync.Copy] }

func (l *copyLeaser) set(cp *areasync.Copy) { l.cp.Store(cp) }
func (l *copyLeaser) get() *areasync.Copy   { return l.cp.Load() }

func (l *copyLeaser) Acquire(ctx context.Context, holder string, ttl time.Duration) (areaclient.Lease, error) {
	return l.get().Acquire(ctx, holder, ttl)
}

func (l *copyLeaser) Renew(ctx context.Context, epoch uint64) (time.Time, error) {
	return l.get().Renew(ctx, epoch)
}

func (l *copyLeaser) Release(ctx context.Context, epoch uint64) error {
	return l.get().Release(ctx, epoch)
}

func (l *copyLeaser) Lease(ctx context.Context) (areaclient.Lease, error) { return l.get().Lease(ctx) }

// relayTarget is the gateway relay of a: its path below the agent's own
// gateway URL, with the agent's gateway client. false without a relay path
// or a gateway client.
func (r *Runtime) relayTarget(a InstanceArea) (areaclient.Target, bool) {
	if a.RelayURL == "" || r.o.GatewayURL == "" || r.o.GatewayClient == nil {
		return areaclient.Target{}, false
	}
	base := strings.TrimRight(r.o.GatewayURL, "/") + a.RelayURL
	return areaclient.Target{BaseURL: base, Secret: a.Secret, TLS: strings.HasPrefix(base, "https://"), Relay: true}, true
}

// noRedirectClient is c without redirects (the bearer stays on the
// gateway) and without a whole-request timeout (a subscription is a
// long-lived response).
func noRedirectClient(c *http.Client) *http.Client {
	out := *c
	out.Timeout = 0
	out.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	return &out
}

// nestedRoots are the roots of all that lie inside root, as paths of root's
// area: the mount points of the nested areas, which root's copy must never
// sync.
func nestedRoots(root string, all []InstanceArea) []string {
	var out []string
	for _, b := range all {
		if b.Kind != "" {
			continue // the state area is mounted outside /workspace
		}
		if rest, ok := strings.CutPrefix(b.Root, root+"/"); ok {
			out = append(out, "/"+rest)
		}
	}
	return out
}

// chownTree gives every entry of the tree at dir the owner (links
// themselves, never their targets) but the names in keep (slash-separated,
// relative to dir), through an os.Root so nothing outside the tree is
// touched. Failures are ignored: the agent checked it may chown.
func chownTree(dir string, o *areasync.Owner, keep map[string]bool) {
	root, err := os.OpenRoot(dir)
	if err != nil {
		return
	}
	defer func() { _ = root.Close() }()
	_ = fs.WalkDir(root.FS(), ".", func(name string, _ fs.DirEntry, err error) error {
		if err == nil && !keep[name] {
			_ = root.Lchown(name, o.UID, o.GID)
		}
		return nil
	})
}

// close makes the final push of every copy not closed yet and closes it;
// true when every copy is closed. A copy whose push fails stays open for
// the next try, and the set is pending. Problems are logged by code, never
// by path.
func (ia *instanceAreas) close(ctx context.Context) bool {
	ia.stopVolumeLoops()
	ia.pushMu.Lock()
	defer ia.pushMu.Unlock()
	all := true
	for i, cp := range ia.copies {
		if !ia.closeCopyLocked(ctx, i, cp) {
			all = false
		}
	}
	ia.mu.Lock()
	defer ia.mu.Unlock()
	ia.finished = all
	ia.failed, ia.pushFailed = !all, !all
	return all
}

// closeCopyLocked makes the final push of copy i (cp), with pushMu held,
// unless it is done already; false when the push failed and the copy stays
// pending.
func (ia *instanceAreas) closeCopyLocked(ctx context.Context, i int, cp *areasync.Copy) bool {
	if ia.done[i] {
		return true
	}
	if ia.vol(i) != nil {
		if handled, ok := ia.closeVolumeCopyLocked(ctx, i, cp); handled {
			return ok
		}
	}
	if ia.stateLeaseGone(i) {
		ia.giveUpState(i, cp)
		return true
	}
	if err := cp.Close(ctx); err != nil {
		if ia.stateLeaseGone(i) { // lost for good while it pushed
			ia.giveUpState(i, cp)
			return true
		}
		slog.Warn("workload: final push of an area working copy failed", "instance", ia.iid, "code", codeFinalPushFailed, "cause", areaErrorCode(err, cp))
		return false
	}
	ia.done[i] = true
	if l := ia.lease(i); l != nil {
		// After the final push: the next run acquires it afresh.
		if err := l.Release(ctx); err != nil {
			slog.Info("workload: the lease of an instance's state area was not released; it runs out", "instance", ia.iid, "code", areasync.CodeStorageUnavailable)
		}
	}
	return true
}

// closeVolumeCopyLocked makes the final push of volume copy i (cp) from its
// tree, with pushMu held. handled is false when the copy's own close is
// still to come; ok is false when the push failed.
func (ia *instanceAreas) closeVolumeCopyLocked(ctx context.Context, i int, cp *areasync.Copy) (handled, ok bool) {
	gone, err := ia.closeVolume(ctx, i)
	if gone {
		ia.done[i] = true
		ia.lease(i).Stop()
		return true, true
	}
	if err != nil {
		// Kept past the grace period, also across a restart of the
		// agent: a later try, or the next start, pushes it. The
		// marker stays until a clean final close.
		ia.vol(i).retain()
		slog.Warn("workload: final push of a volume failed", "instance", ia.iid, "code", codeFinalPushFailed, "cause", areaErrorCode(err, cp))
		return true, false
	}
	return false, true
}

// stateLeaseGone reports whether copy i is a state area whose lease is lost
// for good (someone else ended or took it): its pushes are fenced, so a
// final push can never be made.
func (ia *instanceAreas) stateLeaseGone(i int) bool {
	l := ia.lease(i)
	return l != nil && ia.vol(i) == nil && closed(l.Lost())
}

// giveUpState closes state copy i whose lease is lost for good without a
// push, as closeVolume does with a volume's: what it held stays in the
// working tree until the grace period, and the set is not left pending
// (final_push_failed) for a push that cannot succeed.
func (ia *instanceAreas) giveUpState(i int, cp *areasync.Copy) {
	_ = cp.Abort()
	ia.done[i] = true
	ia.lease(i).Stop()
	slog.Warn("workload: the lease of an instance's state area was lost for good: its final push is given up", "instance", ia.iid, "code", areasync.CodeLeaseLost)
}

// lease is copy i's lease keeper, nil for a shared area.
func (ia *instanceAreas) lease(i int) *areasync.LeaseKeeper {
	if i < len(ia.leases) {
		return ia.leases[i]
	}
	return nil
}

// stopLeases ends the renewal of every lease still kept, without releasing
// it: copies that could not push keep their lease until it runs out, and a
// later run of the same holder takes it over.
func (ia *instanceAreas) stopLeases() {
	for _, l := range ia.leases {
		if l != nil {
			l.Stop()
		}
	}
}

// abandon closes every copy not closed yet without a push: what it held
// stays in the working tree only (a volume's is kept past the grace period,
// retain, when it holds changes its area lacks). Their leases are not
// released.
func (ia *instanceAreas) abandon() { ia.giveUp(context.Background(), false) }

// giveUp is abandon; with release set the leases still held are released
// (ctx bounds that), so another instance can take them at once.
func (ia *instanceAreas) giveUp(ctx context.Context, release bool) {
	ia.stopVolumeLoops()
	ia.pushMu.Lock()
	defer ia.pushMu.Unlock()
	for i, cp := range ia.copies {
		if !ia.done[i] {
			v := ia.vol(i)
			unpushed := v != nil && v.unpushed(cp)
			_ = cp.Abort()
			if v != nil {
				v.keepIf(unpushed)
			}
			ia.done[i] = true
		}
	}
	for _, l := range ia.leases {
		switch {
		case l == nil:
		case release:
			_ = l.Release(ctx)
		default:
			l.Stop()
		}
	}
	ia.mu.Lock()
	defer ia.mu.Unlock()
	ia.finished, ia.failed, ia.pushFailed = true, false, false
}

// holdsVolume reports whether the set has a volume of area areaID.
func (ia *instanceAreas) holdsVolume(areaID string) bool {
	for i, v := range ia.vols {
		if v != nil && i < len(ia.copies) && filepath.Base(v.dir()) == areaID {
			return true
		}
	}
	return false
}

// closeAreas makes ia's final push once its container writes no more
// (stopped), bounded by areaFinalPushTimeout, and drops the set from the
// registry when it succeeded. Otherwise -- a push that failed, or a
// container not known to be stopped, which is never pushed past -- the set
// stays registered and pending: retryAreas tries again in the background,
// and closeAllAreas once more when the agent stops.
func (r *Runtime) closeAreas(ctx context.Context, ia *instanceAreas, stopped bool) {
	if ia == nil {
		return
	}
	if stopped {
		ia.markStopped()
		pctx, cancel := context.WithTimeout(ctx, areaFinalPushTimeout)
		ok := ia.close(pctx)
		cancel()
		if ok {
			r.areas.setOpen(ia, false)
			return
		}
	} else {
		ia.markFailed()
	}
	r.retryAreas(ia)
}

// retryAreas retries ia's final push with backoff off the owner, until it
// succeeds, the set is given up (abandonAreas) or the agent stops. A
// container not known to be stopped is removed first. The caller holds a
// count of r.wg.
func (r *Runtime) retryAreas(ia *instanceAreas) {
	if r.ctx.Err() != nil {
		return // the agent stops: closeAllAreas makes the last try
	}
	r.wg.Add(1)
	go func() {
		defer r.wg.Done()
		wait := areaRetryFirst
		for {
			t := time.NewTimer(wait)
			select {
			case <-r.ctx.Done():
				t.Stop()
				return
			case <-t.C:
			}
			wait = min(wait*2, areaRetryMax)
			if ia.isFinished() {
				return
			}
			if !ia.isStopped() && !r.removeForPush(r.ctx, ia) {
				continue
			}
			ctx, cancel := context.WithTimeout(r.ctx, areaFinalPushTimeout)
			ok := ia.close(ctx)
			cancel()
			if ok {
				r.areas.setOpen(ia, false)
				r.post(r.publish)
				return
			}
		}
	}()
}

// removeForPush makes sure ia's container writes no more before a push:
// it is removed (force, which kills it). true when it is gone.
func (r *Runtime) removeForPush(ctx context.Context, ia *instanceAreas) bool {
	ia.stopVolumeLoops()
	if be, id := ia.containerOn(); id != "" {
		if err := be.Remove(ctx, id); err != nil && docker.ReasonOf(err) != docker.ReasonNotFound {
			return false
		}
	}
	ia.markStopped()
	return true
}

// abandonAreas gives up every unfinished set of instance iid (off the
// owner): the copies close without a push.
func (r *Runtime) abandonAreas(iid string) {
	for _, ia := range r.areas.setsOf(iid) {
		ia.abandon()
		r.areas.setOpen(ia, false)
	}
}

// dropAreas closes the copies of a start whose result came too late (a newer
// pipeline owns the instance now), off the owner. A container the start
// made is removed first, so nothing writes while they push.
func (r *Runtime) dropAreas(ia *instanceAreas, be backend, dockerID string) {
	if ia == nil {
		return
	}
	ia.setContainer(be, dockerID)
	r.wg.Add(1)
	go func() {
		defer r.wg.Done()
		r.closeAreas(r.ctx, ia, r.removeForPush(r.ctx, ia))
	}()
}

// closeAllAreas makes the final push of every unfinished set when the agent
// stops, bounded by areaShutdownTimeout. The containers of running instances
// are stopped first (killed when the stop fails), so nothing writes while
// their copies push; the next agent removes them at adoption anyway. A
// container that can be neither stopped nor killed is not pushed past.
func (r *Runtime) closeAllAreas() {
	sets := r.areas.openSets()
	if len(sets) == 0 {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), areaShutdownTimeout)
	defer cancel()
	var wg sync.WaitGroup
	for _, ia := range sets {
		wg.Go(func() {
			ia.stopVolumeLoops()
			if !ia.isStopped() {
				if be, id := ia.containerOn(); id != "" && !stopOrKill(ctx, be, id) {
					slog.Warn("workload: an instance's container could not be stopped: its working copies were not pushed", "instance", ia.iid, "code", codeFinalPushFailed)
					return
				}
				ia.markStopped()
			}
			if ia.close(ctx) {
				r.areas.setOpen(ia, false)
			}
		})
	}
	wg.Wait()
	for _, ia := range sets {
		ia.stopLeases()
	}
}

// stopOrKill stops container id with grace, or kills it when the stop
// fails; true when it writes no more.
func stopOrKill(ctx context.Context, d backend, id string) bool {
	err := d.Stop(ctx, id, stopGrace)
	if err == nil || docker.ReasonOf(err) == docker.ReasonNotFound {
		return true
	}
	err = d.Kill(ctx, id)
	return err == nil || docker.ReasonOf(err) == docker.ReasonNotFound
}

// ---- the grace delete (owner side) ----

// areaDir is the owner's view of one instance directory below AreasDir: the
// grace timer that deletes it, or the deletion in flight (deleting closes
// once it is done).
type areaDir struct {
	timer    *tref
	deleting chan struct{}
}

// claimAreaDir is called when instance iid is created with areas: a pending
// grace delete is cancelled (the working copies are reused). The answer is
// the deletion in flight to wait for before opening, nil when none.
func (r *Runtime) claimAreaDir(iid string) <-chan struct{} {
	d := r.areaDirs[iid]
	if d == nil {
		return nil
	}
	r.cancel(&d.timer)
	if d.deleting == nil {
		delete(r.areaDirs, iid)
		return nil
	}
	return d.deleting
}

// keepAreaDir cancels the grace delete of iid's directory that has not
// begun (a container of the document still holds volumes there); a
// deletion in flight is waited for by the next start (claimAreaDir).
func (r *Runtime) keepAreaDir(iid string) {
	d := r.areaDirs[iid]
	if d == nil || d.deleting != nil {
		return
	}
	r.cancel(&d.timer)
	delete(r.areaDirs, iid)
}

// scheduleAreaDelete starts the grace period of instance iid's directory.
func (r *Runtime) scheduleAreaDelete(iid string) {
	if r.o.AreasDir == "" {
		return
	}
	d := r.areaDirs[iid]
	if d == nil {
		d = &areaDir{}
		r.areaDirs[iid] = d
	}
	if d.deleting != nil {
		return
	}
	r.cancel(&d.timer)
	d.timer = r.after(r.o.AreaGrace, func() {
		d.timer = nil
		r.deleteAreaDir(iid, d)
	})
}

// deleteAreaDir removes instance iid's directory off the owner, unless the
// instance came back meanwhile.
func (r *Runtime) deleteAreaDir(iid string, d *areaDir) {
	if r.areaDirs[iid] != d || r.ctrs[iid] != nil {
		return
	}
	done := make(chan struct{})
	d.deleting = done
	root, keep := r.o.AreasDir, r.retainPolicy(iid)
	r.wg.Add(1)
	go func() {
		defer r.wg.Done()
		// Copies still waiting for their final push are given up now: the
		// grace period was their time.
		r.abandonAreas(iid)
		// The trees leave the mount allowlist before they go, so no start
		// can mount one that is being deleted.
		r.areas.forgetBelow(filepath.Join(root, iid))
		unlock := r.areas.lockDir(iid)
		kept, err := removeInstanceDir(root, iid, keep)
		unlock()
		if err != nil {
			slog.Warn("workload: an instance's area working copies could not be deleted", "instance", iid, "code", areasync.CodeLocalIO)
		}
		if kept {
			slog.Warn("workload: a volume with unpushed changes is kept past the grace period", "instance", iid, "code", codeVolumeRetained)
		}
		close(done)
		r.post(func() {
			if r.areaDirs[iid] == d {
				delete(r.areaDirs, iid)
			}
			r.publish()
		})
	}()
}

// removeInstanceDir deletes <root>/<iid> with everything below it. The
// directories of a read-only copy are mode 0555, so every directory is made
// writable first. Everything goes through an os.Root on root, so nothing
// outside AreasDir is touched: the descriptor chmod never follows a link,
// and the r.Chmod fallback (for a directory it cannot open) follows a final
// symlink only inside the os.Root, so a link swapped in can at most change
// the mode of another directory below AreasDir.
//
// With keepRetained, an area directory holding retainedMarker (a volume
// with unpushed changes) is left, and with it the instance directory; kept
// reports that.
func removeInstanceDir(root, iid string, keep retainKeep) (kept bool, err error) {
	r, err := os.OpenRoot(root)
	if err != nil {
		return false, err
	}
	defer func() { _ = r.Close() }()
	remove := func(name string) error {
		_ = fs.WalkDir(r.FS(), name, func(name string, d fs.DirEntry, err error) error {
			if err == nil && d.IsDir() {
				// By descriptor, so a swapped-in link is not followed. A
				// directory that is not readable (mode 0300, 0000) cannot be
				// opened that way: the os.Root chmod makes it writable. It
				// follows a final symlink, but only to a target inside the
				// root (AreasDir), never out of it.
				if err := areasync.ChmodDir(r, name, 0o700); errors.Is(err, fs.ErrPermission) {
					_ = r.Chmod(name, 0o700)
				}
			}
			return nil
		})
		return r.RemoveAll(name)
	}
	if keep == nil {
		return false, remove(iid)
	}
	entries, err := fs.ReadDir(r.FS(), iid)
	if err != nil {
		return false, remove(iid)
	}
	var errs []error
	for _, e := range entries {
		name := path.Join(iid, e.Name())
		if fi, err := r.Lstat(path.Join(name, retainedMarker)); e.IsDir() && err == nil && keep(e.Name(), fi.ModTime()) {
			kept = true
			continue
		}
		errs = append(errs, remove(name))
	}
	if !kept {
		errs = append(errs, r.Remove(iid))
	}
	return kept, errors.Join(errs...)
}

// definitionOf is the definition id of instance directory iid: the
// container id itself, or the part before "-u-<key>" of an instance's.
func definitionOf(iid string) string {
	if loc := instanceNameRe.FindStringIndex(iid); loc != nil {
		return iid[:loc[0]]
	}
	return iid
}

// retainKeep decides, at a grace delete, whether one retained volume
// directory stays: by its area id and when it was marked.
type retainKeep func(areaID string, marked time.Time) bool

// retainPolicy is which retained volume directories below iid stay (on the
// owner): none once the definition they belong to left the document; else
// those marked less than volumeRetainMax ago whose area the document still
// lists among the definition's live volume areas (VolumeAreaIDs -- every
// area when the gateway sends no list). Before the first document only the
// age counts.
func (r *Runtime) retainPolicy(iid string) retainKeep {
	now := r.clk.Now()
	young := func(_ string, marked time.Time) bool { return now.Sub(marked) < volumeRetainMax }
	if !r.applied {
		return young
	}
	c := r.ctrs[definitionOf(iid)]
	if c == nil || c.removed {
		return func(string, time.Time) bool { return false }
	}
	if c.spec.VolumeAreaIDs == nil {
		return young
	}
	live := make(map[string]bool, len(c.spec.VolumeAreaIDs))
	for _, id := range c.spec.VolumeAreaIDs {
		live[id] = true
	}
	return func(areaID string, marked time.Time) bool { return live[areaID] && young(areaID, marked) }
}

// sweepRetained gives the grace period to every directory a stopped
// instance left whose retained volumes are not all wanted any more
// (retainPolicy): at each document, when a definition is forgotten, and
// every retainSweepInterval (the age cap). A directory with a delete
// already pending is left to it (on the owner).
func (r *Runtime) sweepRetained() {
	for _, iid := range leftoverAreaDirs(r.o.AreasDir) {
		if r.ctrs[iid] != nil {
			continue
		}
		if d := r.areaDirs[iid]; d != nil && (d.timer != nil || d.deleting != nil) {
			continue
		}
		if retainedUnwanted(filepath.Join(r.o.AreasDir, iid), r.retainPolicy(iid)) {
			r.scheduleAreaDelete(iid)
		}
	}
}

// retainedUnwanted reports whether instance directory dir holds a retained
// volume directory keep would not keep.
func retainedUnwanted(dir string, keep retainKeep) bool {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return false
	}
	for _, e := range entries {
		fi, err := os.Lstat(filepath.Join(dir, e.Name(), retainedMarker))
		if e.IsDir() && err == nil && !keep(e.Name(), fi.ModTime()) {
			return true
		}
	}
	return false
}

// leftoverAreaDirs lists the instance directories a previous agent process
// left below dir: they get the grace period like any stopped instance's (a
// container of the document that still has volumes keeps its own,
// keepAreaDir). Only a directory of an instance's name that holds nothing
// but area directories counts: anything else below dir is not the agent's.
func leftoverAreaDirs(dir string) []string {
	if dir == "" {
		return nil
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil
	}
	var out []string
	for _, e := range entries {
		if e.IsDir() && areaDirName.MatchString(e.Name()) && onlyAreaDirs(filepath.Join(dir, e.Name())) {
			out = append(out, e.Name())
		}
	}
	return out
}

// onlyAreaDirs reports whether dir holds at least one entry and every one
// is a directory named by an area id.
func onlyAreaDirs(dir string) bool {
	entries, err := os.ReadDir(dir)
	if err != nil || len(entries) == 0 {
		return false
	}
	for _, e := range entries {
		if !e.IsDir() || !areaIDRe.MatchString(e.Name()) {
			return false
		}
	}
	return true
}

// ---- the sync state (GET /c/<id>/u/<key>/areas) ----

// AreaSyncState is one working copy's sync state as the router answers it:
// its root ("" with Kind state for the state area), the effective mode, the
// path it reached the area by (direct or relay), the measured round-trip
// time, the local changes not pushed yet, the last push and pull (null
// before the first), the conflict copies made, whether no target can be
// reached (paused) and the problem the last operation reported. It carries
// no name or path of the area's content.
type AreaSyncState struct {
	Root         string     `json:"root"`
	Kind         string     `json:"kind,omitempty"`
	Mode         string     `json:"mode"`
	Path         string     `json:"path"`
	RTTMillis    int        `json:"rtt_ms"`
	PendingLocal int        `json:"pending_local"`
	LastPush     *time.Time `json:"last_push"`
	LastPull     *time.Time `json:"last_pull"`
	Conflicts    int        `json:"conflicts"`
	Paused       bool       `json:"paused"`
	Error        string     `json:"error"`
}

// states lists the sync state of every copy of the set, in the order the
// gateway sent the areas.
func (ia *instanceAreas) states() []AreaSyncState {
	out := make([]AreaSyncState, 0, len(ia.copies))
	for i, cp := range ia.copies {
		st := cp.State()
		if v := ia.vol(i); v != nil && v.Problem() != "" {
			st.Error = v.Problem() // the volume's own problem comes first
		}
		out = append(out, AreaSyncState{
			Root: ia.roots[i], Kind: ia.kinds[i], Mode: st.Mode, Path: st.Path, RTTMillis: st.RTTMillis,
			PendingLocal: st.PendingLocal, LastPush: timeOrNil(st.LastPush), LastPull: timeOrNil(st.LastPull),
			Conflicts: st.Conflicts, Paused: st.Paused, Error: st.Error,
		})
	}
	return out
}

func timeOrNil(t time.Time) *time.Time {
	if t.IsZero() {
		return nil
	}
	u := t.UTC()
	return &u
}

// InstanceAreaStates is the sync state of the working copies of instance
// key of container id: empty for an instance without areas (or whose
// copies are still being opened), ErrNotFound when there is no such
// instance. It never creates an instance.
func (r *Runtime) InstanceAreaStates(_ context.Context, id, key string) ([]AreaSyncState, error) {
	iid := InstanceID(id, key)
	var ia *instanceAreas
	found := false
	if !r.call(func() {
		c := r.ctrs[iid]
		if c == nil || c.parent != id {
			return
		}
		found, ia = true, c.areaSet
	}) {
		return nil, ErrUnavailable{Reason: ReasonAgentOffline}
	}
	if !found {
		return nil, ErrNotFound
	}
	if ia == nil {
		return []AreaSyncState{}, nil
	}
	return ia.states(), nil
}
