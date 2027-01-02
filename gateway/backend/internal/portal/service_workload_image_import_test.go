// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package portal

import (
	"errors"
	"op-ai-gateway/internal/routing"
	"slices"
	"testing"
	"time"
)

// refImportFixture is an image upload fixture whose storage server is marked
// as an image storage server and whose workload module is on.
type refImportFixture struct {
	uploadFixture
}

func newRefImportFixture(t *testing.T) refImportFixture {
	t.Helper()
	f := refImportFixture{newImageUploadFixture(t)}
	setWorkloadModule(t, f.e.svc, true)
	if err := f.e.routes.SetServerStorageWorkloadImages(f.e.ctx, f.st.ID, true); err != nil {
		t.Fatal(err)
	}
	return f
}

const refBuiltAt = "2027-01-01T10:00:00Z"

// refManifest is a build manifest with agent-codex 2.16.1 at index digest
// imageDigest(d), built at builtAt.
func refManifest(builtAt, d string) ReferenceImageManifest {
	return ReferenceImageManifest{
		Schema: 1, BuiltAt: builtAt, GitRevision: "0123abcd",
		Images: []ReferenceImage{{
			Name: "agent-codex", VersionLabel: "2.16.1", IndexDigest: imageDigest(d), IndexSize: 100, Dir: "agent-codex",
			Platforms: []ReferenceImagePlatform{{Platform: "linux/amd64", ManifestDigest: imageDigest("2"), ConfigDigest: imageDigest("4"), Bytes: 3030}},
			TarSize:   8192,
		}},
	}
}

// uploadJobs lists the upload jobs of the fixture's storage server.
func (f refImportFixture) uploadJobs(t *testing.T) []routing.StorageJob {
	t.Helper()
	jobs, err := f.e.routes.StorageJobsByServer(f.e.ctx, f.st.ID, false, 0)
	if err != nil {
		t.Fatal(err)
	}
	return slices.DeleteFunc(jobs, func(j routing.StorageJob) bool { return j.Kind != routing.StorageJobUpload })
}

// plan is the automatic plan of m at now, or with manual a manual one onto
// the fixture's storage server.
func (f refImportFixture) plan(t *testing.T, m ReferenceImageManifest, now time.Time, manual bool) []ReferenceImageImport {
	t.Helper()
	var (
		imports []ReferenceImageImport
		err     error
	)
	if manual {
		imports, err = f.e.svc.planReferenceImageImports(f.e.ctx, m, now, map[string]bool{f.st.ID: true})
	} else {
		imports, err = f.e.svc.PlanReferenceImageImports(f.e.ctx, m, now)
	}
	if err != nil {
		t.Fatal(err)
	}
	return imports
}

// restart drops what the import keeps in memory, as a gateway restart does:
// the store is all a new process finds.
func (f refImportFixture) restart() {
	f.e.svc.refImports = referenceImportRuntime{}
}

// importRow is the WorkloadImageImports row of name on the fixture's
// storage server.
func (f refImportFixture) importRow(t *testing.T, name string) (ReferenceImageImportDTO, ReferenceImageServerImportDTO) {
	t.Helper()
	dto, err := f.e.svc.WorkloadImageImports(f.e.ctx, f.owner)
	if err != nil {
		t.Fatal(err)
	}
	i := slices.IndexFunc(dto.Images, func(img ReferenceImageImportDTO) bool { return img.Name == name })
	if i < 0 {
		t.Fatalf("imports = %+v, no %s", dto, name)
	}
	img := dto.Images[i]
	j := slices.IndexFunc(img.Servers, func(r ReferenceImageServerImportDTO) bool { return r.ServerID == f.st.ID })
	if j < 0 {
		return img, ReferenceImageServerImportDTO{}
	}
	return img, img.Servers[j]
}

func TestReferenceVersion(t *testing.T) {
	d := imageDigest("a")
	if got := referenceVersion("2.16.1", d); got != "2.16.1-"+hexOf("a")[:12] {
		t.Fatalf("labelled = %q", got)
	}
	if got := referenceVersion("", d); got != "ref-"+hexOf("a")[:12] {
		t.Fatalf("unlabelled = %q", got)
	}
	// A label that would not make a safe segment falls back to ref-.
	if got := referenceVersion("a/b", d); got != "ref-"+hexOf("a")[:12] {
		t.Fatalf("unsafe label = %q", got)
	}
}

