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
	"time"
)

// --- OAuthStore (migration 152) ---

const (
	oauthClientColumns = `id, client_id, kind, client_name, redirect_uris, created_at, last_used_at, fetched_at`
	oauthGrantColumns  = `id, user_id, parent_token_id, client_id, client_name, resource, created_at, last_used_at`
	oauthCodeColumns   = `code_hash, user_id, parent_token_id, client_id, client_name, redirect_uri, resource, code_challenge, expires_at, used`
	oauthTokenColumns  = `token_hash, kind, grant_id, family_id, client_id, resource, expires_at, rotated_at, revoked`
)

// UpsertOAuthClient inserts the client or refreshes name, redirect URIs and
// fetched time of a known client_id.
func (s *SQLStore) UpsertOAuthClient(ctx context.Context, c routing.OAuthClient) error {
	uris := c.RedirectURIs
	if uris == nil {
		uris = []string{}
	}
	raw, err := json.Marshal(uris)
	if err != nil {
		return fmt.Errorf("encode oauth redirect uris: %w", err)
	}
	if _, err := s.exec(ctx, `insert into oauth_clients (`+oauthClientColumns+`) values (?, ?, ?, ?, ?, ?, ?, ?)
		on conflict (client_id) do update set client_name = excluded.client_name,
			redirect_uris = excluded.redirect_uris, fetched_at = excluded.fetched_at`,
		c.ID, c.ClientID, c.Kind, c.ClientName, string(raw), c.CreatedAt.UTC(), c.LastUsedAt.UTC(), c.FetchedAt.UTC()); err != nil {
		return fmt.Errorf("upsert oauth client: %w", err)
	}
	return nil
}

// OAuthClient returns the client by client_id, or ErrNotFound.
func (s *SQLStore) OAuthClient(ctx context.Context, clientID string) (routing.OAuthClient, error) {
	var c routing.OAuthClient
	var uris string
	err := s.queryRow(ctx, `select `+oauthClientColumns+` from oauth_clients where client_id = ?`, clientID).
		Scan(&c.ID, &c.ClientID, &c.Kind, &c.ClientName, &uris, &c.CreatedAt, &c.LastUsedAt, &c.FetchedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return routing.OAuthClient{}, ErrNotFound
	}
	if err != nil {
		return routing.OAuthClient{}, fmt.Errorf("get oauth client: %w", err)
	}
	c.RedirectURIs = []string{}
	if err := json.Unmarshal([]byte(uris), &c.RedirectURIs); err != nil {
		return routing.OAuthClient{}, fmt.Errorf("decode oauth redirect uris: %w", err)
	}
	c.CreatedAt, c.LastUsedAt, c.FetchedAt = c.CreatedAt.UTC(), c.LastUsedAt.UTC(), c.FetchedAt.UTC()
	return c, nil
}

// TouchOAuthClient sets last_used_at.
func (s *SQLStore) TouchOAuthClient(ctx context.Context, clientID string, at time.Time) error {
	if _, err := s.exec(ctx, `update oauth_clients set last_used_at = ? where client_id = ?`, at.UTC(), clientID); err != nil {
		return fmt.Errorf("touch oauth client: %w", err)
	}
	return nil
}

// PruneOAuthClients deletes the clients (either kind) last used before
// unusedBefore, except those that still have a grant.
func (s *SQLStore) PruneOAuthClients(ctx context.Context, unusedBefore time.Time) (int64, error) {
	res, err := s.exec(ctx, `delete from oauth_clients where last_used_at < ?
		and not exists (select 1 from oauth_grants g where g.client_id = oauth_clients.client_id)`, unusedBefore.UTC())
	if err != nil {
		return 0, fmt.Errorf("prune oauth clients: %w", err)
	}
	return res.RowsAffected()
}

