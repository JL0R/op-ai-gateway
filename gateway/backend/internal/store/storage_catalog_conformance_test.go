// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package store

import (
	"context"
	"errors"
	"op-ai-gateway/internal/routing"
	"reflect"
	"strings"
	"testing"
	"time"
)

func storageTestServer(ctx context.Context, t *testing.T, s routing.Store, id string, now time.Time) {
	t.Helper()
	srv := routing.AIServer{
		ID: id, Name: id, Domain: id + ".example.test", Provider: routing.ProviderVLLM, Endpoint: "http://" + id + ":8000",
		Status: routing.ServerStatusActive, HealthStatus: routing.HealthHealthy,
		Roles: []string{routing.ServerRoleStorage}, CreatedAt: now, UpdatedAt: now,
	}
	if err := s.CreateAIServer(ctx, srv); err != nil {
		t.Fatalf("create server %s: %v", id, err)
	}
}

func storageTestPackage(id, serverID string, now time.Time) routing.StoragePackage {
	return routing.StoragePackage{
		ID: id, ServerID: serverID, Kind: routing.StorageKindModel, Category: "chat", Name: "qwen", Version: "q4",
		Source: "upload", State: routing.StoragePackageIngesting, CreatedBy: "usr_a", CreatedAt: now, UpdatedAt: now,
	}
}

func TestConformanceStoragePackageLifecycle(t *testing.T) {
	now := time.Date(2026, 12, 7, 12, 0, 0, 0, time.UTC)
	forEachRoutingStore(t, func(t *testing.T, s routing.Store) {
		ctx := context.Background()
		storageTestServer(ctx, t, s, "srv_a", now)
		pkg := storageTestPackage("pkg_1", "srv_a", now)
		if err := s.CreateStoragePackage(ctx, pkg); err != nil {
			t.Fatalf("create: %v", err)
		}
		dup := storageTestPackage("pkg_2", "srv_a", now)
		if err := s.CreateStoragePackage(ctx, dup); !errors.Is(err, routing.ErrStoragePackageExists) {
			t.Fatalf("duplicate key = %v, want ErrStoragePackageExists", err)
		}
		if _, err := s.StoragePackage(ctx, "pkg_nope"); !errors.Is(err, routing.ErrStoragePackageNotFound) {
			t.Fatalf("unknown package = %v", err)
		}
		files := []routing.StoragePackageFile{
			{RelPath: "z/last.gguf", Size: 3, SHA256: "bb"},
			{RelPath: "a/first.gguf", Size: 200 << 30, SHA256: "aa", HFPath: "a/first.gguf"},
		}
		if err := s.SetStoragePackageReady(ctx, "pkg_1", routing.StoragePackageContent{Files: files, EntriesJSON: `[{"p":"a"}]`, DescriptorJSON: `{"platform":"linux-x86_64"}`, Platform: "linux-x86_64", SizeBytes: 200<<30 + 3, UnpackedBytes: 200<<30 + 3}); err != nil {
			t.Fatalf("ready: %v", err)
		}
		got, err := s.StoragePackage(ctx, "pkg_1")
		if err != nil {
			t.Fatal(err)
		}
		if got.State != routing.StoragePackageReady || got.SizeBytes != 200<<30+3 || got.UnpackedBytes != 200<<30+3 || got.EntriesJSON != `[{"p":"a"}]` || got.DescriptorJSON != `{"platform":"linux-x86_64"}` || got.Platform != "linux-x86_64" {
			t.Fatalf("ready package = %+v", got)
		}
		wantFiles := []routing.StoragePackageFile{files[1], files[0]}
		// Byte-order collation vector: '-' < '.' < '/' on every driver.
		coll := storageTestPackage("pkg_coll", "srv_a", now)
		coll.Name = "coll"
		if err := s.CreateStoragePackage(ctx, coll); err != nil {
			t.Fatal(err)
		}
		collFiles := []routing.StoragePackageFile{{RelPath: "a/b"}, {RelPath: "a.b"}, {RelPath: "a-b"}}
		if err := s.SetStoragePackageReady(ctx, "pkg_coll", routing.StoragePackageContent{Files: collFiles}); err != nil {
			t.Fatal(err)
		}
		gc, _ := s.StoragePackage(ctx, "pkg_coll")
		if len(gc.Files) != 3 || gc.Files[0].RelPath != "a-b" || gc.Files[1].RelPath != "a.b" || gc.Files[2].RelPath != "a/b" {
			t.Fatalf("collation order = %+v", gc.Files)
		}
		if err := s.DeleteStoragePackage(ctx, "pkg_coll"); err != nil {
			t.Fatal(err)
		}
		if !reflect.DeepEqual(got.Files, wantFiles) {
			t.Fatalf("files = %+v, want %+v", got.Files, wantFiles)
		}
		// Ready replaces the file set.
		if err := s.SetStoragePackageReady(ctx, "pkg_1", routing.StoragePackageContent{Files: files[:1], SizeBytes: 1, UnpackedBytes: 1}); err != nil {
			t.Fatal(err)
		}
		got, _ = s.StoragePackage(ctx, "pkg_1")
		if len(got.Files) != 1 || got.Files[0].RelPath != "z/last.gguf" {
			t.Fatalf("replaced files = %+v", got.Files)
		}
		if err := s.SetStoragePackageState(ctx, "pkg_1", routing.StoragePackageMissing, "gone"); err != nil {
			t.Fatal(err)
		}
		got, _ = s.StoragePackage(ctx, "pkg_1")
		if got.State != routing.StoragePackageMissing || got.Error != "gone" {
			t.Fatalf("state = %q/%q", got.State, got.Error)
		}
		if err := s.SetStoragePackageState(ctx, "pkg_nope", "ready", ""); !errors.Is(err, routing.ErrStoragePackageNotFound) {
			t.Fatalf("state on unknown = %v", err)
		}
		list, err := s.StoragePackagesByServer(ctx, "srv_a")
		if err != nil || len(list) != 1 || len(list[0].Files) != 1 {
			t.Fatalf("by server = %+v, %v", list, err)
		}
		if err := s.DeleteStoragePackage(ctx, "pkg_1"); err != nil {
			t.Fatal(err)
		}
		if _, err := s.StoragePackage(ctx, "pkg_1"); !errors.Is(err, routing.ErrStoragePackageNotFound) {
			t.Fatalf("after delete = %v", err)
		}
		if err := s.DeleteStoragePackage(ctx, "pkg_1"); !errors.Is(err, routing.ErrStoragePackageNotFound) {
			t.Fatalf("second delete = %v", err)
		}
		// The key is free again, and the old files are gone.
		if err := s.CreateStoragePackage(ctx, storageTestPackage("pkg_3", "srv_a", now)); err != nil {
			t.Fatalf("recreate: %v", err)
		}
		again, _ := s.StoragePackage(ctx, "pkg_3")
		if len(again.Files) != 0 {
			t.Fatalf("files leaked into a new package: %+v", again.Files)
		}
	})
}

