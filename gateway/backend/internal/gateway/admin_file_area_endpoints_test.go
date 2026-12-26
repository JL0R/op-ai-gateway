// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package gateway

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"op-ai-gateway/internal/areas"
	"op-ai-gateway/internal/auth"
	"op-ai-gateway/internal/capture"
	"op-ai-gateway/internal/portal"
	"op-ai-gateway/internal/routing"
	"op-ai-gateway/internal/store"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
)

const (
	testVolCtr   = "ctr_0123456789abcdef0123456789abcdef"
	testVolArea  = "far_" + "11111111111111111111111111111111"
	testVolArea2 = "far_" + "22222222222222222222222222222222"
	testVolNew   = "far_" + "33333333333333333333333333333333"
)

// fakeVolumeFS is the area client of the volume routes in memory: marks and
// leases per area, and a record of what ran under which lease.
type fakeVolumeFS struct {
	mu      sync.Mutex
	marks   map[string][]areas.Mark
	leases  map[string]areas.Lease
	epoch   map[string]uint64
	calls   []string
	breaks  []string
	failing error // the next RestoreAt / CopyAt fails with it
	// seqs are the seqs RestoreAt and CopyAt were asked for, marked the states
	// MarkHead put.
	seqs   []uint64
	marked []string
	// afterLeaseOf runs after a LeaseOf read answered (a lease that changes
	// hands right after it was read); beforeRestore runs inside RestoreAt.
	afterLeaseOf  func(area string)
	beforeRestore func()
	markErr       error // MarkHead fails with it
	// markFailures makes the next that many MarkHead calls fail
	// (areas.ErrUnavailable).
	markFailures int
}

func newFakeVolumeFS() *fakeVolumeFS {
	return &fakeVolumeFS{marks: map[string][]areas.Mark{}, leases: map[string]areas.Lease{}, epoch: map[string]uint64{}}
}

func (f *fakeVolumeFS) hold(area, holder string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.epoch[area]++
	f.leases[area] = areas.Lease{Holder: holder, Epoch: f.epoch[area]}
}

func (f *fakeVolumeFS) record(s string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls = append(f.calls, s)
}

func (f *fakeVolumeFS) Marks(_ context.Context, id string) ([]areas.Mark, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.marks[id]), nil
}

func (f *fakeVolumeFS) LeaseOf(_ context.Context, id string) (areas.Lease, error) {
	f.mu.Lock()
	l, hook := f.leases[id], f.afterLeaseOf
	f.mu.Unlock()
	if hook != nil {
		hook(id)
	}
	return l, nil
}

func (f *fakeVolumeFS) AcquireLease(_ context.Context, id, holder string, _ time.Duration) (areas.Lease, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.leases[id].Holder != "" {
		return areas.Lease{}, areas.ErrLeased
	}
	f.epoch[id]++
	f.leases[id] = areas.Lease{Holder: holder, Epoch: f.epoch[id]}
	f.calls = append(f.calls, "acquire "+id+" "+strings.SplitN(holder, "/", 2)[0])
	return f.leases[id], nil
}

func (f *fakeVolumeFS) RenewLease(context.Context, string, uint64) (time.Time, error) {
	return time.Now().Add(30 * time.Second), nil
}

func (f *fakeVolumeFS) ReleaseLease(_ context.Context, id string, epoch uint64) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.leases[id].Epoch == epoch {
		f.leases[id] = areas.Lease{}
	}
	f.calls = append(f.calls, "release "+id)
	return nil
}

func (f *fakeVolumeFS) BreakLease(_ context.Context, id string) (uint64, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.epoch[id]++
	f.leases[id] = areas.Lease{}
	f.breaks = append(f.breaks, id)
	return f.epoch[id], nil
}

func (f *fakeVolumeFS) BreakLeaseIf(_ context.Context, id string, expected uint64) (uint64, bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if expected != 0 && f.epoch[id] != expected {
		return f.epoch[id], false, nil
	}
	f.epoch[id]++
	f.leases[id] = areas.Lease{}
	f.breaks = append(f.breaks, id)
	return f.epoch[id], true, nil
}

func (f *fakeVolumeFS) MarkHead(ctx context.Context, id, state string) (uint64, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.markErr != nil {
		return 0, f.markErr
	}
	if f.markFailures > 0 {
		f.markFailures--
		return 0, areas.ErrUnavailable
	}
	if f.leases[id].Holder == "" {
		return 0, areas.ErrLeased // a mark needs the restore's lease
	}
	f.marked = append(f.marked, id+" "+state)
	return 99, nil
}

// heldBy reports the holder prefix of the lease of id while a call runs.
func (f *fakeVolumeFS) heldBy(id string) string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.leases[id].Holder
}

