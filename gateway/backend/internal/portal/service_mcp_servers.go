// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package portal

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"op-ai-gateway/internal/auth"
	"op-ai-gateway/internal/capture"
	"op-ai-gateway/internal/mcpconf"
	"op-ai-gateway/internal/routing"
	"op-ai-gateway/internal/storeerr"
	"regexp"
	"strings"
	"time"
)

// mcpSlugPattern is the slug rule: 2 to 32 characters of [a-z0-9-]. There is no
// underscore, so a prefixed tool name <slug>_<tool> splits at the first "_".
var mcpSlugPattern = regexp.MustCompile(`^[a-z0-9-]{2,32}$`)

const (
	mcpNameMaxLen        = 120
	mcpDescriptionMaxLen = 2000
	mcpCallsDefaultLimit = 50
	mcpCallsMaxLimit     = 200
)

// McpServerDTO is the API shape of an MCP server instance. Settings is the
// stored document with every secret removed and replaced by <key>_set.
type McpServerDTO struct {
	ID               string          `json:"id"`
	Slug             string          `json:"slug"`
	Name             string          `json:"name"`
	Description      string          `json:"description"`
	Kind             string          `json:"kind"`
	Enabled          bool            `json:"enabled"`
	Settings         json.RawMessage `json:"settings"`
	ResourceGroupIDs []string        `json:"resource_group_ids"`
	// ContainerID is the workload definition a container server runs in.
	ContainerID       string     `json:"container_id,omitempty"`
	ProviderBlockedAt *time.Time `json:"provider_blocked_at,omitempty"`
	// Warnings are set on the create and update answers of a builtin_images
	// server only: model ids that are unknown or cannot serve it. They never
	// block the save.
	Warnings  []McpServerWarning `json:"warnings,omitempty"`
	CreatedAt time.Time          `json:"created_at"`
	UpdatedAt time.Time          `json:"updated_at"`
}

// McpServerRequest is the create/update body. On update a nil pointer keeps the
// field, a Kind is only accepted when it equals the current one, and a non-empty
// Settings replaces the whole document (its secret keys excepted: an absent one
// keeps its value, "" clears it).
type McpServerRequest struct {
	Slug        *string         `json:"slug"`
	Name        *string         `json:"name"`
	Description *string         `json:"description"`
	Kind        string          `json:"kind"`
	Enabled     *bool           `json:"enabled"`
	Settings    json.RawMessage `json:"settings"`
	// ContainerID names the workload definition of a container server; set on
	// create, immutable afterwards.
	ContainerID *string `json:"container_id"`
}

// McpServerRefDTO is the short reference of a server (pickers, grants).
type McpServerRefDTO struct {
	ID       string `json:"id"`
	Slug     string `json:"slug"`
	Name     string `json:"name"`
	Kind     string `json:"kind"`
	Approval string `json:"approval"`
}

// McpToolCallDTO is one call record; it mirrors routing.McpToolCall.
type McpToolCallDTO struct {
	ID            string    `json:"id"`
	At            time.Time `json:"at"`
	ServerID      string    `json:"server_id"`
	ServerSlug    string    `json:"server_slug"`
	Tool          string    `json:"tool"`
	UserID        string    `json:"user_id"`
	ServiceID     string    `json:"service_id"`
	TokenID       string    `json:"token_id"`
	ProjectID     string    `json:"project_id"`
	Endpoint      string    `json:"endpoint"`
	DurationMs    int64     `json:"duration_ms"`
	Outcome       string    `json:"outcome"`
	ErrorCode     string    `json:"error_code"`
	ClientName    string    `json:"client_name"`
	ClientVersion string    `json:"client_version"`
	OAuthClientID string    `json:"oauth_client_id"`
	// AgentSessionID is the agent session a run-token call belongs to.
	AgentSessionID string `json:"agent_session_id,omitempty"`
}

