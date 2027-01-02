// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package store

import (
	"context"
	"errors"
	"op-ai-gateway/internal/routing"
	"reflect"
	"testing"
	"time"
)

var agentTestNow = time.Date(2026, 12, 20, 12, 0, 0, 0, time.UTC)

// seedAgentSQL creates the rows the SQL foreign keys of agent_sessions, the
// token links and the grants need: two users, two tokens and one chat each.
// The memory store has no such tables, so it needs no seed.
func seedAgentSQL(t *testing.T, s *SQLStore) {
	t.Helper()
	ctx := context.Background()
	for _, id := range []string{"u_1", "u_2"} {
		if err := createUserAtBaseline(ctx, s, newTestUser(id, id+"@example.test", agentTestNow)); err != nil {
			t.Fatal(err)
		}
	}
	seedBaselineToken(ctx, t, s, "tok_1", "u_1", "one", "secret-one", agentTestNow)
	seedBaselineToken(ctx, t, s, "tok_2", "u_2", "two", "secret-two", agentTestNow)
	for _, c := range []string{"chat_1", "chat_2", "chat_3", "chat_4"} {
		mustExec(ctx, t, s, `insert into chats (id, user_id, title, key_version, blob, created_at, updated_at) values (?, ?, ?, ?, ?, ?, ?)`,
			c, "u_1", c, 1, []byte("x"), agentTestNow, agentTestNow)
	}
}

func agentContainerFixture(id, slug string) routing.WorkloadContainer {
	c := workloadContainerFixture(id, slug, "srv_a", agentTestNow)
	c.WorkloadType = routing.WorkloadTypeAgent
	return c
}

// agentTemplateFixture carries a distinct non-zero value in every column.
func agentTemplateFixture(id, slug, containerID string) routing.AgentTemplate {
	owner := "u_1"
	return routing.AgentTemplate{
		ID: id, Slug: slug, Name: "Name " + id, Description: "Desc " + id, ContainerID: containerID,
		OwnerUserID: &owner, RepoURL: "https://github.example.test/org/repo", RepoRef: "main",
		RepoUserEditable: true, RepoHosts: []string{"github.example.test", "gitlab.example.test"},
		MaxSessions: 7, IdleTimeoutSeconds: 1200, MaxSessionSeconds: 3600,
		Approval: routing.AgentApprovalAutoReject, BindRunTokenAddress: false,
		ApprovalWaitSeconds: 1800, TaskPermissionWaitSeconds: 300,
		InitialMode: "plan", DefaultModel: "gw-model",
		SyncMode: routing.AgentSyncInterval, SyncIntervalSeconds: 45, WorkspaceUID: 1001, WorkspaceGID: 1002, StateDir: "/home/node/.codex", CatalogAllowHTTP: true,
		CreatedAt: agentTestNow, UpdatedAt: agentTestNow,
	}
}

func agentSessionFixture(id, chatID, templateID, tokenID string) routing.AgentSession {
	started := agentTestNow.Add(time.Minute)
	return routing.AgentSession{
		ID: id, ChatID: chatID, UserID: "u_1", TemplateID: templateID, ParentTokenID: tokenID,
		Origin: routing.AgentOriginACP, RepoURL: "https://github.example.test/org/repo", RepoRef: "dev",
		ACPSessionID: "acp-" + id, InstanceKey: "key-" + id, State: routing.AgentStateReady,
		EndReason: "", CreatedAt: agentTestNow, StartedAt: &started,
		LastActivityAt: agentTestNow.Add(2 * time.Minute), VaultEntryIDs: []string{"vlt_a", "vlt_b"},
	}
}

func seedAgentBase(ctx context.Context, t *testing.T, s routing.Store) {
	t.Helper()
	seedWorkloadServer(ctx, t, s, "srv_a", agentTestNow)
	for i, slug := range []string{"agent-one", "agent-two", "agent-three"} {
		id := []string{"wc_1", "wc_2", "wc_3"}[i]
		if err := s.CreateWorkloadContainer(ctx, agentContainerFixture(id, slug)); err != nil {
			t.Fatal(err)
		}
	}
}