func (f *fakeVolumeFS) RestoreAt(ctx context.Context, id string, seq uint64, path, to, _ string) (areas.RestoreResult, error) {
	holder := f.heldBy(id)
	f.record("restore " + id + " " + path + " under " + strings.SplitN(holder, "/", 2)[0])
	f.mu.Lock()
	f.seqs = append(f.seqs, seq)
	hook := f.beforeRestore
	f.mu.Unlock()
	if hook != nil {
		hook()
	}
	if err := ctx.Err(); err != nil {
		return areas.RestoreResult{}, err
	}
	if f.failing != nil {
		return areas.RestoreResult{}, f.failing
	}
	return areas.RestoreResult{Restored: 3, Deleted: 1}, nil
}

func (f *fakeVolumeFS) CopyAt(_ context.Context, src string, seq uint64, dst, _ string) (areas.CopyResult, error) {
	holder := f.heldBy(dst)
	f.mu.Lock()
	f.seqs = append(f.seqs, seq)
	f.mu.Unlock()
	f.record("copy " + src + " -> " + dst + " under " + strings.SplitN(holder, "/", 2)[0])
	if f.failing != nil {
		return areas.CopyResult{}, f.failing
	}
	return areas.CopyResult{Files: 5}, nil
}

// newVolumePortal answers AdminNewVolumeArea from the memory store (the
// placement, quota and name rules are the portal's own tests'): it refuses an
// invalid name and a taken one like the service does and creates the row.
type newVolumePortal struct {
	portal.API
	areas *store.MemoryFileAreaStore
	made  []string
	// onDiscard runs when a new volume area is discarded.
	onDiscard func(id string)
}

func (p *newVolumePortal) AdminDiscardVolumeArea(ctx context.Context, tok auth.Token, id string) error {
	if p.onDiscard != nil {
		p.onDiscard(id)
	}
	return p.API.AdminDiscardVolumeArea(ctx, tok, id)
}

func (p *newVolumePortal) AdminNewVolumeArea(ctx context.Context, tok auth.Token, srcID, name string) (store.FileArea, error) {
	src, err := p.API.AdminWorkloadVolumeArea(ctx, tok, srcID)
	if err != nil {
		return store.FileArea{}, err
	}
	if name != strings.ToLower(name) || name == "" {
		return store.FileArea{}, portal.ErrWorkloadVolumeInvalid
	}
	if _, err := p.areas.LiveFileAreaFor(ctx, portal.AreaOwnerWorkload, src.Area.OwnerID, portal.AreaScopeVolume, name); err == nil {
		return store.FileArea{}, portal.ErrFilesConflict
	}
	a := src.Area
	a.ID, a.ScopeRef = testVolNew, name
	if len(p.made) > 0 {
		a.ID = "far_" + strings.Repeat("4", 32)
	}
	now := time.Now().UTC()
	if err := p.areas.CreateFileArea(ctx, a, store.FileAreaSecret{AreaID: a.ID, Principal: "gateway", Access: "admin", SecretSealed: "s", SecretSHA256: "x", CreatedAt: now}); err != nil {
		return store.FileArea{}, err
	}
	p.made = append(p.made, a.ID)
	return a, nil
}

func (e filesEnv) volumeArea(t *testing.T, id, ownerID, name string) {
	t.Helper()
	now := time.Now().UTC()
	err := e.areas.CreateFileArea(context.Background(), store.FileArea{
		ID: id, Name: "Workload volume", OwnerKind: portal.AreaOwnerWorkload, OwnerID: ownerID, Scope: portal.AreaScopeVolume, ScopeRef: name,
		StorageServerID: e.storageServer, Mode: portal.AreaModeExclusive, DEKSealed: "sealed", KeyVersion: capture.KeyVersion, CreatedAt: now, UpdatedAt: now,
	}, store.FileAreaSecret{AreaID: id, Principal: "gateway", Access: "admin", SecretSealed: "sealed", SecretSHA256: "x", CreatedAt: now})
	if err != nil {
		t.Fatal(err)
	}
}

// volumeFilesEnv is a files env with the volume area testVolArea of a
// container, a fake area client behind the routes and a portal that creates
// the new volume rows from the store.
func volumeFilesEnv(t *testing.T) (filesEnv, *fakeVolumeFS, *newVolumePortal) {
	t.Helper()
	env := newFilesEnv(t, true)
	env.volumeArea(t, testVolArea, testVolCtr, "data")
	fs := newFakeVolumeFS()
	env.srv.volumeFS = fs
	pp := &newVolumePortal{API: env.srv.Portal, areas: env.areas}
	env.srv.Portal = pp
	return env, fs, pp
}

func areaPath(id, action string) string { return "/api/admin/files/areas/" + id + "/" + action }

