// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package store

import (
	"context"
	"slices"
	"strings"
	"testing"
	"time"
)

// TestMigration148TokenHostedWebSearch runs migration 148 against a genuine
// version-147 database holding a token: api_tokens.hosted_web_search_server_id
// arrives as a not-null text column defaulting to the empty string (the setting is off for
// every existing token), it has no foreign key (a value naming no server is
// storable), it round-trips through the store, and replaying the migration is
// harmless.
func TestMigration148TokenHostedWebSearch(t *testing.T) {
	forEachDialectMigratedTo(t, 147, func(t *testing.T, s *SQLStore) {
		ctx := context.Background()
		now := time.Date(2026, 12, 19, 12, 0, 0, 0, time.UTC)
		if cols := tableColumns(ctx, t, s, "api_tokens"); slices.Contains(cols, "hosted_web_search_server_id") {
			t.Fatalf("api_tokens already has the column at v147: %v", cols)
		}
		if err := createUserAtBaseline(ctx, s, newTestUser("u_m148", "m148@example.test", now)); err != nil {
			t.Fatalf("seed user: %v", err)
		}
		seedBaselineToken(ctx, t, s, "tok_pre148", "u_m148", "Pre", "hash-pre148", now)

		if err := s.Migrate(ctx); err != nil {
			t.Fatalf("migrate to head: %v", err)
		}
		raw, ok := tableColumnDecls(ctx, t, s, "api_tokens")["hosted_web_search_server_id"]
		if !ok {
			t.Fatal("api_tokens lacks hosted_web_search_server_id after migration 148")
		}
		if d := strings.ToLower(raw); !strings.Contains(d, "text") || !strings.Contains(d, "not null") {
			t.Errorf("column = %q, want not-null text", raw)
		}
		tok, err := s.TokenByID(ctx, "tok_pre148")
		if err != nil || tok.HostedWebSearchServerID != "" {
			t.Fatalf("pre-upgrade token: err=%v id=%q, want empty", err, tok.HostedWebSearchServerID)
		}
		// No foreign key: an id naming no server is storable and reads back.
		tok.HostedWebSearchServerID = "mcp_gone"
		if err := s.UpdateTokenMetadata(ctx, tok); err != nil {
			t.Fatalf("update: %v", err)
		}
		if got, err := s.TokenByID(ctx, "tok_pre148"); err != nil || got.HostedWebSearchServerID != "mcp_gone" {
			t.Fatalf("after update: err=%v id=%q", err, got.HostedWebSearchServerID)
		}
		if err := s.Migrate(ctx); err != nil {
			t.Fatalf("re-migrate: %v", err)
		}
		tx, err := s.db.BeginTx(ctx, nil)
		if err != nil {
			t.Fatal(err)
		}
		if err := migration148Up(ctx, tx, s.dl); err != nil {
			_ = tx.Rollback()
			t.Fatalf("re-running migration148Up: %v", err)
		}
		if err := tx.Commit(); err != nil {
			t.Fatal(err)
		}
	})
}
