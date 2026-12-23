// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package transfer

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"op-ai-server-agent/internal/gwapi"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"
	"unicode/utf8"
)

type fakeConsumer struct {
	applied []Document
	report  Report
}

func (f *fakeConsumer) Apply(d Document) { f.applied = append(f.applied, d) }
func (f *fakeConsumer) Report() Report   { return f.report }

// appliedDriver is a driver over consumers that has applied a document
// (Report says nothing before), its gate open.
func appliedDriver(t *testing.T, consumers ...Consumer) *Driver {
	t.Helper()
	d := NewDriver(newTestSource(t, "http://127.0.0.1:1", ""), func(context.Context) bool { return true }, consumers...)
	d.applied.Store(true)
	return d
}

func TestTransferDriverGateOffDoesNothing(t *testing.T) {
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		calls.Add(1)
		_, _ = w.Write([]byte(docV1))
	}))
	defer srv.Close()
	c := &fakeConsumer{}
	d := NewDriver(newTestSource(t, srv.URL, ""), func(context.Context) bool { return false }, c)
	d.Sync(context.Background(), nil)
	d.Sync(context.Background(), json.RawMessage(docV1))
	if calls.Load() != 0 || len(c.applied) != 0 || d.Applied() {
		t.Fatalf("gate off: calls=%d applied=%d", calls.Load(), len(c.applied))
	}
}

func TestTransferDriverAppliesAfterRestartWithSameETag(t *testing.T) {
	cache := filepath.Join(t.TempDir(), "transfers.json")
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("If-None-Match") != "" {
			w.WriteHeader(http.StatusNotModified)
			return
		}
		_, _ = w.Write([]byte(docV1))
	}))
	defer srv.Close()
	open := func(context.Context) bool { return true }

	first := &fakeConsumer{}
	NewDriver(newTestSource(t, srv.URL, cache), open, first).Sync(context.Background(), nil)
	if len(first.applied) != 1 {
		t.Fatalf("first process applied %d", len(first.applied))
	}

	// Restart: the cache seeds the etag, the gateway answers 304 (changed=false).
	second := &fakeConsumer{}
	d := NewDriver(newTestSource(t, srv.URL, cache), open, second)
	d.Sync(context.Background(), nil)
	d.Sync(context.Background(), nil)
	if len(second.applied) != 1 || second.applied[0].ETag != "v1" || !d.Applied() {
		t.Fatalf("after restart: applied=%+v", second.applied)
	}
}

func TestTransferDriverMergesReports(t *testing.T) {
	a := &fakeConsumer{report: Report{Jobs: []JobReport{{JobID: "a", Phase: PhaseDone}}}}
	b := &fakeConsumer{report: Report{
		Jobs:    []JobReport{{JobID: "b", Phase: PhaseTransferring, BytesDone: 5}},
		HFLists: []HFListResult{{RequestID: "r1", Commit: "c"}},
	}}
	d := appliedDriver(t, a, b)
	raw, ok := d.Report()
	if !ok {
		t.Fatal("report empty")
	}
	var got Report
	if err := json.Unmarshal(raw, &got); err != nil {
		t.Fatal(err)
	}
	if len(got.Jobs) != 2 || got.Jobs[0].JobID != "a" || got.Jobs[1].BytesDone != 5 || len(got.HFLists) != 1 {
		t.Fatalf("merged = %s", raw)
	}
	var m map[string]any
	_ = json.Unmarshal(raw, &m)
	if _, ok := m["jobs"]; !ok {
		t.Fatalf("snake_case wire names missing: %s", raw)
	}

	empty := NewDriver(newTestSource(t, "http://127.0.0.1:1", ""), nil, &fakeConsumer{})
	if _, ok := empty.Report(); ok {
		t.Fatal("empty report must be false")
	}
}

