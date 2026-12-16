// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package portal

import (
	"errors"
	"op-ai-gateway/internal/routing"
	"slices"
	"strings"
	"testing"
)

// extractFixture is the deps fixture with the storage server's agent
// declaring a content store.
type extractFixture struct {
	depsFixture
}

func newExtractFixture(t *testing.T) extractFixture {
	t.Helper()
	f := extractFixture{newDepsFixture(t)}
	f.withContentStore(true)
	return f
}

func (f extractFixture) withContentStore(on bool) {
	feats := []string{AgentFeatureStorageRole, AgentFeatureStorageVersions}
	if on {
		feats = append(feats, AgentFeatureStorageContentStore)
	}
	f.e.svc.agentFeatures = fakeAgentFeatures{f.st.ID: feats, f.ai.ID: {AgentFeatureStorageTarget}}
}

// twoQwens creates two ready models sharing the projector (hash 9).
func (f extractFixture) twoQwens() {
	f.mkModel("spk_bf", map[string]string{"model-BF16.gguf": "1", "mmproj.gguf": "9"})
	f.mkModel("spk_q8", map[string]string{"model-Q8.gguf": "2", "proj/mmproj.gguf": "9"})
}

func (f extractFixture) extract(req ExtractRequest) (StorageJobDTO, error) {
	return f.e.svc.ExtractToSharedPackage(f.e.ctx, f.owner, f.st.ID, req)
}

func newProj() *NewSharedPackage {
	return &NewSharedPackage{Name: "qwen-proj", Version: "1", Category: "chat"}
}

func (f extractFixture) pkg(id string) routing.StoragePackage {
	f.e.t.Helper()
	p, err := f.e.routes.StoragePackage(f.e.ctx, id)
	if err != nil {
		f.e.t.Fatal(err)
	}
	return p
}

func (f extractFixture) job(id string) routing.StorageJob {
	f.e.t.Helper()
	j, err := f.e.routes.StorageJob(f.e.ctx, id)
	if err != nil {
		f.e.t.Fatal(err)
	}
	return j
}

// agentDone reports the extract done with the result an agent would send:
// a new shared package with the planned files and every package without the
// extracted files (models).
func (f extractFixture) agentDone(jobID string) {
	f.e.t.Helper()
	job := f.job(jobID)
	snap := f.snapshot(job)
	res := &AgentTransferJobResult{}
	if !snap.ExtractExisting {
		res.Packages = append(res.Packages, AgentPackageResultDTO{ID: snap.ID, Files: copyFiles(snap)})
	}
	for _, id := range snap.ExtractPackages {
		r := AgentPackageResultDTO{ID: id, Files: []AgentFileSpecDTO{}}
		for _, file := range f.pkg(id).Files {
			if !slices.Contains(snap.ExtractFiles, file.SHA256) {
				r.Files = append(r.Files, AgentFileSpecDTO{RelPath: file.RelPath, Size: file.Size, SHA256: file.SHA256})
			}
		}
		res.Packages = append(res.Packages, r)
	}
	f.report(jobID, AgentTransferJobReport{JobID: jobID, Phase: transferPhaseDone, Result: res})
}

func (f extractFixture) report(jobID string, jr AgentTransferJobReport) {
	f.e.t.Helper()
	if _, err := f.e.svc.RecordTransferReport(f.e.ctx, f.st.ID, AgentTransferReport{Jobs: []AgentTransferJobReport{jr}}); err != nil {
		f.e.t.Fatal(err)
	}
}