func TestImageStorageServersDefault(t *testing.T) {
	f := newImageUploadFixture(t)
	ctx, svc, routes := f.e.ctx, f.e.svc, f.e.routes
	ids := func(servers []routing.AIServer) []string {
		out := []string{}
		for _, s := range servers {
			out = append(out, s.ID)
		}
		return out
	}

	// Several storage servers (the fixture's, srv_both and srv_out), none
	// marked.
	servers, problem, err := svc.imageStorageServers(ctx)
	if err != nil || len(servers) != 0 || problem != ImageReasonNoStorageServer {
		t.Fatalf("several unmarked = %v, %q, %v", ids(servers), problem, err)
	}

	// Exactly one storage server, none marked: that one.
	for _, id := range []string{"srv_out", "srv_both"} {
		if err := routes.UpdateServerRoles(ctx, id, []string{routing.ServerRoleAI}); err != nil {
			t.Fatal(err)
		}
	}
	servers, problem, err = svc.imageStorageServers(ctx)
	if err != nil || !slices.Equal(ids(servers), []string{f.st.ID}) || problem != "" {
		t.Fatalf("one unmarked = %v, %q, %v", ids(servers), problem, err)
	}

	// A marked server whose agent does not declare storage_images is skipped.
	if err := routes.UpdateServerRoles(ctx, "srv_out", []string{routing.ServerRoleStorage}); err != nil {
		t.Fatal(err)
	}
	if err := routes.SetServerStorageWorkloadImages(ctx, "srv_out", true); err != nil {
		t.Fatal(err)
	}
	servers, problem, err = svc.imageStorageServers(ctx)
	if err != nil || len(servers) != 0 || problem != ImageReasonStorageImagesUnsupported {
		t.Fatalf("only a marked server without storage_images = %v, %q, %v", ids(servers), problem, err)
	}
	if err := routes.SetServerStorageWorkloadImages(ctx, f.st.ID, true); err != nil {
		t.Fatal(err)
	}
	servers, problem, err = svc.imageStorageServers(ctx)
	if err != nil || !slices.Equal(ids(servers), []string{f.st.ID}) || problem != "" {
		t.Fatalf("two marked = %v, %q, %v", ids(servers), problem, err)
	}
}

func TestPlanReferenceImportIdempotent(t *testing.T) {
	f := newRefImportFixture(t)
	now := f.e.now
	m := refManifest(refBuiltAt, "1")

	imports := f.plan(t, m, now, false)
	if len(imports) != 1 || imports[0].ServerID != f.st.ID || imports[0].Name != "agent-codex" || imports[0].Dir != "agent-codex" || imports[0].TarSize != 8192 {
		t.Fatalf("imports = %+v", imports)
	}
	job, err := f.e.routes.StorageJob(f.e.ctx, imports[0].JobID)
	if err != nil || job.InitiatedBy != imageRolloutPrincipal.UserID {
		t.Fatalf("job = %+v, %v", job, err)
	}
	snap, ok := parseStorageSnapshot(job)
	wantVersion := "2.16.1-" + hexOf("1")[:12]
	if !ok || snap.Version != wantVersion || snap.Reference == nil || snap.Reference.GitRevision != "0123abcd" || snap.Reference.IndexDigest != imageDigest("1") ||
		!snap.Reference.BuiltAt.Equal(time.Date(2027, 1, 1, 10, 0, 0, 0, time.UTC)) ||
		len(snap.Files) != 1 || snap.Files[0] != (StorageSnapshotFile{RelPath: storageImageArchiveRel, Size: 8192}) {
		t.Fatalf("snapshot = %+v", snap)
	}

	// The same manifest again, while the first is being imported: nothing.
	if again := f.plan(t, m, now.Add(time.Minute), false); len(again) != 0 {
		t.Fatalf("second plan = %+v", again)
	}
	if jobs := f.uploadJobs(t); len(jobs) != 1 {
		t.Fatalf("upload jobs = %+v", jobs)
	}

	f.reportDone(imports[0].JobID, imageResult())
	// A rebuild without a change (a new built_at, the same digest): nothing.
	if again := f.plan(t, refManifest("2027-01-02T10:00:00Z", "1"), now.Add(2*time.Minute), false); len(again) != 0 {
		t.Fatalf("rebuild plan = %+v", again)
	}
	if jobs := f.uploadJobs(t); len(jobs) != 1 {
		t.Fatalf("upload jobs after the rebuild = %+v", jobs)
	}
	_, row := f.importRow(t, "agent-codex")
	if row.State != ReferenceImportImported {
		t.Fatalf("row = %+v", row)
	}
}

func TestPlanReferenceImportSkipsReadyDigest(t *testing.T) {
	f := newRefImportFixture(t)
	// The operator uploaded the same image under another version.
	dto, err := f.e.svc.CreateStorageUpload(f.e.ctx, f.owner, f.st.ID, imageUpload("mine"))
	if err != nil {
		t.Fatal(err)
	}
	f.reportDone(dto.JobID, imageResult())
	if imports := f.plan(t, refManifest(refBuiltAt, "1"), f.e.now, false); len(imports) != 0 {
		t.Fatalf("imports = %+v", imports)
	}
	if jobs := f.uploadJobs(t); len(jobs) != 1 {
		t.Fatalf("upload jobs = %+v", jobs)
	}
}

