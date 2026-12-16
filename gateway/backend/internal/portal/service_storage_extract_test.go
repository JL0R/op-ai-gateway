// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package portal

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"op-ai-gateway/internal/routing"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"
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
	f.report(jobID, AgentTransferJobReport{JobID: jobID, Phase: transferPhaseDone, Result: f.doneResult(jobID)})
}

// doneResult is the result agentDone reports.
func (f extractFixture) doneResult(jobID string) *AgentTransferJobResult {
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
	return res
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
		Descriptor: []byte(`{"platform":"linux-x86_64","library_dirs":["lib"]}`),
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

// libBinaries creates two ready linux binaries whose archives hold their own
// build and the common runtime build/bin/libcudart.so (hash 7); edit changes
// both rows.
func (f extractFixture) libBinaries(edit func(*routing.StoragePackage)) {
	for id, own := range map[string]string{"spk_b1": "4", "spk_b2": "5"} {
		f.mk(id, func(p *routing.StoragePackage) {
			p.Kind, p.Category, p.ArchiveFormat, p.Platform, p.Name = routing.StorageKindBinary, "", routing.StorageArchiveZip, "linux-x86_64", "llama"
			p.Version = id
			p.EntriesJSON = `[{"path":"build/bin/llama-server","size":5,"sha256":"` + hashOf(own) + `"},{"path":"build/bin/libcudart.so","size":9,"sha256":"` + hashOf("7") + `"}]`
			p.Files = []routing.StoragePackageFile{{RelPath: id + ".zip", Size: 100, SHA256: hashOf(own)}}
			if edit != nil {
				edit(p)
			}
		})
	}
}

func cudartRequest() ExtractRequest {
	return ExtractRequest{PackageIDs: []string{"spk_b1", "spk_b2"}, Files: []string{hashOf("7")}, New: &NewSharedPackage{Name: "cudart", Version: "12"}}
}

// libResult is the agent's done result of cudartRequest: the shared archive
// with desc as its descriptor (nil: none) and both repacked originals.
func (f extractFixture) libResult(sharedID string, desc json.RawMessage) *AgentTransferJobResult {
	res := &AgentTransferJobResult{Packages: []AgentPackageResultDTO{{
		ID: sharedID, Files: []AgentFileSpecDTO{{RelPath: "12/linux-x86_64/_.zip", Size: 50, SHA256: hashOf("c")}},
		Entries:       []byte(`[{"path":"build/bin/libcudart.so","size":9,"sha256":"` + hashOf("7") + `"},{"path":"op-package.json","size":60,"sha256":"` + hashOf("d") + `"}]`),
		UnpackedBytes: 69, Descriptor: desc,
	}}}
	for id, own := range map[string]string{"spk_b1": "4", "spk_b2": "5"} {
		res.Packages = append(res.Packages, AgentPackageResultDTO{
			ID: id, Files: []AgentFileSpecDTO{{RelPath: id + ".zip", Size: 60, SHA256: hashOf("e")}},
			Entries: []byte(`[{"path":"build/bin/llama-server","size":5,"sha256":"` + hashOf(own) + `"}]`), UnpackedBytes: 5,
		})
	}
	return res
}

const cudartDescriptor = `{"platform":"linux-x86_64","library_dirs":["build/bin"]}`

// TestExtractBinarySharedCarriesDescriptor: a binary shared package inherits
// the packages' platform and is expected to come back with the descriptor
// naming the directory of the extracted library; the row keeps it, and a
// result without it is refused.
func TestExtractBinarySharedCarriesDescriptor(t *testing.T) {
	for _, tc := range []struct {
		name string
		desc json.RawMessage
		ok   bool
	}{
		{"with descriptor", json.RawMessage(cudartDescriptor), true},
		{"without descriptor", nil, false},
		{"other library dirs", json.RawMessage(`{"platform":"linux-x86_64","library_dirs":["lib"]}`), false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newExtractFixture(t)
			f.libBinaries(nil)
			dto, err := f.extract(cudartRequest())
			if err != nil {
				t.Fatal(err)
			}
			shared := f.pkg(dto.PackageID)
			if shared.Platform != "linux-x86_64" || shared.Files[0].RelPath != "12/linux-x86_64/_.zip" {
				t.Fatalf("shared package = %+v, want the packages' platform", shared)
			}
			doc, err := f.e.svc.AgentTransferDocument(f.e.ctx, f.st.ID)
			if err != nil || doc.Storage.Extracts[0].Shared.Platform != "linux-x86_64" {
				t.Fatalf("document = %+v, %v", doc.Storage, err)
			}
			f.report(dto.ID, AgentTransferJobReport{JobID: dto.ID, Phase: transferPhaseDone, Result: f.libResult(shared.ID, tc.desc)})
			shared = f.pkg(shared.ID)
			if !tc.ok {
				if shared.State != routing.StoragePackageFailed || shared.Error != StorageErrExtractResultInvalid {
					t.Fatalf("shared package = %+v, want the result refused", shared)
				}
				return
			}
			var d storageDescriptor
			if shared.State != routing.StoragePackageReady || json.Unmarshal([]byte(shared.DescriptorJSON), &d) != nil || !slices.Equal(d.LibraryDirs, []string{"build/bin"}) {
				t.Fatalf("shared package = %+v, want its descriptor stored", shared)
			}
		})
	}
}

