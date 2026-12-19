// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package portal

import (
	"context"
	"crypto/ecdsa"
	"errors"
	"fmt"
	"op-ai-gateway/internal/auth"
	"op-ai-gateway/internal/capture"
	"op-ai-gateway/internal/mcpconf"
	"op-ai-gateway/internal/mcpjwt"
	"op-ai-gateway/internal/routing"
	"slices"
	"time"
)

// The signing key schedule (spec §16.4): the active key is replaced after 90
// days, and the replaced key stays in the JWKS for 7 days so tokens signed just
// before the rotation (and containers that have not re-read the JWKS) stay valid.
const (
	mcpSigningKeyLifetime = 90 * 24 * time.Hour
	mcpSigningKeyOverlap  = 7 * 24 * time.Hour
)

// ErrMcpPublicURLRequired refuses a jwt container server (and the OAuth
// endpoints) while OP_AI_GATEWAY_PUBLIC_URL is unset or still the default: the
// JWT issuer and audiences need a fixed public base URL (409).
var ErrMcpPublicURLRequired = errors.New("mcp.public_url_required")

// McpSigningKeyDTO is one signing key as the admin list shows it. It carries no
// key material: the public half is in the JWKS, the private half never leaves
// the store.
type McpSigningKeyDTO struct {
	KID       string     `json:"kid"`
	CreatedAt time.Time  `json:"created_at"`
	RotatedAt *time.Time `json:"rotated_at,omitempty"`
	Active    bool       `json:"active"`
	// Published reports whether the key is in the JWKS now: the active key, and a
	// rotated one for 7 days after its rotation.
	Published bool `json:"published"`
}

// McpUserIdentityDTO is what a user's JWT claims carry besides the id.
type McpUserIdentityDTO struct {
	Email  string   `json:"email"`
	Name   string   `json:"name"`
	Groups []string `json:"groups"`
}

// SetMcpPublicURL sets the configured OP_AI_GATEWAY_PUBLIC_URL, called once
// before the service is used.
func (s *Service) SetMcpPublicURL(raw string) { s.mcpPublicURL = raw }

// mcpPublicBase is the fixed public base URL, or ErrMcpPublicURLRequired.
func (s *Service) mcpPublicBase() (string, error) {
	base, ok := mcpconf.PublicBaseURL(s.mcpPublicURL)
	if !ok {
		return "", ErrMcpPublicURLRequired
	}
	return base, nil
}

// activeMcpSigningKey is the newest key that has not been rotated.
func activeMcpSigningKey(keys []routing.McpSigningKey) (routing.McpSigningKey, bool) {
	var best routing.McpSigningKey
	found := false
	for _, k := range keys {
		if k.RotatedAt == nil && (!found || !k.CreatedAt.Before(best.CreatedAt)) {
			best, found = k, true
		}
	}
	return best, found
}

// newMcpSigningKeyRow generates a key and its sealed row.
func (s *Service) newMcpSigningKeyRow(now time.Time) (routing.McpSigningKey, error) {
	k, err := mcpjwt.GenerateKey()
	if err != nil {
		return routing.McpSigningKey{}, err
	}
	pemText, err := mcpjwt.MarshalPrivate(k)
	if err != nil {
		return routing.McpSigningKey{}, err
	}
	sealed, err := capture.SealSecret(s.cipher, s.settingsVolatile, pemText)
	if err != nil {
		return routing.McpSigningKey{}, err
	}
	jwk, err := mcpjwt.PublicJWK(k)
	if err != nil {
		return routing.McpSigningKey{}, err
	}
	return routing.McpSigningKey{KID: k.KID, PrivateKey: sealed, PublicJWK: jwk, CreatedAt: now.UTC()}, nil
}

