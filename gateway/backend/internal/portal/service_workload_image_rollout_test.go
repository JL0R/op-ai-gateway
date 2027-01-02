// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package portal

import (
	"encoding/json"
	"errors"
	"op-ai-gateway/internal/auth"
	"op-ai-gateway/internal/routing"
	"slices"
	"strconv"
	"testing"
	"time"
)

// rolloutFixture is the workload images fixture with a rollout-ready image:
// the ready two-platform package spk_img (imageResult, version 2.16.1) on
// f.st, and both workload servers online with workload_images, an image
// root, a loopback LAN address and 100 GiB free on it (wl1 linux/amd64, wl2
// linux/arm64). pushed records the workload document pushes.
type rolloutFixture struct {
	workloadImagesFixture
	pushed []string
}

func newRolloutFixture(t *testing.T) *rolloutFixture {
	t.Helper()
	x := &rolloutFixture{workloadImagesFixture: newWorkloadImagesFixture(t)}
	wlFeatures := []string{AgentFeatureWorkloadRole, AgentFeatureStorageTarget, AgentFeatureWorkloadImages}
	x.e.svc.agentFeatures = fakeAgentFeatures{
		x.st.ID:  {AgentFeatureStorageRole, AgentFeatureStorageVersions, AgentFeatureStorageImages},
		x.wl1.ID: wlFeatures, x.wl2.ID: wlFeatures,
	}
	x.e.svc.agentPresence = fakeAgentPresenceReader{reporting: map[string]bool{x.wl1.ID: true, x.wl2.ID: true}}
	x.e.svc.SetWorkloadContainerDocumentChangedHook(func(id string) { x.pushed = append(x.pushed, id) })
	x.workloadTarget(x.wl1.ID, "linux-x86_64")
	x.workloadTarget(x.wl2.ID, "linux-aarch64")
	x.imagePackage(t, "spk_img", "2.16.1", nil)
	return x
}

func (x *rolloutFixture) copies() copyFixture { return copyFixture{x.uploadFixture} }

// workloadTarget makes id a ready image copy target of the host platform.
func (x *rolloutFixture) workloadTarget(id, platform string) {
	c := x.copies()
	c.installCaps(id, InstallCaps{ImagesDir: true, Platform: platform, MaxConcurrentTransfers: 2})
	c.setLAN(id, "127.0.0.1")
	c.installDisk(id, x.e.now.Add(-time.Minute), uint64(100*gib), storageDirWorkloadImages)
}

// imagePackage catalogues a ready image package of testImageName on f.st
// with imageResult's layout and metadata, changed by mutate when set.
func (x *rolloutFixture) imagePackage(t *testing.T, id, version string, mutate func(*AgentTransferJobResult)) routing.StoragePackage {
	t.Helper()
	res := imageResult()
	if mutate != nil {
		mutate(res)
	}
	raw, err := json.Marshal(storageImageMetaOf(res.Image))
	if err != nil {
		t.Fatal(err)
	}
	p := routing.StoragePackage{
		ID: id, ServerID: x.st.ID, Kind: routing.StorageKindImage, Name: testImageName, Version: version,
		ArchiveFormat: routing.StorageArchiveOCI, Source: routing.StorageSourceUpload, State: routing.StoragePackageReady,
		ImageJSON: string(raw), CreatedAt: x.e.now, UpdatedAt: x.e.now,
	}
	for _, f := range res.Files {
		p.Files = append(p.Files, routing.StoragePackageFile{RelPath: f.RelPath, Size: f.Size, SHA256: f.SHA256})
		p.SizeBytes += f.Size
	}
	if err := x.e.routes.CreateStoragePackage(x.e.ctx, p); err != nil {
		t.Fatal(err)
	}
	return p
}

// imageCopyJob stores a copy job from f.st onto target sending the version
// digest of testImageName, in state (with code when failed), created at
// created.
func (x *rolloutFixture) imageCopyJob(t *testing.T, id, target, digest, state, code string, created time.Time) {
	t.Helper()
	x.imageCopyJobFrom(t, id, x.st.ID, target, digest, state, code, created)
}

// imageCopyJobFrom is imageCopyJob from the storage server source.
func (x *rolloutFixture) imageCopyJobFrom(t *testing.T, id, source, target, digest, state, code string, created time.Time) {
	t.Helper()
	snap, err := json.Marshal(StorageJobSnapshot{
		ID: "spk_img", Kind: routing.StorageKindImage, Name: testImageName, Version: "v",
		Image: &AgentImageCopyDTO{IndexDigest: digest, Platform: "linux/amd64"},
	})
	if err != nil {
		t.Fatal(err)
	}
	j := routing.StorageJob{
		ID: id, Kind: routing.StorageJobCopy, State: state, SourceServerID: source, TargetServerID: target,
		PackageID: "spk_img", PackageSnapshot: string(snap), BytesTotal: 100, CreatedAt: created, ErrorCode: code,
	}
	if state != routing.StorageJobQueued {
		j.StartedAt = &created
	}
	if routing.IsTerminalStorageJobState(state) {
		at := created.Add(time.Minute)
		j.FinishedAt = &at
	}
	if err := x.e.routes.CreateStorageJob(x.e.ctx, j); err != nil {
		t.Fatal(err)
	}
}

// reportImages sets the image entries serverID's agent reports, with
// verdicts.
func (x *rolloutFixture) reportImages(serverID string, verdicts map[string]bool, entries ...WorkloadImageEntry) {
	x.e.svc.NoteWorkloadCaps(serverID, &WorkloadCaps{Images: &WorkloadImageReport{Entries: entries, Verdicts: verdicts}})
}

func (x *rolloutFixture) rollout(t *testing.T, version string, confirm bool, ids ...string) []ImageRolloutTargetDTO {
	t.Helper()
	rows, err := x.e.svc.WorkloadImageRollout(x.e.ctx, x.owner, testImageName, version, ImageRolloutRequest{ServerIDs: ids}, confirm)
	if err != nil {
		t.Fatal(err)
	}
	return rows
}