// TestExtractRefusesALibraryLayoutNoDescriptorHolds: extracted files in more
// directories than library_dirs may list, or below the root with no platform
// to write a descriptor for, are refused before any job exists.
func TestExtractRefusesALibraryLayoutNoDescriptorHolds(t *testing.T) {
	f := newExtractFixture(t)
	f.libBinaries(func(p *routing.StoragePackage) { p.Platform = "" })
	if _, err := f.extract(cudartRequest()); !errors.Is(err, ErrStorageExtractInvalid) || !strings.Contains(err.Error(), "platform") {
		t.Fatalf("libraries below the root without a platform: %v", err)
	}
	g := newExtractFixture(t)
	var entries, files []string
	for i := 0; i < 17; i++ {
		h := fmt.Sprintf("%064x", i+1)
		entries = append(entries, fmt.Sprintf(`{"path":"d%02d/lib.so","size":1,"sha256":"%s"}`, i, h))
		files = append(files, h)
	}
	g.libBinaries(func(p *routing.StoragePackage) {
		p.EntriesJSON = `[{"path":"bin/own-` + p.ID + `","size":1,"sha256":"` + hashOf(p.ID[len(p.ID)-1:]) + `"},` + strings.Join(entries, ",") + `]`
	})
	req := cudartRequest()
	req.Files = files
	if _, err := g.extract(req); !errors.Is(err, ErrStorageExtractInvalid) || !strings.Contains(err.Error(), "director") {
		t.Fatalf("17 library directories: %v", err)
	}
	if jobs := g.jobsOn(g.st.ID); len(jobs) != 0 {
		t.Fatalf("a refused extract created jobs: %+v", jobs)
	}
}

// TestExtractRefusesTakingWhatADescriptorNeeds: a package whose descriptor's
// entry point, install script or library directory would only have
// extracted content is refused with a message that says so.
func TestExtractRefusesTakingWhatADescriptorNeeds(t *testing.T) {
	for _, tc := range []struct {
		name, desc, want string
	}{
		{"entry point", `{"platform":"linux-x86_64","entrypoints":["build/bin/libcudart.so"]}`, "entry point"},
		{"library dir", `{"platform":"linux-x86_64","library_dirs":["lib"]}`, "library"},
		{"install script", `{"platform":"linux-x86_64","install_script":"lib/cudart.so","entrypoints":["build/bin/llama-server"]}`, "install script"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newExtractFixture(t)
			f.libBinaries(func(p *routing.StoragePackage) {
				p.DescriptorJSON = tc.desc
				p.EntriesJSON = `[{"path":"build/bin/llama-server","size":5,"sha256":"` + hashOf(p.ID[len(p.ID)-1:]) + `"},{"path":"build/bin/libcudart.so","size":9,"sha256":"` + hashOf("7") + `"},{"path":"lib/cudart.so","size":9,"sha256":"` + hashOf("8") + `"}]`
			})
			req := cudartRequest()
			if tc.name != "entry point" {
				req.Files = []string{hashOf("8")}
			}
			if _, err := f.extract(req); !errors.Is(err, ErrStorageExtractInvalid) || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("err = %v, want a refusal naming the %s", err, tc.want)
			}
		})
	}
}

