// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package portal

import (
	"context"
	"errors"
	"op-ai-gateway/internal/auth"
	"op-ai-gateway/internal/routing"
	"op-ai-gateway/internal/store"
	"op-ai-gateway/internal/storeerr"
	"slices"
	"sort"
	"strings"
)

// The sentinels of a token's MCP access setting (400 on the wire).
var (
	// ErrTokenMcpServerNotGranted: a selected server is not in the set the
	// token's principal is granted (unknown, disabled or not linked to one of
	// its resource groups).
	ErrTokenMcpServerNotGranted = errors.New("token.mcp_server_not_granted")
	// ErrTokenMcpAccessInvalid: mcp_access is not none, all or selected.
	ErrTokenMcpAccessInvalid = errors.New("token.mcp_access_invalid")
)

// McpEffectiveServers is the set of MCP servers principal (a token) may call
// right now, sorted by slug, never nil on success. It is evaluated live on every
// call, with no cache: the grant (resource-group links and provisioning), the
// server's enabled flag and the token's selection are all read at call time.
// fullGrant (the portal chat session, which holds no token record) returns the
// whole granted set. Otherwise the token's mcp_access decides: none is empty,
// all is the granted set, selected is the granted set intersected with the
// stored selection. A store error is returned with a nil slice and never allows.
func (s *Service) McpEffectiveServers(ctx context.Context, principal auth.Token, fullGrant bool) ([]routing.McpServer, error) {
	switch {
	case fullGrant:
		return s.McpGrantedServers(ctx, principal)
	case principal.EffectiveMcpAccess() == auth.McpAccessAll:
		return s.McpGrantedServers(ctx, principal)
	case principal.EffectiveMcpAccess() != auth.McpAccessSelected:
		return []routing.McpServer{}, nil
	}
	granted, err := s.McpGrantedServers(ctx, principal)
	if err != nil {
		return nil, err
	}
	selected, err := s.tokens.TokenMcpServers(ctx, principal.ID)
	if err != nil {
		return nil, err
	}
	out := make([]routing.McpServer, 0, len(granted))
	for _, srv := range granted {
		if slices.Contains(selected, srv.ID) {
			out = append(out, srv)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Slug < out[j].Slug })
	return out, nil
}

// tokenMcpPrincipal is the auth principal of a stored token record: the owner
// user or the service it acts as, carrying the token's id and access setting.
func tokenMcpPrincipal(record store.TokenRecord) auth.Token {
	p := userTokenPrincipal(auth.Token{UserID: record.UserID})
	if record.Kind == store.TokenKindService {
		p = serviceTokenPrincipal(record.ServiceID)
	}
	p.ID = record.ID
	p.McpAccess = record.McpAccess
	return p
}

// tokenMcpFields is what a token DTO shows of the token's MCP settings.
type tokenMcpFields struct {
	access       string
	ids          []string
	effective    []McpServerRefDTO
	hostedActive bool
}

// tokenMcpView renders the MCP fields of a stored token's DTO. A store error
// fails the read: showing an empty selection would let a client that writes the
// DTO back erase the stored one. While the MCP module is off nothing is
// reachable, so the effective set is empty and hosted web search inactive
// without reading the grant (a grant read cannot fail the token list then);
// the stored selection is still read, for the same write-back reason. A
// module switch that cannot be read counts as on here (the reads decide).
func (s *Service) tokenMcpView(ctx context.Context, record store.TokenRecord) (tokenMcpFields, error) {
	p := tokenMcpPrincipal(record)
	ids, err := s.tokens.TokenMcpServers(ctx, record.ID)
	if err != nil {
		return tokenMcpFields{}, err
	}
	out := tokenMcpFields{access: p.EffectiveMcpAccess(), ids: ids, effective: []McpServerRefDTO{}}
	if enabled, err := s.McpModuleEnabled(ctx); err == nil && !enabled {
		return out, nil
	}
	servers, err := s.McpEffectiveServers(ctx, p, false)
	if err != nil {
		return tokenMcpFields{}, err
	}
	for _, srv := range servers {
		out.effective = append(out.effective, mcpServerRef(srv))
	}
	if out.hostedActive, err = s.hostedWebSearchActive(ctx, record); err != nil {
		return tokenMcpFields{}, err
	}
	return out, nil
}