// TestAgentStoreConformance pins, on the memory store and both SQL dialects,
// the template CRUD (slug uniqueness, immutable slug, container and created_at),
// the group links, the session queries, the run token and the cascades from the
// container definition.
func TestAgentStoreConformance(t *testing.T) {
	forEachRoutingStoreSeeded(t, func(t *testing.T, s *SQLStore) { seedAgentSQL(t, s) }, func(t *testing.T, s routing.Store) {
		ctx := context.Background()
		now := agentTestNow
		seedAgentBase(ctx, t, s)

		// Templates.
		a := agentTemplateFixture("agt_a", "alpha", "wc_1")
		created, err := s.CreateAgentTemplate(ctx, a)
		if err != nil || !reflect.DeepEqual(created, a) {
			t.Fatalf("create = %+v, %v; want %+v", created, err, a)
		}
		if got, err := s.AgentTemplateBySlug(ctx, "alpha"); err != nil || !reflect.DeepEqual(got, a) {
			t.Fatalf("by slug = %+v, %v", got, err)
		}
		if got, err := s.AgentTemplateByID(ctx, "agt_a"); err != nil || !reflect.DeepEqual(got, a) {
			t.Fatalf("by id = %+v, %v", got, err)
		}
		if _, err := s.CreateAgentTemplate(ctx, agentTemplateFixture("agt_dup", "alpha", "wc_2")); !errors.Is(err, routing.ErrSlugTaken) {
			t.Fatalf("duplicate slug = %v, want ErrSlugTaken", err)
		}
		if _, err := s.CreateAgentTemplate(ctx, agentTemplateFixture("agt_dup", "other", "wc_1")); !errors.Is(err, ErrConflict) || errors.Is(err, routing.ErrSlugTaken) {
			t.Fatalf("second template on one container = %v, want ErrConflict", err)
		}
		if _, err := s.CreateAgentTemplate(ctx, agentTemplateFixture("agt_dup", "other", "wc_missing")); !errors.Is(err, ErrNotFound) {
			t.Fatalf("unknown container = %v, want ErrNotFound", err)
		}
		b := agentTemplateFixture("agt_b", "beta", "wc_2")
		b.OwnerUserID, b.RepoHosts = nil, nil
		if got, err := s.CreateAgentTemplate(ctx, b); err != nil || got.OwnerUserID != nil || len(got.RepoHosts) != 0 {
			t.Fatalf("operator template = %+v, %v; want nil owner and no hosts", got, err)
		}
		if _, err := s.AgentTemplateByID(ctx, "agt_none"); !errors.Is(err, ErrNotFound) {
			t.Fatalf("unknown id = %v", err)
		}
		if _, err := s.AgentTemplateBySlug(ctx, "none"); !errors.Is(err, ErrNotFound) {
			t.Fatalf("unknown slug = %v", err)
		}
		if list, err := s.AgentTemplates(ctx); err != nil || len(list) != 2 || list[0].ID != "agt_a" || list[1].ID != "agt_b" {
			t.Fatalf("list = %+v, %v", list, err)
		}
		upd := a
		upd.Slug, upd.ContainerID, upd.CreatedAt = "changed", "wc_3", now.Add(time.Hour)
		upd.Name, upd.MaxSessions, upd.BindRunTokenAddress, upd.RepoHosts = "Renamed", 9, true, []string{"x.example.test"}
		upd.SyncMode, upd.SyncIntervalSeconds, upd.WorkspaceUID, upd.WorkspaceGID, upd.StateDir = routing.AgentSyncStartEnd, 60, 0, 0, ""
		upd.CatalogAllowHTTP = false
		upd.UpdatedAt = now.Add(time.Minute)
		got, err := s.UpdateAgentTemplate(ctx, upd)
		if err != nil || got.Slug != "alpha" || got.ContainerID != "wc_1" || !got.CreatedAt.Equal(now) ||
			got.Name != "Renamed" || got.MaxSessions != 9 || !got.BindRunTokenAddress || !reflect.DeepEqual(got.RepoHosts, []string{"x.example.test"}) ||
			got.SyncMode != routing.AgentSyncStartEnd || got.SyncIntervalSeconds != 60 || got.WorkspaceUID != 0 || got.WorkspaceGID != 0 || got.StateDir != "" || got.CatalogAllowHTTP {
			t.Fatalf("update = %+v, %v; want slug, container and created_at kept", got, err)
		}
		if _, err := s.UpdateAgentTemplate(ctx, agentTemplateFixture("agt_none", "n", "wc_3")); !errors.Is(err, ErrNotFound) {
			t.Fatalf("update unknown = %v", err)
		}

		// Resource groups.
		seedMcpResourceGroups(ctx, t, s, now, "rg_1", "rg_2")
		if err := s.SetAgentTemplateResourceGroups(ctx, "agt_a", []string{"rg_1", "rg_2"}); err != nil {
			t.Fatal(err)
		}
		if err := s.SetAgentTemplateResourceGroups(ctx, "agt_b", []string{"rg_2"}); err != nil {
			t.Fatal(err)
		}
		if ids, err := s.AgentTemplateIDsInResourceGroups(ctx, []string{"rg_2"}); err != nil || !reflect.DeepEqual(ids, []string{"agt_a", "agt_b"}) {
			t.Fatalf("ids in rg_2 = %v, %v", ids, err)
		}
		if err := s.SetAgentTemplateResourceGroups(ctx, "agt_a", []string{"rg_1"}); err != nil {
			t.Fatal(err)
		}
		if ids, _ := s.AgentTemplateIDsInResourceGroups(ctx, []string{"rg_2"}); !reflect.DeepEqual(ids, []string{"agt_b"}) {
			t.Fatalf("after replace, ids in rg_2 = %v", ids)
		}
		if ids, err := s.AgentTemplateIDsInResourceGroups(ctx, nil); err != nil || ids == nil || len(ids) != 0 {
			t.Fatalf("no groups = %v, %v; want empty non-nil", ids, err)
		}
		if err := s.SetAgentTemplateResourceGroups(ctx, "agt_a", []string{"rg_missing"}); !errors.Is(err, ErrNotFound) {
			t.Fatalf("unknown group = %v", err)
		}
		if ids, _ := s.AgentTemplateIDsInResourceGroups(ctx, []string{"rg_1"}); !reflect.DeepEqual(ids, []string{"agt_a"}) {
			t.Fatalf("a refused set changed the links: %v", ids)
		}
		if err := s.SetAgentTemplateResourceGroups(ctx, "agt_none", []string{"rg_1"}); !errors.Is(err, ErrNotFound) {
			t.Fatalf("unknown template = %v", err)
		}

		// Sessions.
		s1 := agentSessionFixture("ags_1", "chat_1", "agt_a", "tok_1")
		if got, err := s.CreateAgentSession(ctx, s1); err != nil || !reflect.DeepEqual(got, s1) {
			t.Fatalf("create session = %+v, %v; want %+v", got, err, s1)
		}
		if got, err := s.AgentSessionByID(ctx, "ags_1"); err != nil || !reflect.DeepEqual(got, s1) {
			t.Fatalf("session by id = %+v, %v", got, err)
		}
		s2 := agentSessionFixture("ags_2", "chat_2", "agt_a", "tok_2")
		s2.UserID, s2.CreatedAt, s2.StartedAt, s2.State, s2.VaultEntryIDs = "u_2", now.Add(time.Hour), nil, routing.AgentStateStarting, nil
		s3 := agentSessionFixture("ags_3", "chat_3", "agt_b", "tok_1")
		s3.CreatedAt, s3.State = now.Add(2*time.Hour), routing.AgentStateEnded
		ended := now.Add(3 * time.Hour)
		s3.EndedAt, s3.EndReason = &ended, routing.AgentEndUserStopped
		s4 := agentSessionFixture("ags_4", "chat_4", "agt_a", "tok_1")
		s4.CreatedAt, s4.State, s4.EndReason, s4.EndedAt = now.Add(3*time.Hour), routing.AgentStateFailed, routing.AgentEndCloneFailed, &ended
		for _, sess := range []routing.AgentSession{s2, s3, s4} {
			if _, err := s.CreateAgentSession(ctx, sess); err != nil {
				t.Fatalf("create %s: %v", sess.ID, err)
			}
		}
		if got, err := s.AgentSessionByID(ctx, "ags_2"); err != nil || got.StartedAt != nil || got.EndedAt != nil || len(got.VaultEntryIDs) != 0 {
			t.Fatalf("starting session = %+v, %v; want nil times and no entries", got, err)
		}
		if _, err := s.CreateAgentSession(ctx, agentSessionFixture("ags_x", "chat_1", "agt_missing", "tok_1")); !errors.Is(err, ErrNotFound) {
			t.Fatalf("session for an unknown template = %v", err)
		}
		if _, err := s.CreateAgentSession(ctx, s1); !errors.Is(err, ErrConflict) {
			t.Fatalf("duplicate session id = %v", err)
		}
		if _, err := s.AgentSessionByID(ctx, "ags_none"); !errors.Is(err, ErrNotFound) {
			t.Fatalf("unknown session = %v", err)
		}
		active, err := s.ActiveAgentSessions(ctx)
		if err != nil || len(active) != 2 || active[0].ID != "ags_1" || active[1].ID != "ags_2" {
			t.Fatalf("active = %+v, %v; want ags_1, ags_2 (not ended or failed)", active, err)
		}
		byUser, err := s.AgentSessionsByUser(ctx, "u_1")
		if err != nil || len(byUser) != 3 || byUser[0].ID != "ags_4" || byUser[1].ID != "ags_3" || byUser[2].ID != "ags_1" {
			t.Fatalf("by user = %+v, %v; want newest first ags_4, ags_3, ags_1", byUser, err)
		}
		byTpl, err := s.AgentSessionsByTemplates(ctx, []string{"agt_a"}, 0)
		if err != nil || len(byTpl) != 3 || byTpl[0].ID != "ags_4" || byTpl[1].ID != "ags_2" || byTpl[2].ID != "ags_1" {
			t.Fatalf("by template = %+v, %v; want newest first ags_4, ags_2, ags_1", byTpl, err)
		}
		if two, err := s.AgentSessionsByTemplates(ctx, []string{"agt_a", "agt_b"}, 2); err != nil || len(two) != 2 || two[0].ID != "ags_4" || two[1].ID != "ags_3" {
			t.Fatalf("by templates limit 2 = %+v, %v; want ags_4, ags_3", two, err)
		}
		if none, err := s.AgentSessionsByTemplates(ctx, nil, 0); err != nil || none == nil || len(none) != 0 {
			t.Fatalf("by no templates = %v, %v; want empty non-nil", none, err)
		}
		if none, err := s.AgentSessionsByUser(ctx, "u_none"); err != nil || none == nil || len(none) != 0 {
			t.Fatalf("by unknown user = %v, %v; want empty non-nil", none, err)
		}
		pt, err := s.AgentSessionsByParentToken(ctx, "tok_1", "agt_a")
		if err != nil || len(pt) != 2 || pt[0].ID != "ags_1" || pt[1].ID != "ags_4" {
			t.Fatalf("by parent token and template = %+v, %v; want ags_1, ags_4", pt, err)
		}
		if pt, _ := s.AgentSessionsByParentToken(ctx, "tok_2", "agt_a"); len(pt) != 1 || pt[0].ID != "ags_2" {
			t.Fatalf("by tok_2 = %+v", pt)
		}
		if pt, _ := s.AgentSessionsByParentToken(ctx, "tok_1", ""); len(pt) != 3 {
			t.Fatalf("by tok_1, any template = %d rows, want 3", len(pt))
		}
		up := s1
		up.State, up.ACPSessionID, up.InstanceKey, up.EndReason = routing.AgentStatePrompting, "acp-new", "key-new", ""
		up.LastActivityAt = now.Add(5 * time.Minute)
		up.UserID, up.Origin, up.ChatID = "u_2", routing.AgentOriginTask, "chat_4"
		up.RepoRef, up.VaultEntryIDs = "newref", []string{"vlt_c"}
		fin := now.Add(6 * time.Minute)
		up.EndedAt = &fin
		if err := s.UpdateAgentSession(ctx, up); err != nil {
			t.Fatal(err)
		}
		want := s1
		want.State, want.ACPSessionID, want.InstanceKey, want.LastActivityAt = up.State, up.ACPSessionID, up.InstanceKey, up.LastActivityAt
		want.RepoRef, want.VaultEntryIDs, want.EndedAt = up.RepoRef, up.VaultEntryIDs, up.EndedAt
		if got, err := s.AgentSessionByID(ctx, "ags_1"); err != nil || !reflect.DeepEqual(got, want) {
			t.Fatalf("after update = %+v, %v; want %+v (identity columns kept)", got, err, want)
		}
		if err := s.UpdateAgentSession(ctx, agentSessionFixture("ags_none", "chat_1", "agt_a", "tok_1")); !errors.Is(err, ErrNotFound) {
			t.Fatalf("update unknown session = %v", err)
		}

		// Run tokens.
		rt := routing.AgentRunToken{
			TokenHash: "hash-1", SessionID: "ags_1", ParentTokenID: "tok_1", TokenSealed: "enc:abc",
			CreatedAt: now, ExpiresAt: now.Add(24 * time.Hour),
		}
		if err := s.PutAgentRunToken(ctx, rt); err != nil {
			t.Fatal(err)
		}
		if got, err := s.AgentRunTokenByHash(ctx, "hash-1"); err != nil || !reflect.DeepEqual(got, rt) {
			t.Fatalf("by hash = %+v, %v", got, err)
		}
		if got, err := s.AgentRunTokenBySession(ctx, "ags_1"); err != nil || !reflect.DeepEqual(got, rt) {
			t.Fatalf("by session = %+v, %v", got, err)
		}
		if err := s.RevokeAgentRunToken(ctx, "ags_1"); err != nil {
			t.Fatal(err)
		}
		if got, err := s.AgentRunTokenByHash(ctx, "hash-1"); err != nil || !got.Revoked {
			t.Fatalf("after revoke = %+v, %v; want Revoked", got, err)
		}
		rt2 := rt
		rt2.TokenHash, rt2.TokenSealed = "hash-2", "enc:def"
		if err := s.PutAgentRunToken(ctx, rt2); err != nil {
			t.Fatal(err)
		}
		if _, err := s.AgentRunTokenByHash(ctx, "hash-1"); !errors.Is(err, ErrNotFound) {
			t.Fatalf("replaced token still found: %v", err)
		}
		if got, err := s.AgentRunTokenBySession(ctx, "ags_1"); err != nil || got.TokenHash != "hash-2" || got.Revoked {
			t.Fatalf("replacement = %+v, %v; want hash-2, not revoked", got, err)
		}
		if err := s.PutAgentRunToken(ctx, routing.AgentRunToken{TokenHash: "h-x", SessionID: "ags_none", ParentTokenID: "tok_1", TokenSealed: "enc:x", CreatedAt: now, ExpiresAt: now}); !errors.Is(err, ErrNotFound) {
			t.Fatalf("token for an unknown session = %v", err)
		}
		if _, err := s.AgentRunTokenByHash(ctx, "nope"); !errors.Is(err, ErrNotFound) {
			t.Fatalf("unknown hash = %v", err)
		}
		if _, err := s.AgentRunTokenBySession(ctx, "ags_3"); !errors.Is(err, ErrNotFound) {
			t.Fatalf("session without token = %v", err)
		}
		if err := s.RevokeAgentRunToken(ctx, "ags_3"); !errors.Is(err, ErrNotFound) {
			t.Fatalf("revoke without token = %v", err)
		}

		// Token settings.
		if got, err := s.TokenAgents(ctx, "tok_1"); err != nil || got == nil || len(got) != 0 {
			t.Fatalf("token agents before = %v, %v; want empty non-nil", got, err)
		}
		if err := s.SetTokenAgents(ctx, "tok_1", []string{"agt_b", "agt_a", "agt_a"}); err != nil {
			t.Fatal(err)
		}
		if got, _ := s.TokenAgents(ctx, "tok_1"); !reflect.DeepEqual(got, []string{"agt_a", "agt_b"}) {
			t.Fatalf("token agents = %v", got)
		}
		if err := s.SetTokenAgents(ctx, "tok_1", []string{"agt_missing"}); !errors.Is(err, ErrNotFound) {
			t.Fatalf("unknown template = %v", err)
		}
		if got, _ := s.TokenAgents(ctx, "tok_1"); !reflect.DeepEqual(got, []string{"agt_a", "agt_b"}) {
			t.Fatalf("a refused set changed the selection: %v", got)
		}
		// An unknown token is a no-op on every store (the memory store cannot see
		// tokens), never ErrNotFound.
		if err := s.SetTokenAgents(ctx, "tok_ghost", []string{"agt_a"}); err != nil {
			t.Fatalf("unknown token = %v, want nil", err)
		}

		// Cascade: deleting the container definition removes the template, its
		// sessions, the run token and the links.
		if err := s.DeleteWorkloadContainer(ctx, "wc_1"); err != nil {
			t.Fatal(err)
		}
		if _, err := s.AgentTemplateByID(ctx, "agt_a"); !errors.Is(err, ErrNotFound) {
			t.Fatalf("template after container delete = %v", err)
		}
		for _, id := range []string{"ags_1", "ags_2", "ags_4"} {
			if _, err := s.AgentSessionByID(ctx, id); !errors.Is(err, ErrNotFound) {
				t.Fatalf("session %s after container delete = %v", id, err)
			}
		}
		if _, err := s.AgentRunTokenByHash(ctx, "hash-2"); !errors.Is(err, ErrNotFound) {
			t.Fatalf("run token after container delete = %v", err)
		}
		if got, _ := s.TokenAgents(ctx, "tok_1"); !reflect.DeepEqual(got, []string{"agt_b"}) {
			t.Fatalf("token agents after container delete = %v", got)
		}
		if _, err := s.AgentSessionByID(ctx, "ags_3"); err != nil {
			t.Fatalf("a session of another template was removed: %v", err)
		}
		// DeleteAgentTemplate cascades the same way.
		if err := s.DeleteAgentTemplate(ctx, "agt_b"); err != nil {
			t.Fatal(err)
		}
		if _, err := s.AgentSessionByID(ctx, "ags_3"); !errors.Is(err, ErrNotFound) {
			t.Fatalf("session after template delete = %v", err)
		}
		if err := s.DeleteAgentTemplate(ctx, "agt_b"); !errors.Is(err, ErrNotFound) {
			t.Fatalf("delete twice = %v", err)
		}
	})
}