type restoreAnswer struct {
	Restored     bool    `json:"restored"`
	Warning      string  `json:"warning"`
	SuggestedSeq *uint64 `json:"suggested_seq"`
	AreaID       string  `json:"area_id"`
	Into         string  `json:"into"`
	Files        int     `json:"files"`
	Deleted      int     `json:"deleted"`
	Seq          uint64  `json:"seq"`
	MarkFailed   bool    `json:"mark_failed"`
}

func TestRestoreInPlaceRefusedWhileLeased(t *testing.T) {
	env, fs, _ := volumeFilesEnv(t)
	fs.marks[testVolArea] = []areas.Mark{{Seq: 4, Kind: areas.MarkAuto, State: areas.MarkPaused}}
	body := map[string]any{"seq": 4}

	// Another holder holds the lease: refused, nothing ran, the lease is untouched.
	fs.hold(testVolArea, "srv_wl/"+testVolCtr)
	if code := env.errCode(t, env.owner, http.MethodPost, areaPath(testVolArea, "restore"), body, http.StatusConflict); code != "files.leased" {
		t.Fatalf("code %q, want files.leased", code)
	}
	if len(fs.calls) != 0 || fs.leases[testVolArea].Holder != "srv_wl/"+testVolCtr {
		t.Fatalf("a refused restore touched the area: calls %v lease %+v", fs.calls, fs.leases[testVolArea])
	}

	// The lease looks free but the agent reports the container running: refused too.
	fs.mu.Lock()
	fs.leases[testVolArea] = areas.Lease{}
	fs.mu.Unlock()
	env.srv.Portal.NoteWorkloadCaps("srv_wl", &portal.WorkloadCaps{Containers: []portal.WorkloadContainerStatus{{ID: testVolCtr, State: "running"}}})
	if code := env.errCode(t, env.owner, http.MethodPost, areaPath(testVolArea, "restore"), body, http.StatusConflict); code != "files.leased" {
		t.Fatalf("running container: code %q, want files.leased", code)
	}
	if len(fs.calls) != 0 {
		t.Fatalf("a restore ran against a running container: %v", fs.calls)
	}

	// Stopped and free: the gateway takes the lease itself, restores under it
	// and releases it; the epoch moved on, so a later start is newer.
	env.srv.Portal.NoteWorkloadCaps("srv_wl", &portal.WorkloadCaps{Containers: []portal.WorkloadContainerStatus{{ID: testVolCtr, State: "stopped"}}})
	before := fs.epoch[testVolArea]
	var got restoreAnswer
	doGroupReq(t, env.srv, env.owner, http.MethodPost, areaPath(testVolArea, "restore"), body, http.StatusOK, &got)
	if !got.Restored || got.Files != 3 || got.Deleted != 1 || got.Warning != "" {
		t.Fatalf("answer %+v", got)
	}
	want := []string{"acquire " + testVolArea + " gateway-restore", "restore " + testVolArea + " / under gateway-restore", "release " + testVolArea}
	if !slices.Equal(fs.calls, want) {
		t.Fatalf("calls %v, want %v", fs.calls, want)
	}
	// The restored head is marked while the restore's lease is held, so a
	// kept working copy of an older run is dropped by the agent, not merged.
	if !slices.Equal(fs.marked, []string{testVolArea + " restored"}) {
		t.Fatalf("marks put %v", fs.marked)
	}
	if fs.epoch[testVolArea] <= before || fs.leases[testVolArea].Holder != "" {
		t.Fatalf("epoch %d (was %d), lease %+v: want a newer epoch and a released lease", fs.epoch[testVolArea], before, fs.leases[testVolArea])
	}

	// A failed restore still releases the lease.
	fs.calls, fs.failing = nil, areas.ErrUnavailable
	env.errCode(t, env.owner, http.MethodPost, areaPath(testVolArea, "restore"), body, http.StatusServiceUnavailable)
	if fs.leases[testVolArea].Holder != "" || fs.calls[len(fs.calls)-1] != "release "+testVolArea {
		t.Fatalf("lease %+v after a failed restore, calls %v", fs.leases[testVolArea], fs.calls)
	}
}