func TestConformanceStorageJobTransitions(t *testing.T) {
	now := time.Date(2026, 12, 7, 12, 0, 0, 0, time.UTC)
	forEachRoutingStore(t, func(t *testing.T, s routing.Store) {
		ctx := context.Background()
		mk := func(id, src, dst string, at time.Time) routing.StorageJob {
			return routing.StorageJob{
				ID: id, Kind: routing.StorageJobUpload, State: routing.StorageJobQueued, InitiatedBy: "usr_a",
				SourceServerID: src, TargetServerID: dst, PackageID: "pkg_x", PackageSnapshot: `{"name":"x"}`,
				SecretSealed: "sealed", BytesTotal: 200 << 30, CreatedAt: at,
			}
		}
		if err := s.CreateStorageJob(ctx, mk("job_1", "srv_a", "", now)); err != nil {
			t.Fatal(err)
		}
		if _, err := s.StorageJob(ctx, "job_nope"); !errors.Is(err, routing.ErrStorageJobNotFound) {
			t.Fatalf("unknown job = %v", err)
		}
		got, err := s.StorageJob(ctx, "job_1")
		if err != nil {
			t.Fatal(err)
		}
		if got.BytesTotal != 200<<30 || got.StartedAt != nil || got.FinishedAt != nil || got.ExpiresAt != nil || got.SecretSealed != "sealed" {
			t.Fatalf("queued job = %+v", got)
		}
		// finish from queued is allowed (non-terminal), start is queued-only.
		exp := now.Add(time.Hour)
		if err := s.StartStorageJob(ctx, "job_1", now.Add(time.Second), &exp); err != nil {
			t.Fatal(err)
		}
		got, _ = s.StorageJob(ctx, "job_1")
		if got.State != routing.StorageJobRunning || got.StartedAt == nil || !got.StartedAt.Equal(now.Add(time.Second)) || got.ExpiresAt == nil || !got.ExpiresAt.Equal(exp) {
			t.Fatalf("running job = %+v", got)
		}
		if err := s.StartStorageJob(ctx, "job_1", now, nil); !errors.Is(err, routing.ErrStorageJobNotQueued) {
			t.Fatalf("second start = %v, want ErrStorageJobNotQueued", err)
		}
		if err := s.StartStorageJob(ctx, "job_nope", now, nil); !errors.Is(err, routing.ErrStorageJobNotFound) {
			t.Fatalf("start unknown = %v, want ErrStorageJobNotFound", err)
		}
		if err := s.FinishStorageJob(ctx, "job_1", routing.StorageJobRunning, now, "", "", ""); err == nil {
			t.Fatal("finish with a non-terminal state succeeded")
		}
		if got, _ := s.StorageJob(ctx, "job_1"); got.State != routing.StorageJobRunning {
			t.Fatalf("rejected finish changed state to %q", got.State)
		}
		if err := s.SetStorageJobSecret(ctx, "job_1", "sealed2"); err != nil {
			t.Fatal(err)
		}
		if err := s.SetStorageJobSecret(ctx, "job_nope", "x"); !errors.Is(err, routing.ErrStorageJobNotFound) {
			t.Fatalf("secret on unknown = %v", err)
		}
		if err := s.FinishStorageJob(ctx, "job_1", routing.StorageJobDone, now.Add(time.Minute), "", "", `{"ok":true}`); err != nil {
			t.Fatal(err)
		}
		got, _ = s.StorageJob(ctx, "job_1")
		if got.State != routing.StorageJobDone || got.SecretSealed != "" || got.FinishedAt == nil || got.ResultJSON != `{"ok":true}` {
			t.Fatalf("finished job = %+v", got)
		}
		if err := s.FinishStorageJob(ctx, "job_1", routing.StorageJobFailed, now, "x", "y", ""); !errors.Is(err, routing.ErrStorageJobFinished) {
			t.Fatalf("second finish = %v", err)
		}
		if err := s.StartStorageJob(ctx, "job_1", now, nil); !errors.Is(err, routing.ErrStorageJobNotQueued) {
			t.Fatalf("start after finish = %v, want ErrStorageJobNotQueued", err)
		}
		// Finishing straight from queued is allowed.
		if err := s.CreateStorageJob(ctx, mk("job_q", "srv_q", "", now)); err != nil {
			t.Fatal(err)
		}
		if err := s.FinishStorageJob(ctx, "job_q", routing.StorageJobCancelled, now, "cancelled", "by user", ""); err != nil {
			t.Fatalf("finish from queued: %v", err)
		}
		if q, _ := s.StorageJob(ctx, "job_q"); q.State != routing.StorageJobCancelled || q.SecretSealed != "" || q.ErrorCode != "cancelled" {
			t.Fatalf("cancelled queued job = %+v", q)
		}
		if err := s.FinishStorageJob(ctx, "job_nope", routing.StorageJobFailed, now, "", "", ""); !errors.Is(err, routing.ErrStorageJobNotFound) {
			t.Fatalf("finish unknown = %v", err)
		}

		// Listing: source or target, newest first, active filter, limit.
		if err := s.CreateStorageJob(ctx, mk("job_2", "srv_b", "srv_a", now.Add(time.Minute))); err != nil {
			t.Fatal(err)
		}
		if err := s.CreateStorageJob(ctx, mk("job_3", "srv_a", "srv_b", now.Add(2*time.Minute))); err != nil {
			t.Fatal(err)
		}
		if err := s.CreateStorageJob(ctx, mk("job_4", "srv_c", "", now.Add(3*time.Minute))); err != nil {
			t.Fatal(err)
		}
		if err := s.StartStorageJob(ctx, "job_3", now.Add(3*time.Minute), nil); err != nil {
			t.Fatal(err)
		}
		ids := func(jobs []routing.StorageJob) []string {
			out := []string{}
			for _, j := range jobs {
				out = append(out, j.ID)
			}
			return out
		}
		all, err := s.StorageJobsByServer(ctx, "srv_a", false, 10)
		if err != nil || !reflect.DeepEqual(ids(all), []string{"job_3", "job_2", "job_1"}) {
			t.Fatalf("all = %v, %v", ids(all), err)
		}
		act, _ := s.StorageJobsByServer(ctx, "srv_a", true, 10)
		if !reflect.DeepEqual(ids(act), []string{"job_3", "job_2"}) {
			t.Fatalf("active = %v", ids(act))
		}
		lim, _ := s.StorageJobsByServer(ctx, "srv_a", false, 1)
		if !reflect.DeepEqual(ids(lim), []string{"job_3"}) {
			t.Fatalf("limit = %v", ids(lim))
		}
		// By source: only the jobs srv_a is the source of (job_2 targets it),
		// the limit applies after that filter.
		bySrc, err := s.StorageJobsBySource(ctx, "srv_a", false, 10)
		if err != nil || !reflect.DeepEqual(ids(bySrc), []string{"job_3", "job_1"}) {
			t.Fatalf("by source = %v, %v", ids(bySrc), err)
		}
		bySrcActive, _ := s.StorageJobsBySource(ctx, "srv_a", true, 10)
		if !reflect.DeepEqual(ids(bySrcActive), []string{"job_3"}) {
			t.Fatalf("active by source = %v", ids(bySrcActive))
		}
		bySrcLim, _ := s.StorageJobsBySource(ctx, "srv_b", false, 1)
		if !reflect.DeepEqual(ids(bySrcLim), []string{"job_2"}) {
			t.Fatalf("limited by source = %v", ids(bySrcLim))
		}
		if none, err := s.StorageJobsBySource(ctx, "", false, 10); err != nil || len(none) != 0 {
			t.Fatalf("by empty source = %v, %v", ids(none), err)
		}
		// Copy jobs by target: only kind copy, only that target.
		cp := mk("job_cp", "srv_c", "srv_a", now.Add(4*time.Minute))
		cp.Kind = routing.StorageJobCopy
		cp2 := mk("job_cp2", "srv_c", "srv_a", now.Add(5*time.Minute))
		cp2.Kind = routing.StorageJobCopy
		cpOther := mk("job_cp3", "srv_c", "srv_b", now.Add(6*time.Minute))
		cpOther.Kind = routing.StorageJobCopy
		for _, j := range []routing.StorageJob{cp, cp2, cpOther} {
			if err := s.CreateStorageJob(ctx, j); err != nil {
				t.Fatal(err)
			}
		}
		if err := s.FinishStorageJob(ctx, "job_cp", routing.StorageJobFailed, now.Add(7*time.Minute), "x", "", ""); err != nil {
			t.Fatal(err)
		}
		byTarget, err := s.StorageCopyJobsByTarget(ctx, "srv_a", false, 10)
		if err != nil || !reflect.DeepEqual(ids(byTarget), []string{"job_cp2", "job_cp"}) {
			t.Fatalf("copies by target = %v, %v", ids(byTarget), err)
		}
		byTargetActive, _ := s.StorageCopyJobsByTarget(ctx, "srv_a", true, 10)
		if !reflect.DeepEqual(ids(byTargetActive), []string{"job_cp2"}) {
			t.Fatalf("active copies by target = %v", ids(byTargetActive))
		}
		byTargetLim, _ := s.StorageCopyJobsByTarget(ctx, "srv_a", false, 1)
		if !reflect.DeepEqual(ids(byTargetLim), []string{"job_cp2"}) {
			t.Fatalf("limited copies by target = %v", ids(byTargetLim))
		}
		if none, err := s.StorageCopyJobsByTarget(ctx, "srv_c", false, 10); err != nil || len(none) != 0 {
			t.Fatalf("copies targeting the source = %v, %v", ids(none), err)
		}
		running, err := s.ActiveStorageJobs(ctx)
		if err != nil || len(running) != 3+2 {
			t.Fatalf("active jobs = %v, %v", ids(running), err)
		}
	})
}