func TestImageRolloutPreviewPredictsRefusals(t *testing.T) {
	ref := testImageRef("1")
	cases := []struct {
		name    string
		version string
		setup   func(t *testing.T, x *rolloutFixture)
		reason  string
		remedy  string
	}{
		{name: "eligible with an unknown verdict", setup: func(*testing.T, *rolloutFixture) {}},
		{name: "offline", reason: ImageReasonServerOffline, setup: func(_ *testing.T, x *rolloutFixture) {
			x.e.svc.agentPresence = fakeAgentPresenceReader{reporting: map[string]bool{}}
		}},
		{name: "no workload_images", reason: CopyReasonAgentTooOld, setup: func(_ *testing.T, x *rolloutFixture) {
			x.e.svc.agentFeatures = fakeAgentFeatures{x.st.ID: {AgentFeatureStorageRole}, x.wl1.ID: {AgentFeatureWorkloadRole, AgentFeatureStorageTarget}}
		}},
		{name: "no image root", reason: CopyReasonKindNotConfigured, setup: func(_ *testing.T, x *rolloutFixture) {
			x.copies().installCaps(x.wl1.ID, InstallCaps{Platform: "linux-x86_64", MaxConcurrentTransfers: 2})
		}},
		{name: "no platform", version: "amd64-only", reason: ImageReasonNoPlatform, setup: func(t *testing.T, x *rolloutFixture) {
			x.imagePackage(t, "spk_amd", "amd64-only", func(r *AgentTransferJobResult) {
				r.Image.IndexDigest = imageDigest("9")
				r.Image.Platforms = r.Image.Platforms[:1]
				r.Files[slices.IndexFunc(r.Files, func(f AgentFileSpecDTO) bool { return f.RelPath == blobRelOf("1") })] = imageBlob("9", 100)
			})
			x.copies().installCaps(x.wl1.ID, InstallCaps{ImagesDir: true, Platform: "linux-aarch64", MaxConcurrentTransfers: 2})
		}},
		{
			name: "not allowed", reason: ImageReasonNotAllowed,
			remedy: "add op-images.invalid/agent-codex to workload_docker_allowed_images",
			setup: func(_ *testing.T, x *rolloutFixture) {
				x.reportImages(x.wl1.ID, map[string]bool{testImageName: false, "other": true})
			},
		},
		{name: "no space", reason: ImageReasonNoSpace, setup: func(_ *testing.T, x *rolloutFixture) {
			// 3 x 3030 bytes are needed.
			x.copies().installDisk(x.wl1.ID, x.e.now, 9000, storageDirWorkloadImages)
		}},
		{name: "no source", reason: ImageReasonNoSource, setup: func(_ *testing.T, x *rolloutFixture) {
			// A plaintext listener reaches loopback targets only.
			x.copies().setLAN(x.wl1.ID, "10.0.0.5")
		}},
		{name: "ready", reason: CopyReasonAlreadyPresent, setup: func(t *testing.T, x *rolloutFixture) {
			x.imageCopyJob(t, "sjb_done", x.wl1.ID, imageDigest("1"), routing.StorageJobDone, "", x.e.now)
			x.reportImages(x.wl1.ID, map[string]bool{testImageName: true}, WorkloadImageEntry{Image: ref, State: "present"})
		}},
		{name: "active", reason: CopyReasonAlreadyRunning, setup: func(t *testing.T, x *rolloutFixture) {
			x.imageCopyJob(t, "sjb_run", x.wl1.ID, imageDigest("1"), routing.StorageJobRunning, "", x.e.now)
		}},
		{name: "done, not reported yet", reason: CopyReasonAlreadyRunning, setup: func(t *testing.T, x *rolloutFixture) {
			// No sample of wl1 arrived since the copy finished.
			x.imageCopyJob(t, "sjb_done", x.wl1.ID, imageDigest("1"), routing.StorageJobDone, "", x.e.now)
		}},
		{
			name: "not allowed wins over no space", reason: ImageReasonNotAllowed,
			remedy: "add op-images.invalid/agent-codex to workload_docker_allowed_images",
			setup: func(_ *testing.T, x *rolloutFixture) {
				x.reportImages(x.wl1.ID, map[string]bool{testImageName: false})
				x.copies().installDisk(x.wl1.ID, x.e.now, 9000, storageDirWorkloadImages)
			},
		},
		{name: "no space wins over no source", reason: ImageReasonNoSpace, setup: func(_ *testing.T, x *rolloutFixture) {
			x.copies().installDisk(x.wl1.ID, x.e.now, 9000, storageDirWorkloadImages)
			x.copies().setLAN(x.wl1.ID, "10.0.0.5")
		}},
		{name: "no source wins over an active copy", reason: ImageReasonNoSource, setup: func(t *testing.T, x *rolloutFixture) {
			x.copies().setLAN(x.wl1.ID, "10.0.0.5")
			x.imageCopyJob(t, "sjb_run", x.wl1.ID, imageDigest("1"), routing.StorageJobRunning, "", x.e.now)
		}},
		{name: "offline wins over every later refusal", reason: ImageReasonServerOffline, setup: func(_ *testing.T, x *rolloutFixture) {
			x.e.svc.agentPresence = fakeAgentPresenceReader{reporting: map[string]bool{}}
			x.reportImages(x.wl1.ID, map[string]bool{testImageName: false})
			x.copies().setLAN(x.wl1.ID, "10.0.0.5")
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			x := newRolloutFixture(t)
			tc.setup(t, x)
			version := tc.version
			if version == "" {
				version = "2.16.1"
			}
			before, _ := x.e.routes.ActiveStorageJobs(x.e.ctx)
			rows := x.rollout(t, version, false, x.wl1.ID)
			if len(rows) != 1 {
				t.Fatalf("rows = %+v", rows)
			}
			r := rows[0]
			if r.Reason != tc.reason || r.Remedy != tc.remedy || r.Eligible != (tc.reason == "") || r.JobID != "" {
				t.Fatalf("row = %+v, want reason %q remedy %q", r, tc.reason, tc.remedy)
			}
			if r.ServerID != x.wl1.ID || r.ServerName != x.wl1.Name {
				t.Fatalf("row server = %+v", r)
			}
			if tc.reason == "" && (r.Platform != "linux/amd64" || r.Bytes != 3030) {
				t.Fatalf("eligible row = %+v", r)
			}
			// A preview queues nothing.
			if after, _ := x.e.routes.ActiveStorageJobs(x.e.ctx); len(after) != len(before) {
				t.Fatalf("preview queued %+v", after)
			}
			// imageCopyVerdict (the system's view) agrees.
			dst, err := x.e.routes.AIServerByID(x.e.ctx, x.wl1.ID)
			if err != nil {
				t.Fatal(err)
			}
			code, remedy, err := x.e.svc.imageCopyVerdict(x.e.ctx, testImageName, x.versionDigest(t, version), dst)
			if err != nil || code != tc.reason || remedy != tc.remedy {
				t.Fatalf("imageCopyVerdict = %q %q %v", code, remedy, err)
			}
		})
	}
}

// versionDigest is the index digest of testImageName's version.
func (x *rolloutFixture) versionDigest(t *testing.T, version string) string {
	t.Helper()
	pkgs, err := x.e.routes.StoragePackagesByServer(x.e.ctx, x.st.ID)
	if err != nil {
		t.Fatal(err)
	}
	for _, p := range pkgs {
		if p.Kind == routing.StorageKindImage && p.Version == version {
			meta, _ := routing.ParseStorageImageMeta(p.ImageJSON)
			return meta.IndexDigest
		}
	}
	t.Fatalf("no version %s", version)
	return ""
}