func TestExtractCreatesSharedAndDependencies(t *testing.T) {
	f := newExtractFixture(t)
	f.twoQwens()
	dto, err := f.extract(ExtractRequest{PackageIDs: []string{"spk_bf", "spk_q8"}, Files: []string{hashOf("9")}, New: newProj()})
	if err != nil {
		t.Fatal(err)
	}
	if dto.Kind != routing.StorageJobExtract || dto.State != routing.StorageJobRunning {
		t.Fatalf("job = %+v", dto)
	}
	shared := f.pkg(dto.PackageID)
	if !shared.Shared || shared.State != routing.StoragePackageIngesting || shared.Source != routing.StorageSourceExtract ||
		len(shared.Files) != 1 || shared.Files[0].RelPath != "mmproj.gguf" || shared.Files[0].SHA256 != hashOf("9") {
		t.Fatalf("shared package = %+v", shared)
	}
	// While the job runs its packages are busy.
	if _, err := f.e.svc.DeleteStoragePackage(f.e.ctx, f.owner, f.st.ID, "spk_bf"); !errors.Is(err, ErrStoragePackageBusy) {
		t.Fatalf("delete during the extract: %v, want busy", err)
	}
	if _, err := f.e.svc.SetStoragePackageDependencies(f.e.ctx, f.owner, f.st.ID, "spk_q8", []string{"spk_sh"}); !errors.Is(err, ErrStoragePackageBusy) {
		t.Fatalf("dependencies during the extract: %v, want busy", err)
	}
	if _, err := f.extract(ExtractRequest{PackageIDs: []string{"spk_bf", "spk_q8"}, Files: []string{hashOf("9")}, New: &NewSharedPackage{Name: "other", Version: "1", Category: "chat"}}); !errors.Is(err, ErrStoragePackageBusy) {
		t.Fatalf("second extract: %v, want busy", err)
	}
	if err := f.e.svc.CancelStorageJob(f.e.ctx, f.owner, dto.ID); !errors.Is(err, ErrStoragePackageBusy) {
		t.Fatalf("cancel: %v, want busy (an extract runs to its end)", err)
	}
	// The storage server's document carries the extract.
	doc, err := f.e.svc.AgentTransferDocument(f.e.ctx, f.st.ID)
	if err != nil {
		t.Fatal(err)
	}
	if doc.Storage == nil || len(doc.Storage.Extracts) != 1 {
		t.Fatalf("document extracts = %+v", doc.Storage)
	}
	x := doc.Storage.Extracts[0]
	if x.JobID != dto.ID || x.Existing || !slices.Equal(x.Packages, []string{"spk_bf", "spk_q8"}) || !slices.Equal(x.Files, []string{hashOf("9")}) ||
		x.Shared.ID != shared.ID || !x.Shared.Shared || len(x.Shared.Files) != 1 || x.Shared.Files[0].SHA256 != hashOf("9") {
		t.Fatalf("extract entry = %+v", x)
	}

	f.agentDone(dto.ID)
	if j := f.job(dto.ID); j.State != routing.StorageJobDone {
		t.Fatalf("job = %+v", j)
	}
	if shared = f.pkg(shared.ID); shared.State != routing.StoragePackageReady || len(shared.Files) != 1 {
		t.Fatalf("shared package after the extract = %+v", shared)
	}
	for id, keep := range map[string]string{"spk_bf": "model-BF16.gguf", "spk_q8": "model-Q8.gguf"} {
		p := f.pkg(id)
		if len(p.Files) != 1 || p.Files[0].RelPath != keep || p.State != routing.StoragePackageReady {
			t.Fatalf("%s files = %+v", id, p.Files)
		}
		if !slices.Equal(p.Deps, []string{shared.ID}) {
			t.Fatalf("%s deps = %v, want the shared package", id, p.Deps)
		}
	}
	// A repeated done report changes nothing.
	f.agentDone(dto.ID)
}

