// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package store

import (
	"context"
	"errors"
	"op-ai-gateway/internal/routing"
	"reflect"
	"testing"
	"time"
)

// fileAreaStore is the file-area method set both SQLStore and
// MemoryFileAreaStore expose.
type fileAreaStore interface {
	CreateFileArea(ctx context.Context, area FileArea, secret FileAreaSecret) error
	FileAreaByID(ctx context.Context, id string) (FileArea, error)
	LiveFileAreaFor(ctx context.Context, ownerKind, ownerID, scope, scopeRef string) (FileArea, error)
	FileAreasByOwner(ctx context.Context, ownerKind, ownerID string) ([]FileArea, error)
	FileAreasOnServer(ctx context.Context, serverID string) ([]FileArea, error)
	AllFileAreas(ctx context.Context) ([]FileArea, error)
	UpdateFileAreaQuota(ctx context.Context, id string, quota int64) error
	RecordFileAreaUsage(ctx context.Context, id string, used int64, headSeq uint64, sinceCheckpoint int64, at time.Time) error
	MarkFileAreaCompacted(ctx context.Context, id string, at time.Time) error
	SoftDeleteFileArea(ctx context.Context, id string, at time.Time) error
	DeleteFileArea(ctx context.Context, id string) error
	FileAreaSecrets(ctx context.Context, areaID string) ([]FileAreaSecret, error)
}

var (
	_ fileAreaStore = (*SQLStore)(nil)
	_ fileAreaStore = (*MemoryFileAreaStore)(nil)
)

func testFileArea(id, ownerID string, now time.Time) (FileArea, FileAreaSecret) {
	area := FileArea{
		ID: id, Name: "Area " + id, OwnerKind: "user", OwnerID: ownerID, Scope: "user", ScopeRef: "",
		StorageServerID: "srv_fa", Mode: "shared", QuotaBytes: 1000, DEKSealed: "enc:dek-" + id, KeyVersion: 1,
		CreatedAt: now, UpdatedAt: now,
	}
	secret := FileAreaSecret{
		Principal: "user:" + ownerID, Access: "rw", SecretSealed: "enc:sec-" + id, SecretSHA256: "sha-" + id, CreatedAt: now,
	}
	return area, secret
}

