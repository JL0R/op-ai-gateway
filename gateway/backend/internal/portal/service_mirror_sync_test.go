// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package portal

import (
	"encoding/json"
	"fmt"
	"op-ai-gateway/internal/routing"
	"slices"
	"strings"
	"testing"
	"time"
)

// syncResult builds a valid sync result of (source, peer).
func syncResult(source, peer, state string, started time.Time) AgentMirrorSyncResult {
	return AgentMirrorSyncResult{Source: source, PeerServerID: peer, State: state, StartedAt: started, Listed: 3, Pulled: 2, PulledBytes: 20, Skipped: 1}
}

// syncRowsFixture is syncDocFixture with a movable gateway clock; every
// storage server declares mirror_sync.
func syncRowsFixture(t *testing.T) (m *mirrorDocFixture, now *time.Time, pypi MirrorSourceDTO) {
	t.Helper()
	m, pypi, _ = syncDocFixture(t)
	m.features[m.st2.ID] = []string{AgentFeatureStorageRole, AgentFeatureMirrorServe, AgentFeatureMirrorSync}
	at := m.e.now
	m.svc.clock = func() time.Time { return at }
	return m, &at, pypi
}

func syncRowsOf(t *testing.T, m *mirrorDocFixture, view mirrorServerView) []StorageMirrorSyncDTO {
	t.Helper()
	st, err := m.svc.loadMirrorState(m.e.ctx)
	if err != nil {
		t.Fatal(err)
	}
	set, _ := st.settingsOf(m.st.ID)
	return m.svc.storageMirrorSyncRows(m.st.ID, st, set, view)
}

func syncNames(m *mirrorDocFixture) map[string]string {
	return map[string]string{m.st.ID: m.st.Name, m.both.ID: m.both.Name, m.st2.ID: m.st2.Name}
}

func TestRecordMirrorSyncResults(t *testing.T) {
	m, now, _ := syncRowsFixture(t)
	started := m.e.now.Add(-time.Minute)
	b, c := m.both.ID, m.st2.ID
	m.svc.recordMirrorSyncResults(m.st.ID, []AgentMirrorSyncResult{syncResult("pypi", b, "running", started), syncResult("pypi", c, "failed", started)})
	*now = now.Add(10 * time.Second)
	m.svc.recordMirrorSyncResults(m.st.ID, []AgentMirrorSyncResult{syncResult("pypi", b, "done", started)})
	rows := syncRowsOf(t, m, allServersView(syncNames(m)))
	if len(rows) != 2 {
		t.Fatalf("rows = %+v", rows)
	}
	by := map[string]StorageMirrorSyncDTO{}
	for _, r := range rows {
		by[r.PeerServerID] = r
	}
	if r := by[b]; r.State != "done" || !r.ReceivedAt.Equal(*now) {
		t.Fatalf("B row = %+v, want done received at the injected clock", r)
	}
	if r := by[c]; r.State != "failed" || !r.ReceivedAt.Equal(now.Add(-10*time.Second)) {
		t.Fatalf("C row = %+v, want the first report kept", r)
	}
}

// One row per validation rule: each must fail if its rule were removed. The
// stored records are asserted, not the rows (the row filter hides more).
func TestValidMirrorSyncResult(t *testing.T) {
	started := time.Date(2026, 12, 12, 10, 0, 0, 0, time.UTC)
	ok := syncResult("pypi", "srv_b", "done", started)
	if !validMirrorSyncResult(ok) {
		t.Fatal("the base result must be valid")
	}
	bad := map[string]func(*AgentMirrorSyncResult){
		"source name":    func(r *AgentMirrorSyncResult) { r.Source = "Bad Name" },
		"source empty":   func(r *AgentMirrorSyncResult) { r.Source = "" },
		"peer empty":     func(r *AgentMirrorSyncResult) { r.PeerServerID = "" },
		"peer long":      func(r *AgentMirrorSyncResult) { r.PeerServerID = strings.Repeat("p", MaxMirrorSyncPeerIDLen+1) },
		"peer control":   func(r *AgentMirrorSyncResult) { r.PeerServerID = "srv\x00x" },
		"peer space":     func(r *AgentMirrorSyncResult) { r.PeerServerID = "srv x" },
		"peer non-ascii": func(r *AgentMirrorSyncResult) { r.PeerServerID = "srv\u00e4" },
		"state":          func(r *AgentMirrorSyncResult) { r.State = "stuck" },
		"state empty":    func(r *AgentMirrorSyncResult) { r.State = "" },
		"code":           func(r *AgentMirrorSyncResult) { r.Code = "Mirror.X" },
		"code long":      func(r *AgentMirrorSyncResult) { r.Code = strings.Repeat("c", 65) },
		"listed":         func(r *AgentMirrorSyncResult) { r.Listed = -1 },
		"pulled":         func(r *AgentMirrorSyncResult) { r.Pulled = -1 },
		"skipped":        func(r *AgentMirrorSyncResult) { r.Skipped = -1 },
		"failed":         func(r *AgentMirrorSyncResult) { r.Failed = -1 },
		"pulled bytes":   func(r *AgentMirrorSyncResult) { r.PulledBytes = -1 },
		"started":        func(r *AgentMirrorSyncResult) { r.StartedAt = time.Time{} },
	}
	for name, mutate := range bad {
		r := ok
		mutate(&r)
		if validMirrorSyncResult(r) {
			t.Errorf("%s: accepted %+v", name, r)
		}
	}
	for _, state := range []string{"running", "done", "partial", "failed"} {
		r := ok
		r.State, r.Code = state, "mirror.peer_failed"
		if !validMirrorSyncResult(r) {
			t.Errorf("state %s rejected", state)
		}
	}
	r := ok
	r.PeerServerID = strings.Repeat("p", MaxMirrorSyncPeerIDLen)
	if !validMirrorSyncResult(r) {
		t.Error("a peer id at the bound must be valid")
	}
}