func TestImageRolloutConfirmQueuesCopy(t *testing.T) {
	x := newRolloutFixture(t)
	// wl2 (arm64) is managed by nobody but system scope.
	rows, err := x.e.svc.WorkloadImageRollout(x.e.ctx, x.system, testImageName, "2.16.1", ImageRolloutRequest{ServerIDs: []string{x.wl2.ID, x.wl2.ID}}, true)
	if err != nil {
		t.Fatal(err)
	}
	if len(rows) != 1 || !rows[0].Eligible || rows[0].JobID == "" || rows[0].Platform != "linux/arm64" || rows[0].Bytes != 3030 {
		t.Fatalf("rows = %+v", rows)
	}
	job, err := x.e.routes.StorageJob(x.e.ctx, rows[0].JobID)
	if err != nil {
		t.Fatal(err)
	}
	if job.Kind != routing.StorageJobCopy || job.TargetServerID != x.wl2.ID || job.SourceServerID != x.st.ID ||
		job.PackageID != "spk_img" || job.InitiatedBy != x.system.UserID {
		t.Fatalf("job = %+v", job)
	}
	// The arm64 platform's bytes plus oci-layout (30), index.json (200) and
	// the index blob (100).
	if job.BytesTotal != 3030+30+200+100 {
		t.Fatalf("bytes_total = %d", job.BytesTotal)
	}
	if job.State != routing.StorageJobRunning {
		t.Fatalf("the copy is released at once, got %s", job.State)
	}
	snap, ok := parseStorageSnapshot(job)
	want := AgentImageCopyDTO{IndexDigest: imageDigest("1"), Platform: "linux/arm64", ManifestDigest: imageDigest("3"), ConfigDigest: imageDigest("5"), Bytes: 3030}
	if !ok || snap.Image == nil || *snap.Image != want || snap.ImageLayers != 1 || snap.Reason != ImageCopyReasonRollout || snap.Platform != "linux/arm64" {
		t.Fatalf("snapshot = %+v (image %+v)", snap, snap.Image)
	}
	doc, err := x.e.svc.AgentTransferDocument(x.e.ctx, x.wl2.ID)
	if err != nil {
		t.Fatal(err)
	}
	if doc.Target == nil || len(doc.Target.Copies) != 1 {
		t.Fatalf("target section = %+v", doc.Target)
	}
	entry := doc.Target.Copies[0]
	if entry.Image == nil || *entry.Image != want || entry.Package.Platform != "linux/arm64" || entry.Package.Kind != routing.StorageKindImage || len(entry.Package.Files) != 10 {
		t.Fatalf("copy entry = %+v (image %+v)", entry, entry.Image)
	}
	if !slices.Contains(x.pushed, x.wl2.ID) {
		t.Fatalf("workload document pushes = %v", x.pushed)
	}
	// A second rollout finds the copy on its way.
	rows = x.rollout(t, "2.16.1", false, x.wl1.ID)
	if !rows[0].Eligible {
		t.Fatalf("amd64 target = %+v", rows[0])
	}
	rows, _ = x.e.svc.WorkloadImageRollout(x.e.ctx, x.system, testImageName, "2.16.1", ImageRolloutRequest{ServerIDs: []string{x.wl2.ID}}, true)
	if rows[0].Reason != CopyReasonAlreadyRunning || rows[0].JobID != "" {
		t.Fatalf("second rollout = %+v", rows)
	}
}

func TestImageRolloutNeedsWorkloadRightNotAI(t *testing.T) {
	x := newRolloutFixture(t)
	rows := x.rollout(t, "2.16.1", false, x.wl1.ID, x.wl2.ID, x.ai.ID, "srv_nope")
	if len(rows) != 4 {
		t.Fatalf("rows = %+v", rows)
	}
	if !rows[0].Eligible || rows[0].Reason != "" {
		t.Fatalf("managed workload-only server = %+v", rows[0])
	}
	for _, r := range rows[1:] {
		if r.Eligible || r.Reason != "server.not_found" || r.ServerName != "" {
			t.Fatalf("unmanaged or non-workload server = %+v", r)
		}
	}
	// Unknown or invalid versions and names, and a bad request.
	for _, c := range []struct{ name, version string }{{testImageName, "9.9"}, {testImageName, "../x"}, {"Bad_Name", "2.16.1"}, {"unknown", "2.16.1"}} {
		if _, err := x.e.svc.WorkloadImageRollout(x.e.ctx, x.owner, c.name, c.version, ImageRolloutRequest{ServerIDs: []string{x.wl1.ID}}, false); !errors.Is(err, ErrWorkloadImageNotFound) {
			t.Fatalf("%s %s = %v", c.name, c.version, err)
		}
	}
	ids := make([]string, 33)
	for i := range ids {
		ids[i] = "srv_" + string(rune('a'+i%26)) + string(rune('a'+i/26))
	}
	for _, bad := range [][]string{nil, ids, {"../x"}} {
		if _, err := x.e.svc.WorkloadImageRollout(x.e.ctx, x.owner, testImageName, "2.16.1", ImageRolloutRequest{ServerIDs: bad}, false); !errors.Is(err, ErrWorkloadImageRolloutInvalid) {
			t.Fatalf("%d ids = %v", len(bad), err)
		}
	}
	// A stranger sees no storage server: the version does not exist for them.
	if _, err := x.e.svc.WorkloadImageRollout(x.e.ctx, x.stranger, testImageName, "2.16.1", ImageRolloutRequest{ServerIDs: []string{x.wl1.ID}}, false); !errors.Is(err, ErrWorkloadImageNotFound) {
		t.Fatalf("stranger = %v", err)
	}
}

func TestStorageCatalogCopyRefusesImage(t *testing.T) {
	x := newRolloutFixture(t)
	_, err := x.e.svc.CreateCopyJobs(x.e.ctx, x.owner, x.st.ID, "spk_img", CreateCopyJobsRequest{TargetServerIDs: []string{x.ai.ID}})
	if !errors.Is(err, ErrStorageCopyInvalid) || err.Error() != "storage.copy_invalid: images are rolled out from the Workload images view" {
		t.Fatalf("create = %v", err)
	}
	if _, err := x.e.svc.CopyTargets(x.e.ctx, x.owner, x.st.ID, "spk_img"); !errors.Is(err, ErrStorageCopyInvalid) {
		t.Fatalf("targets = %v", err)
	}
	if jobs, _ := x.e.routes.ActiveStorageJobs(x.e.ctx); len(jobs) != 0 {
		t.Fatalf("jobs = %+v", jobs)
	}
}

// imageCopyResultJob is a copy job of spk_img's platform as queueImageCopy
// snapshots it.
func (x *rolloutFixture) imageCopyResultJob(t *testing.T, platform string) routing.StorageJob {
	t.Helper()
	pkg, err := x.e.routes.StoragePackage(x.e.ctx, "spk_img")
	if err != nil {
		t.Fatal(err)
	}
	snap, err := copySnapshot(pkg)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := imageCopySnapshot(&snap, pkg, platform); err != nil {
		t.Fatal(err)
	}
	raw, _ := json.Marshal(snap)
	return routing.StorageJob{ID: "sjb_r", Kind: routing.StorageJobCopy, PackageSnapshot: string(raw)}
}

// imageCopyFiles are imageResult's files whose rel paths are named.
func imageCopyFiles(rels ...string) []AgentFileSpecDTO {
	var out []AgentFileSpecDTO
	for _, f := range imageResult().Files {
		if slices.Contains(rels, f.RelPath) {
			out = append(out, f)
		}
	}
	return out
}

func blobRelOf(c string) string { return "blobs/sha256/" + hexOf(c) }

func TestImageCopyResultSubsetAccepted(t *testing.T) {
	x := newRolloutFixture(t)
	for platform, blobs := range map[string][]string{
		"linux/arm64": {"1", "3", "5", "8"},
		"linux/amd64": {"1", "2", "4", "6", "7"},
	} {
		rels := []string{"oci-layout", "index.json"}
		for _, b := range blobs {
			rels = append(rels, blobRelOf(b))
		}
		res := &AgentTransferJobResult{Path: "/var/lib/images/agent-codex/2.16.1", Files: imageCopyFiles(rels...)}
		if msg := copyResultMismatch(x.imageCopyResultJob(t, platform), res); msg != "" {
			t.Fatalf("%s subset refused: %s", platform, msg)
		}
	}
}