// sweep runs the sweeper an hour after the fixture's start with no report
// ever seen: every running agent job is silent.
func (f extractFixture) sweep() {
	f.e.svc.SweepStorageJobs(f.e.ctx, f.e.now.Add(time.Hour), func(string) (time.Time, bool) { return time.Time{}, false })
}

func (f extractFixture) acks() []string {
	f.e.t.Helper()
	doc, err := f.e.svc.AgentTransferDocument(f.e.ctx, f.st.ID)
	if err != nil {
		f.e.t.Fatal(err)
	}
	return doc.Storage.ExtractAcks
}

// TestExtractLateDoneRepairsTheCatalog: the sweeper fails an extract the
// agent then completes (a partition); the inventory meanwhile marks the
// packages missing. The late done result settles the catalog as a timely
// one would have, and the document acknowledges it until the agent stops
// reporting it.
func TestExtractLateDoneRepairsTheCatalog(t *testing.T) {
	f := newExtractFixture(t)
	f.twoQwens()
	dto, err := f.extract(ExtractRequest{PackageIDs: []string{"spk_bf", "spk_q8"}, Files: []string{hashOf("9")}, New: newProj()})
	if err != nil {
		t.Fatal(err)
	}
	f.sweep()
	if j := f.job(dto.ID); j.State != routing.StorageJobFailed || j.ErrorCode != StorageErrAgentSilent {
		t.Fatalf("job after the sweep = %+v", j)
	}
	if p := f.pkg(dto.PackageID); p.State != routing.StoragePackageFailed {
		t.Fatalf("shared after the sweep = %+v", p)
	}
	if err := f.e.svc.RecordStorageInventory(f.e.ctx, f.st.ID, []StorageInventoryEntry{
		{PackageID: "spk_bf", Files: []StorageInventoryFile{{RelPath: "model-BF16.gguf", Size: 7}}},
		{PackageID: "spk_q8", Files: []StorageInventoryFile{{RelPath: "model-Q8.gguf", Size: 7}}},
	}); err != nil {
		t.Fatal(err)
	}
	if p := f.pkg("spk_bf"); p.State != routing.StoragePackageMissing {
		t.Fatalf("spk_bf after the inventory = %+v", p)
	}
	f.agentDone(dto.ID)
	if p := f.pkg(dto.PackageID); p.State != routing.StoragePackageReady || len(p.Files) != 1 {
		t.Fatalf("shared after the late done = %+v", p)
	}
	for id, keep := range map[string]string{"spk_bf": "model-BF16.gguf", "spk_q8": "model-Q8.gguf"} {
		p := f.pkg(id)
		if p.State != routing.StoragePackageReady || len(p.Files) != 1 || p.Files[0].RelPath != keep || !slices.Equal(p.Deps, []string{dto.PackageID}) {
			t.Fatalf("%s after the late done = %+v", id, p)
		}
	}
	if got := f.acks(); !slices.Equal(got, []string{dto.ID}) {
		t.Fatalf("acks = %v, want the late extract", got)
	}
	// Repeated, it changes nothing; once the agent stops reporting it, the
	// acknowledgement goes.
	f.agentDone(dto.ID)
	if _, err := f.e.svc.RecordTransferReport(f.e.ctx, f.st.ID, AgentTransferReport{}); err != nil {
		t.Fatal(err)
	}
	if got := f.acks(); len(got) != 0 {
		t.Fatalf("acks after the agent forgot the outcome = %v", got)
	}
}