func TestConformanceTransferCapabilities(t *testing.T) {
	now := time.Date(2026, 12, 7, 12, 0, 0, 0, time.UTC)
	forEachRoutingStore(t, func(t *testing.T, s routing.Store) {
		ctx := context.Background()
		storageTestServer(ctx, t, s, "srv_a", now)
		if _, ok, err := s.TransferCapabilities(ctx, "srv_a"); err != nil || ok {
			t.Fatalf("empty = %v, %v", ok, err)
		}
		st, in := `{"s":1}`, `{"i":1}`
		// An unknown server is ErrNotFound in every driver (the SQL foreign
		// key, the memory store's server check) and stores nothing.
		if err := s.UpsertTransferCapabilities(ctx, "srv_nope", &st, &in, nil, nil, now); !errors.Is(err, ErrNotFound) {
			t.Fatalf("unknown server: err=%v, want ErrNotFound", err)
		}
		if _, ok, err := s.TransferCapabilities(ctx, "srv_nope"); err != nil || ok {
			t.Fatalf("unknown server stored: %v, %v", ok, err)
		}
		if err := s.UpsertTransferCapabilities(ctx, "srv_a", &st, nil, nil, nil, now); err != nil {
			t.Fatal(err)
		}
		got, ok, err := s.TransferCapabilities(ctx, "srv_a")
		if err != nil || !ok || got.StorageJSON != st || got.InstallJSON != "" {
			t.Fatalf("after storage = %+v, %v, %v", got, ok, err)
		}
		if err := s.UpsertTransferCapabilities(ctx, "srv_a", nil, &in, nil, nil, now.Add(time.Minute)); err != nil {
			t.Fatal(err)
		}
		got, _, _ = s.TransferCapabilities(ctx, "srv_a")
		if got.StorageJSON != st || got.InstallJSON != in || !got.UpdatedAt.Equal(now.Add(time.Minute)) {
			t.Fatalf("after install = %+v", got)
		}
	})
}

