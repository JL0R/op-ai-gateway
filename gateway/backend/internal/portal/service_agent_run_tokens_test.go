// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package portal

import (
	"errors"
	"op-ai-gateway/internal/auth"
	"op-ai-gateway/internal/capture"
	"op-ai-gateway/internal/routing"
	"op-ai-gateway/internal/store"
	"strings"
	"testing"
	"time"
)

// runTokenFixture is an owner token with agent access to template alpha and a
// session started with it.
type runTokenFixture struct {
	*agentTokenFixture
	parent TokenDTO
	sess   routing.AgentSession
}

func newRunTokenFixture(t *testing.T) *runTokenFixture {
	t.Helper()
	x := &runTokenFixture{agentTokenFixture: newAgentTokenFixture(t)}
	x.parent = x.newToken(t, CreateTokenRequest{Name: "parent", AgentAccess: sp("all")})
	x.sess = routing.AgentSession{
		ID: "ags_" + strings.Repeat("a", 32), ChatID: "chat_1", UserID: "usr_pdirect", TemplateID: x.tplA.ID,
		ParentTokenID: x.parent.ID, Origin: routing.AgentOriginPortal, State: routing.AgentStateReady,
		CreatedAt: time.Now().UTC(), LastActivityAt: time.Now().UTC(),
	}
	if _, err := x.s.routes.CreateAgentSession(x.ctx, x.sess); err != nil {
		t.Fatal(err)
	}
	return x
}

func (x *runTokenFixture) mint(t *testing.T) string {
	t.Helper()
	tok, err := x.s.MintRunToken(x.ctx, x.sess, time.Hour)
	if err != nil {
		t.Fatalf("MintRunToken: %v", err)
	}
	return tok
}

func (x *runTokenFixture) wantRefused(t *testing.T, tok, why string) {
	t.Helper()
	if _, _, err := x.s.ResolveRunToken(x.ctx, tok); !errors.Is(err, auth.ErrBearerRefused) {
		t.Fatalf("%s: ResolveRunToken = %v, want auth.ErrBearerRefused", why, err)
	}
}

func TestRunTokenFormat(t *testing.T) {
	x := newRunTokenFixture(t)
	tok := x.mint(t)
	if !strings.HasPrefix(tok, RunTokenPrefix) || len(tok) != len("opagt_")+43 {
		t.Fatalf("token %q has the wrong shape", tok)
	}
	if other := x.mint(t); other == tok {
		t.Fatal("two mints returned the same token")
	}
}

func TestRunTokenResolvesToParent(t *testing.T) {
	x := newRunTokenFixture(t)
	tok := x.mint(t)
	got, rc, err := x.s.ResolveRunToken(x.ctx, tok)
	if err != nil {
		t.Fatal(err)
	}
	if got.ID != x.parent.ID || got.UserID != "usr_pdirect" || !got.HasScope("gateway:use") || !got.Active {
		t.Fatalf("principal = %+v, want the parent", got)
	}
	if got.AgentSessionID != x.sess.ID {
		t.Fatalf("AgentSessionID = %q", got.AgentSessionID)
	}
	if rc.SessionID != x.sess.ID || rc.TemplateID != x.tplA.ID || rc.ServerID != x.wl.ID || !rc.BindAddress {
		t.Fatalf("RunContext = %+v", rc)
	}
}

