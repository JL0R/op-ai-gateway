// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package portal

import (
	"context"
	"errors"
	"op-ai-gateway/internal/routing"
	"op-ai-gateway/internal/storeerr"
	"slices"
)

// ErrMaskUnsupported: the server's agent cannot mask a vault value in a live
// agent instance's log (it lacks instance_mask).
var ErrMaskUnsupported = errors.New("vault: the server's agent cannot mask values in a live instance")

// vaultOutcomeOK is the outcome a successful release writes to the log.
const vaultOutcomeOK = "ok"

// VaultReleaseDTO is the answer of an on-demand release: the one place a value
// leaves the vault through the API.
type VaultReleaseDTO struct {
	Name    string `json:"name"`
	Kind    string `json:"kind"`
	Value   string `json:"value"`
	Version int    `json:"version"`
}

// SessionVaultEntries are the entries a session may use: the selection fixed
// at its start, one entry per name (resolveVaultNames), narrowed to the entries granted to its template and usable by
// its user right now (own personal entry, or shared entry provisioned through
// one of the user's resource groups). Sorted by name; the sealed values stay
// sealed.
func (s *Service) SessionVaultEntries(ctx context.Context, sess routing.AgentSession) ([]routing.VaultEntry, error) {
	out := []routing.VaultEntry{}
	if len(sess.VaultEntryIDs) == 0 {
		return out, nil
	}
	scope, err := s.newVaultUsableScope(ctx, sess.UserID)
	if err != nil {
		return nil, err
	}
	selected, err := s.selectedVaultEntries(ctx, sess)
	if err != nil {
		return nil, err
	}
	for _, e := range resolveVaultNames(selected) {
		granted, err := s.vaultGrantedTo(ctx, e.ID, sess.TemplateID)
		if err != nil {
			return nil, err
		}
		if granted && scope.allows(e) {
			out = append(out, e)
		}
	}
	return out, nil
}

// selectedVaultEntries reads the entries the session selected at start; ids
// that no longer exist are skipped.
func (s *Service) selectedVaultEntries(ctx context.Context, sess routing.AgentSession) ([]routing.VaultEntry, error) {
	out := make([]routing.VaultEntry, 0, len(sess.VaultEntryIDs))
	for _, id := range sess.VaultEntryIDs {
		e, err := s.routes.VaultEntryByID(ctx, id)
		if errors.Is(err, storeerr.ErrNotFound) {
			continue
		}
		if err != nil {
			return nil, err
		}
		out = append(out, e)
	}
	return out, nil
}

// vaultGrantedTo reports whether entryID is granted to templateID. An empty
// entry id reads the same way and answers false, so a caller can keep its work
// the same for a miss.
func (s *Service) vaultGrantedTo(ctx context.Context, entryID, templateID string) (bool, error) {
	ids, err := s.routes.VaultEntryAgents(ctx, entryID)
	if err != nil {
		return false, err
	}
	return entryID != "" && slices.Contains(ids, templateID), nil
}

// vaultLog appends one access row; the row never carries a value.
func (s *Service) vaultLog(ctx context.Context, e routing.VaultEntry, sess routing.AgentSession, kind string, bytes int) error {
	return s.routes.AppendVaultAccess(ctx, routing.VaultAccess{
		EntryID: e.ID, EntryName: e.Name, AgentSessionID: sess.ID, UserID: sess.UserID, Kind: kind, Outcome: vaultOutcomeOK,
		Bytes: int64(bytes), At: s.clock().UTC(),
	})
}

// ReleaseEnv returns the values of the session's entries that are released
// (release_allowed) and carry a release_env, by env name, for the instance
// environment, and logs release_env for each. Entries that are not released
// never appear. Two entries naming the same variable: the first by name wins.
// A log failure refuses the whole release: nothing leaves unrecorded.
func (s *Service) ReleaseEnv(ctx context.Context, sess routing.AgentSession) (map[string]string, error) {
	entries, err := s.SessionVaultEntries(ctx, sess)
	if err != nil {
		return nil, err
	}
	out := map[string]string{}
	for _, e := range entries {
		if !e.ReleaseAllowed || e.ReleaseEnv == "" {
			continue
		}
		if _, taken := out[e.ReleaseEnv]; taken {
			continue
		}
		value, err := s.vaultOpen(e.Value)
		if err != nil {
			return nil, err
		}
		if err := s.vaultLog(ctx, e, sess, routing.VaultAccessReleaseEnv, len(value)); err != nil {
			return nil, err
		}
		out[e.ReleaseEnv] = value
	}
	return out, nil
}

// ReleaseOnDemand answers GET /vault/v1/entries/{name} for a run token: the
// value of the released entry called name that belongs to the session.
// Unknown, not selected, not granted, no longer usable and not released are one
// answer (ErrVaultNotFound) with no value and no log row, and they run the same
// reads in the same order, so the cases cannot be told apart by timing.
func (s *Service) ReleaseOnDemand(ctx context.Context, rc RunContext, name string) (VaultReleaseDTO, error) {
	sess, err := s.routes.AgentSessionByID(ctx, rc.SessionID)
	if errors.Is(err, storeerr.ErrNotFound) {
		return VaultReleaseDTO{}, ErrVaultNotFound
	}
	if err != nil {
		return VaultReleaseDTO{}, err
	}
	scope, err := s.newVaultUsableScope(ctx, sess.UserID)
	if err != nil {
		return VaultReleaseDTO{}, err
	}
	// Read every selected entry, whatever the name, and resolve the name once:
	// with a personal and a shared entry of one name only the winner counts.
	selected, err := s.selectedVaultEntries(ctx, sess)
	if err != nil {
		return VaultReleaseDTO{}, err
	}
	var match routing.VaultEntry
	for _, e := range resolveVaultNames(selected) {
		if e.Name == name {
			match = e
		}
	}
	granted, err := s.vaultGrantedTo(ctx, match.ID, sess.TemplateID)
	if err != nil {
		return VaultReleaseDTO{}, err
	}
	value, openErr := s.vaultOpen(match.Value)
	ok := match.ID != "" && sess.TemplateID == rc.TemplateID && granted && scope.allows(match) && match.ReleaseAllowed
	if !ok {
		return VaultReleaseDTO{}, ErrVaultNotFound
	}
	if openErr != nil {
		return VaultReleaseDTO{}, openErr
	}
	if err := s.vaultLog(ctx, match, sess, routing.VaultAccessReleaseOnDemand, len(value)); err != nil {
		return VaultReleaseDTO{}, err
	}
	return VaultReleaseDTO{Name: match.Name, Kind: match.Kind, Value: value, Version: match.Version}, nil
}