// McpChange says which sessions' tool sets may have changed: the sessions using
// ServerIDs or authenticated by TokenIDs, or every session when All is set.
type McpChange struct {
	ServerIDs []string
	TokenIDs  []string
	All       bool
}

// SetMcpChangedHook sets (or replaces) the callback run after a change that
// alters which servers a session may use. It must be fast and non-blocking.
func (s *Service) SetMcpChangedHook(fn func(McpChange)) { s.mcpChanged = fn }

// mcpChange runs the hook; nil-safe.
func (s *Service) mcpChange(c McpChange) {
	if s.mcpChanged != nil {
		s.mcpChanged(c)
	}
}

// SetMcpProviderBlockedAt injects the reader of the DuckDuckGo block time (the
// web search provider owns the state); the zero time means not blocked.
func (s *Service) SetMcpProviderBlockedAt(fn func() time.Time) { s.mcpProviderBlockedAt = fn }

// requireMcpAdmin is the gate of every management call: the module must be on,
// then the principal needs the admin scope.
func (s *Service) requireMcpAdmin(ctx context.Context, principal auth.Token) error {
	if err := s.RequireMcpModule(ctx); err != nil {
		return err
	}
	if !isAdmin(principal) {
		return ErrPrincipalForbidden
	}
	return nil
}

func (s *Service) sealMcpSecret(plain string) (string, error) {
	return capture.SealSecret(s.cipher, s.settingsVolatile, plain)
}

// mcpServerByID loads a server; an unknown id is ErrMcpServerNotFound.
func (s *Service) mcpServerByID(ctx context.Context, id string) (routing.McpServer, error) {
	srv, err := s.routes.McpServer(ctx, id)
	if errors.Is(err, storeerr.ErrNotFound) {
		return routing.McpServer{}, ErrMcpServerNotFound
	}
	return srv, err
}

func (s *Service) mcpServerDTO(ctx context.Context, srv routing.McpServer) (McpServerDTO, error) {
	rgIDs, err := s.routes.ResourceGroupsByMcpServer(ctx, srv.ID)
	if err != nil {
		return McpServerDTO{}, err
	}
	dto := McpServerDTO{
		ID: srv.ID, Slug: srv.Slug, Name: srv.Name, Description: srv.Description, Kind: srv.Kind,
		Enabled: srv.Enabled, Settings: mcpconf.MaskSecrets(srv.Kind, srv.Settings), ResourceGroupIDs: rgIDs,
		CreatedAt: srv.CreatedAt, UpdatedAt: srv.UpdatedAt, ContainerID: srv.ContainerID,
	}
	if srv.Kind == mcpconf.KindWebSearch && s.mcpProviderBlockedAt != nil && providerOf(srv.Settings) == mcpconf.ProviderDuckDuckGo {
		if at := s.mcpProviderBlockedAt(); !at.IsZero() {
			dto.ProviderBlockedAt = &at
		}
	}
	return dto, nil
}

func providerOf(settings json.RawMessage) string {
	var probe struct {
		Provider string `json:"provider"`
	}
	_ = json.Unmarshal(settings, &probe)
	return probe.Provider
}

// mcpListAccess is the one predicate behind the MCP server list: the workload
// servers the caller manages (nil while the workload module is off), or
// ErrPrincipalForbidden when the caller is neither an admin nor holds the
// workload right on any server.
func (s *Service) mcpListAccess(ctx context.Context, principal auth.Token) (map[string]bool, error) {
	var managed map[string]bool
	if s.RequireWorkloadModule(ctx) == nil {
		var err error
		if managed, err = s.manageableWorkloadServers(ctx, principal); err != nil {
			return nil, err
		}
	}
	if !isAdmin(principal) && len(managed) == 0 {
		return nil, ErrPrincipalForbidden
	}
	return managed, nil
}

// CanManageMcpServers reports whether the MCP server list answers the caller
// with 200 (an admin, or a holder of the workload right on at least one
// workload server); it is the portal's gate for the MCP servers page.
func (s *Service) CanManageMcpServers(ctx context.Context, principal auth.Token) (bool, error) {
	if _, err := s.mcpListAccess(ctx, principal); err != nil {
		if errors.Is(err, ErrPrincipalForbidden) {
			return false, nil
		}
		return false, err
	}
	return true, nil
}