// TestSQLTokenAgentAccess pins api_tokens.agent_access on both SQL dialects:
// a new token reads none, an update round-trips it, a bearer lookup carries it
// and an unset value is stored as none.
func TestSQLTokenAgentAccess(t *testing.T) {
	forEachDialect(t, func(t *testing.T, s *SQLStore) {
		ctx := context.Background()
		if err := s.CreateUser(ctx, newTestUser("u_aa", "aa@example.test", agentTestNow)); err != nil {
			t.Fatal(err)
		}
		rec := testTokenRecord(agentTestNow)
		rec.ID, rec.UserID = "tok_aa", "u_aa"
		if err := s.CreatePlainToken(ctx, rec, "secret-aa-1"); err != nil {
			t.Fatal(err)
		}
		got, err := s.TokenByID(ctx, "tok_aa")
		if err != nil || got.AgentAccess != "none" {
			t.Fatalf("new token agent_access = %q, %v; want none", got.AgentAccess, err)
		}
		got.AgentAccess = "selected"
		if err := s.UpdateTokenMetadata(ctx, got); err != nil {
			t.Fatal(err)
		}
		if got, _ = s.TokenByID(ctx, "tok_aa"); got.AgentAccess != "selected" {
			t.Fatalf("after update agent_access = %q, want selected", got.AgentAccess)
		}
		if tok, ok := s.LookupBearer("Bearer secret-aa-1"); !ok || tok.AgentAccess != "selected" {
			t.Fatalf("bearer lookup AgentAccess = %q, %v; want selected", tok.AgentAccess, ok)
		}
		got.AgentAccess = ""
		if err := s.UpdateTokenMetadata(ctx, got); err != nil {
			t.Fatal(err)
		}
		if got, _ = s.TokenByID(ctx, "tok_aa"); got.AgentAccess != "none" {
			t.Fatalf("an unset value stored %q, want none", got.AgentAccess)
		}
	})
}