func TestRunTokenRefusals(t *testing.T) {
	x := newRunTokenFixture(t)
	tok := x.mint(t)
	if _, _, err := x.s.ResolveRunToken(x.ctx, tok); err != nil {
		t.Fatal(err)
	}
	x.wantRefused(t, "", "empty")
	x.wantRefused(t, "opagt_short", "short")
	x.wantRefused(t, tok[:len(tok)-1]+"!", "bad alphabet")
	x.wantRefused(t, RunTokenPrefix+strings.Repeat("A", 43), "unknown")

	t.Run("revoked", func(t *testing.T) {
		if err := x.s.RevokeRunToken(x.ctx, x.sess.ID); err != nil {
			t.Fatal(err)
		}
		x.wantRefused(t, tok, "revoked")
		if err := x.s.RevokeRunToken(x.ctx, "ags_unknown"); err != nil {
			t.Fatalf("revoking an unknown session = %v, want nil", err)
		}
	})
	t.Run("expired", func(t *testing.T) {
		y := newRunTokenFixture(t)
		tok := y.mint(t)
		now := y.s.clock()
		y.s.clock = func() time.Time { return now.Add(2 * time.Hour) }
		y.wantRefused(t, tok, "expired")
	})
	for _, state := range []string{routing.AgentStateEnded, routing.AgentStateFailed} {
		t.Run("session "+state, func(t *testing.T) {
			y := newRunTokenFixture(t)
			tok := y.mint(t)
			y.sess.State = state
			if err := y.s.routes.UpdateAgentSession(y.ctx, y.sess); err != nil {
				t.Fatal(err)
			}
			y.wantRefused(t, tok, state)
		})
	}
	t.Run("parent disabled", func(t *testing.T) {
		y := newRunTokenFixture(t)
		tok := y.mint(t)
		off := "disabled"
		if _, err := y.s.UpdateToken(y.ctx, y.owner, y.parent.ID, UpdateTokenRequest{Status: &off}); err != nil {
			t.Fatal(err)
		}
		y.wantRefused(t, tok, "parent disabled")
	})
	t.Run("parent lost gateway:use", func(t *testing.T) {
		y := newRunTokenFixture(t)
		tok := y.mint(t)
		rec, err := y.s.tokens.TokenByID(y.ctx, y.parent.ID)
		if err != nil {
			t.Fatal(err)
		}
		rec.Scopes = `["mcp:use"]`
		if err := y.s.tokens.UpdateTokenMetadata(y.ctx, rec); err != nil {
			t.Fatal(err)
		}
		y.wantRefused(t, tok, "scope lost")
	})
	t.Run("parent expired", func(t *testing.T) {
		y := newRunTokenFixture(t)
		now := y.s.clock()
		exp := now.Add(10 * time.Minute).UTC()
		if err := y.s.tokens.CreatePlainToken(y.ctx, store.TokenRecord{
			ID: "tok_expiring", UserID: "usr_pdirect", Name: "expiring", Status: store.TokenStatusActive,
			Scopes: `["gateway:use"]`, CreatedAt: now, UpdatedAt: now, ExpiresAt: &exp, AgentAccess: "all",
		}, "expiring-secret"); err != nil {
			t.Fatal(err)
		}
		sess := y.sess
		sess.ID, sess.ParentTokenID = "ags_"+strings.Repeat("c", 32), "tok_expiring"
		if _, err := y.s.routes.CreateAgentSession(y.ctx, sess); err != nil {
			t.Fatal(err)
		}
		tok, err := y.s.MintRunToken(y.ctx, sess, 3*time.Hour)
		if err != nil {
			t.Fatal(err)
		}
		if _, _, err := y.s.ResolveRunToken(y.ctx, tok); err != nil {
			t.Fatalf("before the parent expires: %v", err)
		}
		y.s.clock = func() time.Time { return now.Add(time.Hour) }
		y.wantRefused(t, tok, "parent expired")
	})
	t.Run("owner changed", func(t *testing.T) {
		y := newRunTokenFixture(t)
		tok := y.mint(t)
		y.sess.UserID = "usr_other"
		if _, err := y.s.routes.CreateAgentSession(y.ctx, routing.AgentSession{
			ID: "ags_" + strings.Repeat("b", 32), UserID: "usr_other", TemplateID: y.tplA.ID, ParentTokenID: y.parent.ID,
			Origin: routing.AgentOriginPortal, State: routing.AgentStateReady,
		}); err != nil {
			t.Fatal(err)
		}
		foreign := y.sess
		foreign.ID = "ags_" + strings.Repeat("b", 32)
		other, err := y.s.MintRunToken(y.ctx, foreign, time.Hour)
		if err != nil {
			t.Fatal(err)
		}
		y.wantRefused(t, other, "session user differs from the parent's owner")
		if _, _, err := y.s.ResolveRunToken(y.ctx, tok); err != nil {
			t.Fatalf("the first session still resolves: %v", err)
		}
	})
	t.Run("agent_access no longer covers the template", func(t *testing.T) {
		y := newRunTokenFixture(t)
		tok := y.mint(t)
		none := "none"
		if _, err := y.s.UpdateToken(y.ctx, y.owner, y.parent.ID, UpdateTokenRequest{AgentAccess: &none}); err != nil {
			t.Fatal(err)
		}
		y.wantRefused(t, tok, "agent_access none")
	})
	t.Run("module off", func(t *testing.T) {
		y := newRunTokenFixture(t)
		tok := y.mint(t)
		setAgentsModule(t, y.s, false)
		y.wantRefused(t, tok, "module off")
		setAgentsModule(t, y.s, true)
		if _, _, err := y.s.ResolveRunToken(y.ctx, tok); err != nil {
			t.Fatalf("module back on: %v", err)
		}
	})
}