// An invalid result is not stored; the valid ones of its report are.
func TestRecordMirrorSyncResultsStoresOnlyValid(t *testing.T) {
	m, _, _ := syncRowsFixture(t)
	good := syncResult("pypi", m.both.ID, "done", m.e.now)
	bad := syncResult("Bad Name", m.st2.ID, "done", m.e.now)
	m.svc.recordMirrorSyncResults(m.st.ID, []AgentMirrorSyncResult{bad, good})
	recs := m.svc.mirrorSyncRecordsOf(m.st.ID)
	if _, ok := recs[mirrorSyncKey("pypi", m.both.ID)]; !ok || len(recs) != 1 {
		t.Fatalf("records = %+v, want only the valid one", recs)
	}
}

// A non-system storage viewer who cannot see a peer gets its row with a blank
// id and name through StorageMirror itself (the view is the caller's).
func TestStorageMirrorSyncRowsHiddenPeerEndToEnd(t *testing.T) {
	m, _, _ := syncRowsFixture(t)
	m.features[m.st2.ID] = []string{AgentFeatureStorageRole, AgentFeatureMirrorServe, AgentFeatureMirrorSync}
	m.svc.recordMirrorSyncResults(m.st.ID, []AgentMirrorSyncResult{
		syncResult("pypi", m.both.ID, "done", m.e.now), syncResult("pypi", m.st2.ID, "failed", m.e.now),
	})
	vis, err := m.svc.StorageVisibleServerIDs(m.e.ctx, m.stCM)
	if err != nil || !vis[m.st.ID] || vis[m.st2.ID] {
		t.Fatalf("fixture: stCM must see st but not st2: %v, %v", vis, err)
	}
	dto, err := m.svc.StorageMirror(m.e.ctx, m.stCM, m.st.ID)
	if err != nil || len(dto.Sync) != 2 {
		t.Fatalf("stCM view = %+v, %v", dto.Sync, err)
	}
	for _, r := range dto.Sync {
		if r.State == "failed" && (r.PeerServerID != "" || r.PeerName != "") {
			t.Fatalf("hidden peer leaked: %+v", r)
		}
		if r.State == "done" && vis[m.both.ID] != (r.PeerServerID == m.both.ID) {
			t.Fatalf("visible peer row = %+v (visible %v)", r, vis[m.both.ID])
		}
	}
	sys, err := m.svc.StorageMirror(m.e.ctx, m.system, m.st.ID)
	if err != nil || sys.Sync[0].PeerName == "" || sys.Sync[1].PeerName == "" {
		t.Fatalf("system view = %+v, %v", sys.Sync, err)
	}
}

// Hidden peers sort after the visible ones, by started_at then state, never
// by their own id or name.
func TestStorageMirrorSyncHiddenRowOrder(t *testing.T) {
	m, _, pypi := syncRowsFixture(t)
	mustCreateAIServer(t, m.e, routing.AIServer{ID: "srv_aaa", Name: "aaa", Roles: []string{routing.ServerRoleStorage}})
	m.features["srv_aaa"] = []string{AgentFeatureStorageRole, AgentFeatureMirrorServe, AgentFeatureMirrorSync}
	m.serve(t, "srv_aaa", true, StorageMirrorSourceRequest{SourceID: pypi.ID})
	t0 := m.e.now
	// started_at order is the reverse of the id and name order (srv_aaa/aaa
	// sort before srv_st2), so an order by either fails; both is visible.
	m.svc.recordMirrorSyncResults(m.st.ID, []AgentMirrorSyncResult{
		syncResult("pypi", m.st2.ID, "done", t0.Add(1*time.Second)),
		syncResult("pypi", "srv_aaa", "done", t0.Add(3*time.Second)),
		syncResult("pypi", m.both.ID, "done", t0.Add(9*time.Second)),
	})
	names := syncNames(m)
	names["srv_aaa"] = "aaa"
	view := mirrorServerView{names: names, visible: func(id string) bool { return id == m.both.ID }}
	rows := syncRowsOf(t, m, view)
	if len(rows) != 3 || rows[0].PeerServerID != m.both.ID || rows[1].PeerServerID != "" || rows[2].PeerServerID != "" {
		t.Fatalf("rows = %+v", rows)
	}
	if !rows[1].StartedAt.Equal(t0.Add(time.Second)) || !rows[2].StartedAt.Equal(t0.Add(3*time.Second)) {
		t.Fatalf("hidden rows not ordered by started_at: %+v", rows[1:])
	}
}

