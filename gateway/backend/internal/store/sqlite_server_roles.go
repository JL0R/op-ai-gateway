// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package store

import (
	"context"
	"fmt"
	"op-ai-gateway/internal/routing"
	"slices"
	"strings"
)

// encodeServerRoles stores roles comma-joined in canonical order. No roles at
// all is the default [ai]; an unknown role is routing.ErrServerRoleUnknown.
func encodeServerRoles(roles []string) (string, error) {
	if len(roles) == 0 {
		return routing.ServerRoleAI, nil
	}
	normalized, err := routing.NormalizeServerRoles(roles)
	if err != nil {
		return "", err
	}
	return strings.Join(normalized, ","), nil
}

// decodeServerRoles reads the stored list back; an empty or unreadable value
// is [ai].
func decodeServerRoles(stored string) []string {
	normalized, err := routing.NormalizeServerRoles(strings.Split(stored, ","))
	if err != nil {
		return []string{routing.ServerRoleAI}
	}
	return normalized
}

// UpdateServerRoles writes only roles, with a targeted UPDATE. An invalid set
// is rejected before any write; an unknown id is ErrNotFound. When the new set
// lacks the workload role the server's workload kinds go in the same
// transaction, so re-adding the role later starts from none.
func (s *SQLiteStore) UpdateServerRoles(ctx context.Context, id string, roles []string) error {
	normalized, err := routing.NormalizeServerRoles(roles)
	if err != nil {
		return err
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("update server roles tx: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	result, err := tx.ExecContext(ctx, s.dl.rebind(`update ai_servers set roles = ? where id = ?`), strings.Join(normalized, ","), id)
	if err != nil {
		return fmt.Errorf("update server roles: %w", err)
	}
	if err := requireAffected(result); err != nil {
		return err
	}
	if !slices.Contains(normalized, routing.ServerRoleWorkload) {
		if _, err := tx.ExecContext(ctx, s.dl.rebind(`delete from workload_server_kinds where server_id = ?`), id); err != nil {
			return fmt.Errorf("clear workload kinds: %w", err)
		}
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("commit server roles: %w", err)
	}
	return nil
}
