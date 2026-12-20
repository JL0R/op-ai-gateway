// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package store

import (
	"context"
	"reflect"
	"testing"
	"time"
)

func oauthRowCount(ctx context.Context, t *testing.T, s *SQLStore, table string) int {
	t.Helper()
	var n int
	if err := s.db.QueryRowContext(ctx, `select count(*) from `+table).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

// TestMigration152 runs migration 152 against a genuine version-151 database:
// the four OAuth tables arrive empty, replaying is harmless, and the foreign keys
// cascade a deleted user or API token into its grants, codes and tokens.
func TestMigration152(t *testing.T) {
	forEachDialectMigratedTo(t, 151, func(t *testing.T, s *SQLStore) {
		ctx := context.Background()
		if _, err := s.db.ExecContext(ctx, `select 1 from oauth_grants`); err == nil {
			t.Fatal("oauth_grants exists at v151")
		}
		if err := s.Migrate(ctx); err != nil {
			t.Fatal(err)
		}
		tx, err := s.db.BeginTx(ctx, nil)
		if err != nil {
			t.Fatal(err)
		}
		if err := migration152Up(ctx, tx, s.dl); err != nil {
			_ = tx.Rollback()
			t.Fatalf("re-running migration152Up: %v", err)
		}
		if err := tx.Commit(); err != nil {
			t.Fatal(err)
		}
		want := map[string][]string{
			"oauth_clients": {"client_id", "client_name", "created_at", "fetched_at", "id", "kind", "last_used_at", "redirect_uris"},
			"oauth_grants":  {"client_id", "client_name", "created_at", "id", "last_used_at", "parent_token_id", "resource", "user_id"},
			"oauth_codes":   {"client_id", "client_name", "code_challenge", "code_hash", "expires_at", "parent_token_id", "redirect_uri", "resource", "used", "user_id"},
			"oauth_tokens":  {"client_id", "expires_at", "family_id", "grant_id", "kind", "resource", "revoked", "rotated_at", "token_hash"},
		}
		for table, cols := range want {
			if got := tableColumns(ctx, t, s, table); !reflect.DeepEqual(got, cols) {
				t.Errorf("%s columns = %v, want %v", table, got, cols)
			}
		}
		// The daily client prune asks "does a grant still name this client_id?"
		// for every candidate, so oauth_grants is indexed on client_id.
		for idx, cols := range map[string][]string{
			"idx_oauth_grants_user":         {"user_id"},
			"idx_oauth_grants_parent_token": {"parent_token_id"},
			"idx_oauth_grants_client":       {"client_id"},
		} {
			if got := indexColumnNames(ctx, t, s, idx); !reflect.DeepEqual(got, cols) {
				t.Errorf("index %s columns = %v, want %v", idx, got, cols)
			}
		}

		now := time.Date(2026, 12, 19, 12, 0, 0, 0, time.UTC)
		seed := func(user, tok string) {
			t.Helper()
			if err := s.CreateUser(ctx, newTestUser(user, user+"@example.test", now)); err != nil {
				t.Fatal(err)
			}
			rec := testTokenRecord(now)
			rec.ID, rec.UserID = tok, user
			if err := s.CreatePlainToken(ctx, rec, "secret-"+tok); err != nil {
				t.Fatal(err)
			}
			mustExec(ctx, t, s, `insert into oauth_grants (id, user_id, parent_token_id, client_id, client_name, resource, created_at, last_used_at) values (?, ?, ?, 'c', 'C', 'r', ?, ?)`,
				"g_"+tok, user, tok, now, now)
			mustExec(ctx, t, s, `insert into oauth_tokens (token_hash, kind, grant_id, family_id, client_id, resource, expires_at) values (?, 'access', ?, 'f', 'c', 'r', ?)`,
				"h_"+tok, "g_"+tok, now)
			mustExec(ctx, t, s, `insert into oauth_codes (code_hash, user_id, parent_token_id, client_id, redirect_uri, resource, code_challenge, expires_at) values (?, ?, ?, 'c', 'u', 'r', 'ch', ?)`,
				"code_"+tok, user, tok, now)
		}
		seed("u_a", "tok_a")
		seed("u_b", "tok_b")
		for _, table := range []string{"oauth_grants", "oauth_tokens", "oauth_codes"} {
			if n := oauthRowCount(ctx, t, s, table); n != 2 {
				t.Fatalf("%s rows = %d, want 2", table, n)
			}
		}
		// Deleting the API token cascades to its grant, the grant's tokens and its codes.
		mustExec(ctx, t, s, `delete from api_tokens where id = ?`, "tok_a")
		for _, table := range []string{"oauth_grants", "oauth_tokens", "oauth_codes"} {
			if n := oauthRowCount(ctx, t, s, table); n != 1 {
				t.Errorf("after token delete %s rows = %d, want 1", table, n)
			}
		}
		// Deleting the user cascades the rest.
		mustExec(ctx, t, s, `delete from users where id = ?`, "u_b")
		for _, table := range []string{"oauth_grants", "oauth_tokens", "oauth_codes"} {
			if n := oauthRowCount(ctx, t, s, table); n != 0 {
				t.Errorf("after user delete %s rows = %d, want 0", table, n)
			}
		}
	})
}