// discardUnfinishedToken removes a token whose creation failed after the record
// was stored, so the owner can retry under the same name. Best effort: the
// caller returns the original error either way.
func (s *Service) discardUnfinishedToken(ctx context.Context, id string) {
	_ = s.tokens.DeleteToken(ctx, id)
}

// tokenMcpUpdate is a validated MCP access change; zero means nothing to write.
type tokenMcpUpdate struct {
	access     string   // the access value the record ends with
	ids        []string // the selection to store; meaningful when setIDs
	setIDs     bool
	selChanged bool // access or selection differs from the stored one
	// widens: the change lets the token reach more than it does now (none to
	// selected or all, selected to all, or a server added to the selection).
	// Only a management principal may widen (requireMcpWidenRight).
	widens bool
}

// mcpAccessRank orders the access values by reach: selected is a subset of
// all, none reaches nothing.
func mcpAccessRank(access string) int {
	switch access {
	case auth.McpAccessAll:
		return 2
	case auth.McpAccessSelected:
		return 1
	default:
		return 0
	}
}

// requireMcpWidenRight refuses a token write that widens the token's MCP reach
// (upd.widens) or sets a new hosted web search server (hostedReq against the
// stored hostedStored) unless the caller may manage token settings
// (principalMayManageTokenSetting). MCP access decides which servers the
// token reaches, per-user servers acting with the user's stored credentials
// among them, so an inference-only bearer must not grant itself, a sibling
// or a token it mints more than the owner chose; narrowing stays open.
func requireMcpWidenRight(caller auth.Token, upd tokenMcpUpdate, hostedStored string, hostedReq *string) error {
	hostedWidens := hostedReq != nil && strings.TrimSpace(*hostedReq) != "" && strings.TrimSpace(*hostedReq) != hostedStored
	if (upd.widens || hostedWidens) && !principalMayManageTokenSetting(caller) {
		return ErrPrincipalForbidden
	}
	return nil
}

// prepareTokenMcp validates a request's mcp_access / mcp_server_ids for the
// token record (zero ID while creating) before anything is written. nil values
// keep the stored ones. Every selected id must be in the set grantPrincipal is
// granted: the store cannot reject an unknown id, so this is the only check.
func (s *Service) prepareTokenMcp(ctx context.Context, record store.TokenRecord, accessReq *string, idsReq *[]string) (tokenMcpUpdate, error) {
	upd := tokenMcpUpdate{access: tokenMcpPrincipal(record).EffectiveMcpAccess()}
	before := upd.access
	if accessReq != nil {
		v, err := parseMcpAccess(*accessReq)
		if err != nil {
			return tokenMcpUpdate{}, err
		}
		upd.access = v
	}
	if idsReq != nil {
		ids := normalizeMcpServerIDs(*idsReq)
		widens, err := s.requireGrantedNewMcpIDs(ctx, record, ids)
		if err != nil {
			return tokenMcpUpdate{}, err
		}
		sort.Strings(ids)
		upd.ids, upd.setIDs, upd.widens = ids, true, widens
	}
	upd.widens = upd.widens || mcpAccessRank(upd.access) > mcpAccessRank(before)
	changed, err := s.mcpSelectionChanged(ctx, record.ID, upd, before)
	if err != nil {
		return tokenMcpUpdate{}, err
	}
	upd.selChanged = changed
	return upd, nil
}

// parseMcpAccess is the trimmed access value; anything but none, all or
// selected is ErrTokenMcpAccessInvalid.
func parseMcpAccess(raw string) (string, error) {
	v := strings.TrimSpace(raw)
	if v != auth.McpAccessNone && v != auth.McpAccessAll && v != auth.McpAccessSelected {
		return "", ErrTokenMcpAccessInvalid
	}
	return v, nil
}

// normalizeMcpServerIDs trims the ids and drops empty and repeated ones,
// keeping the first occurrence.
func normalizeMcpServerIDs(raw []string) []string {
	ids := make([]string, 0, len(raw))
	for _, id := range raw {
		id = strings.TrimSpace(id)
		if id != "" && !slices.Contains(ids, id) {
			ids = append(ids, id)
		}
	}
	return ids
}

