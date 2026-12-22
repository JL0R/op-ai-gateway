// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package portal

import (
	"errors"
	"math"
	"op-ai-gateway/internal/routing"
	"op-ai-gateway/internal/store"
	"op-ai-gateway/internal/usage"
	"strings"
	"testing"
	"time"
)

func usageApprox(a, b float64) bool { return math.Abs(a-b) < 1e-9 }

// usageFixture is two sessions of one parent token, each with its own events,
// MCP calls, vault rows and an instance's energy buckets, plus noise that must
// not leak in.
type agentUsageFixture struct {
	*runTokenFixture
	sessA, sessB routing.AgentSession
	now          time.Time
}

func newAgentUsageFixture(t *testing.T) *agentUsageFixture {
	t.Helper()
	x := &agentUsageFixture{runTokenFixture: newRunTokenFixture(t), now: time.Date(2026, 12, 20, 12, 0, 0, 0, time.UTC)}
	x.s.clock = func() time.Time { return x.now }
	rec := usage.NewRecorder()
	x.s.usage = rec
	x.s.chats = store.NewMemoryChatStore(0)
	if err := x.s.routes.CreateAIServer(x.ctx, routing.AIServer{ID: "srv_a", Name: "A", Domain: "a.example.test", PricePerKwh: 0.50}); err != nil {
		t.Fatal(err)
	}
	mk := func(id string, start, end time.Time, key string) routing.AgentSession {
		s := routing.AgentSession{
			ID: "ags_" + strings.Repeat(id, 32), ChatID: "chat_" + id, UserID: "usr_pdirect", TemplateID: x.tplA.ID,
			ParentTokenID: x.parent.ID, Origin: routing.AgentOriginPortal, State: routing.AgentStateEnded, InstanceKey: key,
			CreatedAt: start, StartedAt: &start, EndedAt: &end, LastActivityAt: end,
		}
		if _, err := x.s.routes.CreateAgentSession(x.ctx, s); err != nil {
			t.Fatal(err)
		}
		return s
	}
	x.sessA = mk("b", x.now.Add(-3*time.Hour), x.now.Add(-2*time.Hour), "keyaaaaaaaaaaaaaaaaaaaa")
	x.sessB = mk("c", x.now.Add(-90*time.Minute), x.now.Add(-30*time.Minute), "keybbbbbbbbbbbbbbbbbbbb")
	ev := func(id string, sess routing.AgentSession, tokenID string, in, out, cached int, wh float64) {
		rec.Record(usage.Event{
			ID: id, UserID: "usr_pdirect", TokenID: tokenID, SessionID: sess.ID, SessionSource: "agent", AgentSessionID: sess.ID,
			Host: "srv_a", InputTokens: in, OutputTokens: out, CachedTokens: cached, EnergyWh: wh, CreatedAt: sess.CreatedAt.Add(time.Minute),
		})
	}
	ev("e1", x.sessA, x.parent.ID, 100, 10, 5, 1000)
	ev("e2", x.sessA, x.parent.ID, 20, 2, 0, 200)
	ev("e3", x.sessB, x.parent.ID, 7, 3, 0, 100)
	// A request of the same user outside any agent session must not leak in.
	rec.Record(usage.Event{ID: "e4", UserID: "usr_pdirect", TokenID: x.parent.ID, SessionID: "sess_plain", InputTokens: 999, OutputTokens: 999, CreatedAt: x.now})
	for i, sid := range []string{x.sessA.ID, x.sessA.ID, x.sessA.ID, x.sessB.ID} {
		if err := x.s.routes.InsertMcpToolCall(x.ctx, routing.McpToolCall{ID: "mc_" + string(rune('a'+i)), At: x.now, ServerID: "mcp_x", Tool: "t", AgentSessionID: sid}); err != nil {
			t.Fatal(err)
		}
	}
	for i, sid := range []string{x.sessB.ID, x.sessB.ID, x.sessA.ID} {
		if err := x.s.routes.AppendVaultAccess(x.ctx, routing.VaultAccess{ID: "vac_" + string(rune('a'+i)), EntryID: "vlt_own", EntryName: "own", AgentSessionID: sid, Kind: routing.VaultAccessReleaseEnv, Outcome: "ok", At: x.now}); err != nil {
			t.Fatal(err)
		}
	}
	bucket := func(key string, at time.Time, wh float64, priced bool) {
		b := routing.WorkloadEnergyBucket{ContainerID: "wc_1", InstanceKey: key, ServerID: "srv_a", BucketStart: at, CPUSeconds: 1, HostBusySeconds: 60}
		if err := x.s.routes.AddWorkloadEnergyCPU(x.ctx, b); err != nil {
			t.Fatal(err)
		}
		if priced {
			if err := x.s.routes.PriceWorkloadEnergyBucket(x.ctx, "wc_1", key, at, wh, wh, routing.WorkloadEnergyMeasured); err != nil {
				t.Fatal(err)
			}
		}
	}
	bucket(x.sessA.InstanceKey, x.sessA.CreatedAt.Add(time.Minute), 1.5, true)
	bucket(x.sessA.InstanceKey, x.sessA.CreatedAt.Add(2*time.Minute), 2.5, true)
	bucket(x.sessA.InstanceKey, x.sessA.CreatedAt.Add(3*time.Minute), 9, false) // unpriced: counts 0
	bucket(x.sessA.InstanceKey, x.now.Add(-time.Hour), 100, true)               // after the session ended: out
	bucket(x.sessB.InstanceKey, x.sessB.CreatedAt.Add(time.Minute), 4, true)
	bucket("", x.sessA.CreatedAt.Add(time.Minute), 77, true) // the container's own bucket: never a session's
	return x
}

