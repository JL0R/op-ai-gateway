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

// TestMigration163TokenCodexSearchMode runs migration 163 against a genuine
// version-162 database holding a token: api_tokens.codex_search_mode arrives as
// a not-null text column defaulting to auto (OpenAI searches for subscription
// models, the gateway otherwise, so no existing token changes behaviour), it
// round-trips through the store, an unrecognised value is stored as auto, a
// bearer lookup carries it, and replaying the migration is harmless.
func TestMigration163TokenCodexSearchMode(t *testing.T) {
	forEachDialectMigratedTo(t, 162, func(t *testing.T, s *SQLStore) {
		ctx := context.Background()
		now := time.Date(2026, 12, 23, 12, 0, 0, 0, time.UTC)
		if cols := tableColumns(ctx, t, s, "api_tokens"); slices.Contains(cols, "codex_search_mode") {
			t.Fatalf("api_tokens already has the column at v162: %v", cols)
		}
		if err := createUserAtBaseline(ctx, s, newTestUser("u_m163", "m163@example.test", now)); err != nil {
			t.Fatalf("seed user: %v", err)
		}
		seedBaselineToken(ctx, t, s, "tok_pre163", "u_m163", "Pre", "hash-pre163", now)

		if err := s.Migrate(ctx); err != nil {
			t.Fatalf("migrate to head: %v", err)
		}
		raw, ok := tableColumnDecls(ctx, t, s, "api_tokens")["codex_search_mode"]
		if !ok {
			t.Fatal("api_tokens lacks codex_search_mode after migration 163")
		}
		if d := strings.ToLower(raw); !strings.Contains(d, "text") || !strings.Contains(d, "not null") {
			t.Errorf("column = %q, want not-null text", raw)
		}
		tok, err := s.TokenByID(ctx, "tok_pre163")
		if err != nil || tok.CodexSearchMode != "auto" {
			t.Fatalf("pre-upgrade token: err=%v mode=%q, want auto", err, tok.CodexSearchMode)
		}
		for _, v := range []string{"gateway", "vendor", "off"} {
			tok.CodexSearchMode = v
			if err := s.UpdateTokenMetadata(ctx, tok); err != nil {
				t.Fatalf("update %q: %v", v, err)
			}
			if got, err := s.TokenByID(ctx, "tok_pre163"); err != nil || got.CodexSearchMode != v {
				t.Fatalf("after update %q: err=%v mode=%q", v, err, got.CodexSearchMode)
			}
		}
		// An unset or unrecognised value is stored as auto.
		for _, bad := range []string{"", "bogus", "GATEWAY"} {
			tok.CodexSearchMode = bad
			if err := s.UpdateTokenMetadata(ctx, tok); err != nil {
				t.Fatalf("update %q: %v", bad, err)
			}
			if got, err := s.TokenByID(ctx, "tok_pre163"); err != nil || got.CodexSearchMode != "auto" {
				t.Fatalf("value %q stored as %q (err=%v), want auto", bad, got.CodexSearchMode, err)
			}
		}
		// A created token carries its mode, and the bearer lookup hands it on.
		rec := testTokenRecord(now)
		rec.ID, rec.UserID, rec.CodexSearchMode = "tok_new163", "u_m163", "gateway"
		if err := s.CreatePlainToken(ctx, rec, "secret-m163"); err != nil {
			t.Fatal(err)
		}
		if got, err := s.TokenByID(ctx, "tok_new163"); err != nil || got.CodexSearchMode != "gateway" {
			t.Fatalf("created token mode = %q, %v", got.CodexSearchMode, err)
		}
		if got, ok := s.LookupBearer("Bearer secret-m163"); !ok || got.CodexSearchMode != "gateway" {
			t.Fatalf("bearer lookup CodexSearchMode = %q, %v; want gateway", got.CodexSearchMode, ok)
		}

		if err := s.Migrate(ctx); err != nil {
			t.Fatalf("re-migrate: %v", err)
		}
		tx, err := s.db.BeginTx(ctx, nil)
		if err != nil {
			t.Fatal(err)
		}
		if err := migration163Up(ctx, tx, s.dl); err != nil {
			_ = tx.Rollback()
			t.Fatalf("re-running migration163Up: %v", err)
		}
		if err := tx.Commit(); err != nil {
			t.Fatal(err)
		}
	})
}

func TestNormalizeCodexSearchMode(t *testing.T) {
	for in, want := range map[string]string{
		"":        "auto",
		"auto":    "auto",
		"gateway": "gateway",
		"vendor":  "vendor",
		"off":     "off",
		"OFF":     "auto",
		" off":    "auto",
		"bogus":   "auto",
	} {
		if got := normalizeCodexSearchMode(in); got != want {
			t.Errorf("normalizeCodexSearchMode(%q) = %q, want %q", in, got, want)
		}
	}
}
