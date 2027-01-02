// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package routing

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"op-ai-gateway/internal/storeerr"
	"time"
)

// ErrSlugTaken is returned by CreateAgentTemplate when the slug belongs to
// another template. It wraps storeerr.ErrConflict, so callers that only care
// about a conflict can test for that.
var ErrSlugTaken = fmt.Errorf("agents: slug taken: %w", storeerr.ErrConflict)

// Origins of an agent session: where the start request came from.
const (
	AgentOriginPortal = "portal"
	AgentOriginACP    = "acp"
	AgentOriginTask   = "task"
)

// Agent session states. A session starts in starting, moves between ready,
// prompting and awaiting_permission, and ends in ended; failed is the terminal
// state of a start that never reached ready.
const (
	AgentStateStarting           = "starting"
	AgentStateReady              = "ready"
	AgentStatePrompting          = "prompting"
	AgentStateAwaitingPermission = "awaiting_permission"
	AgentStateEnded              = "ended"
	AgentStateFailed             = "failed"
)

// Agent session end reasons.
const (
	AgentEndUserStopped                 = "user_stopped"
	AgentEndIdle                        = "idle"
	AgentEndMaxDuration                 = "max_duration"
	AgentEndInstanceCrashed             = "instance_crashed"
	AgentEndCloneFailed                 = "clone_failed"
	AgentEndAgentError                  = "agent_error"
	AgentEndModuleDisabled              = "module_disabled"
	AgentEndParentLocked                = "parent_locked"
	AgentEndGatewayRestartUnrecoverable = "gateway_restart_unrecoverable"
	AgentEndInstanceLost                = "instance_lost"
	AgentEndDocumentFull                = "document_full"
	AgentEndTaskDone                    = "task_done"
	// AgentEndMemberRemoved: the session's user left (or was removed from) the
	// project its chat belongs to, or the project was deleted.
	AgentEndMemberRemoved = "member_removed"
	// AgentEndRoleChanged: the session's user got another role in the project
	// its chat belongs to (its area keys carry the old access).
	AgentEndRoleChanged = "role_changed"
)

// How a resumed session got its context (AgentSession.ResumeMode).
const (
	// AgentResumeState: the agent's state was handed over and ACP session/load worked.
	AgentResumeState = "state"
	// AgentResumeTranscript: the context was rebuilt from the chat text.
	AgentResumeTranscript = "transcript"
	// AgentResumeNone: nothing could be carried over.
	AgentResumeNone = "none"
	// AgentResumeLoadFailed: the state was handed over but session/load failed.
	AgentResumeLoadFailed = "load_failed"
)

// Template approval modes: agent passes the agent's permission requests and
// the gateway's MCP approvals to the user, auto_reject refuses both.
const (
	AgentApprovalAgent      = "agent"
	AgentApprovalAutoReject = "auto_reject"
)

// Template sync_mode: how the area working copies of a session follow the
// storage server (the ServerAgent's areasync modes). auto picks live where
// the host can watch the tree, else interval.
const (
	AgentSyncAuto     = "auto"
	AgentSyncLive     = "live"
	AgentSyncInterval = "interval"
	AgentSyncStartEnd = "start_end"
)

// Template defaults of the sync settings (the migration 166 column defaults).
const (
	DefaultAgentSyncIntervalSeconds = 30
	DefaultAgentWorkspaceID         = 1000
)

// Token setting agent_access: which agent templates a token may start.
const (
	AgentAccessNone     = "none"
	AgentAccessAll      = "all"
	AgentAccessSelected = "selected"
)

// Vault entry kinds.
const (
	VaultKindGit    = "git"
	VaultKindHTTP   = "http"
	VaultKindSecret = "secret"
)

// Vault access log kinds: how an entry was used.
const (
	VaultAccessGitFetch        = "git_fetch"
	VaultAccessGitPush         = "git_push"
	VaultAccessHTTP            = "http"
	VaultAccessReleaseEnv      = "release_env"
	VaultAccessReleaseOnDemand = "release_on_demand"
)