// TestExtractAcknowledgesEveryOutcome: a timely done and a failed extract
// are acknowledged too, so the agent stops reporting them.
func TestExtractAcknowledgesEveryOutcome(t *testing.T) {
	f := newExtractFixture(t)
	f.twoQwens()
	dto, err := f.extract(ExtractRequest{PackageIDs: []string{"spk_bf", "spk_q8"}, Files: []string{hashOf("9")}, New: newProj()})
	if err != nil {
		t.Fatal(err)
	}
	if got := f.acks(); len(got) != 0 {
		t.Fatalf("a running extract is acknowledged: %v", got)
	}
	f.agentDone(dto.ID)
	if got := f.acks(); !slices.Equal(got, []string{dto.ID}) {
		t.Fatalf("acks = %v", got)
	}
}

// TestExtractSweptSharedKeepsItsName: a new shared package failed by the
// sweeper may be on disk (the agent may have completed the extract), so an
// upload of its key does not replace it and a delete goes through the agent
// (once the agent has reported since, TestExtractDeleteWaitsForTheLateResult).
func TestExtractSweptSharedKeepsItsName(t *testing.T) {
	f := newExtractFixture(t)
	f.twoQwens()
	dto, err := f.extract(ExtractRequest{PackageIDs: []string{"spk_bf", "spk_q8"}, Files: []string{hashOf("9")}, New: newProj()})
	if err != nil {
		t.Fatal(err)
	}
	f.sweep()
	pkgs, err := f.e.routes.StoragePackagesByServer(f.e.ctx, f.st.ID)
	if err != nil {
		t.Fatal(err)
	}
	same := routing.StoragePackage{Kind: routing.StorageKindModel, Category: "chat", Name: "qwen-proj", Version: "1"}
	if _, err := f.e.svc.replaceableFailedPackage(f.e.ctx, pkgs, same); !errors.Is(err, routing.ErrStoragePackageExists) {
		t.Fatalf("an upload of the swept shared package's key: %v, want package_exists", err)
	}
	f.emptyReport()
	del, err := f.e.svc.DeleteStoragePackage(f.e.ctx, f.owner, f.st.ID, dto.PackageID)
	if err != nil {
		t.Fatal(err)
	}
	if del.State != routing.StorageJobRunning || f.pkg(dto.PackageID).State != routing.StoragePackageDeleting {
		t.Fatalf("delete = %+v, want it to go through the agent", del)
	}
}

// TestExtractKeepsItsPackagesFromOthers: while an extract runs, an
// inventory that no longer lists its packages' extracted files leaves them
// ready, and a copy of one of them is busy.
func TestExtractKeepsItsPackagesFromOthers(t *testing.T) {
	f := newExtractFixture(t)
	f.twoQwens()
	if _, err := f.extract(ExtractRequest{PackageIDs: []string{"spk_bf", "spk_q8"}, Files: []string{hashOf("9")}, New: newProj()}); err != nil {
		t.Fatal(err)
	}
	if err := f.e.svc.RecordStorageInventory(f.e.ctx, f.st.ID, []StorageInventoryEntry{
		{PackageID: "spk_bf", Files: []StorageInventoryFile{{RelPath: "model-BF16.gguf", Size: 7}}},
		{PackageID: "spk_q8", Files: []StorageInventoryFile{{RelPath: "model-Q8.gguf", Size: 7}}},
	}); err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{"spk_bf", "spk_q8"} {
		if p := f.pkg(id); p.State != routing.StoragePackageReady {
			t.Fatalf("%s during the extract = %+v, want ready", id, p)
		}
	}
	if _, err := f.e.svc.CreateCopyJobs(f.e.ctx, f.owner, f.st.ID, "spk_bf", CreateCopyJobsRequest{TargetServerIDs: []string{f.ai.ID}}); !errors.Is(err, ErrStoragePackageBusy) {
		t.Fatalf("copy during the extract: %v, want busy", err)
	}
}

// TestExtractAnswersAForeignPackageAsUnknown: a package of another storage
// server is answered like one that does not exist.
func TestExtractAnswersAForeignPackageAsUnknown(t *testing.T) {
	f := newExtractFixture(t)
	f.twoQwens()
	f.mk("spk_far", func(p *routing.StoragePackage) { p.ServerID = f.both.ID })
	_, foreign := f.extract(ExtractRequest{PackageIDs: []string{"spk_bf", "spk_far"}, Files: []string{hashOf("9")}, New: newProj()})
	_, unknown := f.extract(ExtractRequest{PackageIDs: []string{"spk_bf", "spk_none"}, Files: []string{hashOf("9")}, New: newProj()})
	if foreign == nil || unknown == nil || foreign.Error() != unknown.Error() {
		t.Fatalf("foreign %v, unknown %v: want the same answer", foreign, unknown)
	}
}

