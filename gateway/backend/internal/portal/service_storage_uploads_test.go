// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package portal

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"op-ai-gateway/internal/routing"
	"reflect"
	"strings"
	"testing"
	"time"
)

const gib = int64(1) << 30

// uploadFixture is a catalog fixture whose storage server has an effective
// storage role: storage_role declared, both directories, a loopback LAN
// address, a plaintext listener on 7443 and a recent disk sample with 100 GiB
// free for both directories.
type uploadFixture struct {
	*catalogFixture
}

func newUploadFixture(t *testing.T) uploadFixture {
	t.Helper()
	f := uploadFixture{newCatalogFixture(t)}
	f.e.svc.settingsVolatile = true
	f.e.svc.agentFeatures = fakeAgentFeatures{f.st.ID: {AgentFeatureStorageRole, AgentFeatureStorageVersions}}
	f.caps(StorageCaps{BinariesDir: true, ModelsDir: true, ListenPort: 7443, Listening: true})
	f.lan("127.0.0.1")
	f.disk(f.e.now.Add(-time.Minute), uint64(100*gib), storageDirBinaries, storageDirModels)
	return f
}

func (f uploadFixture) caps(c StorageCaps) {
	f.e.t.Helper()
	raw, _ := json.Marshal(c)
	s := string(raw)
	if err := f.e.routes.UpsertTransferCapabilities(f.e.ctx, f.st.ID, &s, nil, nil, nil, f.e.now); err != nil {
		f.e.t.Fatal(err)
	}
}

func (f uploadFixture) server() routing.AIServer {
	f.e.t.Helper()
	srv, err := f.e.routes.AIServerByID(f.e.ctx, f.st.ID)
	if err != nil {
		f.e.t.Fatal(err)
	}
	return srv
}

func (f uploadFixture) lan(addr string) {
	f.e.t.Helper()
	srv := f.server()
	srv.LANAddress, srv.LANSource = addr, routing.LANSourceManual
	if err := f.e.routes.UpdateAIServer(f.e.ctx, srv); err != nil {
		f.e.t.Fatal(err)
	}
}

func (f uploadFixture) mesh(enabled bool, ip string) {
	f.e.t.Helper()
	srv := f.server()
	srv.NetbirdEnabled = enabled
	if err := f.e.routes.UpdateAIServer(f.e.ctx, srv); err != nil {
		f.e.t.Fatal(err)
	}
	if err := f.e.routes.UpdateServerNetbirdState(f.e.ctx, f.st.ID, srv.Domain, "peer", ip, true); err != nil {
		f.e.t.Fatal(err)
	}
}

func (f uploadFixture) disk(at time.Time, free uint64, dirs ...string) {
	f.e.t.Helper()
	if err := f.e.routes.InsertTelemetrySample(f.e.ctx, routing.TelemetrySample{
		ServerID: f.st.ID, ReportedAt: at,
		Disks: []routing.DiskSample{{Volume: "/data", Dirs: dirs, TotalBytes: free * 2, FreeBytes: free}},
	}); err != nil {
		f.e.t.Fatal(err)
	}
}

func (f uploadFixture) cert(domain string) {
	f.e.t.Helper()
	if err := f.e.routes.UpsertCertificate(f.e.ctx, routing.Certificate{
		Domain: domain, ServerID: f.st.ID, FullchainPEM: "chain", KeySealed: "key",
		NotBefore: f.e.now.Add(-time.Hour), NotAfter: f.e.now.Add(90 * 24 * time.Hour), IssuedAt: f.e.now,
	}); err != nil {
		f.e.t.Fatal(err)
	}
}

func modelUpload(files ...UploadFileRequest) CreateStorageUploadRequest {
	if len(files) == 0 {
		files = []UploadFileRequest{{RelPath: "a.gguf", Size: 10}}
	}
	return CreateStorageUploadRequest{Kind: routing.StorageKindModel, Category: "chat", Name: "qwen3", Files: files}
}

func binaryUpload() CreateStorageUploadRequest {
	return CreateStorageUploadRequest{
		Kind: routing.StorageKindBinary, Name: "llama.cpp", Version: "b6100", ArchiveFormat: routing.StorageArchiveZip,
		Files: []UploadFileRequest{{RelPath: "whatever.zip", Size: 1000, ExpectedSHA256: strings.Repeat("b", 64)}},
	}
}