// AgentTemplate is the settings row of an agent container definition
// (agent_templates). OwnerUserID is nil for an operator template and the
// creator for a personal one. RepoHosts are exact host names.
type AgentTemplate struct {
	ID                  string
	Slug                string
	Name                string
	Description         string
	ContainerID         string
	OwnerUserID         *string
	RepoURL             string
	RepoRef             string
	RepoUserEditable    bool
	RepoHosts           []string
	MaxSessions         int
	IdleTimeoutSeconds  int
	MaxSessionSeconds   int
	Approval            string
	BindRunTokenAddress bool
	// CatalogAllowHTTP lets the container fetch the gateway model catalog over
	// plain http from a non-loopback host (OP_CATALOG_ALLOW_HTTP=1); an https
	// gateway address is never downgraded.
	CatalogAllowHTTP          bool
	ApprovalWaitSeconds       int
	TaskPermissionWaitSeconds int
	InitialMode               string
	DefaultModel              string
	// SyncMode (auto, live, interval, start_end) and SyncIntervalSeconds
	// (the interval mode's period) drive the area working copies of the
	// template's sessions; WorkspaceUID and WorkspaceGID own the working
	// trees in the container; StateDir is the absolute container path the
	// agent keeps its own state in, e.g. /home/node/.codex ("" = none; the
	// session state area that is mounted there comes with a later phase).
	SyncMode            string
	SyncIntervalSeconds int
	WorkspaceUID        int
	WorkspaceGID        int
	StateDir            string
	CreatedAt           time.Time
	UpdatedAt           time.Time
}

// AgentSession is one agent session (agent_sessions); it is also a chat.
// VaultEntryIDs are the entries selected at start, fixed for the session's
// life. StartedAt and EndedAt are nil until the session reaches ready or ends.
type AgentSession struct {
	ID             string
	ChatID         string
	UserID         string
	TemplateID     string
	ParentTokenID  string
	Origin         string
	RepoURL        string
	RepoRef        string
	ACPSessionID   string
	InstanceKey    string
	State          string
	EndReason      string
	CreatedAt      time.Time
	StartedAt      *time.Time
	EndedAt        *time.Time
	LastActivityAt time.Time
	VaultEntryIDs  []string
	// ResumedFrom is the id of the ended session this one resumes ("" for a
	// fresh session). ResumeMode says how: AgentResumeState, AgentResumeTranscript,
	// AgentResumeNone or AgentResumeLoadFailed ("" for a fresh session).
	ResumedFrom string
	ResumeMode  string
	// WorktreeKey names the worktree area the session works in; "" means its
	// own id (see EffectiveWorktreeKey). A resumed session inherits the key of
	// the session it resumes.
	WorktreeKey string
	// StateDir is the agent state directory of the template at session start
	// (the hand-over source); StateClean marks that the state was saved clean
	// at the end of the session.
	StateDir   string
	StateClean bool
}

// EffectiveWorktreeKey is the key of the session's worktree area: WorktreeKey,
// or the session's own id when it has none.
func (s AgentSession) EffectiveWorktreeKey() string {
	if s.WorktreeKey != "" {
		return s.WorktreeKey
	}
	return s.ID
}

// AgentEndResumable reports whether a session that ended for reason can be
// resumed in a new session: only the ends a user could simply continue from
// (idle, max duration, stopped by the user).
func AgentEndResumable(reason string) bool {
	switch reason {
	case AgentEndIdle, AgentEndMaxDuration, AgentEndUserStopped:
		return true
	}
	return false
}

// AgentRunToken is the stored form of a session's run token. TokenHash is the
// SHA-256 lookup key, TokenSealed the token itself sealed (enc:) so the hub
// can present it again to a restarted agent process. There is exactly one
// token per session.
type AgentRunToken struct {
	TokenHash     string
	SessionID     string
	ParentTokenID string
	TokenSealed   string
	CreatedAt     time.Time
	ExpiresAt     time.Time
	Revoked       bool
}

// VaultEntry is one credential of the vault (vault_entries). Value is sealed
// (enc:) and write-only above the store. OwnerUserID is nil for a shared entry.
// Host and PathPrefix scope a git entry; BaseURL, HeaderName and HeaderPrefix
// an http entry; secret entries use none of them.
type VaultEntry struct {
	ID                  string
	OwnerUserID         *string
	Name                string
	Kind                string
	Value               string
	Version             int
	Host                string
	PathPrefix          string
	Username            string
	AllowPush           bool
	BaseURL             string
	HeaderName          string
	HeaderPrefix        string
	AllowPrivateAddress bool
	ReleaseAllowed      bool
	ReleaseEnv          string
	CreatedAt           time.Time
	UpdatedAt           time.Time
}