// emptyReport ingests a transfer report without any entry: the agent holds
// no outcome.
func (f extractFixture) emptyReport() {
	f.e.t.Helper()
	if _, err := f.e.svc.RecordTransferReport(f.e.ctx, f.st.ID, AgentTransferReport{}); err != nil {
		f.e.t.Fatal(err)
	}
}

// emptySHA256 is the SHA-256 of an empty file.
const emptySHA256 = "e3b0c44298fc1c149afbf4c8996fb92427ae41e4649b934ca495991b7852b855"

// TestExtractPlansLibraryDirsFromEveryEntry: an extracted content the first
// package holds at two paths, and two empty files sharing one digest, put
// every directory holding one of them into the plan the agent gets, the
// same directories its descriptor lists; that result is accepted.
func TestExtractPlansLibraryDirsFromEveryEntry(t *testing.T) {
	f := newExtractFixture(t)
	common := `{"path":"build/bin/libcudart.so","size":9,"sha256":"` + hashOf("7") + `"},{"path":"lib/libcudart.so","size":9,"sha256":"` + hashOf("7") + `"},` +
		`{"path":"a/empty","size":0,"sha256":"` + emptySHA256 + `"},{"path":"b/empty","size":0,"sha256":"` + emptySHA256 + `"}`
	f.libBinaries(func(p *routing.StoragePackage) {
		p.EntriesJSON = `[{"path":"build/bin/llama-server","size":5,"sha256":"` + hashOf(p.ID[len(p.ID)-1:]) + `"},` + common + `]`
	})
	req := cudartRequest()
	req.Files = []string{hashOf("7"), emptySHA256}
	dto, err := f.extract(req)
	if err != nil {
		t.Fatal(err)
	}
	want := []string{"a", "b", "build/bin", "lib"}
	doc, err := f.e.svc.AgentTransferDocument(f.e.ctx, f.st.ID)
	if err != nil || len(doc.Storage.Extracts) != 1 || !slices.Equal(doc.Storage.Extracts[0].LibraryDirs, want) {
		t.Fatalf("document extracts = %+v, %v, want library_dirs %v", doc.Storage.Extracts, err, want)
	}
	res := &AgentTransferJobResult{Packages: []AgentPackageResultDTO{{
		ID: dto.PackageID, Files: []AgentFileSpecDTO{{RelPath: "12/linux-x86_64/_.zip", Size: 50, SHA256: hashOf("c")}},
		Entries:       []byte(`[` + common + `,{"path":"op-package.json","size":60,"sha256":"` + hashOf("d") + `"}]`),
		UnpackedBytes: 78, Descriptor: []byte(`{"platform":"linux-x86_64","library_dirs":["a","b","build/bin","lib"]}`),
	}}}
	for _, id := range []string{"spk_b1", "spk_b2"} {
		res.Packages = append(res.Packages, AgentPackageResultDTO{
			ID: id, Files: []AgentFileSpecDTO{{RelPath: id + ".zip", Size: 60, SHA256: hashOf("e")}},
			Entries: []byte(`[{"path":"build/bin/llama-server","size":5,"sha256":"` + hashOf(id[len(id)-1:]) + `"}]`), UnpackedBytes: 5,
		})
	}
	f.report(dto.ID, AgentTransferJobReport{JobID: dto.ID, Phase: transferPhaseDone, Result: res})
	if j := f.job(dto.ID); j.State != routing.StorageJobDone {
		t.Fatalf("job = %+v, want the result accepted", j)
	}
}