func TestCreateStorageUploadValidates(t *testing.T) {
	cases := []struct {
		name  string
		setup func(f uploadFixture)
		req   func() CreateStorageUploadRequest
		want  error // nil: accepted
	}{
		{"valid model", nil, func() CreateStorageUploadRequest { return modelUpload() }, nil},
		{"valid binary", nil, binaryUpload, nil},
		{"wrong kind dir", func(f uploadFixture) {
			f.caps(StorageCaps{ModelsDir: true, ListenPort: 7443, Listening: true})
		}, binaryUpload, ErrStorageDirNotConfigured},
		{"role not effective", func(f uploadFixture) {
			f.e.svc.agentFeatures = fakeAgentFeatures{}
		}, func() CreateStorageUploadRequest { return modelUpload() }, ErrStorageDirNotConfigured},
		{"two files for a binary", nil, func() CreateStorageUploadRequest {
			r := binaryUpload()
			r.Files = append(r.Files, UploadFileRequest{RelPath: "x.zip", Size: 1})
			return r
		}, ErrStorageUploadInvalid},
		{"binary without version", nil, func() CreateStorageUploadRequest {
			r := binaryUpload()
			r.Version = ""
			return r
		}, ErrStorageUploadInvalid},
		{"binary version filling the archive name", nil, func() CreateStorageUploadRequest {
			r := binaryUpload()
			r.Version = strings.Repeat("v", 124) // v...v.zip is 128 bytes
			return r
		}, nil},
		{"binary version too long for the archive name", nil, func() CreateStorageUploadRequest {
			r := binaryUpload()
			r.Version = strings.Repeat("v", 125) // v...v.zip would be 129 bytes
			return r
		}, ErrStorageUploadInvalid},
		{"tar.gz version too long for the archive name", nil, func() CreateStorageUploadRequest {
			r := binaryUpload()
			r.Version, r.ArchiveFormat = strings.Repeat("v", 122), routing.StorageArchiveTarGz
			return r
		}, ErrStorageUploadInvalid},
		{"listener not listening", func(f uploadFixture) {
			f.caps(StorageCaps{BinariesDir: true, ModelsDir: true, ListenPort: 7443, Listening: false})
		}, func() CreateStorageUploadRequest { return modelUpload() }, ErrStorageAgentUnreachable},
		{"listener port unknown", func(f uploadFixture) {
			f.caps(StorageCaps{BinariesDir: true, ModelsDir: true, ListenPort: 0, Listening: true})
		}, func() CreateStorageUploadRequest { return modelUpload() }, ErrStorageAgentUnreachable},
		{"binary with an unknown format", nil, func() CreateStorageUploadRequest {
			r := binaryUpload()
			r.ArchiveFormat = "rar"
			return r
		}, ErrStorageUploadInvalid},
		{"model with a version", nil, func() CreateStorageUploadRequest {
			r := modelUpload()
			r.Version = "v1"
			return r
		}, nil},
		{"model variant without a version", nil, func() CreateStorageUploadRequest {
			r := modelUpload()
			r.Variant = "Q8_0"
			return r
		}, ErrStorageVariantRequiresVersion},
		{"model with an unsafe version", nil, func() CreateStorageUploadRequest {
			r := modelUpload()
			r.Version = "../v1"
			return r
		}, ErrStorageUploadInvalid},
		{"reserved variant", nil, func() CreateStorageUploadRequest {
			r := modelUpload()
			r.Version, r.Variant = "v1", "_"
			return r
		}, ErrStorageUploadInvalid},
		{"model with a platform", nil, func() CreateStorageUploadRequest {
			r := modelUpload()
			r.Platform = "linux-x86_64"
			return r
		}, ErrStorageUploadInvalid},
		{"unknown category", nil, func() CreateStorageUploadRequest {
			r := modelUpload()
			r.Category = "video"
			return r
		}, ErrStorageUploadInvalid},
		{"unsafe name", nil, func() CreateStorageUploadRequest {
			r := modelUpload()
			r.Name = "../x"
			return r
		}, ErrStorageUploadInvalid},
		{"duplicate rel path case-insensitively", nil, func() CreateStorageUploadRequest {
			return modelUpload(UploadFileRequest{RelPath: "A.gguf", Size: 1}, UploadFileRequest{RelPath: "a.gguf", Size: 1})
		}, ErrStorageUploadInvalid},
		{"file is also a directory", nil, func() CreateStorageUploadRequest {
			return modelUpload(UploadFileRequest{RelPath: "sub", Size: 1}, UploadFileRequest{RelPath: "SUB/a.gguf", Size: 1})
		}, ErrStorageUploadInvalid},
		{"reserved device name", nil, func() CreateStorageUploadRequest {
			return modelUpload(UploadFileRequest{RelPath: "con.gguf", Size: 1})
		}, ErrStorageUploadInvalid},
		{"no files", nil, func() CreateStorageUploadRequest {
			r := modelUpload()
			r.Files = nil
			return r
		}, ErrStorageUploadInvalid},
		{"65 files", nil, func() CreateStorageUploadRequest {
			var files []UploadFileRequest
			for i := 0; i < 65; i++ {
				files = append(files, UploadFileRequest{RelPath: "f" + strings.Repeat("x", i) + ".bin", Size: 1})
			}
			return modelUpload(files...)
		}, ErrStorageUploadInvalid},
		{"empty file", nil, func() CreateStorageUploadRequest {
			return modelUpload(UploadFileRequest{RelPath: "a.gguf", Size: 0})
		}, ErrStorageUploadInvalid},
		{"file over 1 TiB", nil, func() CreateStorageUploadRequest {
			return modelUpload(UploadFileRequest{RelPath: "a.gguf", Size: 1<<40 + 1})
		}, ErrStorageUploadInvalid},
		{"bad hash", nil, func() CreateStorageUploadRequest {
			return modelUpload(UploadFileRequest{RelPath: "a.gguf", Size: 1, ExpectedSHA256: strings.Repeat("A", 64)})
		}, ErrStorageUploadInvalid},
		{"unknown space: sample too old", func(f uploadFixture) {
			if err := f.e.routes.PruneTelemetrySamples(f.e.ctx, f.e.now.Add(time.Hour)); err != nil {
				f.e.t.Fatal(err)
			}
			f.disk(f.e.now.Add(-storageSpaceSampleMaxAge-time.Second), uint64(100*gib), storageDirModels)
		}, func() CreateStorageUploadRequest { return modelUpload() }, ErrStorageSpaceUnknown},
		{"unknown space: samples list the other kind only", func(f uploadFixture) {
			if err := f.e.routes.PruneTelemetrySamples(f.e.ctx, f.e.now.Add(time.Hour)); err != nil {
				f.e.t.Fatal(err)
			}
			f.disk(f.e.now, uint64(100*gib), storageDirBinaries)
		}, func() CreateStorageUploadRequest { return modelUpload() }, ErrStorageSpaceUnknown},
		{"insufficient space with margin", func(f uploadFixture) {
			f.disk(f.e.now, uint64(11*gib-1), storageDirModels)
		}, func() CreateStorageUploadRequest {
			return modelUpload(UploadFileRequest{RelPath: "a.gguf", Size: 10 * gib})
		}, ErrStorageSpaceInsufficient},
		{"exactly enough space with margin", func(f uploadFixture) {
			f.disk(f.e.now, uint64(11*gib), storageDirModels)
		}, func() CreateStorageUploadRequest {
			return modelUpload(UploadFileRequest{RelPath: "a.gguf", Size: 10 * gib})
		}, nil},
		{"name exists", func(f uploadFixture) {
			f.pkgNamed("spk_old", routing.StoragePackageReady, "qwen3")
		}, func() CreateStorageUploadRequest { return modelUpload() }, routing.ErrStoragePackageExists},
		{"name exists, ingesting", func(f uploadFixture) {
			f.pkgNamed("spk_old", routing.StoragePackageIngesting, "qwen3")
		}, func() CreateStorageUploadRequest { return modelUpload() }, routing.ErrStoragePackageExists},
		{"failed package is replaced", func(f uploadFixture) {
			f.pkgNamed("spk_old", routing.StoragePackageFailed, "qwen3")
		}, func() CreateStorageUploadRequest { return modelUpload() }, nil},
		{"LAN without TLS", func(f uploadFixture) {
			f.lan("192.168.1.5")
		}, func() CreateStorageUploadRequest { return modelUpload() }, ErrStorageNoSecurePath},
		{"LAN with TLS but no certificate", func(f uploadFixture) {
			f.lan("192.168.1.5")
			f.caps(StorageCaps{BinariesDir: true, ModelsDir: true, ListenPort: 7443, Listening: true, TLS: true})
		}, func() CreateStorageUploadRequest { return modelUpload() }, ErrStorageNoSecurePath},
		{"LAN with TLS and a certificate", func(f uploadFixture) {
			f.lan("192.168.1.5")
			f.caps(StorageCaps{BinariesDir: true, ModelsDir: true, ListenPort: 7443, Listening: true, TLS: true})
			f.cert("st.int.example.test")
		}, func() CreateStorageUploadRequest { return modelUpload() }, nil},
		{"no address at all", func(f uploadFixture) {
			f.lan("")
		}, func() CreateStorageUploadRequest { return modelUpload() }, ErrStorageNoSecurePath},
		{"mesh without TLS", func(f uploadFixture) {
			f.lan("192.168.1.5")
			f.mesh(true, "100.64.3.4")
		}, func() CreateStorageUploadRequest { return modelUpload() }, nil},
		{"loopback without TLS", nil, func() CreateStorageUploadRequest { return modelUpload() }, nil},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := newUploadFixture(t)
			if tc.setup != nil {
				tc.setup(f)
			}
			_, err := f.e.svc.CreateStorageUpload(f.e.ctx, f.owner, f.st.ID, tc.req())
			if tc.want == nil {
				if err != nil {
					t.Fatalf("CreateStorageUpload = %v, want accepted", err)
				}
				return
			}
			if !errors.Is(err, tc.want) {
				t.Fatalf("CreateStorageUpload = %v, want %v", err, tc.want)
			}
			jobs, _ := f.e.routes.ActiveStorageJobs(f.e.ctx)
			if len(jobs) != 0 {
				t.Fatalf("a refused upload left jobs: %+v", jobs)
			}
		})
	}
}

func (f uploadFixture) pkgNamed(id, state, name string) {
	f.e.t.Helper()
	if err := f.e.routes.CreateStoragePackage(f.e.ctx, routing.StoragePackage{
		ID: id, ServerID: f.st.ID, Kind: routing.StorageKindModel, Category: "chat", Name: name,
		Source: routing.StorageSourceUpload, State: state, CreatedAt: f.e.now, UpdatedAt: f.e.now,
	}); err != nil {
		f.e.t.Fatal(err)
	}
}

func TestCreateStorageUploadAuthorization(t *testing.T) {
	f := newUploadFixture(t)
	if _, err := f.e.svc.CreateStorageUpload(f.e.ctx, f.member, f.st.ID, modelUpload()); !errors.Is(err, ErrStorageManageForbidden) {
		t.Fatalf("viewer create = %v", err)
	}
	if _, err := f.e.svc.CreateStorageUpload(f.e.ctx, f.stranger, f.st.ID, modelUpload()); !errors.Is(err, ErrServerNotFound) {
		t.Fatalf("stranger create = %v", err)
	}
}

func TestCreateStorageUploadReplacesFailedPackage(t *testing.T) {
	f := newUploadFixture(t)
	f.pkgNamed("spk_old", routing.StoragePackageFailed, "qwen3")
	dto, err := f.e.svc.CreateStorageUpload(f.e.ctx, f.owner, f.st.ID, modelUpload())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.e.routes.StoragePackage(f.e.ctx, "spk_old"); !errors.Is(err, routing.ErrStoragePackageNotFound) {
		t.Fatalf("the failed package survived: %v", err)
	}
	if dto.PackageID == "spk_old" || f.state(dto.PackageID) != routing.StoragePackageIngesting {
		t.Fatalf("replacement = %+v", dto)
	}
}

func TestCreateStorageUploadPersistsAndPushes(t *testing.T) {
	f := newUploadFixture(t)
	dto, err := f.e.svc.CreateStorageUpload(f.e.ctx, f.owner, f.st.ID, binaryUpload())
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(dto.JobID, "sjb_") || len(dto.JobID) != 4+32 || !strings.HasPrefix(dto.PackageID, "spk_") || len(dto.PackageID) != 4+32 {
		t.Fatalf("ids = %q %q", dto.JobID, dto.PackageID)
	}
	if dto.ChunkBytes != StorageUploadChunkBytes || len(dto.Files) != 1 || dto.Files[0].RelPath != "b6100.zip" || dto.Files[0].Size != 1000 {
		t.Fatalf("dto = %+v", dto)
	}
	pkg, err := f.e.routes.StoragePackage(f.e.ctx, dto.PackageID)
	if err != nil {
		t.Fatal(err)
	}
	if pkg.State != routing.StoragePackageIngesting || pkg.Source != routing.StorageSourceUpload || pkg.Kind != routing.StorageKindBinary ||
		pkg.Name != "llama.cpp" || pkg.Version != "b6100" || pkg.ArchiveFormat != "zip" || pkg.SizeBytes != 1000 || pkg.CreatedBy != "usr_owner" {
		t.Fatalf("package = %+v", pkg)
	}
	job, err := f.e.routes.StorageJob(f.e.ctx, dto.JobID)
	if err != nil {
		t.Fatal(err)
	}
	if job.Kind != routing.StorageJobUpload || job.State != routing.StorageJobRunning || job.StartedAt == nil ||
		job.PackageID != dto.PackageID || job.SourceServerID != f.st.ID || job.BytesTotal != 1000 || job.InitiatedBy != "usr_owner" {
		t.Fatalf("job = %+v", job)
	}
	secret, err := f.e.svc.openSecret(job.SecretSealed)
	if err != nil || len(secret) != 64 || job.SecretSealed == secret {
		t.Fatalf("secret %q sealed as %q: %v", secret, job.SecretSealed, err)
	}
	raw, _ := json.Marshal(dto)
	if strings.Contains(string(raw), secret) {
		t.Fatalf("the DTO leaks the secret: %s", raw)
	}
	var snap StorageJobSnapshot
	if err := json.Unmarshal([]byte(job.PackageSnapshot), &snap); err != nil {
		t.Fatal(err)
	}
	if snap.ID != dto.PackageID || len(snap.Files) != 1 || snap.Files[0].SHA256 != strings.Repeat("b", 64) {
		t.Fatalf("snapshot = %+v", snap)
	}
	if !reflect.DeepEqual(f.changed, []string{f.st.ID}) {
		t.Fatalf("document pushes = %v", f.changed)
	}
	doc, err := f.e.svc.AgentTransferDocument(f.e.ctx, f.st.ID)
	if err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256([]byte(secret))
	if doc.Storage == nil || len(doc.Storage.Uploads) != 1 || doc.Storage.Uploads[0].SecretSHA256 != hex.EncodeToString(sum[:]) ||
		doc.Storage.Uploads[0].Package.Files[0].RelPath != "b6100.zip" || doc.Storage.Uploads[0].ExpectedSHA256["b6100.zip"] != strings.Repeat("b", 64) {
		t.Fatalf("document = %+v", doc.Storage)
	}
	// The new package has its job: a delete must see it busy, not orphaned.
	if _, err := f.e.svc.DeleteStoragePackage(f.e.ctx, f.owner, f.st.ID, dto.PackageID); !errors.Is(err, ErrStoragePackageBusy) {
		t.Fatalf("delete of a live upload's package = %v", err)
	}
}