func TestImageCopyResultMissingConfigRejected(t *testing.T) {
	x := newRolloutFixture(t)
	job := x.imageCopyResultJob(t, "linux/arm64")
	base := []string{"oci-layout", "index.json", blobRelOf("1"), blobRelOf("3")}
	for name, files := range map[string][]AgentFileSpecDTO{
		"no config":           imageCopyFiles(append(base, blobRelOf("8"))...),
		"no layer":            imageCopyFiles(append(base, blobRelOf("5"))...),
		"another layer":       imageCopyFiles(append(base, blobRelOf("5"), blobRelOf("8"), blobRelOf("6"))...),
		"no index":            imageCopyFiles("oci-layout", "index.json", blobRelOf("3"), blobRelOf("5"), blobRelOf("8")),
		"unknown file":        append(imageCopyFiles(append(base, blobRelOf("5"), blobRelOf("8"))...), imageBlob("9", 1)),
		"wrong size":          append(imageCopyFiles(append(base, blobRelOf("5"))...), AgentFileSpecDTO{RelPath: blobRelOf("8"), Size: 1, SHA256: hexOf("8")}),
		"wrong sha256":        append(imageCopyFiles(append(base, blobRelOf("5"))...), AgentFileSpecDTO{RelPath: blobRelOf("8"), Size: 3000, SHA256: hexOf("9")}),
		"a file twice":        append(imageCopyFiles(append(base, blobRelOf("5"), blobRelOf("8"))...), imageBlob("8", 3000)),
		"nothing but layouts": imageCopyFiles("oci-layout", "index.json"),
		// amd64's manifest (2) or config (4) in place of the arm64 layer.
		"another manifest": imageCopyFiles(append(base, blobRelOf("5"), blobRelOf("2"))...),
		"another config":   imageCopyFiles(append(base, blobRelOf("5"), blobRelOf("4"))...),
	} {
		res := &AgentTransferJobResult{Path: "/var/lib/images/agent-codex/2.16.1", Files: files}
		if msg := copyResultMismatch(job, res); msg == "" {
			t.Fatalf("%s accepted", name)
		}
	}
}

func TestImageServerStates(t *testing.T) {
	x := newRolloutFixture(t)
	at := func(m int) time.Time { return x.e.now.Add(time.Duration(m) * time.Minute) }
	wl1 := x.wl1.ID
	x.imageCopyJob(t, "sjb_q", wl1, imageDigest("a"), routing.StorageJobQueued, "", at(1))
	for d, id := range map[string]string{"b": "sjb_tr", "c": "sjb_ve", "d": "sjb_im", "e": "sjb_pr", "f": "sjb_in", "0": "sjb_none"} {
		x.imageCopyJob(t, id, wl1, imageDigest(d), routing.StorageJobRunning, "", at(2))
	}
	x.imageCopyJob(t, "sjb_fail", wl1, imageDigest("9"), routing.StorageJobFailed, "image.import_failed", at(3))
	// Done and present: ready, also with a newer cancelled copy.
	x.imageCopyJob(t, "sjb_done", wl1, imageDigest("1"), routing.StorageJobDone, "", at(4))
	x.imageCopyJob(t, "sjb_cancel", wl1, imageDigest("1"), routing.StorageJobCancelled, "", at(5))
	// A newer failure wins over an older done copy.
	x.imageCopyJob(t, "sjb_old", wl1, imageDigest("8"), routing.StorageJobDone, "", at(1))
	x.imageCopyJob(t, "sjb_new", wl1, imageDigest("8"), routing.StorageJobFailed, "copy.io_failed", at(6))
	// Done but not reported: no state; done and reported failed: the agent's code.
	x.imageCopyJob(t, "sjb_gone", wl1, imageDigest("7"), routing.StorageJobDone, "", at(1))
	x.imageCopyJob(t, "sjb_bad", wl1, imageDigest("6"), routing.StorageJobDone, "", at(1))
	// Done and reported importing or preparing: that phase, with every
	// byte moved (live check: a done copy read bytes_done 0).
	x.imageCopyJob(t, "sjb_dimp", wl1, imageDigest("4"), routing.StorageJobDone, "", at(1))
	x.imageCopyJob(t, "sjb_dprep", wl1, imageDigest("5"), routing.StorageJobDone, "", at(1))
	// Done after wl1's newest sample: importing until the next one tells.
	x.imageCopyJob(t, "sjb_late", wl1, imageDigest("2"), routing.StorageJobDone, "", at(40))
	x.e.svc.clock = func() time.Time { return at(30) }
	x.reportImages(wl1, nil,
		WorkloadImageEntry{Image: testImageRef("1"), State: "present"},
		WorkloadImageEntry{Image: testImageRef("8"), State: "present"},
		WorkloadImageEntry{Image: testImageRef("6"), State: "failed", Code: "image.import_mismatch"},
		WorkloadImageEntry{Image: testImageRef("4"), State: "importing"},
		WorkloadImageEntry{Image: testImageRef("5"), State: "preparing"})
	// wl2 is not managed by the owner: its state is not in the owner's matrix.
	x.imageCopyJob(t, "sjb_wl2", x.wl2.ID, imageDigest("1"), routing.StorageJobQueued, "", at(1))
	// wl2 sent no sample yet: its done copy is importing.
	x.imageCopyJob(t, "sjb_wl2d", x.wl2.ID, imageDigest("3"), routing.StorageJobDone, "", at(1))
	progress := map[string]StorageJobProgressDTO{
		"sjb_tr": {Phase: "transferring", BytesDone: 40, BytesTotal: 90},
		"sjb_ve": {Phase: "verifying"}, "sjb_im": {Phase: transferPhaseImporting},
		"sjb_pr": {Phase: transferPhasePreparing}, "sjb_in": {Phase: "installing"},
	}
	x.e.svc.SetStorageJobProgressLookup(func(id string) (StorageJobProgressDTO, bool) {
		p, ok := progress[id]
		return p, ok
	})

	states, err := x.e.svc.imageServerStates(x.e.ctx)
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]WorkloadImageServerState{
		"a": {State: WorkloadImageStateQueued, JobID: "sjb_q", BytesTotal: 100, Since: at(1)},
		"b": {State: WorkloadImageStateCopying, JobID: "sjb_tr", BytesDone: 40, BytesTotal: 90, Since: at(2)},
		"c": {State: WorkloadImageStateVerifying, JobID: "sjb_ve", BytesTotal: 100, Since: at(2)},
		"d": {State: WorkloadImageStateImporting, JobID: "sjb_im", BytesTotal: 100, Since: at(2)},
		"e": {State: WorkloadImageStatePreparing, JobID: "sjb_pr", BytesTotal: 100, Since: at(2)},
		"f": {State: WorkloadImageStateVerifying, JobID: "sjb_in", BytesTotal: 100, Since: at(2)},
		"0": {State: WorkloadImageStateCopying, JobID: "sjb_none", BytesTotal: 100, Since: at(2)},
		"9": {State: WorkloadImageStateFailed, Code: "image.import_failed", JobID: "sjb_fail", BytesTotal: 100, Since: at(4)},
		"1": {State: WorkloadImageStateReady, JobID: "sjb_done", BytesDone: 100, BytesTotal: 100, Since: at(5)},
		"8": {State: WorkloadImageStateFailed, Code: "copy.io_failed", JobID: "sjb_new", BytesTotal: 100, Since: at(7)},
		"6": {State: WorkloadImageStateFailed, Code: "image.import_mismatch", JobID: "sjb_bad", BytesTotal: 100, Since: at(2)},
		"4": {State: WorkloadImageStateImporting, JobID: "sjb_dimp", BytesDone: 100, BytesTotal: 100, Since: at(2)},
		"5": {State: WorkloadImageStatePreparing, JobID: "sjb_dprep", BytesDone: 100, BytesTotal: 100, Since: at(2)},
		"2": {State: WorkloadImageStateImporting, JobID: "sjb_late", BytesDone: 100, BytesTotal: 100, Since: at(41)},
	}
	for d, w := range want {
		w.SourceServerID = x.st.ID
		if got, ok := states[imageServerKey{IndexDigest: imageDigest(d), ServerID: wl1}]; !ok || got != w {
			t.Errorf("state of %s = %+v (%v), want %+v", d, got, ok, w)
		}
	}
	if st, ok := states[imageServerKey{IndexDigest: imageDigest("7"), ServerID: wl1}]; ok {
		t.Errorf("done but not reported = %+v, want no state", st)
	}
	wl2Done := WorkloadImageServerState{State: WorkloadImageStateImporting, JobID: "sjb_wl2d", SourceServerID: x.st.ID, BytesDone: 100, BytesTotal: 100, Since: at(2)}
	if got := states[imageServerKey{IndexDigest: imageDigest("3"), ServerID: x.wl2.ID}]; got != wl2Done {
		t.Errorf("wl2 done without a sample = %+v, want %+v", got, wl2Done)
	}
	if len(states) != len(want)+2 { // + wl2's two copies
		t.Errorf("states = %d, want %d", len(states), len(want)+2)
	}

	// The detail carries the matrix: spk_img (digest 1) is ready on wl1;
	// wl2's queued copy is not the owner's to see.
	detail, err := x.e.svc.WorkloadImage(x.e.ctx, x.owner, testImageName)
	if err != nil {
		t.Fatal(err)
	}
	if len(detail.Versions) != 1 {
		t.Fatalf("versions = %+v", detail.Versions)
	}
	wantCell := WorkloadImageServerDTO{
		ServerID: wl1, ServerName: x.wl1.Name, SourceServerID: x.st.ID, State: WorkloadImageStateReady,
		JobID: "sjb_done", BytesDone: 100, BytesTotal: 100, Since: at(5),
	}
	if got := detail.Versions[0].Servers; len(got) != 1 || got[0] != wantCell {
		t.Fatalf("matrix = %+v", got)
	}
	detail, err = x.e.svc.WorkloadImage(x.e.ctx, x.system, testImageName)
	if err != nil {
		t.Fatal(err)
	}
	if got := detail.Versions[0].Servers; len(got) != 2 || got[1].ServerID != x.wl2.ID || got[1].State != WorkloadImageStateQueued {
		t.Fatalf("system matrix = %+v", got)
	}
}