// requireGrantedNewMcpIDs checks the ids of a selection that the token record
// (zero ID while creating) does not select yet against the set its principal
// is granted; one outside it is ErrTokenMcpServerNotGranted. A server the
// token already selected is kept even when it stopped being granted (it just
// does not count), so only NEW ids need the grant. widens says there are new
// ids.
func (s *Service) requireGrantedNewMcpIDs(ctx context.Context, record store.TokenRecord, ids []string) (widens bool, err error) {
	var stored []string
	if record.ID != "" {
		if stored, err = s.tokens.TokenMcpServers(ctx, record.ID); err != nil {
			return false, err
		}
	}
	fresh := slices.DeleteFunc(slices.Clone(ids), func(id string) bool { return slices.Contains(stored, id) })
	if len(fresh) == 0 {
		return false, nil
	}
	granted, err := s.McpGrantedServers(ctx, tokenMcpPrincipal(record))
	if err != nil {
		return false, err
	}
	for _, id := range fresh {
		if !slices.ContainsFunc(granted, func(g routing.McpServer) bool { return g.ID == id }) {
			return false, ErrTokenMcpServerNotGranted
		}
	}
	return true, nil
}

// mcpSelectionChanged says upd changes the access (from before) or the
// selection the token record recordID (empty while creating) stores.
func (s *Service) mcpSelectionChanged(ctx context.Context, recordID string, upd tokenMcpUpdate, before string) (bool, error) {
	changed := upd.access != before
	if !upd.setIDs {
		return changed, nil
	}
	if recordID == "" {
		return changed || len(upd.ids) > 0, nil
	}
	current, err := s.tokens.TokenMcpServers(ctx, recordID)
	if err != nil {
		return false, err
	}
	return changed || !slices.Equal(current, upd.ids), nil
}

// commitTokenMcpSelection writes the validated selection of a token whose
// metadata is already stored and tells the session layer what changed.
func (s *Service) commitTokenMcpSelection(ctx context.Context, tokenID string, upd tokenMcpUpdate) error {
	if upd.setIDs {
		if err := s.tokens.ReplaceTokenMcpServers(ctx, tokenID, upd.ids); err != nil {
			return err
		}
	}
	if upd.selChanged {
		s.mcpChange(McpChange{TokenIDs: []string{tokenID}})
	}
	return nil
}

// TokenMcpCalls lists the newest MCP calls made with one token, newest first.
// It follows the token's view rights: the owner of a user token, and whoever
// may read the service's tokens for a service token; anyone else gets
// ErrTokenNotFound (no existence leak). limit defaults to 50, at most 200.
func (s *Service) TokenMcpCalls(ctx context.Context, p auth.Token, tokenID string, limit int) ([]McpToolCallDTO, error) {
	tokenID = strings.TrimSpace(tokenID)
	if tokenID == "" || tokenID == ChatSessionTokenID {
		return nil, ErrTokenNotFound
	}
	record, err := s.tokens.TokenByID(ctx, tokenID)
	if errors.Is(err, storeerr.ErrNotFound) {
		return nil, ErrTokenNotFound
	}
	if err != nil {
		return nil, err
	}
	if record.Kind == store.TokenKindService {
		if _, err := s.authorizeServiceTokens(ctx, p, record.ServiceID); err != nil {
			if errors.Is(err, ErrServiceNotFound) || errors.Is(err, ErrServiceForbidden) {
				return nil, ErrTokenNotFound
			}
			return nil, err
		}
	} else if record.UserID != p.UserID {
		return nil, ErrTokenNotFound
	}
	switch {
	case limit <= 0:
		limit = mcpCallsDefaultLimit
	case limit > mcpCallsMaxLimit:
		limit = mcpCallsMaxLimit
	}
	calls, err := s.routes.McpToolCallsByToken(ctx, tokenID, limit)
	if err != nil {
		return nil, err
	}
	out := make([]McpToolCallDTO, 0, len(calls))
	for _, c := range calls {
		out = append(out, McpToolCallDTO(c))
	}
	return out, nil
}

// ServiceMcpServers is the servers granted to the service itself, as references
// (the service-token picker); gated like the service's tokens.
func (s *Service) ServiceMcpServers(ctx context.Context, principal auth.Token, serviceID string) ([]McpServerRefDTO, error) {
	svc, err := s.authorizeServiceTokens(ctx, principal, serviceID)
	if err != nil {
		return nil, err
	}
	if err := s.RequireMcpModule(ctx); err != nil {
		return nil, err
	}
	granted, err := s.McpGrantedServers(ctx, serviceTokenPrincipal(svc.ID))
	if err != nil {
		return nil, err
	}
	out := make([]McpServerRefDTO, 0, len(granted))
	for _, srv := range granted {
		out = append(out, mcpServerRef(srv))
	}
	return out, nil
}