func TestAgentSessionUsageSums(t *testing.T) {
	x := newAgentUsageFixture(t)
	a, err := x.s.GetAgentSession(x.ctx, x.owner, x.sessA.ID)
	if err != nil {
		t.Fatal(err)
	}
	b, err := x.s.GetAgentSession(x.ctx, x.owner, x.sessB.ID)
	if err != nil {
		t.Fatal(err)
	}
	if a.Usage == nil || b.Usage == nil {
		t.Fatalf("usage = %v / %v, want both set on the item endpoint", a.Usage, b.Usage)
	}
	// A: 2 requests; prompt = (100+5) + 20; completion 12; cost = 1.2 kWh at 0.50.
	wantA := AgentSessionUsage{Requests: 2, PromptTokens: 125, CompletionTokens: 12, McpCalls: 3, VaultAccesses: 1, EnergyWh: 4}
	wantB := AgentSessionUsage{Requests: 1, PromptTokens: 7, CompletionTokens: 3, McpCalls: 1, VaultAccesses: 2, EnergyWh: 4}
	for name, c := range map[string]struct{ got, want *AgentSessionUsage }{"A": {a.Usage, &wantA}, "B": {b.Usage, &wantB}} {
		g, w := *c.got, *c.want
		g.CostEUR = 0
		if g != w {
			t.Fatalf("session %s usage = %+v, want %+v", name, g, w)
		}
	}
	if !usageApprox(a.Usage.CostEUR, 0.6) || !usageApprox(b.Usage.CostEUR, 0.05) {
		t.Fatalf("cost = %v / %v, want 0.6 / 0.05", a.Usage.CostEUR, b.Usage.CostEUR)
	}
	// The per-token list carries the same numbers (one grouped query per source).
	list, err := x.s.TokenAgentSessions(x.ctx, x.owner, x.parent.ID)
	if err != nil || len(list) != 3 {
		t.Fatalf("TokenAgentSessions = %v, %v", list, err)
	}
	for _, d := range list {
		want := &AgentSessionUsage{} // the fixture's own session has no usage at all
		switch d.ID {
		case x.sessA.ID:
			want = a.Usage
		case x.sessB.ID:
			want = b.Usage
		}
		if d.Usage == nil || *d.Usage != *want {
			t.Fatalf("list usage of %s = %+v, want %+v", d.ID, d.Usage, want)
		}
	}
}

