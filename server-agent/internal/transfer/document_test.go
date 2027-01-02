// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package transfer

import (
	"encoding/json"
	"fmt"
	"strconv"
	"strings"
	"testing"
	"time"
)

// TestScriptedJobReportWire pins the wire names a scripted install adds: the
// scripting phase, the script log and the snapshot digest, all omitted when
// empty.
func TestScriptedJobReportWire(t *testing.T) {
	if PhaseScripting != "scripting" {
		t.Fatalf("PhaseScripting = %q", PhaseScripting)
	}
	raw, err := json.Marshal(JobReport{JobID: "j", Phase: PhaseScripting, ScriptLog: "log", Result: &JobResult{SnapshotDigest: "d"}})
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{`"phase":"scripting"`, `"script_log":"log"`, `"snapshot_digest":"d"`} {
		if !strings.Contains(string(raw), want) {
			t.Fatalf("%s lacks %s", raw, want)
		}
	}
	raw, _ = json.Marshal(JobReport{JobID: "j", Phase: PhaseDone, Result: &JobResult{Path: "/p"}})
	if strings.Contains(string(raw), "script_log") || strings.Contains(string(raw), "snapshot_digest") {
		t.Fatalf("empty script fields travel: %s", raw)
	}
}

// mirrorDoc carries both mirror sections with every list present, the shape
// the gateway sends.
const mirrorDoc = `{"etag":"m1",` +
	`"storage":{"uploads":[],"hf_lists":[],"hf_imports":[],"deletes":[],"grants":[],` +
	`"mirror":{"internet":true,"retention":{"mode":"lru","max_bytes":1024},` +
	`"sources":[{"name":"pypi","type":"pypi","config":{"base_url":"https://pypi.org/simple/"},"redirect_hosts":["files.pythonhosted.org"],"credential_env":"PYPI_TOKEN"}],` +
	`"keys":[{"key_sha256":"aa","kind":"ai","server_id":"s1","sources":["pypi"]}],` +
	`"peer_key":"PEER-KEY-VALUE",` +
	`"prefill":[{"run_id":"r1","target":{"platform":"linux-x86_64"},"sources":[{"name":"pypi","type":"pypi","primary":true,"endpoints":[]}],"entries":[{"index":0,"type":"pypi","spec":"torch==2.5"}]}],` +
	`"fills":[{"run_id":"r1","source":"pypi","paths":["files/torch/x.whl"],"holder":{"server_id":"s2","host":"10.0.0.3","port":8700,"tls":true,"server_name":"s2.example"}}],` +
	`"cache_deletes":[{"id":"d1","source":"pypi","prefix":"files/"}],"cache_entry_deletes":[{"id":"e1","source":"pypi","key":"files/x.whl"}],"cache_lists":[]}},` +
	`"mirror":{"read_key":"READ-KEY-VALUE","container_access":true,"sources":[{"name":"pypi","type":"pypi","primary":true,"endpoints":[{"server_id":"s2","host":"10.0.0.3","port":8700,"tls":false}]}]}}`

