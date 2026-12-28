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
	"strings"
)

// The sentinels of a token's agent settings (400 on the wire).
var (
	// ErrTokenAgentAccessInvalid: agent_access is not none, all or selected.
	ErrTokenAgentAccessInvalid = errors.New("token.agent_access_invalid")
	// ErrAgentTemplateNotUsable: a selected agent template is not one the
	// token's owner may start (unknown, foreign or not provisioned).
	ErrAgentTemplateNotUsable = errors.New("agents.template_not_usable")
	// ErrAgentServiceNotSupported: a service token carries no agent settings;
	// agent sessions belong to a user.
	ErrAgentServiceNotSupported = errors.New("agents.service_not_supported")
	// ErrVaultEntryNotUsable: a selected vault entry is not one the token's
	// owner may use (unknown, someone else's, or a shared entry that is not
	// provisioned to the owner).
	ErrVaultEntryNotUsable = errors.New("vault.entry_not_usable")
	// ErrVaultNameAmbiguous: a vault selection holds two entries with the same
	// name (a personal and a shared one); names are unique per owner only.
	ErrVaultNameAmbiguous = errors.New("vault.name_ambiguous")
)

// VaultEntryRefDTO is a vault entry as the token picker lists it: never a value.
type VaultEntryRefDTO struct {
	ID     string `json:"id"`
	Name   string `json:"name"`
	Kind   string `json:"kind"`
	Shared bool   `json:"shared"`
}

// MyVaultEntries lists the vault entries the caller may select for a token, as
// references without values.
func (s *Service) MyVaultEntries(ctx context.Context, principal auth.Token) ([]VaultEntryRefDTO, error) {
	entries, err := s.usableVaultEntries(ctx, principal.UserID)
	if err != nil {
		return nil, err
	}
	out := make([]VaultEntryRefDTO, 0, len(entries))
	for _, e := range entries {
		out = append(out, VaultEntryRefDTO{ID: e.ID, Name: e.Name, Kind: e.Kind, Shared: e.OwnerUserID == nil})
	}
	return out, nil
}

// requireUsableVaultEntries is the single check behind vault.entry_not_usable:
// every id must be an entry the vault service says userID may use.
func (s *Service) requireUsableVaultEntries(ctx context.Context, userID string, ids []string) error {
	if len(ids) == 0 {
		return nil
	}
	scope, err := s.newVaultUsableScope(ctx, userID)
	if err != nil {
		return err
	}
	for _, id := range ids {
		e, err := s.routes.VaultEntryByID(ctx, id)
		if errors.Is(err, storeerr.ErrNotFound) || (err == nil && !scope.allows(e)) {
			return ErrVaultEntryNotUsable
		}
		if err != nil {
			return err
		}
	}
	return nil
}

// parseAgentAccess is the trimmed access value; anything but none, all or
// selected is ErrTokenAgentAccessInvalid.
func parseAgentAccess(raw string) (string, error) {
	v := strings.TrimSpace(raw)
	if v != auth.AgentAccessNone && v != auth.AgentAccessAll && v != auth.AgentAccessSelected {
		return "", ErrTokenAgentAccessInvalid
	}
	return v, nil
}

// agentAccessRank orders the access values by reach, as mcpAccessRank.
func agentAccessRank(access string) int {
	switch access {
	case auth.AgentAccessAll:
		return 2
	case auth.AgentAccessSelected:
		return 1
	default:
		return 0
	}
}

// tokenAgentUpdate is a validated agent settings change; zero means nothing to
// write.
type tokenAgentUpdate struct {
	access      string   // the access value the record ends with
	templateIDs []string // the template selection to store; meaningful when setTemplates
	vaultIDs    []string // the vault selection to store; meaningful when setVault
	setTemplates,
	setVault bool
	// widens: the change lets the token reach more than it does now (access
	// raised, a template or an entry added). Only a management principal may
	// widen (requireAgentWidenRight).
	widens bool
}

// requireAgentWidenRight refuses a widening agent write unless the caller may
// manage token settings (a session or an admin-scope bearer), as for MCP: the
// agent access decides what a run token reaches, so an inference-only bearer
// must not grant itself, a sibling or a minted token more than the owner chose.
func requireAgentWidenRight(caller auth.Token, upd tokenAgentUpdate) error {
	if upd.widens && !principalMayManageTokenSetting(caller) {
		return ErrPrincipalForbidden
	}
	return nil
}