// TestExtractRefusesALibraryDirectoryADescriptorCannotList: a directory of
// the extracted files that library_dirs cannot name (the agent would fail on
// it) is refused before any job exists.
func TestExtractRefusesALibraryDirectoryADescriptorCannotList(t *testing.T) {
	f := newExtractFixture(t)
	f.libBinaries(func(p *routing.StoragePackage) {
		p.EntriesJSON = `[{"path":"build/bin/llama-server","size":5,"sha256":"` + hashOf(p.ID[len(p.ID)-1:]) + `"},{"path":"lib+cuda/libcudart.so","size":9,"sha256":"` + hashOf("7") + `"}]`
	})
	if _, err := f.extract(cudartRequest()); !errors.Is(err, ErrStorageExtractInvalid) || !strings.Contains(err.Error(), "library director") {
		t.Fatalf("err = %v, want a refusal naming the library directory", err)
	}
	if jobs := f.jobsOn(f.st.ID); len(jobs) != 0 {
		t.Fatalf("a refused extract created jobs: %+v", jobs)
	}
}

// TestExtractDeleteWaitsForTheLateResult: after the sweeper failed an
// extract, its new shared package and its packages cannot be deleted until
// the storage server has reported after the failure without the job still
// running (a done outcome it kept would have been settled first), also
// after a gateway restart forgot every report.
func TestExtractDeleteWaitsForTheLateResult(t *testing.T) {
	f := newExtractFixture(t)
	f.twoQwens()
	dto, err := f.extract(ExtractRequest{PackageIDs: []string{"spk_bf", "spk_q8"}, Files: []string{hashOf("9")}, New: newProj()})
	if err != nil {
		t.Fatal(err)
	}
	f.emptyReport() // before the failure: says nothing about it
	f.sweep()
	refused := func(when string) {
		t.Helper()
		for _, id := range []string{dto.PackageID, "spk_bf", "spk_q8"} {
			if _, err := f.e.svc.DeleteStoragePackage(f.e.ctx, f.owner, f.st.ID, id); !errors.Is(err, ErrStoragePackageBusy) {
				t.Fatalf("%s: delete %s = %v, want busy", when, id, err)
			}
		}
	}
	refused("before any report")
	f.report(dto.ID, AgentTransferJobReport{JobID: dto.ID, Phase: "installing"})
	refused("while the agent still runs it")
	f.e.svc.storage.mu.Lock()
	f.e.svc.storage.lateExtracts, f.e.svc.storage.transferReports = nil, nil
	f.e.svc.storage.mu.Unlock()
	refused("after a restart")
	f.emptyReport()
	del, err := f.e.svc.DeleteStoragePackage(f.e.ctx, f.owner, f.st.ID, dto.PackageID)
	if err != nil || del.State != routing.StorageJobRunning {
		t.Fatalf("delete of the shared package after the report = %+v, %v", del, err)
	}
	if _, err := f.e.svc.DeleteStoragePackage(f.e.ctx, f.owner, f.st.ID, "spk_bf"); err != nil {
		t.Fatalf("delete of a package after the report: %v", err)
	}
}

// TestExtractDoneRacingTheSweeperRepairs: the report read the job running,
// the sweeper failed it before the outcome took the catalog lock; the done
// result still settles the catalog.
func TestExtractDoneRacingTheSweeperRepairs(t *testing.T) {
	f := newExtractFixture(t)
	f.twoQwens()
	dto, err := f.extract(ExtractRequest{PackageIDs: []string{"spk_bf", "spk_q8"}, Files: []string{hashOf("9")}, New: newProj()})
	if err != nil {
		t.Fatal(err)
	}
	running := f.job(dto.ID)
	res := f.doneResult(dto.ID)
	f.sweep()
	if err := f.e.svc.recordExtractOutcome(f.e.ctx, running, storageOutcome{State: routing.StorageJobDone, Result: res}); err != nil {
		t.Fatal(err)
	}
	if p := f.pkg(dto.PackageID); p.State != routing.StoragePackageReady {
		t.Fatalf("shared = %+v, want the late result applied", p)
	}
	if p := f.pkg("spk_q8"); len(p.Files) != 1 || !slices.Equal(p.Deps, []string{dto.PackageID}) {
		t.Fatalf("spk_q8 = %+v", p)
	}
}