// TestParseDocumentMirrorSections round-trips both mirror sections through
// parseDocument and marshalDocument byte for byte, and normalises every list
// a gateway may omit to [].
func TestParseDocumentMirrorSections(t *testing.T) {
	doc, err := parseDocument([]byte(mirrorDoc))
	if err != nil {
		t.Fatal(err)
	}
	m := doc.Storage.Mirror
	if m == nil || !m.Internet || m.Retention.Mode != "lru" || m.Retention.MaxBytes != 1024 || m.PeerKey != "PEER-KEY-VALUE" ||
		m.Sources[0].CredentialEnv != "PYPI_TOKEN" || m.Keys[0].KeySHA256 != "aa" || m.Prefill[0].Entries[0].Spec != "torch==2.5" ||
		m.Fills[0].Holder.ServerID != "s2" || m.CacheDeletes[0].Prefix != "files/" {
		t.Fatalf("storage.mirror = %+v", m)
	}
	if c := doc.Mirror; c == nil || c.ReadKey != "READ-KEY-VALUE" || !c.ContainerAccess || c.Sources[0].Endpoints[0].Port != 8700 || c.Sources[0].Endpoints[0].TLS {
		t.Fatalf("mirror = %+v", doc.Mirror)
	}
	raw, err := marshalDocument(doc)
	if err != nil {
		t.Fatal(err)
	}
	if string(raw) != mirrorDoc {
		t.Fatalf("round trip changed the document:\n got %s\nwant %s", raw, mirrorDoc)
	}

	// Every list absent from the wire comes back as [].
	sparse := `{"etag":"m2","storage":{"mirror":{"retention":{"mode":"keep","max_bytes":0},` +
		`"sources":[{"name":"pypi","type":"pypi"}],"keys":[{"key_sha256":"aa","kind":"storage","server_id":"s1"}],` +
		`"prefill":[{"run_id":"r1","sources":[{"name":"pypi","type":"pypi","primary":true}]}],` +
		`"fills":[{"run_id":"r1","source":"pypi","holder":{"server_id":"s2","host":"h","port":1,"tls":true}}]}},` +
		`"mirror":{"read_key":"k","sources":[{"name":"pypi","type":"pypi","primary":true}]}}`
	doc, err = parseDocument([]byte(sparse))
	if err != nil {
		t.Fatal(err)
	}
	raw, err = marshalDocument(doc)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(raw), "null") {
		t.Fatalf("a nil list survives normalisation: %s", raw)
	}
	for _, want := range []string{
		`"uploads":[]`, `"grants":[]`, `"redirect_hosts":[]`, `"sources":[]`, `"cache_deletes":[]`,
		`"entries":[]`, `"endpoints":[]`, `"paths":[]`, `"config":{}`, `"target":{}`,
	} {
		if !strings.Contains(string(raw), want) {
			t.Errorf("normalised document lacks %s: %s", want, raw)
		}
	}
	if strings.Contains(string(raw), "credential_env") || strings.Contains(string(raw), "server_name") {
		t.Errorf("empty optional fields travel: %s", raw)
	}
	if MirrorGatewayFeature != "storage_mirror" {
		t.Errorf("MirrorGatewayFeature = %q", MirrorGatewayFeature)
	}
}

// TestMirrorReportWire pins the report's wire names, the optional fields
// omitted when empty, and the holder that stays present when empty (the
// resolver itself).
func TestMirrorReportWire(t *testing.T) {
	raw, err := json.Marshal(Report{Jobs: []JobReport{}, Mirror: &MirrorReport{
		Prefill: []MirrorPrefillResult{{
			RunID: "r1", State: "done",
			Entries:   []MirrorPrefillEntryResult{{Index: 0, State: "failed", Code: "mirror.prefill_no_wheel", Message: "no wheel for this platform"}, {Index: 1, State: "ok"}},
			Artifacts: []MirrorArtifacts{{Source: "pypi", Paths: []string{"files/a.whl"}}},
		}},
		Fills:        []MirrorFillResult{{RunID: "r1", Source: "pypi", State: "running", Done: 2, Failed: 1}},
		CacheDeletes: []MirrorCacheDeleteResult{{ID: "d1", State: "done", Entries: 3, Bytes: 4}},
		CacheLists:   []MirrorCacheListResult{{ID: "l1", State: "failed", Code: "mirror.config_invalid", Entries: []MirrorCacheEntry{}}},
	}})
	if err != nil {
		t.Fatal(err)
	}
	want := `{"jobs":[],"mirror":{"prefill":[{"run_id":"r1","state":"done","entries":[{"index":0,"state":"failed","code":"mirror.prefill_no_wheel","message":"no wheel for this platform"},{"index":1,"state":"ok"}],"artifacts":[{"source":"pypi","holder_server_id":"","paths":["files/a.whl"]}]}],` +
		`"fills":[{"run_id":"r1","source":"pypi","state":"running","done":2,"failed":1}],` +
		`"cache_deletes":[{"id":"d1","state":"done","entries":3,"bytes":4}],` +
		`"cache_lists":[{"id":"l1","state":"failed","code":"mirror.config_invalid","entries":[],"next":"","matched":0}]}}`
	if string(raw) != want {
		t.Fatalf("report wire:\n got %s\nwant %s", raw, want)
	}
	raw, _ = json.Marshal(Report{Jobs: []JobReport{}})
	if strings.Contains(string(raw), "mirror") {
		t.Errorf("a nil mirror report travels: %s", raw)
	}
}

// prefillArtifacts returns artifacts of about n encoded bytes.
func prefillArtifacts(n int) []MirrorArtifacts {
	path := strings.Repeat("p", 1000)
	paths := make([]string, 0, n/1003+1)
	for size := 0; size < n; size += len(path) + 3 {
		paths = append(paths, path)
	}
	return []MirrorArtifacts{{Source: "pypi", Paths: paths}}
}