func runFileAreaConformance(t *testing.T, s fileAreaStore) {
	t.Helper()
	ctx := context.Background()
	now := time.Date(2026, 12, 22, 12, 0, 0, 0, time.UTC)

	a1, sec1 := testFileArea("far_1", "u1", now)
	if err := s.CreateFileArea(ctx, a1, sec1); err != nil {
		t.Fatalf("create: %v", err)
	}
	got, err := s.FileAreaByID(ctx, "far_1")
	if err != nil || !reflect.DeepEqual(got, a1) {
		t.Fatalf("FileAreaByID = %+v, %v; want %+v", got, err, a1)
	}
	secrets, err := s.FileAreaSecrets(ctx, "far_1")
	sec1.AreaID = "far_1"
	if err != nil || !reflect.DeepEqual(secrets, []FileAreaSecret{sec1}) {
		t.Fatalf("FileAreaSecrets = %+v, %v; want %+v", secrets, err, sec1)
	}
	if live, err := s.LiveFileAreaFor(ctx, "user", "u1", "user", ""); err != nil || live.ID != "far_1" {
		t.Fatalf("LiveFileAreaFor = %+v, %v", live, err)
	}

	// A duplicate live owner/scope/ref conflicts and leaves nothing behind.
	dup, dupSec := testFileArea("far_dup", "u1", now)
	if err := s.CreateFileArea(ctx, dup, dupSec); !errors.Is(err, ErrConflict) {
		t.Fatalf("duplicate live area = %v, want ErrConflict", err)
	}
	if _, err := s.FileAreaByID(ctx, "far_dup"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("rejected area exists: %v", err)
	}
	if secs, _ := s.FileAreaSecrets(ctx, "far_dup"); secs == nil || len(secs) != 0 {
		t.Fatalf("rejected area secrets = %#v, want empty non-nil", secs)
	}
	// A reused id conflicts too.
	same, sameSec := testFileArea("far_1", "u2", now)
	if err := s.CreateFileArea(ctx, same, sameSec); !errors.Is(err, ErrConflict) {
		t.Fatalf("reused id = %v, want ErrConflict", err)
	}

	// Usage, quota, compaction.
	at := now.Add(time.Hour)
	if err := s.RecordFileAreaUsage(ctx, "far_1", 123, 77, 5, at); err != nil {
		t.Fatal(err)
	}
	if err := s.UpdateFileAreaQuota(ctx, "far_1", 5000); err != nil {
		t.Fatal(err)
	}
	if err := s.MarkFileAreaCompacted(ctx, "far_1", at); err != nil {
		t.Fatal(err)
	}
	got, _ = s.FileAreaByID(ctx, "far_1")
	if got.UsedBytes != 123 || got.HeadSeq != 77 || got.EntriesSinceCheckpoint != 5 || got.QuotaBytes != 5000 ||
		got.UsageAt == nil || !got.UsageAt.Equal(at) || got.LastCompactedAt == nil || !got.LastCompactedAt.Equal(at) {
		t.Fatalf("after updates = %+v", got)
	}
	for name, err := range map[string]error{
		"quota":     s.UpdateFileAreaQuota(ctx, "far_nope", 1),
		"usage":     s.RecordFileAreaUsage(ctx, "far_nope", 1, 1, 1, at),
		"compacted": s.MarkFileAreaCompacted(ctx, "far_nope", at),
		"soft":      s.SoftDeleteFileArea(ctx, "far_nope", at),
		"delete":    s.DeleteFileArea(ctx, "far_nope"),
	} {
		if !errors.Is(err, ErrNotFound) {
			t.Errorf("%s on a missing area = %v, want ErrNotFound", name, err)
		}
	}

	// Soft delete hides the area from the live reads but not from the server
	// and global lists; the slot is free again; repeating keeps the first time.
	if err := s.SoftDeleteFileArea(ctx, "far_1", at); err != nil {
		t.Fatal(err)
	}
	if err := s.SoftDeleteFileArea(ctx, "far_1", at.Add(time.Hour)); err != nil {
		t.Fatal(err)
	}
	got, _ = s.FileAreaByID(ctx, "far_1")
	if got.DeletedAt == nil || !got.DeletedAt.Equal(at) {
		t.Fatalf("DeletedAt = %v, want the first deletion %v", got.DeletedAt, at)
	}
	if list, err := s.FileAreasByOwner(ctx, "user", "u1"); err != nil || list == nil || len(list) != 0 {
		t.Fatalf("FileAreasByOwner after soft delete = %#v, %v; want empty non-nil", list, err)
	}
	if _, err := s.LiveFileAreaFor(ctx, "user", "u1", "user", ""); !errors.Is(err, ErrNotFound) {
		t.Fatalf("LiveFileAreaFor after soft delete = %v", err)
	}
	if list, _ := s.FileAreasOnServer(ctx, "srv_fa"); len(list) != 1 {
		t.Fatalf("FileAreasOnServer = %d areas, want the soft-deleted one", len(list))
	}
	a2, sec2 := testFileArea("far_2", "u1", now.Add(time.Minute))
	if err := s.CreateFileArea(ctx, a2, sec2); err != nil {
		t.Fatalf("new live area after a soft delete: %v", err)
	}
	if list, _ := s.FileAreasByOwner(ctx, "user", "u1"); len(list) != 1 || list[0].ID != "far_2" {
		t.Fatalf("FileAreasByOwner = %+v, want far_2", list)
	}
	if all, _ := s.AllFileAreas(ctx); len(all) != 2 || all[0].ID != "far_1" || all[1].ID != "far_2" {
		t.Fatalf("AllFileAreas = %+v", all)
	}

	// Delete drops the row and its secret.
	if err := s.DeleteFileArea(ctx, "far_1"); err != nil {
		t.Fatal(err)
	}
	if _, err := s.FileAreaByID(ctx, "far_1"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("deleted area still readable: %v", err)
	}
	if secs, _ := s.FileAreaSecrets(ctx, "far_1"); len(secs) != 0 {
		t.Fatalf("secret survived the area delete: %+v", secs)
	}
	if secs, _ := s.FileAreaSecrets(ctx, "far_2"); len(secs) != 1 {
		t.Fatalf("far_2 lost its secret: %+v", secs)
	}
}

func TestFileAreaStoreConformance(t *testing.T) {
	t.Run("memory", func(t *testing.T) { runFileAreaConformance(t, NewMemoryFileAreaStore()) })
	forEachDialect(t, func(t *testing.T, s *SQLStore) {
		now := time.Now().UTC()
		if err := s.CreateAIServer(context.Background(), routing.AIServer{
			ID: "srv_fa", Name: "srv_fa", Domain: "fa.example.test", Provider: routing.ProviderVLLM, Endpoint: "http://fa.example.test",
			Status: routing.ServerStatusActive, HealthStatus: routing.HealthHealthy, CreatedAt: now, UpdatedAt: now,
		}); err != nil {
			t.Fatal(err)
		}
		runFileAreaConformance(t, s)

		// An unknown storage server is ErrNotFound, not a raw FK error.
		bad, badSec := testFileArea("far_bad", "u9", now)
		bad.StorageServerID = "srv_missing"
		if err := s.CreateFileArea(context.Background(), bad, badSec); !errors.Is(err, ErrNotFound) {
			t.Fatalf("unknown storage server = %v, want ErrNotFound", err)
		}
	})
}