func TestExtractIntoExistingRequiresAllFiles(t *testing.T) {
	f := newExtractFixture(t)
	f.twoQwens()
	f.mkModel("spk_px", map[string]string{"mmproj.gguf": "9"})
	f.mkModel("spk_po", map[string]string{"other.gguf": "8"})
	for _, id := range []string{"spk_px", "spk_po"} {
		p := f.pkg(id)
		p.Shared = true
		if err := f.e.routes.DeleteStoragePackage(f.e.ctx, id); err != nil {
			t.Fatal(err)
		}
		if err := f.e.routes.CreateStoragePackage(f.e.ctx, p); err != nil {
			t.Fatal(err)
		}
	}
	// A shared package that does not hold the file is never changed (spec C9).
	_, err := f.extract(ExtractRequest{PackageIDs: []string{"spk_bf", "spk_q8"}, Files: []string{hashOf("9")}, ExistingSharedID: "spk_po"})
	if !errors.Is(err, ErrStorageExtractInvalid) || !strings.Contains(err.Error(), "already hold every extracted file") {
		t.Fatalf("existing without the file: %v", err)
	}
	if p := f.pkg("spk_po"); len(p.Files) != 1 || p.Files[0].SHA256 != hashOf("8") {
		t.Fatalf("the shared package changed: %+v", p.Files)
	}
	// One that holds it only gains the dependants.
	dto, err := f.extract(ExtractRequest{PackageIDs: []string{"spk_bf"}, Files: []string{hashOf("9")}, ExistingSharedID: "spk_px"})
	if err != nil {
		t.Fatal(err)
	}
	doc, err := f.e.svc.AgentTransferDocument(f.e.ctx, f.st.ID)
	if err != nil || len(doc.Storage.Extracts) != 1 || !doc.Storage.Extracts[0].Existing {
		t.Fatalf("document = %+v, %v", doc.Storage, err)
	}
	before := f.pkg("spk_px")
	f.agentDone(dto.ID)
	after := f.pkg("spk_px")
	if after.State != routing.StoragePackageReady || len(after.Files) != 1 || after.Files[0] != before.Files[0] {
		t.Fatalf("the existing shared package changed: %+v", after)
	}
	if p := f.pkg("spk_bf"); !slices.Equal(p.Deps, []string{"spk_px"}) || len(p.Files) != 1 {
		t.Fatalf("spk_bf = %+v", p)
	}
	// Neither both targets nor none.
	for name, req := range map[string]ExtractRequest{
		"both": {PackageIDs: []string{"spk_q8"}, Files: []string{hashOf("9")}, ExistingSharedID: "spk_px", New: newProj()},
		"none": {PackageIDs: []string{"spk_q8"}, Files: []string{hashOf("9")}},
	} {
		if _, err := f.extract(req); !errors.Is(err, ErrStorageExtractInvalid) {
			t.Errorf("%s: %v, want ErrStorageExtractInvalid", name, err)
		}
	}
}

func TestExtractFilesMustBeCommon(t *testing.T) {
	f := newExtractFixture(t)
	f.twoQwens()
	f.mkBinary("spk_bin", "linux-x86_64", false)
	for name, req := range map[string]ExtractRequest{
		"not common":     {PackageIDs: []string{"spk_bf", "spk_q8"}, Files: []string{hashOf("1")}, New: newProj()},
		"unknown":        {PackageIDs: []string{"spk_bf", "spk_nope"}, Files: []string{hashOf("9")}, New: newProj()},
		"mixed kinds":    {PackageIDs: []string{"spk_bf", "spk_bin"}, Files: []string{hashOf("9")}, New: newProj()},
		"shared source":  {PackageIDs: []string{"spk_bf", "spk_sh"}, Files: []string{hashOf("9")}, New: newProj()},
		"one for new":    {PackageIDs: []string{"spk_bf"}, Files: []string{hashOf("9")}, New: newProj()},
		"twice":          {PackageIDs: []string{"spk_bf", "spk_bf"}, Files: []string{hashOf("9")}, New: newProj()},
		"bad hash":       {PackageIDs: []string{"spk_bf", "spk_q8"}, Files: []string{"zz"}, New: newProj()},
		"every file":     {PackageIDs: []string{"spk_bf", "spk_q8"}, Files: []string{hashOf("9"), hashOf("1")}, New: newProj()},
		"bad name":       {PackageIDs: []string{"spk_bf", "spk_q8"}, Files: []string{hashOf("9")}, New: &NewSharedPackage{Name: "../x", Category: "chat"}},
		"bad category":   {PackageIDs: []string{"spk_bf", "spk_q8"}, Files: []string{hashOf("9")}, New: &NewSharedPackage{Name: "p", Category: "nope"}},
		"model platform": {PackageIDs: []string{"spk_bf", "spk_q8"}, Files: []string{hashOf("9")}, New: &NewSharedPackage{Name: "p", Category: "chat", Platform: "linux-x86_64"}},
	} {
		_, err := f.extract(req)
		if !errors.Is(err, ErrStorageExtractInvalid) && !errors.Is(err, ErrStorageInvalidPlatform) {
			t.Errorf("%s: %v, want a refusal", name, err)
		}
	}
	if jobs := f.jobsOn(f.st.ID); len(jobs) != 0 {
		t.Fatalf("a refused extract created jobs: %+v", jobs)
	}
	// A viewer may not extract; an agent without a content store cannot.
	if _, err := f.e.svc.ExtractToSharedPackage(f.e.ctx, f.member, f.st.ID, ExtractRequest{PackageIDs: []string{"spk_bf", "spk_q8"}, Files: []string{hashOf("9")}, New: newProj()}); !errors.Is(err, ErrStorageManageForbidden) {
		t.Errorf("viewer: %v", err)
	}
	f.withContentStore(false)
	if _, err := f.extract(ExtractRequest{PackageIDs: []string{"spk_bf", "spk_q8"}, Files: []string{hashOf("9")}, New: newProj()}); !errors.Is(err, ErrStorageAgentTooOld) {
		t.Errorf("agent without a content store: %v, want ErrStorageAgentTooOld", err)
	}
}