// TestPlanReferenceImportCarriesLedger: a version the poller imported that
// retention has since removed is not imported again, minute after minute;
// only a manual import brings it back.
func TestPlanReferenceImportCarriesLedger(t *testing.T) {
	f := newRefImportFixture(t)
	m := refManifest(refBuiltAt, "1")
	imports := f.plan(t, m, f.e.now, false)
	if len(imports) != 1 {
		t.Fatalf("imports = %+v", imports)
	}
	f.reportDone(imports[0].JobID, imageResult())
	if again := f.plan(t, m, f.e.now.Add(time.Minute), false); len(again) != 0 {
		t.Fatalf("plan after the import = %+v", again)
	}
	job, _ := f.e.routes.StorageJob(f.e.ctx, imports[0].JobID)
	if err := f.e.routes.DeleteStoragePackage(f.e.ctx, job.PackageID); err != nil {
		t.Fatal(err)
	}
	for i := 2; i < 5; i++ {
		if again := f.plan(t, m, f.e.now.Add(time.Duration(i)*time.Minute), false); len(again) != 0 {
			t.Fatalf("plan %d after retention = %+v", i, again)
		}
	}
	if manual := f.plan(t, m, f.e.now.Add(5*time.Minute), true); len(manual) != 1 {
		t.Fatalf("manual plan = %+v", manual)
	}
}

// TestPlanReferenceImportDuplicateIsImported: an ingest the storage server
// refused as a duplicate (a race with another upload of the image) counts as
// imported and starts no backoff.
func TestPlanReferenceImportDuplicateIsImported(t *testing.T) {
	f := newRefImportFixture(t)
	m := refManifest(refBuiltAt, "1")
	imports := f.plan(t, m, f.e.now, false)
	if len(imports) != 1 {
		t.Fatalf("imports = %+v", imports)
	}
	mine, err := f.e.svc.CreateStorageUpload(f.e.ctx, f.owner, f.st.ID, imageUpload("mine"))
	if err != nil {
		t.Fatal(err)
	}
	f.reportDone(mine.JobID, imageResult())
	f.reportDone(imports[0].JobID, imageResult())
	if job, _ := f.e.routes.StorageJob(f.e.ctx, imports[0].JobID); job.ErrorCode != StorageErrImageDuplicate {
		t.Fatalf("job = %+v", job)
	}
	if again := f.plan(t, m, f.e.now.Add(time.Minute), false); len(again) != 0 {
		t.Fatalf("plan = %+v", again)
	}
	if _, row := f.importRow(t, "agent-codex"); row.State != ReferenceImportImported || row.Failures != 0 {
		t.Fatalf("row = %+v", row)
	}
}

func TestPlanReferenceImportBackoff(t *testing.T) {
	f := newRefImportFixture(t)
	m := refManifest(refBuiltAt, "1")
	// The listener does not listen: every upload is refused.
	f.caps(StorageCaps{BinariesDir: true, ModelsDir: true, ListenPort: 7443, Listening: false})
	at := f.e.now
	if imports := f.plan(t, m, at, false); len(imports) != 0 {
		t.Fatalf("imports = %+v", imports)
	}
	waits := []time.Duration{time.Minute, 2 * time.Minute, 4 * time.Minute, 8 * time.Minute, 16 * time.Minute, 32 * time.Minute, time.Hour, time.Hour}
	for i, wait := range waits {
		_, row := f.importRow(t, "agent-codex")
		if row.State != ReferenceImportBackoff || row.Failures != i+1 || row.Code != ErrStorageAgentUnreachable.Error() ||
			row.RetryAt == nil || !row.RetryAt.Equal(at.Add(wait)) {
			t.Fatalf("failure %d: row = %+v, want a retry at %v", i+1, row, at.Add(wait))
		}
		// Nothing is tried before the wait is over.
		f.plan(t, m, at.Add(wait-time.Second), false)
		if _, again := f.importRow(t, "agent-codex"); again.Failures != i+1 {
			t.Fatalf("failure %d: retried before the wait: %+v", i+1, again)
		}
		at = at.Add(wait)
		if i < len(waits)-1 {
			f.plan(t, m, at, false)
		}
	}
	// The listener is back: the retry imports.
	f.caps(StorageCaps{BinariesDir: true, ModelsDir: true, ListenPort: 7443, Listening: true})
	if imports := f.plan(t, m, at, false); len(imports) != 1 {
		t.Fatalf("retry imports = %+v", imports)
	}
	if _, row := f.importRow(t, "agent-codex"); row.State != ReferenceImportImporting {
		t.Fatalf("row = %+v", row)
	}
}

