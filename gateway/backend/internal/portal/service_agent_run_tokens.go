// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package portal

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"errors"
	"fmt"
	"op-ai-gateway/internal/auth"
	"op-ai-gateway/internal/capture"
	"op-ai-gateway/internal/routing"
	"op-ai-gateway/internal/store"
	"op-ai-gateway/internal/storeerr"
	"strings"
	"time"
)

// RunTokenPrefix starts every per-session run token: "opagt_" followed by 43
// base64url characters (32 random bytes).
const RunTokenPrefix = "opagt_"

// runTokenLen is the exact length of a run token.
const runTokenLen = len(RunTokenPrefix) + 43

// ErrAgentKeyRequired is MintRunToken's refusal on a disk-backed store without
// the capture encryption key: the sealed copy of the token cannot be kept.
var ErrAgentKeyRequired = errors.New("agents.key_required")

// RunContext is what a resolved run token adds to its parent token: the
// session it belongs to, the template, the workload server the session runs
// on, and whether the template binds the token to that server's agent
// addresses (spec 5.2).
type RunContext struct {
	SessionID   string
	TemplateID  string
	ServerID    string
	BindAddress bool
}

// MintRunToken creates the session's run token, valid for ttl, and stores its
// SHA-256 hash and a sealed copy (the hub presents it again to a restarted
// agent process). A session has exactly one token; minting again replaces it.
// The plain value is returned once and is otherwise only recoverable through
// RunTokenPlain.
func (s *Service) MintRunToken(ctx context.Context, sess routing.AgentSession, ttl time.Duration) (string, error) {
	if sess.ID == "" || sess.ParentTokenID == "" || ttl <= 0 {
		return "", ErrAgentNotFound
	}
	var raw [32]byte
	if _, err := rand.Read(raw[:]); err != nil {
		return "", fmt.Errorf("generate run token: %w", err)
	}
	plain := RunTokenPrefix + base64.RawURLEncoding.EncodeToString(raw[:])
	sealed, err := capture.SealSecret(s.cipher, s.settingsVolatile, plain)
	if errors.Is(err, capture.ErrKeyRequired) {
		return "", ErrAgentKeyRequired
	}
	if err != nil {
		return "", err
	}
	now := s.clock().UTC()
	if err := s.routes.PutAgentRunToken(ctx, routing.AgentRunToken{
		TokenHash:     auth.HashSecret(plain),
		SessionID:     sess.ID,
		ParentTokenID: sess.ParentTokenID,
		TokenSealed:   sealed,
		CreatedAt:     now,
		ExpiresAt:     now.Add(ttl),
	}); err != nil {
		if errors.Is(err, storeerr.ErrNotFound) {
			return "", ErrAgentNotFound
		}
		return "", err
	}
	return plain, nil
}

// RunTokenPlain opens the session's sealed token, for presenting it again to a
// restarted agent process.
func (s *Service) RunTokenPlain(ctx context.Context, sessionID string) (string, error) {
	rt, err := s.routes.AgentRunTokenBySession(ctx, sessionID)
	if errors.Is(err, storeerr.ErrNotFound) {
		return "", ErrAgentNotFound
	}
	if err != nil {
		return "", err
	}
	plain, err := capture.OpenSecret(s.cipher, rt.TokenSealed)
	if err != nil {
		if errors.Is(err, capture.ErrKeyRequired) {
			return "", ErrAgentKeyRequired
		}
		return "", err
	}
	return plain, nil
}

// RevokeRunToken revokes the session's token. A session without one is not an
// error: there is nothing to revoke.
func (s *Service) RevokeRunToken(ctx context.Context, sessionID string) error {
	err := s.routes.RevokeAgentRunToken(ctx, sessionID)
	if errors.Is(err, storeerr.ErrNotFound) {
		return nil
	}
	return err
}

// wellFormedRunToken is a cheap shape check so junk bearers cost no read.
func wellFormedRunToken(raw string) bool {
	if len(raw) != runTokenLen || !strings.HasPrefix(raw, RunTokenPrefix) {
		return false
	}
	for _, c := range raw[len(RunTokenPrefix):] {
		if !(c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || c == '-' || c == '_') {
			return false
		}
	}
	return true
}

// ResolveRunToken resolves a run token (the bare secret, opagt_...) to its
// parent token and the session context. Everything is read live and nothing is
// cached, so a disabled parent, an ended session or a switched-off module
// refuses on the very next request. Every definite refusal is
// auth.ErrBearerRefused (the caller answers it as an unknown bearer); any other
// error is a read that failed.
//
// The principal is the parent: its token id, user, scopes and limits apply, so
// the run token adds no limiter of its own. The returned token carries the
// session id (auth.Token.AgentSessionID) for usage attribution.
func (s *Service) ResolveRunToken(ctx context.Context, raw string) (auth.Token, RunContext, error) {
	refused := func() (auth.Token, RunContext, error) {
		return auth.Token{}, RunContext{}, auth.ErrBearerRefused
	}
	if !wellFormedRunToken(raw) {
		return refused()
	}
	now := s.clock()
	rt, err := s.routes.AgentRunTokenByHash(ctx, auth.HashSecret(raw))
	if errors.Is(err, storeerr.ErrNotFound) {
		return refused()
	}
	if err != nil {
		return auth.Token{}, RunContext{}, err
	}
	if rt.Revoked || !rt.ExpiresAt.After(now) {
		return refused()
	}
	sess, err := s.routes.AgentSessionByID(ctx, rt.SessionID)
	if errors.Is(err, storeerr.ErrNotFound) {
		return refused()
	}
	if err != nil {
		return auth.Token{}, RunContext{}, err
	}
	if sess.State == routing.AgentStateEnded || sess.State == routing.AgentStateFailed || sess.ParentTokenID != rt.ParentTokenID {
		return refused()
	}
	record, err := s.tokens.TokenByID(ctx, sess.ParentTokenID)
	if errors.Is(err, storeerr.ErrNotFound) {
		return refused()
	}
	if err != nil {
		return auth.Token{}, RunContext{}, err
	}
	if record.UserID == "" || record.UserID != sess.UserID || record.Kind == store.TokenKindService ||
		record.Status != store.TokenStatusActive || (record.ExpiresAt != nil && !record.ExpiresAt.After(now)) {
		return refused()
	}
	parent := s.authTokenFromRecord(ctx, record)
	if !hasGatewayUse(parent) || !s.AgentsEnabled(ctx) || !s.TokenCoversTemplate(ctx, parent, sess.TemplateID) {
		return refused()
	}
	tpl, err := s.routes.AgentTemplateByID(ctx, sess.TemplateID)
	if errors.Is(err, storeerr.ErrNotFound) {
		return refused()
	}
	if err != nil {
		return auth.Token{}, RunContext{}, err
	}
	container, err := s.routes.WorkloadContainer(ctx, tpl.ContainerID)
	if errors.Is(err, storeerr.ErrNotFound) {
		return refused()
	}
	if err != nil {
		return auth.Token{}, RunContext{}, err
	}
	parent.AgentSessionID = sess.ID
	return parent, RunContext{
		SessionID: sess.ID, TemplateID: tpl.ID, ServerID: container.ServerID, BindAddress: tpl.BindRunTokenAddress,
	}, nil
}