// TestBoundPrefillResult pins the per-run artifact cap: within the bound a
// result is unchanged; over it the run fails mirror.prefill_too_large
// without paths, keeping its entry results only while they fit.
func TestBoundPrefillResult(t *testing.T) {
	entries := []MirrorPrefillEntryResult{{Index: 0, State: "ok"}, {Index: 1, State: "failed", Code: "x"}}
	small := MirrorPrefillResult{RunID: "r", State: "done", Entries: entries, Artifacts: prefillArtifacts(4 << 10)}
	if got, cut := BoundPrefillResult(small); cut || got.State != "done" || len(got.Artifacts[0].Paths) != len(small.Artifacts[0].Paths) {
		t.Fatalf("small result cut: %v %+v", cut, got.State)
	}
	big := small
	big.Artifacts = prefillArtifacts(MaxPrefillArtifactBytes + 1)
	got, cut := BoundPrefillResult(big)
	if !cut || got.RunID != "r" || got.State != "failed" || got.Code != CodePrefillTooLarge || len(got.Artifacts) != 0 || len(got.Entries) != 2 {
		t.Fatalf("big result: cut=%v %+v code=%q artifacts=%d entries=%d", cut, got.State, got.Code, len(got.Artifacts), len(got.Entries))
	}
	raw, err := json.Marshal(got)
	if err != nil || !strings.Contains(string(raw), `"artifacts":[]`) {
		t.Fatalf("cut result wire %s %v", raw, err)
	}
	// Entry results that alone outgrow the bound go too.
	huge := big
	huge.Entries = make([]MirrorPrefillEntryResult, 0, 20000)
	for i := range 20000 {
		huge.Entries = append(huge.Entries, MirrorPrefillEntryResult{Index: i, State: "failed", Code: "mirror.prefill_failed", Message: strings.Repeat("m", 40)})
	}
	if got, cut := BoundPrefillResult(huge); !cut || len(got.Entries) != 0 || EncodedLen(got) > MaxPrefillArtifactBytes {
		t.Fatalf("huge entries kept: cut=%v entries=%d", cut, len(got.Entries))
	}
}

// TestBoundPrefillReport pins the report budget: results go whole in order
// while they fit; a later one that does not fit is a bare running result.
func TestBoundPrefillReport(t *testing.T) {
	mk := func(id string, n int) MirrorPrefillResult {
		return MirrorPrefillResult{RunID: id, State: "done", Entries: []MirrorPrefillEntryResult{{Index: 0, State: "ok"}}, Artifacts: prefillArtifacts(n)}
	}
	list := []MirrorPrefillResult{mk("a", 400<<10), mk("b", 400<<10), mk("c", 1<<10)}
	got := BoundPrefillReport(list, MaxPrefillReportBytes)
	if len(got) != 3 || got[0].State != "done" || len(got[0].Artifacts) != 1 {
		t.Fatalf("first result not whole: %+v", got[0].State)
	}
	if b := got[1]; b.RunID != "b" || b.State != "running" || b.Code != "" || len(b.Entries) != 0 || len(b.Artifacts) != 0 {
		t.Fatalf("second result not deferred: %+v", b)
	}
	if c := got[2]; c.State != "done" || len(c.Artifacts) != 1 {
		t.Fatalf("small result after a deferred one: %+v", c.State)
	}
	if n := EncodedLen(got); n > MaxPrefillReportBytes+64 {
		t.Fatalf("bounded report %d bytes", n)
	}
	// The caller's list is untouched.
	if list[1].State != "done" || len(list[1].Artifacts) != 1 {
		t.Fatal("input list changed")
	}
}

// TestRouteSourceConfigRoundTrip: a route source's config travels in
// prefill runs when set and is left out when nil.
func TestRouteSourceConfigRoundTrip(t *testing.T) {
	with := MirrorRouteSource{Name: "github", Type: "files", Config: map[string]string{"base_url": "https://github.com"}}
	raw, err := json.Marshal(with)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(raw), `"config":{"base_url":"https://github.com"}`) {
		t.Fatalf("encoded %s, want the config", raw)
	}
	var back MirrorRouteSource
	if err := json.Unmarshal(raw, &back); err != nil {
		t.Fatal(err)
	}
	if back.Config["base_url"] != "https://github.com" {
		t.Fatalf("decoded config %v", back.Config)
	}
	raw, err = json.Marshal(MirrorRouteSource{Name: "pypi", Type: "pypi"})
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(raw), "config") {
		t.Fatalf("encoded %s, want no config", raw)
	}
}