// PruneOAuthGrants deletes the grants created before createdBefore that have no
// token unexpired at now; their tokens go with them (the foreign key cascades).
func (s *SQLStore) PruneOAuthGrants(ctx context.Context, now, createdBefore time.Time) (int64, error) {
	res, err := s.exec(ctx, `delete from oauth_grants where created_at < ?
		and not exists (select 1 from oauth_tokens t where t.grant_id = oauth_grants.id and t.expires_at > ?)`,
		createdBefore.UTC(), now.UTC())
	if err != nil {
		return 0, fmt.Errorf("prune oauth grants: %w", err)
	}
	return res.RowsAffected()
}

// CreateOAuthGrant stores the grant. A duplicate id is ErrConflict; an unknown
// user or parent token is ErrNotFound.
func (s *SQLStore) CreateOAuthGrant(ctx context.Context, g routing.OAuthGrant) (routing.OAuthGrant, error) {
	_, err := s.exec(ctx, `insert into oauth_grants (`+oauthGrantColumns+`) values (?, ?, ?, ?, ?, ?, ?, ?)`,
		g.ID, g.UserID, g.ParentTokenID, g.ClientID, g.ClientName, g.Resource, g.CreatedAt.UTC(), g.LastUsedAt.UTC())
	if err != nil {
		if s.dl.isForeignKeyViolation(err) {
			return routing.OAuthGrant{}, ErrNotFound
		}
		if s.dl.isUniqueViolation(err) {
			return routing.OAuthGrant{}, ErrConflict
		}
		return routing.OAuthGrant{}, fmt.Errorf("create oauth grant: %w", err)
	}
	return s.OAuthGrant(ctx, g.ID)
}

func scanOAuthGrant(row rowScanner) (routing.OAuthGrant, error) {
	var g routing.OAuthGrant
	err := row.Scan(&g.ID, &g.UserID, &g.ParentTokenID, &g.ClientID, &g.ClientName, &g.Resource, &g.CreatedAt, &g.LastUsedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return routing.OAuthGrant{}, ErrNotFound
	}
	if err != nil {
		return routing.OAuthGrant{}, fmt.Errorf("scan oauth grant: %w", err)
	}
	g.CreatedAt, g.LastUsedAt = g.CreatedAt.UTC(), g.LastUsedAt.UTC()
	return g, nil
}

// OAuthGrant returns the grant, or ErrNotFound.
func (s *SQLStore) OAuthGrant(ctx context.Context, id string) (routing.OAuthGrant, error) {
	return scanOAuthGrant(s.queryRow(ctx, `select `+oauthGrantColumns+` from oauth_grants where id = ?`, id))
}

func (s *SQLStore) oauthGrantsWhere(ctx context.Context, column, value string) ([]routing.OAuthGrant, error) {
	rows, err := s.query(ctx, `select `+oauthGrantColumns+` from oauth_grants where `+column+` = ? order by created_at desc, id`, value)
	if err != nil {
		return nil, fmt.Errorf("list oauth grants: %w", err)
	}
	defer rows.Close()
	out := []routing.OAuthGrant{}
	for rows.Next() {
		g, err := scanOAuthGrant(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, g)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("list oauth grants: %w", err)
	}
	return out, nil
}

// OAuthGrantsByUser lists the user's grants, newest first.
func (s *SQLStore) OAuthGrantsByUser(ctx context.Context, userID string) ([]routing.OAuthGrant, error) {
	return s.oauthGrantsWhere(ctx, "user_id", userID)
}

// OAuthGrantsByParentToken lists the grants inheriting from the token, newest first.
func (s *SQLStore) OAuthGrantsByParentToken(ctx context.Context, tokenID string) ([]routing.OAuthGrant, error) {
	return s.oauthGrantsWhere(ctx, "parent_token_id", tokenID)
}

// OAuthGrantCountsByUser counts the grants per user.
func (s *SQLStore) OAuthGrantCountsByUser(ctx context.Context) (map[string]int, error) {
	rows, err := s.query(ctx, `select user_id, count(*) from oauth_grants group by user_id`)
	if err != nil {
		return nil, fmt.Errorf("count oauth grants: %w", err)
	}
	defer rows.Close()
	out := map[string]int{}
	for rows.Next() {
		var userID string
		var n int
		if err := rows.Scan(&userID, &n); err != nil {
			return nil, fmt.Errorf("count oauth grants: %w", err)
		}
		out[userID] = n
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("count oauth grants: %w", err)
	}
	return out, nil
}

