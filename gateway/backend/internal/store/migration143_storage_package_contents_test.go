// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package store

import (
	"context"
	"errors"
	"op-ai-gateway/internal/routing"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"
)

// TestMigration143BackfillsCurrentDigest runs migration 143 over a genuine
// version-142 database: every ready package gets its current content digest
// in the history (the ingesting one none), and the files gain an empty
// upstream_sha256.
func TestMigration143BackfillsCurrentDigest(t *testing.T) {
	forEachDialectMigratedTo(t, 142, func(t *testing.T, s *SQLStore) {
		ctx := context.Background()
		now := time.Date(2026, 12, 16, 12, 0, 0, 0, time.UTC)
		seedM137Server(ctx, t, s, "srv_m143", "storage", now)
		for _, p := range []struct{ id, name, state string }{{"pkg_r", "a", "ready"}, {"pkg_i", "b", "ingesting"}, {"pkg_e", "c", "ready"}} {
			mustExec(ctx, t, s, `insert into storage_packages (id, server_id, kind, category, name, version, state, created_at, updated_at)
				values (?, 'srv_m143', 'model', 'chat', ?, '1', ?, ?, ?)`, p.id, p.name, p.state, now, now)
		}
		for _, id := range []string{"pkg_r", "pkg_i"} {
			mustExec(ctx, t, s, `insert into storage_package_files (package_id, rel_path, size, sha256) values (?, 'm.gguf', 4, ?)`, id, strings.Repeat("a", 64))
		}
		if err := s.Migrate(ctx); err != nil {
			t.Fatalf("migrate to head: %v", err)
		}
		want := routing.StoragePackageDigest([]routing.StoragePackageFile{{RelPath: "m.gguf", SHA256: strings.Repeat("a", 64)}})
		for id, wantDigests := range map[string][]string{
			"pkg_r": {want},
			"pkg_i": {},
			"pkg_e": {routing.StoragePackageDigest(nil)}, // a ready package without files
		} {
			got, err := s.StoragePackageContentDigests(ctx, id)
			if err != nil || !reflect.DeepEqual(got, wantDigests) {
				t.Errorf("%s digests = %v, %v; want %v", id, got, err, wantDigests)
			}
		}
		var upstream string
		if err := s.db.QueryRowContext(ctx, `select upstream_sha256 from storage_package_files where package_id = 'pkg_r'`).Scan(&upstream); err != nil || upstream != "" {
			t.Errorf("upstream_sha256 = %q, %v; want empty", upstream, err)
		}
	})
}

// TestConformanceStoragePackageContents pins the content history on every
// routing store: digests are kept once each, sorted, per package; an unknown
// package is refused; deleting the package drops its history.
func TestConformanceStoragePackageContents(t *testing.T) {
	now := time.Date(2026, 12, 16, 12, 0, 0, 0, time.UTC)
	forEachRoutingStore(t, func(t *testing.T, s routing.Store) {
		ctx := context.Background()
		storageTestServer(ctx, t, s, "srv_ct", now)
		if err := s.CreateStoragePackage(ctx, storageTestPackage("pkg_ct", "srv_ct", now)); err != nil {
			t.Fatal(err)
		}
		if got, err := s.StoragePackageContentDigests(ctx, "pkg_ct"); err != nil || len(got) != 0 {
			t.Fatalf("fresh = %v, %v", got, err)
		}
		for _, d := range []string{"bb", "aa", "bb"} {
			if err := s.AddStoragePackageContent(ctx, "pkg_ct", d); err != nil {
				t.Fatalf("add %s: %v", d, err)
			}
		}
		if got, err := s.StoragePackageContentDigests(ctx, "pkg_ct"); err != nil || !reflect.DeepEqual(got, []string{"aa", "bb"}) {
			t.Fatalf("digests = %v, %v", got, err)
		}
		if err := s.AddStoragePackageContent(ctx, "pkg_nope", "aa"); !errors.Is(err, routing.ErrStoragePackageNotFound) {
			t.Fatalf("unknown package = %v", err)
		}
		if err := s.DeleteStoragePackage(ctx, "pkg_ct"); err != nil {
			t.Fatal(err)
		}
		if got, err := s.StoragePackageContentDigests(ctx, "pkg_ct"); err != nil || len(got) != 0 {
			t.Fatalf("after delete = %v, %v", got, err)
		}
	})
}