// CurrentMcpSigningKey is the active signing key, created on first use.
func (s *Service) CurrentMcpSigningKey(ctx context.Context) (mcpjwt.Key, error) {
	s.mcpKeysMu.Lock()
	defer s.mcpKeysMu.Unlock()
	keys, err := s.routes.McpSigningKeys(ctx)
	if err != nil {
		return mcpjwt.Key{}, err
	}
	row, ok := activeMcpSigningKey(keys)
	if !ok {
		if row, err = s.newMcpSigningKeyRow(s.clock()); err != nil {
			return mcpjwt.Key{}, err
		}
		if err := s.routes.InsertMcpSigningKey(ctx, row); err != nil {
			return mcpjwt.Key{}, err
		}
	}
	pemText, err := capture.OpenSecret(s.cipher, row.PrivateKey)
	if err != nil {
		return mcpjwt.Key{}, fmt.Errorf("open mcp signing key %s: %w", row.KID, err)
	}
	return mcpjwt.ParsePrivate(row.KID, pemText)
}

// publishedMcpSigningKeys are the keys in the JWKS at now: the active one and
// those rotated less than the overlap ago, oldest first.
func publishedMcpSigningKeys(keys []routing.McpSigningKey, now time.Time) []routing.McpSigningKey {
	active, hasActive := activeMcpSigningKey(keys)
	out := make([]routing.McpSigningKey, 0, len(keys))
	for _, k := range keys {
		switch {
		case hasActive && k.KID == active.KID:
			out = append(out, k)
		case k.RotatedAt != nil && now.Sub(*k.RotatedAt) < mcpSigningKeyOverlap:
			out = append(out, k)
		}
	}
	return out
}

// McpJWKS is the JWKS document: the active key plus the keys rotated less than
// 7 days ago. It never creates a key; with none it is {"keys":[]}. The key
// order is fixed, so the document (and the spec hash of a container that
// carries it) changes only when the set does.
func (s *Service) McpJWKS(ctx context.Context) ([]byte, error) {
	keys, err := s.routes.McpSigningKeys(ctx)
	if err != nil {
		return nil, err
	}
	pubs := publishedMcpSigningKeys(keys, s.clock())
	ecKeys := make([]*ecdsa.PublicKey, 0, len(pubs))
	kids := make([]string, 0, len(pubs))
	for _, k := range pubs {
		kid, pub, err := mcpjwt.ParsePublicJWK(k.PublicJWK)
		if err != nil {
			return nil, fmt.Errorf("mcp signing key %s: %w", k.KID, err)
		}
		if kid != k.KID {
			return nil, fmt.Errorf("mcp signing key %s: jwk names %q", k.KID, kid)
		}
		ecKeys = append(ecKeys, pub)
		kids = append(kids, kid)
	}
	return mcpjwt.JWKS(ecKeys, kids)
}

// ListMcpSigningKeys lists the keys for the admin page, newest first.
func (s *Service) ListMcpSigningKeys(ctx context.Context, principal auth.Token) ([]McpSigningKeyDTO, error) {
	if err := s.requireMcpAdmin(ctx, principal); err != nil {
		return nil, err
	}
	keys, err := s.routes.McpSigningKeys(ctx)
	if err != nil {
		return nil, err
	}
	active, hasActive := activeMcpSigningKey(keys)
	published := map[string]bool{}
	for _, k := range publishedMcpSigningKeys(keys, s.clock()) {
		published[k.KID] = true
	}
	out := make([]McpSigningKeyDTO, 0, len(keys))
	for _, k := range keys {
		out = append(out, McpSigningKeyDTO{
			KID: k.KID, CreatedAt: k.CreatedAt, RotatedAt: k.RotatedAt,
			Active: hasActive && k.KID == active.KID, Published: published[k.KID],
		})
	}
	slices.Reverse(out)
	return out, nil
}

// RotateMcpSigningKey replaces the active key now (admin). The new key is
// stored before the old one is marked rotated, so a signing key exists at every
// moment.
func (s *Service) RotateMcpSigningKey(ctx context.Context, principal auth.Token) error {
	if err := s.requireMcpAdmin(ctx, principal); err != nil {
		return err
	}
	s.mcpKeysMu.Lock()
	err := s.rotateMcpSigningKeyLocked(ctx, s.clock())
	s.mcpKeysMu.Unlock()
	if err != nil {
		return err
	}
	return s.notifyJwtContainerDocuments(ctx)
}