func TestRouteSourcePortOffset(t *testing.T) {
	var s MirrorRouteSource
	if err := json.Unmarshal([]byte(`{"name":"dockerhub","type":"oci","port_offset":0}`), &s); err != nil || s.PortOffset == nil || *s.PortOffset != 0 {
		t.Fatalf("decoded %+v, %v; want offset 0", s, err)
	}
	raw, _ := json.Marshal(s)
	if !strings.Contains(string(raw), `"port_offset":0`) {
		t.Fatalf("encoded %s, want port_offset", raw)
	}
	var none MirrorRouteSource
	if err := json.Unmarshal([]byte(`{"name":"pypi","type":"pypi"}`), &none); err != nil || none.PortOffset != nil {
		t.Fatalf("decoded %+v, %v; want nil offset", none, err)
	}
	raw, _ = json.Marshal(none)
	if strings.Contains(string(raw), "port_offset") {
		t.Fatalf("encoded %s, want no port_offset", raw)
	}
}

func TestParseDocumentCacheLists(t *testing.T) {
	doc, err := parseDocument([]byte(`{"etag":"x","storage":{"mirror":{"retention":{"mode":"keep","max_bytes":0},"cache_lists":[{"id":"l1","source":"pypi","prefix":"files/","after":"files/a","limit":50}],"cache_deletes":[{"id":"d","source":"pypi","prefix":"p/"}],"cache_entry_deletes":[{"id":"e","source":"pypi","key":"p/k"}]}}}`))
	if err != nil {
		t.Fatal(err)
	}
	m := doc.Storage.Mirror
	if l := m.CacheLists[0]; l.ID != "l1" || l.Source != "pypi" || l.Prefix != "files/" || l.After != "files/a" || l.Limit != 50 {
		t.Fatalf("cache list = %+v", l)
	}
	if d := m.CacheDeletes[0]; d.ID != "d" || d.Prefix != "p/" {
		t.Fatalf("cache delete = %+v", d)
	}
	if d := m.CacheEntryDeletes[0]; d.ID != "e" || d.Source != "pypi" || d.Key != "p/k" {
		t.Fatalf("cache entry delete = %+v", d)
	}
	doc, err = parseDocument([]byte(`{"etag":"x","storage":{"mirror":{"retention":{"mode":"keep","max_bytes":0}}}}`))
	if err != nil {
		t.Fatal(err)
	}
	raw, _ := marshalDocument(doc)
	if !strings.Contains(string(raw), `"cache_lists":[]`) || !strings.Contains(string(raw), `"cache_entry_deletes":[]`) {
		t.Fatalf("nil cache_lists/cache_entry_deletes not normalised: %s", raw)
	}
}

// TestCacheDeleteWireHasNoExact: a cache delete carries only id, source and
// prefix -- the shape a 0.30.0 agent reads -- so an exact delete can never
// reach an agent that would take it for a prefix delete. Exact deletes
// travel only in cache_entry_deletes, which such an agent ignores.
func TestCacheDeleteWireHasNoExact(t *testing.T) {
	raw, err := json.Marshal(MirrorCacheDelete{ID: "d", Source: "pypi", Prefix: "p/"})
	if err != nil {
		t.Fatal(err)
	}
	if got, want := string(raw), `{"id":"d","source":"pypi","prefix":"p/"}`; got != want {
		t.Fatalf("encoded %s, want %s", got, want)
	}
	raw, err = json.Marshal(MirrorCacheEntryDelete{ID: "e", Source: "pypi", Key: "p/k"})
	if err != nil {
		t.Fatal(err)
	}
	if got, want := string(raw), `{"id":"e","source":"pypi","key":"p/k"}`; got != want {
		t.Fatalf("encoded %s, want %s", got, want)
	}
}

// TestPrefillBudgetShrinksByLists: the prefill part of a report is bounded
// by the budget it is given, which the serving side lowers by the size of
// the cache list results.
func TestPrefillBudgetShrinksByLists(t *testing.T) {
	mk := func(id string, n int) MirrorPrefillResult {
		return MirrorPrefillResult{RunID: id, State: "done", Entries: []MirrorPrefillEntryResult{}, Artifacts: prefillArtifacts(n)}
	}
	list := []MirrorPrefillResult{mk("a", 1<<10), mk("b", 300<<10), mk("c", 300<<10)}
	full := BoundPrefillReport(list, MaxPrefillReportBytes)
	if full[2].State != "done" || len(full[2].Artifacts) != 1 {
		t.Fatalf("with the whole budget the third result goes whole: %+v", full[2].State)
	}
	lists := 60 << 10
	small := BoundPrefillReport(list, MaxPrefillReportBytes-lists)
	if n := EncodedLen(small); n > MaxPrefillReportBytes-lists+64 {
		t.Fatalf("prefill part %d bytes over the shrunken budget", n)
	}
	if small[2].State != "running" || len(small[2].Artifacts) != 0 {
		t.Fatalf("third result not deferred: %+v", small[2])
	}
}