func TestConformanceStorageCascadeOnServerDelete(t *testing.T) {
	now := time.Date(2026, 12, 7, 12, 0, 0, 0, time.UTC)
	forEachRoutingStore(t, func(t *testing.T, s routing.Store) {
		ctx := context.Background()
		storageTestServer(ctx, t, s, "srv_a", now)
		if err := s.CreateStoragePackage(ctx, storageTestPackage("pkg_1", "srv_a", now)); err != nil {
			t.Fatal(err)
		}
		if err := s.SetStoragePackageReady(ctx, "pkg_1", routing.StoragePackageContent{Files: []routing.StoragePackageFile{{RelPath: "a", Size: 1, SHA256: "x"}}, SizeBytes: 1, UnpackedBytes: 1}); err != nil {
			t.Fatal(err)
		}
		st := "{}"
		if err := s.UpsertTransferCapabilities(ctx, "srv_a", &st, &st, nil, nil, now); err != nil {
			t.Fatal(err)
		}
		if err := s.CreateStorageJob(ctx, routing.StorageJob{ID: "job_1", Kind: routing.StorageJobUpload, State: routing.StorageJobQueued, SourceServerID: "srv_a", PackageID: "pkg_1", CreatedAt: now}); err != nil {
			t.Fatal(err)
		}
		if err := s.DeleteAIServer(ctx, "srv_a"); err != nil {
			t.Fatal(err)
		}
		if _, err := s.StoragePackage(ctx, "pkg_1"); !errors.Is(err, routing.ErrStoragePackageNotFound) {
			t.Fatalf("package survived = %v", err)
		}
		if list, _ := s.StoragePackagesByServer(ctx, "srv_a"); len(list) != 0 {
			t.Fatalf("packages survived: %+v", list)
		}
		if _, ok, _ := s.TransferCapabilities(ctx, "srv_a"); ok {
			t.Fatal("capabilities survived")
		}
		if _, err := s.StorageJob(ctx, "job_1"); err != nil {
			t.Fatalf("job history lost: %v", err)
		}
	})
}

func TestConformanceStorageCopyJobsFinishedSince(t *testing.T) {
	now := time.Date(2026, 12, 7, 12, 0, 0, 0, time.UTC)
	forEachRoutingStore(t, func(t *testing.T, s routing.Store) {
		ctx := context.Background()
		since := now.Add(-24 * time.Hour)
		// mk creates a job of kind, optionally started, and finishes it at fin
		// when fin is non-zero.
		mk := func(id, kind string, started bool, fin time.Time) {
			t.Helper()
			j := routing.StorageJob{
				ID: id, Kind: kind, State: routing.StorageJobQueued, SourceServerID: "srv_a", TargetServerID: "srv_b",
				PackageSnapshot: `{"big":"x"}`, SecretSealed: "sealed", CreatedAt: now.Add(-48 * time.Hour),
			}
			if err := s.CreateStorageJob(ctx, j); err != nil {
				t.Fatal(err)
			}
			if started {
				if err := s.StartStorageJob(ctx, id, now.Add(-47*time.Hour), nil); err != nil {
					t.Fatal(err)
				}
			}
			if !fin.IsZero() {
				if err := s.FinishStorageJob(ctx, id, routing.StorageJobDone, fin, "", "", `{"r":1}`); err != nil {
					t.Fatal(err)
				}
			}
		}
		mk("at_boundary", routing.StorageJobCopy, true, since)
		mk("inside", routing.StorageJobCopy, true, since.Add(time.Hour))
		mk("before", routing.StorageJobCopy, true, since.Add(-time.Second))
		mk("never_started", routing.StorageJobCopy, false, since.Add(time.Hour))
		mk("upload", routing.StorageJobUpload, true, since.Add(time.Hour))
		mk("running", routing.StorageJobCopy, true, time.Time{})
		mk("queued", routing.StorageJobCopy, false, time.Time{})

		got, err := s.StorageCopyJobsFinishedSince(ctx, since)
		if err != nil {
			t.Fatal(err)
		}
		var ids []string
		for _, j := range got {
			ids = append(ids, j.ID)
			if j.Kind != routing.StorageJobCopy || j.State != routing.StorageJobDone || j.SourceServerID != "srv_a" || j.TargetServerID != "srv_b" ||
				j.StartedAt == nil || j.FinishedAt == nil || j.PackageSnapshot != "" || j.ResultJSON != "" || j.SecretSealed != "" {
				t.Fatalf("job = %+v", j)
			}
		}
		if !reflect.DeepEqual(ids, []string{"at_boundary", "inside"}) {
			t.Fatalf("ids = %v, want [at_boundary inside] (oldest finish first)", ids)
		}
		if got[0].FinishedAt == nil || !got[0].FinishedAt.Equal(since) {
			t.Fatalf("finished_at = %v", got[0].FinishedAt)
		}
	})
}

