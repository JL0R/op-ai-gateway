// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"op-ai-gateway/internal/routing"
)

const vaultEntryColumns = `id, owner_user_id, name, kind, value, version, host, path_prefix, username, allow_push,
	base_url, header_name, header_prefix, allow_private_address, release_allowed, release_env, created_at, updated_at`

const vaultAccessColumns = `id, entry_id, entry_name, agent_session_id, user_id, kind, outcome, bytes, at`

// CreateVaultEntry inserts the entry and returns it as stored. A second entry
// with the same name for the same owner (or two shared ones) is ErrConflict.
func (s *SQLStore) CreateVaultEntry(ctx context.Context, e routing.VaultEntry) (routing.VaultEntry, error) {
	_, err := s.exec(ctx, `insert into vault_entries (`+vaultEntryColumns+`) values (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		e.ID, nullStringPtr(e.OwnerUserID), e.Name, e.Kind, e.Value, e.Version, e.Host, e.PathPrefix, e.Username, e.AllowPush,
		e.BaseURL, e.HeaderName, e.HeaderPrefix, e.AllowPrivateAddress, e.ReleaseAllowed, e.ReleaseEnv, e.CreatedAt, e.UpdatedAt)
	if err != nil {
		if s.dl.isUniqueViolation(err) {
			return routing.VaultEntry{}, ErrConflict
		}
		return routing.VaultEntry{}, fmt.Errorf("create vault entry: %w", err)
	}
	return s.VaultEntryByID(ctx, e.ID)
}

// UpdateVaultEntry writes every column except id, owner_user_id, name and
// created_at and returns the stored row.
func (s *SQLStore) UpdateVaultEntry(ctx context.Context, e routing.VaultEntry) (routing.VaultEntry, error) {
	res, err := s.exec(ctx, `update vault_entries set kind = ?, value = ?, version = ?, host = ?, path_prefix = ?, username = ?,
		allow_push = ?, base_url = ?, header_name = ?, header_prefix = ?, allow_private_address = ?, release_allowed = ?,
		release_env = ?, updated_at = ? where id = ?`,
		e.Kind, e.Value, e.Version, e.Host, e.PathPrefix, e.Username, e.AllowPush, e.BaseURL, e.HeaderName, e.HeaderPrefix,
		e.AllowPrivateAddress, e.ReleaseAllowed, e.ReleaseEnv, e.UpdatedAt, e.ID)
	if err != nil {
		return routing.VaultEntry{}, fmt.Errorf("update vault entry: %w", err)
	}
	if err := requireAffected(res); err != nil {
		return routing.VaultEntry{}, err
	}
	return s.VaultEntryByID(ctx, e.ID)
}

// DeleteVaultEntry removes the entry; its grants and links cascade, the access
// log stays.
func (s *SQLStore) DeleteVaultEntry(ctx context.Context, id string) error {
	res, err := s.exec(ctx, `delete from vault_entries where id = ?`, id)
	if err != nil {
		return fmt.Errorf("delete vault entry: %w", err)
	}
	return requireAffected(res)
}

// VaultEntryByID returns the entry or ErrNotFound.
func (s *SQLStore) VaultEntryByID(ctx context.Context, id string) (routing.VaultEntry, error) {
	return scanVaultEntry(s.queryRow(ctx, `select `+vaultEntryColumns+` from vault_entries where id = ?`, id))
}

// VaultEntriesByOwner lists the owner's entries ordered by name; a nil owner
// lists the shared entries. Always non-nil.
func (s *SQLStore) VaultEntriesByOwner(ctx context.Context, ownerUserID *string) ([]routing.VaultEntry, error) {
	var rows *sql.Rows
	var err error
	if ownerUserID == nil {
		rows, err = s.query(ctx, `select `+vaultEntryColumns+` from vault_entries where owner_user_id is null order by name, id`)
	} else {
		rows, err = s.query(ctx, `select `+vaultEntryColumns+` from vault_entries where owner_user_id = ? order by name, id`, *ownerUserID)
	}
	if err != nil {
		return nil, fmt.Errorf("list vault entries: %w", err)
	}
	defer rows.Close()
	out := make([]routing.VaultEntry, 0)
	for rows.Next() {
		e, err := scanVaultEntry(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, e)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("list vault entries: %w", err)
	}
	return out, nil
}

func scanVaultEntry(row rowScanner) (routing.VaultEntry, error) {
	var e routing.VaultEntry
	var owner sql.NullString
	var push, private, release int64
	err := row.Scan(&e.ID, &owner, &e.Name, &e.Kind, &e.Value, &e.Version, &e.Host, &e.PathPrefix, &e.Username, &push,
		&e.BaseURL, &e.HeaderName, &e.HeaderPrefix, &private, &release, &e.ReleaseEnv, &e.CreatedAt, &e.UpdatedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return routing.VaultEntry{}, ErrNotFound
	}
	if err != nil {
		return routing.VaultEntry{}, fmt.Errorf("scan vault entry: %w", err)
	}
	if owner.Valid {
		v := owner.String
		e.OwnerUserID = &v
	}
	e.AllowPush, e.AllowPrivateAddress, e.ReleaseAllowed = push != 0, private != 0, release != 0
	e.CreatedAt, e.UpdatedAt = e.CreatedAt.UTC(), e.UpdatedAt.UTC()
	return e, nil
}

// SetVaultEntryAgents makes templateIDs the entry's whole grant set.
func (s *SQLStore) SetVaultEntryAgents(ctx context.Context, entryID string, templateIDs []string) error {
	return s.replaceLinkSet(ctx, linkSet{
		what: "set vault entry agents", lockTable: "vault_entries", lockID: entryID,
		deleteSQL: `delete from vault_entry_agents where entry_id = ?`,
		insertSQL: `insert into vault_entry_agents (entry_id, template_id) values (?, ?) on conflict (entry_id, template_id) do nothing`,
	}, templateIDs)
}

// VaultEntryAgents lists the granted template ids, sorted. Always non-nil.
func (s *SQLStore) VaultEntryAgents(ctx context.Context, entryID string) ([]string, error) {
	return s.queryStrings(ctx, `select template_id from vault_entry_agents where entry_id = ? order by template_id`, "list vault entry agents", entryID)
}

// SetVaultEntryResourceGroups makes rgIDs the entry's whole group set.
func (s *SQLStore) SetVaultEntryResourceGroups(ctx context.Context, entryID string, rgIDs []string) error {
	return s.replaceLinkSet(ctx, linkSet{
		what: "set vault entry resource groups", lockTable: "vault_entries", lockID: entryID,
		deleteSQL: `delete from resource_group_vault_entries where entry_id = ?`,
		insertSQL: `insert into resource_group_vault_entries (entry_id, resource_group_id, created_at) values (?, ?, ?)
			on conflict (resource_group_id, entry_id) do nothing`,
		withTime: true,
	}, rgIDs)
}

// VaultEntryIDsInResourceGroups returns the distinct entry ids linked into any
// of rgIDs, sorted. Always non-nil.
func (s *SQLStore) VaultEntryIDsInResourceGroups(ctx context.Context, rgIDs []string) ([]string, error) {
	if len(rgIDs) == 0 {
		return []string{}, nil
	}
	ph, args := inList(rgIDs)
	return s.queryStrings(ctx, `select distinct entry_id from resource_group_vault_entries where resource_group_id in (`+ph+`) order by entry_id`,
		"list vault entry ids in resource groups", args...)
}

// AppendVaultAccess writes one access log row; an empty id is generated.
func (s *SQLStore) AppendVaultAccess(ctx context.Context, a routing.VaultAccess) error {
	if a.ID == "" {
		a.ID = routing.NewVaultAccessID()
	}
	_, err := s.exec(ctx, `insert into vault_access_log (`+vaultAccessColumns+`) values (?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		a.ID, a.EntryID, a.EntryName, a.AgentSessionID, a.UserID, a.Kind, a.Outcome, a.Bytes, a.At)
	if err != nil {
		if s.dl.isUniqueViolation(err) {
			return ErrConflict
		}
		return fmt.Errorf("append vault access: %w", err)
	}
	return nil
}

// VaultAccessByEntry lists the entry's access rows, newest first, at most limit
// (below 1 means 100).
func (s *SQLStore) VaultAccessByEntry(ctx context.Context, entryID string, limit int) ([]routing.VaultAccess, error) {
	if limit < 1 {
		limit = 100
	}
	rows, err := s.query(ctx, `select `+vaultAccessColumns+` from vault_access_log where entry_id = ? order by at desc, id desc limit ?`, entryID, limit)
	if err != nil {
		return nil, fmt.Errorf("list vault access: %w", err)
	}
	defer rows.Close()
	out := make([]routing.VaultAccess, 0)
	for rows.Next() {
		var a routing.VaultAccess
		if err := rows.Scan(&a.ID, &a.EntryID, &a.EntryName, &a.AgentSessionID, &a.UserID, &a.Kind, &a.Outcome, &a.Bytes, &a.At); err != nil {
			return nil, fmt.Errorf("scan vault access: %w", err)
		}
		a.At = a.At.UTC()
		out = append(out, a)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("list vault access: %w", err)
	}
	return out, nil
}

// VaultAccessCountsBySession counts the log rows of each given session id.
func (s *SQLStore) VaultAccessCountsBySession(ctx context.Context, sessionIDs []string) (map[string]int64, error) {
	return s.countBySession(ctx, "vault access counts", "vault_access_log", sessionIDs)
}