func TestStorageMirrorSyncRowsFiltered(t *testing.T) {
	m, now, pypi := syncRowsFixture(t)
	started := m.e.now
	b, c := m.both.ID, m.st2.ID
	record := func(rs ...AgentMirrorSyncResult) { m.svc.recordMirrorSyncResults(m.st.ID, rs) }
	record(syncResult("pypi", b, "done", started), syncResult("pypi", c, "done", started), syncResult("hf", b, "done", started), syncResult("gone", b, "done", started))
	peers := func(rows []StorageMirrorSyncDTO) []string {
		var out []string
		for _, r := range rows {
			out = append(out, r.Source+"/"+r.PeerServerID)
		}
		return out
	}
	// hf has sync off, "gone" is not served: both absent.
	all := syncRowsOf(t, m, allServersView(syncNames(m)))
	if got, want := peers(all), []string{"pypi/" + b, "pypi/" + c}; !slices.Equal(got, want) {
		t.Fatalf("rows = %v, want %v", got, want)
	}
	if all[0].PeerName != m.both.Name || all[1].PeerName != m.st2.Name {
		t.Fatalf("names = %q, %q", all[0].PeerName, all[1].PeerName)
	}
	// A viewer who may not see C: the row stays, with blank id and name.
	hideC := mirrorServerView{names: syncNames(m), visible: func(id string) bool { return id != c }}
	rows := syncRowsOf(t, m, hideC)
	if len(rows) != 2 || rows[0].PeerServerID != b || rows[1].PeerServerID != "" || rows[1].PeerName != "" || rows[1].Source != "pypi" {
		t.Fatalf("hidden-peer rows = %+v", rows)
	}
	// A deleted peer (no longer a server) is left out.
	names := syncNames(m)
	delete(names, c)
	if got := peers(syncRowsOf(t, m, allServersView(names))); !slices.Equal(got, []string{"pypi/" + b}) {
		t.Fatalf("rows with a deleted peer = %v", got)
	}
	// F8: a peer that stopped serving the source, or no longer declares
	// mirror_sync, is no current sync peer.
	m.features[c] = []string{AgentFeatureStorageRole, AgentFeatureMirrorServe}
	if got := peers(syncRowsOf(t, m, allServersView(syncNames(m)))); !slices.Equal(got, []string{"pypi/" + b}) {
		t.Fatalf("rows with a peer that lost mirror_sync = %v", got)
	}
	m.features[c] = []string{AgentFeatureStorageRole, AgentFeatureMirrorServe, AgentFeatureMirrorSync}
	hf := m.source(t, "hf2", "https://h2.example.test/simple", "")
	m.serve(t, b, true, StorageMirrorSourceRequest{SourceID: hf.ID})
	if got := peers(syncRowsOf(t, m, allServersView(syncNames(m)))); !slices.Equal(got, []string{"pypi/" + c}) {
		t.Fatalf("rows with a peer that stopped serving the source = %v", got)
	}
	// A running row older than twice the agent's report linger (120 s) is
	// stale and dropped; a terminal row of that age stays.
	m.serve(t, b, true, StorageMirrorSourceRequest{SourceID: pypi.ID})
	record(syncResult("pypi", b, "running", started), syncResult("pypi", c, "done", started))
	*now = now.Add(119 * time.Second)
	if got := peers(syncRowsOf(t, m, allServersView(syncNames(m)))); len(got) != 2 {
		t.Fatalf("a running row at 119 s must stay: %v", got)
	}
	*now = now.Add(2 * time.Second)
	if got := peers(syncRowsOf(t, m, allServersView(syncNames(m)))); !slices.Equal(got, []string{"pypi/" + c}) {
		t.Fatalf("a stale running row must go, a done one stay: %v", got)
	}
}