func TestBoundCacheListResult(t *testing.T) {
	mk := func(n int) MirrorCacheListResult {
		r := MirrorCacheListResult{ID: "l", State: "done", Entries: []MirrorCacheEntry{}, Matched: n}
		for i := range n {
			r.Entries = append(r.Entries, MirrorCacheEntry{Key: fmt.Sprintf("k%03d%s", i, strings.Repeat("x", 100))})
		}
		return r
	}
	r := mk(10)
	if got := BoundCacheListResult(r, "a"); len(got.Entries) != 10 || got.Next != "" {
		t.Fatalf("within the bound changed: %d %q", len(got.Entries), got.Next)
	}
	one := EncodedLen(mk(1))
	got := boundCacheListResult(r, "a", one+len(`,"next":""`)+300)
	if len(got.Entries) == 0 || len(got.Entries) >= 10 || got.Next != got.Entries[len(got.Entries)-1].Key || EncodedLen(got) > one+len(`,"next":""`)+300 {
		t.Fatalf("cut = %d entries next %q", len(got.Entries), got.Next)
	}
	// Not even one entry fits: next resumes at after.
	if got := boundCacheListResult(r, "after-key", 20); len(got.Entries) != 0 || got.Next != "after-key" {
		t.Fatalf("empty cut = %d next %q", len(got.Entries), got.Next)
	}
}

// TestMirrorSourceSpecSyncWire pins the sync fields of a served source: they
// round-trip, are omitted when unset, and an unknown field never breaks the
// parse.
func TestMirrorSourceSpecSyncWire(t *testing.T) {
	const withSync = `{"name":"pypi","type":"pypi","config":{},"redirect_hosts":[],"sync":true,"sync_peers":[{"server_id":"s2","host":"10.0.0.2","port":8700,"tls":true,"server_name":"s2.example"}]}`
	var spec MirrorSourceSpec
	if err := json.Unmarshal([]byte(withSync), &spec); err != nil {
		t.Fatal(err)
	}
	if !spec.Sync || len(spec.SyncPeers) != 1 || spec.SyncPeers[0].ServerID != "s2" || spec.SyncPeers[0].Port != 8700 {
		t.Fatalf("spec = %+v", spec)
	}
	raw, err := json.Marshal(spec)
	if err != nil {
		t.Fatal(err)
	}
	if string(raw) != withSync {
		t.Fatalf("round trip:\n got %s\nwant %s", raw, withSync)
	}
	raw, err = json.Marshal(MirrorSourceSpec{Name: "pypi", Type: "pypi"})
	if err != nil {
		t.Fatal(err)
	}
	for _, absent := range []string{`"sync"`, `"sync_peers"`} {
		if strings.Contains(string(raw), absent) {
			t.Errorf("unset spec carries %s: %s", absent, raw)
		}
	}
	if err := json.Unmarshal([]byte(`{"name":"x","type":"pypi","future_field":1}`), &spec); err != nil {
		t.Fatalf("unknown field: %v", err)
	}
}

// TestCopyJobSharedWire pins the wire names of a shared package and a
// dependant's copy entry, exactly as the gateway sends them: the package's
// shared flag, the entry's as_dependency flag and its dependencies by key and
// digest.
func TestCopyJobSharedWire(t *testing.T) {
	raw := `{"job_id":"j","package":{"id":"p","kind":"binary","name":"cudart","version":"b1","variant":"cuda-12.4","shared":true,"files":[]},` +
		`"as_dependency":true,"dependencies":[{"kind":"binary","category":"","name":"cudart","version":"b1","variant":"cuda-12.4","digest":"ab"}]}`
	var c CopyJob
	if err := json.Unmarshal([]byte(raw), &c); err != nil {
		t.Fatal(err)
	}
	want := DependencyRef{Kind: "binary", Name: "cudart", Version: "b1", Variant: "cuda-12.4", Digest: "ab"}
	if !c.Package.Shared || !c.AsDependency || len(c.Dependencies) != 1 || c.Dependencies[0] != want {
		t.Fatalf("decoded = %+v", c)
	}
	out, _ := json.Marshal(CopyJob{JobID: "j"})
	for _, k := range []string{"as_dependency", "dependencies", "shared"} {
		if strings.Contains(string(out), k) {
			t.Fatalf("an unset %s travels: %s", k, out)
		}
	}
}