func freshIDs(ids, stored []string) []string {
	return slices.DeleteFunc(slices.Clone(ids), func(id string) bool { return slices.Contains(stored, id) })
}

// prepareTokenAgents validates a request's agent_access / agent_template_ids /
// vault_entry_ids for the token record (zero ID while creating) before
// anything is written; nil values keep the stored ones. A service token may
// only stay none. Only NEW ids need to be usable: a stored one that lapsed is
// kept (it just does not count), like the MCP selection.
func (s *Service) prepareTokenAgents(ctx context.Context, record store.TokenRecord, accessReq *string, templatesReq, vaultReq *[]string) (tokenAgentUpdate, error) {
	before := auth.Token{AgentAccess: record.AgentAccess}.EffectiveAgentAccess()
	access, err := requestedAgentAccess(before, accessReq)
	if err != nil {
		return tokenAgentUpdate{}, err
	}
	upd := tokenAgentUpdate{access: access}
	if record.Kind == store.TokenKindService {
		if upd.access != auth.AgentAccessNone || nonEmptyIDs(templatesReq) || nonEmptyIDs(vaultReq) {
			return tokenAgentUpdate{}, ErrAgentServiceNotSupported
		}
		return upd, nil
	}
	if templatesReq != nil {
		if err := s.prepareTokenTemplates(ctx, record, *templatesReq, &upd); err != nil {
			return tokenAgentUpdate{}, err
		}
	}
	if vaultReq != nil {
		if err := s.prepareTokenVault(ctx, record, *vaultReq, &upd); err != nil {
			return tokenAgentUpdate{}, err
		}
	}
	upd.widens = upd.widens || agentAccessRank(upd.access) > agentAccessRank(before)
	return upd, nil
}

// prepareTokenTemplates sets the requested template selection on upd, sorted;
// a template it adds must be usable by the owner and makes upd widen.
func (s *Service) prepareTokenTemplates(ctx context.Context, record store.TokenRecord, req []string, upd *tokenAgentUpdate) error {
	readStored := func(ctx context.Context, id string) ([]string, error) { return s.routes.TokenAgents(ctx, id) }
	ids, widens, err := s.prepareTokenSelection(ctx, record, req, readStored, s.requireUsableTemplates)
	if err != nil {
		return err
	}
	slices.Sort(ids)
	upd.templateIDs, upd.setTemplates = ids, true
	upd.widens = upd.widens || widens
	return nil
}

// prepareTokenVault sets the requested vault selection on upd, sorted; an
// entry it adds must be usable by the owner and makes upd widen, and the
// selected names must be unambiguous.
func (s *Service) prepareTokenVault(ctx context.Context, record store.TokenRecord, req []string, upd *tokenAgentUpdate) error {
	readStored := func(ctx context.Context, id string) ([]string, error) { return s.routes.TokenVaultEntries(ctx, id) }
	ids, widens, err := s.prepareTokenSelection(ctx, record, req, readStored, s.requireUsableVaultEntries)
	if err != nil {
		return err
	}
	if err := s.requireUnambiguousVaultNames(ctx, ids); err != nil {
		return err
	}
	slices.Sort(ids)
	upd.vaultIDs, upd.setVault = ids, true
	upd.widens = upd.widens || widens
	return nil
}

// requestedAgentAccess is the access a request asks for, parsed, or the
// current one when it names none.
func requestedAgentAccess(current string, req *string) (string, error) {
	if req == nil {
		return current, nil
	}
	return parseAgentAccess(*req)
}

// nonEmptyIDs reports whether a request names at least one id.
func nonEmptyIDs(req *[]string) bool { return req != nil && len(*req) > 0 }

// prepareTokenSelection normalizes a requested selection (template or vault
// ids) and checks that the ids it adds to the stored one (readStored; none
// while creating) pass requireUsable for the token's owner. It returns the
// selection, unsorted, and whether it adds any id (a widening).
func (s *Service) prepareTokenSelection(ctx context.Context, record store.TokenRecord, req []string,
	readStored func(context.Context, string) ([]string, error),
	requireUsable func(context.Context, string, []string) error,
) (ids []string, widens bool, err error) {
	ids = normalizeMcpServerIDs(req)
	var stored []string
	if record.ID != "" {
		if stored, err = readStored(ctx, record.ID); err != nil {
			return nil, false, err
		}
	}
	fresh := freshIDs(ids, stored)
	if len(fresh) == 0 {
		return ids, false, nil
	}
	if err := requireUsable(ctx, record.UserID, fresh); err != nil {
		return nil, false, err
	}
	return ids, true, nil
}

