// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"op-ai-gateway/internal/routing"
	"strings"
	"time"
)

const mcpServerColumns = `id, slug, name, description, kind, enabled, settings, created_at, updated_at, container_id`

// mcpSettingsText is the stored settings text: an empty value is the default
// empty object.
func mcpSettingsText(s routing.McpServer) string {
	if len(s.Settings) == 0 {
		return `{}`
	}
	return string(s.Settings)
}

// CreateMcpServer inserts an instance and returns it as stored. A duplicate id
// or slug is ErrConflict.
func (s *SQLStore) CreateMcpServer(ctx context.Context, srv routing.McpServer) (routing.McpServer, error) {
	_, err := s.exec(ctx, `insert into mcp_servers (`+mcpServerColumns+`) values (?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		srv.ID, srv.Slug, srv.Name, srv.Description, srv.Kind, srv.Enabled, mcpSettingsText(srv), srv.CreatedAt, srv.UpdatedAt, nullString(srv.ContainerID))
	if err != nil {
		if s.dl.isForeignKeyViolation(err) {
			return routing.McpServer{}, ErrNotFound
		}
		if s.dl.isUniqueViolation(err) {
			return routing.McpServer{}, ErrConflict
		}
		return routing.McpServer{}, fmt.Errorf("create mcp server: %w", err)
	}
	return s.McpServer(ctx, srv.ID)
}

// UpdateMcpServer writes every column except id, slug, container_id and created_at and
// returns the stored row. An unknown id is ErrNotFound.
func (s *SQLStore) UpdateMcpServer(ctx context.Context, srv routing.McpServer) (routing.McpServer, error) {
	res, err := s.exec(ctx, `update mcp_servers set name = ?, description = ?, kind = ?, enabled = ?, settings = ?, updated_at = ?
		where id = ?`,
		srv.Name, srv.Description, srv.Kind, srv.Enabled, mcpSettingsText(srv), srv.UpdatedAt, srv.ID)
	if err != nil {
		return routing.McpServer{}, fmt.Errorf("update mcp server: %w", err)
	}
	if err := requireAffected(res); err != nil {
		return routing.McpServer{}, err
	}
	return s.McpServer(ctx, srv.ID)
}

// DeleteMcpServer removes the instance; the foreign keys cascade its links,
// token selections and image ids. The call records stay. An unknown id is
// ErrNotFound.
func (s *SQLStore) DeleteMcpServer(ctx context.Context, id string) error {
	res, err := s.exec(ctx, `delete from mcp_servers where id = ?`, id)
	if err != nil {
		return fmt.Errorf("delete mcp server: %w", err)
	}
	return requireAffected(res)
}

// McpServer returns the instance by id, or ErrNotFound.
func (s *SQLStore) McpServer(ctx context.Context, id string) (routing.McpServer, error) {
	return scanMcpServer(s.queryRow(ctx, `select `+mcpServerColumns+` from mcp_servers where id = ?`, id))
}

// McpServerBySlug returns the instance by slug, or ErrNotFound.
func (s *SQLStore) McpServerBySlug(ctx context.Context, slug string) (routing.McpServer, error) {
	return scanMcpServer(s.queryRow(ctx, `select `+mcpServerColumns+` from mcp_servers where slug = ?`, slug))
}

// McpServerByContainer returns the instance running in the container
// definition, or ErrNotFound.
func (s *SQLStore) McpServerByContainer(ctx context.Context, containerID string) (routing.McpServer, error) {
	return scanMcpServer(s.queryRow(ctx, `select `+mcpServerColumns+` from mcp_servers where container_id = ?`, containerID))
}

// McpServers lists every instance ordered by id.
func (s *SQLStore) McpServers(ctx context.Context) ([]routing.McpServer, error) {
	rows, err := s.query(ctx, `select `+mcpServerColumns+` from mcp_servers order by id`)
	if err != nil {
		return nil, fmt.Errorf("list mcp servers: %w", err)
	}
	defer rows.Close()
	out := make([]routing.McpServer, 0)
	for rows.Next() {
		srv, err := scanMcpServer(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, srv)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("list mcp servers: %w", err)
	}
	return out, nil
}

func scanMcpServer(row rowScanner) (routing.McpServer, error) {
	var srv routing.McpServer
	var enabled int64
	var settings string
	var containerID sql.NullString
	err := row.Scan(&srv.ID, &srv.Slug, &srv.Name, &srv.Description, &srv.Kind, &enabled, &settings, &srv.CreatedAt, &srv.UpdatedAt, &containerID)
	if errors.Is(err, sql.ErrNoRows) {
		return routing.McpServer{}, ErrNotFound
	}
	if err != nil {
		return routing.McpServer{}, fmt.Errorf("scan mcp server: %w", err)
	}
	srv.Enabled = enabled != 0
	srv.ContainerID = containerID.String
	srv.Settings = json.RawMessage(settings)
	srv.CreatedAt, srv.UpdatedAt = srv.CreatedAt.UTC(), srv.UpdatedAt.UTC()
	return srv, nil
}

// SetResourceGroupMcpServer links the server into the group, idempotent on the
// unique pair. An unknown group or server is ErrNotFound (FK).
func (s *SQLStore) SetResourceGroupMcpServer(ctx context.Context, rgID, serverID string) error {
	_, err := s.exec(ctx, `insert into resource_group_mcp_servers (resource_group_id, mcp_server_id, created_at)
		values (?, ?, ?) on conflict (resource_group_id, mcp_server_id) do nothing`,
		rgID, serverID, time.Now().UTC())
	if err != nil {
		if s.dl.isForeignKeyViolation(err) {
			return ErrNotFound
		}
		return fmt.Errorf("set resource group mcp server: %w", err)
	}
	return nil
}

// RemoveResourceGroupMcpServer unlinks; a no-op when not linked.
func (s *SQLStore) RemoveResourceGroupMcpServer(ctx context.Context, rgID, serverID string) error {
	if _, err := s.exec(ctx, `delete from resource_group_mcp_servers where resource_group_id = ? and mcp_server_id = ?`, rgID, serverID); err != nil {
		return fmt.Errorf("remove resource group mcp server: %w", err)
	}
	return nil
}

// ResourceGroupMcpServers lists the linked server ids ordered by link time then
// id. Always non-nil.
func (s *SQLStore) ResourceGroupMcpServers(ctx context.Context, rgID string) ([]string, error) {
	return s.queryStrings(ctx, `select mcp_server_id from resource_group_mcp_servers where resource_group_id = ? order by created_at, mcp_server_id`, "list resource group mcp servers", rgID)
}

// ResourceGroupsByMcpServer lists the ids of the groups the server is linked
// into, sorted. Always non-nil.
func (s *SQLStore) ResourceGroupsByMcpServer(ctx context.Context, serverID string) ([]string, error) {
	return s.queryStrings(ctx, `select resource_group_id from resource_group_mcp_servers where mcp_server_id = ? order by resource_group_id`, "list resource groups by mcp server", serverID)
}

// McpServerIDsInResourceGroups returns the distinct server ids linked into any
// of rgIDs, sorted. Always non-nil.
func (s *SQLStore) McpServerIDsInResourceGroups(ctx context.Context, rgIDs []string) ([]string, error) {
	if len(rgIDs) == 0 {
		return []string{}, nil
	}
	args := make([]any, len(rgIDs))
	for i, id := range rgIDs {
		args[i] = id
	}
	placeholders := strings.TrimSuffix(strings.Repeat("?,", len(rgIDs)), ",")
	return s.queryStrings(ctx, `select distinct mcp_server_id from resource_group_mcp_servers where resource_group_id in (`+placeholders+`) order by mcp_server_id`, "list mcp server ids in resource groups", args...)
}

// TokenMcpServers lists the server ids the token selected (token_mcp_servers),
// sorted. Always non-nil. An unknown token is ErrNotFound.
func (s *SQLStore) TokenMcpServers(ctx context.Context, tokenID string) ([]string, error) {
	var found string
	err := s.queryRow(ctx, `select id from api_tokens where id = ?`, tokenID).Scan(&found)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, fmt.Errorf("check token: %w", err)
	}
	return s.queryStrings(ctx, `select mcp_server_id from token_mcp_servers where token_id = ? order by mcp_server_id`, "list token mcp servers", tokenID)
}

// ReplaceTokenMcpServers makes serverIDs the token's whole selection in one
// transaction (duplicates collapse). An unknown token or server is ErrNotFound
// (FK) and leaves the old selection untouched. Concurrent replaces of one
// token serialize, so the last writer's set wins, never their union.
func (s *SQLStore) ReplaceTokenMcpServers(ctx context.Context, tokenID string, serverIDs []string) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("replace token mcp servers tx: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	// The existence check is a no-op write of the token row, which serializes
	// concurrent replaces of one token: postgres (READ COMMITTED) row-locks it,
	// so the second delete runs after the first commit and sees its rows
	// (a plain select let both deletes see only committed rows and both
	// inserts survive, a union); SQLite takes its write lock here, before any
	// read, so the second writer waits instead of failing a lock upgrade.
	res, err := tx.ExecContext(ctx, s.dl.rebind(`update api_tokens set id = id where id = ?`), tokenID)
	if err != nil {
		return fmt.Errorf("lock token: %w", err)
	}
	if n, err := res.RowsAffected(); err != nil {
		return fmt.Errorf("lock token: %w", err)
	} else if n == 0 {
		return ErrNotFound
	}
	if _, err := tx.ExecContext(ctx, s.dl.rebind(`delete from token_mcp_servers where token_id = ?`), tokenID); err != nil {
		return fmt.Errorf("clear token mcp servers: %w", err)
	}
	for _, id := range serverIDs {
		if _, err := tx.ExecContext(ctx, s.dl.rebind(`insert into token_mcp_servers (token_id, mcp_server_id)
			values (?, ?) on conflict (token_id, mcp_server_id) do nothing`), tokenID, id); err != nil {
			if s.dl.isForeignKeyViolation(err) {
				return ErrNotFound
			}
			return fmt.Errorf("set token mcp server: %w", err)
		}
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("commit token mcp servers: %w", err)
	}
	return nil
}

// RemoveMcpServerFromTokens is a no-op here: the token_mcp_servers foreign key
// cascades when the server row is deleted. It exists for the in-memory
// directory, which has no cascade.
func (s *SQLStore) RemoveMcpServerFromTokens(context.Context, string) error {
	return nil
}

// McpUserCredentials returns the user's credentials for the server, or
// ErrNotFound.
func (s *SQLStore) McpUserCredentials(ctx context.Context, userID, serverID string) (routing.McpUserCredentials, error) {
	var c routing.McpUserCredentials
	var values string
	err := s.queryRow(ctx, `select user_id, server_id, credential_values, version, updated_at
		from mcp_user_credentials where user_id = ? and server_id = ?`, userID, serverID).
		Scan(&c.UserID, &c.ServerID, &values, &c.Version, &c.UpdatedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return routing.McpUserCredentials{}, ErrNotFound
	}
	if err != nil {
		return routing.McpUserCredentials{}, fmt.Errorf("read mcp user credentials: %w", err)
	}
	c.Values = json.RawMessage(values)
	c.UpdatedAt = c.UpdatedAt.UTC()
	return c, nil
}

// PutMcpUserCredentials upserts the values, incrementing the version in the
// same statement, and returns the stored row. An unknown user or server is
// ErrNotFound (the foreign keys).
func (s *SQLStore) PutMcpUserCredentials(ctx context.Context, c routing.McpUserCredentials) (routing.McpUserCredentials, error) {
	values := string(c.Values)
	if values == "" {
		values = `{}`
	}
	_, err := s.exec(ctx, `insert into mcp_user_credentials (user_id, server_id, credential_values, version, updated_at)
		values (?, ?, ?, 1, ?)
		on conflict (user_id, server_id) do update set
			credential_values = excluded.credential_values,
			version = mcp_user_credentials.version + 1,
			updated_at = excluded.updated_at`,
		c.UserID, c.ServerID, values, c.UpdatedAt)
	if err != nil {
		if s.dl.isForeignKeyViolation(err) {
			return routing.McpUserCredentials{}, ErrNotFound
		}
		return routing.McpUserCredentials{}, fmt.Errorf("put mcp user credentials: %w", err)
	}
	return s.McpUserCredentials(ctx, c.UserID, c.ServerID)
}

// PutMcpUserCredentialsIf writes only when the stored version is
// expectedVersion (0 = no row): an insert that does nothing on a conflict, or an
// update guarded by the version. No affected row is ErrConflict.
func (s *SQLStore) PutMcpUserCredentialsIf(ctx context.Context, c routing.McpUserCredentials, expectedVersion int) (routing.McpUserCredentials, error) {
	values := string(c.Values)
	if values == "" {
		values = `{}`
	}
	var res sql.Result
	var err error
	if expectedVersion == 0 {
		res, err = s.exec(ctx, `insert into mcp_user_credentials (user_id, server_id, credential_values, version, updated_at)
			values (?, ?, ?, 1, ?) on conflict (user_id, server_id) do nothing`, c.UserID, c.ServerID, values, c.UpdatedAt)
	} else {
		res, err = s.exec(ctx, `update mcp_user_credentials set credential_values = ?, version = version + 1, updated_at = ?
			where user_id = ? and server_id = ? and version = ?`, values, c.UpdatedAt, c.UserID, c.ServerID, expectedVersion)
	}
	if err != nil {
		if s.dl.isForeignKeyViolation(err) {
			return routing.McpUserCredentials{}, ErrNotFound
		}
		return routing.McpUserCredentials{}, fmt.Errorf("put mcp user credentials: %w", err)
	}
	if n, rerr := res.RowsAffected(); rerr != nil || n == 0 {
		if rerr != nil {
			return routing.McpUserCredentials{}, fmt.Errorf("put mcp user credentials: %w", rerr)
		}
		return routing.McpUserCredentials{}, ErrConflict
	}
	return s.McpUserCredentials(ctx, c.UserID, c.ServerID)
}

// DeleteMcpUserCredentials removes the row; a no-op when none exists.
func (s *SQLStore) DeleteMcpUserCredentials(ctx context.Context, userID, serverID string) error {
	if _, err := s.exec(ctx, `delete from mcp_user_credentials where user_id = ? and server_id = ?`, userID, serverID); err != nil {
		return fmt.Errorf("delete mcp user credentials: %w", err)
	}
	return nil
}

// McpSigningKeys lists every signing key, oldest first.
func (s *SQLStore) McpSigningKeys(ctx context.Context) ([]routing.McpSigningKey, error) {
	rows, err := s.query(ctx, `select kid, private_key, public_jwk, created_at, activate_at, rotated_at
		from mcp_signing_keys order by created_at, kid`)
	if err != nil {
		return nil, fmt.Errorf("list mcp signing keys: %w", err)
	}
	defer rows.Close()
	out := []routing.McpSigningKey{}
	for rows.Next() {
		var k routing.McpSigningKey
		var rotated sql.NullTime
		if err := rows.Scan(&k.KID, &k.PrivateKey, &k.PublicJWK, &k.CreatedAt, &k.ActivateAt, &rotated); err != nil {
			return nil, fmt.Errorf("scan mcp signing key: %w", err)
		}
		k.CreatedAt, k.ActivateAt = k.CreatedAt.UTC(), k.ActivateAt.UTC()
		if rotated.Valid {
			t := rotated.Time.UTC()
			k.RotatedAt = &t
		}
		out = append(out, k)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("list mcp signing keys: %w", err)
	}
	return out, nil
}

// InsertMcpSigningKey stores a key; a duplicate kid is ErrConflict.
func (s *SQLStore) InsertMcpSigningKey(ctx context.Context, k routing.McpSigningKey) error {
	var rotated any
	if k.RotatedAt != nil {
		rotated = k.RotatedAt.UTC()
	}
	activate := k.ActivateAt
	if activate.IsZero() {
		activate = k.CreatedAt
	}
	_, err := s.exec(ctx, `insert into mcp_signing_keys (kid, private_key, public_jwk, created_at, activate_at, rotated_at)
		values (?, ?, ?, ?, ?, ?)`, k.KID, k.PrivateKey, k.PublicJWK, k.CreatedAt.UTC(), activate.UTC(), rotated)
	if err != nil {
		if s.dl.isUniqueViolation(err) {
			return ErrConflict
		}
		return fmt.Errorf("insert mcp signing key: %w", err)
	}
	return nil
}

// MarkMcpSigningKeyRotated sets rotated_at once (a time in the future is the
// moment the key stops signing). A kid that does not exist is
// ErrNotFound; an already rotated key keeps its first time.
func (s *SQLStore) MarkMcpSigningKeyRotated(ctx context.Context, kid string, at time.Time) error {
	res, err := s.exec(ctx, `update mcp_signing_keys set rotated_at = ? where kid = ? and rotated_at is null`, at.UTC(), kid)
	if err != nil {
		return fmt.Errorf("rotate mcp signing key: %w", err)
	}
	if n, rerr := res.RowsAffected(); rerr == nil && n > 0 {
		return nil
	}
	var one int
	err = s.queryRow(ctx, `select 1 from mcp_signing_keys where kid = ?`, kid).Scan(&one)
	if errors.Is(err, sql.ErrNoRows) {
		return ErrNotFound
	}
	if err != nil {
		return fmt.Errorf("rotate mcp signing key: %w", err)
	}
	return nil
}

// DeleteMcpSigningKeysRotatedBefore deletes the rotated keys older than t.
func (s *SQLStore) DeleteMcpSigningKeysRotatedBefore(ctx context.Context, t time.Time) (int64, error) {
	res, err := s.exec(ctx, `delete from mcp_signing_keys where rotated_at is not null and rotated_at < ?`, t.UTC())
	if err != nil {
		return 0, fmt.Errorf("delete mcp signing keys: %w", err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return 0, fmt.Errorf("delete mcp signing keys: %w", err)
	}
	return n, nil
}