// TestTransferDriverSendsAnEmptyReportAsAHeartbeat: a driver that applied a
// document and has nothing to report still reports, empty, once every
// reportHeartbeat after its last report, so the gateway learns that the
// agent holds no outcome of a job it already finished; before any document
// it stays silent.
func TestTransferDriverSendsAnEmptyReportAsAHeartbeat(t *testing.T) {
	now := time.Unix(1000, 0)
	c := &fakeConsumer{}
	d := NewDriver(newTestSource(t, "http://127.0.0.1:1", ""), func(context.Context) bool { return true }, c)
	d.now = func() time.Time { return now }
	if _, ok := d.Report(); ok {
		t.Fatal("a driver that applied no document reports")
	}
	d.Sync(context.Background(), json.RawMessage(docV1))
	raw, ok := d.Report()
	var got Report
	if !ok || json.Unmarshal(raw, &got) != nil || len(got.Jobs) != 0 || got.Jobs == nil {
		t.Fatalf("heartbeat = %s %v, want an empty report", raw, ok)
	}
	if _, ok := d.Report(); ok {
		t.Fatal("a second empty report within the heartbeat")
	}
	now = now.Add(reportHeartbeat)
	if _, ok := d.Report(); !ok {
		t.Fatal("no empty report once the heartbeat elapsed")
	}
	c.report = Report{Jobs: []JobReport{{JobID: "a", Phase: PhaseDone}}}
	if _, ok := d.Report(); !ok {
		t.Fatal("a report with a job is not sent")
	}
	c.report = Report{}
	now = now.Add(reportHeartbeat - time.Second)
	if _, ok := d.Report(); ok {
		t.Fatal("the heartbeat does not count from the last report")
	}
}

func TestTransferDriverNeverAppliesBeforeADocumentIsHeld(t *testing.T) {
	var up atomic.Bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		if !up.Load() {
			http.Error(w, "down", http.StatusInternalServerError)
			return
		}
		_, _ = w.Write([]byte(docV1))
	}))
	defer srv.Close()
	c := &fakeConsumer{}
	src := newTestSource(t, srv.URL, "")
	d := NewDriver(src, func(context.Context) bool { return true }, c)

	d.Sync(context.Background(), nil)
	d.Sync(context.Background(), json.RawMessage(`{"etag":`)) // malformed push
	if len(c.applied) != 0 || d.Applied() || src.Held() {
		t.Fatalf("applied %d before any document was held", len(c.applied))
	}
	up.Store(true)
	d.Sync(context.Background(), nil)
	d.Sync(context.Background(), nil)
	if len(c.applied) != 1 || c.applied[0].ETag != "v1" || !d.Applied() {
		t.Fatalf("after 200: applied=%+v", c.applied)
	}
}

// TestReportFitsTheGatewayFrameLimit pins the report bound: sixteen scripted
// jobs whose 16 KiB logs escape six-fold would come to about 1.5 MiB, over the
// gateway's 1 MiB frame read limit. The marshalled report stays within it,
// every log keeping its tail, and a report that fits is left as it is.
func TestReportFitsTheGatewayFrameLimit(t *testing.T) {
	log := strings.Repeat("<\x01", 8<<10-2) + "end ✓"
	jobs := make([]JobReport, 16)
	for i := range jobs {
		jobs[i] = JobReport{JobID: fmt.Sprintf("job_%02d", i), Phase: PhaseScripting, ScriptLog: log}
	}
	full, _ := json.Marshal(Report{Jobs: jobs})
	if len(full) <= int(gwapi.MaxWSFrameBytes) {
		t.Fatalf("setup: the unbounded report is %d bytes, not over the limit", len(full))
	}
	d := appliedDriver(t, &fakeConsumer{report: Report{Jobs: jobs}})
	raw, ok := d.Report()
	if !ok || len(raw)+reportFrameEnvelopeBytes > int(gwapi.MaxWSFrameBytes) {
		t.Fatalf("report = %d bytes, ok %v", len(raw), ok)
	}
	frame, _ := json.Marshal(struct {
		Type string          `json:"type"`
		Data json.RawMessage `json:"data"`
	}{"transfer_report", raw})
	if len(frame) > int(gwapi.MaxWSFrameBytes) {
		t.Fatalf("frame = %d bytes", len(frame))
	}
	var got Report
	if err := json.Unmarshal(raw, &got); err != nil || len(got.Jobs) != 16 {
		t.Fatalf("decoded = %d jobs, %v", len(got.Jobs), err)
	}
	for _, j := range got.Jobs {
		if j.ScriptLog == "" || !strings.HasSuffix(log, j.ScriptLog) || !strings.HasSuffix(j.ScriptLog, "end ✓") || !utf8.ValidString(j.ScriptLog) {
			t.Fatalf("%s log = %d bytes", j.JobID, len(j.ScriptLog))
		}
	}

	small := []JobReport{{JobID: "a", Phase: PhaseScripting, ScriptLog: log}}
	raw, _ = appliedDriver(t, &fakeConsumer{report: Report{Jobs: small}}).Report()
	if err := json.Unmarshal(raw, &got); err != nil || got.Jobs[0].ScriptLog != log {
		t.Fatalf("a report that fits must keep its log whole: %v", err)
	}
}