// requireUsableTemplates: every id is a template the owner may start now;
// otherwise ErrAgentTemplateNotUsable (unknown and foreign alike), or the
// module guard.
func (s *Service) requireUsableTemplates(ctx context.Context, userID string, ids []string) error {
	if err := s.RequireAgentsModule(ctx); err != nil {
		return err
	}
	usable, _, err := s.usableAgentTemplates(ctx, userTokenPrincipal(auth.Token{UserID: userID}))
	if err != nil {
		return err
	}
	for _, id := range ids {
		if !slices.ContainsFunc(usable, func(t routing.AgentTemplate) bool { return t.ID == id }) {
			return ErrAgentTemplateNotUsable
		}
	}
	return nil
}

// commitTokenAgentSelection writes the validated selections of a token whose
// metadata is already stored.
func (s *Service) commitTokenAgentSelection(ctx context.Context, tokenID string, upd tokenAgentUpdate) error {
	if upd.setTemplates {
		if err := s.routes.SetTokenAgents(ctx, tokenID, upd.templateIDs); err != nil {
			return err
		}
	}
	if upd.setVault {
		if err := s.routes.SetTokenVaultEntries(ctx, tokenID, upd.vaultIDs); err != nil {
			return err
		}
	}
	return nil
}

// tokenAgentFields is what a token DTO shows of the token's agent settings.
type tokenAgentFields struct {
	access      string
	templateIDs []string
	vaultIDs    []string
}

// tokenAgentView reads the stored selections; a store error fails the read
// (showing an empty selection would let a client that writes the DTO back
// erase the stored one). A service token shows the defaults.
func (s *Service) tokenAgentView(ctx context.Context, record store.TokenRecord) (tokenAgentFields, error) {
	out := tokenAgentFields{access: auth.Token{AgentAccess: record.AgentAccess}.EffectiveAgentAccess(), templateIDs: []string{}, vaultIDs: []string{}}
	if record.Kind == store.TokenKindService || s.routes == nil {
		return out, nil
	}
	var err error
	if out.templateIDs, err = s.routes.TokenAgents(ctx, record.ID); err != nil {
		return tokenAgentFields{}, err
	}
	if out.vaultIDs, err = s.routes.TokenVaultEntries(ctx, record.ID); err != nil {
		return tokenAgentFields{}, err
	}
	return out, nil
}

// AgentServerRefDTO is a workload server a personal agent template may use, as
// a reference: the id, the name and the isolation policy (container or vm), so
// the editor can fix the isolation to VM on a vm-only server.
type AgentServerRefDTO struct {
	ID              string `json:"id"`
	Name            string `json:"name"`
	IsolationPolicy string `json:"isolation_policy"`
}

// MyAgentServers lists the workload servers whose owner opted in
// (user_agents_allowed) for a caller who holds the own-agents right: the
// servers a personal template can be created on. A caller without the right
// gets an empty list, so the portal can ask unconditionally.
func (s *Service) MyAgentServers(ctx context.Context, principal auth.Token) ([]AgentServerRefDTO, error) {
	out := []AgentServerRefDTO{}
	allowed, err := s.CanCreateOwnAgents(ctx, principal.UserID)
	if err != nil || !allowed {
		return out, err
	}
	servers, err := s.routes.AIServers(ctx)
	if err != nil {
		return nil, err
	}
	for _, srv := range servers {
		if srv.UserAgentsAllowed && srv.HasRole(routing.ServerRoleWorkload) {
			out = append(out, AgentServerRefDTO{ID: srv.ID, Name: srv.Name, IsolationPolicy: routing.NormalizeWorkloadIsolation(srv.WorkloadIsolation)})
		}
	}
	slices.SortFunc(out, func(a, b AgentServerRefDTO) int { return strings.Compare(a.Name, b.Name) })
	return out, nil
}