// TestReferenceImportFailuresBackOff: a stream that fails cancels its job
// and backs off; a job the storage server fails does too.
func TestReferenceImportFailuresBackOff(t *testing.T) {
	f := newRefImportFixture(t)
	m := refManifest(refBuiltAt, "1")
	at := f.e.now
	imports := f.plan(t, m, at, false)
	if len(imports) != 1 {
		t.Fatalf("imports = %+v", imports)
	}
	f.e.svc.NoteReferenceImageImport(f.e.ctx, imports[0].JobID, errors.New("listener gone"), at)
	if job, _ := f.e.routes.StorageJob(f.e.ctx, imports[0].JobID); job.State != routing.StorageJobCancelled {
		t.Fatalf("job after a failed stream = %+v", job)
	}
	if _, row := f.importRow(t, "agent-codex"); row.State != ReferenceImportBackoff || row.Failures != 1 ||
		row.Code != ReferenceImportStreamFailed || !row.RetryAt.Equal(at.Add(time.Minute)) {
		t.Fatalf("row after a failed stream = %+v", row)
	}
	if again := f.plan(t, m, at.Add(30*time.Second), false); len(again) != 0 {
		t.Fatalf("plan within the wait = %+v", again)
	}
	at = at.Add(time.Minute)
	imports = f.plan(t, m, at, false)
	if len(imports) != 1 {
		t.Fatalf("retry = %+v", imports)
	}
	// A finished stream changes nothing; the storage server then fails the
	// ingest.
	f.e.svc.NoteReferenceImageImport(f.e.ctx, imports[0].JobID, nil, at)
	rep := AgentTransferJobReport{JobID: imports[0].JobID, Phase: transferPhaseFailed, ErrorCode: "archive.corrupt", ErrorMessage: "bad"}
	if _, err := f.e.svc.RecordTransferReport(f.e.ctx, f.st.ID, AgentTransferReport{Jobs: []AgentTransferJobReport{rep}}); err != nil {
		t.Fatal(err)
	}
	if again := f.plan(t, m, at.Add(time.Minute), false); len(again) != 0 {
		t.Fatalf("plan after the failed job = %+v", again)
	}
	if _, row := f.importRow(t, "agent-codex"); row.State != ReferenceImportBackoff || row.Failures != 2 ||
		row.Code != "archive.corrupt" || !row.RetryAt.Equal(at.Add(time.Minute).Add(2*time.Minute)) {
		t.Fatalf("row after a failed job = %+v", row)
	}
}

func TestPlanReferenceImportSkipsBuildErrors(t *testing.T) {
	f := newRefImportFixture(t)
	m := refManifest(refBuiltAt, "1")
	m.Images = append(m.Images, ReferenceImage{Name: "agent-claude", Error: "pack.rootfs_missing"})
	imports := f.plan(t, m, f.e.now, false)
	if len(imports) != 1 || imports[0].Name != "agent-codex" {
		t.Fatalf("imports = %+v", imports)
	}
	img, row := f.importRow(t, "agent-claude")
	if img.Error != "pack.rootfs_missing" || row.ServerID != "" || img.Version != "" {
		t.Fatalf("error entry = %+v, %+v", img, row)
	}
	dto, err := f.e.svc.WorkloadImageImports(f.e.ctx, f.owner)
	if err != nil || dto.BuiltAt != refBuiltAt || dto.GitRevision != "0123abcd" || !dto.AutoImport || !dto.CanImport ||
		len(dto.Servers) != 1 || dto.Servers[0].ServerID != f.st.ID || dto.Problem != "" {
		t.Fatalf("imports = %+v, %v", dto, err)
	}
}

func TestAutoImportOff(t *testing.T) {
	f := newRefImportFixture(t)
	if err := f.e.svc.settings.SetSystemSetting(f.e.ctx, workloadImagesAutoImportKey, "false", f.e.now); err != nil {
		t.Fatal(err)
	}
	// No manifest seen yet: nothing to import now.
	if err := f.e.svc.RequestReferenceImageImport(f.e.ctx, f.owner); !errors.Is(err, ErrReferenceManifestMissing) {
		t.Fatalf("request without a manifest = %v", err)
	}
	m := refManifest(refBuiltAt, "1")
	if imports := f.plan(t, m, f.e.now, false); len(imports) != 0 {
		t.Fatalf("automatic plan = %+v", imports)
	}
	if jobs := f.uploadJobs(t); len(jobs) != 0 {
		t.Fatalf("upload jobs = %+v", jobs)
	}
	if dto, err := f.e.svc.WorkloadImageImports(f.e.ctx, f.owner); err != nil || dto.AutoImport {
		t.Fatalf("imports = %+v, %v", dto, err)
	}
	// A viewer may not import.
	if err := f.e.svc.RequestReferenceImageImport(f.e.ctx, f.member); !errors.Is(err, ErrStorageManageForbidden) {
		t.Fatalf("viewer request = %v", err)
	}
	if err := f.e.svc.RequestReferenceImageImport(f.e.ctx, f.owner); err != nil {
		t.Fatal(err)
	}
	jobs := f.uploadJobs(t)
	if len(jobs) != 1 {
		t.Fatalf("upload jobs after the request = %+v", jobs)
	}
	// The next pass hands the planned import over to be streamed, once.
	imports := f.plan(t, m, f.e.now, false)
	if len(imports) != 1 || imports[0].JobID != jobs[0].ID {
		t.Fatalf("handed over = %+v", imports)
	}
	if again := f.plan(t, m, f.e.now, false); len(again) != 0 {
		t.Fatalf("handed over twice = %+v", again)
	}
}

