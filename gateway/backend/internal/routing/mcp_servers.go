// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package routing

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"strconv"
	"time"
)

// McpServer is one MCP server instance the gateway offers (migration 147).
// Settings is a JSON object whose secret values are sealed (enc:); the store
// keeps it verbatim. ContainerID is set for kind container (the workload
// definition the server runs in), immutable after creation, and unique.
type McpServer struct {
	ID          string
	Slug        string
	Name        string
	Description string
	Kind        string
	Enabled     bool
	Settings    json.RawMessage
	ContainerID string
	CreatedAt   time.Time
	UpdatedAt   time.Time
}

// McpUserCredentials are one user's credential values for one per_user server.
// Values is a JSON object name -> value where every value is sealed (enc:); the
// store keeps it verbatim. Version starts at 1 and the store increments it on
// every write (it feeds the instance key).
type McpUserCredentials struct {
	UserID    string
	ServerID  string
	Values    json.RawMessage
	Version   int
	UpdatedAt time.Time
}

// McpSigningKey is one ES256 signing key of the per-server JWTs. PrivateKey is
// the sealed (enc:) PKCS#8 PEM, PublicJWK the public half as JWK JSON (what the
// JWKS publishes). ActivateAt is when the key starts signing (zero on insert =
// CreatedAt): a key published ahead of that is pending. RotatedAt is nil for a
// key that has not been replaced and otherwise the time it stops signing (a
// scheduled rotation sets it in the future, to the successor's ActivateAt).
type McpSigningKey struct {
	KID        string
	PrivateKey string
	PublicJWK  string
	CreatedAt  time.Time
	ActivateAt time.Time
	RotatedAt  *time.Time
}

// McpToolCall is one tools/call record: who called which tool on which server
// and how it ended. It carries no arguments and no results.
type McpToolCall struct {
	ID            string
	At            time.Time
	ServerID      string
	ServerSlug    string
	Tool          string
	UserID        string
	ServiceID     string
	TokenID       string
	ProjectID     string
	Endpoint      string
	DurationMs    int64
	Outcome       string
	ErrorCode     string
	ClientName    string
	ClientVersion string
	OAuthClientID string
	// AgentSessionID is the agent session a call under a run token belongs to;
	// "" for every other call.
	AgentSessionID string
}

// McpImage is one stored image result of an image tool. Blob is sealed by the
// caller (KeyVersion names the key); the store never opens it.
type McpImage struct {
	ID         string
	ServerID   string
	Principal  string
	TokenID    string
	MimeType   string
	CreatedAt  time.Time
	ExpiresAt  time.Time
	KeyVersion int
	Blob       []byte
}

