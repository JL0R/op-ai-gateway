// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package portal

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"op-ai-gateway/internal/routing"
	"op-ai-gateway/internal/store"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"
)

// newImageUploadFixture is an upload fixture whose agent also declares
// storage_images.
func newImageUploadFixture(t *testing.T) uploadFixture {
	t.Helper()
	f := newUploadFixture(t)
	f.e.svc.agentFeatures = fakeAgentFeatures{f.st.ID: {AgentFeatureStorageRole, AgentFeatureStorageVersions, AgentFeatureStorageImages}}
	return f
}

func imageUpload(version string) CreateStorageUploadRequest {
	return CreateStorageUploadRequest{
		Kind: routing.StorageKindImage, Name: "agent-codex", Version: version, ArchiveFormat: routing.StorageArchiveOCI,
		Files: []UploadFileRequest{{RelPath: "x.tar", Size: 10}},
	}
}

func imageDigest(c string) string { return "sha256:" + hexOf(c) }

// imageBlob is the layout file of the blob whose hex is hexOf(c).
func imageBlob(c string, size int64) AgentFileSpecDTO {
	return AgentFileSpecDTO{RelPath: "blobs/sha256/" + hexOf(c), Size: size, SHA256: hexOf(c)}
}

// imageResult is a two-platform image: index 1 (100 bytes), amd64 with
// manifest 2, config 4 and layers 6 and 7, arm64 with manifest 3, config 5
// and layer 8. Only amd64 carries the version label.
func imageResult() *AgentTransferJobResult {
	return &AgentTransferJobResult{
		Files: []AgentFileSpecDTO{
			{RelPath: "oci-layout", Size: 30, SHA256: hexOf("a")},
			{RelPath: "index.json", Size: 200, SHA256: hexOf("b")},
			imageBlob("1", 100), imageBlob("2", 10), imageBlob("3", 10), imageBlob("4", 20), imageBlob("5", 20),
			imageBlob("6", 1000), imageBlob("7", 2000), imageBlob("8", 3000),
		},
		Image: &AgentImageResultDTO{
			IndexDigest: imageDigest("1"), IndexSize: 100,
			Platforms: []AgentImagePlatformDTO{
				{
					Platform: "linux/amd64", ManifestDigest: imageDigest("2"), ConfigDigest: imageDigest("4"), Bytes: 3030, Layers: 2,
					Labels: map[string]string{"org.opencontainers.image.version": "2.16.1", "org.opencontainers.image.title": "codex"}, Created: "2026-12-30T10:00:00Z",
				},
				{Platform: "linux/arm64", ManifestDigest: imageDigest("3"), ConfigDigest: imageDigest("5"), Bytes: 3030, Layers: 1},
			},
		},
	}
}

// imageFilesSize is the summed size of imageResult's files.
const imageFilesSize = 30 + 200 + 100 + 10 + 10 + 20 + 20 + 1000 + 2000 + 3000

func (f uploadFixture) reportDone(jobID string, res *AgentTransferJobResult) {
	f.e.t.Helper()
	rep := AgentTransferJobReport{JobID: jobID, Phase: transferPhaseDone, Result: res}
	if _, err := f.e.svc.RecordTransferReport(f.e.ctx, f.st.ID, AgentTransferReport{Jobs: []AgentTransferJobReport{rep}}); err != nil {
		f.e.t.Fatal(err)
	}
}

