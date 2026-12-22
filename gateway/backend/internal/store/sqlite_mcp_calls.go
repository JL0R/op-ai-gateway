// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"op-ai-gateway/internal/routing"
	"time"
)

const mcpToolCallColumns = `id, at, server_id, server_slug, tool, user_id, service_id, token_id, project_id, endpoint,
	duration_ms, outcome, error_code, client_name, client_version, oauth_client_id, agent_session_id`

// InsertMcpToolCall appends one call record. A duplicate id is ErrConflict.
func (s *SQLStore) InsertMcpToolCall(ctx context.Context, c routing.McpToolCall) error {
	_, err := s.exec(ctx, `insert into mcp_tool_calls (`+mcpToolCallColumns+`)
		values (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		c.ID, c.At, c.ServerID, c.ServerSlug, c.Tool, c.UserID, c.ServiceID, c.TokenID, c.ProjectID, c.Endpoint,
		c.DurationMs, c.Outcome, c.ErrorCode, c.ClientName, c.ClientVersion, c.OAuthClientID, c.AgentSessionID)
	if err != nil {
		if s.dl.isUniqueViolation(err) {
			return ErrConflict
		}
		return fmt.Errorf("insert mcp tool call: %w", err)
	}
	return nil
}

// McpToolCallsByServer lists the server's newest calls first, at most limit.
func (s *SQLStore) McpToolCallsByServer(ctx context.Context, serverID string, limit int) ([]routing.McpToolCall, error) {
	return s.listMcpToolCalls(ctx, `server_id`, serverID, limit)
}

// McpToolCallsByToken lists the token's newest calls first, at most limit.
func (s *SQLStore) McpToolCallsByToken(ctx context.Context, tokenID string, limit int) ([]routing.McpToolCall, error) {
	return s.listMcpToolCalls(ctx, `token_id`, tokenID, limit)
}

// listMcpToolCalls filters on one of two fixed column names (never caller
// text), so the string concatenation cannot inject.
func (s *SQLStore) listMcpToolCalls(ctx context.Context, column, value string, limit int) ([]routing.McpToolCall, error) {
	rows, err := s.query(ctx, `select `+mcpToolCallColumns+` from mcp_tool_calls where `+column+` = ?
		order by at desc, id desc limit ?`, value, max(limit, 0))
	if err != nil {
		return nil, fmt.Errorf("list mcp tool calls: %w", err)
	}
	defer rows.Close()
	out := make([]routing.McpToolCall, 0)
	for rows.Next() {
		var c routing.McpToolCall
		if err := rows.Scan(&c.ID, &c.At, &c.ServerID, &c.ServerSlug, &c.Tool, &c.UserID, &c.ServiceID, &c.TokenID,
			&c.ProjectID, &c.Endpoint, &c.DurationMs, &c.Outcome, &c.ErrorCode, &c.ClientName, &c.ClientVersion,
			&c.OAuthClientID, &c.AgentSessionID); err != nil {
			return nil, fmt.Errorf("scan mcp tool call: %w", err)
		}
		c.At = c.At.UTC()
		out = append(out, c)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("list mcp tool calls: %w", err)
	}
	return out, nil
}

// PruneMcpToolCalls deletes the records older than before and returns how many.
func (s *SQLStore) PruneMcpToolCalls(ctx context.Context, before time.Time) (int64, error) {
	res, err := s.exec(ctx, `delete from mcp_tool_calls where at < ?`, before)
	if err != nil {
		return 0, fmt.Errorf("prune mcp tool calls: %w", err)
	}
	return rowsDeleted(res)
}

func rowsDeleted(res sql.Result) (int64, error) {
	n, err := res.RowsAffected()
	if err != nil {
		return 0, fmt.Errorf("read rows affected: %w", err)
	}
	return n, nil
}

// InsertMcpImage stores the image and, in the same transaction, deletes the
// principal's oldest images beyond maxPerPrincipal (below 1 keeps no limit). An
// unknown server is ErrNotFound (FK), a duplicate id ErrConflict.
func (s *SQLStore) InsertMcpImage(ctx context.Context, img routing.McpImage, maxPerPrincipal int) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("insert mcp image tx: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	args := sanitizeArgs([]any{
		img.ID, img.ServerID, img.Principal, img.TokenID, img.CreatedAt, img.ExpiresAt,
		img.MimeType, img.KeyVersion, img.Blob,
	})
	if _, err := tx.ExecContext(ctx, s.dl.rebind(`insert into mcp_images
		(id, server_id, principal, token_id, created_at, expires_at, mime_type, key_version, blob)
		values (?, ?, ?, ?, ?, ?, ?, ?, ?)`), args...); err != nil {
		if s.dl.isForeignKeyViolation(err) {
			return ErrNotFound
		}
		if s.dl.isUniqueViolation(err) {
			return ErrConflict
		}
		return fmt.Errorf("insert mcp image: %w", err)
	}
	if maxPerPrincipal >= 1 {
		if _, err := tx.ExecContext(ctx, s.dl.rebind(`delete from mcp_images where principal = ? and id not in (
			select id from mcp_images where principal = ? order by created_at desc, id desc limit ?)`),
			img.Principal, img.Principal, maxPerPrincipal); err != nil {
			return fmt.Errorf("evict mcp images: %w", err)
		}
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("commit mcp image: %w", err)
	}
	return nil
}

// McpImage returns the image by id, payload included, or ErrNotFound.
func (s *SQLStore) McpImage(ctx context.Context, id string) (routing.McpImage, error) {
	var img routing.McpImage
	err := s.queryRow(ctx, `select id, server_id, principal, token_id, created_at, expires_at, mime_type, key_version, blob
		from mcp_images where id = ?`, id).Scan(&img.ID, &img.ServerID, &img.Principal, &img.TokenID, &img.CreatedAt,
		&img.ExpiresAt, &img.MimeType, &img.KeyVersion, &img.Blob)
	if errors.Is(err, sql.ErrNoRows) {
		return routing.McpImage{}, ErrNotFound
	}
	if err != nil {
		return routing.McpImage{}, fmt.Errorf("scan mcp image: %w", err)
	}
	img.CreatedAt, img.ExpiresAt = img.CreatedAt.UTC(), img.ExpiresAt.UTC()
	return img, nil
}

// PruneExpiredMcpImages deletes the images whose expires_at is before now and
// returns how many.
func (s *SQLStore) PruneExpiredMcpImages(ctx context.Context, now time.Time) (int64, error) {
	res, err := s.exec(ctx, `delete from mcp_images where expires_at < ?`, now)
	if err != nil {
		return 0, fmt.Errorf("prune mcp images: %w", err)
	}
	return rowsDeleted(res)
}

// McpToolCallCountsBySession counts the calls of each given session id.
func (s *SQLStore) McpToolCallCountsBySession(ctx context.Context, sessionIDs []string) (map[string]int64, error) {
	return s.countBySession(ctx, "mcp tool call counts", "mcp_tool_calls", sessionIDs)
}

// countBySession groups table's rows by agent_session_id for the given ids. table is a
// fixed name of this package (never caller text).
func (s *SQLStore) countBySession(ctx context.Context, what, table string, sessionIDs []string) (map[string]int64, error) {
	out := make(map[string]int64)
	ids := make([]string, 0, len(sessionIDs))
	for _, id := range sessionIDs {
		if id != "" {
			ids = append(ids, id)
		}
	}
	if len(ids) == 0 {
		return out, nil
	}
	ph, args := inList(ids)
	rows, err := s.query(ctx, `select agent_session_id, count(*) from `+table+`
		where agent_session_id in (`+ph+`) group by agent_session_id`, args...)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", what, err)
	}
	defer rows.Close()
	for rows.Next() {
		var id string
		var n int64
		if err := rows.Scan(&id, &n); err != nil {
			return nil, fmt.Errorf("%s: scan: %w", what, err)
		}
		out[id] = n
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("%s: %w", what, err)
	}
	return out, nil
}