func TestImageMatrixSourceOnlyWhenReadable(t *testing.T) {
	x := newRolloutFixture(t)
	// The copy came from a storage server the owner cannot read.
	x.imageCopyJobFrom(t, "sjb_out", x.outsider.ID, x.wl1.ID, imageDigest("1"), routing.StorageJobDone, "", x.e.now)
	x.reportImages(x.wl1.ID, nil, WorkloadImageEntry{Image: testImageRef("1"), State: "present"})
	if _, _, err := x.e.svc.authorizeStorageCatalog(x.e.ctx, x.owner, x.outsider.ID); !errors.Is(err, ErrServerNotFound) {
		t.Fatalf("the owner reads the outsider: %v", err)
	}
	for _, c := range []struct {
		name   string
		caller auth.Token
		source string
	}{{"owner", x.owner, ""}, {"system", x.system, x.outsider.ID}} {
		detail, err := x.e.svc.WorkloadImage(x.e.ctx, c.caller, testImageName)
		if err != nil {
			t.Fatal(err)
		}
		cells := detail.Versions[0].Servers
		if len(cells) == 0 || cells[0].ServerID != x.wl1.ID || cells[0].JobID != "sjb_out" || cells[0].State != WorkloadImageStateReady || cells[0].SourceServerID != c.source {
			t.Fatalf("%s matrix = %+v, want source %q", c.name, cells, c.source)
		}
	}
}

func TestQueueImageCopyPushesWorkloadDocument(t *testing.T) {
	x := newRolloutFixture(t)
	jobID, code, err := x.e.svc.queueImageCopy(x.e.ctx, imageRolloutPrincipal, testImageName, imageDigest("1"), x.wl2.ID, ImageCopyReasonPreCopy)
	if err != nil || code != "" || jobID == "" {
		t.Fatalf("queue = %q %q %v", jobID, code, err)
	}
	job, _ := x.e.routes.StorageJob(x.e.ctx, jobID)
	snap, _ := parseStorageSnapshot(job)
	if job.InitiatedBy != "system:image-rollout" || snap.Reason != ImageCopyReasonPreCopy || job.State != routing.StorageJobRunning {
		t.Fatalf("job = %+v, reason %q", job, snap.Reason)
	}
	if !slices.Equal(x.pushed, []string{x.wl2.ID}) {
		t.Fatalf("pushes = %v", x.pushed)
	}
	// The copy is held in the document it pushed.
	held, err := x.e.svc.heldImagesFor(x.e.ctx, x.wl2.ID)
	if err != nil || len(held) != 1 || held[0].Image != testImageRef("1") {
		t.Fatalf("held = %+v, %v", held, err)
	}
	// A refused copy queues and pushes nothing; a target the principal may
	// not manage is server.not_found.
	x.pushed = nil
	if _, code, err := x.e.svc.queueImageCopy(x.e.ctx, imageRolloutPrincipal, testImageName, imageDigest("1"), x.wl2.ID, ImageCopyReasonPreCopy); err != nil || code != CopyReasonAlreadyRunning {
		t.Fatalf("second queue = %q %v", code, err)
	}
	if _, code, err := x.e.svc.queueImageCopy(x.e.ctx, x.owner, testImageName, imageDigest("1"), x.wl2.ID, ImageCopyReasonRollout); err != nil || code != "server.not_found" {
		t.Fatalf("unmanaged = %q %v", code, err)
	}
	if len(x.pushed) != 0 {
		t.Fatalf("pushes after refusals = %v", x.pushed)
	}
}

func TestImageCopyEndPushesWorkloadDocument(t *testing.T) {
	x := newRolloutFixture(t)
	queue := func(target string) string {
		t.Helper()
		id, code, err := x.e.svc.queueImageCopy(x.e.ctx, imageRolloutPrincipal, testImageName, imageDigest("1"), target, ImageCopyReasonRollout)
		if err != nil || code != "" {
			t.Fatalf("queue = %q %v", code, err)
		}
		return id
	}
	report := func(target, jobID, phase string, res *AgentTransferJobResult) {
		t.Helper()
		rep := AgentTransferJobReport{JobID: jobID, Phase: phase, Result: res, ErrorCode: "copy.io_failed"}
		if _, err := x.e.svc.RecordTransferReport(x.e.ctx, target, AgentTransferReport{Jobs: []AgentTransferJobReport{rep}}); err != nil {
			t.Fatal(err)
		}
	}
	wantEnded := func(jobID, state string, target string) {
		t.Helper()
		job, _ := x.e.routes.StorageJob(x.e.ctx, jobID)
		if job.State != state {
			t.Fatalf("job = %s %s (%s)", job.State, job.ErrorCode, job.ErrorMessage)
		}
		if !slices.Equal(x.pushed, []string{target}) {
			t.Fatalf("%s: pushes = %v", state, x.pushed)
		}
		x.pushed = nil
	}

	// Done: the arm64 subset of the layout.
	id := queue(x.wl2.ID)
	x.pushed = nil
	files := imageCopyFiles("oci-layout", "index.json", blobRelOf("1"), blobRelOf("3"), blobRelOf("5"), blobRelOf("8"))
	report(x.wl2.ID, id, transferPhaseDone, &AgentTransferJobResult{Path: "/var/lib/images/agent-codex/2.16.1", Files: files})
	wantEnded(id, routing.StorageJobDone, x.wl2.ID)

	// Failed.
	id = queue(x.wl1.ID)
	x.pushed = nil
	report(x.wl1.ID, id, transferPhaseFailed, nil)
	wantEnded(id, routing.StorageJobFailed, x.wl1.ID)

	// Cancelled.
	id = queue(x.wl1.ID)
	x.pushed = nil
	if err := x.e.svc.CancelStorageJob(x.e.ctx, x.system, id); err != nil {
		t.Fatal(err)
	}
	wantEnded(id, routing.StorageJobCancelled, x.wl1.ID)

	// A copy of another kind pushes no workload document.
	x.copies().installCaps(x.wl1.ID, InstallCaps{ModelsDir: true, BinariesDir: true, MaxConcurrentTransfers: 2})
	x.pkg("spk_model", routing.StoragePackageReady, fileOf("a.gguf", 10))
	x.modelCopyJob(t, "sjb_model", x.wl1.ID)
	report(x.wl1.ID, "sjb_model", transferPhaseFailed, nil)
	if job, _ := x.e.routes.StorageJob(x.e.ctx, "sjb_model"); job.State != routing.StorageJobFailed {
		t.Fatalf("model copy = %s", job.State)
	}
	if len(x.pushed) != 0 {
		t.Fatalf("model copy pushes = %v", x.pushed)
	}
}