func (s *Service) rotateMcpSigningKeyLocked(ctx context.Context, now time.Time) error {
	keys, err := s.routes.McpSigningKeys(ctx)
	if err != nil {
		return err
	}
	row, err := s.newMcpSigningKeyRow(now)
	if err != nil {
		return err
	}
	if err := s.routes.InsertMcpSigningKey(ctx, row); err != nil {
		return err
	}
	for _, k := range keys {
		if k.RotatedAt == nil {
			if err := s.routes.MarkMcpSigningKeyRotated(ctx, k.KID, now); err != nil {
				return err
			}
		}
	}
	return nil
}

// RotateMcpSigningKeyIfDue rotates the active key once it is 90 days old and
// deletes the keys whose overlap has ended. A document change is announced for
// the jwt containers when either happened (the JWKS they carry changed).
func (s *Service) RotateMcpSigningKeyIfDue(ctx context.Context, now time.Time) error {
	s.mcpKeysMu.Lock()
	changed, err := s.rotateIfDueLocked(ctx, now)
	s.mcpKeysMu.Unlock()
	if err != nil {
		return err
	}
	if changed {
		return s.notifyJwtContainerDocuments(ctx)
	}
	return nil
}

func (s *Service) rotateIfDueLocked(ctx context.Context, now time.Time) (bool, error) {
	keys, err := s.routes.McpSigningKeys(ctx)
	if err != nil {
		return false, err
	}
	changed := false
	if active, ok := activeMcpSigningKey(keys); ok && now.Sub(active.CreatedAt) >= mcpSigningKeyLifetime {
		if err := s.rotateMcpSigningKeyLocked(ctx, now); err != nil {
			return false, err
		}
		changed = true
	}
	n, err := s.routes.DeleteMcpSigningKeysRotatedBefore(ctx, now.Add(-mcpSigningKeyOverlap))
	if err != nil {
		return changed, err
	}
	return changed || n > 0, nil
}

// notifyJwtContainerDocuments announces a workload document change for every
// server that hosts a jwt container server, so the agent re-reads the
// environment that carries the JWKS.
func (s *Service) notifyJwtContainerDocuments(ctx context.Context) error {
	servers, err := s.routes.McpServers(ctx)
	if err != nil {
		return err
	}
	notified := map[string]bool{}
	for _, srv := range servers {
		if srv.Kind != mcpconf.KindContainer || srv.ContainerID == "" {
			continue
		}
		cs, err := containerSettingsOf(srv)
		if err != nil || cs.Identity != mcpconf.IdentityJWT {
			continue
		}
		c, err := s.routes.WorkloadContainer(ctx, srv.ContainerID)
		if err != nil {
			return err
		}
		if !notified[c.ServerID] {
			notified[c.ServerID] = true
			s.workloadDocumentChanged(c.ServerID)
		}
	}
	return nil
}

// mcpJWTEnv is the environment injected into a jwt container: the issuer, the
// server's audience, the JWKS URL and the JWKS itself (for containers that
// cannot reach the gateway). It creates the first signing key when none exists.
func (s *Service) mcpJWTEnv(ctx context.Context, srv routing.McpServer) (map[string]string, error) {
	base, err := s.mcpPublicBase()
	if err != nil {
		return nil, err
	}
	if _, err := s.CurrentMcpSigningKey(ctx); err != nil {
		return nil, err
	}
	doc, err := s.McpJWKS(ctx)
	if err != nil {
		return nil, err
	}
	return map[string]string{
		"OP_GATEWAY_ISSUER":   base,
		"OP_GATEWAY_AUDIENCE": base + "/mcp/" + srv.Slug,
		"OP_GATEWAY_JWKS_URL": base + "/.well-known/jwks.json",
		"OP_GATEWAY_JWKS":     string(doc),
	}, nil
}

// McpUserIdentity is the email, name and group names a user's JWT carries.
func (s *Service) McpUserIdentity(ctx context.Context, userID string) (McpUserIdentityDTO, error) {
	if s.users == nil || userID == "" {
		return McpUserIdentityDTO{}, ErrPrincipalForbidden
	}
	u, err := s.users.UserByID(ctx, userID)
	if err != nil {
		return McpUserIdentityDTO{}, err
	}
	groups, err := s.userGroupNames(ctx, userID)
	if err != nil {
		return McpUserIdentityDTO{}, err
	}
	return McpUserIdentityDTO{Email: u.Email, Name: u.DisplayName, Groups: groups}, nil
}
