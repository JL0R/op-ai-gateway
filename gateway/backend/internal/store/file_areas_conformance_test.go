// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package store

import (
	"context"
	"errors"
	"fmt"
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
	FileAreasByOwnerTree(ctx context.Context, ownerKind, ownerID string) ([]FileArea, error)
	FileAreasByOwnerKind(ctx context.Context, ownerKind string) ([]FileArea, error)
	FileAreasOnServer(ctx context.Context, serverID string) ([]FileArea, error)
	AllFileAreas(ctx context.Context) ([]FileArea, error)
	UpdateFileAreaQuota(ctx context.Context, id string, quota int64) error
	UpdateFileAreaSettings(ctx context.Context, id string, c FileAreaSettings) error
	RecordFileAreaUsage(ctx context.Context, id string, used int64, headSeq uint64, sinceCheckpoint int64, at time.Time) error
	MarkFileAreaCompacted(ctx context.Context, id string, at time.Time) error
	SoftDeleteFileArea(ctx context.Context, id string, at time.Time) error
	ReassignLiveFileAreaOwner(ctx context.Context, ownerKind, fromOwnerID, toOwnerID, scope, scopeRef string) (bool, error)
	SoftDeleteFileAreaOwnedBy(ctx context.Context, id, ownerKind, ownerID string, at time.Time) (bool, error)
	DeleteFileArea(ctx context.Context, id string) error
	FileAreaSecrets(ctx context.Context, areaID string) ([]FileAreaSecret, error)
	PutFileAreaSecret(ctx context.Context, sec FileAreaSecret) error
	DeleteFileAreaSecretsByPrincipal(ctx context.Context, principal string) ([]string, error)
	FileAreaSecretPrincipals(ctx context.Context, prefix string) ([]string, error)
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
	a1.RetentionAllSeconds, a1.RetentionHourlySeconds, a1.RetentionDailySeconds = int64p(3600), int64p(7200), int64p(10800)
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
	// Settings: the retention alone leaves the quota; every band set, then
	// back to the defaults (NULL); quota and retention in one change.
	if err := s.UpdateFileAreaSettings(ctx, "far_1", FileAreaSettings{Retention: &FileAreaRetentionBands{
		AllSeconds: int64p(60), HourlySeconds: int64p(0),
	}}); err != nil {
		t.Fatal(err)
	}
	got, _ = s.FileAreaByID(ctx, "far_1")
	if got.RetentionAllSeconds == nil || *got.RetentionAllSeconds != 60 || got.RetentionHourlySeconds == nil ||
		*got.RetentionHourlySeconds != 0 || got.RetentionDailySeconds != nil || got.QuotaBytes != 5000 {
		t.Fatalf("retention after update = %v %v %v, quota %d", got.RetentionAllSeconds, got.RetentionHourlySeconds, got.RetentionDailySeconds, got.QuotaBytes)
	}
	if err := s.UpdateFileAreaSettings(ctx, "far_1", FileAreaSettings{QuotaBytes: int64p(7000)}); err != nil {
		t.Fatal(err)
	}
	if got, _ = s.FileAreaByID(ctx, "far_1"); got.QuotaBytes != 7000 || got.RetentionAllSeconds == nil || *got.RetentionAllSeconds != 60 {
		t.Fatalf("a quota change touched the retention: %+v", got)
	}
	if err := s.UpdateFileAreaSettings(ctx, "far_1", FileAreaSettings{QuotaBytes: int64p(5000), Retention: &FileAreaRetentionBands{}}); err != nil {
		t.Fatal(err)
	}
	if got, _ = s.FileAreaByID(ctx, "far_1"); got.RetentionAllSeconds != nil || got.RetentionHourlySeconds != nil || got.RetentionDailySeconds != nil || got.QuotaBytes != 5000 {
		t.Fatalf("retention after reset = %v %v %v, quota %d", got.RetentionAllSeconds, got.RetentionHourlySeconds, got.RetentionDailySeconds, got.QuotaBytes)
	}
	// A change computed from settings that changed since is refused and
	// stores nothing; computed from the current ones it is stored.
	cur, _ := s.FileAreaByID(ctx, "far_1")
	stale := FileAreaSettingsOf(cur)
	stale.Retention.DailySeconds = int64p(90 * 86400)
	if err := s.UpdateFileAreaSettings(ctx, "far_1", FileAreaSettings{QuotaBytes: int64p(1), Expect: &stale}); !errors.Is(err, ErrConflict) {
		t.Fatalf("change from stale settings = %v, want ErrConflict", err)
	}
	if got, _ = s.FileAreaByID(ctx, "far_1"); got.QuotaBytes != 5000 {
		t.Fatalf("a refused change stored the quota %d", got.QuotaBytes)
	}
	fresh := FileAreaSettingsOf(cur)
	if err := s.UpdateFileAreaSettings(ctx, "far_1", FileAreaSettings{
		Retention: &FileAreaRetentionBands{AllSeconds: int64p(0)}, Expect: &fresh,
	}); err != nil {
		t.Fatalf("change from the current settings: %v", err)
	}
	withZero := FileAreaSettingsOf(cur)
	if err := s.UpdateFileAreaSettings(ctx, "far_1", FileAreaSettings{QuotaBytes: int64p(1), Expect: &withZero}); !errors.Is(err, ErrConflict) {
		t.Fatalf("a NULL band compared equal to 0: %v", err)
	}
	if err := s.UpdateFileAreaSettings(ctx, "far_1", FileAreaSettings{Retention: &FileAreaRetentionBands{}}); err != nil {
		t.Fatal(err)
	}
	for name, err := range map[string]error{
		"settings":  s.UpdateFileAreaSettings(ctx, "far_nope", FileAreaSettings{}),
		"expecting": s.UpdateFileAreaSettings(ctx, "far_nope", FileAreaSettings{Expect: &fresh}),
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

	runFileAreaSecretConformance(t, s, now)

	// The owner tree is the owner and the owners below it ("<id>/..."),
	// live only; an underscore is no wildcard and a longer id no child.
	for i, owner := range []string{"c_1", "c_1/u_1", "c_1/u_2", "c_10", "cx1/u", "c_1x/u"} {
		a, sec := testFileArea(fmt.Sprintf("far_t%d", i), owner, now)
		a.OwnerKind, a.Scope, a.ScopeRef = "workload", "volume", "data"
		if err := s.CreateFileArea(ctx, a, sec); err != nil {
			t.Fatal(err)
		}
	}
	if err := s.SoftDeleteFileArea(ctx, "far_t2", now); err != nil {
		t.Fatal(err)
	}
	tree, err := s.FileAreasByOwnerTree(ctx, "workload", "c_1")
	if err != nil || len(tree) != 2 || tree[0].ID != "far_t0" || tree[1].ID != "far_t1" {
		t.Fatalf("FileAreasByOwnerTree = %+v, %v; want far_t0 and far_t1", tree, err)
	}
	if tree, err := s.FileAreasByOwnerTree(ctx, "user", "c_1"); err != nil || tree == nil || len(tree) != 0 {
		t.Fatalf("FileAreasByOwnerTree of another kind = %#v, %v; want empty non-nil", tree, err)
	}

	// The kind listing is every live area of the kind, whatever the owner.
	kind, err := s.FileAreasByOwnerKind(ctx, "workload")
	if err != nil || len(kind) != 5 || kind[0].ID != "far_t0" {
		t.Fatalf("FileAreasByOwnerKind = %+v, %v; want the 5 live workload areas", kind, err)
	}
	if kind, err := s.FileAreasByOwnerKind(ctx, "nokind"); err != nil || kind == nil || len(kind) != 0 {
		t.Fatalf("FileAreasByOwnerKind of an unused kind = %#v, %v; want empty non-nil", kind, err)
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

// runFileAreaSecretConformance checks the per-principal secrets of far_1 and
// far_2 (both present, far_1 soft-deleted): a put adds or replaces one principal's row, and deleting
// by principal removes that principal's rows on every area, naming the areas,
// and leaves them as they were before.
func runFileAreaSecretConformance(t *testing.T, s fileAreaStore, now time.Time) {
	t.Helper()
	ctx := context.Background()
	const principal = "agent_session:ags_1"
	put := func(area, access, sha string) {
		t.Helper()
		if err := s.PutFileAreaSecret(ctx, FileAreaSecret{
			AreaID: area, Principal: principal, Access: access, SecretSealed: "enc:" + sha, SecretSHA256: sha, CreatedAt: now,
		}); err != nil {
			t.Fatalf("put %s: %v", area, err)
		}
	}
	before1, _ := s.FileAreaSecrets(ctx, "far_1")
	before2, _ := s.FileAreaSecrets(ctx, "far_2")
	put("far_1", "rw", "sha-a")
	put("far_2", "ro", "sha-b")
	put("far_1", "ro", "sha-c") // replaces the first
	secs, err := s.FileAreaSecrets(ctx, "far_1")
	if err != nil || len(secs) != len(before1)+1 {
		t.Fatalf("far_1 secrets after put = %+v, %v", secs, err)
	}
	var got FileAreaSecret
	for _, sec := range secs {
		if sec.Principal == principal {
			got = sec
		}
	}
	want := FileAreaSecret{AreaID: "far_1", Principal: principal, Access: "ro", SecretSealed: "enc:sha-c", SecretSHA256: "sha-c", CreatedAt: now}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("replaced secret = %+v, want %+v", got, want)
	}
	if err := s.PutFileAreaSecret(ctx, FileAreaSecret{AreaID: "far_missing", Principal: principal, Access: "rw", SecretSealed: "x", SecretSHA256: "x", CreatedAt: now}); !errors.Is(err, ErrNotFound) {
		t.Fatalf("put on an unknown area = %v, want ErrNotFound", err)
	}
	other := FileAreaSecret{AreaID: "far_2", Principal: "agent_session:ags_0", Access: "rw", SecretSealed: "x", SecretSHA256: "sha-o", CreatedAt: now}
	if err := s.PutFileAreaSecret(ctx, other); err != nil {
		t.Fatal(err)
	}
	// "agentXsession:" would match a LIKE pattern built from the prefix ("_" is a wildcard).
	lookalike := FileAreaSecret{AreaID: "far_2", Principal: "agentXsession:ags_9", Access: "rw", SecretSealed: "x", SecretSHA256: "sha-l", CreatedAt: now}
	if err := s.PutFileAreaSecret(ctx, lookalike); err != nil {
		t.Fatal(err)
	}
	if got, err := s.FileAreaSecretPrincipals(ctx, "agent_session:"); err != nil || !reflect.DeepEqual(got, []string{"agent_session:ags_0", principal}) {
		t.Fatalf("FileAreaSecretPrincipals = %v, %v", got, err)
	}
	for _, p := range []string{other.Principal, lookalike.Principal} {
		if _, err := s.DeleteFileAreaSecretsByPrincipal(ctx, p); err != nil {
			t.Fatal(err)
		}
	}
	if got, err := s.FileAreaSecretPrincipals(ctx, "nobody:"); err != nil || got == nil || len(got) != 0 {
		t.Fatalf("FileAreaSecretPrincipals of an unused prefix = %#v, %v; want an empty list", got, err)
	}
	ids, err := s.DeleteFileAreaSecretsByPrincipal(ctx, principal)
	if err != nil || !reflect.DeepEqual(ids, []string{"far_1", "far_2"}) {
		t.Fatalf("DeleteFileAreaSecretsByPrincipal = %v, %v", ids, err)
	}
	after1, _ := s.FileAreaSecrets(ctx, "far_1")
	after2, _ := s.FileAreaSecrets(ctx, "far_2")
	if !reflect.DeepEqual(after1, before1) || !reflect.DeepEqual(after2, before2) {
		t.Fatalf("secrets after the delete = %+v / %+v, want %+v / %+v", after1, after2, before1, before2)
	}
	if ids, err := s.DeleteFileAreaSecretsByPrincipal(ctx, principal); err != nil || ids == nil || len(ids) != 0 {
		t.Fatalf("second delete = %#v, %v; want an empty list", ids, err)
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

func runReassignLiveFileAreaOwner(t *testing.T, s fileAreaStore) {
	t.Helper()
	ctx := context.Background()
	now := time.Date(2026, 12, 22, 12, 0, 0, 0, time.UTC)
	mk := func(id, owner string) FileArea {
		a, sec := testFileArea(id, owner, now)
		a.OwnerKind, a.Scope = "session", "state"
		if err := s.CreateFileArea(ctx, a, sec); err != nil {
			t.Fatal(err)
		}
		return a
	}
	live := func(owner string) (FileArea, error) { return s.LiveFileAreaFor(ctx, "session", owner, "state", "") }

	// A live area moves to the new owner and keeps its id.
	mk("far_re1", "ses_from")
	moved, err := s.ReassignLiveFileAreaOwner(ctx, "session", "ses_from", "ses_to", "state", "")
	if err != nil || !moved {
		t.Fatalf("reassign = %v, %v; want true, nil", moved, err)
	}
	if got, err := live("ses_to"); err != nil || got.ID != "far_re1" {
		t.Fatalf("live area of the new owner = %#v, %v", got, err)
	}
	if _, err := live("ses_from"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("live area of the old owner = %v, want ErrNotFound", err)
	}

	// Repeating it finds nothing to move.
	if moved, err := s.ReassignLiveFileAreaOwner(ctx, "session", "ses_from", "ses_to", "state", ""); err != nil || moved {
		t.Fatalf("second reassign = %v, %v; want false, nil", moved, err)
	}

	// A soft-deleted area is not moved.
	mk("far_re2", "ses_gone")
	if err := s.SoftDeleteFileArea(ctx, "far_re2", now); err != nil {
		t.Fatal(err)
	}
	if moved, err := s.ReassignLiveFileAreaOwner(ctx, "session", "ses_gone", "ses_other", "state", ""); err != nil || moved {
		t.Fatalf("reassign of a deleted area = %v, %v; want false, nil", moved, err)
	}
	if got, err := s.FileAreaByID(ctx, "far_re2"); err != nil || got.OwnerID != "ses_gone" {
		t.Fatalf("deleted area = %#v, %v; want it left with its owner", got, err)
	}

	// A target that already owns a live area of that scope is a conflict and
	// nothing moves.
	mk("far_re3", "ses_src")
	mk("far_re4", "ses_dst")
	if moved, err := s.ReassignLiveFileAreaOwner(ctx, "session", "ses_src", "ses_dst", "state", ""); !errors.Is(err, ErrConflict) || moved {
		t.Fatalf("reassign onto an owner with a live area = %v, %v; want false, ErrConflict", moved, err)
	}
	if got, err := live("ses_src"); err != nil || got.ID != "far_re3" {
		t.Fatalf("source after the conflict = %#v, %v", got, err)
	}
	if got, err := live("ses_dst"); err != nil || got.ID != "far_re4" {
		t.Fatalf("target after the conflict = %#v, %v", got, err)
	}
}

func TestReassignLiveFileAreaOwner(t *testing.T) {
	t.Run("memory", func(t *testing.T) { runReassignLiveFileAreaOwner(t, NewMemoryFileAreaStore()) })
	forEachDialect(t, func(t *testing.T, s *SQLStore) {
		now := time.Now().UTC()
		if err := s.CreateAIServer(context.Background(), routing.AIServer{
			ID: "srv_fa", Name: "srv_fa", Domain: "fa.example.test", Provider: routing.ProviderVLLM, Endpoint: "http://fa.example.test",
			Status: routing.ServerStatusActive, HealthStatus: routing.HealthHealthy, CreatedAt: now, UpdatedAt: now,
		}); err != nil {
			t.Fatal(err)
		}
		runReassignLiveFileAreaOwner(t, s)
	})
}

func runSoftDeleteFileAreaOwnedBy(t *testing.T, s fileAreaStore) {
	t.Helper()
	ctx := context.Background()
	now := time.Date(2026, 12, 22, 12, 0, 0, 0, time.UTC)
	a, sec := testFileArea("far_own1", "ses_old", now)
	a.OwnerKind, a.Scope = "session", "state"
	if err := s.CreateFileArea(ctx, a, sec); err != nil {
		t.Fatal(err)
	}

	// The area was handed over after a caller read it under ses_old: a delete
	// for the stale owner leaves it live.
	if moved, err := s.ReassignLiveFileAreaOwner(ctx, "session", "ses_old", "ses_new", "state", ""); err != nil || !moved {
		t.Fatalf("reassign = %v, %v; want true, nil", moved, err)
	}
	if deleted, err := s.SoftDeleteFileAreaOwnedBy(ctx, "far_own1", "session", "ses_old", now); err != nil || deleted {
		t.Fatalf("delete for the stale owner = %v, %v; want false, nil", deleted, err)
	}
	if got, err := s.FileAreaByID(ctx, "far_own1"); err != nil || got.DeletedAt != nil || got.OwnerID != "ses_new" {
		t.Fatalf("area after the stale delete = %#v, %v; want it live under ses_new", got, err)
	}
	// Another owner kind with the same id does not match either.
	if deleted, err := s.SoftDeleteFileAreaOwnedBy(ctx, "far_own1", "user", "ses_new", now); err != nil || deleted {
		t.Fatalf("delete for another owner kind = %v, %v; want false, nil", deleted, err)
	}

	// The current owner's delete goes through and keeps the time.
	if deleted, err := s.SoftDeleteFileAreaOwnedBy(ctx, "far_own1", "session", "ses_new", now); err != nil || !deleted {
		t.Fatalf("delete for the owner = %v, %v; want true, nil", deleted, err)
	}
	got, err := s.FileAreaByID(ctx, "far_own1")
	if err != nil || got.DeletedAt == nil || !got.DeletedAt.Equal(now) {
		t.Fatalf("area after the delete = %#v, %v; want deleted at %v", got, err, now)
	}

	// Repeating it, or an unknown id, finds nothing and is no error.
	if deleted, err := s.SoftDeleteFileAreaOwnedBy(ctx, "far_own1", "session", "ses_new", now.Add(time.Hour)); err != nil || deleted {
		t.Fatalf("second delete = %v, %v; want false, nil", deleted, err)
	}
	if got, err := s.FileAreaByID(ctx, "far_own1"); err != nil || !got.DeletedAt.Equal(now) {
		t.Fatalf("area after the second delete = %#v, %v; want the first deletion time kept", got, err)
	}
	if deleted, err := s.SoftDeleteFileAreaOwnedBy(ctx, "far_missing", "session", "ses_new", now); err != nil || deleted {
		t.Fatalf("delete of an unknown area = %v, %v; want false, nil", deleted, err)
	}
}

func TestSoftDeleteFileAreaOwnedBy(t *testing.T) {
	t.Run("memory", func(t *testing.T) { runSoftDeleteFileAreaOwnedBy(t, NewMemoryFileAreaStore()) })
	forEachDialect(t, func(t *testing.T, s *SQLStore) {
		now := time.Now().UTC()
		if err := s.CreateAIServer(context.Background(), routing.AIServer{
			ID: "srv_fa", Name: "srv_fa", Domain: "fa.example.test", Provider: routing.ProviderVLLM, Endpoint: "http://fa.example.test",
			Status: routing.ServerStatusActive, HealthStatus: routing.HealthHealthy, CreatedAt: now, UpdatedAt: now,
		}); err != nil {
			t.Fatal(err)
		}
		runSoftDeleteFileAreaOwnedBy(t, s)
	})
}

func int64p(v int64) *int64 { return &v }