func TestStorageUploadTargetMeshThenLAN(t *testing.T) {
	f := newUploadFixture(t)
	dto, err := f.e.svc.CreateStorageUpload(f.e.ctx, f.owner, f.st.ID, modelUpload())
	if err != nil {
		t.Fatal(err)
	}
	job, _ := f.e.routes.StorageJob(f.e.ctx, dto.JobID)
	secret, _ := f.e.svc.openSecret(job.SecretSealed)

	f.lan("192.168.1.5")
	f.mesh(true, "100.64.3.4")
	tgt, err := f.e.svc.StorageUploadTarget(f.e.ctx, f.owner, f.st.ID, dto.JobID)
	if err != nil {
		t.Fatal(err)
	}
	if tgt != (StorageListenerTarget{BaseURL: "http://100.64.3.4:7443", Secret: secret}) {
		t.Fatalf("mesh target = %+v", tgt)
	}

	// NetBird off: the LAN address, which needs TLS and the certificate name.
	f.mesh(false, "")
	if _, err := f.e.svc.StorageUploadTarget(f.e.ctx, f.owner, f.st.ID, dto.JobID); !errors.Is(err, ErrStorageNoSecurePath) {
		t.Fatalf("plaintext LAN target = %v", err)
	}
	f.caps(StorageCaps{BinariesDir: true, ModelsDir: true, ListenPort: 7443, Listening: true, TLS: true})
	f.cert("st.int.example.test")
	tgt, err = f.e.svc.StorageUploadTarget(f.e.ctx, f.owner, f.st.ID, dto.JobID)
	if err != nil {
		t.Fatal(err)
	}
	if tgt != (StorageListenerTarget{BaseURL: "https://192.168.1.5:7443", ServerName: "st.int.example.test", Secret: secret, TLS: true}) {
		t.Fatalf("LAN target = %+v", tgt)
	}

	// Mesh again, TLS kept: the mesh address, verified against the name.
	f.mesh(true, "100.64.3.4")
	if tgt, err = f.e.svc.StorageUploadTarget(f.e.ctx, f.owner, f.st.ID, dto.JobID); err != nil || tgt.BaseURL != "https://100.64.3.4:7443" || tgt.ServerName != "st.int.example.test" {
		t.Fatalf("mesh TLS target = %+v, %v", tgt, err)
	}

	if _, err := f.e.svc.StorageUploadTarget(f.e.ctx, f.member, f.st.ID, dto.JobID); !errors.Is(err, ErrStorageManageForbidden) {
		t.Fatalf("viewer target = %v", err)
	}
	if _, err := f.e.svc.StorageUploadTarget(f.e.ctx, f.owner, f.st.ID, "sjb_nope"); !errors.Is(err, ErrStorageUploadNotFound) {
		t.Fatalf("unknown job = %v", err)
	}
	if err := f.e.routes.CreateStorageJob(f.e.ctx, routing.StorageJob{ID: "sjb_del", Kind: routing.StorageJobStorageDelete, State: routing.StorageJobRunning, SourceServerID: f.st.ID, CreatedAt: f.e.now}); err != nil {
		t.Fatal(err)
	}
	if _, err := f.e.svc.StorageUploadTarget(f.e.ctx, f.owner, f.st.ID, "sjb_del"); !errors.Is(err, ErrStorageUploadNotFound) {
		t.Fatalf("a delete job = %v", err)
	}
	if _, err := f.e.svc.StorageUploadTarget(f.e.ctx, f.owner, f.both.ID, dto.JobID); !errors.Is(err, ErrStorageUploadNotFound) {
		t.Fatalf("a job of another server = %v", err)
	}

	f.caps(StorageCaps{BinariesDir: true, ModelsDir: true, ListenPort: 7443, Listening: false, TLS: true})
	if _, err := f.e.svc.StorageUploadTarget(f.e.ctx, f.owner, f.st.ID, dto.JobID); !errors.Is(err, ErrStorageAgentUnreachable) {
		t.Fatalf("not listening = %v", err)
	}
	if err := f.e.svc.CancelStorageJob(f.e.ctx, f.owner, dto.JobID); err != nil {
		t.Fatal(err)
	}
	if _, err := f.e.svc.StorageUploadTarget(f.e.ctx, f.owner, f.st.ID, dto.JobID); !errors.Is(err, routing.ErrStorageJobFinished) {
		t.Fatalf("finished job = %v", err)
	}
}

// A LAN address that merely lies in 100.64.0.0/10 (an ISP CGNAT or another
// overlay's address on a server without NetBird) is no mesh: a plaintext
// relay carrying the session secret is refused there. Only a NetBird-enabled
// server's mesh address may be reached without TLS.
func TestStorageUploadTargetCGNATLANIsNotMesh(t *testing.T) {
	f := newUploadFixture(t)
	dto, err := f.e.svc.CreateStorageUpload(f.e.ctx, f.owner, f.st.ID, modelUpload())
	if err != nil {
		t.Fatal(err)
	}
	f.mesh(false, "")
	f.lan("100.100.7.8")
	if _, err := f.e.svc.StorageUploadTarget(f.e.ctx, f.owner, f.st.ID, dto.JobID); !errors.Is(err, ErrStorageNoSecurePath) {
		t.Fatalf("plaintext CGNAT LAN target without NetBird = %v, want ErrStorageNoSecurePath", err)
	}
	f.mesh(true, "100.100.7.8")
	tgt, err := f.e.svc.StorageUploadTarget(f.e.ctx, f.owner, f.st.ID, dto.JobID)
	if err != nil || tgt.BaseURL != "http://100.100.7.8:7443" {
		t.Fatalf("NetBird mesh target = %+v, %v", tgt, err)
	}
}

func hexOf(c string) string { return strings.Repeat(c, 64) }