// ListMcpServers lists the instances the caller may see, ordered by name then
// id: an admin sees every one (built-ins and container servers); a holder of the
// workload right sees the container servers on the servers they manage (an empty
// list when there are none yet). A caller who is neither admin nor holds the
// workload right on any server is ErrPrincipalForbidden, whatever the data.
func (s *Service) ListMcpServers(ctx context.Context, principal auth.Token) ([]McpServerDTO, error) {
	if err := s.RequireMcpModule(ctx); err != nil {
		return nil, err
	}
	admin := isAdmin(principal)
	managed, err := s.mcpListAccess(ctx, principal)
	if err != nil {
		return nil, err
	}
	list, err := s.routes.McpServers(ctx)
	if err != nil {
		return nil, err
	}
	sortMcpServers(list)
	out := make([]McpServerDTO, 0, len(list))
	for _, srv := range list {
		visible, err := s.mcpServerVisible(ctx, srv, admin, managed)
		if err != nil {
			return nil, err
		}
		if !visible {
			continue
		}
		dto, err := s.mcpServerDTO(ctx, srv)
		if err != nil {
			return nil, err
		}
		out = append(out, dto)
	}
	return out, nil
}

// mcpServerVisible says whether srv is in the list of a caller who is admin or
// holds the workload right on the servers in managed: an admin sees every
// instance, anyone else the container servers on a managed server.
func (s *Service) mcpServerVisible(ctx context.Context, srv routing.McpServer, admin bool, managed map[string]bool) (bool, error) {
	if admin {
		return true, nil
	}
	if srv.Kind != mcpconf.KindContainer || srv.ContainerID == "" {
		return false, nil
	}
	c, err := s.routes.WorkloadContainer(ctx, srv.ContainerID)
	if errors.Is(err, storeerr.ErrNotFound) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return managed[c.ServerID], nil
}

// GetMcpServer returns one instance the caller may see (ListMcpServers).
func (s *Service) GetMcpServer(ctx context.Context, principal auth.Token, id string) (McpServerDTO, error) {
	srv, err := s.loadMcpServerFor(ctx, principal, id, false)
	if err != nil {
		return McpServerDTO{}, err
	}
	return s.mcpServerDTO(ctx, srv)
}

// storedMcpSettings turns the settings of a request into the document to store:
// secrets merged (kept, cleared or sealed), then validated and normalised, so
// the stored form is canonical (defaults applied, domains normalised).
func (s *Service) storedMcpSettings(kind string, current, req json.RawMessage) (json.RawMessage, error) {
	merged, err := mcpconf.MergeSecrets(kind, current, req, s.sealMcpSecret)
	if err != nil {
		return nil, err
	}
	parsed, err := mcpconf.ParseSettings(kind, merged)
	if err != nil {
		return nil, err
	}
	return json.Marshal(parsed)
}

func validateMcpText(name, description string) error {
	if len(name) > mcpNameMaxLen {
		return ErrMcpNameInvalid
	}
	if len(description) > mcpDescriptionMaxLen {
		return ErrMcpDescriptionInvalid
	}
	return nil
}

