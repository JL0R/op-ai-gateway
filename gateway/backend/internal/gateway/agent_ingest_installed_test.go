// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package gateway

import (
	"context"
	"encoding/json"
	"op-ai-gateway/internal/portal"
	"op-ai-gateway/internal/routing"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func ingestInstalledSample(t *testing.T, srv *Server, extra string) {
	t.Helper()
	raw := `{"host":{"cpu_util_pct":1}` + extra + `}`
	var req agentTelemetryRequest
	if err := json.Unmarshal([]byte(raw), &req); err != nil {
		t.Fatal(err)
	}
	if err := srv.ingestTelemetrySample(context.Background(), transfersServerID, req, json.RawMessage(raw)); err != nil {
		t.Fatalf("ingest: %v", err)
	}
}

func installedJobIDs(t *testing.T, srv *Server) []string {
	t.Helper()
	rows, err := srv.Routes.InstalledPackages(context.Background(), transfersServerID)
	if err != nil {
		t.Fatal(err)
	}
	ids := []string{}
	for _, r := range rows {
		ids = append(ids, r.InstallJobID)
	}
	return ids
}

func installedEntry(job, name string) string {
	return `{"job_id":"` + job + `","package_id":"spk_1","kind":"binary","name":"` + name + `","version":"b1","digest":"` +
		strings.Repeat("ab", 32) + `","path":"/opt/bin/` + name + `","files":2,"bytes":99,"installed_at":"2026-12-08T09:00:00Z"}`
}

// TestIngestInstalledPackagesDelta pins the three states of the field (absent
// keeps, [] clears), the validation (invalid entries are dropped, the rest kept)
// and the oversize rule (a list over the bound is ignored whole).
func TestIngestInstalledPackagesDelta(t *testing.T) {
	srv := NewTestServer()
	ingestInstalledSample(t, srv, `,"installed_packages":[`+installedEntry("sjb_a", "llama")+`,`+installedEntry("sjb_b", "vllm")+`]`)
	if got := strings.Join(installedJobIDs(t, srv), ","); got != "sjb_a,sjb_b" {
		t.Fatalf("after first delta = %s", got)
	}
	rows, _ := srv.Routes.InstalledPackages(context.Background(), transfersServerID)
	if r := rows[0]; r.Kind != "binary" || r.Name != "llama" || r.Version != "b1" || r.Path != "/opt/bin/llama" || r.Files != 2 ||
		r.Bytes != 99 || r.PackageID != "spk_1" || !r.InstalledAt.Equal(time.Date(2026, 12, 8, 9, 0, 0, 0, time.UTC)) {
		t.Fatalf("row = %+v", r)
	}

	// Absent keeps.
	ingestInstalledSample(t, srv, ``)
	if got := strings.Join(installedJobIDs(t, srv), ","); got != "sjb_a,sjb_b" {
		t.Fatalf("an absent field must keep the inventory, got %s", got)
	}
	// A delta replaces wholesale.
	ingestInstalledSample(t, srv, `,"installed_packages":[`+installedEntry("sjb_b", "vllm")+`]`)
	if got := strings.Join(installedJobIDs(t, srv), ","); got != "sjb_b" {
		t.Fatalf("after replace = %s", got)
	}
	// [] clears.
	ingestInstalledSample(t, srv, `,"installed_packages":[]`)
	if got := installedJobIDs(t, srv); len(got) != 0 {
		t.Fatalf("[] must clear, got %v", got)
	}
}

// installedNoteRecorder records the inventory notes the ingest hands the
// portal.
type installedNoteRecorder struct {
	portal.API
	notes []string
}

func (r *installedNoteRecorder) NoteInstalledPackagesReported(serverID string, _ time.Time) {
	r.notes = append(r.notes, serverID)
}

// TestIngestInstalledPackagesNotesPortal pins that a stored inventory, an
// empty one included, is noted with the portal (retention trusts only a
// fresh inventory), and that a sample without the field or with an
// oversized list notes nothing.
func TestIngestInstalledPackagesNotesPortal(t *testing.T) {
	srv := NewTestServer()
	rec := &installedNoteRecorder{API: srv.Portal}
	srv.Portal = rec
	ingestInstalledSample(t, srv, `,"installed_packages":[`+installedEntry("sjb_a", "llama")+`]`)
	ingestInstalledSample(t, srv, ``)
	ingestInstalledSample(t, srv, `,"installed_packages":[]`)
	list := make([]string, maxInstalledPackagesPerSample+1)
	for i := range list {
		list[i] = installedEntry("sjb_"+strconv.Itoa(i), "llama")
	}
	ingestInstalledSample(t, srv, `,"installed_packages":[`+strings.Join(list, ",")+`]`)
	if got := strings.Join(rec.notes, ","); got != transfersServerID+","+transfersServerID {
		t.Fatalf("notes = %q, want two for %s", got, transfersServerID)
	}
}

func TestIngestInstalledPackagesDropsInvalidEntries(t *testing.T) {
	srv := NewTestServer()
	digest := strings.Repeat("ab", 32)
	entry := func(mod func(m map[string]any)) string {
		m := map[string]any{
			"job_id": "sjb_ok", "package_id": "spk_1", "kind": "model", "category": "chat", "name": "qwen",
			"digest": digest, "path": "/models/chat/qwen", "files": 1, "bytes": 5, "installed_at": "2026-12-08T09:00:00Z",
		}
		mod(m)
		raw, _ := json.Marshal(m)
		return string(raw)
	}
	var list []string
	add := func(mod func(m map[string]any)) { list = append(list, entry(mod)) }
	add(func(m map[string]any) {})                                              // valid
	add(func(m map[string]any) { m["job_id"] = "sjb_ok2"; m["name"] = "../x" }) // bad name
	add(func(m map[string]any) { m["job_id"] = "a/b" })                         // bad job id
	add(func(m map[string]any) { m["job_id"] = "sjb_k"; m["kind"] = "other" })  // bad kind
	add(func(m map[string]any) { m["job_id"] = "sjb_c"; m["category"] = "nope" })
	add(func(m map[string]any) { m["job_id"] = "sjb_v"; m["version"] = "a b" })
	add(func(m map[string]any) { m["job_id"] = "sjb_d"; m["digest"] = "ABCD" })
	add(func(m map[string]any) { m["job_id"] = "sjb_d2"; m["digest"] = strings.ToUpper(digest) })
	add(func(m map[string]any) { m["job_id"] = "sjb_p"; m["path"] = "relative/path" })
	add(func(m map[string]any) { m["job_id"] = "sjb_p2"; m["path"] = "" })
	add(func(m map[string]any) { m["job_id"] = "sjb_p3"; m["path"] = "/" + strings.Repeat("x", 5000) })
	add(func(m map[string]any) { m["job_id"] = "sjb_pk"; m["package_id"] = "bad id" })
	add(func(m map[string]any) { m["job_id"] = "sjb_ok"; m["name"] = "duplicate-job-id" }) // repeats the first
	add(func(m map[string]any) { m["job_id"] = "sjb_win"; m["path"] = `C:\opt\models\qwen` })
	add(func(m map[string]any) { m["job_id"] = "sjb_unc"; m["path"] = `\\host\share\qwen` })
	add(func(m map[string]any) {
		m["job_id"] = "sjb_neg"
		m["files"] = -3
		m["bytes"] = -9
		delete(m, "installed_at")
	})
	add(func(m map[string]any) { m["job_id"] = "sjb_big"; m["files"] = int64(1) << 40 })
	// The reserved variant "_", and a model variant without a version.
	add(func(m map[string]any) { m["job_id"] = "sjb_us"; m["version"] = "v1"; m["variant"] = "_" })
	add(func(m map[string]any) { m["job_id"] = "sjb_nv"; m["variant"] = "q4" })
	ingestInstalledSample(t, srv, `,"installed_packages":[`+strings.Join(list, ",")+`]`)
	if got := strings.Join(installedJobIDs(t, srv), ","); got != "sjb_big,sjb_neg,sjb_ok,sjb_unc,sjb_win" {
		t.Fatalf("kept = %s, want only the valid entries", got)
	}
	rows, _ := srv.Routes.InstalledPackages(context.Background(), transfersServerID)
	for _, r := range rows {
		switch r.InstallJobID {
		case "sjb_ok":
			if r.Name != "qwen" {
				t.Fatalf("a repeated job id must keep the first entry: %+v", r)
			}
		case "sjb_big":
			if r.Files != 1<<31-1 {
				t.Fatalf("files not clamped to int32: %+v", r)
			}
		case "sjb_neg":
			if r.Files != 0 || r.Bytes != 0 || r.InstalledAt.IsZero() {
				t.Fatalf("negative counts / missing time not normalised: %+v", r)
			}
		}
	}
}

func TestIngestInstalledPackagesOversizeIgnored(t *testing.T) {
	srv := NewTestServer()
	ingestInstalledSample(t, srv, `,"installed_packages":[`+installedEntry("sjb_keep", "llama")+`]`)
	var list []string
	for i := 0; i <= maxInstalledPackagesPerSample; i++ {
		list = append(list, `{}`)
	}
	ingestInstalledSample(t, srv, `,"installed_packages":[`+strings.Join(list, ",")+`]`)
	if got := strings.Join(installedJobIDs(t, srv), ","); got != "sjb_keep" {
		t.Fatalf("an oversized list must be ignored whole, got %s", got)
	}
}

// TestIngestInstallCapsKeepAllowInstalledBinaries pins that the agent-local
// opt-in survives in the stored install caps document.
func TestIngestInstallCapsKeepAllowInstalledBinaries(t *testing.T) {
	srv := NewTestServer()
	ingestInstalledSample(t, srv, `,"install":{"binaries_dir":true,"models_dir":true,"max_concurrent_transfers":2,"allow_installed_binaries":true}`)
	c, ok, err := srv.Routes.TransferCapabilities(context.Background(), transfersServerID)
	if err != nil || !ok || !strings.Contains(c.InstallJSON, `"allow_installed_binaries":true`) {
		t.Fatalf("stored = %+v ok=%v err=%v", c, ok, err)
	}
}

// TestIngestInstalledWitnessFields pins the witness fields: target, snapshot
// digest and verification round-trip; a missing target is native; a WSL
// entry's path is POSIX only; a malformed target, snapshot digest or
// verification drops the entry.
func TestIngestInstalledWitnessFields(t *testing.T) {
	srv := NewTestServer()
	digest, snap := strings.Repeat("ab", 32), strings.Repeat("cd", 32)
	entry := func(job string, mod func(m map[string]any)) string {
		m := map[string]any{
			"job_id": job, "package_id": "spk_1", "kind": "binary", "name": "llama", "version": "b1",
			"digest": digest, "path": "/opt/bin/llama", "files": 1, "bytes": 5, "installed_at": "2026-12-08T09:00:00Z",
		}
		mod(m)
		raw, _ := json.Marshal(m)
		return string(raw)
	}
	verif := func(state, class, at string) map[string]any {
		v := map[string]any{"state": state, "at": at}
		if class != "" {
			v["class"] = class
		}
		return v
	}
	const at = "2026-12-09T10:00:00Z"
	var list []string
	add := func(job string, mod func(m map[string]any)) { list = append(list, entry(job, mod)) }
	add("sjb_legacy", func(map[string]any) {}) // an older agent: no target, no witness
	add("sjb_wsl", func(m map[string]any) {
		m["target"], m["path"], m["snapshot_digest"] = "wsl:Ubuntu-24.04", "/opt/op/bin/llama", snap
		m["verification"] = verif("ok", "", at)
	})
	add("sjb_fail", func(m map[string]any) {
		m["target"] = "native"
		m["verification"] = verif("failed", "file changed", at)
	})
	add("sjb_t1", func(m map[string]any) { m["target"] = "wsl:-bad" })
	add("sjb_t2", func(m map[string]any) { m["target"] = "Ubuntu" })
	add("sjb_t3", func(m map[string]any) { m["target"] = "wsl:" })
	add("sjb_wp", func(m map[string]any) { m["target"], m["path"] = "wsl:Ubuntu", `C:\opt\llama` })
	add("sjb_wu", func(m map[string]any) { m["target"], m["path"] = "wsl:Ubuntu", `\\host\share\llama` })
	add("sjb_d1", func(m map[string]any) { m["snapshot_digest"] = "abcd" })
	add("sjb_d2", func(m map[string]any) { m["snapshot_digest"] = strings.ToUpper(snap) })
	add("sjb_d3", func(m map[string]any) { m["snapshot_digest"] = strings.Repeat("zz", 32) })
	add("sjb_v1", func(m map[string]any) { m["verification"] = verif("maybe", "", at) })
	add("sjb_v2", func(m map[string]any) { m["verification"] = verif("failed", "it broke at /etc", at) })
	add("sjb_v3", func(m map[string]any) { m["verification"] = verif("ok", "file missing", at) })
	add("sjb_v4", func(m map[string]any) { m["verification"] = verif("failed", "", at) })
	add("sjb_v5", func(m map[string]any) { m["verification"] = map[string]any{"state": "ok"} })
	add("sjb_v6", func(m map[string]any) { m["verification"] = verif("ok", "", "0001-01-01T00:00:00Z") })
	ingestInstalledSample(t, srv, `,"installed_packages":[`+strings.Join(list, ",")+`]`)
	if got := strings.Join(installedJobIDs(t, srv), ","); got != "sjb_fail,sjb_legacy,sjb_wsl" {
		t.Fatalf("kept = %s, want only the valid entries", got)
	}
	rows, _ := srv.Routes.InstalledPackages(context.Background(), transfersServerID)
	want := time.Date(2026, 12, 9, 10, 0, 0, 0, time.UTC)
	for _, r := range rows {
		switch r.InstallJobID {
		case "sjb_legacy":
			if r.Target != "native" || r.SnapshotDigest != "" || r.VerificationState != "" || r.VerificationClass != "" || r.VerifiedAt != nil {
				t.Fatalf("legacy = %+v", r)
			}
		case "sjb_wsl":
			if r.Target != "wsl:Ubuntu-24.04" || r.Path != "/opt/op/bin/llama" || r.SnapshotDigest != snap ||
				r.VerificationState != "ok" || r.VerificationClass != "" || r.VerifiedAt == nil || !r.VerifiedAt.Equal(want) {
				t.Fatalf("wsl = %+v", r)
			}
		case "sjb_fail":
			if r.Target != "native" || r.SnapshotDigest != "" || r.VerificationState != "failed" || r.VerificationClass != "file changed" ||
				r.VerifiedAt == nil || !r.VerifiedAt.Equal(want) {
				t.Fatalf("failed = %+v", r)
			}
		}
	}
}

// TestIngestInstalledPackagesCarriesVariant pins that the agent's variant
// reaches the inventory row and that an unsafe one drops the entry.
func TestIngestInstalledPackagesCarriesVariant(t *testing.T) {
	srv := NewTestServer()
	ok := strings.Replace(installedEntry("sjb_v", "llama"), `"version":"b1"`, `"version":"b1","variant":"cuda-12.4"`, 1)
	bad := strings.Replace(installedEntry("sjb_x", "llama"), `"version":"b1"`, `"version":"b1","variant":"../x"`, 1)
	ingestInstalledSample(t, srv, `,"installed_packages":[`+ok+`,`+bad+`]`)
	rows, err := srv.Routes.InstalledPackages(context.Background(), transfersServerID)
	if err != nil || len(rows) != 1 || rows[0].InstallJobID != "sjb_v" || rows[0].Variant != "cuda-12.4" {
		t.Fatalf("rows = %+v, %v", rows, err)
	}
}

// TestIngestInstalledPackagesCarriesSharedFields: shared, as_dependency and
// the dependencies by key and digest reach the store; an entry with a
// malformed dependency reference (not a safe segment, a digest that is not
// hex, an unknown kind) or more than 32 references is dropped, as is a
// shared entry outside the native target.
func TestIngestInstalledPackagesCarriesSharedFields(t *testing.T) {
	srv := NewTestServer()
	digest := strings.Repeat("ab", 32)
	ref := func(name, d string) string {
		return `{"kind":"binary","category":"","name":"` + name + `","version":"b1","variant":"cuda-12.4","digest":"` + d + `"}`
	}
	with := func(job, extra string) string {
		e := installedEntry(job, "llama")
		return strings.TrimSuffix(e, "}") + "," + extra + "}"
	}
	sh := with("sjb_sh", `"shared":true,"as_dependency":true`)
	dep := with("sjb_dep", `"dependencies":[`+ref("cudart", digest)+`]`)
	badSeg := with("sjb_b1", `"dependencies":[`+ref("../x", digest)+`]`)
	badHex := with("sjb_b2", `"dependencies":[`+ref("cudart", "XYZ")+`]`)
	badKind := with("sjb_b3", `"dependencies":[`+strings.Replace(ref("cudart", digest), `"binary"`, `"tool"`, 1)+`]`)
	many := make([]string, 33)
	for i := range many {
		many[i] = ref("c"+strings.Repeat("x", i), digest)
	}
	tooMany := with("sjb_b4", `"dependencies":[`+strings.Join(many, ",")+`]`)
	wslShared := strings.Replace(with("sjb_b5", `"shared":true`), `"path":"/opt/bin/llama"`, `"path":"/opt/bin/llama","target":"wsl:Ubuntu"`, 1)
	// The agent's ledger rules: a shared package has no dependencies, no
	// reference twice, a binary reference has no category and a version, a
	// model reference a category and a version under its variant, a variant
	// is never the reserved "_".
	sharedWithDeps := with("sjb_b6", `"shared":true,"dependencies":[`+ref("cudart", digest)+`]`)
	dupRefs := with("sjb_b7", `"dependencies":[`+ref("cudart", digest)+","+ref("cudart", digest)+`]`)
	binCategory := with("sjb_b8", `"dependencies":[`+strings.Replace(ref("cudart", digest), `"category":""`, `"category":"chat"`, 1)+`]`)
	binNoVersion := with("sjb_b9", `"dependencies":[`+strings.Replace(ref("cudart", digest), `"version":"b1"`, `"version":""`, 1)+`]`)
	reservedVariant := with("sjb_ba", `"dependencies":[`+strings.Replace(ref("cudart", digest), `"cuda-12.4"`, `"_"`, 1)+`]`)
	model := func(category, version, variant string) string {
		return `{"kind":"model","category":"` + category + `","name":"mmproj","version":"` + version + `","variant":"` + variant + `","digest":"` + digest + `"}`
	}
	modelNoCategory := with("sjb_bb", `"dependencies":[`+model("", "1", "")+`]`)
	modelVariantNoVersion := with("sjb_bc", `"dependencies":[`+model("chat", "", "f16")+`]`)
	modelDep := with("sjb_md", `"dependencies":[`+model("chat", "1", "f16")+`]`)
	ingestInstalledSample(t, srv, `,"installed_packages":[`+strings.Join([]string{
		sh, dep, badSeg, badHex, badKind, tooMany, wslShared,
		sharedWithDeps, dupRefs, binCategory, binNoVersion, reservedVariant, modelNoCategory, modelVariantNoVersion, modelDep,
	}, ",")+`]`)
	rows, err := srv.Routes.InstalledPackages(context.Background(), transfersServerID)
	if err != nil || len(rows) != 3 {
		t.Fatalf("rows = %+v, %v", rows, err)
	}
	by := map[string]int{}
	for i, r := range rows {
		by[r.InstallJobID] = i
	}
	if r := rows[by["sjb_sh"]]; !r.Shared || !r.AsDependency || r.Dependencies != nil {
		t.Fatalf("shared row = %+v", r)
	}
	r := rows[by["sjb_dep"]]
	if r.Shared || r.AsDependency || len(r.Dependencies) != 1 || r.Dependencies[0].Name != "cudart" ||
		r.Dependencies[0].Variant != "cuda-12.4" || r.Dependencies[0].Digest != digest {
		t.Fatalf("dependant row = %+v", r)
	}
}

// installedTimeRecorder records the report times of the inventory notes.
type installedTimeRecorder struct {
	portal.API
	mu    sync.Mutex
	times []time.Time
}

func (r *installedTimeRecorder) NoteInstalledPackagesReported(_ string, at time.Time) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.times = append(r.times, at)
}