// TestReportMergesMirror pins the mirror part of the merged report: the
// consumers' mirror lists are concatenated, a report that carries only mirror
// state is not empty, and a mirror report with nothing in it is.
func TestReportMergesMirror(t *testing.T) {
	a := &fakeConsumer{report: Report{Mirror: &MirrorReport{
		Prefill: []MirrorPrefillResult{{RunID: "r1", State: "running"}},
	}}}
	b := &fakeConsumer{report: Report{
		Jobs: []JobReport{{JobID: "j", Phase: PhaseDone}},
		Mirror: &MirrorReport{
			Fills:        []MirrorFillResult{{RunID: "r1", Source: "pypi", State: "done", Done: 1}},
			CacheDeletes: []MirrorCacheDeleteResult{{ID: "d1", State: "done"}},
		},
	}}
	c := &fakeConsumer{}
	open := func(context.Context) bool { return true }
	raw, ok := appliedDriver(t, a, b, c).Report()
	if !ok {
		t.Fatal("report empty")
	}
	var got Report
	if err := json.Unmarshal(raw, &got); err != nil {
		t.Fatal(err)
	}
	if len(got.Jobs) != 1 || got.Mirror == nil || len(got.Mirror.Prefill) != 1 || len(got.Mirror.Fills) != 1 || len(got.Mirror.CacheDeletes) != 1 {
		t.Fatalf("merged = %s", raw)
	}

	// Mirror state alone is a report; its absent lists travel as [].
	raw, ok = appliedDriver(t, a).Report()
	if !ok {
		t.Fatal("a mirror-only report must not be empty")
	}
	if !strings.Contains(string(raw), `"fills":[]`) || !strings.Contains(string(raw), `"cache_deletes":[]`) || strings.Contains(string(raw), "null") {
		t.Fatalf("mirror-only report = %s", raw)
	}

	// Nothing in any list: no report.
	empty := &fakeConsumer{report: Report{Mirror: &MirrorReport{}}}
	if _, ok := NewDriver(newTestSource(t, "http://127.0.0.1:1", ""), open, empty, c).Report(); ok {
		t.Fatal("an empty mirror report must count as empty")
	}

	// A report whose script logs are cut to fit the frame keeps its mirror part.
	jobs := make([]JobReport, 16)
	for i := range jobs {
		jobs[i] = JobReport{JobID: fmt.Sprintf("job_%02d", i), Phase: PhaseScripting, ScriptLog: strings.Repeat("<", 16<<10)}
	}
	big := &fakeConsumer{report: Report{Jobs: jobs, Mirror: a.report.Mirror}}
	raw, ok = appliedDriver(t, big).Report()
	var cut Report
	if err := json.Unmarshal(raw, &cut); !ok || err != nil || len(raw) > maxReportBytes || cut.Mirror == nil || len(cut.Mirror.Prefill) != 1 {
		t.Fatalf("cut report = %d bytes, ok %v, err %v, mirror %+v", len(raw), ok, err, cut.Mirror)
	}
}