func TestRestoreIntoNewVolume(t *testing.T) {
	env, fs, pp := volumeFilesEnv(t)
	fs.marks[testVolArea] = []areas.Mark{{Seq: 2, Kind: areas.MarkNamed, State: areas.MarkClean}}
	// The source may be leased and running: a copy out of it needs no lease.
	fs.hold(testVolArea, "srv_wl/"+testVolCtr)
	env.srv.Portal.NoteWorkloadCaps("srv_wl", &portal.WorkloadCaps{Containers: []portal.WorkloadContainerStatus{{ID: testVolCtr, State: "running"}}})

	var got restoreAnswer
	doGroupReq(t, env.srv, env.owner, http.MethodPost, areaPath(testVolArea, "restore"), map[string]any{"seq": 2, "into": "data-restored"}, http.StatusOK, &got)
	if !got.Restored || got.AreaID != testVolNew || got.Into != "data-restored" || got.Files != 5 {
		t.Fatalf("answer %+v", got)
	}
	want := []string{"acquire " + testVolNew + " gateway-restore", "copy " + testVolArea + " -> " + testVolNew + " under gateway-restore", "release " + testVolNew}
	if !slices.Equal(fs.calls, want) {
		t.Fatalf("calls %v, want %v", fs.calls, want)
	}
	if fs.leases[testVolArea].Holder != "srv_wl/"+testVolCtr {
		t.Fatalf("the source's lease was touched: %+v", fs.leases[testVolArea])
	}
	a, err := env.areas.LiveFileAreaFor(context.Background(), portal.AreaOwnerWorkload, testVolCtr, portal.AreaScopeVolume, "data-restored")
	if err != nil || a.ID != testVolNew {
		t.Fatalf("new area %+v, %v", a, err)
	}

	// The same name again, and a bad name, are refused; nothing more is made.
	if code := env.errCode(t, env.owner, http.MethodPost, areaPath(testVolArea, "restore"), map[string]any{"seq": 2, "into": "data-restored"}, http.StatusConflict); code != "files.conflict" {
		t.Fatalf("duplicate: code %q, want files.conflict", code)
	}
	if code := env.errCode(t, env.owner, http.MethodPost, areaPath(testVolArea, "restore"), map[string]any{"seq": 2, "into": "Bad Name"}, http.StatusBadRequest); code != "workload.volume_invalid" {
		t.Fatalf("bad name: code %q, want workload.volume_invalid", code)
	}
	if len(pp.made) != 1 {
		t.Fatalf("areas made %v", pp.made)
	}

	// A failed copy discards the half-filled new area.
	fs.failing = areas.ErrQuota
	pp.onDiscard = func(id string) {
		if h := fs.heldBy(id); h != "" {
			t.Errorf("the new area %s was discarded while %q still held its lease", id, h)
		}
	}
	env.errCode(t, env.owner, http.MethodPost, areaPath(testVolArea, "restore"), map[string]any{"seq": 2, "into": "other"}, http.StatusInsufficientStorage)
	if _, err := env.areas.LiveFileAreaFor(context.Background(), portal.AreaOwnerWorkload, testVolCtr, portal.AreaScopeVolume, "other"); err == nil {
		t.Fatal("the area of a failed restore stayed live")
	}
}