func (r *installedTimeRecorder) noted() []time.Time {
	r.mu.Lock()
	defer r.mu.Unlock()
	return slices.Clone(r.times)
}

// installedEntries is a reported list with one entry of job.
func installedEntries(t *testing.T, job string) *[]agentInstalledPackage {
	t.Helper()
	var list []agentInstalledPackage
	if err := json.Unmarshal([]byte(`[`+installedEntry(job, "llama")+`]`), &list); err != nil {
		t.Fatal(err)
	}
	return &list
}

// TestInstalledPackagesOlderReportIgnored pins that a report taken before
// the newest stored inventory neither replaces it nor is noted: older rows
// behind a newer report time would let retention trust an inventory that
// misses a package.
func TestInstalledPackagesOlderReportIgnored(t *testing.T) {
	srv := NewTestServer()
	rec := &installedTimeRecorder{API: srv.Portal}
	srv.Portal = rec
	t1 := time.Date(2026, 12, 16, 9, 0, 0, 0, time.UTC)
	t2 := t1.Add(time.Second)
	srv.writeBackInstalledPackages(context.Background(), transfersServerID, installedEntries(t, "sjb_new"), t2)
	srv.writeBackInstalledPackages(context.Background(), transfersServerID, installedEntries(t, "sjb_old"), t1)
	if got := strings.Join(installedJobIDs(t, srv), ","); got != "sjb_new" {
		t.Fatalf("inventory after an older report = %s, want sjb_new", got)
	}
	if got := rec.noted(); !slices.Equal(got, []time.Time{t2}) {
		t.Fatalf("notes = %v, want only %v", got, t2)
	}
	// An equal or newer report still replaces.
	srv.writeBackInstalledPackages(context.Background(), transfersServerID, installedEntries(t, "sjb_same"), t2)
	if got := strings.Join(installedJobIDs(t, srv), ","); got != "sjb_same" {
		t.Fatalf("inventory after an equal report = %s, want sjb_same", got)
	}
}