// TestConformanceStorageCatalogJobInstallTarget pins migration 131 on every
// backend: a job keeps its install target (empty reads back as native), and
// a copy outcome keeps its script log and snapshot digest; the plain finish
// stores neither.
func TestConformanceStorageCatalogJobInstallTarget(t *testing.T) {
	now := time.Date(2026, 12, 9, 12, 0, 0, 0, time.UTC)
	forEachRoutingStore(t, func(t *testing.T, s routing.Store) {
		ctx := context.Background()
		mk := func(id, target string) routing.StorageJob {
			return routing.StorageJob{
				ID: id, Kind: routing.StorageJobCopy, State: routing.StorageJobRunning, SourceServerID: "srv_s", TargetServerID: "srv_t",
				PackageID: "pkg_x", PackageSnapshot: `{}`, InstallTarget: target, CreatedAt: now,
			}
		}
		for _, j := range []routing.StorageJob{mk("job_w", "wsl:Ubuntu-24.04"), mk("job_n", ""), mk("job_p", "native")} {
			if err := s.CreateStorageJob(ctx, j); err != nil {
				t.Fatal(err)
			}
		}
		for id, want := range map[string]string{"job_w": "wsl:Ubuntu-24.04", "job_n": "native", "job_p": "native"} {
			if got, err := s.StorageJob(ctx, id); err != nil || got.InstallTarget != want || got.ScriptLog != "" || got.SnapshotDigest != "" {
				t.Fatalf("%s = %+v, %v", id, got, err)
			}
		}
		active, err := s.ActiveStorageJobs(ctx)
		if err != nil || len(active) != 3 {
			t.Fatalf("active = %+v, %v", active, err)
		}
		for _, j := range active {
			if j.ID == "job_w" && j.InstallTarget != "wsl:Ubuntu-24.04" {
				t.Fatalf("listed = %+v", j)
			}
		}
		log := "step 1\nstep 2 ✓\n"
		if err := s.FinishStorageCopyJob(ctx, "job_w", routing.StorageJobOutcome{State: routing.StorageJobFailed, At: now, ErrorCode: "install.script_failed", ErrorMessage: "the script failed", ScriptLog: log}); err != nil {
			t.Fatal(err)
		}
		if err := s.FinishStorageCopyJob(ctx, "job_n", routing.StorageJobOutcome{State: routing.StorageJobDone, At: now, ResultJSON: `{"path":"/x"}`, SnapshotDigest: "ab12"}); err != nil {
			t.Fatal(err)
		}
		if err := s.FinishStorageCopyJob(ctx, "job_n", routing.StorageJobOutcome{State: routing.StorageJobDone, At: now, ScriptLog: "again"}); !errors.Is(err, routing.ErrStorageJobFinished) {
			t.Fatalf("second finish = %v", err)
		}
		if err := s.FinishStorageCopyJob(ctx, "job_nope", routing.StorageJobOutcome{State: routing.StorageJobDone, At: now}); !errors.Is(err, routing.ErrStorageJobNotFound) {
			t.Fatalf("unknown = %v", err)
		}
		if err := s.FinishStorageJob(ctx, "job_p", routing.StorageJobCancelled, now, "", "", ""); err != nil {
			t.Fatal(err)
		}
		w, _ := s.StorageJob(ctx, "job_w")
		n, _ := s.StorageJob(ctx, "job_n")
		p, _ := s.StorageJob(ctx, "job_p")
		if w.State != routing.StorageJobFailed || w.ScriptLog != log || w.SnapshotDigest != "" || w.ErrorCode != "install.script_failed" {
			t.Fatalf("failed = %+v", w)
		}
		if n.State != routing.StorageJobDone || n.SnapshotDigest != "ab12" || n.ScriptLog != "" || n.ResultJSON != `{"path":"/x"}` {
			t.Fatalf("done = %+v", n)
		}
		if p.State != routing.StorageJobCancelled || p.ScriptLog != "" || p.SnapshotDigest != "" {
			t.Fatalf("cancelled = %+v", p)
		}
		byTarget, err := s.StorageCopyJobsByTarget(ctx, "srv_t", false, 0)
		if err != nil || len(byTarget) != 3 {
			t.Fatalf("by target = %+v, %v", byTarget, err)
		}
		for _, j := range byTarget {
			if j.ID == "job_w" && (j.ScriptLog != log || j.InstallTarget != "wsl:Ubuntu-24.04") {
				t.Fatalf("listed = %+v", j)
			}
		}
	})
}