// extractDoc is a storage section with one extract, the shape the gateway
// sends to an agent declaring storage_content_store.
const extractDoc = `{"etag":"x1","storage":{"uploads":[],"hf_lists":[],"hf_imports":[],"deletes":[],"grants":[],` +
	`"extracts":[{"job_id":"sjb_x","shared":{"id":"spk_s","kind":"model","category":"chat","name":"proj","version":"1","variant":"","platform":"","archive_format":"",` +
	`"files":[{"rel_path":"mmproj.gguf","size":3,"sha256":"aa"}],"shared":true},"packages":["spk_a","spk_b"],"files":["aa"]}]}}`

// TestExtractWire round-trips an extract through parseDocument and
// marshalDocument byte for byte, omits extracts when there are none, and pins
// the result's package list.
func TestExtractWire(t *testing.T) {
	doc, err := parseDocument([]byte(extractDoc))
	if err != nil {
		t.Fatal(err)
	}
	x := doc.Storage.Extracts
	if len(x) != 1 || x[0].JobID != "sjb_x" || x[0].Shared.ID != "spk_s" || !x[0].Shared.Shared || x[0].Existing || len(x[0].Packages) != 2 || x[0].Files[0] != "aa" {
		t.Fatalf("extracts = %+v", x)
	}
	raw, err := marshalDocument(doc)
	if err != nil {
		t.Fatal(err)
	}
	if string(raw) != extractDoc {
		t.Fatalf("round trip changed the document:\n got %s\nwant %s", raw, extractDoc)
	}
	raw, _ = json.Marshal(StorageSection{})
	if strings.Contains(string(raw), "extracts") {
		t.Fatalf("an empty extract list travels: %s", raw)
	}
	raw, _ = json.Marshal(JobResult{Packages: []PackageResult{{ID: "spk_a", Files: []FileSpec{{RelPath: "a", Size: 1, SHA256: "bb"}}, Entries: json.RawMessage(`[]`), UnpackedBytes: 4}}})
	if want := `{"packages":[{"id":"spk_a","files":[{"rel_path":"a","size":1,"sha256":"bb"}],"entries":[],"unpacked_bytes":4}]}`; string(raw) != want {
		t.Fatalf("result = %s, want %s", raw, want)
	}
	raw, _ = json.Marshal(PackageResult{ID: "spk_s", Files: []FileSpec{}, Descriptor: json.RawMessage(`{"platform":"linux-x86_64"}`)})
	if want := `{"id":"spk_s","files":[],"descriptor":{"platform":"linux-x86_64"}}`; string(raw) != want {
		t.Fatalf("shared result = %s, want %s", raw, want)
	}
	planned, err := parseDocument([]byte(`{"etag":"p","storage":{"extracts":[{"job_id":"sjb_y","shared":{"id":"spk_t","kind":"binary"},"packages":["spk_a"],"files":["aa"],"library_dirs":["build/bin","lib"]}]}}`))
	if err != nil || planned.Storage == nil || len(planned.Storage.Extracts) != 1 || strings.Join(planned.Storage.Extracts[0].LibraryDirs, ",") != "build/bin,lib" {
		t.Fatalf("planned library dirs = %+v, %v", planned.Storage, err)
	}
	acked, err := parseDocument([]byte(`{"etag":"a","storage":{"uploads":[],"hf_lists":[],"hf_imports":[],"deletes":[],"grants":[],"extract_acks":["sjb_x"]}}`))
	if err != nil || acked.Storage == nil || len(acked.Storage.ExtractAcks) != 1 || acked.Storage.ExtractAcks[0] != "sjb_x" {
		t.Fatalf("acks = %+v, %v", acked.Storage, err)
	}
	raw, _ = json.Marshal(StorageSection{})
	if strings.Contains(string(raw), "extract_acks") {
		t.Fatalf("an empty ack list travels: %s", raw)
	}
}