// modelCopyJob stores a running model copy onto target.
func (x *rolloutFixture) modelCopyJob(t *testing.T, id, target string) {
	t.Helper()
	now := x.e.now
	if err := x.e.routes.CreateStorageJob(x.e.ctx, routing.StorageJob{
		ID: id, Kind: routing.StorageJobCopy, State: routing.StorageJobRunning, SourceServerID: x.st.ID, TargetServerID: target,
		PackageID: "spk_model", PackageSnapshot: `{"kind":"model","name":"n-spk_model","files":[]}`, CreatedAt: now, StartedAt: &now,
	}); err != nil {
		t.Fatal(err)
	}
}

func TestImageIngestPushesWorkloadDocuments(t *testing.T) {
	x := newRolloutFixture(t)
	// wl2's agent does not receive workload images.
	x.e.svc.agentFeatures = fakeAgentFeatures{
		x.st.ID:  {AgentFeatureStorageRole, AgentFeatureStorageVersions, AgentFeatureStorageImages},
		x.wl1.ID: {AgentFeatureWorkloadRole, AgentFeatureWorkloadImages}, x.wl2.ID: {AgentFeatureWorkloadRole},
	}
	dto, err := x.e.svc.CreateStorageUpload(x.e.ctx, x.owner, x.st.ID, imageUpload("3.0.0"))
	if err != nil {
		t.Fatal(err)
	}
	x.pushed = nil
	res := imageResult()
	res.Image.IndexDigest = imageDigest("9")
	res.Files[slices.IndexFunc(res.Files, func(f AgentFileSpecDTO) bool { return f.RelPath == blobRelOf("1") })] = imageBlob("9", 100)
	x.reportDone(dto.JobID, res)
	if got := x.state(dto.PackageID); got != routing.StoragePackageReady {
		t.Fatalf("uploaded package = %s", got)
	}
	if !slices.Equal(x.pushed, []string{x.wl1.ID}) {
		t.Fatalf("pushes = %v", x.pushed)
	}
	// A refused ingest (the same image again) is no new version.
	dto, err = x.e.svc.CreateStorageUpload(x.e.ctx, x.owner, x.st.ID, imageUpload("3.0.1"))
	if err != nil {
		t.Fatal(err)
	}
	x.pushed = nil
	x.reportDone(dto.JobID, res)
	if len(x.pushed) != 0 {
		t.Fatalf("duplicate pushes = %v", x.pushed)
	}
}

// TestSweepJudgesImageCopyTargetByWorkloadRole pins the target role the
// sweeper requires of a copy: an image copy needs the workload role (a
// workload-only server has no ai role), every other copy the ai role.
func TestSweepJudgesImageCopyTargetByWorkloadRole(t *testing.T) {
	sweepAt := func(x *rolloutFixture, d time.Duration) {
		x.e.svc.SweepStorageJobs(x.e.ctx, x.e.now.Add(d), func(string) (time.Time, bool) { return x.e.now.Add(d), true })
	}
	jobState := func(x *rolloutFixture, id string) routing.StorageJob {
		t.Helper()
		j, err := x.e.routes.StorageJob(x.e.ctx, id)
		if err != nil {
			t.Fatal(err)
		}
		return j
	}
	rollOut := func(t *testing.T, x *rolloutFixture) string {
		t.Helper()
		rows, err := x.e.svc.WorkloadImageRollout(x.e.ctx, x.system, testImageName, "2.16.1", ImageRolloutRequest{ServerIDs: []string{x.wl2.ID}}, true)
		if err != nil || len(rows) != 1 || rows[0].JobID == "" {
			t.Fatalf("rollout = %+v, %v", rows, err)
		}
		return rows[0].JobID
	}
	t.Run("image copy onto a workload-only server runs on", func(t *testing.T) {
		x := newRolloutFixture(t)
		id := rollOut(t, x)
		sweepAt(x, time.Minute)
		if j := jobState(x, id); j.State != routing.StorageJobRunning || j.ErrorCode != "" {
			t.Fatalf("job = %s %s", j.State, j.ErrorCode)
		}
		doc, err := x.e.svc.AgentTransferDocument(x.e.ctx, x.wl2.ID)
		if err != nil || doc.Target == nil || len(doc.Target.Copies) != 1 {
			t.Fatalf("target doc = %+v, %v", doc.Target, err)
		}
	})
	t.Run("image copy onto a server that lost the workload role fails", func(t *testing.T) {
		x := newRolloutFixture(t)
		id := rollOut(t, x)
		// The ai role does not stand in for the workload role.
		if err := x.e.routes.UpdateServerRoles(x.e.ctx, x.wl2.ID, []string{routing.ServerRoleAI}); err != nil {
			t.Fatal(err)
		}
		sweepAt(x, time.Minute)
		if j := jobState(x, id); j.State != routing.StorageJobFailed || j.ErrorCode != copyResultServerNotFound {
			t.Fatalf("job = %s %s", j.State, j.ErrorCode)
		}
	})
	t.Run("model copy onto a server without ai fails", func(t *testing.T) {
		x := newRolloutFixture(t)
		x.modelCopyJob(t, "sjb_model", x.wl1.ID)
		sweepAt(x, time.Minute)
		if j := jobState(x, "sjb_model"); j.State != routing.StorageJobFailed || j.ErrorCode != copyResultServerNotFound {
			t.Fatalf("job = %s %s", j.State, j.ErrorCode)
		}
	})
}

// addWorkloadServer adds the workload server id, online with
// workload_images and a ready image root of the host platform, like the
// rollout fixture's wl1 and wl2.
func (x *switchFixture) addWorkloadServer(t *testing.T, id, platform string) routing.AIServer {
	t.Helper()
	srv := mustCreateAIServer(t, x.e, routing.AIServer{ID: id, Name: "name-" + id, Roles: []string{routing.ServerRoleWorkload}})
	x.declare(id, AgentFeatureWorkloadRole, AgentFeatureStorageTarget, AgentFeatureWorkloadImages)
	presence := x.e.svc.agentPresence.(fakeAgentPresenceReader)
	presence.reporting[id] = true
	x.workloadTarget(id, platform)
	return srv
}