// CreateMcpServer creates an instance. A built-in kind needs the admin scope; a
// container server needs the workload right on its definition's server (admin
// alone is not enough). The slug is validated and immutable afterwards, as is
// the container.
func (s *Service) CreateMcpServer(ctx context.Context, principal auth.Token, req McpServerRequest) (McpServerDTO, error) {
	isContainer := req.Kind == mcpconf.KindContainer
	if err := s.authorizeMcpCreate(ctx, principal, req); err != nil {
		return McpServerDTO{}, err
	}
	slug, name, description, err := mcpCreateText(req)
	if err != nil {
		return McpServerDTO{}, err
	}
	container, settings, err := s.createMcpSettings(ctx, principal, req)
	if err != nil {
		return McpServerDTO{}, err
	}
	now := s.clock().UTC()
	srv := routing.McpServer{
		ContainerID: container.ID,
		ID:          "mcp_" + compactRandomHex(16), Slug: slug, Name: name, Description: description, Kind: req.Kind,
		Enabled: req.Enabled == nil || *req.Enabled, Settings: settings, CreatedAt: now, UpdatedAt: now,
	}
	created, err := s.routes.CreateMcpServer(ctx, srv)
	if err != nil {
		return McpServerDTO{}, s.mcpCreateError(ctx, err, isContainer, container.ID)
	}
	if isContainer {
		s.workloadDocumentChanged(container.ServerID)
	}
	dto, err := s.mcpServerDTO(ctx, created)
	if err != nil {
		return dto, err
	}
	return s.withImageWarnings(ctx, principal, created, dto), nil
}

// authorizeMcpCreate checks the caller and the kind of a create: a container
// server needs the module on (the workload right is checked with its
// definition), a built-in kind the admin scope and no container.
func (s *Service) authorizeMcpCreate(ctx context.Context, principal auth.Token, req McpServerRequest) error {
	if req.Kind == mcpconf.KindContainer {
		return s.RequireMcpModule(ctx)
	}
	if err := s.requireMcpAdmin(ctx, principal); err != nil {
		return err
	}
	if !mcpconf.BuiltinKind(req.Kind) || (req.ContainerID != nil && strings.TrimSpace(*req.ContainerID) != "") {
		return ErrMcpKindInvalid
	}
	return nil
}

// mcpCreateText is the validated slug, name (the slug when none is given) and
// description of a create.
func mcpCreateText(req McpServerRequest) (slug, name, description string, err error) {
	if req.Slug != nil {
		slug = strings.TrimSpace(*req.Slug)
	}
	if !mcpSlugPattern.MatchString(slug) {
		return "", "", "", ErrMcpSlugInvalid
	}
	name = slug
	if req.Name != nil && strings.TrimSpace(*req.Name) != "" {
		name = strings.TrimSpace(*req.Name)
	}
	if req.Description != nil {
		description = strings.TrimSpace(*req.Description)
	}
	if err := validateMcpText(name, description); err != nil {
		return "", "", "", err
	}
	return slug, name, description, nil
}

// createMcpSettings is the stored settings of a create and, for a container
// server, its container.
func (s *Service) createMcpSettings(ctx context.Context, principal auth.Token, req McpServerRequest) (routing.WorkloadContainer, json.RawMessage, error) {
	if req.Kind != mcpconf.KindContainer {
		settings, err := s.storedMcpSettings(req.Kind, nil, req.Settings)
		return routing.WorkloadContainer{}, settings, err
	}
	c, stored, err := s.createContainerMcpServer(ctx, principal, req)
	if err != nil {
		return routing.WorkloadContainer{}, nil, err
	}
	return c, json.RawMessage(stored), nil
}

// mcpCreateError maps a store error of a create: a conflict is the container
// already in use (when another server holds it) or the slug taken, a missing
// container is ErrContainerNotFound.
func (s *Service) mcpCreateError(ctx context.Context, err error, isContainer bool, containerID string) error {
	if errors.Is(err, storeerr.ErrConflict) {
		if isContainer {
			if _, found, ferr := s.mcpServerForContainer(ctx, containerID); ferr == nil && found {
				return ErrMcpContainerInUse
			}
		}
		return ErrMcpSlugTaken
	}
	if errors.Is(err, storeerr.ErrNotFound) && isContainer {
		return ErrContainerNotFound
	}
	return err
}