func TestExtractRecordsNewDigestsInHistory(t *testing.T) {
	f := newExtractFixture(t)
	f.twoQwens()
	old := map[string]string{}
	for _, id := range []string{"spk_bf", "spk_q8"} {
		old[id] = routing.StoragePackageDigest(f.pkg(id).Files)
	}
	dto, err := f.extract(ExtractRequest{PackageIDs: []string{"spk_bf", "spk_q8"}, Files: []string{hashOf("9")}, New: newProj()})
	if err != nil {
		t.Fatal(err)
	}
	f.agentDone(dto.ID)
	for _, id := range []string{"spk_bf", "spk_q8", dto.PackageID} {
		digests, err := f.e.routes.StoragePackageContentDigests(f.e.ctx, id)
		if err != nil {
			t.Fatal(err)
		}
		if cur := routing.StoragePackageDigest(f.pkg(id).Files); !slices.Contains(digests, cur) {
			t.Fatalf("%s history %v lacks its new digest %s", id, digests, cur)
		}
		if o, ok := old[id]; ok && o == routing.StoragePackageDigest(f.pkg(id).Files) {
			t.Fatalf("%s kept its old content", id)
		}
	}
}

// binaryEntries is a two-entry archive manifest: the build of its own and
// the cudart runtime (hash 7).
func binaryEntries(own string) string {
	return `[{"path":"bin/llama","size":5,"sha256":"` + hashOf(own) + `"},{"path":"lib/cudart.so","size":9,"sha256":"` + hashOf("7") + `"}]`
}

func TestExtractBinaryKeepsUpstreamDigest(t *testing.T) {
	f := newExtractFixture(t)
	for id, own := range map[string]string{"spk_b1": "4", "spk_b2": "5"} {
		f.mk(id, func(p *routing.StoragePackage) {
			p.Kind, p.Category, p.ArchiveFormat, p.Platform, p.Name = routing.StorageKindBinary, "", routing.StorageArchiveZip, "linux-x86_64", "llama"
			p.Version, p.EntriesJSON = id, binaryEntries(own)
			p.Files = []routing.StoragePackageFile{{RelPath: id + ".zip", Size: 100, SHA256: hashOf(own)}}
		})
	}
	dto, err := f.extract(ExtractRequest{
		PackageIDs: []string{"spk_b1", "spk_b2"}, Files: []string{hashOf("7")},
		New: &NewSharedPackage{Name: "cudart", Version: "12", Platform: "linux-x86_64"},
	})
	if err != nil {
		t.Fatal(err)
	}
	shared := f.pkg(dto.PackageID)
	if shared.ArchiveFormat != routing.StorageArchiveZip || len(shared.Files) != 1 || shared.Files[0].RelPath != "12/linux-x86_64/_.zip" {
		t.Fatalf("shared package = %+v", shared)
	}
	res := &AgentTransferJobResult{Packages: []AgentPackageResultDTO{{
		ID: shared.ID, Files: []AgentFileSpecDTO{{RelPath: "12/linux-x86_64/_.zip", Size: 50, SHA256: hashOf("c")}},
		Entries: []byte(`[{"path":"lib/cudart.so","size":9,"sha256":"` + hashOf("7") + `"}]`), UnpackedBytes: 9,
	}}}
	for id, own := range map[string]string{"spk_b1": "4", "spk_b2": "5"} {
		res.Packages = append(res.Packages, AgentPackageResultDTO{
			ID: id, Files: []AgentFileSpecDTO{{RelPath: id + ".zip", Size: 60, SHA256: hashOf(own + "e")[:64]}},
			Entries: []byte(`[{"path":"bin/llama","size":5,"sha256":"` + hashOf(own) + `"}]`), UnpackedBytes: 5,
		})
	}
	f.report(dto.ID, AgentTransferJobReport{JobID: dto.ID, Phase: transferPhaseDone, Result: res})
	if j := f.job(dto.ID); j.State != routing.StorageJobDone {
		t.Fatalf("job = %+v", j)
	}
	for id, own := range map[string]string{"spk_b1": "4", "spk_b2": "5"} {
		p := f.pkg(id)
		if p.Files[0].UpstreamSHA256 != hashOf(own) || p.Files[0].SHA256 == hashOf(own) || p.UnpackedBytes != 5 || !strings.Contains(p.EntriesJSON, "bin/llama") || strings.Contains(p.EntriesJSON, "cudart") {
			t.Fatalf("%s after the repack = %+v", id, p)
		}
	}
	if p := f.pkg(shared.ID); p.State != routing.StoragePackageReady || p.Files[0].SHA256 != hashOf("c") || p.Platform != "linux-x86_64" {
		t.Fatalf("shared package = %+v", p)
	}
	// A later repack keeps the first upstream digest.
	files := extractCarryFiles(f.pkg("spk_b1").Files, []AgentFileSpecDTO{{RelPath: "spk_b1.zip", Size: 40, SHA256: hashOf("d")}}, true)
	if files[0].UpstreamSHA256 != hashOf("4") {
		t.Fatalf("second repack upstream = %q, want the first archive's digest", files[0].UpstreamSHA256)
	}
}