func TestReportMergesCacheLists(t *testing.T) {
	a := &fakeConsumer{report: Report{Mirror: &MirrorReport{CacheLists: []MirrorCacheListResult{{ID: "l1", State: "done", Entries: []MirrorCacheEntry{{Key: "k", Size: 1, Kind: "artifact", Origin: "prefill"}}, Matched: 1}}}}}
	b := &fakeConsumer{report: Report{Mirror: &MirrorReport{CacheLists: []MirrorCacheListResult{{ID: "l2", State: "failed", Code: "mirror.config_invalid"}}}}}
	raw, ok := appliedDriver(t, a, b).Report()
	if !ok {
		t.Fatal("a cache-list-only report must not be empty")
	}
	var got Report
	if err := json.Unmarshal(raw, &got); err != nil {
		t.Fatal(err)
	}
	if len(got.Mirror.CacheLists) != 2 || got.Mirror.CacheLists[1].Code != "mirror.config_invalid" || got.Mirror.CacheLists[0].Entries[0].Origin != "prefill" {
		t.Fatalf("merged = %s", raw)
	}
	for _, want := range []string{`"cache_lists":[`, `"prefill":[]`, `"entries":[]`} {
		if !strings.Contains(string(raw), want) {
			t.Errorf("report lacks %s: %s", want, raw)
		}
	}
}

func TestReportMergesSync(t *testing.T) {
	open := func(context.Context) bool { return true }
	res := MirrorSyncResult{Source: "pypi", PeerServerID: "s2", State: "partial", Listed: 3, Pulled: 2, Failed: 1}
	a := &fakeConsumer{}
	b := &fakeConsumer{report: Report{Mirror: &MirrorReport{Sync: []MirrorSyncResult{res}}}}
	raw, ok := appliedDriver(t, a, b).Report()
	if !ok {
		t.Fatal("a sync-only report must not be empty")
	}
	var got Report
	if err := json.Unmarshal(raw, &got); err != nil {
		t.Fatal(err)
	}
	if got.Mirror == nil || len(got.Mirror.Sync) != 1 || got.Mirror.Sync[0].PeerServerID != "s2" || got.Mirror.Sync[0].Pulled != 2 {
		t.Fatalf("merged = %s", raw)
	}
	if _, ok := NewDriver(newTestSource(t, "http://127.0.0.1:1", ""), open, a).Report(); ok {
		t.Error("no consumer with anything must report nothing")
	}
}

// TestTransferDriverReportsGitHubLists: GitHub listing results leave the
// agent like Hugging Face ones, alone (a report holding only them is sent)
// and beside jobs.
func TestTransferDriverReportsGitHubLists(t *testing.T) {
	only := appliedDriver(t,
		&fakeConsumer{report: Report{Jobs: []JobReport{}, GitHubLists: []GitHubListResult{{ID: "l1", ErrorCode: "github.not_found"}}}})
	raw, ok := only.Report()
	if !ok {
		t.Fatal("a report holding only GitHub lists was not sent")
	}
	var m map[string]json.RawMessage
	if err := json.Unmarshal(raw, &m); err != nil {
		t.Fatal(err)
	}
	if string(m["github_lists"]) != `[{"id":"l1","error_code":"github.not_found"}]` {
		t.Fatalf("report = %s", raw)
	}

	both := appliedDriver(t,
		&fakeConsumer{report: Report{Jobs: []JobReport{{JobID: "a", Phase: PhaseQueued}}}},
		&fakeConsumer{report: Report{Jobs: []JobReport{}, GitHubLists: []GitHubListResult{{ID: "l2"}}}})
	raw, ok = both.Report()
	var got Report
	if !ok || json.Unmarshal(raw, &got) != nil || len(got.Jobs) != 1 || len(got.GitHubLists) != 1 || got.GitHubLists[0].ID != "l2" {
		t.Fatalf("report = %s", raw)
	}
}