func TestCreateImageUploadNormalizes(t *testing.T) {
	f := newImageUploadFixture(t)
	dto, err := f.e.svc.CreateStorageUpload(f.e.ctx, f.owner, f.st.ID, imageUpload("2.16.1-a"))
	if err != nil {
		t.Fatal(err)
	}
	if len(dto.Files) != 1 || dto.Files[0].RelPath != "image.tar" {
		t.Fatalf("files = %+v", dto.Files)
	}
	job, _ := f.e.routes.StorageJob(f.e.ctx, dto.JobID)
	snap, ok := parseStorageSnapshot(job)
	if !ok || snap.Kind != routing.StorageKindImage || snap.ArchiveFormat != routing.StorageArchiveOCI ||
		len(snap.Files) != 1 || snap.Files[0] != (StorageSnapshotFile{RelPath: "image.tar", Size: 10}) {
		t.Fatalf("snapshot = %+v", snap)
	}
	pkg, _ := f.e.routes.StoragePackage(f.e.ctx, dto.PackageID)
	if pkg.State != routing.StoragePackageIngesting || pkg.Kind != routing.StorageKindImage || pkg.Version != "2.16.1-a" {
		t.Fatalf("package = %+v", pkg)
	}
	// The agent is sent the upload with the image archive's file name.
	doc, err := f.e.svc.AgentTransferDocument(f.e.ctx, f.st.ID)
	if err != nil || len(doc.Storage.Uploads) != 1 || doc.Storage.Uploads[0].Package.Files[0].RelPath != "image.tar" ||
		doc.Storage.Uploads[0].Package.Kind != routing.StorageKindImage {
		t.Fatalf("document = %+v, %v", doc.Storage, err)
	}
}

func TestCreateImageUploadRefusals(t *testing.T) {
	cases := []struct {
		name  string
		setup func(f uploadFixture)
		req   func() CreateStorageUploadRequest
		want  error
	}{
		{"bad name", nil, func() CreateStorageUploadRequest {
			r := imageUpload("1")
			r.Name = "Agent_Codex"
			return r
		}, ErrStorageImageInvalid},
		{"unsafe version", nil, func() CreateStorageUploadRequest { return imageUpload("../1") }, ErrStorageImageInvalid},
		{"no version", nil, func() CreateStorageUploadRequest { return imageUpload("") }, ErrStorageImageInvalid},
		{"category set", nil, func() CreateStorageUploadRequest {
			r := imageUpload("1")
			r.Category = "chat"
			return r
		}, ErrStorageImageInvalid},
		{"variant set", nil, func() CreateStorageUploadRequest {
			r := imageUpload("1")
			r.Variant = "v1"
			return r
		}, ErrStorageImageInvalid},
		{"platform set", nil, func() CreateStorageUploadRequest {
			r := imageUpload("1")
			r.Platform = "linux-x86_64"
			return r
		}, ErrStorageImageInvalid},
		{"zip", nil, func() CreateStorageUploadRequest {
			r := imageUpload("1")
			r.ArchiveFormat = routing.StorageArchiveZip
			return r
		}, ErrStorageImageInvalid},
		{"two files", nil, func() CreateStorageUploadRequest {
			r := imageUpload("1")
			r.Files = append(r.Files, UploadFileRequest{RelPath: "y.tar", Size: 1})
			return r
		}, ErrStorageImageInvalid},
		{"archive over the agent's cap", nil, func() CreateStorageUploadRequest {
			r := imageUpload("1")
			r.Files[0].Size = maxStorageImageArchiveBytes + 1
			return r
		}, ErrStorageImageInvalid},
		{"agent without storage_images", func(f uploadFixture) {
			f.e.svc.agentFeatures = fakeAgentFeatures{f.st.ID: {AgentFeatureStorageRole, AgentFeatureStorageVersions}}
		}, func() CreateStorageUploadRequest { return imageUpload("1") }, ErrStorageImageUnsupported},
		{"no binaries directory", func(f uploadFixture) {
			f.caps(StorageCaps{ModelsDir: true, ListenPort: 7443, Listening: true})
		}, func() CreateStorageUploadRequest { return imageUpload("1") }, ErrStorageDirNotConfigured},
		{"no room for the archive and its layout", func(f uploadFixture) {
			// 6 GiB free hold 5 GiB plus the margin, but not the layout
			// the agent writes next to the archive.
			f.disk(f.e.now, uint64(6*gib), storageDirBinaries)
		}, func() CreateStorageUploadRequest {
			r := imageUpload("1")
			r.Files[0].Size = 5 * gib
			return r
		}, ErrStorageSpaceInsufficient},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			f := newImageUploadFixture(t)
			if c.setup != nil {
				c.setup(f)
			}
			_, err := f.e.svc.CreateStorageUpload(f.e.ctx, f.owner, f.st.ID, c.req())
			if !errors.Is(err, c.want) {
				t.Fatalf("err = %v, want %v", err, c.want)
			}
			if errors.Is(err, ErrStorageImageInvalid) && strings.Contains(err.Error(), "Agent_Codex") {
				t.Fatalf("the refusal quotes the request: %v", err)
			}
		})
	}
}