// VaultAccess is one row of the vault access log. It never carries a value.
// The log has no foreign keys, so it outlives the entry and the session; the
// entry name is copied into each row. ID is generated when empty.
type VaultAccess struct {
	ID             string
	EntryID        string
	EntryName      string
	AgentSessionID string
	UserID         string
	Kind           string
	Outcome        string
	Bytes          int64
	At             time.Time
}

// AgentStore persists agent templates, sessions and run tokens and the token
// settings that name agent templates and vault entries. A missing row is
// storeerr.ErrNotFound.
type AgentStore interface {
	// CreateAgentTemplate inserts a template. A duplicate slug is ErrSlugTaken;
	// a duplicate id or a container that already has a template is
	// storeerr.ErrConflict; an unknown container is storeerr.ErrNotFound.
	CreateAgentTemplate(ctx context.Context, t AgentTemplate) (AgentTemplate, error)
	// UpdateAgentTemplate writes every column except id, slug, container_id
	// and created_at and returns the stored row.
	UpdateAgentTemplate(ctx context.Context, t AgentTemplate) (AgentTemplate, error)
	// DeleteAgentTemplate removes the template; its sessions, run tokens,
	// group links, token links and vault grants cascade.
	DeleteAgentTemplate(ctx context.Context, id string) error
	AgentTemplateByID(ctx context.Context, id string) (AgentTemplate, error)
	AgentTemplateBySlug(ctx context.Context, slug string) (AgentTemplate, error)
	// AgentTemplates lists every template ordered by id.
	AgentTemplates(ctx context.Context) ([]AgentTemplate, error)

	// SetAgentTemplateResourceGroups makes rgIDs the template's whole group
	// set. An unknown template or group is storeerr.ErrNotFound.
	SetAgentTemplateResourceGroups(ctx context.Context, id string, rgIDs []string) error
	// AgentTemplateIDsInResourceGroups returns the distinct template ids
	// linked into any of rgIDs, sorted. Always non-nil.
	AgentTemplateIDsInResourceGroups(ctx context.Context, rgIDs []string) ([]string, error)

	CreateAgentSession(ctx context.Context, s AgentSession) (AgentSession, error)
	// UpdateAgentSession writes every column except id, chat_id, user_id,
	// template_id, parent_token_id, origin and created_at.
	UpdateAgentSession(ctx context.Context, s AgentSession) error
	AgentSessionByID(ctx context.Context, id string) (AgentSession, error)
	// AgentSessionsByUser lists the user's sessions, newest first.
	AgentSessionsByUser(ctx context.Context, userID string) ([]AgentSession, error)
	// AgentSessionsByParentToken lists the sessions started with the token, for
	// the template when templateID is not empty, oldest first.
	AgentSessionsByParentToken(ctx context.Context, tokenID, templateID string) ([]AgentSession, error)
	// ActiveAgentSessions lists every session whose state is neither ended nor
	// failed, oldest first.
	ActiveAgentSessions(ctx context.Context) ([]AgentSession, error)
	// AgentSessionsByTemplates lists the sessions of the templates, newest
	// first, at most limit (a limit below 1 means 500). Always non-nil.
	AgentSessionsByTemplates(ctx context.Context, templateIDs []string, limit int) ([]AgentSession, error)

	// PutAgentRunToken stores the session's token, replacing an earlier one.
	PutAgentRunToken(ctx context.Context, t AgentRunToken) error
	AgentRunTokenByHash(ctx context.Context, hash string) (AgentRunToken, error)
	AgentRunTokenBySession(ctx context.Context, sessionID string) (AgentRunToken, error)
	// RevokeAgentRunToken sets Revoked on the session's token.
	RevokeAgentRunToken(ctx context.Context, sessionID string) error

	// SetTokenAgents makes templateIDs the token's whole selection (agent_access
	// selected). An unknown template is storeerr.ErrNotFound; an unknown token is
	// a no-op on every store (the memory store cannot see tokens), so the caller
	// checks the token first.
	SetTokenAgents(ctx context.Context, tokenID string, templateIDs []string) error
	// TokenAgents lists the selected template ids, sorted. Always non-nil.
	TokenAgents(ctx context.Context, tokenID string) ([]string, error)
	// SetTokenVaultEntries makes entryIDs the token's whole vault selection; an
	// unknown entry is storeerr.ErrNotFound, an unknown token a no-op.
	SetTokenVaultEntries(ctx context.Context, tokenID string, entryIDs []string) error
	// TokenVaultEntries lists the selected entry ids, sorted. Always non-nil.
	TokenVaultEntries(ctx context.Context, tokenID string) ([]string, error)
}

