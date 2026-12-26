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
	fail := func(err error) (auth.Token, RunContext, error) {
		return auth.Token{}, RunContext{}, runTokenRefusal(err)
	}
	refused := func() (auth.Token, RunContext, error) { return fail(auth.ErrBearerRefused) }
	if !wellFormedRunToken(raw) {
		return refused()
	}
	now := s.clock()
	rt, err := s.routes.AgentRunTokenByHash(ctx, auth.HashSecret(raw))
	if err != nil {
		return fail(err)
	}
	if rt.Revoked || !rt.ExpiresAt.After(now) {
		return refused()
	}
	sess, err := s.routes.AgentSessionByID(ctx, rt.SessionID)
	if err != nil {
		return fail(err)
	}
	if sess.State == routing.AgentStateEnded || sess.State == routing.AgentStateFailed || sess.ParentTokenID != rt.ParentTokenID {
		return refused()
	}
	record, err := s.tokens.TokenByID(ctx, sess.ParentTokenID)
	if err != nil {
		return fail(err)
	}
	parent, ok := s.liveParentToken(ctx, record, sess.UserID)
	if !ok || !s.AgentsEnabled(ctx) || !s.TokenCoversTemplate(ctx, parent, sess.TemplateID) {
		return refused()
	}
	tpl, err := s.routes.AgentTemplateByID(ctx, sess.TemplateID)
	if err != nil {
		return fail(err)
	}
	container, err := s.routes.WorkloadContainer(ctx, tpl.ContainerID)
	if err != nil {
		return fail(err)
	}
	parent.AgentSessionID = sess.ID
	// A run of a session started from the portal is portal chat traffic and is
	// never captured (auth.Token.PortalChat). Neither is a run of an ACP or
	// task session whose instance carries working copies of the user's or a
	// project's file areas: its model reads those files, and a capture would
	// copy them into a store an admin reads.
	parent.PortalChat = sess.Origin == routing.AgentOriginPortal || s.agentSessionCarriesAreas(sess, container.ServerID)
	return parent, RunContext{
		SessionID: sess.ID, TemplateID: tpl.ID, ServerID: container.ServerID, BindAddress: tpl.BindRunTokenAddress,
	}, nil
}

// agentSessionCarriesAreas reports whether the instance of sess may carry
// working copies of the user's or a project's file areas (AgentSessionAreas):
// the session is bound to a chat, this gateway keeps file areas, and the
// workload server syncs them (feature area_sync). It errs on the side of
// "carries": the files module may be switched off after the instance opened
// its copies.
func (s *Service) agentSessionCarriesAreas(sess routing.AgentSession, workloadServerID string) bool {
	return sess.ChatID != "" && s.fileAreas != nil && s.agentFeatures != nil && s.agentFeatures.Has(workloadServerID, AgentFeatureAreaSync)
}

// runTokenRefusal is the error ResolveRunToken returns for a failed read: one that found
// nothing is a definite refusal (auth.ErrBearerRefused), any other stays the read's error.
func runTokenRefusal(err error) error {
	if errors.Is(err, storeerr.ErrNotFound) {
		return auth.ErrBearerRefused
	}
	return err
}
