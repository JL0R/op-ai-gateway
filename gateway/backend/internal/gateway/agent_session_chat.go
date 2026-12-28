// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package gateway

import (
	"context"
	"errors"
	"op-ai-gateway/internal/areas"
	"op-ai-gateway/internal/auth"
	"op-ai-gateway/internal/portal"
)

// agentSessionChat is the portal chat an agent session's run token acts in: ""
// for a token that belongs to no agent session. The mapping never widens
// access: a session that is gone, one of another user, or one whose chat the
// token's user may not read is areas.ErrNotFound, so the caller treats the
// call as one outside any chat.
func (s *Server) agentSessionChat(ctx context.Context, tok auth.Token) (string, error) {
	if tok.AgentSessionID == "" {
		return "", nil
	}
	if s.Routes == nil {
		return "", areas.ErrNotFound
	}
	sess, err := s.Routes.AgentSessionByID(ctx, tok.AgentSessionID)
	if isStoreNotFound(err) || (err == nil && sess.UserID != tok.UserID) {
		return "", areas.ErrNotFound
	}
	if err != nil {
		return "", err
	}
	if sess.ChatID == "" {
		return "", nil
	}
	if s.Portal == nil {
		return "", areas.ErrNotFound
	}
	if _, err := s.Portal.ChatAccess(ctx, tok, sess.ChatID); err != nil {
		if errors.Is(err, portal.ErrChatNotFound) || isStoreNotFound(err) {
			return "", areas.ErrNotFound
		}
		return "", err
	}
	return sess.ChatID, nil
}