// VaultStore persists the credential vault. A missing row is
// storeerr.ErrNotFound; a second entry with the same name for the same owner
// is storeerr.ErrConflict.
type VaultStore interface {
	CreateVaultEntry(ctx context.Context, e VaultEntry) (VaultEntry, error)
	// UpdateVaultEntry writes every column except id, owner_user_id, name and
	// created_at and returns the stored row. The caller sets Version.
	UpdateVaultEntry(ctx context.Context, e VaultEntry) (VaultEntry, error)
	// DeleteVaultEntry removes the entry; its grants and group and token links
	// cascade, the access log stays.
	DeleteVaultEntry(ctx context.Context, id string) error
	VaultEntryByID(ctx context.Context, id string) (VaultEntry, error)
	// VaultEntriesByOwner lists the owner's entries ordered by name; a nil
	// owner lists the shared entries. Always non-nil.
	VaultEntriesByOwner(ctx context.Context, ownerUserID *string) ([]VaultEntry, error)

	// SetVaultEntryAgents makes templateIDs the entry's whole grant set. An
	// unknown entry or template is storeerr.ErrNotFound.
	SetVaultEntryAgents(ctx context.Context, entryID string, templateIDs []string) error
	// VaultEntryAgents lists the granted template ids, sorted. Always non-nil.
	VaultEntryAgents(ctx context.Context, entryID string) ([]string, error)

	// SetVaultEntryResourceGroups makes rgIDs the entry's whole group set.
	SetVaultEntryResourceGroups(ctx context.Context, entryID string, rgIDs []string) error
	// VaultEntryIDsInResourceGroups returns the distinct entry ids linked into
	// any of rgIDs, sorted. Always non-nil.
	VaultEntryIDsInResourceGroups(ctx context.Context, rgIDs []string) ([]string, error)

	AppendVaultAccess(ctx context.Context, a VaultAccess) error
	// VaultAccessByEntry lists the entry's access rows, newest first, at most
	// limit (a limit below 1 means 100).
	VaultAccessByEntry(ctx context.Context, entryID string, limit int) ([]VaultAccess, error)
	// VaultAccessCountsBySession counts the access log rows of each agent
	// session id (every kind and outcome), one grouped query. A session without
	// rows is absent from the map; never nil.
	VaultAccessCountsBySession(ctx context.Context, sessionIDs []string) (map[string]int64, error)
}

// DefaultAgentSessionListLimit is the AgentSessionsByTemplates limit for a
// limit below 1.
const DefaultAgentSessionListLimit = 500

// NewVaultAccessID returns a fresh vault access log row id: "vac_" and 32
// lowercase hex characters.
func NewVaultAccessID() string {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		panic(fmt.Sprintf("agents: read random id: %v", err))
	}
	return "vac_" + hex.EncodeToString(b[:])
}

// normalizeStrings returns a copy of in, or nil when it is empty, so the memory
// store and the JSON-text columns of the SQL stores read the same.
func normalizeStrings(in []string) []string {
	if len(in) == 0 {
		return nil
	}
	return append([]string(nil), in...)
}

// utcTimePtr returns a UTC copy of t, or nil.
func utcTimePtr(t *time.Time) *time.Time {
	if t == nil {
		return nil
	}
	u := t.UTC()
	return &u
}

// copyStringPtr returns a copy of p, or nil.
func copyStringPtr(p *string) *string {
	if p == nil {
		return nil
	}
	v := *p
	return &v
}