// TestExtractLateDoneLeavesADeletingPackage: a late result is not applied
// when one of the extract's packages is no longer ready or missing (here
// deleting): nothing changes, and the outcome is still acknowledged.
func TestExtractLateDoneLeavesADeletingPackage(t *testing.T) {
	f := newExtractFixture(t)
	f.twoQwens()
	dto, err := f.extract(ExtractRequest{PackageIDs: []string{"spk_bf", "spk_q8"}, Files: []string{hashOf("9")}, New: newProj()})
	if err != nil {
		t.Fatal(err)
	}
	f.sweep()
	if err := f.e.routes.SetStoragePackageState(f.e.ctx, "spk_bf", routing.StoragePackageDeleting, ""); err != nil {
		t.Fatal(err)
	}
	f.agentDone(dto.ID)
	if p := f.pkg("spk_bf"); p.State != routing.StoragePackageDeleting || len(p.Files) != 2 {
		t.Fatalf("spk_bf = %+v, want it left deleting", p)
	}
	if p := f.pkg("spk_q8"); len(p.Files) != 2 || len(p.Deps) != 0 {
		t.Fatalf("spk_q8 changed: %+v", p)
	}
	if p := f.pkg(dto.PackageID); p.State != routing.StoragePackageFailed {
		t.Fatalf("shared = %+v", p)
	}
	if got := f.acks(); !slices.Equal(got, []string{dto.ID}) {
		t.Fatalf("acks = %v", got)
	}
}

// TestExtractIntoExistingBinaryNeedsItsLibraryPath: an existing binary
// shared package must hold the extracted files at its root or in one of its
// descriptor's library directories, else dependants could not load them.
func TestExtractIntoExistingBinaryNeedsItsLibraryPath(t *testing.T) {
	for _, tc := range []struct {
		name, desc string
		ok         bool
	}{
		{"no descriptor", "", false},
		{"other library dir", `{"platform":"linux-x86_64","library_dirs":["lib"]}`, false},
		{"its library dir", `{"platform":"linux-x86_64","library_dirs":["build/bin"]}`, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newExtractFixture(t)
			f.libBinaries(nil)
			f.mk("spk_rt", func(p *routing.StoragePackage) {
				p.Kind, p.Category, p.ArchiveFormat, p.Platform, p.Name, p.Version = routing.StorageKindBinary, "", routing.StorageArchiveZip, "linux-x86_64", "cudart", "12"
				p.Shared, p.DescriptorJSON = true, tc.desc
				p.EntriesJSON = `[{"path":"build/bin/libcudart.so","size":9,"sha256":"` + hashOf("7") + `"}]`
				p.Files = []routing.StoragePackageFile{{RelPath: "12/linux-x86_64/_.zip", Size: 50, SHA256: hashOf("c")}}
			})
			req := cudartRequest()
			req.New, req.ExistingSharedID = nil, "spk_rt"
			_, err := f.extract(req)
			if tc.ok != (err == nil) {
				t.Fatalf("err = %v, want ok %v", err, tc.ok)
			}
			if !tc.ok && (!errors.Is(err, ErrStorageExtractInvalid) || !strings.Contains(err.Error(), "library")) {
				t.Fatalf("err = %v, want a refusal naming the library path", err)
			}
		})
	}
}

// sourceJobsCounter counts the reads of a server's whole job history.
type sourceJobsCounter struct {
	routing.Store
	calls atomic.Int32
}

func (c *sourceJobsCounter) StorageJobsBySource(ctx context.Context, serverID string, active bool, limit int) ([]routing.StorageJob, error) {
	c.calls.Add(1)
	return c.Store.StorageJobsBySource(ctx, serverID, active, limit)
}

