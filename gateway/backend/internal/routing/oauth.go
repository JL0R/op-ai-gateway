// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package routing

import (
	"context"
	"time"
)

// OAuth client kinds.
const (
	OAuthClientDCR  = "dcr"
	OAuthClientCIMD = "cimd"
)

// OAuth token kinds.
const (
	OAuthTokenAccess  = "access"
	OAuthTokenRefresh = "refresh"
)

// OAuthClient is one OAuth client of the MCP authorization server (migration
// 152): a dynamically registered one (kind dcr) or the cached display data of a
// client ID metadata document (kind cimd, ClientID is the document URL).
// FetchedAt is when a cimd document was read (the registration time for dcr).
type OAuthClient struct {
	ID           string
	ClientID     string
	Kind         string
	ClientName   string
	RedirectURIs []string
	CreatedAt    time.Time
	LastUsedAt   time.Time
	FetchedAt    time.Time
}

// OAuthGrant is one connection of a client to a user. It inherits live from the
// API token ParentTokenID; Resource is the MCP resource it was granted for.
type OAuthGrant struct {
	ID            string
	UserID        string
	ParentTokenID string
	ClientID      string
	ClientName    string
	Resource      string
	CreatedAt     time.Time
	LastUsedAt    time.Time
}

// OAuthCode is a single-use authorization code, stored by hash. It exists before
// its grant (the grant is created when the code is exchanged).
type OAuthCode struct {
	CodeHash      string
	UserID        string
	ParentTokenID string
	ClientID      string
	ClientName    string
	RedirectURI   string
	Resource      string
	CodeChallenge string
	ExpiresAt     time.Time
	Used          bool
	// Reused is set when the code was presented again after its first use
	// (ConsumeOAuthCode answered ErrConflict); it implies Used.
	Reused bool
}

// OAuthToken is one access or refresh token of a grant, stored by hash.
// FamilyID ties a refresh chain together for reuse detection; RotatedAt is set
// when a refresh token has been exchanged.
type OAuthToken struct {
	TokenHash string
	Kind      string
	GrantID   string
	FamilyID  string
	ClientID  string
	Resource  string
	ExpiresAt time.Time
	RotatedAt *time.Time
	Revoked   bool
}

// OAuthStore persists the OAuth clients, grants, codes and tokens of the MCP
// authorization server. Codes and tokens are only ever stored as hashes.
type OAuthStore interface {
	// UpsertOAuthClient inserts the client or, for a known ClientID, replaces
	// its name, redirect URIs and fetched time (id, kind and created_at stay).
	UpsertOAuthClient(ctx context.Context, c OAuthClient) error
	// OAuthClient returns the client by its client_id, or ErrNotFound.
	OAuthClient(ctx context.Context, clientID string) (OAuthClient, error)
	// TouchOAuthClient sets last_used_at; a no-op for an unknown client.
	TouchOAuthClient(ctx context.Context, clientID string, at time.Time) error
	// PruneOAuthClients deletes the clients (either kind) last used before t,
	// except those that still have a grant, and returns how many.
	PruneOAuthClients(ctx context.Context, unusedBefore time.Time) (int64, error)

	// CreateOAuthGrant stores the grant. A duplicate id is ErrConflict; an
	// unknown user or parent token is ErrNotFound.
	CreateOAuthGrant(ctx context.Context, g OAuthGrant) (OAuthGrant, error)
	// OAuthGrant returns the grant, or ErrNotFound.
	OAuthGrant(ctx context.Context, id string) (OAuthGrant, error)
	// OAuthGrantsByUser lists the user's grants, newest first; never nil.
	OAuthGrantsByUser(ctx context.Context, userID string) ([]OAuthGrant, error)
	// OAuthGrantsByParentToken lists the grants inheriting from the token,
	// newest first; never nil.
	OAuthGrantsByParentToken(ctx context.Context, tokenID string) ([]OAuthGrant, error)
	// OAuthGrantCountsByUser counts the grants per user id (users without a
	// grant are absent); never nil.
	OAuthGrantCountsByUser(ctx context.Context) (map[string]int, error)
	// TouchOAuthGrant sets last_used_at; a no-op for an unknown grant.
	TouchOAuthGrant(ctx context.Context, id string, at time.Time) error
	// DeleteOAuthGrant deletes the grant and its tokens; an unknown id is ErrNotFound.
	DeleteOAuthGrant(ctx context.Context, id string) error
	// PruneOAuthGrants deletes, with their tokens, the grants created before
	// createdBefore that have no token (access or refresh) unexpired at now, and
	// returns how many. Such a grant can neither call /mcp nor be refreshed.
	PruneOAuthGrants(ctx context.Context, now, createdBefore time.Time) (int64, error)

	// InsertOAuthCode stores a code; a duplicate hash is ErrConflict, an unknown
	// user or parent token ErrNotFound.
	InsertOAuthCode(ctx context.Context, c OAuthCode) error
	// ConsumeOAuthCode marks the code used, atomically, and returns it as stored
	// before the mark (Used is false). An unknown hash is ErrNotFound; a code
	// already used is ErrConflict and is marked Reused, so the exchange that
	// used it first can see the second presentation (RFC 6749 4.1.2). Expiry
	// is the caller's check.
	ConsumeOAuthCode(ctx context.Context, hash string) (OAuthCode, error)
	// OAuthCode returns the code as stored (with Used and Reused), or ErrNotFound.
	OAuthCode(ctx context.Context, hash string) (OAuthCode, error)

	// InsertOAuthToken stores a token; a duplicate hash is ErrConflict, an
	// unknown grant ErrNotFound.
	InsertOAuthToken(ctx context.Context, t OAuthToken) error
	// OAuthTokenByHash returns the token, or ErrNotFound.
	OAuthTokenByHash(ctx context.Context, hash string) (OAuthToken, error)
	// RotateOAuthToken sets rotated_at once, atomically. An unknown hash is
	// ErrNotFound; an already rotated token is ErrConflict (reuse).
	RotateOAuthToken(ctx context.Context, hash string, at time.Time) error
	// RevokeOAuthFamily marks every token of the family revoked. The token
	// endpoint uses the code hash as the FamilyID of the tokens it issues from a
	// code, so a code that is presented twice (ConsumeOAuthCode is ErrConflict)
	// revokes what its first use issued (RFC 6749 4.1.2).
	RevokeOAuthFamily(ctx context.Context, familyID string) error
	// PruneOAuth deletes the codes and tokens expired before now and returns how many.
	PruneOAuth(ctx context.Context, now time.Time) (int64, error)
}
