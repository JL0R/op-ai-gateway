// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package store

import (
	"context"
	"reflect"
	"testing"
	"time"
)

// TestMigration150 runs migration 150 against a genuine version-149 database:
// mcp_signing_keys arrives empty with kid as its key and a nullable rotated_at,
// and replaying the migration is harmless.
func TestMigration150(t *testing.T) {
	forEachDialectMigratedTo(t, 149, func(t *testing.T, s *SQLStore) {
		ctx := context.Background()
		if _, err := s.db.ExecContext(ctx, `select 1 from mcp_signing_keys`); err == nil {
			t.Fatal("mcp_signing_keys exists at v149")
		}
		if err := s.Migrate(ctx); err != nil {
			t.Fatal(err)
		}
		tx, err := s.db.BeginTx(ctx, nil)
		if err != nil {
			t.Fatal(err)
		}
		if err := migration150Up(ctx, tx, s.dl); err != nil {
			_ = tx.Rollback()
			t.Fatalf("re-running migration150Up: %v", err)
		}
		if err := tx.Commit(); err != nil {
			t.Fatal(err)
		}
		want := []string{"activate_at", "created_at", "kid", "private_key", "public_jwk", "rotated_at"}
		if got := tableColumns(ctx, t, s, "mcp_signing_keys"); !reflect.DeepEqual(got, want) {
			t.Fatalf("columns = %v, want %v", got, want)
		}
		now := time.Date(2026, 12, 19, 12, 0, 0, 0, time.UTC)
		ins := `insert into mcp_signing_keys (kid, private_key, public_jwk, created_at, activate_at) values (?, 'enc:x', '{}', ?, ?)`
		mustExec(ctx, t, s, ins, "k1", now, now)
		if _, err := s.db.ExecContext(ctx, s.dl.rebind(ins), "k1", now, now); err == nil {
			t.Error("a duplicate kid was accepted")
		}
		var rotated *time.Time
		if err := s.db.QueryRowContext(ctx, s.dl.rebind(`select rotated_at from mcp_signing_keys where kid = ?`), "k1").Scan(&rotated); err != nil || rotated != nil {
			t.Errorf("rotated_at = %v, %v; want null", rotated, err)
		}
	})
}