func TestStorageStatusReportsImages(t *testing.T) {
	f := newImageUploadFixture(t)
	if st := f.e.svc.storageStatus(f.e.ctx, f.server()); !st.Images {
		t.Fatalf("status = %+v, want images", st)
	}
	f.e.svc.agentFeatures = fakeAgentFeatures{f.st.ID: {AgentFeatureStorageRole}}
	if st := f.e.svc.storageStatus(f.e.ctx, f.server()); st.Images {
		t.Fatalf("status = %+v, want no images", st)
	}
}

func TestImageIngestReadyCarriesMeta(t *testing.T) {
	f := newImageUploadFixture(t)
	dto, err := f.e.svc.CreateStorageUpload(f.e.ctx, f.owner, f.st.ID, imageUpload("2.16.1-a"))
	if err != nil {
		t.Fatal(err)
	}
	res := imageResult()
	f.reportDone(dto.JobID, res)
	job, _ := f.e.routes.StorageJob(f.e.ctx, dto.JobID)
	if job.State != routing.StorageJobDone {
		t.Fatalf("job = %+v", job)
	}
	pkg, _ := f.e.routes.StoragePackage(f.e.ctx, dto.PackageID)
	if pkg.State != routing.StoragePackageReady || pkg.SizeBytes != imageFilesSize || len(pkg.Files) != len(res.Files) {
		t.Fatalf("package = %+v", pkg)
	}
	assertImageMeta(t, pkg.ImageJSON)

	got := storagePackageDTO(pkg).Image
	if got == nil {
		t.Fatal("the DTO has no image")
	}
	if got.Reference != "op-images.invalid/agent-codex@"+imageDigest("1") || got.IndexDigest != imageDigest("1") ||
		got.VersionLabel != "2.16.1" || got.Origin != routing.StorageImageOriginUpload || len(got.Platforms) != 2 {
		t.Fatalf("image = %+v", got)
	}
	if got.Platforms[0] != (StorageImagePlatformDTO{
		Platform: "linux/amd64", ManifestDigest: imageDigest("2"), ConfigDigest: imageDigest("4"), Bytes: 3030, Layers: 2, Created: "2026-12-30T10:00:00Z",
	}) {
		t.Fatalf("platform = %+v", got.Platforms[0])
	}
	// A package without image metadata has no image in its DTO.
	if storagePackageDTO(routing.StoragePackage{Kind: routing.StorageKindModel}).Image != nil {
		t.Fatal("a model has an image")
	}
}

// assertImageMeta checks the stored metadata of imageResult: the labels of
// each platform survive, the version label is amd64's.
func assertImageMeta(t *testing.T, raw string) {
	t.Helper()
	meta, ok := routing.ParseStorageImageMeta(raw)
	if !ok {
		t.Fatalf("image json %q does not parse", raw)
	}
	want := routing.StorageImageMeta{
		IndexDigest: imageDigest("1"), IndexSize: 100, VersionLabel: "2.16.1", Origin: routing.StorageImageOriginUpload,
		Platforms: []routing.StorageImagePlatform{
			{
				Platform: "linux/amd64", ManifestDigest: imageDigest("2"), ConfigDigest: imageDigest("4"), Bytes: 3030, Layers: 2,
				Labels: map[string]string{"org.opencontainers.image.version": "2.16.1", "org.opencontainers.image.title": "codex"}, Created: "2026-12-30T10:00:00Z",
			},
			{Platform: "linux/arm64", ManifestDigest: imageDigest("3"), ConfigDigest: imageDigest("5"), Bytes: 3030, Layers: 1},
		},
	}
	if !reflect.DeepEqual(meta, want) {
		t.Fatalf("meta = %+v, want %+v", meta, want)
	}
}

