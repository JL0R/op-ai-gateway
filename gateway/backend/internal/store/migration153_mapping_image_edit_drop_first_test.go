// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package store

import (
	"context"
	"op-ai-gateway/internal/routing"
	"slices"
	"strings"
	"testing"
	"time"
)

// TestMigration153 runs migration 153 against a genuine version-152 database
// holding a mapping: model_mappings.image_edit_drop_first arrives as a not-null
// integer column defaulting to 0 (no existing mapping needs the sd-server
// workaround), the pre-existing mapping reads back false, the flag round-trips
// through the store, and replaying the migration is harmless.
func TestMigration153(t *testing.T) {
	forEachDialectMigratedTo(t, 152, func(t *testing.T, s *SQLStore) {
		ctx := context.Background()
		now := time.Date(2026, 12, 20, 12, 0, 0, 0, time.UTC)
		if cols := tableColumns(ctx, t, s, "model_mappings"); slices.Contains(cols, "image_edit_drop_first") {
			t.Fatalf("model_mappings already has the column at v152: %v", cols)
		}
		mustExec(ctx, t, s, `insert into ai_servers (id, name, domain, provider, endpoint, status, health_status, created_at, updated_at) values (?, ?, ?, ?, ?, ?, ?, ?, ?)`,
			"srv_m153", "S", "m153.example.test", routing.ProviderStableDiffusionCpp, "http://m153.example.test:1234", routing.ServerStatusActive, routing.HealthHealthy, now, now)
		mustExec(ctx, t, s, `insert into applications (id, server_id, type, port, scheme, api_flavors, priority, weight, timeout_ms, affinity_ttl_seconds, status, created_at, updated_at) values (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
			"app_m153", "srv_m153", routing.ProviderStableDiffusionCpp, 1234, "http", routing.APIFlavorOpenAI, 1, 1, 30000, 300, routing.ServerStatusActive, now, now)
		mustExec(ctx, t, s, `insert into model_mappings (id, application_id, gateway_model_name, app_model_name, status, created_at, updated_at) values (?, ?, ?, ?, ?, ?, ?)`,
			"map_pre153", "app_m153", "img", "up", routing.ServerStatusActive, now, now)

		if err := s.Migrate(ctx); err != nil {
			t.Fatalf("migrate to head: %v", err)
		}
		raw, ok := tableColumnDecls(ctx, t, s, "model_mappings")["image_edit_drop_first"]
		if !ok {
			t.Fatal("model_mappings lacks image_edit_drop_first after migration 153")
		}
		if d := strings.ToLower(raw); !strings.Contains(d, "int") || !strings.Contains(d, "not null") || !strings.Contains(d, "0") {
			t.Errorf("column = %q, want integer not null default 0", raw)
		}
		pre, err := s.MappingByID(ctx, "map_pre153")
		if err != nil || pre.ImageEditDropFirst {
			t.Fatalf("pre-upgrade mapping: err=%v flag=%v, want false", err, pre.ImageEditDropFirst)
		}
		pre.ImageEditDropFirst, pre.UpdatedAt = true, now.Add(time.Minute)
		if err := s.UpdateMapping(ctx, pre); err != nil {
			t.Fatalf("update: %v", err)
		}
		if got, err := s.MappingByID(ctx, "map_pre153"); err != nil || !got.ImageEditDropFirst {
			t.Fatalf("after update: err=%v flag=%v, want true", err, got.ImageEditDropFirst)
		}
		if err := s.CreateMapping(ctx, routing.ModelMapping{ID: "map_new153", ApplicationID: "app_m153", GatewayModelName: "img2", AppModelName: "up2", Status: routing.ServerStatusActive, ImageEditDropFirst: true, CreatedAt: now, UpdatedAt: now}); err != nil {
			t.Fatalf("create: %v", err)
		}
		if got, err := s.MappingByID(ctx, "map_new153"); err != nil || !got.ImageEditDropFirst {
			t.Fatalf("created mapping: err=%v flag=%v, want true", err, got.ImageEditDropFirst)
		}
		if err := s.Migrate(ctx); err != nil {
			t.Fatalf("re-migrate: %v", err)
		}
		tx, err := s.db.BeginTx(ctx, nil)
		if err != nil {
			t.Fatal(err)
		}
		if err := migration153Up(ctx, tx, s.dl); err != nil {
			_ = tx.Rollback()
			t.Fatalf("re-running migration153Up: %v", err)
		}
		if err := tx.Commit(); err != nil {
			t.Fatal(err)
		}
	})
}
