// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package gateway

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"op-ai-gateway/internal/portal"
	"op-ai-gateway/internal/routing"
	"slices"
	"testing"
	"time"
)

// areaHubPortal is the slice of the portal the hub's Env, its area revoke and the
// member-removed hook use.
type areaHubPortal struct {
	portal.API
	areas      []portal.InstanceAreaDTO
	workspace  []bool
	revoked    []string
	memberSess []string
}

func (p *areaHubPortal) AgentSessionAreas(context.Context, routing.AgentSession) ([]portal.InstanceAreaDTO, error) {
	return p.areas, nil
}

func (p *areaHubPortal) AgentInstanceEnv(_ context.Context, _ routing.AgentSession, _, _ string, areas []portal.InstanceAreaDTO) (map[string]string, error) {
	workspace := len(areas) > 0
	p.workspace = append(p.workspace, workspace)
	env := map[string]string{}
	if workspace {
		env[portal.EnvWorkspaceDir] = portal.AgentWorkspaceDir
	}
	return env, nil
}

func (p *areaHubPortal) RevokeAgentSessionAreas(_ context.Context, sessionID string) error {
	p.revoked = append(p.revoked, sessionID)
	return nil
}

func (p *areaHubPortal) ProjectMemberAgentSessions(context.Context, string, string) ([]string, error) {
	return p.memberSess, nil
}

// TestAgentHubEnvSendsAreasWithTheWorkspace: a session with areas gets them encoded for
// X-OP-Instance-Areas and OP_WORKSPACE_DIR in its environment; without areas neither.
func TestAgentHubEnvSendsAreasWithTheWorkspace(t *testing.T) {
	p := &areaHubPortal{}
	s := &Server{Portal: p}
	sess := routing.AgentSession{ID: "ags_1", ChatID: "chat_1"}

	spec, err := agentHubEnv{s: s}.InstanceEnv(context.Background(), sess, "tok")
	if err != nil || spec.Areas != "" || spec.Env[portal.EnvWorkspaceDir] != "" {
		t.Fatalf("without areas: %+v, %v", spec, err)
	}

	p.areas = []portal.InstanceAreaDTO{{Root: "/me", AreaID: "far_1", Access: "rw", Secret: "s3cret"}}
	spec, err = agentHubEnv{s: s}.InstanceEnv(context.Background(), sess, "tok")
	if err != nil || spec.Env[portal.EnvWorkspaceDir] != "/workspace" {
		t.Fatalf("with areas: %+v, %v", spec, err)
	}
	raw, err := base64.StdEncoding.DecodeString(spec.Areas)
	var got []portal.InstanceAreaDTO
	if err != nil || json.Unmarshal(raw, &got) != nil || len(got) != 1 || got[0].AreaID != "far_1" || got[0].Secret != "s3cret" {
		t.Fatalf("areas header decodes to %+v, %v", got, err)
	}
	if !slices.Equal(p.workspace, []bool{false, true}) {
		t.Fatalf("workspace flags %v", p.workspace)
	}
	// The hub's end-of-session hook is the portal's revoke.
	if err := s.newAgentHubDeps().RevokeAreas(context.Background(), "ags_1"); err != nil || !slices.Equal(p.revoked, []string{"ags_1"}) {
		t.Fatalf("revoke = %v, calls %v", err, p.revoked)
	}
}

// TestEndProjectMemberAgentSessionsStopsThem: the project member hook stops each of the
// member's sessions in the project with the hook's reason (member_removed, role_changed),
// and the hub takes both.
func TestEndProjectMemberAgentSessionsStopsThem(t *testing.T) {
	// Without a hub the hook does nothing.
	(&Server{Portal: &areaHubPortal{memberSess: []string{"ags_a"}}}).EndProjectMemberAgentSessions(context.Background(), "fpr_1", "usr_b", routing.AgentEndMemberRemoved)

	var stopped []string
	list := func(_ context.Context, projectID, userID string) ([]string, error) {
		if projectID != "fpr_1" || userID != "usr_b" {
			t.Fatalf("listed %s/%s", projectID, userID)
		}
		return []string{"ags_a", "ags_b"}, nil
	}
	stop := func(id, reason string) { stopped = append(stopped, id+" "+reason) }
	endProjectMemberAgentSessions(context.Background(), list, stop, "fpr_1", "usr_b", routing.AgentEndMemberRemoved)
	endProjectMemberAgentSessions(context.Background(), list, stop, "fpr_1", "usr_b", routing.AgentEndRoleChanged)
	if !slices.Equal(stopped, []string{"ags_a member_removed", "ags_b member_removed", "ags_a role_changed", "ags_b role_changed"}) {
		t.Fatalf("stopped %v", stopped)
	}

	// A partial list (a row failed) is still acted on.
	stopped = nil
	partial := func(context.Context, string, string) ([]string, error) {
		return []string{"ags_a"}, errors.New("row lookup failed")
	}
	endProjectMemberAgentSessions(context.Background(), partial, stop, "fpr_1", "usr_b", routing.AgentEndMemberRemoved)
	if !slices.Equal(stopped, []string{"ags_a member_removed"}) {
		t.Fatalf("partial list stopped %v", stopped)
	}

	x := newAgentChatEnv(t)
	for _, reason := range []string{routing.AgentEndMemberRemoved, routing.AgentEndRoleChanged} {
		chatID := x.newChat(t, x.owner)
		x.startRun(t, chatID, "hello agent", x.firstSettings())
		x.waitTurnDone(t, chatID, "done: hello agent")
		st := x.chatSettings(t, chatID)
		x.srv.stopAgentSessionAsync(st.AgentSessionID, reason)
		deadline := time.Now().Add(10 * time.Second)
		for {
			sess := x.session(t, st.AgentSessionID)
			if sess.State == routing.AgentStateEnded {
				if sess.EndReason != reason {
					t.Fatalf("end reason %q, want %q", sess.EndReason, reason)
				}
				break
			}
			if time.Now().After(deadline) {
				t.Fatalf("session not ended: %+v", sess)
			}
			time.Sleep(10 * time.Millisecond)
		}
	}
}