// TouchOAuthGrant sets last_used_at.
func (s *SQLStore) TouchOAuthGrant(ctx context.Context, id string, at time.Time) error {
	if _, err := s.exec(ctx, `update oauth_grants set last_used_at = ? where id = ?`, at.UTC(), id); err != nil {
		return fmt.Errorf("touch oauth grant: %w", err)
	}
	return nil
}

// DeleteOAuthGrant deletes the grant; its tokens cascade.
func (s *SQLStore) DeleteOAuthGrant(ctx context.Context, id string) error {
	res, err := s.exec(ctx, `delete from oauth_grants where id = ?`, id)
	if err != nil {
		return fmt.Errorf("delete oauth grant: %w", err)
	}
	return requireAffected(res)
}

// InsertOAuthCode stores a code.
func (s *SQLStore) InsertOAuthCode(ctx context.Context, c routing.OAuthCode) error {
	_, err := s.exec(ctx, `insert into oauth_codes (`+oauthCodeColumns+`) values (?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		c.CodeHash, c.UserID, c.ParentTokenID, c.ClientID, c.ClientName, c.RedirectURI, c.Resource, c.CodeChallenge, c.ExpiresAt.UTC(), oauthCodeUsed(c))
	if err != nil {
		if s.dl.isForeignKeyViolation(err) {
			return ErrNotFound
		}
		if s.dl.isUniqueViolation(err) {
			return ErrConflict
		}
		return fmt.Errorf("insert oauth code: %w", err)
	}
	return nil
}

// The used column of oauth_codes: 0 unused, 1 used once, 2 presented again
// after its first use (reused).
const (
	oauthCodeUnused   = 0
	oauthCodeUsedOnce = 1
	oauthCodeReused   = 2
)

// oauthCodeUsed is the used column value of c.
func oauthCodeUsed(c routing.OAuthCode) int {
	switch {
	case c.Reused:
		return oauthCodeReused
	case c.Used:
		return oauthCodeUsedOnce
	}
	return oauthCodeUnused
}

// ConsumeOAuthCode marks the code used with one conditional update, so exactly
// one caller wins, and returns the row as stored before the mark. A loser
// marks the code reused.
func (s *SQLStore) ConsumeOAuthCode(ctx context.Context, hash string) (routing.OAuthCode, error) {
	res, err := s.exec(ctx, `update oauth_codes set used = ? where code_hash = ? and used = ?`, oauthCodeUsedOnce, hash, oauthCodeUnused)
	if err != nil {
		return routing.OAuthCode{}, fmt.Errorf("consume oauth code: %w", err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return routing.OAuthCode{}, fmt.Errorf("consume oauth code: %w", err)
	}
	if n == 0 {
		res, err := s.exec(ctx, `update oauth_codes set used = ? where code_hash = ?`, oauthCodeReused, hash)
		if err != nil {
			return routing.OAuthCode{}, fmt.Errorf("mark oauth code reused: %w", err)
		}
		if err := requireAffected(res); err != nil {
			return routing.OAuthCode{}, err
		}
		return routing.OAuthCode{}, ErrConflict
	}
	c, err := s.OAuthCode(ctx, hash)
	if err != nil {
		return routing.OAuthCode{}, fmt.Errorf("consume oauth code: %w", err)
	}
	c.Used = false
	return c, nil
}

// OAuthCode returns the code as stored.
func (s *SQLStore) OAuthCode(ctx context.Context, hash string) (routing.OAuthCode, error) {
	var c routing.OAuthCode
	var used int64
	err := s.queryRow(ctx, `select `+oauthCodeColumns+` from oauth_codes where code_hash = ?`, hash).
		Scan(&c.CodeHash, &c.UserID, &c.ParentTokenID, &c.ClientID, &c.ClientName, &c.RedirectURI, &c.Resource, &c.CodeChallenge, &c.ExpiresAt, &used)
	if errors.Is(err, sql.ErrNoRows) {
		return routing.OAuthCode{}, ErrNotFound
	}
	if err != nil {
		return routing.OAuthCode{}, fmt.Errorf("read oauth code: %w", err)
	}
	c.ExpiresAt = c.ExpiresAt.UTC()
	c.Used = used != oauthCodeUnused
	c.Reused = used == oauthCodeReused
	return c, nil
}

// InsertOAuthToken stores a token.
func (s *SQLStore) InsertOAuthToken(ctx context.Context, t routing.OAuthToken) error {
	var rotated any
	if t.RotatedAt != nil {
		rotated = t.RotatedAt.UTC()
	}
	_, err := s.exec(ctx, `insert into oauth_tokens (`+oauthTokenColumns+`) values (?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		t.TokenHash, t.Kind, t.GrantID, t.FamilyID, t.ClientID, t.Resource, t.ExpiresAt.UTC(), rotated, boolInt(t.Revoked))
	if err != nil {
		if s.dl.isForeignKeyViolation(err) {
			return ErrNotFound
		}
		if s.dl.isUniqueViolation(err) {
			return ErrConflict
		}
		return fmt.Errorf("insert oauth token: %w", err)
	}
	return nil
}

// OAuthTokenByHash returns the token, or ErrNotFound.
func (s *SQLStore) OAuthTokenByHash(ctx context.Context, hash string) (routing.OAuthToken, error) {
	var t routing.OAuthToken
	var rotated sql.NullTime
	var revoked int64
	err := s.queryRow(ctx, `select `+oauthTokenColumns+` from oauth_tokens where token_hash = ?`, hash).
		Scan(&t.TokenHash, &t.Kind, &t.GrantID, &t.FamilyID, &t.ClientID, &t.Resource, &t.ExpiresAt, &rotated, &revoked)
	if errors.Is(err, sql.ErrNoRows) {
		return routing.OAuthToken{}, ErrNotFound
	}
	if err != nil {
		return routing.OAuthToken{}, fmt.Errorf("get oauth token: %w", err)
	}
	t.ExpiresAt = t.ExpiresAt.UTC()
	if rotated.Valid {
		r := rotated.Time.UTC()
		t.RotatedAt = &r
	}
	t.Revoked = revoked != 0
	return t, nil
}

// RotateOAuthToken sets rotated_at once; a second rotation is ErrConflict.
func (s *SQLStore) RotateOAuthToken(ctx context.Context, hash string, at time.Time) error {
	res, err := s.exec(ctx, `update oauth_tokens set rotated_at = ? where token_hash = ? and rotated_at is null`, at.UTC(), hash)
	if err != nil {
		return fmt.Errorf("rotate oauth token: %w", err)
	}
	if n, rerr := res.RowsAffected(); rerr == nil && n > 0 {
		return nil
	}
	var one int
	err = s.queryRow(ctx, `select 1 from oauth_tokens where token_hash = ?`, hash).Scan(&one)
	if errors.Is(err, sql.ErrNoRows) {
		return ErrNotFound
	}
	if err != nil {
		return fmt.Errorf("rotate oauth token: %w", err)
	}
	return ErrConflict
}

// RevokeOAuthFamily marks every token of the family revoked.
func (s *SQLStore) RevokeOAuthFamily(ctx context.Context, familyID string) error {
	if _, err := s.exec(ctx, `update oauth_tokens set revoked = 1 where family_id = ?`, familyID); err != nil {
		return fmt.Errorf("revoke oauth family: %w", err)
	}
	return nil
}

// PruneOAuth deletes the codes and tokens that expired before now.
func (s *SQLStore) PruneOAuth(ctx context.Context, now time.Time) (int64, error) {
	var total int64
	for _, q := range []string{
		`delete from oauth_codes where expires_at < ?`,
		`delete from oauth_tokens where expires_at < ?`,
	} {
		res, err := s.exec(ctx, q, now.UTC())
		if err != nil {
			return total, fmt.Errorf("prune oauth: %w", err)
		}
		n, err := res.RowsAffected()
		if err != nil {
			return total, fmt.Errorf("prune oauth: %w", err)
		}
		total += n
	}
	return total, nil
}
