// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"op-ai-gateway/internal/routing"
	"slices"
	"time"
)

// WorkloadKinds lists the server's kinds in canonical order; none is empty.
func (s *SQLStore) WorkloadKinds(ctx context.Context, serverID string) ([]routing.WorkloadKind, error) {
	rows, err := s.query(ctx, `select kind, hypervisor from workload_server_kinds where server_id = ?`, serverID)
	if err != nil {
		return nil, fmt.Errorf("list workload kinds: %w", err)
	}
	defer rows.Close()
	var kinds []routing.WorkloadKind
	for rows.Next() {
		var k routing.WorkloadKind
		if err := rows.Scan(&k.Kind, &k.Hypervisor); err != nil {
			return nil, fmt.Errorf("scan workload kind: %w", err)
		}
		kinds = append(kinds, k)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("list workload kinds: %w", err)
	}
	out, err := routing.NormalizeWorkloadKinds(kinds)
	if err != nil {
		return nil, fmt.Errorf("stored workload kinds: %w", err)
	}
	return out, nil
}

// ReplaceWorkloadKinds atomically replaces the server's kinds (delete then
// insert in one transaction). An invalid set is rejected before any write; an
// unknown server is ErrNotFound.
func (s *SQLStore) ReplaceWorkloadKinds(ctx context.Context, serverID string, kinds []routing.WorkloadKind) error {
	normalized, err := routing.NormalizeWorkloadKinds(kinds)
	if err != nil {
		return err
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("replace workload kinds tx: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	// Re-check the role inside the transaction. Postgres locks the server row
	// so a concurrent role removal, replace or delete waits for this commit;
	// SQLite serializes writers and needs no lock clause.
	lock := ""
	if s.dl.name() == "postgres" {
		lock = " for update"
	}
	var stored string
	err = tx.QueryRowContext(ctx, s.dl.rebind(`select roles from ai_servers where id = ?`+lock), serverID).Scan(&stored)
	if errors.Is(err, sql.ErrNoRows) {
		return ErrNotFound
	}
	if err != nil {
		return fmt.Errorf("check server: %w", err)
	}
	if !slices.Contains(decodeServerRoles(stored), routing.ServerRoleWorkload) {
		return ErrNotFound
	}
	if _, err := tx.ExecContext(ctx, s.dl.rebind(`delete from workload_server_kinds where server_id = ?`), serverID); err != nil {
		return fmt.Errorf("clear workload kinds: %w", err)
	}
	now := time.Now().UTC()
	for _, k := range normalized {
		if _, err := tx.ExecContext(ctx, s.dl.rebind(`
			insert into workload_server_kinds (server_id, kind, hypervisor, created_at)
			values (?, ?, ?, ?)`), serverID, k.Kind, k.Hypervisor, now); err != nil {
			return fmt.Errorf("insert workload kind: %w", err)
		}
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("commit workload kinds: %w", err)
	}
	return nil
}