// McpServerStore persists MCP server instances, their resource-group grants,
// the call record and the image ids.
type McpServerStore interface {
	// CreateMcpServer stores a new instance and returns it as stored. A
	// duplicate slug, id or container_id is ErrConflict; an unknown
	// container_id is ErrNotFound.
	CreateMcpServer(ctx context.Context, s McpServer) (McpServer, error)
	// UpdateMcpServer writes every column except id, slug, container_id and created_at and
	// returns the stored row. An unknown id is ErrNotFound.
	UpdateMcpServer(ctx context.Context, s McpServer) (McpServer, error)
	// DeleteMcpServer removes the instance; its resource-group links, token
	// selections and image ids go with it, the call records stay. An unknown id
	// is ErrNotFound.
	DeleteMcpServer(ctx context.Context, id string) error
	// McpServer returns the instance by id, or ErrNotFound.
	McpServer(ctx context.Context, id string) (McpServer, error)
	// McpServerBySlug returns the instance by slug, or ErrNotFound.
	McpServerBySlug(ctx context.Context, slug string) (McpServer, error)
	// McpServerByContainer returns the instance running in the container
	// definition, or ErrNotFound.
	McpServerByContainer(ctx context.Context, containerID string) (McpServer, error)
	// McpServers lists every instance ordered by id; never nil.
	McpServers(ctx context.Context) ([]McpServer, error)
	// SetResourceGroupMcpServer links the server into the group, idempotent. An
	// unknown group or server is ErrNotFound.
	SetResourceGroupMcpServer(ctx context.Context, rgID, serverID string) error
	// RemoveResourceGroupMcpServer unlinks; a no-op when not linked.
	RemoveResourceGroupMcpServer(ctx context.Context, rgID, serverID string) error
	// ResourceGroupMcpServers lists the server ids linked into rgID in link
	// order; never nil.
	ResourceGroupMcpServers(ctx context.Context, rgID string) ([]string, error)
	// ResourceGroupsByMcpServer lists the ids of the groups the server is linked
	// into, sorted; never nil.
	ResourceGroupsByMcpServer(ctx context.Context, serverID string) ([]string, error)
	// McpServerIDsInResourceGroups returns the distinct server ids linked into
	// any of rgIDs, sorted; never nil.
	McpServerIDsInResourceGroups(ctx context.Context, rgIDs []string) ([]string, error)
	// McpUserCredentials returns the user's credentials for the server, or
	// ErrNotFound.
	McpUserCredentials(ctx context.Context, userID, serverID string) (McpUserCredentials, error)
	// PutMcpUserCredentials upserts the values and returns the stored row with
	// its version incremented (1 on first write). An unknown user or server is
	// ErrNotFound.
	PutMcpUserCredentials(ctx context.Context, c McpUserCredentials) (McpUserCredentials, error)
	// PutMcpUserCredentialsIf is the compare-and-set write: it stores the values
	// only when the stored version is expectedVersion (0 = no row yet) and returns
	// the row with its version incremented; otherwise it is ErrConflict and
	// nothing is written. An unknown user or server is ErrNotFound.
	PutMcpUserCredentialsIf(ctx context.Context, c McpUserCredentials, expectedVersion int) (McpUserCredentials, error)
	// DeleteMcpUserCredentials removes the row; a no-op when none exists.
	DeleteMcpUserCredentials(ctx context.Context, userID, serverID string) error
	// McpSigningKeys lists every signing key, oldest first (never nil).
	McpSigningKeys(ctx context.Context) ([]McpSigningKey, error)
	// InsertMcpSigningKey stores a key (a zero ActivateAt becomes CreatedAt); a
	// duplicate kid is ErrConflict.
	InsertMcpSigningKey(ctx context.Context, k McpSigningKey) error
	// MarkMcpSigningKeyRotated sets rotated_at on the key; an unknown kid is
	// ErrNotFound. Marking a rotated key again keeps its first time.
	MarkMcpSigningKeyRotated(ctx context.Context, kid string, at time.Time) error
	// DeleteMcpSigningKeysRotatedBefore deletes the keys rotated before t and
	// returns how many; the active key is never deleted.
	DeleteMcpSigningKeysRotatedBefore(ctx context.Context, t time.Time) (int64, error)
	// InsertMcpToolCall appends one call record.
	InsertMcpToolCall(ctx context.Context, c McpToolCall) error
	// McpToolCallsByServer lists the server's newest calls first, at most
	// limit; never nil.
	McpToolCallsByServer(ctx context.Context, serverID string, limit int) ([]McpToolCall, error)
	// McpToolCallsByToken lists the token's newest calls first, at most limit;
	// never nil.
	McpToolCallsByToken(ctx context.Context, tokenID string, limit int) ([]McpToolCall, error)
	// McpToolCallCountsBySession counts the calls made under each agent session
	// id (mcp_tool_calls.agent_session_id), one grouped query. A session
	// without calls is absent from the map; never nil.
	McpToolCallCountsBySession(ctx context.Context, sessionIDs []string) (map[string]int64, error)
	// PruneMcpToolCalls deletes the records older than before and returns how
	// many.
	PruneMcpToolCalls(ctx context.Context, before time.Time) (int64, error)
	// InsertMcpImage stores the image and, in the same transaction, evicts the
	// principal's oldest images beyond maxPerPrincipal (a value below 1 keeps
	// no limit). An unknown server is ErrNotFound, a duplicate id ErrConflict.
	InsertMcpImage(ctx context.Context, img McpImage, maxPerPrincipal int) error
	// McpImage returns the image by id, or ErrNotFound. The caller checks the
	// principal and the expiry.
	McpImage(ctx context.Context, id string) (McpImage, error)
	// PruneExpiredMcpImages deletes the images whose expires_at is before now
	// and returns how many.
	PruneExpiredMcpImages(ctx context.Context, now time.Time) (int64, error)
}

// McpInstanceKeyLen is the length of a per-user instance key in hex digits.
const McpInstanceKeyLen = 24

// McpInstanceKey addresses a user's instance of a per-user container server:
// hex(sha256(containerID "|" userID "|" credVersion "|" identityHash))[:24].
// A credentials or identity change gives a new key. The MCP core addresses
// instances by it (mcpgw.InstanceKey) and the portal keys a per-user
// instance's volumes by it, so both must compute it alike.
func McpInstanceKey(containerID, userID string, credVersion int, identityHash string) string {
	return InstanceKeyOf(containerID, userID, strconv.Itoa(credVersion), identityHash)
}

// InstanceKeyOf is the instance key hash with version in the credentials
// version position (an agent session puts "session:<id>" there).
func InstanceKeyOf(containerID, userID, version, identityHash string) string {
	sum := sha256.Sum256([]byte(containerID + "|" + userID + "|" + version + "|" + identityHash))
	return hex.EncodeToString(sum[:])[:McpInstanceKeyLen]
}