func TestReferenceSettleStoresBuildMeta(t *testing.T) {
	f := newRefImportFixture(t)
	newer := refManifest("2027-01-02T10:00:00Z", "1")
	imports := f.plan(t, newer, f.e.now, false)
	if len(imports) != 1 {
		t.Fatalf("imports = %+v", imports)
	}
	f.reportDone(imports[0].JobID, imageResult())
	job, _ := f.e.routes.StorageJob(f.e.ctx, imports[0].JobID)
	pkg, _ := f.e.routes.StoragePackage(f.e.ctx, job.PackageID)
	meta, ok := routing.ParseStorageImageMeta(pkg.ImageJSON)
	if !ok || meta.Origin != routing.StorageImageOriginReferenceBuild || meta.BuiltAt == nil ||
		!meta.BuiltAt.Equal(time.Date(2027, 1, 2, 10, 0, 0, 0, time.UTC)) || meta.GitRevision != "0123abcd" {
		t.Fatalf("meta = %+v", meta)
	}

	// An older build of another image, imported later: latest follows
	// built_at, not the import order.
	older := refManifest("2026-12-01T10:00:00Z", "9")
	imports = f.plan(t, older, f.e.now.Add(time.Minute), false)
	if len(imports) != 1 {
		t.Fatalf("older imports = %+v", imports)
	}
	other := imageResult()
	other.Image.IndexDigest = imageDigest("9")
	other.Files[2] = imageBlob("9", 100)
	f.reportDone(imports[0].JobID, other)
	versions, err := f.e.svc.allImageVersions(f.e.ctx)
	if err != nil {
		t.Fatal(err)
	}
	if latest := latestImageVersion(versions["agent-codex"]); latest == nil || latest.meta.IndexDigest != imageDigest("1") {
		t.Fatalf("latest = %+v", latest)
	}
}

// TestPlanReferenceImportBlockedVersionBacksOff: a package of the version
// that is neither ready nor being written (missing here) blocks the upload
// until an operator deletes it; the import backs off instead of retrying
// every pass.
func TestPlanReferenceImportBlockedVersionBacksOff(t *testing.T) {
	f := newRefImportFixture(t)
	if err := f.e.routes.CreateStoragePackage(f.e.ctx, routing.StoragePackage{
		ID: "spk_gone", ServerID: f.st.ID, Kind: routing.StorageKindImage, Name: "agent-codex", Version: "2.16.1-" + hexOf("1")[:12],
		ArchiveFormat: routing.StorageArchiveOCI, Source: routing.StorageSourceUpload, State: routing.StoragePackageMissing,
		CreatedAt: f.e.now, UpdatedAt: f.e.now,
	}); err != nil {
		t.Fatal(err)
	}
	if imports := f.plan(t, refManifest(refBuiltAt, "1"), f.e.now, false); len(imports) != 0 {
		t.Fatalf("imports = %+v", imports)
	}
	if _, row := f.importRow(t, "agent-codex"); row.State != ReferenceImportBackoff || row.Code != "storage.package_exists" || row.Failures != 1 {
		t.Fatalf("row = %+v", row)
	}
}

func TestWorkloadImagesAutoImportSetting(t *testing.T) {
	svc, _ := newStorageModuleService(t)
	admin := token("usr_s", "system", "admin")
	ctx := t.Context()
	if dto := svc.SystemSettingsView(ctx); !dto.WorkloadImagesAutoImport {
		t.Fatal("default = false, want true")
	}
	off := false
	if _, err := svc.UpdateSystemSettings(ctx, admin, UpdateSystemSettingsRequest{WorkloadImagesAutoImport: &off}); err != nil {
		t.Fatal(err)
	}
	if dto := svc.SystemSettingsView(ctx); dto.WorkloadImagesAutoImport {
		t.Fatal("view = true after switching it off")
	}
	if values, err := svc.settings.SystemSettings(ctx); err != nil || values[workloadImagesAutoImportKey] != "false" {
		t.Fatalf("stored = %v, %v", values, err)
	}
	for raw, want := range map[string]bool{"": true, "x": true, "false": false, " FALSE ": false, "true": true, "0": false} {
		if got := WorkloadImagesAutoImport(map[string]string{workloadImagesAutoImportKey: raw}); got != want {
			t.Fatalf("WorkloadImagesAutoImport(%q) = %v, want %v", raw, got, want)
		}
	}
	if !WorkloadImagesAutoImport(nil) {
		t.Fatal("WorkloadImagesAutoImport(nil) = false")
	}
}

// TestPlanReferenceImportCarriesLedgerAcrossRestart: the ledger survives a
// gateway restart (it is seeded from the finished upload jobs), so a version
// retention removed is not imported again after one either.
func TestPlanReferenceImportCarriesLedgerAcrossRestart(t *testing.T) {
	f := newRefImportFixture(t)
	m := refManifest(refBuiltAt, "1")
	imports := f.plan(t, m, f.e.now, false)
	if len(imports) != 1 {
		t.Fatalf("imports = %+v", imports)
	}
	f.reportDone(imports[0].JobID, imageResult())
	job, _ := f.e.routes.StorageJob(f.e.ctx, imports[0].JobID)
	if err := f.e.routes.DeleteStoragePackage(f.e.ctx, job.PackageID); err != nil {
		t.Fatal(err)
	}
	f.restart()
	if again := f.plan(t, m, f.e.now.Add(time.Minute), false); len(again) != 0 {
		t.Fatalf("plan after the restart = %+v", again)
	}
	if _, row := f.importRow(t, "agent-codex"); row.State != ReferenceImportImported {
		t.Fatalf("row after the restart = %+v", row)
	}
	// Another digest of the image is not in the ledger.
	if other := f.plan(t, refManifest(refBuiltAt, "9"), f.e.now.Add(2*time.Minute), false); len(other) != 1 {
		t.Fatalf("plan of another digest = %+v", other)
	}
	if manual := f.plan(t, m, f.e.now.Add(3*time.Minute), true); len(manual) != 1 {
		t.Fatalf("manual plan = %+v", manual)
	}
}