// TestImageIngestMetaOnSQLite round-trips the metadata an ingest builds
// through the SQLite store: it is read back with its labels.
func TestImageIngestMetaOnSQLite(t *testing.T) {
	st, err := store.OpenSQLite(filepath.Join(t.TempDir(), "gateway.db"))
	if err != nil {
		t.Fatalf("OpenSQLite: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })
	ctx := context.Background()
	if err := st.Migrate(ctx); err != nil {
		t.Fatalf("Migrate: %v", err)
	}
	snap, _ := json.Marshal(StorageJobSnapshot{
		ID: "spk_img", Kind: routing.StorageKindImage, Name: "agent-codex", Version: "1", ArchiveFormat: routing.StorageArchiveOCI,
		Files: []StorageSnapshotFile{{RelPath: "image.tar", Size: 10}},
	})
	now := time.Date(2026, 12, 31, 12, 0, 0, 0, time.UTC)
	if err := st.CreateAIServer(ctx, routing.AIServer{
		ID: "srv_s", Name: "srv_s", Domain: "srv-s.test", Roles: []string{routing.ServerRoleStorage},
		Status: routing.ServerStatusActive, CreatedAt: now, UpdatedAt: now,
	}); err != nil {
		t.Fatal(err)
	}
	if err := st.CreateStorageJob(ctx, routing.StorageJob{
		ID: "sjb_img", Kind: routing.StorageJobUpload, State: routing.StorageJobRunning, SourceServerID: "srv_s",
		PackageID: "spk_img", PackageSnapshot: string(snap), CreatedAt: now, StartedAt: &now,
	}); err != nil {
		t.Fatal(err)
	}
	if err := st.CreateStoragePackage(ctx, routing.StoragePackage{
		ID: "spk_img", ServerID: "srv_s", Kind: routing.StorageKindImage, Name: "agent-codex", Version: "1", ArchiveFormat: routing.StorageArchiveOCI,
		Source: routing.StorageSourceUpload, State: routing.StoragePackageIngesting, SizeBytes: 10, CreatedAt: now, UpdatedAt: now,
		Files: []routing.StoragePackageFile{{RelPath: "image.tar", Size: 10}},
	}); err != nil {
		t.Fatal(err)
	}
	svc := NewService(ServiceDeps{Routes: st, Clock: func() time.Time { return now }})
	rep := AgentTransferReport{Jobs: []AgentTransferJobReport{{JobID: "sjb_img", Phase: transferPhaseDone, Result: imageResult()}}}
	if _, err := svc.RecordTransferReport(ctx, "srv_s", rep); err != nil {
		t.Fatal(err)
	}
	pkg, err := st.StoragePackage(ctx, "spk_img")
	if err != nil || pkg.State != routing.StoragePackageReady {
		t.Fatalf("package = %+v, %v", pkg, err)
	}
	assertImageMeta(t, pkg.ImageJSON)
}

func TestImageIngestMismatchRejected(t *testing.T) {
	without := func(rel string) func(*AgentTransferJobResult) {
		return func(r *AgentTransferJobResult) {
			r.Files = slices.DeleteFunc(r.Files, func(f AgentFileSpecDTO) bool { return f.RelPath == rel })
		}
	}
	singleLayer := func(r *AgentTransferJobResult) {
		// amd64 alone, with one layer (6); layer 6 is then dropped.
		r.Image.Platforms = r.Image.Platforms[:1]
		r.Image.Platforms[0].Layers = 1
		r.Files = slices.DeleteFunc(r.Files, func(f AgentFileSpecDTO) bool {
			return slices.Contains([]string{hexOf("3"), hexOf("5"), hexOf("6"), hexOf("7"), hexOf("8")}, strings.TrimPrefix(f.RelPath, "blobs/sha256/"))
		})
	}
	cases := []struct {
		name   string
		change func(*AgentTransferJobResult)
	}{
		{"the result lacks a layer file", singleLayer},
		{"no image", func(r *AgentTransferJobResult) { r.Image = nil }},
		{"no platforms", func(r *AgentTransferJobResult) { r.Image.Platforms = nil }},
		{"an invalid index digest", func(r *AgentTransferJobResult) { r.Image.IndexDigest = "sha256:" + hexOf("Z") }},
		{"no index blob", without("blobs/sha256/" + hexOf("1"))},
		{"an index blob of another size", func(r *AgentTransferJobResult) { r.Image.IndexSize = 99 }},
		{"no manifest", without("blobs/sha256/" + hexOf("3"))},
		{"no config", without("blobs/sha256/" + hexOf("4"))},
		{"no index.json", without("index.json")},
		{"no oci-layout", without("oci-layout")},
		{"a blob whose hash is not its name", func(r *AgentTransferJobResult) { r.Files[3].SHA256 = hexOf("9") }},
		{"a file outside the layout", func(r *AgentTransferJobResult) {
			r.Files = append(r.Files, AgentFileSpecDTO{RelPath: "image.tar", Size: 10, SHA256: hexOf("c")})
		}},
		{"more blobs than layers", func(r *AgentTransferJobResult) { r.Files = append(r.Files, imageBlob("9", 5)) }},
		{"a file twice", func(r *AgentTransferJobResult) { r.Files = append(r.Files, r.Files[0]) }},
		{"an unsupported platform", func(r *AgentTransferJobResult) { r.Image.Platforms[1].Platform = "linux/arm/v7" }},
		{"an arm64 platform with a variant", func(r *AgentTransferJobResult) { r.Image.Platforms[1].Platform = "linux/arm64/v8" }},
		{"a label value over its bound", func(r *AgentTransferJobResult) {
			r.Image.Platforms[0].Labels["org.opencontainers.image.description"] = strings.Repeat("x", maxStorageImageLabelValue+1)
		}},
		{"a label key over its bound", func(r *AgentTransferJobResult) {
			r.Image.Platforms[0].Labels[strings.Repeat("k", maxStorageImageLabelKey+1)] = "v"
		}},
		{"too many labels", func(r *AgentTransferJobResult) {
			r.Image.Platforms[1].Labels = map[string]string{}
			for i := range maxStorageImageLabels + 1 {
				r.Image.Platforms[1].Labels[fmt.Sprintf("l%d", i)] = "v"
			}
		}},
		{"a creation time over its bound", func(r *AgentTransferJobResult) {
			r.Image.Platforms[0].Created = strings.Repeat("2", maxStorageImageCreated+1)
		}},
		{"a version label over its bound", func(r *AgentTransferJobResult) {
			r.Image.Platforms[0].Labels[storageImageVersionLabel] = strings.Repeat("1", maxStorageImageVersionLabel+1)
		}},
		{"an invalid file hash", func(r *AgentTransferJobResult) { r.Files[0].SHA256 = "x" }},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			f := newImageUploadFixture(t)
			dto, err := f.e.svc.CreateStorageUpload(f.e.ctx, f.owner, f.st.ID, imageUpload("1"))
			if err != nil {
				t.Fatal(err)
			}
			res := imageResult()
			c.change(res)
			f.reportDone(dto.JobID, res)
			job, _ := f.e.routes.StorageJob(f.e.ctx, dto.JobID)
			if job.State != routing.StorageJobFailed || job.ErrorCode != StorageErrUploadResultMismatch {
				t.Fatalf("job = %+v", job)
			}
			pkg, _ := f.e.routes.StoragePackage(f.e.ctx, dto.PackageID)
			if pkg.State != routing.StoragePackageDeleting || pkg.ImageJSON != "" {
				t.Fatalf("package = %+v", pkg)
			}
			// The installed layout is sent to the agent for removal; once it
			// is removed the row is gone.
			del := activeDeleteJob(t, f.e, dto.PackageID)
			f.reportDone(del.ID, nil)
			if _, err := f.e.routes.StoragePackage(f.e.ctx, dto.PackageID); !errors.Is(err, routing.ErrStoragePackageNotFound) {
				t.Fatalf("row after the delete: %v", err)
			}
		})
	}
	t.Run("the complete image is accepted", func(t *testing.T) {
		if msg := imageResultMismatch(imageResult()); msg != "" {
			t.Fatalf("mismatch = %q", msg)
		}
	})
	t.Run("layers shared by the platforms are accepted", func(t *testing.T) {
		res := imageResult()
		// arm64's layer is amd64's layer 6: blob 8 is not in the layout.
		res.Files = slices.DeleteFunc(res.Files, func(f AgentFileSpecDTO) bool { return f.RelPath == "blobs/sha256/"+hexOf("8") })
		if msg := imageResultMismatch(res); msg != "" {
			t.Fatalf("mismatch = %q", msg)
		}
	})
}

