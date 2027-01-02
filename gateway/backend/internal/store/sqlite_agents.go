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

const agentTemplateColumns = `id, slug, name, description, container_id, owner_user_id, repo_url, repo_ref,
	repo_user_editable, repo_hosts, max_sessions, idle_timeout_seconds, max_session_seconds, approval,
	bind_run_token_address, approval_wait_seconds, task_permission_wait_seconds, initial_mode, default_model,
	sync_mode, sync_interval_seconds, workspace_uid, workspace_gid, state_dir, catalog_allow_http,
	created_at, updated_at`

const agentSessionColumns = `id, chat_id, user_id, template_id, parent_token_id, origin, repo_url, repo_ref,
	acp_session_id, instance_key, state, end_reason, created_at, started_at, ended_at, last_activity_at, vault_entry_ids,
	resumed_from, resume_mode, worktree_key, state_dir, state_clean`

const agentRunTokenColumns = `token_hash, session_id, parent_token_id, token_sealed, created_at, expires_at, revoked`

// encodeStringList renders a list as the stored JSON text; nil is "[]".
func encodeStringList(list []string) string {
	if len(list) == 0 {
		return "[]"
	}
	b, err := json.Marshal(list)
	if err != nil {
		return "[]"
	}
	return string(b)
}

// decodeStringList parses a stored JSON list; an empty list reads back nil, as
// in the memory store.
func decodeStringList(text string) ([]string, error) {
	var list []string
	if text == "" {
		return nil, nil
	}
	if err := json.Unmarshal([]byte(text), &list); err != nil {
		return nil, err
	}
	if len(list) == 0 {
		return nil, nil
	}
	return list, nil
}

// nullStringPtr is the bound value of an optional text column: nil for a nil
// pointer.
func nullStringPtr(p *string) any {
	if p == nil {
		return nil
	}
	return *p
}

// --- Templates ---

