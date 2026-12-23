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

// TestMigration162TokenCodexImageTarget runs migration 162 against a genuine
// version-161 database holding a token: api_tokens.codex_image_target arrives
// as a not-null text column defaulting to auto (ordinary name resolution, so no
// existing token changes behaviour), it has no foreign key (a mapping id that
// no longer exists is storable, the setting just lapses), it round-trips
// through the store, an unrecognised value is stored as auto, a bearer lookup
// carries it, and replaying the migration is harmless.
func TestMigration162TokenCodexImageTarget(t *testing.T) {
	forEachDialectMigratedTo(t, 161, func(t *testing.T, s *SQLStore) {
		ctx := context.Background()
		now := time.Date(2026, 12, 23, 12, 0, 0, 0, time.UTC)
		if cols := tableColumns(ctx, t, s, "api_tokens"); slices.Contains(cols, "codex_image_target") {
			t.Fatalf("api_tokens already has the column at v161: %v", cols)
		}
		if err := createUserAtBaseline(ctx, s, newTestUser("u_m162", "m162@example.test", now)); err != nil {
			t.Fatalf("seed user: %v", err)
		}
		seedBaselineToken(ctx, t, s, "tok_pre162", "u_m162", "Pre", "hash-pre162", now)

		if err := s.Migrate(ctx); err != nil {
			t.Fatalf("migrate to head: %v", err)
		}
		raw, ok := tableColumnDecls(ctx, t, s, "api_tokens")["codex_image_target"]
		if !ok {
			t.Fatal("api_tokens lacks codex_image_target after migration 162")
		}
		if d := strings.ToLower(raw); !strings.Contains(d, "text") || !strings.Contains(d, "not null") {
			t.Errorf("column = %q, want not-null text", raw)
		}
		tok, err := s.TokenByID(ctx, "tok_pre162")
		if err != nil || tok.CodexImageTarget != "auto" {
			t.Fatalf("pre-upgrade token: err=%v target=%q, want auto", err, tok.CodexImageTarget)
		}
		// No foreign key: an id naming no mapping is storable and reads back.
		tok.CodexImageTarget = "mapping:map_gone"
		if err := s.UpdateTokenMetadata(ctx, tok); err != nil {
			t.Fatalf("update: %v", err)
		}
		if got, err := s.TokenByID(ctx, "tok_pre162"); err != nil || got.CodexImageTarget != "mapping:map_gone" {
			t.Fatalf("after update: err=%v target=%q", err, got.CodexImageTarget)
		}
		tok.CodexImageTarget = "off"
		if err := s.UpdateTokenMetadata(ctx, tok); err != nil {
			t.Fatalf("update off: %v", err)
		}
		if got, err := s.TokenByID(ctx, "tok_pre162"); err != nil || got.CodexImageTarget != "off" {
			t.Fatalf("after update off: err=%v target=%q", err, got.CodexImageTarget)
		}
		// An unset or unrecognised value is stored as auto.
		for _, bad := range []string{"", "bogus", "mapping:"} {
			tok.CodexImageTarget = bad
			if err := s.UpdateTokenMetadata(ctx, tok); err != nil {
				t.Fatalf("update %q: %v", bad, err)
			}
			if got, err := s.TokenByID(ctx, "tok_pre162"); err != nil || got.CodexImageTarget != "auto" {
				t.Fatalf("value %q stored as %q (err=%v), want auto", bad, got.CodexImageTarget, err)
			}
		}
		// A created token carries its target, and the bearer lookup hands it on.
		rec := testTokenRecord(now)
		rec.ID, rec.UserID, rec.CodexImageTarget = "tok_new162", "u_m162", "mapping:map_x"
		if err := s.CreatePlainToken(ctx, rec, "secret-m162"); err != nil {
			t.Fatal(err)
		}
		if got, err := s.TokenByID(ctx, "tok_new162"); err != nil || got.CodexImageTarget != "mapping:map_x" {
			t.Fatalf("created token target = %q, %v", got.CodexImageTarget, err)
		}
		if got, ok := s.LookupBearer("Bearer secret-m162"); !ok || got.CodexImageTarget != "mapping:map_x" {
			t.Fatalf("bearer lookup CodexImageTarget = %q, %v; want mapping:map_x", got.CodexImageTarget, ok)
		}

		if err := s.Migrate(ctx); err != nil {
			t.Fatalf("re-migrate: %v", err)
		}
		tx, err := s.db.BeginTx(ctx, nil)
		if err != nil {
			t.Fatal(err)
		}
		if err := migration162Up(ctx, tx, s.dl); err != nil {
			_ = tx.Rollback()
			t.Fatalf("re-running migration162Up: %v", err)
		}
		if err := tx.Commit(); err != nil {
			t.Fatal(err)
		}
	})
}

func TestNormalizeCodexImageTarget(t *testing.T) {
	for in, want := range map[string]string{
		"":             "auto",
		"auto":         "auto",
		"off":          "off",
		"mapping:m_1":  "mapping:m_1",
		"mapping:":     "auto",
		"bogus":        "auto",
		"OFF":          "auto",
		"mapping: m_1": "auto",
	} {
		if got := normalizeCodexImageTarget(in); got != want {
			t.Errorf("normalizeCodexImageTarget(%q) = %q, want %q", in, got, want)
		}
	}
}