func TestImageIngestDuplicateRejected(t *testing.T) {
	f := newImageUploadFixture(t)
	first, err := f.e.svc.CreateStorageUpload(f.e.ctx, f.owner, f.st.ID, imageUpload("2.16.1-a"))
	if err != nil {
		t.Fatal(err)
	}
	f.reportDone(first.JobID, imageResult())
	before, _ := f.e.routes.StoragePackage(f.e.ctx, first.PackageID)
	if before.State != routing.StoragePackageReady {
		t.Fatalf("first package = %+v", before)
	}

	second, err := f.e.svc.CreateStorageUpload(f.e.ctx, f.owner, f.st.ID, imageUpload("2.16.1-b"))
	if err != nil {
		t.Fatal(err)
	}
	f.reportDone(second.JobID, imageResult())
	job, _ := f.e.routes.StorageJob(f.e.ctx, second.JobID)
	if job.State != routing.StorageJobFailed || job.ErrorCode != StorageErrImageDuplicate || job.ErrorMessage != "identical to version 2.16.1-a" {
		t.Fatalf("job = %+v", job)
	}
	pkg, _ := f.e.routes.StoragePackage(f.e.ctx, second.PackageID)
	if pkg.State != routing.StoragePackageDeleting || pkg.Error != StorageErrImageDuplicate {
		t.Fatalf("second package = %+v", pkg)
	}
	if after, _ := f.e.routes.StoragePackage(f.e.ctx, first.PackageID); !reflect.DeepEqual(after, before) {
		t.Fatalf("first package changed: %+v, was %+v", after, before)
	}

	del := activeDeleteJob(t, f.e, second.PackageID)
	f.reportDone(del.ID, nil)
	pkgs, err := f.e.routes.StoragePackagesByServer(f.e.ctx, f.st.ID)
	if err != nil {
		t.Fatal(err)
	}
	for _, p := range pkgs {
		if p.ID == second.PackageID {
			t.Fatalf("the duplicate is still listed: %+v", p)
		}
	}

	// Another image of the same name is no duplicate.
	third, err := f.e.svc.CreateStorageUpload(f.e.ctx, f.owner, f.st.ID, imageUpload("3"))
	if err != nil {
		t.Fatal(err)
	}
	other := imageResult()
	other.Image.IndexDigest = imageDigest("9")
	other.Files[2] = imageBlob("9", 100)
	f.reportDone(third.JobID, other)
	if p, _ := f.e.routes.StoragePackage(f.e.ctx, third.PackageID); p.State != routing.StoragePackageReady {
		t.Fatalf("third package = %+v", p)
	}
}
