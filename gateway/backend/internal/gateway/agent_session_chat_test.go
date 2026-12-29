// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package gateway

import (
	"context"
	"errors"
	"net/http"
	"op-ai-gateway/internal/areas"
	"op-ai-gateway/internal/auth"
	"op-ai-gateway/internal/portal"
	"op-ai-gateway/internal/routing"
	"slices"
	"strings"
	"testing"
)

// A run-token /mcp call is a call inside its session's chat.
func TestAgentSessionCallCarriesItsChat(t *testing.T) {
	x := newApprovalEnv(t, nil, nil)
	chatID := x.session(t, x.sessID).ChatID
	if chatID == "" {
		t.Fatal("the session has no chat")
	}
	r := waitCall(t, x.call(context.Background(), x.runToken, "auto_x"))
	if r.status != http.StatusOK || !strings.Contains(r.body, "auto/x") {
		t.Fatalf("call = %d %s", r.status, r.body)
	}
	if got := x.tool.chats.all(); !slices.Equal(got, []string{chatID}) {
		t.Fatalf("the tool ran in chats %v, want [%s]", got, chatID)
	}
}

// chatAccessPortal answers ChatAccess from a fixed set of readable chats.
type chatAccessPortal struct {
	portal.API
	readable map[string]bool
	err      error
}

func (p chatAccessPortal) ChatAccess(_ context.Context, _ auth.Token, id string) (portal.ChatAccessDTO, error) {
	if p.err != nil {
		return portal.ChatAccessDTO{}, p.err
	}
	if !p.readable[id] {
		return portal.ChatAccessDTO{}, portal.ErrChatNotFound
	}
	return portal.ChatAccessDTO{Read: true}, nil
}

func TestAgentSessionOfAnotherUserGetsNoChat(t *testing.T) {
	routes := sessionRoutes{sessions: map[string]routing.AgentSession{
		"ags_a":      {ID: "ags_a", ChatID: "chat_a", UserID: "usr_a"},
		"ags_b":      {ID: "ags_b", ChatID: "chat_b", UserID: "usr_b"},
		"ags_locked": {ID: "ags_locked", ChatID: "chat_locked", UserID: "usr_a"},
	}}
	s := &Server{Routes: routes, Portal: chatAccessPortal{readable: map[string]bool{"chat_a": true, "chat_b": true}}}
	ctx := context.Background()
	tok := func(session string) auth.Token {
		return auth.Token{ID: "tok_run", UserID: "usr_a", AgentSessionID: session}
	}

	if got, err := s.agentSessionChat(ctx, tok("ags_a")); err != nil || got != "chat_a" {
		t.Fatalf("own session = %q, %v; want chat_a", got, err)
	}
	if got, err := s.agentSessionChat(ctx, tok("")); err != nil || got != "" {
		t.Fatalf("no session = %q, %v; want empty", got, err)
	}
	// Another user's session, an unknown one, and one whose chat the user may
	// not read all refuse and carry no chat.
	for _, id := range []string{"ags_b", "ags_gone", "ags_locked"} {
		if got, err := s.agentSessionChat(ctx, tok(id)); !errors.Is(err, areas.ErrNotFound) || got != "" {
			t.Fatalf("session %s = %q, %v; want ErrNotFound", id, got, err)
		}
	}
	// A failing access check is an error, not a widened grant.
	s.Portal = chatAccessPortal{err: errors.New("db down")}
	if got, err := s.agentSessionChat(ctx, tok("ags_a")); err == nil || got != "" {
		t.Fatalf("access failure = %q, %v; want an error", got, err)
	}
}