// preCopyJobs are the image copies onto serverID whose reason is pre_copy.
func (x *switchFixture) preCopyJobs(t *testing.T, serverID string) []routing.StorageJob {
	t.Helper()
	jobs, err := x.e.routes.StorageJobsByTargetKind(x.e.ctx, serverID, routing.StorageJobCopy, false, 0)
	if err != nil {
		t.Fatal(err)
	}
	return slices.DeleteFunc(jobs, func(j routing.StorageJob) bool {
		snap, ok := parseStorageSnapshot(j)
		return !ok || snap.Reason != ImageCopyReasonPreCopy
	})
}

func (x *switchFixture) preCopyPass(t *testing.T, now time.Time) {
	t.Helper()
	if err := x.e.svc.PreCopyWorkloadImages(x.e.ctx, now); err != nil {
		t.Fatal(err)
	}
}

// preCopyJobAt stores a copy job of the version imageDigest(d) onto target
// for reason, in state (with code when failed), finished at finished.
func (x *switchFixture) preCopyJobAt(t *testing.T, id, target, d, reason, state, code string, finished time.Time) {
	t.Helper()
	snap, err := json.Marshal(StorageJobSnapshot{
		ID: "spk_img2", Kind: routing.StorageKindImage, Name: testImageName, Version: "v", Reason: reason,
		Image: &AgentImageCopyDTO{IndexDigest: imageDigest(d), Platform: "linux/amd64"},
	})
	if err != nil {
		t.Fatal(err)
	}
	started := finished.Add(-time.Minute)
	j := routing.StorageJob{
		ID: id, Kind: routing.StorageJobCopy, State: state, SourceServerID: x.st.ID, TargetServerID: target,
		PackageID: "spk_img2", PackageSnapshot: string(snap), BytesTotal: 100, CreatedAt: started, StartedAt: &started,
		FinishedAt: &finished, ErrorCode: code,
	}
	if err := x.e.routes.CreateStorageJob(x.e.ctx, j); err != nil {
		t.Fatal(err)
	}
}

// TestPreCopyQueuesForOlderDefinitions: with 2.17.0 (imageDigest("9")) the
// latest ready version, each server running a definition on 2.16.1 gets one
// pre-copy of it, as the image-rollout system; a server already on 2.17.0
// gets none, and a second pass queues nothing. The delivered version stays
// held as next until a definition runs it.
func TestPreCopyQueuesForOlderDefinitions(t *testing.T) {
	x := newSwitchFixture(t)
	wl3 := x.addWorkloadServer(t, "srv_wl3", "linux-x86_64")
	x.definition(t, "wlc_a", x.wl1.ID, testImageRef("1"))
	x.definition(t, "wlc_b", x.wl1.ID, testImageRef("1"))
	x.agentDefinition(t, "wlc_c", x.wl2.ID, testImageRef("1"), nil)
	x.definition(t, "wlc_d", wl3.ID, testImageRef("9"))
	x.preCopyPass(t, x.e.now)
	for _, srv := range []routing.AIServer{x.wl1, x.wl2} {
		jobs := x.preCopyJobs(t, srv.ID)
		if len(jobs) != 1 {
			t.Fatalf("pre-copies onto %s = %+v, want one", srv.ID, jobs)
		}
		if _, digest, _ := imageCopyVersion(jobs[0]); digest != imageDigest("9") || jobs[0].InitiatedBy != "system:image-rollout" ||
			jobs[0].PackageID != "spk_img2" || jobs[0].State != routing.StorageJobRunning {
			t.Fatalf("pre-copy onto %s = %+v (digest %s)", srv.ID, jobs[0], digest)
		}
	}
	if jobs, _ := x.e.routes.StorageJobsByTargetKind(x.e.ctx, wl3.ID, routing.StorageJobCopy, false, 0); len(jobs) != 0 {
		t.Fatalf("copies onto the server on the latest version = %+v", jobs)
	}
	x.preCopyPass(t, x.e.now.Add(time.Minute))
	if a, b := x.preCopyJobs(t, x.wl1.ID), x.preCopyJobs(t, x.wl2.ID); len(a) != 1 || len(b) != 1 {
		t.Fatalf("a second pass queued more: %d, %d", len(a), len(b))
	}
	// Delivered and present: nothing new is queued, and the version is held
	// as next until a definition runs it.
	job := x.preCopyJobs(t, x.wl1.ID)[0]
	if err := x.e.routes.FinishStorageJob(x.e.ctx, job.ID, routing.StorageJobDone, x.e.now, "", "", ""); err != nil {
		t.Fatal(err)
	}
	x.entries[x.wl1.ID] = append(x.entries[x.wl1.ID], WorkloadImageEntry{Image: testImageRef("9"), State: "present"})
	x.noteCaps(x.wl1.ID)
	x.preCopyPass(t, x.e.now.Add(2*time.Minute))
	if jobs := x.preCopyJobs(t, x.wl1.ID); len(jobs) != 1 {
		t.Fatalf("pre-copies after delivery = %+v", jobs)
	}
	// With 2.17.0 no longer ready on the storage server, only the delivered
	// copy still holds it on wl1 (the pins no longer see it as the latest).
	p, err := x.e.routes.StoragePackage(x.e.ctx, "spk_img2")
	if err != nil {
		t.Fatal(err)
	}
	if err := x.e.routes.DeleteStoragePackage(x.e.ctx, p.ID); err != nil {
		t.Fatal(err)
	}
	p.State = routing.StoragePackageFailed
	if err := x.e.routes.CreateStoragePackage(x.e.ctx, p); err != nil {
		t.Fatal(err)
	}
	x.preCopyPass(t, x.e.now.Add(3*time.Minute))
	held, err := x.e.svc.heldImagesFor(x.e.ctx, x.wl1.ID)
	if err != nil || !slices.Contains(held, AgentHeldImageDTO{Image: testImageRef("9"), Reason: HeldReasonNext}) {
		t.Fatalf("held = %+v, %v", held, err)
	}
}

// queuedPreCopies counts the pre-copies onto serverID not yet ended: a
// source releases only so many at once, so some stay queued.
func (x *switchFixture) queuedPreCopies(t *testing.T, serverID string) int {
	t.Helper()
	n := 0
	for _, j := range x.preCopyJobs(t, serverID) {
		if !routing.IsTerminalStorageJobState(j.State) {
			n++
		}
	}
	return n
}

// wantQueuedPreCopies checks queuedPreCopies for each server in want.
func (x *switchFixture) wantQueuedPreCopies(t *testing.T, label string, want map[string]int) {
	t.Helper()
	for srv, n := range want {
		if got := x.queuedPreCopies(t, srv); got != n {
			t.Fatalf("%s: pre-copies queued onto %s = %d, want %d", label, srv, got, n)
		}
	}
}