// TestAgentSessionResumeColumns pins the resume fields of a session on the
// memory store and both SQL dialects: all five round-trip, the mutable ones
// update, and a session created without them reads empty and false.
func TestAgentSessionResumeColumns(t *testing.T) {
	forEachRoutingStoreSeeded(t, func(t *testing.T, s *SQLStore) { seedAgentSQL(t, s) }, func(t *testing.T, s routing.Store) {
		ctx := context.Background()
		seedAgentBase(ctx, t, s)
		if _, err := s.CreateAgentTemplate(ctx, agentTemplateFixture("agt_a", "alpha", "wc_1")); err != nil {
			t.Fatal(err)
		}
		full := agentSessionFixture("ags_r1", "chat_1", "agt_a", "tok_1")
		full.ResumedFrom, full.ResumeMode, full.WorktreeKey = "ags_prev", routing.AgentResumeState, "ags_first"
		full.StateDir, full.StateClean = "/home/node/.codex", false
		if got, err := s.CreateAgentSession(ctx, full); err != nil || !reflect.DeepEqual(got, full) {
			t.Fatalf("create = %+v, %v; want %+v", got, err, full)
		}
		full.ResumeMode, full.StateClean = routing.AgentResumeLoadFailed, true
		full.ResumedFrom, full.WorktreeKey, full.StateDir = "ags_prev2", "ags_second", "/home/node/.x"
		if err := s.UpdateAgentSession(ctx, full); err != nil {
			t.Fatal(err)
		}
		if got, err := s.AgentSessionByID(ctx, "ags_r1"); err != nil || !reflect.DeepEqual(got, full) {
			t.Fatalf("after update = %+v, %v; want %+v", got, err, full)
		}
		plain := agentSessionFixture("ags_r2", "chat_2", "agt_a", "tok_1")
		if got, err := s.CreateAgentSession(ctx, plain); err != nil ||
			got.ResumedFrom != "" || got.ResumeMode != "" || got.WorktreeKey != "" || got.StateDir != "" || got.StateClean {
			t.Fatalf("plain = %+v, %v; want empty resume fields", got, err)
		}
	})
}