// TestConformanceSetStoragePackageReadyRecordsDigest pins that making a
// package ready records its content digest in the same write, and a later
// replacement of its files adds the new digest next to the old one.
func TestConformanceSetStoragePackageReadyRecordsDigest(t *testing.T) {
	now := time.Date(2026, 12, 16, 12, 0, 0, 0, time.UTC)
	forEachRoutingStore(t, func(t *testing.T, s routing.Store) {
		ctx := context.Background()
		storageTestServer(ctx, t, s, "srv_rd", now)
		if err := s.CreateStoragePackage(ctx, storageTestPackage("pkg_rd", "srv_rd", now)); err != nil {
			t.Fatal(err)
		}
		f1 := []routing.StoragePackageFile{{RelPath: "a.gguf", Size: 1, SHA256: "aa"}}
		f2 := []routing.StoragePackageFile{{RelPath: "a.gguf", Size: 1, SHA256: "bb"}}
		want := []string{routing.StoragePackageDigest(f1), routing.StoragePackageDigest(f2)}
		slices.Sort(want)
		for _, files := range [][]routing.StoragePackageFile{f1, f2, f1} {
			if err := s.SetStoragePackageReady(ctx, "pkg_rd", routing.StoragePackageContent{Files: files}); err != nil {
				t.Fatal(err)
			}
		}
		if got, err := s.StoragePackageContentDigests(ctx, "pkg_rd"); err != nil || !reflect.DeepEqual(got, want) {
			t.Fatalf("digests = %v, %v; want %v", got, err, want)
		}
	})
}

// TestConformanceStoragePackageFileUpstreamSHA256 writes a file's upstream
// digest through CreateStoragePackage and SetStoragePackageReady and reads
// it back through both package reads.
func TestConformanceStoragePackageFileUpstreamSHA256(t *testing.T) {
	now := time.Date(2026, 12, 16, 12, 0, 0, 0, time.UTC)
	forEachRoutingStore(t, func(t *testing.T, s routing.Store) {
		ctx := context.Background()
		storageTestServer(ctx, t, s, "srv_up", now)
		p := storageTestPackage("pkg_up", "srv_up", now)
		p.Files = []routing.StoragePackageFile{{RelPath: "1.zip", Size: 3, SHA256: "aa", UpstreamSHA256: "u1"}}
		if err := s.CreateStoragePackage(ctx, p); err != nil {
			t.Fatal(err)
		}
		check := func(want string) {
			t.Helper()
			got, err := s.StoragePackage(ctx, "pkg_up")
			if err != nil || len(got.Files) != 1 || got.Files[0].UpstreamSHA256 != want {
				t.Fatalf("StoragePackage files = %+v, %v; want upstream %q", got.Files, err, want)
			}
			list, err := s.StoragePackagesByServer(ctx, "srv_up")
			if err != nil || len(list) != 1 || list[0].Files[0].UpstreamSHA256 != want {
				t.Fatalf("StoragePackagesByServer = %+v, %v; want upstream %q", list, err, want)
			}
		}
		check("u1")
		if err := s.SetStoragePackageReady(ctx, "pkg_up", routing.StoragePackageContent{
			Files: []routing.StoragePackageFile{{RelPath: "1.zip", Size: 2, SHA256: "bb", UpstreamSHA256: "u2"}},
		}); err != nil {
			t.Fatal(err)
		}
		check("u2")
	})
}