// UpdateMcpServer applies a PATCH (admin). The slug and the kind cannot change.
// Enabling or disabling, and changing a container server's settings, fire the
// change hook.
func (s *Service) UpdateMcpServer(ctx context.Context, principal auth.Token, id string, req McpServerRequest) (McpServerDTO, error) {
	cur, err := s.loadMcpServerFor(ctx, principal, id, true)
	if err != nil {
		return McpServerDTO{}, err
	}
	if err := checkMcpImmutable(cur, req); err != nil {
		return McpServerDTO{}, err
	}
	wasEnabled := cur.Enabled
	if err := applyMcpText(&cur, req); err != nil {
		return McpServerDTO{}, err
	}
	if req.Enabled != nil {
		cur.Enabled = *req.Enabled
	}
	previousSettings := cur.Settings
	settingsChanged, err := s.applyMcpSettings(ctx, &cur, req.Settings)
	if err != nil {
		return McpServerDTO{}, err
	}
	cur.UpdatedAt = s.clock().UTC()
	updated, err := s.routes.UpdateMcpServer(ctx, cur)
	if errors.Is(err, storeerr.ErrNotFound) {
		return McpServerDTO{}, ErrMcpServerNotFound
	}
	if err != nil {
		return McpServerDTO{}, err
	}
	// Enabling or disabling, and a changed container definition (identity,
	// transport, mcp_path: the list cached under the old one is stale), fire
	// the change hook, so the gateway lists the server again and notifies
	// listen streams.
	if updated.Enabled != wasEnabled || (settingsChanged && !bytes.Equal(previousSettings, updated.Settings)) {
		s.mcpChange(McpChange{ServerIDs: []string{id}})
	}
	if settingsChanged {
		// transport, per_user and max_instances are part of the workload document.
		s.containerDocumentChanged(ctx, updated.ContainerID)
	}
	dto, err := s.mcpServerDTO(ctx, updated)
	if err != nil {
		return dto, err
	}
	return s.withImageWarnings(ctx, principal, updated, dto), nil
}

// checkMcpImmutable refuses a PATCH that changes the container, the slug or
// the kind.
func checkMcpImmutable(cur routing.McpServer, req McpServerRequest) error {
	switch {
	case req.ContainerID != nil && strings.TrimSpace(*req.ContainerID) != cur.ContainerID:
		return ErrMcpContainerImmutable
	case req.Slug != nil && strings.TrimSpace(*req.Slug) != cur.Slug:
		return ErrMcpSlugImmutable
	case req.Kind != "" && req.Kind != cur.Kind:
		return ErrMcpKindInvalid
	}
	return nil
}

// applyMcpText applies a PATCH's name (empty: the slug) and description to cur
// and validates them.
func applyMcpText(cur *routing.McpServer, req McpServerRequest) error {
	if req.Name != nil {
		if cur.Name = strings.TrimSpace(*req.Name); cur.Name == "" {
			cur.Name = cur.Slug
		}
	}
	if req.Description != nil {
		cur.Description = strings.TrimSpace(*req.Description)
	}
	return validateMcpText(cur.Name, cur.Description)
}

// applyMcpSettings stores a PATCH's settings (absent or null: kept) in cur.
// containerChanged says a container server's settings were written.
func (s *Service) applyMcpSettings(ctx context.Context, cur *routing.McpServer, req json.RawMessage) (containerChanged bool, err error) {
	if raw := strings.TrimSpace(string(req)); raw == "" || raw == "null" {
		return false, nil
	}
	if cur.Kind != mcpconf.KindContainer {
		settings, err := s.storedMcpSettings(cur.Kind, cur.Settings, req)
		if err != nil {
			return false, err
		}
		cur.Settings = settings
		return false, nil
	}
	c, err := s.routes.WorkloadContainer(ctx, cur.ContainerID)
	if err != nil {
		return false, err
	}
	stored, err := s.storedContainerMcpSettings(ctx, c, cur.Settings, req)
	if err != nil {
		return false, err
	}
	cur.Settings = stored
	return true, nil
}

