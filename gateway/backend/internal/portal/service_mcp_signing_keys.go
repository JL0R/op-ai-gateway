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

// The signing key schedule (MCP Gateway §14.4): the active key is replaced after 90
// days, and the replaced key stays in the JWKS for 7 days so tokens signed just
// before the rotation (and containers that have not re-read the JWKS) stay valid.
// A manual rotation (RotateMcpSigningKey) has no overlap: it revokes.
const (
	mcpSigningKeyLifetime = 90 * 24 * time.Hour
	mcpSigningKeyOverlap  = 7 * 24 * time.Hour
	// mcpSigningKeyPrePublish is how long a scheduled rotation publishes the next
	// key before it signs: containers that only read OP_GATEWAY_JWKS get it
	// (recreated by the document push) before the first token carries its kid.
	// The old key leaves the JWKS mcpSigningKeyOverlap after the switch.
	mcpSigningKeyPrePublish = 24 * time.Hour
	// mcpJWKSTTL bounds how stale the cached public JWKS document can be.
	mcpJWKSTTL = 5 * time.Second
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
	// ActivateAt is when the key starts signing; Active reports that it signs now.
	// A key published ahead of ActivateAt is pending (not Active, Published).
	ActivateAt time.Time `json:"activate_at"`
	Active     bool      `json:"active"`
	// Published reports whether the key is in the JWKS now: a key not yet replaced, and a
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

// signingMcpKey is the key that signs at now: among the keys already active
// and not yet replaced, the newest by activation.
func signingMcpKey(keys []routing.McpSigningKey, now time.Time) (routing.McpSigningKey, bool) {
	var best routing.McpSigningKey
	found := false
	for _, k := range keys {
		if k.ActivateAt.After(now) || (k.RotatedAt != nil && !k.RotatedAt.After(now)) {
			continue
		}
		if !found || k.ActivateAt.After(best.ActivateAt) || (k.ActivateAt.Equal(best.ActivateAt) && k.KID > best.KID) {
			best, found = k, true
		}
	}
	return best, found
}

// newestUnreplacedMcpKey is the newest key (by activation) no rotation has
// replaced, pending ones included: the one whose age decides the next rotation.
func newestUnreplacedMcpKey(keys []routing.McpSigningKey) (routing.McpSigningKey, bool) {
	var best routing.McpSigningKey
	found := false
	for _, k := range keys {
		if k.RotatedAt == nil && (!found || k.ActivateAt.After(best.ActivateAt)) {
			best, found = k, true
		}
	}
	return best, found
}

// newMcpSigningKeyRow generates a key and its sealed row, signing from activate.
func (s *Service) newMcpSigningKeyRow(now, activate time.Time) (routing.McpSigningKey, error) {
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
	return routing.McpSigningKey{KID: k.KID, PrivateKey: sealed, PublicJWK: jwk, CreatedAt: now.UTC(), ActivateAt: activate.UTC()}, nil
}

// CurrentMcpSigningKey is the key that signs now, created on first use.
func (s *Service) CurrentMcpSigningKey(ctx context.Context) (mcpjwt.Key, error) {
	s.mcpKeysMu.Lock()
	defer s.mcpKeysMu.Unlock()
	now := s.clock()
	keys, err := s.routes.McpSigningKeys(ctx)
	if err != nil {
		return mcpjwt.Key{}, err
	}
	row, ok := signingMcpKey(keys, now)
	if !ok {
		if row, err = s.newMcpSigningKeyRow(now, now); err != nil {
			return mcpjwt.Key{}, err
		}
		if err := s.routes.InsertMcpSigningKey(ctx, row); err != nil {
			return mcpjwt.Key{}, err
		}
		s.mcpJWKS.Invalidate()
	}
	pemText, err := capture.OpenSecret(s.cipher, row.PrivateKey)
	if err != nil {
		return mcpjwt.Key{}, fmt.Errorf("open mcp signing key %s: %w", row.KID, err)
	}
	return mcpjwt.ParsePrivate(row.KID, pemText)
}

// publishedMcpSigningKeys are the keys in the JWKS at now: every key not yet
// replaced (the signing one and a pending successor) and those replaced less
// than the overlap ago, oldest first.
func publishedMcpSigningKeys(keys []routing.McpSigningKey, now time.Time) []routing.McpSigningKey {
	out := make([]routing.McpSigningKey, 0, len(keys))
	for _, k := range keys {
		if k.RotatedAt == nil || now.Sub(*k.RotatedAt) < mcpSigningKeyOverlap {
			out = append(out, k)
		}
	}
	return out
}

type mcpJWKSResult struct {
	doc []byte
	err error
}

// McpJWKS is the JWKS document: the keys not yet replaced plus those replaced
// less than 7 days ago. It never creates a key; with none it is {"keys":[]}.
// The key order is fixed, so the document (and the spec hash of a container
// that carries it) changes only when the set does. The answer is cached for a
// few seconds and dropped on every key change.
func (s *Service) McpJWKS(ctx context.Context) ([]byte, error) {
	res := s.mcpJWKS.GetTTL(ctx, func(ctx context.Context) (mcpJWKSResult, time.Duration) {
		doc, err := s.buildMcpJWKS(ctx)
		if err != nil {
			return mcpJWKSResult{err: err}, 0
		}
		return mcpJWKSResult{doc: doc}, mcpJWKSTTL
	})
	return res.doc, res.err
}

func (s *Service) buildMcpJWKS(ctx context.Context) ([]byte, error) {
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
	now := s.clock()
	signing, hasSigning := signingMcpKey(keys, now)
	published := map[string]bool{}
	for _, k := range publishedMcpSigningKeys(keys, now) {
		published[k.KID] = true
	}
	out := make([]McpSigningKeyDTO, 0, len(keys))
	for _, k := range keys {
		out = append(out, McpSigningKeyDTO{
			KID: k.KID, CreatedAt: k.CreatedAt, RotatedAt: k.RotatedAt, ActivateAt: k.ActivateAt,
			Active: hasSigning && k.KID == signing.KID, Published: published[k.KID],
		})
	}
	slices.Reverse(out)
	return out, nil
}

// RotateMcpSigningKey replaces the signing key now and revokes every replaced
// key (admin, the emergency path for a key that may be compromised): the new
// key signs at once, and every key it replaces (the signing one, a pending
// successor, a key still in its overlap) is deleted, so it leaves the JWKS at
// once, its tokens stop verifying and its sealed private half is gone. A
// container that only holds OP_GATEWAY_JWKS rejects the new tokens (and still
// accepts the old key's) until the announced document recreates it. Scheduled
// rotations pre-publish and keep the overlap instead (RotateMcpSigningKeyIfDue).
// The new key is stored before the old ones are marked and deleted, so a
// signing key exists at every moment. The document change is announced
// whenever a key was stored, whatever fails afterwards.
func (s *Service) RotateMcpSigningKey(ctx context.Context, principal auth.Token) error {
	if err := s.requireMcpAdmin(ctx, principal); err != nil {
		return err
	}
	s.mcpKeysMu.Lock()
	now := s.clock()
	stored, err := s.rotateMcpSigningKeyLocked(ctx, now, now)
	if err == nil {
		// Every replaced key: a scheduled switch lies at most
		// mcpSigningKeyPrePublish ahead, and the new key is unreplaced.
		_, err = s.routes.DeleteMcpSigningKeysRotatedBefore(ctx, now.Add(mcpSigningKeyPrePublish+time.Second))
	}
	s.mcpKeysMu.Unlock()
	if stored {
		s.mcpJWKS.Invalidate()
		err = errors.Join(err, s.notifyJwtContainerDocuments(ctx))
	}
	return err
}

// rotateMcpSigningKeyLocked stores a successor that signs from activate and
// marks every key not yet replaced as replaced at activate. stored reports
// that the new key is in the store.
func (s *Service) rotateMcpSigningKeyLocked(ctx context.Context, now, activate time.Time) (stored bool, err error) {
	keys, err := s.routes.McpSigningKeys(ctx)
	if err != nil {
		return false, err
	}
	row, err := s.newMcpSigningKeyRow(now, activate)
	if err != nil {
		return false, err
	}
	if err := s.routes.InsertMcpSigningKey(ctx, row); err != nil {
		return false, err
	}
	for _, k := range keys {
		if k.RotatedAt == nil {
			if err := s.routes.MarkMcpSigningKeyRotated(ctx, k.KID, activate); err != nil {
				return true, err
			}
		}
	}
	return true, nil
}

// RotateMcpSigningKeyIfDue is the scheduled rotation: once the newest key has
// signed for 90 days its successor is stored and published at once (the JWKS
// and the OP_GATEWAY_JWKS environment change now, and the document push
// recreates the containers), while the old key keeps signing for 24 hours. The
// JWKS does not change at the switch, so there is no second recreation. The old
// key leaves the JWKS 7 days after the switch. Keys past that are deleted. The
// document change is announced whenever the key set changed, even when a later
// step failed (the error is still returned, and the next daily check retries
// the delete).
func (s *Service) RotateMcpSigningKeyIfDue(ctx context.Context, now time.Time) error {
	s.mcpKeysMu.Lock()
	changed, err := s.rotateIfDueLocked(ctx, now)
	s.mcpKeysMu.Unlock()
	if changed {
		s.mcpJWKS.Invalidate()
		err = errors.Join(err, s.notifyJwtContainerDocuments(ctx))
	}
	return err
}

func (s *Service) rotateIfDueLocked(ctx context.Context, now time.Time) (bool, error) {
	keys, err := s.routes.McpSigningKeys(ctx)
	if err != nil {
		return false, err
	}
	changed := false
	var firstErr error
	if newest, ok := newestUnreplacedMcpKey(keys); ok {
		firstErr = s.repairUnmarkedMcpKeys(ctx, keys, newest)
		if now.Sub(newest.ActivateAt) >= mcpSigningKeyLifetime {
			stored, err := s.rotateMcpSigningKeyLocked(ctx, now, now.Add(mcpSigningKeyPrePublish))
			changed = stored
			if err != nil {
				firstErr = err
			}
		}
	}
	n, err := s.routes.DeleteMcpSigningKeysRotatedBefore(ctx, now.Add(-mcpSigningKeyOverlap))
	if err != nil && firstErr == nil {
		firstErr = err
	}
	return changed || n > 0, firstErr
}

// repairUnmarkedMcpKeys repairs a rotation whose mark failed after its
// successor was stored: every key other than newest not yet replaced is
// replaced at newest's switch, so it leaves the JWKS and the store on the
// normal schedule. It returns the first error and still tries every key.
func (s *Service) repairUnmarkedMcpKeys(ctx context.Context, keys []routing.McpSigningKey, newest routing.McpSigningKey) error {
	var firstErr error
	for _, k := range keys {
		if k.RotatedAt != nil || k.KID == newest.KID {
			continue
		}
		if err := s.routes.MarkMcpSigningKeyRotated(ctx, k.KID, newest.ActivateAt); err != nil && firstErr == nil {
			firstErr = err
		}
	}
	return firstErr
}

// notifyJwtContainerDocuments announces a workload document change for every
// server that hosts a jwt container server, so the agent re-reads the
// environment that carries the JWKS. A server that cannot be resolved does not
// stop the others; the errors are joined.
func (s *Service) notifyJwtContainerDocuments(ctx context.Context) error {
	servers, err := s.routes.McpServers(ctx)
	if err != nil {
		return err
	}
	notified := map[string]bool{}
	var errs []error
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
			errs = append(errs, err)
			continue
		}
		if !notified[c.ServerID] {
			notified[c.ServerID] = true
			s.workloadDocumentChanged(c.ServerID)
		}
	}
	return errors.Join(errs...)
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