// TestGitHubWire pins the wire names of a GitHub listing request, a GitHub
// import and a listing result, exactly as the gateway reads and writes them.
func TestGitHubWire(t *testing.T) {
	raw := `{"etag":"g","storage":{"uploads":[],"hf_lists":[],"hf_imports":[],"deletes":[],"grants":[],` +
		`"github_lists":[{"id":"l1","repo":"ggml-org/llama.cpp"}],` +
		`"github_imports":[{"job_id":"sjb_1","package_id":"spk_1","repo":"ggml-org/llama.cpp","tag":"b13335","asset_id":42,` +
		`"asset_name":"llama-b13335-bin-win-cuda-12.4-x64.zip","size":7,"sha256":"ab","name":"llama","version":"b13335",` +
		`"variant":"cuda-12.4","platform":"windows-x86_64","shared":true}]}}`
	doc, err := parseDocument([]byte(raw))
	if err != nil {
		t.Fatal(err)
	}
	want := GitHubImport{
		JobID: "sjb_1", PackageID: "spk_1", Repo: "ggml-org/llama.cpp", Tag: "b13335", AssetID: 42,
		AssetName: "llama-b13335-bin-win-cuda-12.4-x64.zip", Size: 7, SHA256: "ab", Name: "llama", Version: "b13335",
		Variant: "cuda-12.4", Platform: "windows-x86_64", Shared: true,
	}
	st := doc.Storage
	if len(st.GitHubLists) != 1 || st.GitHubLists[0] != (GitHubList{ID: "l1", Repo: "ggml-org/llama.cpp"}) ||
		len(st.GitHubImports) != 1 || st.GitHubImports[0] != want {
		t.Fatalf("storage = %+v", st)
	}
	reset := time.Date(2026, 12, 16, 10, 0, 0, 0, time.UTC)
	published := time.Date(2026, 12, 15, 9, 30, 0, 0, time.UTC)
	out, err := json.Marshal(Report{Jobs: []JobReport{}, GitHubLists: []GitHubListResult{
		{ID: "l1", Releases: []GitHubRelease{{
			Tag: "b1", PublishedAt: published, Prerelease: true, AssetsTruncated: true,
			Assets: []GitHubAsset{{ID: 42, Name: "a.zip", Size: 7, SHA256: "ab"}},
		}}, Truncated: true},
		{ID: "l2", ErrorCode: "github.rate_limited", ErrorMessage: "m", RateLimitReset: &reset},
	}})
	if err != nil {
		t.Fatal(err)
	}
	wantJSON := `{"jobs":[],"github_lists":[` +
		`{"id":"l1","releases":[{"tag":"b1","published_at":"2026-12-15T09:30:00Z","prerelease":true,"assets":[{"id":42,"name":"a.zip","size":7,"sha256":"ab"}],"assets_truncated":true}],"truncated":true},` +
		`{"id":"l2","error_code":"github.rate_limited","error_message":"m","rate_limit_reset":"2026-12-16T10:00:00Z"}]}`
	if string(out) != wantJSON {
		t.Fatalf("report =\n%s\nwant\n%s", out, wantJSON)
	}
	absent, _ := json.Marshal(StorageSection{})
	if strings.Contains(string(absent), "github") {
		t.Fatalf("an empty section carries github lists: %s", absent)
	}
}

// TestBoundGitHubListResult keeps a result within the bound by dropping its
// oldest releases (the tail), marking it truncated; one within the bound is
// unchanged.
func TestBoundGitHubListResult(t *testing.T) {
	rel := func(tag string) GitHubRelease {
		as := make([]GitHubAsset, 40)
		for i := range as {
			as[i] = GitHubAsset{ID: int64(i + 1), Name: strings.Repeat("n", 60) + ".zip", Size: 1 << 30, SHA256: strings.Repeat("a", 64)}
		}
		return GitHubRelease{Tag: tag, Assets: as}
	}
	small := GitHubListResult{ID: "l", Releases: []GitHubRelease{rel("b2"), rel("b1")}}
	if got := BoundGitHubListResult(small); got.Truncated || len(got.Releases) != 2 {
		t.Fatalf("small result changed: truncated=%v releases=%d", got.Truncated, len(got.Releases))
	}
	big := GitHubListResult{ID: "l"}
	for i := 100; i > 0; i-- {
		big.Releases = append(big.Releases, rel("b"+strconv.Itoa(i)))
	}
	got := BoundGitHubListResult(big)
	if !got.Truncated || len(got.Releases) == 0 || len(got.Releases) >= 100 || got.Releases[0].Tag != "b100" {
		t.Fatalf("big result: truncated=%v releases=%d", got.Truncated, len(got.Releases))
	}
	if n := EncodedLen(got); n > MaxGitHubListResultBytes {
		t.Fatalf("bounded result encodes to %d bytes", n)
	}
	got.Releases = append(got.Releases, big.Releases[len(got.Releases)])
	if EncodedLen(got) <= MaxGitHubListResultBytes {
		t.Fatal("not the longest leading run of releases")
	}
}