func TestStorageCatalogVariantKey(t *testing.T) {
	now := time.Date(2026, 12, 15, 12, 0, 0, 0, time.UTC)
	forEachRoutingStore(t, func(t *testing.T, s routing.Store) {
		ctx := context.Background()
		storageTestServer(ctx, t, s, "srv_a", now)
		binary := func(id, variant, platform string) routing.StoragePackage {
			p := storageTestPackage(id, "srv_a", now)
			p.Kind, p.Category, p.Name, p.Version = routing.StorageKindBinary, "", "llama", "b13335"
			p.Variant, p.Platform = variant, platform
			return p
		}
		model := func(id, variant string) routing.StoragePackage {
			p := storageTestPackage(id, "srv_a", now)
			p.Name, p.Version, p.Variant = "qwen", "abc123def456", variant
			return p
		}
		for _, p := range []routing.StoragePackage{
			binary("pkg_cuda", "cuda-12.4", "linux-x86_64"),
			binary("pkg_vulkan", "vulkan", "linux-x86_64"),
			binary("pkg_cuda_win", "cuda-12.4", "windows-x86_64"),
			model("pkg_q8", "Q8_0"),
			model("pkg_bf16", "BF16"),
		} {
			if err := s.CreateStoragePackage(ctx, p); err != nil {
				t.Fatalf("create %s: %v", p.ID, err)
			}
		}
		if err := s.CreateStoragePackage(ctx, binary("pkg_cuda_dup", "cuda-12.4", "linux-x86_64")); !errors.Is(err, routing.ErrStoragePackageExists) {
			t.Fatalf("duplicate variant+platform = %v, want ErrStoragePackageExists", err)
		}
		if err := s.CreateStoragePackage(ctx, model("pkg_q8_dup", "Q8_0")); !errors.Is(err, routing.ErrStoragePackageExists) {
			t.Fatalf("duplicate model variant = %v, want ErrStoragePackageExists", err)
		}
		got, err := s.StoragePackage(ctx, "pkg_vulkan")
		if err != nil {
			t.Fatal(err)
		}
		if got.Variant != "vulkan" {
			t.Fatalf("variant = %q, want vulkan", got.Variant)
		}
	})
}

func TestStorageCatalogUnsetAndSetVariantCoexist(t *testing.T) {
	now := time.Date(2026, 12, 15, 12, 0, 0, 0, time.UTC)
	forEachRoutingStore(t, func(t *testing.T, s routing.Store) {
		ctx := context.Background()
		storageTestServer(ctx, t, s, "srv_a", now)
		for _, c := range []struct{ id, variant string }{{"pkg_plain", ""}, {"pkg_vk", "vulkan"}} {
			p := storageTestPackage(c.id, "srv_a", now)
			p.Variant = c.variant
			if err := s.CreateStoragePackage(ctx, p); err != nil {
				t.Fatalf("create %s: %v", c.id, err)
			}
		}
	})
}

func TestStoragePackageReadyPlatformCollision(t *testing.T) {
	now := time.Date(2026, 12, 15, 12, 0, 0, 0, time.UTC)
	forEachRoutingStore(t, func(t *testing.T, s routing.Store) {
		ctx := context.Background()
		storageTestServer(ctx, t, s, "srv_a", now)
		binary := func(id, platform string) routing.StoragePackage {
			p := storageTestPackage(id, "srv_a", now)
			p.Kind, p.Category, p.Name, p.Version, p.Platform = routing.StorageKindBinary, "", "llama", "b1", platform
			return p
		}
		if err := s.CreateStoragePackage(ctx, binary("pkg_taken", "linux-x86_64")); err != nil {
			t.Fatal(err)
		}
		if err := s.CreateStoragePackage(ctx, binary("pkg_new", "")); err != nil {
			t.Fatal(err)
		}
		err := s.SetStoragePackageReady(ctx, "pkg_new", routing.StoragePackageContent{Platform: "linux-x86_64"})
		if !errors.Is(err, routing.ErrStoragePackageExists) {
			t.Fatalf("ready onto a taken key = %v, want ErrStoragePackageExists", err)
		}
		got, err := s.StoragePackage(ctx, "pkg_new")
		if err != nil || got.State != routing.StoragePackageIngesting || got.Platform != "" {
			t.Fatalf("package after the refused ready = %+v, %v", got, err)
		}
		if err := s.SetStoragePackageReady(ctx, "pkg_new", routing.StoragePackageContent{Platform: "darwin-arm64"}); err != nil {
			t.Fatalf("ready onto a free key: %v", err)
		}
	})
}

// sharedTestPackage creates a ready package on srv_a; shared marks it as an
// explicit shared package.
func sharedTestPackage(ctx context.Context, t *testing.T, s routing.Store, id, serverID, name string, shared bool, now time.Time) {
	t.Helper()
	p := storageTestPackage(id, serverID, now)
	p.Name, p.Shared = name, shared
	if err := s.CreateStoragePackage(ctx, p); err != nil {
		t.Fatalf("create %s: %v", id, err)
	}
}