func TestTornRestoreWarns(t *testing.T) {
	env, fs, _ := volumeFilesEnv(t)
	t0 := time.Date(2026, 12, 20, 10, 0, 0, 0, time.UTC)
	fs.marks[testVolArea] = []areas.Mark{
		{Seq: 3, Time: t0, Kind: areas.MarkAuto, State: areas.MarkTorn},
		{Seq: 5, Time: t0.Add(time.Minute), Kind: areas.MarkAuto, State: areas.MarkPaused, LabelSealed: "secret-label"},
		{Seq: 8, Time: t0.Add(2 * time.Minute), Kind: areas.MarkAuto, State: areas.MarkTorn},
		{Seq: 9, Time: t0.Add(3 * time.Minute), Kind: areas.MarkAuto, State: areas.MarkTorn},
	}
	post := func(body map[string]any) restoreAnswer {
		t.Helper()
		var got restoreAnswer
		doGroupReq(t, env.srv, env.owner, http.MethodPost, areaPath(testVolArea, "restore"), body, http.StatusOK, &got)
		return got
	}
	// A torn state, not accepted: a warning with the newest clean or paused
	// mark before it, and nothing restored.
	got := post(map[string]any{"seq": 9})
	if got.Restored || got.Warning != "may_be_torn" || got.SuggestedSeq == nil || *got.SuggestedSeq != 5 || len(fs.calls) != 0 {
		t.Fatalf("answer %+v calls %v", got, fs.calls)
	}
	// Torn with nothing sound before it: the warning without a suggestion.
	got = post(map[string]any{"seq": 3})
	if got.Restored || got.Warning != "may_be_torn" || got.SuggestedSeq != nil {
		t.Fatalf("answer %+v", got)
	}
	// A seq between marks takes the newest mark before it (5: paused).
	got = post(map[string]any{"seq": 7})
	if !got.Restored || got.Warning != "" || got.Seq != 5 {
		t.Fatalf("answer %+v", got)
	}
	// The restore ran at the mark it judged (5), not at the requested 7: the
	// state at 7 was never judged sound.
	if len(fs.seqs) != 1 || fs.seqs[0] != 5 {
		t.Fatalf("restored at seqs %v, want [5]", fs.seqs)
	}
	// Accepted: restored, and the warning still travels.
	fs.calls = nil
	got = post(map[string]any{"seq": 8, "accept_torn": true})
	if !got.Restored || got.Warning != "may_be_torn" || got.SuggestedSeq == nil || *got.SuggestedSeq != 5 || len(fs.calls) != 3 {
		t.Fatalf("answer %+v calls %v", got, fs.calls)
	}
	// No mark at or before the seq, and a bad body.
	if code := env.errCode(t, env.owner, http.MethodPost, areaPath(testVolArea, "restore"), map[string]any{"seq": 1}, http.StatusNotFound); code != "files.not_found" {
		t.Fatalf("seq below every mark: code %q", code)
	}
	if code := env.errCode(t, env.owner, http.MethodPost, areaPath(testVolArea, "restore"), map[string]any{"seq": 0}, http.StatusBadRequest); code == "" {
		t.Fatal("seq 0 accepted")
	}

	// The snapshots list: newest first, state and kind, never a label.
	rec := doGroupReqRecorder(t, env.srv, env.owner, http.MethodGet, areaPath(testVolArea, "snapshots"), nil)
	if rec.Code != http.StatusOK || strings.Contains(rec.Body.String(), "secret-label") || strings.Contains(rec.Body.String(), "label") {
		t.Fatalf("snapshots %d %s", rec.Code, rec.Body.String())
	}
	var list struct {
		Data []struct {
			Seq   uint64 `json:"seq"`
			State string `json:"state"`
			Kind  string `json:"kind"`
		} `json:"data"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &list); err != nil || len(list.Data) != 4 || list.Data[0].Seq != 9 || list.Data[0].State != "torn" || list.Data[1].Seq != 8 || list.Data[2].State != "paused" {
		t.Fatalf("list %+v %v", list, err)
	}
}

func TestAdminBreakLease(t *testing.T) {
	env, fs, _ := volumeFilesEnv(t)
	fs.hold(testVolArea, "srv_wl/"+testVolCtr)
	var got struct {
		Epoch uint64 `json:"epoch"`
	}
	doGroupReq(t, env.srv, env.owner, http.MethodPost, areaPath(testVolArea, "break-lease"), nil, http.StatusOK, &got)
	if got.Epoch != 2 || fs.leases[testVolArea].Holder != "" || len(fs.breaks) != 1 {
		t.Fatalf("epoch %d lease %+v breaks %v", got.Epoch, fs.leases[testVolArea], fs.breaks)
	}
	env.errCode(t, env.owner, http.MethodGet, areaPath(testVolArea, "break-lease"), nil, http.StatusMethodNotAllowed)
	env.errCode(t, env.owner, http.MethodPost, areaPath(testVolArea, "snapshots"), nil, http.StatusMethodNotAllowed)
	env.errCode(t, env.owner, http.MethodPost, areaPath(testVolArea, "elsewhere"), nil, http.StatusNotFound)
}

// An admin never reaches a user's, a project's or an agent's area, nor a
// deleted or unknown one, through the volume routes; a plain user reaches none.
func TestAdminCannotRestoreUserArea(t *testing.T) {
	env, fs, _ := volumeFilesEnv(t)
	userArea := "far_" + strings.Repeat("a", 32)
	env.area(t, userArea, "usr_stranger", portal.AreaScopeAll, "", 100)
	fs.marks[userArea] = []areas.Mark{{Seq: 1, Kind: areas.MarkAuto, State: areas.MarkClean}}
	stateArea := "far_" + strings.Repeat("b", 32)
	now := time.Now().UTC()
	if err := env.areas.CreateFileArea(context.Background(), store.FileArea{
		ID: stateArea, Name: "Agent state", OwnerKind: "session", OwnerID: "ses_1", Scope: "state", StorageServerID: env.storageServer,
		Mode: portal.AreaModeExclusive, DEKSealed: "sealed", KeyVersion: capture.KeyVersion, CreatedAt: now, UpdatedAt: now,
	}, store.FileAreaSecret{AreaID: stateArea, Principal: "gateway", Access: "admin", SecretSealed: "s", SecretSHA256: "x", CreatedAt: now}); err != nil {
		t.Fatal(err)
	}
	deleted := "far_" + strings.Repeat("c", 32)
	env.volumeArea(t, deleted, testVolCtr, "gone")
	if err := env.areas.SoftDeleteFileArea(context.Background(), deleted, now); err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{userArea, stateArea, deleted, "far_unknown"} {
		for _, c := range []struct{ method, action string }{{http.MethodGet, "snapshots"}, {http.MethodPost, "restore"}, {http.MethodPost, "break-lease"}} {
			body := any(nil)
			if c.action == "restore" {
				body = map[string]any{"seq": 1}
			}
			if code := env.errCode(t, env.owner, c.method, areaPath(id, c.action), body, http.StatusNotFound); code != "files.not_found" {
				t.Errorf("%s %s of %s: code %q, want files.not_found", c.method, c.action, id, code)
			}
		}
	}
	if len(fs.calls) != 0 || len(fs.breaks) != 0 {
		t.Fatalf("the area client was reached: calls %v breaks %v", fs.calls, fs.breaks)
	}
	env.errCode(t, env.stranger, http.MethodGet, areaPath(testVolArea, "snapshots"), nil, http.StatusForbidden)
	env.errCode(t, env.stranger, http.MethodPost, areaPath(testVolArea, "break-lease"), nil, http.StatusForbidden)
}

func TestInstanceLostBreaksVolumeLease(t *testing.T) {
	env, fs, _ := volumeFilesEnv(t)
	perUser := "far_" + strings.Repeat("d", 32)
	other := "far_" + strings.Repeat("e", 32)
	free := "far_" + strings.Repeat("f", 32)
	env.volumeArea(t, perUser, testVolCtr+"/usr_1", "data")
	env.volumeArea(t, other, testVolCtr, "cache")
	env.volumeArea(t, free, testVolCtr, "logs")
	otherContainer := "far_" + strings.Repeat("9", 32)
	env.volumeArea(t, otherContainer, "ctr_other", "data")
	fs.hold(testVolArea, "srv_old/"+testVolCtr)                                  // the lost instance's
	fs.hold(perUser, "srv_old/"+testVolCtr+"/usr_1/"+"0123456789abcdef01234567") // a per_user instance of it
	fs.hold(other, "srv_new/"+testVolCtr)                                        // already taken over on another server
	fs.hold(otherContainer, "srv_old/ctr_other")                                 // another container's

	defineVolumeContainer(t, env, "srv_old")
	reportContainer(env, "srv_old", testVolCtr, "crashed")
	env.srv.VolumeInstanceLost("srv_old", testVolCtr)

	got := slices.Clone(fs.breaks)
	slices.Sort(got)
	want := []string{testVolArea, perUser}
	slices.Sort(want)
	if !slices.Equal(got, want) {
		t.Fatalf("broken %v, want %v", got, want)
	}
	if fs.leases[other].Holder != "srv_new/"+testVolCtr || fs.leases[otherContainer].Holder != "srv_old/ctr_other" {
		t.Fatalf("a lease of another server or container was broken: %+v %+v", fs.leases[other], fs.leases[otherContainer])
	}
	// The new server's acquire now succeeds.
	if _, err := fs.AcquireLease(context.Background(), testVolArea, "srv_new/"+testVolCtr, time.Minute); err != nil {
		t.Fatalf("acquire after the break: %v", err)
	}
}

// A restore runs to its end when the client goes away: the job has its own
// context, so an in-place restore is never cut in half.
func TestRestoreSurvivesTheClientDisconnecting(t *testing.T) {
	env, fs, _ := volumeFilesEnv(t)
	fs.marks[testVolArea] = []areas.Mark{{Seq: 4, Kind: areas.MarkAuto, State: areas.MarkPaused}}
	reqCtx, cancel := context.WithCancel(context.Background())
	defer cancel()
	fs.beforeRestore = cancel // the client disconnects while the restore runs
	raw, _ := json.Marshal(map[string]any{"seq": 4})
	req := httptest.NewRequest(http.MethodPost, areaPath(testVolArea, "restore"), strings.NewReader(string(raw))).WithContext(reqCtx)
	req.AddCookie(env.owner)
	req.Header.Set(csrfHeaderName, "1")
	rec := httptest.NewRecorder()
	env.srv.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("status %d: %s", rec.Code, rec.Body.String())
	}
	if !slices.Equal(fs.marked, []string{testVolArea + " restored"}) || fs.leases[testVolArea].Holder != "" {
		t.Fatalf("the restore was cut short: marks %v, lease %+v", fs.marked, fs.leases[testVolArea])
	}
}

// defineVolumeContainer puts the definition of testVolCtr on server serverID
// in the routing store (creating the server when it is new): the document of
// that server lists the container.
func defineVolumeContainer(t *testing.T, env filesEnv, serverID string) {
	t.Helper()
	ctx := context.Background()
	if _, err := env.srv.Routes.AIServerByID(ctx, serverID); err != nil {
		if err := env.srv.Routes.CreateAIServer(ctx, routing.AIServer{ID: serverID, Name: serverID, Domain: serverID + ".example.test", Roles: []string{routing.ServerRoleAI}}); err != nil {
			t.Fatal(err)
		}
	}
	c, err := env.srv.Routes.WorkloadContainer(ctx, testVolCtr)
	if err == nil {
		c.ServerID = serverID
		if err := env.srv.Routes.UpdateWorkloadContainer(ctx, c); err != nil {
			t.Fatal(err)
		}
		return
	}
	now := time.Now().UTC()
	if err := env.srv.Routes.CreateWorkloadContainer(ctx, routing.WorkloadContainer{
		ID: testVolCtr, Slug: "db", Name: "db", ServerID: serverID, Image: "postgres@sha256:aa", MemoryMB: 256,
		Mode: routing.WorkloadModePinned, WorkloadType: routing.WorkloadTypeGeneric, CreatedAt: now, UpdatedAt: now,
	}); err != nil {
		t.Fatal(err)
	}
}

// reportContainer sets server srv's report to one container in state.
func reportContainer(env filesEnv, srv, container, state string) {
	env.srv.Portal.NoteWorkloadCaps(srv, &portal.WorkloadCaps{Containers: []portal.WorkloadContainerStatus{{ID: container, State: state}}})
}

// An instance whose container stopped cleanly released its volumes itself; a
// restart may already hold them again under the same holder. The break skips a
// container the server's current report shows running or cleanly stopped, a
// report that dropped entries, and a lease that changed hands (a new epoch)
// after it was read.
func TestInstanceLostLeavesALiveRunAlone(t *testing.T) {
	holder := "srv_old/" + testVolCtr
	t.Run("restarted_container", func(t *testing.T) {
		env, fs, _ := volumeFilesEnv(t)
		defineVolumeContainer(t, env, "srv_old")
		fs.hold(testVolArea, holder) // the new run's lease
		reportContainer(env, "srv_old", testVolCtr, "running")
		env.srv.VolumeInstanceLost("srv_old", testVolCtr)
		if len(fs.breaks) != 0 || fs.leases[testVolArea].Holder != holder {
			t.Fatalf("the live run's lease was broken: breaks %v lease %+v", fs.breaks, fs.leases[testVolArea])
		}
	})
	t.Run("clean_stop", func(t *testing.T) {
		env, fs, _ := volumeFilesEnv(t)
		defineVolumeContainer(t, env, "srv_old")
		fs.hold(testVolArea, holder)
		reportContainer(env, "srv_old", testVolCtr, "stopped")
		env.srv.VolumeInstanceLost("srv_old", testVolCtr)
		if len(fs.breaks) != 0 {
			t.Fatalf("a clean stop broke %v", fs.breaks)
		}
	})
	t.Run("dropped_entries", func(t *testing.T) {
		env, fs, _ := volumeFilesEnv(t)
		defineVolumeContainer(t, env, "srv_old")
		fs.hold(testVolArea, holder)
		env.srv.Portal.NoteWorkloadCaps("srv_old", &portal.WorkloadCaps{DroppedContainers: 2})
		env.srv.VolumeInstanceLost("srv_old", testVolCtr)
		if len(fs.breaks) != 0 {
			t.Fatalf("a report that dropped entries broke %v", fs.breaks)
		}
	})
	t.Run("epoch_changed", func(t *testing.T) {
		env, fs, _ := volumeFilesEnv(t)
		defineVolumeContainer(t, env, "srv_old")
		fs.hold(testVolArea, holder)
		reportContainer(env, "srv_old", testVolCtr, "crashed")
		// The lost run's lease is released and a new run takes it right after
		// the gateway read it.
		fs.afterLeaseOf = func(area string) {
			fs.mu.Lock()
			fs.epoch[area]++
			fs.leases[area] = areas.Lease{Holder: holder, Epoch: fs.epoch[area]}
			fs.mu.Unlock()
		}
		env.srv.VolumeInstanceLost("srv_old", testVolCtr)
		if len(fs.breaks) != 0 || fs.leases[testVolArea].Holder != holder {
			t.Fatalf("a lease of another epoch was broken: breaks %v lease %+v", fs.breaks, fs.leases[testVolArea])
		}
	})
}

// A container that is moved to another server, or deleted, leaves the old
// server's workload document, and the old agent stops reporting it at once.
// Its old run still holds the volume's lease while it makes the final push: a
// break then would fence that push and lose the changes since the last
// interval snapshot. Only a container that is still listed on the server and
// then crashes or vanishes is broken. The hand-over is the old server's
// release (or the TTL).
func TestInstanceLostAfterAMoveOrDeleteLeavesTheFinalPush(t *testing.T) {
	holder := "srv_old/" + testVolCtr
	for _, tc := range []struct {
		name string
		// leave takes the container out of srv_old's document.
		leave func(t *testing.T, env filesEnv)
	}{
		{"moved", func(t *testing.T, env filesEnv) { defineVolumeContainer(t, env, "srv_new") }},
		{"deleted", func(t *testing.T, env filesEnv) {
			if err := env.srv.Routes.DeleteWorkloadContainer(context.Background(), testVolCtr); err != nil {
				t.Fatal(err)
			}
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			env, fs, _ := volumeFilesEnv(t)
			defineVolumeContainer(t, env, "srv_old")
			defineVolumeContainer(t, env, "srv_new") // the move target exists
			defineVolumeContainer(t, env, "srv_old")
			fs.hold(testVolArea, holder)
			held := fs.leases[testVolArea]
			reportContainer(env, "srv_old", testVolCtr, "running")

			tc.leave(t, env)
			// The agent reports the container gone at once; the old run's
			// keeper still renews while the final push runs.
			env.srv.Portal.NoteWorkloadCaps("srv_old", &portal.WorkloadCaps{})
			env.srv.VolumeInstanceLost("srv_old", testVolCtr)
			if len(fs.breaks) != 0 || fs.leases[testVolArea] != held {
				t.Fatalf("the lease under the final push was broken: breaks %v lease %+v (was %+v)", fs.breaks, fs.leases[testVolArea], held)
			}
			// The final push lands under the old epoch, then the old server releases.
			if err := fs.ReleaseLease(context.Background(), testVolArea, held.Epoch); err != nil {
				t.Fatal(err)
			}
			if _, err := fs.AcquireLease(context.Background(), testVolArea, "srv_new/"+testVolCtr, time.Minute); err != nil {
				t.Fatalf("the new server could not take the released volume: %v", err)
			}
		})
	}
}

// A crash on the server that still lists the container is broken at once.
func TestInstanceLostCrashOnTheListingServerBreaks(t *testing.T) {
	env, fs, _ := volumeFilesEnv(t)
	defineVolumeContainer(t, env, "srv_old")
	fs.hold(testVolArea, "srv_old/"+testVolCtr)
	reportContainer(env, "srv_old", testVolCtr, "running")
	reportContainer(env, "srv_old", testVolCtr, "crashed")
	env.srv.VolumeInstanceLost("srv_old", testVolCtr)
	if !slices.Equal(fs.breaks, []string{testVolArea}) {
		t.Fatalf("breaks %v, want the crashed run's lease broken", fs.breaks)
	}
}

// A restore whose mark step fails after the restore itself succeeded is an
// answer with a warning, not an error: the area is restored.
func TestRestoreWithAFailedMarkWarns(t *testing.T) {
	env, fs, _ := volumeFilesEnv(t)
	fs.marks[testVolArea] = []areas.Mark{{Seq: 4, Kind: areas.MarkAuto, State: areas.MarkPaused}}
	fs.markErr = areas.ErrUnavailable
	var got restoreAnswer
	doGroupReq(t, env.srv, env.owner, http.MethodPost, areaPath(testVolArea, "restore"), map[string]any{"seq": 4}, http.StatusOK, &got)
	if !got.Restored || !got.MarkFailed || got.Files != 3 {
		t.Fatalf("answer %+v", got)
	}
	if fs.leases[testVolArea].Holder != "" {
		t.Fatalf("the restore's lease was kept: %+v", fs.leases[testVolArea])
	}
	// Without the failure the answer carries no warning.
	fs.markErr = nil
	got = restoreAnswer{}
	doGroupReq(t, env.srv, env.owner, http.MethodPost, areaPath(testVolArea, "restore"), map[string]any{"seq": 4}, http.StatusOK, &got)
	if !got.Restored || got.MarkFailed {
		t.Fatalf("answer %+v", got)
	}
}

// A mark step that fails once is tried again while the restore's lease is
// still held: the answer carries no warning, and the restored mark is put.
func TestRestoreRetriesAFailedMarkOnce(t *testing.T) {
	env, fs, _ := volumeFilesEnv(t)
	fs.marks[testVolArea] = []areas.Mark{{Seq: 4, Kind: areas.MarkAuto, State: areas.MarkPaused}}
	fs.markFailures = 1
	var got restoreAnswer
	doGroupReq(t, env.srv, env.owner, http.MethodPost, areaPath(testVolArea, "restore"), map[string]any{"seq": 4}, http.StatusOK, &got)
	if !got.Restored || got.MarkFailed {
		t.Fatalf("answer %+v, want restored without a warning", got)
	}
	if !slices.Equal(fs.marked, []string{testVolArea + " " + areas.MarkRestored}) {
		t.Fatalf("marked %v", fs.marked)
	}
}
