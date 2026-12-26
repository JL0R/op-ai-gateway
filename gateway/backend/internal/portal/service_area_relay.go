// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package portal

import (
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"errors"
	"op-ai-gateway/internal/store"
	"op-ai-gateway/internal/storeerr"
	"strings"
)

// Principal kinds of the secrets that agents hold for an area: a working
// copy of an agent session and a workload volume. The gateway's own secret
// (AreaPrincipalGateway) is not among them.
const (
	AreaPrincipalAgentSessionPrefix = "agent_session:"
	AreaPrincipalWorkloadPrefix     = "workload:"
)

// ErrAreaRelayUnauthorized is every refusal of the area relay: an unknown or
// soft-deleted area, an unknown bearer, a bearer of the wrong principal kind.
// The relay answers all of them alike.
var ErrAreaRelayUnauthorized = errors.New("area relay unauthorized")

// MatchAreaRelaySecret reports whether bearer is the secret of one of secrets
// that an agent session or a workload holds: its SHA-256 is compared in
// constant time against every such row, so no row's position or principal
// shows in the timing. Rows of any other principal (the gateway's own
// included) and rows whose stored hash does not decode never match. It is the
// relay's whole secret decision, shared with tests that stand in for the
// service.
func MatchAreaRelaySecret(secrets []store.FileAreaSecret, bearer string) bool {
	sum := sha256.Sum256([]byte(bearer))
	match := 0
	for _, sec := range secrets {
		if !strings.HasPrefix(sec.Principal, AreaPrincipalAgentSessionPrefix) &&
			!strings.HasPrefix(sec.Principal, AreaPrincipalWorkloadPrefix) {
			continue
		}
		want, err := hex.DecodeString(sec.SecretSHA256)
		if err != nil {
			continue
		}
		match |= subtle.ConstantTimeCompare(sum[:], want)
	}
	return match == 1
}

// AreaRelayTarget authorizes a relayed request to an area's storage server
// and returns where to send it. The bearer must be the secret of a grant of
// the area whose principal is an agent session's or a workload's: its
// SHA-256 is compared in constant time against every such row, read afresh
// on each call, so a revoked grant stops working at once. Any other bearer,
// the gateway's own secret included, is ErrAreaRelayUnauthorized. The
// returned target carries no secret: the relay forwards the caller's own
// bearer, and the gateway opens neither the area's data key nor its own
// secret for it.
func (s *Service) AreaRelayTarget(ctx context.Context, areaID, bearer string) (StorageListenerTarget, error) {
	if s.fileAreas == nil || areaID == "" || bearer == "" {
		return StorageListenerTarget{}, ErrAreaRelayUnauthorized
	}
	secrets, err := s.fileAreas.FileAreaSecrets(ctx, areaID)
	if err != nil {
		return StorageListenerTarget{}, err
	}
	if !MatchAreaRelaySecret(secrets, bearer) {
		return StorageListenerTarget{}, ErrAreaRelayUnauthorized
	}
	area, err := s.fileAreas.FileAreaByID(ctx, areaID)
	if errors.Is(err, storeerr.ErrNotFound) || (err == nil && area.DeletedAt != nil) {
		return StorageListenerTarget{}, ErrAreaRelayUnauthorized
	}
	if err != nil {
		return StorageListenerTarget{}, err
	}
	if s.routes == nil {
		return StorageListenerTarget{}, ErrStorageAgentUnreachable
	}
	srv, err := s.routes.AIServerByID(ctx, area.StorageServerID)
	if err != nil {
		return StorageListenerTarget{}, err
	}
	st := s.storageStatus(ctx, srv)
	if err := storageListenerReachable(st); err != nil {
		return StorageListenerTarget{}, err
	}
	return s.storageListenerEndpoint(ctx, srv, st)
}