func TestRecordUploadOutcome(t *testing.T) {
	type tc struct {
		name      string
		req       CreateStorageUploadRequest
		report    func(job string) AgentTransferJobReport
		wantJob   string
		wantCode  string
		wantPkg   string
		wantFiles []routing.StoragePackageFile
	}
	two := modelUpload(UploadFileRequest{RelPath: "a.gguf", Size: 10, ExpectedSHA256: hexOf("a")}, UploadFileRequest{RelPath: "sub/b.gguf", Size: 20})
	done := func(files ...AgentFileSpecDTO) func(string) AgentTransferJobReport {
		return func(job string) AgentTransferJobReport {
			return AgentTransferJobReport{JobID: job, Phase: transferPhaseDone, Result: &AgentTransferJobResult{Files: files}}
		}
	}
	cases := []tc{
		{
			name: "done", req: two,
			report:  done(AgentFileSpecDTO{RelPath: "sub/b.gguf", Size: 20, SHA256: hexOf("b")}, AgentFileSpecDTO{RelPath: "a.gguf", Size: 10, SHA256: hexOf("a")}),
			wantJob: routing.StorageJobDone, wantPkg: routing.StoragePackageReady,
			wantFiles: []routing.StoragePackageFile{{RelPath: "a.gguf", Size: 10, SHA256: hexOf("a")}, {RelPath: "sub/b.gguf", Size: 20, SHA256: hexOf("b")}},
		},
		{
			name: "failed", req: two,
			report: func(job string) AgentTransferJobReport {
				return AgentTransferJobReport{JobID: job, Phase: transferPhaseFailed, ErrorCode: "upload.hash_mismatch", ErrorMessage: "no"}
			},
			wantJob: routing.StorageJobFailed, wantCode: "upload.hash_mismatch", wantPkg: routing.StoragePackageFailed,
		},
		{
			name: "done without a result", req: two,
			report: func(job string) AgentTransferJobReport {
				return AgentTransferJobReport{JobID: job, Phase: transferPhaseDone}
			},
			wantJob: routing.StorageJobFailed, wantCode: StorageErrUploadResultMismatch, wantPkg: routing.StoragePackageDeleting,
		},
		{
			name: "a file missing", req: two,
			report:  done(AgentFileSpecDTO{RelPath: "a.gguf", Size: 10, SHA256: hexOf("a")}),
			wantJob: routing.StorageJobFailed, wantCode: StorageErrUploadResultMismatch, wantPkg: routing.StoragePackageDeleting,
		},
		{
			name: "a file renamed", req: two,
			report:  done(AgentFileSpecDTO{RelPath: "a.gguf", Size: 10, SHA256: hexOf("a")}, AgentFileSpecDTO{RelPath: "sub/B.gguf", Size: 20, SHA256: hexOf("b")}),
			wantJob: routing.StorageJobFailed, wantCode: StorageErrUploadResultMismatch, wantPkg: routing.StoragePackageDeleting,
		},
		{
			name: "a file twice", req: two,
			report:  done(AgentFileSpecDTO{RelPath: "a.gguf", Size: 10, SHA256: hexOf("a")}, AgentFileSpecDTO{RelPath: "a.gguf", Size: 10, SHA256: hexOf("a")}),
			wantJob: routing.StorageJobFailed, wantCode: StorageErrUploadResultMismatch, wantPkg: routing.StoragePackageDeleting,
		},
		{
			name: "a size changed", req: two,
			report:  done(AgentFileSpecDTO{RelPath: "a.gguf", Size: 10, SHA256: hexOf("a")}, AgentFileSpecDTO{RelPath: "sub/b.gguf", Size: 21, SHA256: hexOf("b")}),
			wantJob: routing.StorageJobFailed, wantCode: StorageErrUploadResultMismatch, wantPkg: routing.StoragePackageDeleting,
		},
		{
			name: "an invalid hash", req: two,
			report:  done(AgentFileSpecDTO{RelPath: "a.gguf", Size: 10, SHA256: hexOf("a")}, AgentFileSpecDTO{RelPath: "sub/b.gguf", Size: 20, SHA256: hexOf("B")}),
			wantJob: routing.StorageJobFailed, wantCode: StorageErrUploadResultMismatch, wantPkg: routing.StoragePackageDeleting,
		},
		{
			name: "not the expected hash", req: two,
			report:  done(AgentFileSpecDTO{RelPath: "a.gguf", Size: 10, SHA256: hexOf("c")}, AgentFileSpecDTO{RelPath: "sub/b.gguf", Size: 20, SHA256: hexOf("b")}),
			wantJob: routing.StorageJobFailed, wantCode: StorageErrUploadResultMismatch, wantPkg: routing.StoragePackageDeleting,
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			f := newUploadFixture(t)
			dto, err := f.e.svc.CreateStorageUpload(f.e.ctx, f.owner, f.st.ID, c.req)
			if err != nil {
				t.Fatal(err)
			}
			f.changed = nil
			if _, err := f.e.svc.RecordTransferReport(f.e.ctx, f.st.ID, AgentTransferReport{Jobs: []AgentTransferJobReport{c.report(dto.JobID)}}); err != nil {
				t.Fatal(err)
			}
			job, _ := f.e.routes.StorageJob(f.e.ctx, dto.JobID)
			if job.State != c.wantJob || job.ErrorCode != c.wantCode || job.SecretSealed != "" {
				t.Fatalf("job = %+v", job)
			}
			pkg, _ := f.e.routes.StoragePackage(f.e.ctx, dto.PackageID)
			wantErr := c.wantCode
			if pkg.State != c.wantPkg || pkg.Error != wantErr {
				t.Fatalf("package = %+v", pkg)
			}
			if c.wantFiles != nil && !reflect.DeepEqual(pkg.Files, c.wantFiles) {
				t.Fatalf("files = %+v, want %+v", pkg.Files, c.wantFiles)
			}
			if c.wantPkg == routing.StoragePackageDeleting {
				// A rejected done result sends the installed files to
				// the agent for removal.
				del := activeDeleteJob(t, f.e, dto.PackageID)
				if snap, ok := parseStorageSnapshot(del); !ok || snap.PreviousState != routing.StoragePackageFailed || del.SourceServerID != f.st.ID {
					t.Fatalf("delete job = %+v", del)
				}
			}
			if !reflect.DeepEqual(f.changed, []string{f.st.ID}) {
				t.Fatalf("document pushes = %v", f.changed)
			}
		})
	}

	t.Run("binary keeps the reported entries", func(t *testing.T) {
		f := newUploadFixture(t)
		dto, err := f.e.svc.CreateStorageUpload(f.e.ctx, f.owner, f.st.ID, binaryUpload())
		if err != nil {
			t.Fatal(err)
		}
		entries := json.RawMessage(`[{"path":"bin/llama-server","size":5},{"path":"lib","dir":true}]`)
		rep := AgentTransferJobReport{JobID: dto.JobID, Phase: transferPhaseDone, Result: &AgentTransferJobResult{
			Files: []AgentFileSpecDTO{{RelPath: "b6100.zip", Size: 1000, SHA256: hexOf("b")}}, Entries: entries, UnpackedBytes: 5,
		}}
		if _, err := f.e.svc.RecordTransferReport(f.e.ctx, f.st.ID, AgentTransferReport{Jobs: []AgentTransferJobReport{rep}}); err != nil {
			t.Fatal(err)
		}
		pkg, _ := f.e.routes.StoragePackage(f.e.ctx, dto.PackageID)
		if pkg.State != routing.StoragePackageReady || pkg.EntriesJSON != string(entries) || pkg.UnpackedBytes != 5 || pkg.SizeBytes != 1000 {
			t.Fatalf("package = %+v", pkg)
		}
	})

	t.Run("binary stores the reported descriptor", func(t *testing.T) {
		f := newUploadFixture(t)
		dto, err := f.e.svc.CreateStorageUpload(f.e.ctx, f.owner, f.st.ID, binaryUpload())
		if err != nil {
			t.Fatal(err)
		}
		desc := json.RawMessage(`{"platform":"linux-x86_64","install_script":"install.sh","entrypoints":["bin/run"],"network":true}`)
		rep := AgentTransferJobReport{JobID: dto.JobID, Phase: transferPhaseDone, Result: &AgentTransferJobResult{
			Files: []AgentFileSpecDTO{{RelPath: "b6100.zip", Size: 1000, SHA256: hexOf("b")}}, Entries: json.RawMessage(`[]`), Descriptor: desc,
		}}
		if _, err := f.e.svc.RecordTransferReport(f.e.ctx, f.st.ID, AgentTransferReport{Jobs: []AgentTransferJobReport{rep}}); err != nil {
			t.Fatal(err)
		}
		pkg, _ := f.e.routes.StoragePackage(f.e.ctx, dto.PackageID)
		if pkg.State != routing.StoragePackageReady || pkg.Platform != "linux-x86_64" || pkg.DescriptorJSON != string(desc) {
			t.Fatalf("package = %+v", pkg)
		}
		got := storagePackageDTO(pkg)
		if got.Platform != "linux-x86_64" || !got.InstallScript || !got.Network || !reflect.DeepEqual(got.Entrypoints, []string{"bin/run"}) {
			t.Fatalf("dto = %+v", got)
		}
	})

	t.Run("a null descriptor is no descriptor", func(t *testing.T) {
		f := newUploadFixture(t)
		dto, err := f.e.svc.CreateStorageUpload(f.e.ctx, f.owner, f.st.ID, binaryUpload())
		if err != nil {
			t.Fatal(err)
		}
		rep := AgentTransferJobReport{JobID: dto.JobID, Phase: transferPhaseDone, Result: &AgentTransferJobResult{
			Files: []AgentFileSpecDTO{{RelPath: "b6100.zip", Size: 1000, SHA256: hexOf("b")}}, Entries: json.RawMessage(`[]`), Descriptor: json.RawMessage(`null`),
		}}
		if _, err := f.e.svc.RecordTransferReport(f.e.ctx, f.st.ID, AgentTransferReport{Jobs: []AgentTransferJobReport{rep}}); err != nil {
			t.Fatal(err)
		}
		pkg, _ := f.e.routes.StoragePackage(f.e.ctx, dto.PackageID)
		if pkg.State != routing.StoragePackageReady || pkg.Platform != "" || pkg.DescriptorJSON != "" {
			t.Fatalf("package = %+v", pkg)
		}
	})

	t.Run("a descriptor the gateway cannot validate fails the ingest closed", func(t *testing.T) {
		for name, desc := range map[string]string{
			"unknown field":    `{"platform":"linux-x86_64","bogus":1}`,
			"invalid platform": `{"platform":"beos"}`,
			"not an object":    `"x"`,
			"bad entry point":  `{"platform":"linux-x86_64","entrypoints":["../x"]}`,
			"reserved name":    `{"platform":"windows-x86_64","entrypoints":["bin/COM1.exe"]}`,
		} {
			t.Run(name, func(t *testing.T) {
				f := newUploadFixture(t)
				dto, err := f.e.svc.CreateStorageUpload(f.e.ctx, f.owner, f.st.ID, binaryUpload())
				if err != nil {
					t.Fatal(err)
				}
				rep := AgentTransferJobReport{JobID: dto.JobID, Phase: transferPhaseDone, Result: &AgentTransferJobResult{
					Files: []AgentFileSpecDTO{{RelPath: "b6100.zip", Size: 1000, SHA256: hexOf("b")}}, Entries: json.RawMessage(`[]`), Descriptor: json.RawMessage(desc),
				}}
				if _, err := f.e.svc.RecordTransferReport(f.e.ctx, f.st.ID, AgentTransferReport{Jobs: []AgentTransferJobReport{rep}}); err != nil {
					t.Fatal(err)
				}
				job, _ := f.e.routes.StorageJob(f.e.ctx, dto.JobID)
				if job.State != routing.StorageJobFailed || job.ErrorCode != StorageErrDescriptorInvalid {
					t.Fatalf("job = %+v", job)
				}
				pkg, _ := f.e.routes.StoragePackage(f.e.ctx, dto.PackageID)
				if pkg.State != routing.StoragePackageDeleting || pkg.Error != StorageErrDescriptorInvalid || pkg.DescriptorJSON != "" {
					t.Fatalf("package = %+v, want it removed as descriptor_invalid, never stored as legacy", pkg)
				}
			})
		}
	})

	t.Run("a cancel that won the race leaves the package to the late-done path", func(t *testing.T) {
		f := newUploadFixture(t)
		dto, err := f.e.svc.CreateStorageUpload(f.e.ctx, f.owner, f.st.ID, modelUpload())
		if err != nil {
			t.Fatal(err)
		}
		job, _ := f.e.routes.StorageJob(f.e.ctx, dto.JobID)
		if err := f.e.svc.CancelStorageJob(f.e.ctx, f.owner, dto.JobID); err != nil {
			t.Fatal(err)
		}
		out := storageOutcome{State: routing.StorageJobDone, Result: &AgentTransferJobResult{Files: []AgentFileSpecDTO{{RelPath: "a.gguf", Size: 10, SHA256: hexOf("a")}}}}
		if err := f.e.svc.recordUploadOutcome(f.e.ctx, job, out); err != nil {
			t.Fatal(err)
		}
		// The package is not made ready (the cancel won), but the installed
		// files go back to the agent (TestLateDoneRacingCancelOrSweep).
		pkg, _ := f.e.routes.StoragePackage(f.e.ctx, dto.PackageID)
		if pkg.State != routing.StoragePackageDeleting || pkg.Error != StorageErrJobCancelledInstalled {
			t.Fatalf("package after a raced outcome = %+v", pkg)
		}
		if j, _ := f.e.routes.StorageJob(f.e.ctx, dto.JobID); j.State != routing.StorageJobCancelled {
			t.Fatalf("raced job = %+v", j)
		}
	})
}