func TestRunTokenStoredSealed(t *testing.T) {
	x := newRunTokenFixture(t)
	cipher, err := capture.New(strings.Repeat("cd", 32))
	if err != nil {
		t.Fatal(err)
	}
	x.s.cipher, x.s.settingsVolatile = cipher, false
	tok := x.mint(t)
	rt, err := x.s.routes.AgentRunTokenBySession(x.ctx, x.sess.ID)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(rt.TokenSealed, "enc:") || strings.Contains(rt.TokenSealed, tok) {
		t.Fatalf("token_sealed = %q, want an enc: value without the token", rt.TokenSealed)
	}
	if rt.TokenHash != auth.HashSecret(tok) || rt.ParentTokenID != x.parent.ID {
		t.Fatalf("stored row = %+v", rt)
	}
	if plain, err := x.s.RunTokenPlain(x.ctx, x.sess.ID); err != nil || plain != tok {
		t.Fatalf("RunTokenPlain = %q, %v", plain, err)
	}
	if _, err := x.s.RunTokenPlain(x.ctx, "ags_unknown"); !errors.Is(err, ErrAgentNotFound) {
		t.Fatalf("RunTokenPlain unknown = %v", err)
	}

	// A disk store without the capture key refuses, like container secrets.
	x.s.cipher = nil
	if _, err := x.s.MintRunToken(x.ctx, x.sess, time.Hour); !errors.Is(err, ErrAgentKeyRequired) || ErrAgentKeyRequired.Error() != "agents.key_required" {
		t.Fatalf("MintRunToken without key = %v, want agents.key_required", err)
	}
	if _, err := x.s.RunTokenPlain(x.ctx, x.sess.ID); !errors.Is(err, ErrAgentKeyRequired) {
		t.Fatalf("RunTokenPlain without key = %v", err)
	}
}

func TestPortalOriginRunTokenIsPortalChat(t *testing.T) {
	for _, tc := range []struct {
		origin string
		want   bool
	}{
		{routing.AgentOriginPortal, true},
		{routing.AgentOriginACP, false},
		{routing.AgentOriginTask, false},
	} {
		x := newRunTokenFixture(t)
		x.sess.ID = "ags_" + strings.Repeat("b", 32)
		x.sess.Origin = tc.origin
		if _, err := x.s.routes.CreateAgentSession(x.ctx, x.sess); err != nil {
			t.Fatal(err)
		}
		tok, err := x.s.MintRunToken(x.ctx, x.sess, time.Hour)
		if err != nil {
			t.Fatal(err)
		}
		got, _, err := x.s.ResolveRunToken(x.ctx, tok)
		if err != nil {
			t.Fatalf("%s: %v", tc.origin, err)
		}
		if got.PortalChat != tc.want {
			t.Fatalf("origin %s: PortalChat = %v, want %v", tc.origin, got.PortalChat, tc.want)
		}
	}
}

// An ACP or task session whose instance carries working copies of the user's
// or a project's file areas is never captured either (spec anti-goal: an admin
// reads no file through a capture): its run token resolves with the PortalChat
// mark. Without area sync on its workload server, or without a chat, it keeps
// its capture rules.
func TestRunTokenOfASessionWithAreasIsNeverCaptured(t *testing.T) {
	for _, tc := range []struct {
		name     string
		origin   string
		chat     string
		areaSync bool
		want     bool
	}{
		{"acp with areas", routing.AgentOriginACP, "chat_1", true, true},
		{"task with areas", routing.AgentOriginTask, "chat_1", true, true},
		{"acp without area sync", routing.AgentOriginACP, "chat_1", false, false},
		{"task without a chat", routing.AgentOriginTask, "", true, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			x := newRunTokenFixture(t)
			x.s.fileAreas = store.NewMemoryFileAreaStore()
			features := fakeAgentFeatures{x.wl.ID: {AgentFeatureWorkloadAgent}}
			if tc.areaSync {
				features[x.wl.ID] = append(features[x.wl.ID], AgentFeatureAreaSync)
			}
			x.s.agentFeatures = features
			x.sess.ID = "ags_" + strings.Repeat("c", 32)
			x.sess.Origin, x.sess.ChatID = tc.origin, tc.chat
			if _, err := x.s.routes.CreateAgentSession(x.ctx, x.sess); err != nil {
				t.Fatal(err)
			}
			tok, err := x.s.MintRunToken(x.ctx, x.sess, time.Hour)
			if err != nil {
				t.Fatal(err)
			}
			got, _, err := x.s.ResolveRunToken(x.ctx, tok)
			if err != nil {
				t.Fatal(err)
			}
			if got.PortalChat != tc.want {
				t.Fatalf("PortalChat = %v, want %v", got.PortalChat, tc.want)
			}
		})
	}
}