// blockingInstalledStore holds the first inventory replace until released.
type blockingInstalledStore struct {
	routing.Store
	entered chan struct{}
	release chan struct{}
	calls   atomic.Int32
}

func (b *blockingInstalledStore) ReplaceInstalledPackages(ctx context.Context, serverID string, pkgs []routing.InstalledPackage) error {
	if b.calls.Add(1) == 1 {
		close(b.entered)
		<-b.release
	}
	return b.Store.ReplaceInstalledPackages(ctx, serverID, pkgs)
}

// TestInstalledPackagesWritesSerialized pins that two inventory writes of
// one server do not interleave: the second waits while the first replaces
// and notes, then an older one is dropped and a newer one lands, in both
// orders.
func TestInstalledPackagesWritesSerialized(t *testing.T) {
	t1 := time.Date(2026, 12, 16, 9, 0, 0, 0, time.UTC)
	t2 := t1.Add(time.Second)
	for _, tc := range []struct {
		name                string
		first, second       time.Time
		wantJob             string
		wantNotes           []time.Time
		firstJob, secondJob string
	}{
		{name: "newer first", first: t2, second: t1, firstJob: "sjb_new", secondJob: "sjb_old", wantJob: "sjb_new", wantNotes: []time.Time{t2}},
		{name: "older first", first: t1, second: t2, firstJob: "sjb_old", secondJob: "sjb_new", wantJob: "sjb_new", wantNotes: []time.Time{t1, t2}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv := NewTestServer()
			rec := &installedTimeRecorder{API: srv.Portal}
			srv.Portal = rec
			store := &blockingInstalledStore{Store: srv.Routes, entered: make(chan struct{}), release: make(chan struct{})}
			srv.Routes = store
			first, second := installedEntries(t, tc.firstJob), installedEntries(t, tc.secondJob)
			var wg sync.WaitGroup
			wg.Go(func() { srv.writeBackInstalledPackages(context.Background(), transfersServerID, first, tc.first) })
			<-store.entered
			wg.Go(func() { srv.writeBackInstalledPackages(context.Background(), transfersServerID, second, tc.second) })
			time.Sleep(100 * time.Millisecond)
			if n := store.calls.Load(); n != 1 {
				close(store.release)
				wg.Wait()
				t.Fatalf("replaces while the first write held its replace = %d, want 1", n)
			}
			close(store.release)
			wg.Wait()
			if got := strings.Join(installedJobIDs(t, srv), ","); got != tc.wantJob {
				t.Fatalf("inventory = %s, want %s", got, tc.wantJob)
			}
			if got := rec.noted(); !slices.Equal(got, tc.wantNotes) {
				t.Fatalf("notes = %v, want %v", got, tc.wantNotes)
			}
		})
	}
}

// TestInstalledPackagesOrderedByMonotonicReceipt pins that a sample's
// inventory write is ordered and noted by a receive time that keeps its
// monotonic reading: a wall-clock step on the gateway host must not drop
// every later inventory as older, nor let the portal's retention marks
// compare it by wall time.
func TestInstalledPackagesOrderedByMonotonicReceipt(t *testing.T) {
	srv := NewTestServer()
	rec := &installedTimeRecorder{API: srv.Portal}
	srv.Portal = rec
	ingestInstalledSample(t, srv, `,"installed_packages":[`+installedEntry("sjb_a", "llama")+`]`)
	got := rec.noted()
	if len(got) != 1 || !strings.Contains(got[0].String(), " m=") {
		t.Fatalf("noted receive times = %v, want one with a monotonic reading", got)
	}
	w := srv.lockInstalledWrite(transfersServerID)
	at := w.at
	w.mu.Unlock()
	if !strings.Contains(at.String(), " m=") {
		t.Fatalf("stored write time %v has no monotonic reading", at)
	}
}