func TestUploadIdleExpiryUsesLastChunk(t *testing.T) {
	f := newUploadFixture(t)
	f.e.svc.storage.processStart = f.e.now
	dto, err := f.e.svc.CreateStorageUpload(f.e.ctx, f.owner, f.st.ID, modelUpload())
	if err != nil {
		t.Fatal(err)
	}
	chunkAt := f.e.now.Add(20 * time.Hour)
	f.e.svc.NoteUploadChunk(dto.JobID, chunkAt)

	// 25 h after the start but only 5 h after the last chunk: still running.
	f.e.svc.SweepStorageJobs(f.e.ctx, f.e.now.Add(25*time.Hour), nil)
	if job, _ := f.e.routes.StorageJob(f.e.ctx, dto.JobID); job.State != routing.StorageJobRunning {
		t.Fatalf("job swept despite a recent chunk: %+v", job)
	}
	f.e.svc.SweepStorageJobs(f.e.ctx, chunkAt.Add(StorageUploadIdleTimeout), nil)
	job, _ := f.e.routes.StorageJob(f.e.ctx, dto.JobID)
	if job.State != routing.StorageJobFailed || job.ErrorCode != StorageErrUploadExpired {
		t.Fatalf("idle job = %+v", job)
	}
	if pkg, _ := f.e.routes.StoragePackage(f.e.ctx, dto.PackageID); pkg.State != routing.StoragePackageFailed || pkg.Error != StorageErrUploadExpired {
		t.Fatalf("package of an expired upload = %+v", pkg)
	}
}

func TestAccessPolicyIncludesStoragePort(t *testing.T) {
	now := time.Date(2026, 12, 8, 12, 0, 0, 0, time.UTC)
	svc, routeStore := newNetbirdServerTestService(t, now)
	fake := newFakeNetbird(t)
	fake.seedGroup("gw-portal", "op-gw-portal")
	enableNetbirdPolicies(t, svc, fake.srv.URL, "all", false, false)

	if err := routeStore.CreateAIServer(context.Background(), routing.AIServer{
		ID: "srvS", Name: "Storage", Status: routing.ServerStatusActive, Roles: []string{routing.ServerRoleStorage},
		NetbirdEnabled: true, NetbirdGroupID: "track-S", CreatedAt: now, UpdatedAt: now,
	}); err != nil {
		t.Fatal(err)
	}
	caps := `{"binaries_dir":true,"models_dir":false,"listen_port":7443,"listening":true}`
	if err := routeStore.UpsertTransferCapabilities(context.Background(), "srvS", &caps, nil, nil, nil, now); err != nil {
		t.Fatal(err)
	}

	// Declared without storage_role: the role is not effective, no port, no policy.
	svc.agentFeatures = fakeAgentFeatures{"srvS": {}}
	svc.reconcileServerPolicy(context.Background(), "srvS")
	if fake.policyCreateCount() != 0 {
		t.Fatalf("policy created for a server without an effective storage role")
	}

	svc.agentFeatures = fakeAgentFeatures{"srvS": {AgentFeatureStorageRole}}
	seedApp(t, routeStore, "app-9090", "srvS", 9090, routing.ServerStatusActive, now)
	svc.reconcileServerPolicy(context.Background(), "srvS")
	if fake.policyCreateCount() != 1 {
		t.Fatalf("policy creates = %d, want 1", fake.policyCreateCount())
	}
	if ports := policyRuleField(t, fake.lastCreatedPolicy(), "ports"); !reflect.DeepEqual(ports, []string{"7443", "9090"}) {
		t.Fatalf("policy ports = %v, want [7443 9090]", ports)
	}
	if got := activePortStrings(nil, 7443, 7443, 0, 70000); !reflect.DeepEqual(got, []string{"7443"}) {
		t.Fatalf("activePortStrings extras = %v", got)
	}
}

func TestAccessPolicyKeptOnCapabilitiesReadError(t *testing.T) {
	now := time.Date(2026, 12, 8, 12, 0, 0, 0, time.UTC)
	svc, routeStore := newNetbirdServerTestService(t, now)
	srv := routing.AIServer{ID: "srvS", Roles: []string{routing.ServerRoleStorage}}
	svc.routes = &errCapsStore{routeStore}
	if _, ok := svc.activeAppPorts(context.Background(), srv); ok {
		t.Fatal("a failed capabilities read must keep the policy (ok=false)")
	}
}

type errCapsStore struct {
	*routing.MemoryStore
}

func (e *errCapsStore) TransferCapabilities(context.Context, string) (routing.TransferCapabilities, bool, error) {
	return routing.TransferCapabilities{}, false, errors.New("boom")
}

func TestAccessPolicyKeepsStoragePortWhileDeclarationUnknown(t *testing.T) {
	now := time.Date(2026, 12, 8, 12, 0, 0, 0, time.UTC)
	svc, routeStore := newNetbirdServerTestService(t, now)
	srv := routing.AIServer{ID: "srvS", Name: "Storage", Status: routing.ServerStatusActive, Roles: []string{routing.ServerRoleStorage}, CreatedAt: now, UpdatedAt: now}
	if err := routeStore.CreateAIServer(context.Background(), srv); err != nil {
		t.Fatal(err)
	}
	caps := `{"binaries_dir":true,"listen_port":7443,"listening":true}`
	if err := routeStore.UpsertTransferCapabilities(context.Background(), "srvS", &caps, nil, nil, nil, now); err != nil {
		t.Fatal(err)
	}
	// A gateway restart: no declaration known yet. The stored port stays open,
	// so an app-less storage server keeps its policy.
	svc.agentFeatures = fakeAgentFeatures{}
	if ports, ok := svc.activeAppPorts(context.Background(), srv); !ok || !reflect.DeepEqual(ports, []string{"7443"}) {
		t.Fatalf("ports while the declaration is unknown = %v, %v", ports, ok)
	}
	// A nil reader counts every agent as known without any feature
	// (AgentFeatureReader): storage_role is not declared, the port closes.
	svc.agentFeatures = nil
	if ports, ok := svc.activeAppPorts(context.Background(), srv); !ok || len(ports) != 0 {
		t.Fatalf("ports without a feature registry = %v, %v", ports, ok)
	}
	// Known without storage_role: closed.
	svc.agentFeatures = fakeAgentFeatures{"srvS": {"runtime_manager"}}
	if ports, ok := svc.activeAppPorts(context.Background(), srv); !ok || len(ports) != 0 {
		t.Fatalf("ports of an agent without storage_role = %v, %v", ports, ok)
	}
}