// TestReferenceImportRecoversAfterRestart: an upload a restart cut
// mid-stream is cancelled by the first plan of the new process, which
// imports the image again at once instead of waiting for the idle timeout.
func TestReferenceImportRecoversAfterRestart(t *testing.T) {
	f := newRefImportFixture(t)
	m := refManifest(refBuiltAt, "1")
	first := f.plan(t, m, f.e.now, false)
	if len(first) != 1 {
		t.Fatalf("imports = %+v", first)
	}
	// A user's upload of another image stays untouched.
	mine, err := f.e.svc.CreateStorageUpload(f.e.ctx, f.owner, f.st.ID, imageUpload("mine"))
	if err != nil {
		t.Fatal(err)
	}
	f.restart()
	again := f.plan(t, m, f.e.now.Add(time.Minute), false)
	if len(again) != 1 || again[0].JobID == first[0].JobID {
		t.Fatalf("plan after the restart = %+v", again)
	}
	if job, _ := f.e.routes.StorageJob(f.e.ctx, first[0].JobID); job.State != routing.StorageJobCancelled {
		t.Fatalf("the cut upload = %+v", job)
	}
	if job, _ := f.e.routes.StorageJob(f.e.ctx, mine.JobID); job.State != routing.StorageJobRunning {
		t.Fatalf("the user's upload = %+v", job)
	}
	// Only the first plan of a process recovers: the new upload stays.
	if later := f.plan(t, m, f.e.now.Add(2*time.Minute), false); len(later) != 0 {
		t.Fatalf("later plan = %+v", later)
	}
	if job, _ := f.e.routes.StorageJob(f.e.ctx, again[0].JobID); job.State != routing.StorageJobRunning {
		t.Fatalf("the new upload = %+v", job)
	}
}

// TestRequestReferenceImportOnlyOntoManagedServers: "import now" uploads
// only onto the image storage servers the caller manages.
func TestRequestReferenceImportOnlyOntoManagedServers(t *testing.T) {
	f := newRefImportFixture(t)
	f.e.svc.agentFeatures = fakeAgentFeatures{
		f.st.ID:       {AgentFeatureStorageRole, AgentFeatureStorageVersions, AgentFeatureStorageImages},
		f.outsider.ID: {AgentFeatureStorageRole, AgentFeatureStorageVersions, AgentFeatureStorageImages},
	}
	if err := f.e.routes.SetServerStorageWorkloadImages(f.e.ctx, f.outsider.ID, true); err != nil {
		t.Fatal(err)
	}
	if _, err := f.e.svc.authorizeStorageManage(f.e.ctx, f.owner, f.outsider.ID); err == nil {
		t.Fatal("the owner manages the outsider; the test needs a server it does not manage")
	}
	if err := f.e.svc.settings.SetSystemSetting(f.e.ctx, workloadImagesAutoImportKey, "false", f.e.now); err != nil {
		t.Fatal(err)
	}
	f.plan(t, refManifest(refBuiltAt, "1"), f.e.now, false)
	if err := f.e.svc.RequestReferenceImageImport(f.e.ctx, f.owner); err != nil {
		t.Fatal(err)
	}
	if jobs := f.uploadJobs(t); len(jobs) != 1 || jobs[0].SourceServerID != f.st.ID {
		t.Fatalf("upload jobs = %+v", jobs)
	}
	outJobs, err := f.e.routes.StorageJobsBySource(f.e.ctx, f.outsider.ID, false, 0)
	if err != nil || len(outJobs) != 0 {
		t.Fatalf("outsider jobs = %+v, %v", outJobs, err)
	}
	f.e.svc.refImports.mu.Lock()
	defer f.e.svc.refImports.mu.Unlock()
	for key := range f.e.svc.refImports.states {
		if key.serverID == f.outsider.ID {
			t.Fatalf("the manual import touched the outsider: %+v", key)
		}
	}
}