func TestStoragePackageDepsRoundTrip(t *testing.T) {
	now := time.Date(2026, 12, 15, 12, 0, 0, 0, time.UTC)
	forEachRoutingStore(t, func(t *testing.T, s routing.Store) {
		ctx := context.Background()
		storageTestServer(ctx, t, s, "srv_a", now)
		sharedTestPackage(ctx, t, s, "pkg_main", "srv_a", "llama", false, now)
		sharedTestPackage(ctx, t, s, "pkg_z", "srv_a", "zlib", true, now)
		sharedTestPackage(ctx, t, s, "pkg_a", "srv_a", "cudart", true, now)

		sharedTestPackage(ctx, t, s, "pkg_b", "srv_a", "whisper", false, now)
		if err := s.SetStoragePackageDeps(ctx, "pkg_main", []string{"pkg_z", "pkg_a", "pkg_z"}); err != nil {
			t.Fatal(err)
		}
		if err := s.SetStoragePackageDeps(ctx, "pkg_b", []string{"pkg_a"}); err != nil {
			t.Fatal(err)
		}
		got, err := s.StoragePackage(ctx, "pkg_main")
		if err != nil {
			t.Fatal(err)
		}
		if want := []string{"pkg_a", "pkg_z"}; !reflect.DeepEqual(got.Deps, want) {
			t.Errorf("Deps = %v, want %v (sorted, deduplicated)", got.Deps, want)
		}
		if got.Shared {
			t.Error("pkg_main Shared = true, want false")
		}
		list, err := s.StoragePackagesByServer(ctx, "srv_a")
		if err != nil {
			t.Fatal(err)
		}
		for _, p := range list {
			switch p.ID {
			case "pkg_main":
				if !reflect.DeepEqual(p.Deps, []string{"pkg_a", "pkg_z"}) {
					t.Errorf("listed pkg_main Deps = %v", p.Deps)
				}
			case "pkg_b":
				if !reflect.DeepEqual(p.Deps, []string{"pkg_a"}) {
					t.Errorf("listed pkg_b Deps = %v", p.Deps)
				}
			case "pkg_a", "pkg_z":
				if !p.Shared || len(p.Deps) != 0 {
					t.Errorf("listed %s Shared = %v Deps = %v, want shared without deps", p.ID, p.Shared, p.Deps)
				}
			}
		}

		// The set is replaced, and an empty set clears it.
		if err := s.SetStoragePackageDeps(ctx, "pkg_main", []string{"pkg_z"}); err != nil {
			t.Fatal(err)
		}
		if got, _ = s.StoragePackage(ctx, "pkg_main"); !reflect.DeepEqual(got.Deps, []string{"pkg_z"}) {
			t.Errorf("replaced Deps = %v, want [pkg_z]", got.Deps)
		}
		if err := s.SetStoragePackageDeps(ctx, "pkg_main", nil); err != nil {
			t.Fatal(err)
		}
		if got, _ = s.StoragePackage(ctx, "pkg_main"); len(got.Deps) != 0 {
			t.Errorf("cleared Deps = %v, want none", got.Deps)
		}
		if err := s.SetStoragePackageDeps(ctx, "pkg_missing", nil); !errors.Is(err, routing.ErrStoragePackageNotFound) {
			t.Errorf("unknown package err = %v, want ErrStoragePackageNotFound", err)
		}
	})
}

func TestStoragePackageDepsRefused(t *testing.T) {
	now := time.Date(2026, 12, 15, 12, 0, 0, 0, time.UTC)
	forEachRoutingStore(t, func(t *testing.T, s routing.Store) {
		ctx := context.Background()
		storageTestServer(ctx, t, s, "srv_a", now)
		storageTestServer(ctx, t, s, "srv_b", now)
		sharedTestPackage(ctx, t, s, "pkg_main", "srv_a", "llama", true, now)
		sharedTestPackage(ctx, t, s, "pkg_plain", "srv_a", "plain", false, now)
		sharedTestPackage(ctx, t, s, "pkg_other", "srv_b", "cudart", true, now)
		sharedTestPackage(ctx, t, s, "pkg_ok", "srv_a", "ok", true, now)
		if err := s.SetStoragePackageDeps(ctx, "pkg_main", []string{"pkg_ok"}); err != nil {
			t.Fatal(err)
		}
		for _, c := range []struct {
			name string
			ids  []string
			want error
		}{
			{"self", []string{"pkg_main"}, routing.ErrStoragePackageDepSelf},
			{"not shared", []string{"pkg_plain"}, routing.ErrStoragePackageDepNotShared},
			{"other server", []string{"pkg_other"}, routing.ErrStoragePackageDepOtherServer},
			{"unknown", []string{"pkg_missing"}, routing.ErrStoragePackageNotFound},
			{"valid one refused with the set", []string{"pkg_ok", "pkg_plain"}, routing.ErrStoragePackageDepNotShared},
		} {
			if err := s.SetStoragePackageDeps(ctx, "pkg_main", c.ids); !errors.Is(err, c.want) {
				t.Errorf("%s: err = %v, want %v", c.name, err, c.want)
			}
		}
		got, err := s.StoragePackage(ctx, "pkg_main")
		if err != nil {
			t.Fatal(err)
		}
		if !reflect.DeepEqual(got.Deps, []string{"pkg_ok"}) {
			t.Errorf("Deps after refused writes = %v, want the old set [pkg_ok]", got.Deps)
		}
	})
}

func TestStoragePackageDependants(t *testing.T) {
	now := time.Date(2026, 12, 15, 12, 0, 0, 0, time.UTC)
	forEachRoutingStore(t, func(t *testing.T, s routing.Store) {
		ctx := context.Background()
		storageTestServer(ctx, t, s, "srv_a", now)
		sharedTestPackage(ctx, t, s, "pkg_cudart", "srv_a", "cudart", true, now)
		sharedTestPackage(ctx, t, s, "pkg_b", "srv_a", "b", false, now)
		sharedTestPackage(ctx, t, s, "pkg_a", "srv_a", "a", false, now)
		for _, id := range []string{"pkg_b", "pkg_a"} {
			if err := s.SetStoragePackageDeps(ctx, id, []string{"pkg_cudart"}); err != nil {
				t.Fatal(err)
			}
		}
		got, err := s.StoragePackageDependants(ctx, "pkg_cudart")
		if err != nil {
			t.Fatal(err)
		}
		if want := []string{"pkg_a", "pkg_b"}; !reflect.DeepEqual(got, want) {
			t.Errorf("dependants = %v, want %v", got, want)
		}
		if got, err = s.StoragePackageDependants(ctx, "pkg_a"); err != nil || len(got) != 0 {
			t.Errorf("dependants of a package nobody needs = %v, %v; want none", got, err)
		}
	})
}