func TestAgentSessionUsageLiveSessionEnergyEndsNow(t *testing.T) {
	x := newAgentUsageFixture(t)
	start := x.now.Add(-10 * time.Minute)
	live := routing.AgentSession{
		ID: "ags_" + strings.Repeat("d", 32), ChatID: "chat_d", UserID: "usr_pdirect", TemplateID: x.tplA.ID, ParentTokenID: x.parent.ID,
		Origin: routing.AgentOriginPortal, State: routing.AgentStateReady, InstanceKey: "keyddddddddddddddddddd",
		CreatedAt: start, StartedAt: &start, LastActivityAt: x.now,
	}
	if _, err := x.s.routes.CreateAgentSession(x.ctx, live); err != nil {
		t.Fatal(err)
	}
	for _, off := range []time.Duration{-5 * time.Minute, 0, 5 * time.Minute} {
		at := x.now.Add(off)
		if err := x.s.routes.AddWorkloadEnergyCPU(x.ctx, routing.WorkloadEnergyBucket{ContainerID: "wc_1", InstanceKey: live.InstanceKey, ServerID: "srv_a", BucketStart: at, CPUSeconds: 1}); err != nil {
			t.Fatal(err)
		}
		if err := x.s.routes.PriceWorkloadEnergyBucket(x.ctx, "wc_1", live.InstanceKey, at, 2, 2, routing.WorkloadEnergyMeasured); err != nil {
			t.Fatal(err)
		}
	}
	d, err := x.s.GetAgentSession(x.ctx, x.owner, live.ID)
	if err != nil || d.Usage == nil {
		t.Fatalf("GetAgentSession = %+v, %v", d, err)
	}
	// The buckets at now-5m and now count; the one in the future does not.
	if !usageApprox(d.Usage.EnergyWh, 4) {
		t.Fatalf("energy = %v, want 4 (buckets up to now)", d.Usage.EnergyWh)
	}
}

func TestAgentSessionUsageOnlyForTheOwner(t *testing.T) {
	x := newAgentUsageFixture(t)
	// A manager's or admin's metadata view of another user's session carries no usage.
	list, err := x.s.ListAgentSessions(x.ctx, x.owner, false)
	if err != nil || len(list) == 0 {
		t.Fatalf("list = %v, %v", list, err)
	}
	for _, d := range list {
		if d.Usage != nil {
			t.Fatalf("plain list carries usage for %s", d.ID)
		}
	}
	d, err := x.s.GetAgentSession(x.ctx, x.f.system, x.sessA.ID)
	if err != nil {
		t.Fatal(err)
	}
	if d.Usage != nil || d.ChatID != "" {
		t.Fatalf("admin view = %+v, want metadata only without usage", d)
	}
}

func TestTokenAgentSessionsOwnerOnly(t *testing.T) {
	x := newAgentUsageFixture(t)
	if list, err := x.s.TokenAgentSessions(x.ctx, x.owner, x.parent.ID); err != nil || len(list) != 3 {
		t.Fatalf("owner = %d sessions, %v; want 3", len(list), err)
	}
	// Another token of the owner has none.
	other := x.newToken(t, CreateTokenRequest{Name: "other", AgentAccess: sp("all")})
	if list, err := x.s.TokenAgentSessions(x.ctx, x.owner, other.ID); err != nil || len(list) != 0 {
		t.Fatalf("other token = %v, %v; want an empty list", list, err)
	}
	// A foreign principal, an admin and an unknown id all get the one not-found.
	for name, c := range map[string]struct {
		who string
		id  string
	}{"foreign": {"usr_other", x.parent.ID}, "unknown": {"usr_pdirect", "tok_nope"}, "empty": {"usr_pdirect", ""}} {
		if _, err := x.s.TokenAgentSessions(x.ctx, token(c.who), c.id); !errors.Is(err, ErrTokenNotFound) {
			t.Fatalf("%s: err = %v, want ErrTokenNotFound", name, err)
		}
	}
	if _, err := x.s.TokenAgentSessions(x.ctx, x.f.system, x.parent.ID); !errors.Is(err, ErrTokenNotFound) {
		t.Fatalf("admin on another user's token: err = %v, want ErrTokenNotFound", err)
	}
}
