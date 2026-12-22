// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package portal

import (
	"context"
	"errors"
	"log/slog"
	"op-ai-gateway/internal/routing"
	"op-ai-gateway/internal/storeerr"
	"slices"
	"time"
)

// ErrMaskUnsupported: the server's agent cannot mask a vault value in a live
// agent instance's log (it lacks instance_mask).
var ErrMaskUnsupported = errors.New("vault: the server's agent cannot mask values in a live instance")

// ErrVaultMaskFailed: an on-demand release was refused because the value could
// not be masked in the agent instance's log first (503 vault.mask_failed). The
// session is not in a state that runs a turn, the instance is gone or
// unreachable, or its masker is full.
var ErrVaultMaskFailed = errors.New("vault.mask_failed")

// Outcomes of a release in the access log.
const (
	vaultOutcomeOK         = "ok"
	vaultOutcomeMaskFailed = "mask_failed"
)

// vaultMaskTimeout bounds the mask push before an on-demand release.
const vaultMaskTimeout = 5 * time.Second

// MaskValue is one named value to add to an instance's log masker. It mirrors
// the router's mask entry; portal cannot import the MCP gateway core, so the
// gateway converts.
type MaskValue struct {
	Name  string
	Value string
}

// InstanceMasker adds values to the log masker of a live agent instance on its
// ServerAgent and returns how many the masker holds now. It returns
// ErrMaskUnsupported when the agent lacks instance_mask. Wired by the gateway.
type InstanceMasker interface {
	MaskInstance(ctx context.Context, containerID, instanceKey string, values []MaskValue) (int, error)
}

// SetInstanceMasker sets (or replaces) the masker a release on demand pushes
// its value to before returning it. nil, the default, counts as a server
// without instance_mask: the release proceeds unmasked.
func (s *Service) SetInstanceMasker(m InstanceMasker) {
	s.masker = m
}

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
	return s.vaultLogOutcome(ctx, e, sess, kind, vaultOutcomeOK, bytes)
}

// vaultLogOutcome appends one access row with an explicit outcome.
func (s *Service) vaultLogOutcome(ctx context.Context, e routing.VaultEntry, sess routing.AgentSession, kind, outcome string, bytes int) error {
	return s.routes.AppendVaultAccess(ctx, routing.VaultAccess{
		EntryID: e.ID, EntryName: e.Name, AgentSessionID: sess.ID, UserID: sess.UserID, Kind: kind, Outcome: outcome,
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
	if err := s.maskBeforeRelease(ctx, match, sess, value); err != nil {
		return VaultReleaseDTO{}, err
	}
	if err := s.vaultLog(ctx, match, sess, routing.VaultAccessReleaseOnDemand, len(value)); err != nil {
		return VaultReleaseDTO{}, err
	}
	return VaultReleaseDTO{Name: match.Name, Kind: match.Kind, Value: value, Version: match.Version}, nil
}

// maskBeforeRelease runs after a positive release decision and before the
// value leaves: the instance's router adds the value to its log masker, so the
// value cannot appear unmasked in the container's stderr log. Only a session in
// a state with a live instance (ready, prompting, awaiting_permission: the turn is only paused) may release: a recovering session
// is stored as starting, and an ended one has no instance to hold the value.
// Every failure except ErrMaskUnsupported (the server's agent lacks
// instance_mask, or no masker is wired) refuses the release as
// ErrVaultMaskFailed with an access row of outcome mask_failed and no bytes; a
// refused push also logs one Warn (session, entry name, container, error).
func (s *Service) maskBeforeRelease(ctx context.Context, e routing.VaultEntry, sess routing.AgentSession, value string) error {
	if !vaultMaskState(sess.State) {
		return s.refuseMaskFailed(ctx, e, sess)
	}
	if s.masker == nil {
		return nil
	}
	tpl, err := s.routes.AgentTemplateByID(ctx, sess.TemplateID)
	if err != nil {
		return s.refuseMaskFailed(ctx, e, sess)
	}
	pushCtx, cancel := context.WithTimeout(ctx, vaultMaskTimeout)
	defer cancel()
	_, err = s.masker.MaskInstance(pushCtx, tpl.ContainerID, sess.InstanceKey, []MaskValue{{Name: e.Name, Value: value}})
	if err == nil || errors.Is(err, ErrMaskUnsupported) {
		return nil
	}
	// The entry's name only: neither the value nor the masker's error carries it.
	slog.Warn("vault: mask push before an on-demand release refused; the release is refused",
		"session_id", sess.ID, "entry_name", e.Name, "container_id", tpl.ContainerID, "err", err)
	return s.refuseMaskFailed(ctx, e, sess)
}

// refuseMaskFailed records the refused release and answers ErrVaultMaskFailed.
// A failing log write wins: nothing is refused unrecorded either.
func (s *Service) refuseMaskFailed(ctx context.Context, e routing.VaultEntry, sess routing.AgentSession) error {
	if err := s.vaultLogOutcome(ctx, e, sess, routing.VaultAccessReleaseOnDemand, vaultOutcomeMaskFailed, 0); err != nil {
		return err
	}
	return ErrVaultMaskFailed
}

// vaultMaskState reports whether a session in state has a live instance.
func vaultMaskState(state string) bool {
	return state == routing.AgentStateReady || state == routing.AgentStatePrompting || state == routing.AgentStateAwaitingPermission
}
