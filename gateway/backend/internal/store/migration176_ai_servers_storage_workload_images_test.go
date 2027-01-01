// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package store

import (
	"context"
	"slices"
	"testing"
	"time"
)

// TestMigration176AddsStorageWorkloadImages runs migration 176 against a
// genuine version-174 database holding a storage server: ai_servers gains
// storage_workload_images, false for the existing row, and replaying the
// migration is harmless.
func TestMigration176AddsStorageWorkloadImages(t *testing.T) {
	forEachDialectMigratedTo(t, 174, func(t *testing.T, s *SQLStore) {
		ctx := context.Background()
		now := time.Date(2027, 1, 1, 12, 0, 0, 0, time.UTC)
		if cols := tableColumns(ctx, t, s, "ai_servers"); slices.Contains(cols, "storage_workload_images") {
			t.Fatalf("ai_servers already has storage_workload_images at v174: %v", cols)
		}
		seedM137Server(ctx, t, s, "srv_st", "storage", now)

		if err := s.Migrate(ctx); err != nil {
			t.Fatalf("migrate to head: %v", err)
		}
		if err := rerun(ctx, s, migration176Up); err != nil {
			t.Fatalf("re-running migration176Up: %v", err)
		}
		if cols := tableColumns(ctx, t, s, "ai_servers"); !slices.Contains(cols, "storage_workload_images") {
			t.Fatalf("ai_servers lacks storage_workload_images: %v", cols)
		}
		got, err := s.AIServerByID(ctx, "srv_st")
		if err != nil {
			t.Fatal(err)
		}
		if got.StorageWorkloadImages {
			t.Fatal("pre-upgrade server StorageWorkloadImages = true, want false")
		}
		if err := s.SetServerStorageWorkloadImages(ctx, "srv_st", true); err != nil {
			t.Fatal(err)
		}
		if got, err = s.AIServerByID(ctx, "srv_st"); err != nil || !got.StorageWorkloadImages {
			t.Fatalf("after the setter = %v, %v; want true", got.StorageWorkloadImages, err)
		}
	})
}