// TestPreCopySkipsRefusedAndRecentFailure: a server whose verdict refuses
// the copy gets none; neither does one where a pre-copy job of the version
// failed less than an hour ago. A failure of another reason, of another
// version or an hour old does not hold a pre-copy back.
func TestPreCopySkipsRefusedAndRecentFailure(t *testing.T) {
	x := newSwitchFixture(t)
	wl3 := x.addWorkloadServer(t, "srv_wl3", "linux-x86_64")
	wl4 := x.addWorkloadServer(t, "srv_wl4", "linux-x86_64")
	for i, srv := range []string{x.wl1.ID, x.wl2.ID, wl3.ID, wl4.ID} {
		x.definition(t, "wlc_"+strconv.Itoa(i), srv, testImageRef("1"))
	}
	// wl1: the allowlist refuses the image.
	x.verdicts[x.wl1.ID] = map[string]bool{testImageName: false}
	x.noteCaps(x.wl1.ID)
	// wl2: a pre-copy job failed 30 minutes ago.
	x.preCopyJobAt(t, "sjb_fail_wl2", x.wl2.ID, "9", ImageCopyReasonPreCopy, routing.StorageJobFailed, "copy.failed", x.e.now.Add(-30*time.Minute))
	// wl3: a rollout of the version and a pre-copy of another version failed
	// recently, a pre-copy of the version an hour ago.
	x.preCopyJobAt(t, "sjb_rollout_wl3", wl3.ID, "9", ImageCopyReasonRollout, routing.StorageJobFailed, "copy.failed", x.e.now.Add(-5*time.Minute))
	x.preCopyJobAt(t, "sjb_other_wl3", wl3.ID, "1", ImageCopyReasonPreCopy, routing.StorageJobFailed, "copy.failed", x.e.now.Add(-5*time.Minute))
	x.preCopyJobAt(t, "sjb_old_wl3", wl3.ID, "9", ImageCopyReasonPreCopy, routing.StorageJobFailed, "copy.failed", x.e.now.Add(-2*time.Hour))
	x.preCopyPass(t, x.e.now)
	x.wantQueuedPreCopies(t, "now", map[string]int{x.wl1.ID: 0, x.wl2.ID: 0, wl3.ID: 1, wl4.ID: 1})
	// An hour after the failure, wl2 gets its copy; the refusal stays.
	x.preCopyPass(t, x.e.now.Add(time.Hour))
	x.wantQueuedPreCopies(t, "an hour later", map[string]int{x.wl1.ID: 0, x.wl2.ID: 1})
}

// TestPreCopyDeliversOnce: a version a copy (of any reason) delivered is
// never pre-copied again onto that server (spec §5.10): not when the agent
// reports its import failed, however long ago, and not when the agent no
// longer reports it or reports it missing (the drift self-heal's, within
// its bound).
func TestPreCopyDeliversOnce(t *testing.T) {
	x := newSwitchFixture(t)
	wl3 := x.addWorkloadServer(t, "srv_wl3", "linux-x86_64")
	for i, srv := range []string{x.wl1.ID, x.wl2.ID, wl3.ID} {
		x.definition(t, "wlc_"+strconv.Itoa(i), srv, testImageRef("1"))
	}
	// wl1: a switch copy was delivered three hours ago; its import failed.
	x.preCopyJobAt(t, "sjb_import_wl1", x.wl1.ID, "9", ImageCopyReasonSwitch, routing.StorageJobDone, "", x.e.now.Add(-3*time.Hour))
	x.entries[x.wl1.ID] = []WorkloadImageEntry{{Image: testImageRef("9"), State: "failed", Code: "image.import_mismatch"}}
	x.noteCaps(x.wl1.ID)
	// wl2: a pre-copy was delivered ten minutes ago; the agent's sample since
	// does not report it.
	x.preCopyJobAt(t, "sjb_gone_wl2", x.wl2.ID, "9", ImageCopyReasonPreCopy, routing.StorageJobDone, "", x.e.now.Add(-10*time.Minute))
	x.noteCaps(x.wl2.ID)
	// wl3: a pre-copy was delivered; the agent reports it missing.
	x.preCopyJobAt(t, "sjb_missing_wl3", wl3.ID, "9", ImageCopyReasonPreCopy, routing.StorageJobDone, "", x.e.now.Add(-10*time.Minute))
	x.entries[wl3.ID] = []WorkloadImageEntry{{Image: testImageRef("9"), State: "missing"}}
	x.noteCaps(wl3.ID)
	for _, at := range []time.Time{x.e.now, x.e.now.Add(25 * time.Hour)} {
		x.preCopyPass(t, at)
		x.wantQueuedPreCopies(t, at.String(), map[string]int{x.wl1.ID: 0, x.wl2.ID: 0, wl3.ID: 0})
	}
}

// TestPreCopySkipsActiveCopy: a manual rollout of the version on its way to
// a server stands in for the pre-copy there.
func TestPreCopySkipsActiveCopy(t *testing.T) {
	x := newSwitchFixture(t)
	x.definition(t, "wlc_a", x.wl1.ID, testImageRef("1"))
	x.definition(t, "wlc_b", x.wl2.ID, testImageRef("1"))
	x.imageCopyJob(t, "sjb_manual_wl1", x.wl1.ID, imageDigest("9"), routing.StorageJobRunning, "", x.e.now)
	x.preCopyPass(t, x.e.now)
	x.wantQueuedPreCopies(t, "with a manual copy", map[string]int{x.wl1.ID: 0, x.wl2.ID: 1})
}

// TestPreCopyNeedsBothModules: with the workload or the storage module off,
// the pass queues nothing.
func TestPreCopyNeedsBothModules(t *testing.T) {
	for _, off := range []string{"workload", "storage"} {
		x := newSwitchFixture(t)
		x.definition(t, "wlc_a", x.wl1.ID, testImageRef("1"))
		if off == "workload" {
			setWorkloadModule(t, x.e.svc, false)
		} else {
			setStorageModules(t, x.e.svc, false, false)
		}
		x.preCopyPass(t, x.e.now)
		if jobs, _ := x.e.routes.StorageJobsByTargetKind(x.e.ctx, x.wl1.ID, routing.StorageJobCopy, false, 0); len(jobs) != 0 {
			t.Fatalf("%s module off: copies = %+v", off, jobs)
		}
	}
}

// TestPreCopyIgnoresRegistryDefinitions: a definition on a registry image
// takes no part, even one naming the digest of an older catalog version;
// nor does a catalog reference of a name the catalog does not know.
func TestPreCopyIgnoresRegistryDefinitions(t *testing.T) {
	x := newSwitchFixture(t)
	x.definition(t, "wlc_reg", x.wl1.ID, "registry.example/"+testImageName+"@"+imageDigest("1"))
	x.definition(t, "wlc_unknown", x.wl2.ID, routing.ImageReference("other-image", imageDigest("1")))
	x.preCopyPass(t, x.e.now)
	for _, srv := range []string{x.wl1.ID, x.wl2.ID} {
		if jobs, _ := x.e.routes.StorageJobsByTargetKind(x.e.ctx, srv, routing.StorageJobCopy, false, 0); len(jobs) != 0 {
			t.Fatalf("copies onto %s = %+v", srv, jobs)
		}
	}
}

// TestImageCopyCancelByWorkloadAdmin: an admin of a workload server who
// holds no storage right may cancel an image copy onto their server (the
// workload right is the target's right for an image copy, spec §5.11); a
// stranger may not (final review A-M2).
func TestImageCopyCancelByWorkloadAdmin(t *testing.T) {
	x := newRolloutFixture(t)
	if err := x.e.routes.SetServerOwners(x.e.ctx, x.wl1.ID, []string{"usr_owner", "usr_wladmin"}); err != nil {
		t.Fatal(err)
	}
	x.imageCopyJob(t, "sjb_cancel", x.wl1.ID, imageDigest("1"), routing.StorageJobQueued, "", x.e.now)
	if err := x.e.svc.CancelStorageJob(x.e.ctx, token("usr_stranger"), "sjb_cancel"); err == nil {
		t.Fatal("a stranger cancelled the copy")
	}
	if err := x.e.svc.CancelStorageJob(x.e.ctx, token("usr_wladmin"), "sjb_cancel"); err != nil {
		t.Fatalf("cancel by the workload admin = %v", err)
	}
	if j, err := x.e.routes.StorageJob(x.e.ctx, "sjb_cancel"); err != nil || j.State != routing.StorageJobCancelled {
		t.Fatalf("job = %+v, %v", j, err)
	}
}
