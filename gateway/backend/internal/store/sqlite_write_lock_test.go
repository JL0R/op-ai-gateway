// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package store

import (
	"context"
	"database/sql"
	"op-ai-gateway/internal/routing"
	"testing"
	"time"
)

// holdSQLiteWriteLock takes the database's write lock on a connection of its
// own (BEGIN IMMEDIATE) and gives it up after hold, the way a concurrent
// writer (the health loop, a benchmark run) holds it for the length of its
// transaction. The returned channel yields the result of that COMMIT.
func holdSQLiteWriteLock(ctx context.Context, t *testing.T, st *SQLStore, hold time.Duration) <-chan error {
	t.Helper()
	holder, err := st.db.Conn(ctx)
	if err != nil {
		t.Fatalf("acquire the lock holder's connection: %v", err)
	}
	if _, err := holder.ExecContext(ctx, "begin immediate"); err != nil {
		_ = holder.Close()
		t.Fatalf("take the write lock: %v", err)
	}
	released := make(chan error, 1)
	done := make(chan struct{})
	time.AfterFunc(hold, func() {
		defer close(done)
		_, err := holder.ExecContext(ctx, "commit")
		_ = holder.Close()
		released <- err
	})
	// Never leave the test while the holder still owns its connection.
	t.Cleanup(func() { <-done })
	return released
}

// TestSQLiteWriteTransactionWaitsOutAnotherWriter pins that a write
// transaction that reads before it writes waits for another connection's
// write lock (busy_timeout) instead of failing at once with SQLITE_BUSY.
//
// A transaction begun DEFERRED holds a read lock after its first read. When
// its first write then finds the write lock taken, SQLite returns SQLITE_BUSY
// immediately and skips the busy handler, since waiting with a read lock held
// could deadlock. That is how SetRuntimeSpecGPUs ("clear spec gpus") failed in
// CI while the health loop was writing, and how the benchmark override lease
// was then left in place. Every write transaction therefore takes the write
// lock when it begins (_txlock=immediate in sqliteDSN), where the busy handler
// does wait.
func TestSQLiteWriteTransactionWaitsOutAnotherWriter(t *testing.T) {
	const hold = 300 * time.Millisecond
	now := time.Date(2026, 12, 20, 12, 0, 0, 0, time.UTC)

	t.Run("SetRuntimeSpecGPUs", func(t *testing.T) {
		ctx := context.Background()
		st := openMigratedTestSQLite(t)
		t.Cleanup(func() { _ = st.Close() })
		spec := seedRPCHeadSpec(ctx, t, st, "busy", now)
		gpus := []routing.RuntimeSpecGPU{{GPUVendor: routing.GPUVendorNVIDIA, GPUIndex: 0, VRAMEstimateMB: 4000}}

		released := holdSQLiteWriteLock(ctx, t, st, hold)
		if err := st.SetRuntimeSpecGPUs(ctx, spec, gpus); err != nil {
			t.Fatalf("SetRuntimeSpecGPUs while another connection held the write lock: %v, want it to wait and succeed", err)
		}
		if err := <-released; err != nil {
			t.Fatalf("lock holder commit: %v", err)
		}
		got, err := st.RuntimeSpecGPUs(ctx, spec)
		if err != nil || len(got) != 1 || got[0].VRAMEstimateMB != 4000 {
			t.Fatalf("spec gpus after the wait = %+v, %v; want the one row written", got, err)
		}
	})

	t.Run("any read-then-write transaction", func(t *testing.T) {
		ctx := context.Background()
		st := openMigratedTestSQLite(t)
		t.Cleanup(func() { _ = st.Close() })
		if _, err := st.db.ExecContext(ctx, `create table lock_probe (n integer)`); err != nil {
			t.Fatalf("create probe table: %v", err)
		}

		released := holdSQLiteWriteLock(ctx, t, st, hold)
		if err := readThenWrite(ctx, st.db); err != nil {
			t.Fatalf("read-then-write transaction while another connection held the write lock: %v, want it to wait and succeed", err)
		}
		if err := <-released; err != nil {
			t.Fatalf("lock holder commit: %v", err)
		}
	})

	t.Run("a read-only transaction does not take the write lock", func(t *testing.T) {
		ctx := context.Background()
		st := openMigratedTestSQLite(t)
		t.Cleanup(func() { _ = st.Close() })

		holdSQLiteWriteLock(ctx, t, st, hold)
		start := time.Now()
		tx, err := st.db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
		if err != nil {
			t.Fatalf("begin read-only: %v", err)
		}
		defer func() { _ = tx.Rollback() }()
		var n int
		if err := tx.QueryRowContext(ctx, `select count(*) from schema_migrations`).Scan(&n); err != nil {
			t.Fatalf("read inside the read-only transaction: %v", err)
		}
		if waited := time.Since(start); waited >= hold {
			t.Fatalf("read-only transaction waited %v for the write lock; it must read beside a writer", waited)
		}
	})
}

func readThenWrite(ctx context.Context, db *sql.DB) error {
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	var n int
	if err := tx.QueryRowContext(ctx, `select count(*) from lock_probe`).Scan(&n); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `insert into lock_probe (n) values (?)`, n+1); err != nil {
		return err
	}
	return tx.Commit()
}