func TestCapabilitiesChangeReconcilesAccessPolicy(t *testing.T) {
	now := time.Date(2026, 12, 8, 12, 0, 0, 0, time.UTC)
	svc, routeStore := newNetbirdServerTestService(t, now)
	fake := newFakeNetbird(t)
	fake.seedGroup("gw-portal", "op-gw-portal")
	enableNetbirdPolicies(t, svc, fake.srv.URL, "all", false, false)
	if err := routeStore.CreateAIServer(context.Background(), routing.AIServer{
		ID: "srvS", Name: "Storage", Status: routing.ServerStatusActive, Roles: []string{routing.ServerRoleStorage},
		NetbirdEnabled: true, NetbirdGroupID: "track-S", CreatedAt: now, UpdatedAt: now,
	}); err != nil {
		t.Fatal(err)
	}
	svc.agentFeatures = fakeAgentFeatures{"srvS": {AgentFeatureStorageRole}}
	record := func(caps string) {
		t.Helper()
		if err := svc.RecordTransferCapabilities(context.Background(), "srvS", &caps, nil, nil, nil); err != nil {
			t.Fatal(err)
		}
		svc.waitPolicySideEffects()
	}
	record(`{"models_dir":true,"listen_port":7443,"listening":true}`)
	if fake.policyCreateCount() != 1 {
		t.Fatalf("policy creates after the first report = %d, want 1", fake.policyCreateCount())
	}
	if ports := policyRuleField(t, fake.lastCreatedPolicy(), "ports"); !reflect.DeepEqual(ports, []string{"7443"}) {
		t.Fatalf("policy ports = %v", ports)
	}
	// Another report with the same port (here: listening flips) reconciles nothing.
	record(`{"models_dir":true,"listen_port":7443,"listening":false}`)
	if fake.policyCreateCount() != 1 || fake.policyUpdateCount() != 0 {
		t.Fatalf("an unchanged port reconciled: creates=%d updates=%d", fake.policyCreateCount(), fake.policyUpdateCount())
	}
	// A new port does.
	record(`{"models_dir":true,"listen_port":7444,"listening":true}`)
	if fake.policyUpdateCount()+fake.policyCreateCount() < 2 {
		t.Fatalf("a changed port was not reconciled: creates=%d updates=%d", fake.policyCreateCount(), fake.policyUpdateCount())
	}
}

// cancelAfterJobStore cancels the request context once the upload job is
// written and, like a database driver, refuses later writes on a cancelled
// context.
type cancelAfterJobStore struct {
	*routing.MemoryStore
	cancel context.CancelFunc
}

func (c *cancelAfterJobStore) CreateStorageJob(ctx context.Context, job routing.StorageJob) error {
	err := c.MemoryStore.CreateStorageJob(ctx, job)
	c.cancel()
	return err
}

func (c *cancelAfterJobStore) CreateStoragePackage(ctx context.Context, pkg routing.StoragePackage) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	return c.MemoryStore.CreateStoragePackage(ctx, pkg)
}

func TestCreateStorageUploadSurvivesCancelledRequest(t *testing.T) {
	f := newUploadFixture(t)
	ctx, cancel := context.WithCancel(f.e.ctx)
	defer cancel()
	f.e.svc.routes = &cancelAfterJobStore{MemoryStore: f.e.routes, cancel: cancel}
	dto, err := f.e.svc.CreateStorageUpload(ctx, f.owner, f.st.ID, modelUpload())
	if err != nil {
		t.Fatal(err)
	}
	if got := f.state(dto.PackageID); got != routing.StoragePackageIngesting {
		t.Fatalf("package after a cancelled request = %s", got)
	}
}

// activeDeleteJob is the one queued or running storage_delete job of the
// package.
func activeDeleteJob(t *testing.T, e *groupTestEnv, packageID string) routing.StorageJob {
	t.Helper()
	jobs, err := e.routes.ActiveStorageJobs(e.ctx)
	if err != nil {
		t.Fatal(err)
	}
	var found []routing.StorageJob
	for _, j := range jobs {
		if j.PackageID == packageID && j.Kind == routing.StorageJobStorageDelete {
			found = append(found, j)
		}
	}
	if len(found) != 1 {
		t.Fatalf("active delete jobs of %s = %+v", packageID, found)
	}
	return found[0]
}

// TestRejectedUploadIsRemovedFromDisk covers a rejected result: a done upload whose result
// the gateway rejects has files on disk, so its package is sent to the agent
// for removal instead of being left failed; only the delete frees the name.
func TestRejectedUploadIsRemovedFromDisk(t *testing.T) {
	f := newUploadFixture(t)
	svc, ctx := f.e.svc, f.e.ctx
	req := modelUpload(UploadFileRequest{RelPath: "a.gguf", Size: 10})
	dto, err := svc.CreateStorageUpload(ctx, f.owner, f.st.ID, req)
	if err != nil {
		t.Fatal(err)
	}
	wrong := AgentTransferJobReport{JobID: dto.JobID, Phase: transferPhaseDone, Result: &AgentTransferJobResult{
		Files: []AgentFileSpecDTO{{RelPath: "a.gguf", Size: 11, SHA256: hexOf("a")}},
	}}
	if _, err := svc.RecordTransferReport(ctx, f.st.ID, AgentTransferReport{Jobs: []AgentTransferJobReport{wrong}}); err != nil {
		t.Fatal(err)
	}
	if job, _ := f.e.routes.StorageJob(ctx, dto.JobID); job.State != routing.StorageJobFailed || job.ErrorCode != StorageErrUploadResultMismatch {
		t.Fatalf("upload job = %+v", job)
	}
	pkg, _ := f.e.routes.StoragePackage(ctx, dto.PackageID)
	if pkg.State != routing.StoragePackageDeleting || pkg.Error != StorageErrUploadResultMismatch {
		t.Fatalf("package = %+v", pkg)
	}
	del := activeDeleteJob(t, f.e, dto.PackageID)
	doc, err := svc.AgentTransferDocument(ctx, f.st.ID)
	if err != nil || len(doc.Storage.Deletes) != 1 || doc.Storage.Deletes[0] != (AgentPackageDeleteDTO{JobID: del.ID, PackageID: dto.PackageID}) {
		t.Fatalf("document = %+v, %v", doc.Storage, err)
	}
	if len(doc.Storage.Uploads) != 0 {
		t.Fatalf("the rejected upload is still served: %+v", doc.Storage.Uploads)
	}

	// The agent repeats its report: nothing changes, no second delete.
	if _, err := svc.RecordTransferReport(ctx, f.st.ID, AgentTransferReport{Jobs: []AgentTransferJobReport{wrong}}); err != nil {
		t.Fatal(err)
	}
	if got := activeDeleteJob(t, f.e, dto.PackageID); got.ID != del.ID {
		t.Fatalf("a repeated report created delete %s", got.ID)
	}

	// While the delete runs, neither the name nor the package can be reused
	// or removed behind the agent's back.
	if _, err := svc.CreateStorageUpload(ctx, f.owner, f.st.ID, req); !errors.Is(err, ErrStoragePackageBusy) {
		t.Fatalf("replacing a package being deleted = %v", err)
	}
	if _, err := svc.DeleteStoragePackage(ctx, f.owner, f.st.ID, dto.PackageID); !errors.Is(err, ErrStoragePackageBusy) {
		t.Fatalf("deleting a package being deleted = %v", err)
	}

	// The delete is done: the row goes and the name is free again.
	if _, err := svc.RecordTransferReport(ctx, f.st.ID, AgentTransferReport{Jobs: []AgentTransferJobReport{{JobID: del.ID, Phase: transferPhaseDone}}}); err != nil {
		t.Fatal(err)
	}
	if _, err := f.e.routes.StoragePackage(ctx, dto.PackageID); !errors.Is(err, routing.ErrStoragePackageNotFound) {
		t.Fatalf("row after the delete: %v", err)
	}
	again, err := svc.CreateStorageUpload(ctx, f.owner, f.st.ID, req)
	if err != nil || again.PackageID == dto.PackageID {
		t.Fatalf("upload after the delete = %+v, %v", again, err)
	}
}

// TestRejectedUploadDeleteFailureRestoresFailed: when the agent cannot remove
// a rejected upload, the package returns to failed with its error, and its
// files may still be on disk, so neither the immediate failed-package delete
// nor a replacing upload applies; a delete goes through the agent again.
func TestRejectedUploadDeleteFailureRestoresFailed(t *testing.T) {
	f := newUploadFixture(t)
	svc, ctx := f.e.svc, f.e.ctx
	req := modelUpload(UploadFileRequest{RelPath: "a.gguf", Size: 10})
	dto, err := svc.CreateStorageUpload(ctx, f.owner, f.st.ID, req)
	if err != nil {
		t.Fatal(err)
	}
	job, _ := f.e.routes.StorageJob(ctx, dto.JobID)
	if err := svc.recordUploadOutcome(ctx, job, storageOutcome{State: routing.StorageJobDone}); err != nil {
		t.Fatal(err)
	}
	del := activeDeleteJob(t, f.e, dto.PackageID)
	if err := svc.recordStorageDeleteOutcome(ctx, del, storageOutcome{State: routing.StorageJobFailed, ErrorCode: "x"}); err != nil {
		t.Fatal(err)
	}
	pkg, _ := f.e.routes.StoragePackage(ctx, dto.PackageID)
	if pkg.State != routing.StoragePackageFailed || pkg.Error != StorageErrUploadResultMismatch {
		t.Fatalf("package after a failed delete = %+v", pkg)
	}
	if _, err := svc.CreateStorageUpload(ctx, f.owner, f.st.ID, req); !errors.Is(err, routing.ErrStoragePackageExists) {
		t.Fatalf("replacing a rejected upload with files on disk = %v", err)
	}
	again, err := svc.DeleteStoragePackage(ctx, f.owner, f.st.ID, dto.PackageID)
	if err != nil || again.State != routing.StorageJobRunning || f.state(dto.PackageID) != routing.StoragePackageDeleting {
		t.Fatalf("delete of a rejected upload = %+v, %v (state %s)", again, err, f.state(dto.PackageID))
	}
	j2, _ := f.e.routes.StorageJob(ctx, again.ID)
	if snap, ok := parseStorageSnapshot(j2); !ok || snap.PreviousState != routing.StoragePackageFailed {
		t.Fatalf("snapshot = %+v", snap)
	}
	if err := svc.recordStorageDeleteOutcome(ctx, j2, storageOutcome{State: routing.StorageJobDone}); err != nil {
		t.Fatal(err)
	}
	if _, err := svc.CreateStorageUpload(ctx, f.owner, f.st.ID, req); err != nil {
		t.Fatalf("upload after the delete = %v", err)
	}
}