// TestWorkloadImageImportsRights: the build and its rows need the read right
// on an image storage server; the problem needs it on any storage server.
func TestWorkloadImageImportsRights(t *testing.T) {
	f := newRefImportFixture(t)
	m := refManifest(refBuiltAt, "1")
	f.plan(t, m, f.e.now, false)

	stranger, err := f.e.svc.WorkloadImageImports(f.e.ctx, f.stranger)
	if err != nil || stranger.BuiltAt != "" || stranger.GitRevision != "" || len(stranger.Images) != 0 ||
		len(stranger.Servers) != 0 || stranger.CanImport || stranger.Problem != "" || !stranger.AutoImport {
		t.Fatalf("stranger = %+v, %v", stranger, err)
	}
	if err := f.e.svc.RequestReferenceImageImport(f.e.ctx, f.stranger); !errors.Is(err, ErrStorageManageForbidden) {
		t.Fatalf("stranger request = %v", err)
	}
	member, err := f.e.svc.WorkloadImageImports(f.e.ctx, f.member)
	if err != nil || member.BuiltAt != refBuiltAt || len(member.Images) != 1 || member.CanImport ||
		len(member.Servers) != 1 || member.Servers[0].ServerID != f.st.ID {
		t.Fatalf("member = %+v, %v", member, err)
	}

	// No image storage server: a storage reader learns why, a stranger
	// does not, and neither sees the build.
	if err := f.e.routes.SetServerStorageWorkloadImages(f.e.ctx, f.st.ID, false); err != nil {
		t.Fatal(err)
	}
	if member, err = f.e.svc.WorkloadImageImports(f.e.ctx, f.member); err != nil || member.Problem != ImageReasonNoStorageServer || member.BuiltAt != "" || len(member.Images) != 0 {
		t.Fatalf("member without an image storage server = %+v, %v", member, err)
	}
	if stranger, err = f.e.svc.WorkloadImageImports(f.e.ctx, f.stranger); err != nil || stranger.Problem != "" {
		t.Fatalf("stranger without an image storage server = %+v, %v", stranger, err)
	}
	if err := f.e.svc.RequestReferenceImageImport(f.e.ctx, f.stranger); !errors.Is(err, ErrStorageManageForbidden) {
		t.Fatalf("stranger request without an image storage server = %v", err)
	}
	if err := f.e.svc.RequestReferenceImageImport(f.e.ctx, f.owner); !errors.Is(err, ErrReferenceNoStorageServer) {
		t.Fatalf("owner request without an image storage server = %v", err)
	}

	// A marked server whose agent cannot store images has its own problem.
	if err := f.e.routes.SetServerStorageWorkloadImages(f.e.ctx, f.st.ID, true); err != nil {
		t.Fatal(err)
	}
	f.e.svc.agentFeatures = fakeAgentFeatures{f.st.ID: {AgentFeatureStorageRole, AgentFeatureStorageVersions}}
	if member, err = f.e.svc.WorkloadImageImports(f.e.ctx, f.member); err != nil || member.Problem != ImageReasonStorageImagesUnsupported {
		t.Fatalf("member with an old agent = %+v, %v", member, err)
	}
	if err := f.e.svc.RequestReferenceImageImport(f.e.ctx, f.owner); !errors.Is(err, ErrReferenceStorageImagesUnsupported) {
		t.Fatalf("owner request with an old agent = %v", err)
	}
}

// TestReferenceManifestInvalidIsVisible: a build manifest the gateway could
// not read, or one of another schema, shows in the view (the build shown is
// then the last good one, stale) until a valid one is planned.
func TestReferenceManifestInvalidIsVisible(t *testing.T) {
	f := newRefImportFixture(t)
	f.e.svc.NoteReferenceManifestInvalid(f.e.now)
	dto, err := f.e.svc.WorkloadImageImports(f.e.ctx, f.owner)
	if err != nil || dto.ManifestError != ErrReferenceManifestInvalid.Error() || dto.Stale || dto.BuiltAt != "" {
		t.Fatalf("before any build = %+v, %v", dto, err)
	}
	m := refManifest(refBuiltAt, "1")
	f.plan(t, m, f.e.now, false)
	if dto, err = f.e.svc.WorkloadImageImports(f.e.ctx, f.owner); err != nil || dto.ManifestError != "" || dto.Stale {
		t.Fatalf("after a valid build = %+v, %v", dto, err)
	}
	bad := m
	bad.Schema = 2
	if _, err := f.e.svc.PlanReferenceImageImports(f.e.ctx, bad, f.e.now.Add(time.Minute)); !errors.Is(err, ErrReferenceManifestInvalid) {
		t.Fatalf("plan of another schema = %v", err)
	}
	if dto, err = f.e.svc.WorkloadImageImports(f.e.ctx, f.owner); err != nil || dto.ManifestError != ErrReferenceManifestInvalid.Error() ||
		!dto.Stale || dto.BuiltAt != refBuiltAt {
		t.Fatalf("after another schema = %+v, %v", dto, err)
	}
	f.e.svc.NoteReferenceManifestInvalid(f.e.now)
	f.plan(t, m, f.e.now.Add(2*time.Minute), false)
	if dto, err = f.e.svc.WorkloadImageImports(f.e.ctx, f.owner); err != nil || dto.ManifestError != "" || dto.Stale {
		t.Fatalf("after a valid build again = %+v, %v", dto, err)
	}
}