// TestExtractLateHoldsReadHistoryOnce: after a restart, before the storage
// server's first report, the deletes of its packages still wait for a late
// extract result, but its job history is read once, not per delete.
func TestExtractLateHoldsReadHistoryOnce(t *testing.T) {
	f := newExtractFixture(t)
	f.twoQwens()
	dto, err := f.extract(ExtractRequest{PackageIDs: []string{"spk_bf", "spk_q8"}, Files: []string{hashOf("9")}, New: newProj()})
	if err != nil {
		t.Fatal(err)
	}
	f.sweep()
	f.e.svc.storage.mu.Lock()
	f.e.svc.storage.lateExtracts, f.e.svc.storage.transferReports = nil, nil
	f.e.svc.storage.mu.Unlock()
	counter := &sourceJobsCounter{Store: f.e.svc.routes}
	f.e.svc.routes = counter
	for range 2 {
		for _, id := range []string{dto.PackageID, "spk_bf", "spk_q8"} {
			if _, err := f.e.svc.DeleteStoragePackage(f.e.ctx, f.owner, f.st.ID, id); !errors.Is(err, ErrStoragePackageBusy) {
				t.Fatalf("delete %s after a restart = %v, want busy", id, err)
			}
		}
	}
	if n := counter.calls.Load(); n != 1 {
		t.Fatalf("job history read %d times, want once", n)
	}
}

// TestExtractIntoExistingRefusedWhenInventoryShort: an existing shared
// package the storage server's last inventory judged short (a file missing
// or of another size) is refused as an extract target, even before its row
// turned missing: the originals' copies would be released onto it.
func TestExtractIntoExistingRefusedWhenInventoryShort(t *testing.T) {
	f := newExtractFixture(t)
	f.twoQwens()
	f.mkModel("spk_px", map[string]string{"mmproj.gguf": "9"})
	p := f.pkg("spk_px")
	p.Shared = true
	if err := f.e.routes.DeleteStoragePackage(f.e.ctx, "spk_px"); err != nil {
		t.Fatal(err)
	}
	if err := f.e.routes.CreateStoragePackage(f.e.ctx, p); err != nil {
		t.Fatal(err)
	}
	setInventory := func(files map[string]int64) {
		f.e.svc.storage.mu.Lock()
		defer f.e.svc.storage.mu.Unlock()
		f.e.svc.storage.lastInventory = map[string]map[string]map[string]int64{f.st.ID: {"spk_px": files}}
	}
	setInventory(map[string]int64{p.Files[0].RelPath: p.Files[0].Size - 1})
	req := ExtractRequest{PackageIDs: []string{"spk_bf"}, Files: []string{hashOf("9")}, ExistingSharedID: "spk_px"}
	if _, err := f.extract(req); !errors.Is(err, ErrStorageExtractInvalid) || !strings.Contains(err.Error(), "not all on the storage disk") {
		t.Fatalf("extract into a short shared package = %v", err)
	}
	setInventory(map[string]int64{p.Files[0].RelPath: p.Files[0].Size})
	if _, err := f.extract(req); err != nil {
		t.Fatalf("extract into a complete shared package = %v", err)
	}
}

// TestExtractIntoExistingAcceptedWhenNotInInventoryYet: a shared package
// that turned ready after the storage server's last inventory (through its
// transfer report) is not in that inventory at all. The inventory has not
// judged it yet, so it is accepted as an extract target as if no inventory
// had been reported (the agent hashes the target's files before it changes
// anything).
func TestExtractIntoExistingAcceptedWhenNotInInventoryYet(t *testing.T) {
	f := newExtractFixture(t)
	f.twoQwens()
	f.mkModel("spk_px", map[string]string{"mmproj.gguf": "9"})
	p := f.pkg("spk_px")
	p.Shared = true
	if err := f.e.routes.DeleteStoragePackage(f.e.ctx, "spk_px"); err != nil {
		t.Fatal(err)
	}
	if err := f.e.routes.CreateStoragePackage(f.e.ctx, p); err != nil {
		t.Fatal(err)
	}
	bf := f.pkg("spk_bf")
	files := map[string]int64{}
	for _, fl := range bf.Files {
		files[fl.RelPath] = fl.Size
	}
	f.e.svc.storage.mu.Lock()
	f.e.svc.storage.lastInventory = map[string]map[string]map[string]int64{f.st.ID: {"spk_bf": files}}
	f.e.svc.storage.mu.Unlock()
	req := ExtractRequest{PackageIDs: []string{"spk_bf"}, Files: []string{hashOf("9")}, ExistingSharedID: "spk_px"}
	if _, err := f.extract(req); err != nil {
		t.Fatalf("extract into a shared package the inventory does not list yet = %v", err)
	}
}