// CreateAgentTemplate inserts the template and returns it as stored. See
// routing.AgentStore for the error mapping.
func (s *SQLStore) CreateAgentTemplate(ctx context.Context, t routing.AgentTemplate) (routing.AgentTemplate, error) {
	_, err := s.exec(ctx, `insert into agent_templates (`+agentTemplateColumns+`)
		values (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		t.ID, t.Slug, t.Name, t.Description, t.ContainerID, nullStringPtr(t.OwnerUserID), t.RepoURL, t.RepoRef,
		t.RepoUserEditable, encodeStringList(t.RepoHosts), t.MaxSessions, t.IdleTimeoutSeconds, t.MaxSessionSeconds, t.Approval,
		t.BindRunTokenAddress, t.ApprovalWaitSeconds, t.TaskPermissionWaitSeconds, t.InitialMode, t.DefaultModel,
		t.SyncMode, t.SyncIntervalSeconds, t.WorkspaceUID, t.WorkspaceGID, t.StateDir, t.CatalogAllowHTTP,
		t.CreatedAt, t.UpdatedAt)
	if err != nil {
		if s.dl.isForeignKeyViolation(err) {
			return routing.AgentTemplate{}, ErrNotFound
		}
		if s.dl.isUniqueViolation(err) {
			var one int
			if qerr := s.queryRow(ctx, `select 1 from agent_templates where slug = ?`, t.Slug).Scan(&one); qerr == nil {
				return routing.AgentTemplate{}, routing.ErrSlugTaken
			}
			return routing.AgentTemplate{}, ErrConflict
		}
		return routing.AgentTemplate{}, fmt.Errorf("create agent template: %w", err)
	}
	return s.AgentTemplateByID(ctx, t.ID)
}

// UpdateAgentTemplate writes every column except id, slug, container_id and
// created_at and returns the stored row.
func (s *SQLStore) UpdateAgentTemplate(ctx context.Context, t routing.AgentTemplate) (routing.AgentTemplate, error) {
	res, err := s.exec(ctx, `update agent_templates set name = ?, description = ?, owner_user_id = ?, repo_url = ?, repo_ref = ?,
		repo_user_editable = ?, repo_hosts = ?, max_sessions = ?, idle_timeout_seconds = ?, max_session_seconds = ?, approval = ?,
		bind_run_token_address = ?, approval_wait_seconds = ?, task_permission_wait_seconds = ?, initial_mode = ?, default_model = ?,
		sync_mode = ?, sync_interval_seconds = ?, workspace_uid = ?, workspace_gid = ?, state_dir = ?, catalog_allow_http = ?,
		updated_at = ? where id = ?`,
		t.Name, t.Description, nullStringPtr(t.OwnerUserID), t.RepoURL, t.RepoRef,
		t.RepoUserEditable, encodeStringList(t.RepoHosts), t.MaxSessions, t.IdleTimeoutSeconds, t.MaxSessionSeconds, t.Approval,
		t.BindRunTokenAddress, t.ApprovalWaitSeconds, t.TaskPermissionWaitSeconds, t.InitialMode, t.DefaultModel,
		t.SyncMode, t.SyncIntervalSeconds, t.WorkspaceUID, t.WorkspaceGID, t.StateDir, t.CatalogAllowHTTP,
		t.UpdatedAt, t.ID)
	if err != nil {
		return routing.AgentTemplate{}, fmt.Errorf("update agent template: %w", err)
	}
	if err := requireAffected(res); err != nil {
		return routing.AgentTemplate{}, err
	}
	return s.AgentTemplateByID(ctx, t.ID)
}

// DeleteAgentTemplate removes the template; the foreign keys cascade its
// sessions, run tokens, links and grants.
func (s *SQLStore) DeleteAgentTemplate(ctx context.Context, id string) error {
	res, err := s.exec(ctx, `delete from agent_templates where id = ?`, id)
	if err != nil {
		return fmt.Errorf("delete agent template: %w", err)
	}
	return requireAffected(res)
}

// AgentTemplateByID returns the template or ErrNotFound.
func (s *SQLStore) AgentTemplateByID(ctx context.Context, id string) (routing.AgentTemplate, error) {
	return scanAgentTemplate(s.queryRow(ctx, `select `+agentTemplateColumns+` from agent_templates where id = ?`, id))
}

// AgentTemplateBySlug returns the template or ErrNotFound.
func (s *SQLStore) AgentTemplateBySlug(ctx context.Context, slug string) (routing.AgentTemplate, error) {
	return scanAgentTemplate(s.queryRow(ctx, `select `+agentTemplateColumns+` from agent_templates where slug = ?`, slug))
}

// AgentTemplates lists every template ordered by id.
func (s *SQLStore) AgentTemplates(ctx context.Context) ([]routing.AgentTemplate, error) {
	rows, err := s.query(ctx, `select `+agentTemplateColumns+` from agent_templates order by id`)
	if err != nil {
		return nil, fmt.Errorf("list agent templates: %w", err)
	}
	defer rows.Close()
	out := make([]routing.AgentTemplate, 0)
	for rows.Next() {
		t, err := scanAgentTemplate(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, t)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("list agent templates: %w", err)
	}
	return out, nil
}

func scanAgentTemplate(row rowScanner) (routing.AgentTemplate, error) {
	var t routing.AgentTemplate
	var owner sql.NullString
	var editable, bind, catalog int64
	var hosts string
	err := row.Scan(&t.ID, &t.Slug, &t.Name, &t.Description, &t.ContainerID, &owner, &t.RepoURL, &t.RepoRef,
		&editable, &hosts, &t.MaxSessions, &t.IdleTimeoutSeconds, &t.MaxSessionSeconds, &t.Approval,
		&bind, &t.ApprovalWaitSeconds, &t.TaskPermissionWaitSeconds, &t.InitialMode, &t.DefaultModel,
		&t.SyncMode, &t.SyncIntervalSeconds, &t.WorkspaceUID, &t.WorkspaceGID, &t.StateDir, &catalog,
		&t.CreatedAt, &t.UpdatedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return routing.AgentTemplate{}, ErrNotFound
	}
	if err != nil {
		return routing.AgentTemplate{}, fmt.Errorf("scan agent template: %w", err)
	}
	if owner.Valid {
		v := owner.String
		t.OwnerUserID = &v
	}
	t.RepoUserEditable, t.BindRunTokenAddress, t.CatalogAllowHTTP = editable != 0, bind != 0, catalog != 0
	if t.RepoHosts, err = decodeStringList(hosts); err != nil {
		return routing.AgentTemplate{}, fmt.Errorf("decode agent template repo hosts: %w", err)
	}
	t.CreatedAt, t.UpdatedAt = t.CreatedAt.UTC(), t.UpdatedAt.UTC()
	return t, nil
}

// linkSet names one link table set for replaceLinkSet. lockTable/lockID name
// the row the set hangs off: the no-op write of that row serializes concurrent
// replaces (see ReplaceTokenMcpServers). deleteSQL takes (key); insertSQL takes
// (key, member), plus now when withTime is set. An absent lock row is
// ErrNotFound, or with missingLockIsNoop a silent no-op that writes nothing.
type linkSet struct {
	what                 string // the operation, for error messages
	lockTable, lockID    string
	deleteSQL, insertSQL string
	withTime             bool
	missingLockIsNoop    bool
}

// replaceLinkSet makes members the whole set of one link table for one key,
// in a transaction.
func (s *SQLStore) replaceLinkSet(ctx context.Context, set linkSet, members []string) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("%s tx: %w", set.what, err)
	}
	defer func() { _ = tx.Rollback() }()
	found, err := s.lockLinkSetRow(ctx, tx, set)
	if err != nil {
		return err
	}
	if !found {
		if set.missingLockIsNoop {
			return nil
		}
		return ErrNotFound
	}
	if _, err := tx.ExecContext(ctx, s.dl.rebind(set.deleteSQL), set.lockID); err != nil {
		return fmt.Errorf("%s clear: %w", set.what, err)
	}
	if err := s.insertLinkMembers(ctx, tx, set, members); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("%s commit: %w", set.what, err)
	}
	return nil
}

// lockLinkSetRow writes the set's lock row (a no-op update) and reports
// whether it exists.
func (s *SQLStore) lockLinkSetRow(ctx context.Context, tx *sql.Tx, set linkSet) (bool, error) {
	res, err := tx.ExecContext(ctx, s.dl.rebind(`update `+set.lockTable+` set id = id where id = ?`), set.lockID)
	if err != nil {
		return false, fmt.Errorf("%s lock: %w", set.what, err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return false, fmt.Errorf("%s lock: %w", set.what, err)
	}
	return n > 0, nil
}

// insertLinkMembers inserts one link row per member; a member that names no
// row (a foreign key violation) is ErrNotFound.
func (s *SQLStore) insertLinkMembers(ctx context.Context, tx *sql.Tx, set linkSet, members []string) error {
	now := time.Now().UTC()
	for _, m := range members {
		args := []any{set.lockID, m}
		if set.withTime {
			args = append(args, now)
		}
		if _, err := tx.ExecContext(ctx, s.dl.rebind(set.insertSQL), sanitizeArgs(args)...); err != nil {
			if s.dl.isForeignKeyViolation(err) {
				return ErrNotFound
			}
			return fmt.Errorf("%s insert: %w", set.what, err)
		}
	}
	return nil
}

// inList renders n placeholders and the matching args for an in (...) clause.
func inList(ids []string) (string, []any) {
	args := make([]any, len(ids))
	for i, id := range ids {
		args[i] = id
	}
	return strings.TrimSuffix(strings.Repeat("?,", len(ids)), ","), args
}

// SetAgentTemplateResourceGroups makes rgIDs the template's whole group set.
func (s *SQLStore) SetAgentTemplateResourceGroups(ctx context.Context, id string, rgIDs []string) error {
	return s.replaceLinkSet(ctx, linkSet{
		what: "set agent template resource groups", lockTable: "agent_templates", lockID: id,
		deleteSQL: `delete from resource_group_agents where template_id = ?`,
		insertSQL: `insert into resource_group_agents (template_id, resource_group_id, created_at) values (?, ?, ?)
			on conflict (resource_group_id, template_id) do nothing`,
		withTime: true,
	}, rgIDs)
}

// AgentTemplateIDsInResourceGroups returns the distinct template ids linked
// into any of rgIDs, sorted. Always non-nil.
func (s *SQLStore) AgentTemplateIDsInResourceGroups(ctx context.Context, rgIDs []string) ([]string, error) {
	if len(rgIDs) == 0 {
		return []string{}, nil
	}
	ph, args := inList(rgIDs)
	return s.queryStrings(ctx, `select distinct template_id from resource_group_agents where resource_group_id in (`+ph+`) order by template_id`,
		"list agent template ids in resource groups", args...)
}

// --- Sessions ---

func agentSessionArgs(a routing.AgentSession) []any {
	return []any{
		a.ID, a.ChatID, a.UserID, a.TemplateID, a.ParentTokenID, a.Origin, a.RepoURL, a.RepoRef,
		a.ACPSessionID, a.InstanceKey, a.State, a.EndReason, a.CreatedAt, a.StartedAt, a.EndedAt, a.LastActivityAt,
		encodeStringList(a.VaultEntryIDs), a.ResumedFrom, a.ResumeMode, a.WorktreeKey, a.StateDir, a.StateClean,
	}
}

// CreateAgentSession inserts the session and returns it as stored. A duplicate
// id is ErrConflict; an unknown chat, user, template or token is ErrNotFound.
func (s *SQLStore) CreateAgentSession(ctx context.Context, a routing.AgentSession) (routing.AgentSession, error) {
	_, err := s.exec(ctx, `insert into agent_sessions (`+agentSessionColumns+`)
		values (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`, agentSessionArgs(a)...)
	if err != nil {
		if s.dl.isForeignKeyViolation(err) {
			return routing.AgentSession{}, ErrNotFound
		}
		if s.dl.isUniqueViolation(err) {
			return routing.AgentSession{}, ErrConflict
		}
		return routing.AgentSession{}, fmt.Errorf("create agent session: %w", err)
	}
	return s.AgentSessionByID(ctx, a.ID)
}

// UpdateAgentSession writes the mutable columns: repo_url, repo_ref,
// acp_session_id, instance_key, state, end_reason, started_at, ended_at,
// last_activity_at, vault_entry_ids, resumed_from, resume_mode, worktree_key,
// state_dir and state_clean.
func (s *SQLStore) UpdateAgentSession(ctx context.Context, a routing.AgentSession) error {
	res, err := s.exec(ctx, `update agent_sessions set repo_url = ?, repo_ref = ?, acp_session_id = ?, instance_key = ?,
		state = ?, end_reason = ?, started_at = ?, ended_at = ?, last_activity_at = ?, vault_entry_ids = ?,
		resumed_from = ?, resume_mode = ?, worktree_key = ?, state_dir = ?, state_clean = ? where id = ?`,
		a.RepoURL, a.RepoRef, a.ACPSessionID, a.InstanceKey, a.State, a.EndReason, a.StartedAt, a.EndedAt,
		a.LastActivityAt, encodeStringList(a.VaultEntryIDs),
		a.ResumedFrom, a.ResumeMode, a.WorktreeKey, a.StateDir, a.StateClean, a.ID)
	if err != nil {
		return fmt.Errorf("update agent session: %w", err)
	}
	return requireAffected(res)
}

// AgentSessionByID returns the session or ErrNotFound.
func (s *SQLStore) AgentSessionByID(ctx context.Context, id string) (routing.AgentSession, error) {
	return scanAgentSession(s.queryRow(ctx, `select `+agentSessionColumns+` from agent_sessions where id = ?`, id))
}

// AgentSessionsByUser lists the user's sessions, newest first.
func (s *SQLStore) AgentSessionsByUser(ctx context.Context, userID string) ([]routing.AgentSession, error) {
	return s.listAgentSessions(ctx, `where user_id = ? order by created_at desc, id desc`, userID)
}

// AgentSessionsByParentToken lists the token's sessions, for the template when
// templateID is not empty, oldest first.
func (s *SQLStore) AgentSessionsByParentToken(ctx context.Context, tokenID, templateID string) ([]routing.AgentSession, error) {
	if templateID == "" {
		return s.listAgentSessions(ctx, `where parent_token_id = ? order by created_at, id`, tokenID)
	}
	return s.listAgentSessions(ctx, `where parent_token_id = ? and template_id = ? order by created_at, id`, tokenID, templateID)
}

// ActiveAgentSessions lists the sessions that are neither ended nor failed,
// oldest first.
func (s *SQLStore) ActiveAgentSessions(ctx context.Context) ([]routing.AgentSession, error) {
	return s.listAgentSessions(ctx, `where state not in (?, ?) order by created_at, id`, routing.AgentStateEnded, routing.AgentStateFailed)
}

// AgentSessionsByTemplates lists the sessions of the templates, newest first,
// at most limit (below 1: routing.DefaultAgentSessionListLimit).
func (s *SQLStore) AgentSessionsByTemplates(ctx context.Context, templateIDs []string, limit int) ([]routing.AgentSession, error) {
	if len(templateIDs) == 0 {
		return []routing.AgentSession{}, nil
	}
	if limit < 1 {
		limit = routing.DefaultAgentSessionListLimit
	}
	ph, args := inList(templateIDs)
	return s.listAgentSessions(ctx, `where template_id in (`+ph+`) order by created_at desc, id desc limit ?`, append(args, limit)...)
}

func (s *SQLStore) listAgentSessions(ctx context.Context, tail string, args ...any) ([]routing.AgentSession, error) {
	rows, err := s.query(ctx, `select `+agentSessionColumns+` from agent_sessions `+tail, args...)
	if err != nil {
		return nil, fmt.Errorf("list agent sessions: %w", err)
	}
	defer rows.Close()
	out := make([]routing.AgentSession, 0)
	for rows.Next() {
		a, err := scanAgentSession(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, a)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("list agent sessions: %w", err)
	}
	return out, nil
}

func scanAgentSession(row rowScanner) (routing.AgentSession, error) {
	var a routing.AgentSession
	var started, ended sql.NullTime
	var vault string
	var stateClean int
	err := row.Scan(&a.ID, &a.ChatID, &a.UserID, &a.TemplateID, &a.ParentTokenID, &a.Origin, &a.RepoURL, &a.RepoRef,
		&a.ACPSessionID, &a.InstanceKey, &a.State, &a.EndReason, &a.CreatedAt, &started, &ended, &a.LastActivityAt, &vault,
		&a.ResumedFrom, &a.ResumeMode, &a.WorktreeKey, &a.StateDir, &stateClean)
	if errors.Is(err, sql.ErrNoRows) {
		return routing.AgentSession{}, ErrNotFound
	}
	if err != nil {
		return routing.AgentSession{}, fmt.Errorf("scan agent session: %w", err)
	}
	a.StateClean = stateClean != 0
	if started.Valid {
		t := started.Time.UTC()
		a.StartedAt = &t
	}
	if ended.Valid {
		t := ended.Time.UTC()
		a.EndedAt = &t
	}
	if a.VaultEntryIDs, err = decodeStringList(vault); err != nil {
		return routing.AgentSession{}, fmt.Errorf("decode agent session vault entries: %w", err)
	}
	a.CreatedAt, a.LastActivityAt = a.CreatedAt.UTC(), a.LastActivityAt.UTC()
	return a, nil
}

// --- Run tokens ---

// PutAgentRunToken stores the session's token and drops an earlier one in the
// same transaction. An unknown session is ErrNotFound.
func (s *SQLStore) PutAgentRunToken(ctx context.Context, t routing.AgentRunToken) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("put agent run token tx: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	if _, err := tx.ExecContext(ctx, s.dl.rebind(`delete from agent_run_tokens where session_id = ?`), t.SessionID); err != nil {
		return fmt.Errorf("clear agent run token: %w", err)
	}
	if _, err := tx.ExecContext(ctx, s.dl.rebind(`insert into agent_run_tokens (`+agentRunTokenColumns+`) values (?, ?, ?, ?, ?, ?, ?)`),
		sanitizeArgs([]any{t.TokenHash, t.SessionID, t.ParentTokenID, t.TokenSealed, t.CreatedAt, t.ExpiresAt, t.Revoked})...); err != nil {
		if s.dl.isForeignKeyViolation(err) {
			return ErrNotFound
		}
		if s.dl.isUniqueViolation(err) {
			return ErrConflict
		}
		return fmt.Errorf("insert agent run token: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("put agent run token commit: %w", err)
	}
	return nil
}

// AgentRunTokenByHash returns the token with the SHA-256 hash or ErrNotFound.
func (s *SQLStore) AgentRunTokenByHash(ctx context.Context, hash string) (routing.AgentRunToken, error) {
	return scanAgentRunToken(s.queryRow(ctx, `select `+agentRunTokenColumns+` from agent_run_tokens where token_hash = ?`, hash))
}

// AgentRunTokenBySession returns the session's token or ErrNotFound.
func (s *SQLStore) AgentRunTokenBySession(ctx context.Context, sessionID string) (routing.AgentRunToken, error) {
	return scanAgentRunToken(s.queryRow(ctx, `select `+agentRunTokenColumns+` from agent_run_tokens where session_id = ?`, sessionID))
}

// RevokeAgentRunToken sets revoked on the session's token; a session without a
// token is ErrNotFound.
func (s *SQLStore) RevokeAgentRunToken(ctx context.Context, sessionID string) error {
	res, err := s.exec(ctx, `update agent_run_tokens set revoked = 1 where session_id = ?`, sessionID)
	if err != nil {
		return fmt.Errorf("revoke agent run token: %w", err)
	}
	return requireAffected(res)
}

func scanAgentRunToken(row rowScanner) (routing.AgentRunToken, error) {
	var t routing.AgentRunToken
	var revoked int64
	err := row.Scan(&t.TokenHash, &t.SessionID, &t.ParentTokenID, &t.TokenSealed, &t.CreatedAt, &t.ExpiresAt, &revoked)
	if errors.Is(err, sql.ErrNoRows) {
		return routing.AgentRunToken{}, ErrNotFound
	}
	if err != nil {
		return routing.AgentRunToken{}, fmt.Errorf("scan agent run token: %w", err)
	}
	t.Revoked = revoked != 0
	t.CreatedAt, t.ExpiresAt = t.CreatedAt.UTC(), t.ExpiresAt.UTC()
	return t, nil
}

// --- Token settings ---

// SetTokenAgents makes templateIDs the token's whole agent selection. An
// unknown token is a no-op (nil, nothing written), as in the memory store,
// which cannot see tokens; the portal checks the token before it calls.
func (s *SQLStore) SetTokenAgents(ctx context.Context, tokenID string, templateIDs []string) error {
	return s.replaceLinkSet(ctx, linkSet{
		what: "set token agents", lockTable: "api_tokens", lockID: tokenID,
		deleteSQL:         `delete from token_agents where token_id = ?`,
		insertSQL:         `insert into token_agents (token_id, template_id) values (?, ?) on conflict (token_id, template_id) do nothing`,
		missingLockIsNoop: true,
	}, templateIDs)
}

// TokenAgents lists the token's selected template ids, sorted. Always non-nil.
func (s *SQLStore) TokenAgents(ctx context.Context, tokenID string) ([]string, error) {
	return s.queryStrings(ctx, `select template_id from token_agents where token_id = ? order by template_id`, "list token agents", tokenID)
}

// SetTokenVaultEntries makes entryIDs the token's whole vault selection. An
// unknown token is a no-op, as for SetTokenAgents.
func (s *SQLStore) SetTokenVaultEntries(ctx context.Context, tokenID string, entryIDs []string) error {
	return s.replaceLinkSet(ctx, linkSet{
		what: "set token vault entries", lockTable: "api_tokens", lockID: tokenID,
		deleteSQL:         `delete from token_vault_entries where token_id = ?`,
		insertSQL:         `insert into token_vault_entries (token_id, entry_id) values (?, ?) on conflict (token_id, entry_id) do nothing`,
		missingLockIsNoop: true,
	}, entryIDs)
}

// TokenVaultEntries lists the token's selected entry ids, sorted. Always
// non-nil.
func (s *SQLStore) TokenVaultEntries(ctx context.Context, tokenID string) ([]string, error) {
	return s.queryStrings(ctx, `select entry_id from token_vault_entries where token_id = ? order by entry_id`, "list token vault entries", tokenID)
}