func TestStorageMirrorSyncFlags(t *testing.T) {
	m, _, _ := syncRowsFixture(t)
	dto, err := m.svc.StorageMirror(m.e.ctx, m.system, m.st.ID)
	if err != nil {
		t.Fatal(err)
	}
	if dto.Sync == nil || len(dto.Sync) != 0 {
		t.Fatalf("sync = %#v, want [] without records", dto.Sync)
	}
	raw, _ := json.Marshal(dto)
	if !strings.Contains(string(raw), `"sync":[]`) || !strings.Contains(string(raw), `"sync_declared":true`) {
		t.Fatalf("dto JSON = %s", raw)
	}
	flags := map[string]bool{}
	for _, s := range dto.Sources {
		flags[s.Name] = s.Sync
	}
	if !flags["pypi"] || flags["hf"] {
		t.Fatalf("source sync flags = %v", flags)
	}
	// st2 declares no mirror_sync (before the fixture's override).
	m.features[m.st2.ID] = []string{AgentFeatureStorageRole, AgentFeatureMirrorServe}
	other, err := m.svc.StorageMirror(m.e.ctx, m.system, m.st2.ID)
	if err != nil || other.Agent.SyncDeclared {
		t.Fatalf("st2 sync_declared = %v, %v", other.Agent.SyncDeclared, err)
	}
	// A report shows up with its wire names.
	m.svc.recordMirrorSyncResults(m.st.ID, []AgentMirrorSyncResult{syncResult("pypi", m.both.ID, "done", m.e.now)})
	dto, err = m.svc.StorageMirror(m.e.ctx, m.system, m.st.ID)
	if err != nil || len(dto.Sync) != 1 {
		t.Fatalf("sync = %+v, %v", dto.Sync, err)
	}
	raw, _ = json.Marshal(dto.Sync[0])
	for _, k := range []string{`"source"`, `"peer_server_id"`, `"peer_name"`, `"state"`, `"code"`, `"started_at"`, `"finished_at":null`, `"listed":3`, `"pulled":2`, `"pulled_bytes":20`, `"skipped":1`, `"failed":0`, `"received_at"`} {
		if !strings.Contains(string(raw), k) {
			t.Fatalf("row JSON lacks %s: %s", k, raw)
		}
	}
}

func TestStorageMirrorSyncRecordCap(t *testing.T) {
	m, now, _ := syncRowsFixture(t)
	for i := range 70 {
		*now = now.Add(time.Second)
		m.svc.recordMirrorSyncResults(m.st.ID, []AgentMirrorSyncResult{syncResult("pypi", fmt.Sprintf("srv_p%02d", i), "done", m.e.now)})
	}
	m.svc.mirror.mu.Lock()
	recs := m.svc.mirror.sync[m.st.ID]
	m.svc.mirror.mu.Unlock()
	if len(recs) != 64 {
		t.Fatalf("records = %d, want 64", len(recs))
	}
	for i := range 70 {
		_, kept := recs["pypi\x00"+fmt.Sprintf("srv_p%02d", i)]
		if kept != (i >= 6) {
			t.Fatalf("pair %d kept = %v", i, kept)
		}
	}
}

// The agent's transfer.MirrorSyncResult JSON (server-agent/internal/transfer
// document.go; the modules share no code) decodes field for field.
func TestAgentMirrorSyncResultJSONContract(t *testing.T) {
	const raw = `{"source":"pypi","peer_server_id":"srv_b","state":"partial","code":"mirror.peer_failed","started_at":"2026-12-12T10:00:00Z","finished_at":"2026-12-12T10:00:05Z","listed":9,"pulled":4,"pulled_bytes":12345,"skipped":3,"failed":2}`
	var r AgentMirrorSyncResult
	if err := json.Unmarshal([]byte(raw), &r); err != nil {
		t.Fatal(err)
	}
	want := AgentMirrorSyncResult{
		Source: "pypi", PeerServerID: "srv_b", State: "partial", Code: "mirror.peer_failed",
		StartedAt: time.Date(2026, 12, 12, 10, 0, 0, 0, time.UTC), FinishedAt: time.Date(2026, 12, 12, 10, 0, 5, 0, time.UTC),
		Listed: 9, Pulled: 4, PulledBytes: 12345, Skipped: 3, Failed: 2,
	}
	if r != want {
		t.Fatalf("decoded = %+v", r)
	}
	// A running pass: no code, no finished_at (omitzero).
	var run AgentMirrorSyncResult
	if err := json.Unmarshal([]byte(`{"source":"hf","peer_server_id":"srv_c","state":"running","started_at":"2026-12-12T10:00:00Z","listed":0,"pulled":0,"pulled_bytes":0,"skipped":0,"failed":0}`), &run); err != nil || !run.FinishedAt.IsZero() || run.Code != "" {
		t.Fatalf("running = %+v, %v", run, err)
	}
	var rep AgentMirrorReport
	if err := json.Unmarshal([]byte(`{"sync":[`+raw+`]}`), &rep); err != nil || len(rep.Sync) != 1 {
		t.Fatalf("report = %+v, %v", rep, err)
	}
}