// TestReferenceSettleRefusesDigestMismatch: a layout whose ingested index
// digest is not the manifest's is not catalogued; the import backs off.
func TestReferenceSettleRefusesDigestMismatch(t *testing.T) {
	f := newRefImportFixture(t)
	m := refManifest(refBuiltAt, "9")
	imports := f.plan(t, m, f.e.now, false)
	if len(imports) != 1 {
		t.Fatalf("imports = %+v", imports)
	}
	f.reportDone(imports[0].JobID, imageResult()) // index digest 1
	job, _ := f.e.routes.StorageJob(f.e.ctx, imports[0].JobID)
	if job.State != routing.StorageJobFailed || job.ErrorCode != ReferenceImportDigestMismatch {
		t.Fatalf("job = %+v", job)
	}
	// The package is not catalogued: the storage server removes its files.
	if pkg, err := f.e.routes.StoragePackage(f.e.ctx, job.PackageID); err != nil || pkg.State != routing.StoragePackageDeleting {
		t.Fatalf("package = %+v, %v", pkg, err)
	}
	if again := f.plan(t, m, f.e.now.Add(time.Second), false); len(again) != 0 {
		t.Fatalf("plan = %+v", again)
	}
	if _, row := f.importRow(t, "agent-codex"); row.Failures != 1 || row.Code != ReferenceImportDigestMismatch {
		t.Fatalf("row = %+v", row)
	}
}

// TestReferenceImportUploadTarget: the gateway gets a chunk target only for
// an upload a plan started, on its server.
func TestReferenceImportUploadTarget(t *testing.T) {
	f := newRefImportFixture(t)
	imports := f.plan(t, refManifest(refBuiltAt, "1"), f.e.now, false)
	if len(imports) != 1 {
		t.Fatalf("imports = %+v", imports)
	}
	if _, err := f.e.svc.ReferenceImportUploadTarget(f.e.ctx, f.st.ID, imports[0].JobID); err != nil {
		t.Fatalf("planned upload = %v", err)
	}
	mine, err := f.e.svc.CreateStorageUpload(f.e.ctx, f.owner, f.st.ID, imageUpload("mine"))
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct{ server, job string }{{f.st.ID, mine.JobID}, {f.outsider.ID, imports[0].JobID}, {f.st.ID, "sjb_nope"}} {
		if _, err := f.e.svc.ReferenceImportUploadTarget(f.e.ctx, c.server, c.job); !errors.Is(err, routing.ErrStorageJobNotFound) {
			t.Fatalf("%s on %s = %v", c.job, c.server, err)
		}
	}
}

// TestReferenceAutoImportNeedsBothModules: with the workload module off, the
// automatic import uploads nothing onto the image storage server, as every
// other rollout pass does nothing; turned on, the next plan imports (final
// review B-I1).
func TestReferenceAutoImportNeedsBothModules(t *testing.T) {
	f := newRefImportFixture(t)
	setWorkloadModule(t, f.e.svc, false)
	m := refManifest(refBuiltAt, "7")
	if imports := f.plan(t, m, f.e.now, false); len(imports) != 0 {
		t.Fatalf("imports with the workload module off = %+v", imports)
	}
	if jobs := f.uploadJobs(t); len(jobs) != 0 {
		t.Fatalf("uploads with the workload module off = %+v", jobs)
	}
	setWorkloadModule(t, f.e.svc, true)
	if imports := f.plan(t, m, f.e.now.Add(time.Minute), false); len(imports) != 1 {
		t.Fatalf("imports with both modules on = %+v", imports)
	}
}

// TestSettleReferenceImportsWithoutAManifest: while the build manifest is
// gone, the settle pass still backs off a failed upload and recovers, after
// a restart, the uploads an earlier run left (final review B-M1).
func TestSettleReferenceImportsWithoutAManifest(t *testing.T) {
	f := newRefImportFixture(t)
	m := refManifest(refBuiltAt, "1")
	imports := f.plan(t, m, f.e.now, false)
	if len(imports) != 1 {
		t.Fatalf("imports = %+v", imports)
	}
	rep := AgentTransferJobReport{JobID: imports[0].JobID, Phase: transferPhaseFailed, ErrorCode: "archive.corrupt", ErrorMessage: "bad"}
	if _, err := f.e.svc.RecordTransferReport(f.e.ctx, f.st.ID, AgentTransferReport{Jobs: []AgentTransferJobReport{rep}}); err != nil {
		t.Fatal(err)
	}
	if out, err := f.e.svc.SettleReferenceImageImports(f.e.ctx, f.e.now.Add(time.Minute)); err != nil || len(out) != 0 {
		t.Fatalf("settle = %+v, %v", out, err)
	}
	if _, row := f.importRow(t, "agent-codex"); row.State != ReferenceImportBackoff || row.Failures != 1 || row.Code != "archive.corrupt" {
		t.Fatalf("row after the settle = %+v", row)
	}
	// A restart: the first settle cancels the upload the earlier run left.
	again := f.plan(t, m, f.e.now.Add(time.Hour), false)
	if len(again) != 1 {
		t.Fatalf("retry = %+v", again)
	}
	f.restart()
	if _, err := f.e.svc.SettleReferenceImageImports(f.e.ctx, f.e.now.Add(2*time.Hour)); err != nil {
		t.Fatal(err)
	}
	if job, _ := f.e.routes.StorageJob(f.e.ctx, again[0].JobID); job.State != routing.StorageJobCancelled {
		t.Fatalf("the upload left by the earlier run = %+v", job)
	}
}