func TestDeletingDependantCascadesDeps(t *testing.T) {
	now := time.Date(2026, 12, 15, 12, 0, 0, 0, time.UTC)
	forEachRoutingStore(t, func(t *testing.T, s routing.Store) {
		ctx := context.Background()
		storageTestServer(ctx, t, s, "srv_a", now)
		sharedTestPackage(ctx, t, s, "pkg_cudart", "srv_a", "cudart", true, now)
		sharedTestPackage(ctx, t, s, "pkg_main", "srv_a", "llama", false, now)
		if err := s.SetStoragePackageDeps(ctx, "pkg_main", []string{"pkg_cudart"}); err != nil {
			t.Fatal(err)
		}
		if err := s.DeleteStoragePackage(ctx, "pkg_main"); err != nil {
			t.Fatal(err)
		}
		if got, err := s.StoragePackageDependants(ctx, "pkg_cudart"); err != nil || len(got) != 0 {
			t.Errorf("dependants after deleting the dependant = %v, %v; want none", got, err)
		}
		if err := s.DeleteStoragePackage(ctx, "pkg_cudart"); err != nil {
			t.Errorf("delete shared once nobody depends on it: %v", err)
		}
	})
}

// A shared package that still has a dependant cannot be deleted: the foreign
// key has no cascade on purpose, the portal maps the error.
func TestDeletingSharedWithDependantFails(t *testing.T) {
	now := time.Date(2026, 12, 15, 12, 0, 0, 0, time.UTC)
	forEachRoutingStore(t, func(t *testing.T, s routing.Store) {
		ctx := context.Background()
		storageTestServer(ctx, t, s, "srv_a", now)
		sharedTestPackage(ctx, t, s, "pkg_cudart", "srv_a", "cudart", true, now)
		sharedTestPackage(ctx, t, s, "pkg_main", "srv_a", "llama", false, now)
		if err := s.SetStoragePackageDeps(ctx, "pkg_main", []string{"pkg_cudart"}); err != nil {
			t.Fatal(err)
		}
		if err := s.DeleteStoragePackage(ctx, "pkg_cudart"); !errors.Is(err, routing.ErrStoragePackageHasDependants) {
			t.Fatalf("deleting a shared package with a dependant = %v, want ErrStoragePackageHasDependants", err)
		}
		if _, err := s.StoragePackage(ctx, "pkg_cudart"); err != nil {
			t.Errorf("shared package gone after the refused delete: %v", err)
		}
		if got, _ := s.StoragePackage(ctx, "pkg_main"); !reflect.DeepEqual(got.Deps, []string{"pkg_cudart"}) {
			t.Errorf("dependant Deps = %v, want [pkg_cudart]", got.Deps)
		}
		// Deleting the whole server still works: package and dependant go together.
		if err := s.DeleteAIServer(ctx, "srv_a"); err != nil {
			t.Fatalf("delete server with a shared dependency: %v", err)
		}
	})
}

func TestStoragePackageExcludedRoundTrip(t *testing.T) {
	now := time.Date(2026, 12, 16, 12, 0, 0, 0, time.UTC)
	forEachRoutingStore(t, func(t *testing.T, s routing.Store) {
		ctx := context.Background()
		storageTestServer(ctx, t, s, "srv_a", now)
		pkg := storageTestPackage("pkg_1", "srv_a", now)
		pkg.State = routing.StoragePackageReady
		if err := s.CreateStoragePackage(ctx, pkg); err != nil {
			t.Fatal(err)
		}
		if err := s.SetStoragePackageExcluded(ctx, "pkg_1", true); err != nil {
			t.Fatal(err)
		}
		got, err := s.StoragePackage(ctx, "pkg_1")
		if err != nil || !got.ExcludeFromCleanup || got.State != routing.StoragePackageReady {
			t.Fatalf("excluded package = %+v, %v", got, err)
		}
		if err := s.SetStoragePackageExcluded(ctx, "pkg_1", false); err != nil {
			t.Fatal(err)
		}
		if got, _ := s.StoragePackage(ctx, "pkg_1"); got.ExcludeFromCleanup {
			t.Fatal("exclusion not lifted")
		}
		if err := s.SetStoragePackageExcluded(ctx, "pkg_nope", true); !errors.Is(err, routing.ErrStoragePackageNotFound) {
			t.Fatalf("unknown package = %v", err)
		}
	})
}

func TestConformanceStorageImagePackage(t *testing.T) {
	now := time.Date(2026, 12, 31, 12, 0, 0, 0, time.UTC)
	forEachRoutingStore(t, func(t *testing.T, s routing.Store) {
		ctx := context.Background()
		storageTestServer(ctx, t, s, "srv_a", now)
		pkg := storageTestPackage("pkg_img", "srv_a", now)
		pkg.Kind, pkg.Category, pkg.Name, pkg.Version = routing.StorageKindImage, "", "agent-codex", "1.0.0"
		pkg.ArchiveFormat = routing.StorageArchiveOCI
		if err := s.CreateStoragePackage(ctx, pkg); err != nil {
			t.Fatalf("create: %v", err)
		}
		meta := `{"index_digest":"sha256:` + strings.Repeat("ab", 32) + `","index_size":10,"platforms":[],"origin":"upload"}`
		if err := s.SetStoragePackageReady(ctx, "pkg_img", routing.StoragePackageContent{
			Files:     []routing.StoragePackageFile{{RelPath: "index.json", Size: 1, SHA256: "x"}},
			SizeBytes: 1, UnpackedBytes: 1, ImageJSON: meta,
		}); err != nil {
			t.Fatalf("ready: %v", err)
		}
		got, err := s.StoragePackage(ctx, "pkg_img")
		if err != nil {
			t.Fatal(err)
		}
		if got.ImageJSON != meta || got.Kind != routing.StorageKindImage || got.ArchiveFormat != routing.StorageArchiveOCI {
			t.Fatalf("package = kind %q format %q image %q", got.Kind, got.ArchiveFormat, got.ImageJSON)
		}
		list, err := s.StoragePackagesByServer(ctx, "srv_a")
		if err != nil || len(list) != 1 || list[0].ImageJSON != meta {
			t.Fatalf("by server = %+v, %v", list, err)
		}
	})
}