// containerDocumentChanged tells the workload layer that the document of the
// server running containerID changed; a container that cannot be read is
// skipped.
func (s *Service) containerDocumentChanged(ctx context.Context, containerID string) {
	if c, err := s.routes.WorkloadContainer(ctx, containerID); err == nil {
		s.workloadDocumentChanged(c.ServerID)
	}
}

// DeleteMcpServer removes an instance (admin). The store cascade drops its
// links and image ids; the token selections are dropped first through the token
// repository (the memory driver has no foreign keys to do it), so a failure
// leaves the server in place and the call can be retried. The call records keep
// the slug.
func (s *Service) DeleteMcpServer(ctx context.Context, principal auth.Token, id string) error {
	srv, err := s.loadMcpServerFor(ctx, principal, id, true)
	if err != nil {
		return err
	}
	if s.tokens != nil {
		if err := s.tokens.RemoveMcpServerFromTokens(ctx, id); err != nil {
			return err
		}
	}
	if err := s.routes.DeleteMcpServer(ctx, id); err != nil {
		if errors.Is(err, storeerr.ErrNotFound) {
			return ErrMcpServerNotFound
		}
		return err
	}
	s.mcpChange(McpChange{ServerIDs: []string{id}})
	if srv.Kind == mcpconf.KindContainer {
		s.containerDocumentChanged(ctx, srv.ContainerID)
	}
	return nil
}

// McpServerCalls lists the newest calls of one server (admin). limit defaults to
// 50 and is capped at 200.
func (s *Service) McpServerCalls(ctx context.Context, principal auth.Token, id string, limit int) ([]McpToolCallDTO, error) {
	if _, err := s.loadMcpServerFor(ctx, principal, id, false); err != nil {
		return nil, err
	}
	switch {
	case limit <= 0:
		limit = mcpCallsDefaultLimit
	case limit > mcpCallsMaxLimit:
		limit = mcpCallsMaxLimit
	}
	calls, err := s.routes.McpToolCallsByServer(ctx, id, limit)
	if err != nil {
		return nil, err
	}
	out := make([]McpToolCallDTO, 0, len(calls))
	for _, c := range calls {
		out = append(out, McpToolCallDTO(c))
	}
	return out, nil
}

// McpWebSearchSettingsForTest is the settings of a web search server as its
// test button runs them (admin): the stored settings with their secrets opened
// or, when override is non-empty, the unsaved form values (a secret key absent
// from override keeps the stored value, "" clears it, anything else is used as
// typed). The result lives in memory for one test search; nothing is stored,
// and it must never reach a response or a log.
func (s *Service) McpWebSearchSettingsForTest(ctx context.Context, principal auth.Token, id string, override json.RawMessage) (mcpconf.WebSearchSettings, error) {
	if err := s.requireMcpAdmin(ctx, principal); err != nil {
		return mcpconf.WebSearchSettings{}, err
	}
	srv, err := s.mcpServerByID(ctx, id)
	if err != nil {
		return mcpconf.WebSearchSettings{}, err
	}
	if srv.Kind != mcpconf.KindWebSearch {
		return mcpconf.WebSearchSettings{}, ErrMcpKindInvalid
	}
	opened, err := mcpconf.OpenSecrets(srv.Kind, srv.Settings, func(v string) (string, error) {
		return capture.OpenSecret(s.cipher, v)
	})
	if err != nil {
		return mcpconf.WebSearchSettings{}, err
	}
	doc := opened
	if raw := strings.TrimSpace(string(override)); raw != "" && raw != "null" {
		if doc, err = mcpconf.MergeSecrets(srv.Kind, opened, override, func(plain string) (string, error) { return plain, nil }); err != nil {
			return mcpconf.WebSearchSettings{}, err
		}
	}
	parsed, err := mcpconf.ParseSettings(srv.Kind, doc)
	if err != nil {
		return mcpconf.WebSearchSettings{}, err
	}
	set, ok := parsed.(mcpconf.WebSearchSettings)
	if !ok {
		return mcpconf.WebSearchSettings{}, mcpconf.ErrSettingsInvalid
	}
	return set, nil
}
