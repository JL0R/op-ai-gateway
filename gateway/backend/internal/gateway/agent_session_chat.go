// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package gateway

import (
	"context"
	"errors"
	"fmt"
	"op-ai-gateway/internal/areas"
	"op-ai-gateway/internal/auth"
	"op-ai-gateway/internal/mcpgw"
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

// keepAgentToolFile is mcpgw.Options.KeepFile: it keeps one binary block of an
// agent session's tool result in the session's chat (portal KeepToolFile, under
// the token's user's write access to the chat) and returns the reference line
// the agent gets instead of the bytes, the line a later tool call can name the
// file by: portal.FileRefLine, or for an image (which the agent still gets
// inline) portal.ImageRefLine, the line a chat run gives a stored tool image.
// The media type is normalised as a chat run's file part's
// (mcpgw.FileMediaType) and the name is mcpgw.FileName's. Over the per-blob cap
// an audio clip or a binary resource becomes the too-large note; an image,
// which the agent still sees inline, gets no line. A user who may only read the
// chat (a reader of a shared project chat) is refused as mcpgw.ErrKeepRefused,
// which the core logs at debug level only.
func (s *Server) keepAgentToolFile(ctx context.Context, p mcpgw.Principal, chatID string, c mcpgw.Content) (mcpgw.Content, error) {
	if s.Portal == nil {
		return mcpgw.Content{}, errors.New("no portal to keep the file in")
	}
	mt := mcpgw.FileMediaType(c.MimeType)
	name := mcpgw.FileName(c)
	id, err := s.Portal.KeepToolFile(ctx, p.Token, chatID, name, mt, c.Data)
	switch {
	case errors.Is(err, portal.ErrChatBlobTooLarge) && c.Type == "image":
		return mcpgw.Content{}, nil
	case errors.Is(err, portal.ErrChatBlobTooLarge):
		return mcpgw.Content{Type: "text", Text: portal.ToolFileTooLargeNote}, nil
	case errors.Is(err, portal.ErrPrincipalForbidden):
		return mcpgw.Content{}, fmt.Errorf("%w: %w", mcpgw.ErrKeepRefused, err)
	case err != nil:
		return mcpgw.Content{}, err
	case c.Type == "image":
		return mcpgw.Content{Type: "text", Text: portal.ImageRefLine(id)}, nil
	}
	return mcpgw.Content{Type: "text", Text: portal.FileRefLine(id, name, mt, int64(len(c.Data)))}, nil
}