func TestUploadModelWithVersionAndVariant(t *testing.T) {
	f := newUploadFixture(t)
	req := modelUpload()
	req.Name, req.Version, req.Variant = "qwen", "v2", "Q8_0"
	dto, err := f.e.svc.CreateStorageUpload(f.e.ctx, f.owner, f.st.ID, req)
	if err != nil {
		t.Fatal(err)
	}
	pkg, err := f.e.routes.StoragePackage(f.e.ctx, dto.PackageID)
	if err != nil {
		t.Fatal(err)
	}
	got := storagePackageDTO(pkg)
	if got.Name != "qwen" || got.Version != "v2" || got.Variant != "Q8_0" || got.Platform != "" {
		t.Fatalf("dto = %+v", got)
	}
}

func TestUploadModelVariantRequiresVersion(t *testing.T) {
	f := newUploadFixture(t)
	req := modelUpload()
	req.Variant = "Q8_0"
	if _, err := f.e.svc.CreateStorageUpload(f.e.ctx, f.owner, f.st.ID, req); !errors.Is(err, ErrStorageVariantRequiresVersion) {
		t.Fatalf("err = %v", err)
	}
}

func TestUploadBinaryVariantAndPlatform(t *testing.T) {
	f := newUploadFixture(t)
	req := binaryUpload()
	req.Version, req.Variant, req.Platform = "b13335", "cuda-12.4", "windows-x86_64"
	dto, err := f.e.svc.CreateStorageUpload(f.e.ctx, f.owner, f.st.ID, req)
	if err != nil {
		t.Fatal(err)
	}
	pkg, err := f.e.routes.StoragePackage(f.e.ctx, dto.PackageID)
	if err != nil {
		t.Fatal(err)
	}
	got := storagePackageDTO(pkg)
	if got.Version != "b13335" || got.Variant != "cuda-12.4" || got.Platform != "windows-x86_64" {
		t.Fatalf("dto = %+v", got)
	}
}

func TestUploadBinaryInvalidPlatform(t *testing.T) {
	f := newUploadFixture(t)
	req := binaryUpload()
	req.Platform = "windows-x64"
	if _, err := f.e.svc.CreateStorageUpload(f.e.ctx, f.owner, f.st.ID, req); !errors.Is(err, ErrStorageInvalidPlatform) {
		t.Fatalf("err = %v", err)
	}
}

func (f uploadFixture) binaryPkg(id, state, variant, platform string) routing.StoragePackage {
	f.e.t.Helper()
	p := routing.StoragePackage{
		ID: id, ServerID: f.st.ID, Kind: routing.StorageKindBinary, Name: "llama", Version: "b1", Variant: variant, Platform: platform,
		ArchiveFormat: routing.StorageArchiveZip, Source: routing.StorageSourceUpload, State: state, CreatedAt: f.e.now, UpdatedAt: f.e.now,
	}
	if err := f.e.routes.CreateStoragePackage(f.e.ctx, p); err != nil {
		f.e.t.Fatal(err)
	}
	return p
}

func TestReplaceableFailedPackageMatchesFullKey(t *testing.T) {
	f := newUploadFixture(t)
	failed := f.binaryPkg("spk_vulkan", routing.StoragePackageFailed, "vulkan", "")
	pkgs, err := f.e.routes.StoragePackagesByServer(f.e.ctx, f.st.ID)
	if err != nil {
		t.Fatal(err)
	}
	other := routing.StoragePackage{Kind: failed.Kind, Name: failed.Name, Version: failed.Version, Variant: "cuda-12.4"}
	if id, err := f.e.svc.replaceableFailedPackage(f.e.ctx, pkgs, other); err != nil || id != "" {
		t.Fatalf("other variant: id %q err %v, want neither replaced nor blocked", id, err)
	}
	otherPlatform := failed
	otherPlatform.Platform = "linux-x86_64"
	if id, err := f.e.svc.replaceableFailedPackage(f.e.ctx, pkgs, otherPlatform); err != nil || id != "" {
		t.Fatalf("other platform: id %q err %v, want neither replaced nor blocked", id, err)
	}
	if id, err := f.e.svc.replaceableFailedPackage(f.e.ctx, pkgs, failed); err != nil || id != "spk_vulkan" {
		t.Fatalf("same key: id %q err %v, want the failed package replaced", id, err)
	}
	ready := f.binaryPkg("spk_cuda", routing.StoragePackageReady, "cuda-12.4", "")
	pkgs, _ = f.e.routes.StoragePackagesByServer(f.e.ctx, f.st.ID)
	if _, err := f.e.svc.replaceableFailedPackage(f.e.ctx, pkgs, ready); !errors.Is(err, routing.ErrStoragePackageExists) {
		t.Fatalf("ready same key: %v", err)
	}
}

func TestReportedPlatformCollisionFailsIngestClosed(t *testing.T) {
	f := newUploadFixture(t)
	f.binaryPkg("spk_taken", routing.StoragePackageReady, "", "linux-x86_64")
	req := binaryUpload()
	req.Name, req.Version = "llama", "b1"
	dto, err := f.e.svc.CreateStorageUpload(f.e.ctx, f.owner, f.st.ID, req)
	if err != nil {
		t.Fatal(err)
	}
	desc := json.RawMessage(`{"platform":"linux-x86_64"}`)
	rep := AgentTransferJobReport{JobID: dto.JobID, Phase: transferPhaseDone, Result: &AgentTransferJobResult{
		Files: []AgentFileSpecDTO{{RelPath: "b1.zip", Size: 1000, SHA256: hexOf("b")}}, Entries: json.RawMessage(`[]`), Descriptor: desc,
	}}
	if _, err := f.e.svc.RecordTransferReport(f.e.ctx, f.st.ID, AgentTransferReport{Jobs: []AgentTransferJobReport{rep}}); err != nil {
		t.Fatal(err)
	}
	job, _ := f.e.routes.StorageJob(f.e.ctx, dto.JobID)
	if job.State != routing.StorageJobFailed || job.ErrorCode != StorageErrPlatformConflict {
		t.Fatalf("job = %+v", job)
	}
	pkg, _ := f.e.routes.StoragePackage(f.e.ctx, dto.PackageID)
	if pkg.State != routing.StoragePackageDeleting || pkg.Error != StorageErrPlatformConflict || pkg.Platform != "" {
		t.Fatalf("package = %+v, want it deleting with the conflict code", pkg)
	}
	// The package that was there first is untouched.
	if taken, _ := f.e.routes.StoragePackage(f.e.ctx, "spk_taken"); taken.State != routing.StoragePackageReady {
		t.Fatalf("existing package = %+v", taken)
	}
	jobs, _ := f.e.routes.ActiveStorageJobs(f.e.ctx)
	var del bool
	for _, j := range jobs {
		del = del || (j.Kind == routing.StorageJobStorageDelete && j.PackageID == dto.PackageID)
	}
	if !del {
		t.Fatal("no storage_delete job removes the rejected package from the server")
	}
}

func TestReadyKeepsRequestedPlatformWithoutDescriptor(t *testing.T) {
	f := newUploadFixture(t)
	req := binaryUpload()
	req.Platform = "darwin-arm64"
	dto, err := f.e.svc.CreateStorageUpload(f.e.ctx, f.owner, f.st.ID, req)
	if err != nil {
		t.Fatal(err)
	}
	rep := AgentTransferJobReport{JobID: dto.JobID, Phase: transferPhaseDone, Result: &AgentTransferJobResult{
		Files: []AgentFileSpecDTO{{RelPath: "b6100/darwin-arm64/_.zip", Size: 1000, SHA256: hexOf("b")}}, Entries: json.RawMessage(`[]`),
	}}
	if _, err := f.e.svc.RecordTransferReport(f.e.ctx, f.st.ID, AgentTransferReport{Jobs: []AgentTransferJobReport{rep}}); err != nil {
		t.Fatal(err)
	}
	pkg, _ := f.e.routes.StoragePackage(f.e.ctx, dto.PackageID)
	if pkg.State != routing.StoragePackageReady || pkg.Platform != "darwin-arm64" {
		t.Fatalf("package = %+v", pkg)
	}
}