// TestParseDocumentNormalisesAreas pins the storage.areas section: a missing
// list and a missing keys list come back as empty non-nil slices, and the
// wire names are the contract with the gateway.
func TestParseDocumentNormalisesAreas(t *testing.T) {
	doc, err := parseDocument([]byte(`{"etag":"a1","storage":{}}`))
	if err != nil {
		t.Fatal(err)
	}
	if doc.Storage.Areas == nil || len(doc.Storage.Areas) != 0 {
		t.Fatalf("areas = %#v, want an empty non-nil slice", doc.Storage.Areas)
	}

	doc, err = parseDocument([]byte(`{"etag":"a2","storage":{"areas":[` +
		`{"area_id":"far_` + strings.Repeat("a", 32) + `","quota_bytes":1024},` +
		`{"area_id":"far_` + strings.Repeat("b", 32) + `","quota_bytes":0,"keys":[{"secret_sha256":"` + strings.Repeat("c", 64) + `","access":"rw"}]}]}}`))
	if err != nil {
		t.Fatal(err)
	}
	a := doc.Storage.Areas
	if len(a) != 2 || a[0].Keys == nil || len(a[0].Keys) != 0 || a[0].QuotaBytes != 1024 {
		t.Fatalf("areas[0] = %#v", a[0])
	}
	if len(a[1].Keys) != 1 || a[1].Keys[0].Access != "rw" || a[1].Keys[0].SecretSHA256 != strings.Repeat("c", 64) {
		t.Fatalf("areas[1] = %#v", a[1])
	}
	raw, err := json.Marshal(a[0])
	if err != nil {
		t.Fatal(err)
	}
	if want := `{"area_id":"far_` + strings.Repeat("a", 32) + `","quota_bytes":1024,"keys":[]}`; string(raw) != want {
		t.Fatalf("AreaGrant wire = %s, want %s", raw, want)
	}

	rep, err := json.Marshal(Report{Jobs: []JobReport{}, Areas: []AreaReport{{AreaID: "far_x", StoredBytes: 1, ChunkCount: 2, HeadSeq: 3, OldestSeq: 4, CheckpointSeq: 5, EntriesSinceCheckpoint: 6}}})
	if err != nil {
		t.Fatal(err)
	}
	want := `{"jobs":[],"areas":[{"area_id":"far_x","stored_bytes":1,"chunk_count":2,"head_seq":3,"oldest_seq":4,"checkpoint_seq":5,"entries_since_checkpoint":6}]}`
	if string(rep) != want {
		t.Fatalf("Report wire = %s, want %s", rep, want)
	}
}

// TestCopyJobImageRoundTrip pins the wire names of an image copy: set exactly
// for an image package, absent otherwise.
func TestCopyJobImageRoundTrip(t *testing.T) {
	job := CopyJob{JobID: "j", Image: &ImageCopy{
		IndexDigest: "sha256:i", Platform: "linux/arm64", ManifestDigest: "sha256:m", ConfigDigest: "sha256:c", Bytes: 42,
	}}
	raw, err := json.Marshal(job)
	if err != nil {
		t.Fatal(err)
	}
	want := `"image":{"index_digest":"sha256:i","platform":"linux/arm64","manifest_digest":"sha256:m","config_digest":"sha256:c","bytes":42}`
	if !strings.Contains(string(raw), want) {
		t.Fatalf("%s lacks %s", raw, want)
	}
	var back CopyJob
	if err := json.Unmarshal(raw, &back); err != nil || back.Image == nil || *back.Image != *job.Image {
		t.Fatalf("round trip = %+v, %v", back.Image, err)
	}
	raw, _ = json.Marshal(CopyJob{JobID: "j"})
	if strings.Contains(string(raw), `"image"`) {
		t.Fatalf("empty image travels: %s", raw)
	}
	if PhaseImporting != "importing" || PhasePreparing != "preparing" {
		t.Fatalf("phases = %q %q", PhaseImporting, PhasePreparing)
	}
}