func TestExtractRejectsAMismatchingResult(t *testing.T) {
	f := newExtractFixture(t)
	f.twoQwens()
	dto, err := f.extract(ExtractRequest{PackageIDs: []string{"spk_bf", "spk_q8"}, Files: []string{hashOf("9")}, New: newProj()})
	if err != nil {
		t.Fatal(err)
	}
	// The agent claims spk_q8 kept the projector.
	res := &AgentTransferJobResult{Packages: []AgentPackageResultDTO{
		{ID: dto.PackageID, Files: []AgentFileSpecDTO{{RelPath: "mmproj.gguf", Size: 7, SHA256: hashOf("9")}}},
		{ID: "spk_bf", Files: []AgentFileSpecDTO{{RelPath: "model-BF16.gguf", Size: 7, SHA256: hashOf("1")}}},
		{ID: "spk_q8", Files: []AgentFileSpecDTO{{RelPath: "model-Q8.gguf", Size: 7, SHA256: hashOf("2")}, {RelPath: "proj/mmproj.gguf", Size: 7, SHA256: hashOf("9")}}},
	}}
	f.report(dto.ID, AgentTransferJobReport{JobID: dto.ID, Phase: transferPhaseDone, Result: res})
	if j := f.job(dto.ID); j.State != routing.StorageJobFailed || j.ErrorCode != StorageErrExtractResultInvalid {
		t.Fatalf("job = %+v", j)
	}
	if p := f.pkg(dto.PackageID); p.State != routing.StoragePackageFailed || p.Error != StorageErrExtractResultInvalid {
		t.Fatalf("shared package = %+v", p)
	}
	if p := f.pkg("spk_q8"); len(p.Files) != 2 || len(p.Deps) != 0 {
		t.Fatalf("spk_q8 changed: %+v", p)
	}
}

func TestExtractFailureFailsTheNewSharedPackage(t *testing.T) {
	f := newExtractFixture(t)
	f.twoQwens()
	dto, err := f.extract(ExtractRequest{PackageIDs: []string{"spk_bf", "spk_q8"}, Files: []string{hashOf("9")}, New: newProj()})
	if err != nil {
		t.Fatal(err)
	}
	f.report(dto.ID, AgentTransferJobReport{JobID: dto.ID, Phase: transferPhaseFailed, ErrorCode: "extract.failed"})
	if p := f.pkg(dto.PackageID); p.State != routing.StoragePackageFailed || p.Error != "extract.failed" {
		t.Fatalf("shared package = %+v", p)
	}
	for _, id := range []string{"spk_bf", "spk_q8"} {
		if p := f.pkg(id); len(p.Files) != 2 || len(p.Deps) != 0 {
			t.Fatalf("%s changed: %+v", id, p)
		}
	}
	// The packages are no longer busy.
	if _, err := f.e.svc.SetStoragePackageDependencies(f.e.ctx, f.owner, f.st.ID, "spk_q8", []string{"spk_sh"}); err != nil {
		t.Fatalf("dependencies after the failed extract: %v", err)
	}
}