func TestNormalizeBinaryUploadArchiveRelPath(t *testing.T) {
	cases := []struct{ variant, platform, format, want string }{
		{"", "", routing.StorageArchiveZip, "b1.zip"},
		{"vulkan", "", routing.StorageArchiveTarGz, "b1/_/vulkan.tar.gz"},
		{"cuda-12.4", "windows-x86_64", routing.StorageArchiveZip, "b1/windows-x86_64/cuda-12.4.zip"},
		{"", "linux-x86_64", routing.StorageArchiveZip, "b1/linux-x86_64/_.zip"},
	}
	for _, c := range cases {
		req := binaryUpload()
		req.Version, req.Variant, req.Platform, req.ArchiveFormat = "b1", c.variant, c.platform, c.format
		var out CreateStorageUploadRequest
		if err := normalizeBinaryUpload(req, &out); err != nil {
			t.Fatalf("%+v: %v", c, err)
		}
		if len(out.Files) != 1 || out.Files[0].RelPath != c.want {
			t.Errorf("%+v: files %+v, want rel_path %q", c, out.Files, c.want)
		}
	}
}

func TestReadyKeepsRecordedRelPathWhenDescriptorOverridesPlatform(t *testing.T) {
	f := newUploadFixture(t)
	req := binaryUpload()
	req.Version, req.Variant, req.Platform = "b1", "cuda-12.4", "windows-x86_64"
	dto, err := f.e.svc.CreateStorageUpload(f.e.ctx, f.owner, f.st.ID, req)
	if err != nil {
		t.Fatal(err)
	}
	rel := "b1/windows-x86_64/cuda-12.4.zip"
	rep := AgentTransferJobReport{JobID: dto.JobID, Phase: transferPhaseDone, Result: &AgentTransferJobResult{
		Files: []AgentFileSpecDTO{{RelPath: rel, Size: 1000, SHA256: hexOf("b")}}, Entries: json.RawMessage(`[]`),
		Descriptor: json.RawMessage(`{"platform":"linux-x86_64"}`),
	}}
	if _, err := f.e.svc.RecordTransferReport(f.e.ctx, f.st.ID, AgentTransferReport{Jobs: []AgentTransferJobReport{rep}}); err != nil {
		t.Fatal(err)
	}
	pkg, _ := f.e.routes.StoragePackage(f.e.ctx, dto.PackageID)
	if pkg.State != routing.StoragePackageReady || pkg.Platform != "linux-x86_64" {
		t.Fatalf("package = %+v", pkg)
	}
	if len(pkg.Files) != 1 || pkg.Files[0].RelPath != rel {
		t.Fatalf("files = %+v, want the recorded rel_path %q", pkg.Files, rel)
	}
}

// oldStorageAgent makes f's storage agent declare no storage_versions.
func (f uploadFixture) oldStorageAgent() {
	f.e.svc.agentFeatures = fakeAgentFeatures{f.st.ID: {AgentFeatureStorageRole}}
}

func TestStorageIngestNeedsStorageVersionsFeature(t *testing.T) {
	f := newUploadFixture(t)
	f.oldStorageAgent()
	ctx, svc := f.e.ctx, f.e.svc

	variant := binaryUpload()
	variant.Variant = "vulkan"
	if _, err := svc.CreateStorageUpload(ctx, f.owner, f.st.ID, variant); !errors.Is(err, ErrStorageAgentTooOld) {
		t.Fatalf("variant binary upload = %v, want ErrStorageAgentTooOld", err)
	}
	platform := binaryUpload()
	platform.Platform = "linux-x86_64"
	if _, err := svc.CreateStorageUpload(ctx, f.owner, f.st.ID, platform); !errors.Is(err, ErrStorageAgentTooOld) {
		t.Fatalf("platform binary upload = %v, want ErrStorageAgentTooOld", err)
	}
	versioned := modelUpload()
	versioned.Version = "v2"
	if _, err := svc.CreateStorageUpload(ctx, f.owner, f.st.ID, versioned); !errors.Is(err, ErrStorageAgentTooOld) {
		t.Fatalf("versioned model upload = %v, want ErrStorageAgentTooOld", err)
	}
	if _, err := svc.CreateStorageUpload(ctx, f.owner, f.st.ID, modelUpload()); err != nil {
		t.Fatalf("legacy model upload = %v", err)
	}
	if _, err := svc.CreateStorageUpload(ctx, f.owner, f.st.ID, binaryUpload()); err != nil {
		t.Fatalf("legacy binary upload = %v", err)
	}
	f.e.svc.agentFeatures = fakeAgentFeatures{f.st.ID: {AgentFeatureStorageRole, AgentFeatureStorageVersions}}
	if _, err := svc.CreateStorageUpload(ctx, f.owner, f.st.ID, variant); err != nil {
		t.Fatalf("variant upload on a feature agent = %v", err)
	}
}

func TestHFImportOnAgentWithoutStorageVersions(t *testing.T) {
	f := newUploadFixture(t)
	f.oldStorageAgent()
	ctx, svc := f.e.ctx, f.e.svc
	rid := f.readyListing(t)

	// No explicit version: stays unversioned (legacy) and is accepted.
	f.importModel(t, rid, "legacy")
	pkgs, _ := f.e.routes.StoragePackagesByServer(ctx, f.st.ID)
	if len(pkgs) != 1 || pkgs[0].Version != "" {
		t.Fatalf("packages = %+v", pkgs)
	}
	for name, req := range map[string]CreateHFImportRequest{
		"version": {RequestID: rid, Category: "chat", Name: "v", Version: "v2", Paths: []string{"model.gguf"}},
		"variant": {RequestID: rid, Category: "chat", Name: "q", Variant: "Q8_0", Paths: []string{"model.gguf"}},
	} {
		if _, err := svc.CreateHFImport(ctx, f.owner, f.st.ID, req); !errors.Is(err, ErrStorageAgentTooOld) {
			t.Fatalf("%s = %v, want ErrStorageAgentTooOld", name, err)
		}
	}

	// A feature agent gets the commit[:12] default.
	f.e.svc.agentFeatures = fakeAgentFeatures{f.st.ID: {AgentFeatureStorageRole, AgentFeatureStorageVersions}}
	f.importModel(t, rid, "modern")
	pkgs, _ = f.e.routes.StoragePackagesByServer(ctx, f.st.ID)
	for _, p := range pkgs {
		if p.Name == "modern" && p.Version != hfCommit[:12] {
			t.Fatalf("version = %q, want %q", p.Version, hfCommit[:12])
		}
	}
}

// TestUploadRefusedWhenPathTakenAcrossSharedness: the storage server lays a
// binary out by name, version, variant and platform only, so a shared and a
// plain binary of another key share one archive path. An upload of either
// over the other's recorded path is refused at once as well.
func TestUploadRefusedWhenPathTakenAcrossSharedness(t *testing.T) {
	for _, existingShared := range []bool{false, true} {
		t.Run(map[bool]string{false: "existing plain", true: "existing shared"}[existingShared], func(t *testing.T) {
			f := newUploadFixture(t)
			p := routing.StoragePackage{
				ID: "spk_r5", ServerID: f.st.ID, Kind: routing.StorageKindBinary, Name: "llama.cpp", Version: "b6100",
				Platform: "linux-x86_64", ArchiveFormat: routing.StorageArchiveZip, Source: routing.StorageSourceUpload,
				State: routing.StoragePackageReady, Shared: existingShared, CreatedAt: f.e.now, UpdatedAt: f.e.now,
				Files: []routing.StoragePackageFile{{RelPath: "b6100.zip", Size: 1000}},
			}
			if err := f.e.routes.CreateStoragePackage(f.e.ctx, p); err != nil {
				t.Fatal(err)
			}
			req := binaryUpload()
			req.Shared = !existingShared
			if _, err := f.e.svc.CreateStorageUpload(f.e.ctx, f.owner, f.st.ID, req); !errors.Is(err, routing.ErrStoragePackageExists) {
				t.Fatalf("upload (shared %v) over the path of a package (shared %v) = %v, want %v", req.Shared, existingShared, err, routing.ErrStoragePackageExists)
			}
		})
	}
}

// TestUploadRefusedWhenPathTaken: a package whose descriptor platform
// changed its key but not its recorded path keeps that path, so an upload
// of another key that computes the same path is refused at once
// (storage.package_exists) instead of after the whole archive was sent; a
// failed package without files there does not block it.
func TestUploadRefusedWhenPathTaken(t *testing.T) {
	for _, tc := range []struct {
		state, code string
		want        error
	}{
		{routing.StoragePackageReady, "", routing.ErrStoragePackageExists},
		{routing.StoragePackageFailed, StorageErrUploadResultMismatch, routing.ErrStoragePackageExists},
		{routing.StoragePackageFailed, "copy.io_failed", nil},
	} {
		t.Run(tc.state+tc.code, func(t *testing.T) {
			f := newUploadFixture(t)
			p := routing.StoragePackage{
				ID: "spk_r5", ServerID: f.st.ID, Kind: routing.StorageKindBinary, Name: "llama.cpp", Version: "b6100",
				Platform: "linux-x86_64", ArchiveFormat: routing.StorageArchiveZip, Source: routing.StorageSourceUpload,
				State: tc.state, Error: tc.code, CreatedAt: f.e.now, UpdatedAt: f.e.now,
				Files: []routing.StoragePackageFile{{RelPath: "b6100.zip", Size: 1000}},
			}
			if err := f.e.routes.CreateStoragePackage(f.e.ctx, p); err != nil {
				t.Fatal(err)
			}
			_, err := f.e.svc.CreateStorageUpload(f.e.ctx, f.owner, f.st.ID, binaryUpload())
			if !errors.Is(err, tc.want) && (tc.want != nil || err != nil) {
				t.Fatalf("upload over a taken path = %v, want %v", err, tc.want)
			}
		})
	}
}