// TestTransferDriverBoundsGitHubLists: the GitHub results of one merged
// report stay within MaxGitHubListReportBytes; one that does not fit waits
// for a later report (the first always goes).
func TestTransferDriverBoundsGitHubLists(t *testing.T) {
	big := func(id string) GitHubListResult {
		as := make([]GitHubAsset, 500)
		for i := range as {
			as[i] = GitHubAsset{ID: int64(i + 1), Name: strings.Repeat("n", 120) + ".zip", Size: 1, SHA256: strings.Repeat("a", 64)}
		}
		return GitHubListResult{ID: id, Releases: []GitHubRelease{{Tag: "b1", Assets: as}}}
	}
	if n := EncodedLen(big("x")); n < 100<<10 || n > MaxGitHubListReportBytes/2 {
		t.Fatalf("fixture size %d", n)
	}
	d := appliedDriver(t,
		&fakeConsumer{report: Report{Jobs: []JobReport{}, GitHubLists: []GitHubListResult{big("l1"), big("l2")}}},
		&fakeConsumer{report: Report{Jobs: []JobReport{}, GitHubLists: []GitHubListResult{big("l3")}}})
	raw, ok := d.Report()
	var got Report
	if !ok || json.Unmarshal(raw, &got) != nil {
		t.Fatalf("report = %.200s", raw)
	}
	if len(got.GitHubLists) != 2 || got.GitHubLists[0].ID != "l1" || got.GitHubLists[1].ID != "l2" {
		t.Fatalf("kept %d GitHub results", len(got.GitHubLists))
	}
	if n := EncodedLen(got.GitHubLists); n > MaxGitHubListReportBytes {
		t.Fatalf("GitHub results encode to %d bytes", n)
	}
}

// TestTransferDriverReportsNothingBeforeItApplied: until the consumers
// applied a document, the driver sends no report, also one with jobs (an
// agent restart's kept outcomes): every report the gateway sees comes after
// the consumers adopted a document, so a job a cached document restarts is
// already running when the gateway first hears from this process.
func TestTransferDriverReportsNothingBeforeItApplied(t *testing.T) {
	c := &fakeConsumer{report: Report{Jobs: []JobReport{{JobID: "a", Phase: PhaseDone}}}}
	d := NewDriver(newTestSource(t, "http://127.0.0.1:1", ""), func(context.Context) bool { return true }, c)
	if raw, ok := d.Report(); ok {
		t.Fatalf("a driver that applied no document reported %s", raw)
	}
	d.Sync(context.Background(), json.RawMessage(docV1))
	if _, ok := d.Report(); !ok {
		t.Fatal("no report once a document was applied")
	}
}

func TestReportMergesAreas(t *testing.T) {
	a := &fakeConsumer{report: Report{Areas: []AreaReport{{AreaID: "far_a", HeadSeq: 3}}}}
	b := &fakeConsumer{}
	raw, ok := appliedDriver(t, a, b).Report()
	if !ok {
		t.Fatal("an areas-only report must not be empty")
	}
	var got Report
	if err := json.Unmarshal(raw, &got); err != nil {
		t.Fatal(err)
	}
	if len(got.Areas) != 1 || got.Areas[0].AreaID != "far_a" || got.Areas[0].HeadSeq != 3 {
		t.Fatalf("merged = %s", raw)
	}
}

// TestReportTrimKeepsListsAndAreas: cutting script logs to fit the frame must
// not drop the GitHub lists or the areas.
func TestReportTrimKeepsListsAndAreas(t *testing.T) {
	log := strings.Repeat("<\x01", 8<<10-2) + "end ✓"
	jobs := make([]JobReport, 16)
	for i := range jobs {
		jobs[i] = JobReport{JobID: fmt.Sprintf("job_%02d", i), Phase: PhaseScripting, ScriptLog: log}
	}
	c := &fakeConsumer{report: Report{
		Jobs:        jobs,
		GitHubLists: []GitHubListResult{{ID: "gh1"}},
		Areas:       []AreaReport{{AreaID: "far_a"}},
	}}
	raw, ok := appliedDriver(t, c).Report()
	if !ok {
		t.Fatal("empty report")
	}
	var got Report
	if err := json.Unmarshal(raw, &got); err != nil {
		t.Fatal(err)
	}
	if len(got.GitHubLists) != 1 || got.GitHubLists[0].ID != "gh1" || len(got.Areas) != 1 {
		t.Fatalf("trimmed report lost lists: %s", raw[:min(len(raw), 300)])
	}
	if len(raw)+reportFrameEnvelopeBytes > int(gwapi.MaxWSFrameBytes) {
		t.Fatalf("report = %d bytes", len(raw))
	}
}
