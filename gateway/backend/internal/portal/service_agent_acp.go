// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package portal

import (
	"context"
	"encoding/json"
	"errors"
	"op-ai-gateway/internal/auth"
	"op-ai-gateway/internal/routing"
	"op-ai-gateway/internal/storeerr"
)

// AuthorizeACPTemplate checks a bearer token's access to the template behind slug for the
// external ACP endpoint (spec §7). It reads everything live, so the endpoint's periodic
// re-check calls it again. In order: the module (ErrAgentsModuleDisabled), the slug
// (ErrAgentNotFound when it is unknown or the token's user cannot use the template), then
// the token's own agent_access (ErrAgentAccessNone, which also covers a service token).
// Any other error is a read that failed.
func (s *Service) AuthorizeACPTemplate(ctx context.Context, token auth.Token, slug string) (routing.AgentTemplate, error) {
	if err := s.RequireAgentsModule(ctx); err != nil {
		return routing.AgentTemplate{}, err
	}
	if token.IsService() || token.UserID == "" || token.ID == "" {
		return routing.AgentTemplate{}, ErrAgentAccessNone
	}
	tpl, err := s.routes.AgentTemplateBySlug(ctx, slug)
	if errors.Is(err, storeerr.ErrNotFound) {
		return routing.AgentTemplate{}, ErrAgentNotFound
	}
	if err != nil {
		return routing.AgentTemplate{}, err
	}
	// The user's own reach first (a 404 for a template it cannot see), then the token's.
	user := token
	user.ID = ""
	if _, ok, err := s.usableTemplate(ctx, user, tpl.ID); err != nil {
		return routing.AgentTemplate{}, err
	} else if !ok {
		return routing.AgentTemplate{}, ErrAgentNotFound
	}
	if _, ok, err := s.usableTemplate(ctx, token, tpl.ID); err != nil {
		return routing.AgentTemplate{}, err
	} else if !ok {
		return routing.AgentTemplate{}, ErrAgentAccessNone
	}
	return tpl, nil
}

// AgentChatMessages returns the messages of an agent session's chat document (verbatim, as
// the hub wrote them) for the external ACP load replay. The caller has checked that the
// session is its own; the session's user must still be able to read the chat
// (chatAccess: a creator removed from a project replays nothing).
func (s *Service) AgentChatMessages(ctx context.Context, sess routing.AgentSession) ([]json.RawMessage, error) {
	if sess.ChatID == "" {
		return nil, nil
	}
	row, err := s.chats.ChatByID(ctx, sess.ChatID)
	if errors.Is(err, storeerr.ErrNotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if read, _, err := s.chatAccess(ctx, sess.UserID, chatMetaOf(row)); err != nil {
		return nil, err
	} else if !read {
		return nil, nil
	}
	doc, err := s.agentChatDoc(row)
	if err != nil {
		return nil, err
	}
	return doc.Messages, nil
}
