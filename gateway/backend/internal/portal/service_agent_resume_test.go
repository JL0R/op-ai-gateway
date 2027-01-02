// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package portal

import (
	"op-ai-gateway/internal/acphub"
	"op-ai-gateway/internal/auth"
	"op-ai-gateway/internal/routing"
	"testing"
)

const (
	resumePrevID   = "ags_11111111111111111111111111111111"
	resumeFirstID  = "ags_22222222222222222222222222222222"
	resumeStateDir = "/home/node/.codex"
)

// resumeEnv is an agent area env with a chat that has a conversation, a
// template with a state dir and a previous session that owns a live state
// area: the base case of a state resume.
type resumeEnv struct {
	*areaEnv
	tpl   routing.AgentTemplate
	owner auth.Token
	prev  routing.AgentSession
	plan  AgentStartPlan
}

func newResumeEnv(t *testing.T) *resumeEnv {
	t.Helper()
	e, tpl := agentAreaEnv(t)
	tpl.StateDir = resumeStateDir
	if _, err := e.routes.UpdateAgentTemplate(e.ctx, tpl); err != nil {
		t.Fatal(err)
	}
	e.chat("chat_a", "usr_a")
	row, err := e.chats.ChatByID(e.ctx, "chat_a")
	if err != nil {
		t.Fatal(err)
	}
	msgs := transcriptMsgs(t,
		map[string]any{"role": "user", "content": "hello"},
		map[string]any{"role": "assistant", "content": "hi there"},
	)
	if err := e.svc.saveAgentChatDoc(e.ctx, row, acphub.ChatDoc{Messages: msgs}); err != nil {
		t.Fatal(err)
	}
	r := &resumeEnv{areaEnv: e, tpl: tpl, owner: auth.Token{UserID: "usr_a"}}
	r.prev = routing.AgentSession{
		ID: resumePrevID, ChatID: "chat_a", UserID: "usr_a", TemplateID: tpl.ID, ParentTokenID: "tok_1",
		RepoURL: "https://git.example/r.git", RepoRef: "main", ACPSessionID: "acp-1",
		State: routing.AgentStateEnded, EndReason: routing.AgentEndIdle,
		VaultEntryIDs: []string{"v1"}, StateDir: resumeStateDir, StateClean: true,
		CreatedAt: e.now, LastActivityAt: e.now,
	}
	r.plan = AgentStartPlan{
		Template: tpl, UserID: "usr_a", ParentTokenID: "tok_1",
		RepoURL: r.prev.RepoURL, RepoRef: r.prev.RepoRef, VaultEntryIDs: []string{"v1"},
	}
	r.plan.Template.StateDir = resumeStateDir
	if _, _, err := e.svc.ensureAgentStateArea(e.ctx, resumePrevID); err != nil {
		t.Fatal(err)
	}
	return r
}

func (r *resumeEnv) planResume(t *testing.T) AgentResumePlan {
	t.Helper()
	got, err := r.svc.PlanAgentResume(r.ctx, r.owner, "chat_a", r.prev, r.plan)
	if err != nil {
		t.Fatal(err)
	}
	return got
}

func TestPlanAgentResume(t *testing.T) {
	t.Run("base case is state", func(t *testing.T) {
		r := newResumeEnv(t)
		got := r.planResume(t)
		if got.Mode != routing.AgentResumeState || got.ResumedFrom != resumePrevID || got.ACPSessionID != "acp-1" || got.Transcript == "" {
			t.Fatalf("plan = %+v", got)
		}
	})

	fallbacks := map[string]func(r *resumeEnv){
		"no acp session":       func(r *resumeEnv) { r.prev.ACPSessionID = "" },
		"stop not clean":       func(r *resumeEnv) { r.prev.StateClean = false },
		"another template":     func(r *resumeEnv) { r.plan.Template.ID = "agt_other" },
		"another repo url":     func(r *resumeEnv) { r.plan.RepoURL = "https://git.example/other.git" },
		"another repo ref":     func(r *resumeEnv) { r.plan.RepoRef = "dev" },
		"vault entry missing":  func(r *resumeEnv) { r.plan.VaultEntryIDs = nil },
		"template without dir": func(r *resumeEnv) { r.plan.Template.StateDir = "" },
		"state dir moved":      func(r *resumeEnv) { r.plan.Template.StateDir = "/home/node/.claude" },
		"source state dir moved": func(r *resumeEnv) {
			r.prev.StateDir = "/home/node/.claude"
		},
		"no state dir at all": func(r *resumeEnv) {
			r.prev.StateDir, r.plan.Template.StateDir = "", ""
		},
		"storage off":       func(r *resumeEnv) { setStorageModules(t, r.svc, false, false) },
		"container missing": func(r *resumeEnv) { r.plan.Template.ContainerID = "wc_gone" },
		"transcript session does not pass on an older area": func(r *resumeEnv) {
			// prev ended idle with resume_mode transcript; its resumed_from owns
			// a live state area, prev owns none.
			r.prev.ID = "ags_55555555555555555555555555555555"
			r.prev.ResumeMode, r.prev.ResumedFrom = routing.AgentResumeTranscript, resumePrevID
		},
		"parent locked": func(r *resumeEnv) { r.prev.EndReason = routing.AgentEndParentLocked },
		"load failed": func(r *resumeEnv) {
			r.prev.State, r.prev.EndReason, r.prev.ResumeMode = routing.AgentStateFailed, "", routing.AgentResumeLoadFailed
		},
		"failed fresh": func(r *resumeEnv) { r.prev.State, r.prev.EndReason = routing.AgentStateFailed, "" },
		"no area_sync": func(r *resumeEnv) {
			r.svc.agentFeatures = fakeAgentFeatures{"srv_files": {AgentFeatureStorageRole, AgentFeatureAreaStore, AgentFeatureAreaExclusive}}
		},
		"files off":      func(r *resumeEnv) { setFilesSetting(t, r.svc, filesEnabledKey, "false") },
		"no state area":  func(r *resumeEnv) { r.prev.ID = "ags_33333333333333333333333333333333" },
		"area_sync gone": func(r *resumeEnv) { r.svc.agentFeatures = nil },
	}
	for name, mutate := range fallbacks {
		t.Run(name, func(t *testing.T) {
			r := newResumeEnv(t)
			mutate(r)
			got := r.planResume(t)
			if got.Mode != routing.AgentResumeTranscript || got.ResumedFrom != r.prev.ID || got.ACPSessionID != "" || got.Transcript == "" {
				t.Fatalf("plan = %+v, want transcript from %s", got, r.prev.ID)
			}
		})
	}

	t.Run("empty chat is none", func(t *testing.T) {
		r := newResumeEnv(t)
		row, _ := r.chats.ChatByID(r.ctx, "chat_a")
		if err := r.svc.saveAgentChatDoc(r.ctx, row, acphub.ChatDoc{Messages: nil}); err != nil {
			t.Fatal(err)
		}
		r.prev.StateClean = false
		got := r.planResume(t)
		if got.Mode != routing.AgentResumeNone || got.Transcript != "" || got.ResumedFrom != resumePrevID {
			t.Fatalf("plan = %+v", got)
		}
	})

	t.Run("extra vault entry and token change keep state", func(t *testing.T) {
		r := newResumeEnv(t)
		r.plan.VaultEntryIDs = []string{"v1", "v2"}
		r.plan.ParentTokenID = "tok_2"
		if got := r.planResume(t); got.Mode != routing.AgentResumeState {
			t.Fatalf("plan = %+v", got)
		}
	})

	t.Run("failed state resume before hand-over follows resumed_from", func(t *testing.T) {
		r := newResumeEnv(t)
		// The state area still belongs to the first session; the bound one failed
		// before it took the area over.
		r.prev = routing.AgentSession{
			ID: "ags_44444444444444444444444444444444", ChatID: "chat_a", UserID: "usr_a", TemplateID: r.tpl.ID,
			RepoURL: r.prev.RepoURL, RepoRef: r.prev.RepoRef, ACPSessionID: "acp-1", State: routing.AgentStateFailed,
			ResumedFrom: resumePrevID, ResumeMode: routing.AgentResumeState, VaultEntryIDs: []string{"v1"},
			StateDir: resumeStateDir, StateClean: true, CreatedAt: r.now, LastActivityAt: r.now,
		}
		got := r.planResume(t)
		if got.Mode != routing.AgentResumeState || got.ResumedFrom != resumePrevID {
			t.Fatalf("plan = %+v, want state from the first session", got)
		}
	})
}

func TestPlanAgentResumeWorktreeKey(t *testing.T) {
	t.Run("inherited", func(t *testing.T) {
		r := newResumeEnv(t)
		r.prev.WorktreeKey = "ags_root"
		if got := r.planResume(t); got.WorktreeKey != "ags_root" {
			t.Fatalf("key = %q", got.WorktreeKey)
		}
	})
	t.Run("own id when prev has no key", func(t *testing.T) {
		r := newResumeEnv(t)
		if got := r.planResume(t); got.WorktreeKey != resumePrevID {
			t.Fatalf("key = %q", got.WorktreeKey)
		}
	})
	t.Run("not for another repo url", func(t *testing.T) {
		r := newResumeEnv(t)
		r.plan.RepoURL = "https://git.example/other.git"
		if got := r.planResume(t); got.WorktreeKey != "" {
			t.Fatalf("key = %q", got.WorktreeKey)
		}
	})
	t.Run("not for another ref", func(t *testing.T) {
		r := newResumeEnv(t)
		r.plan.RepoRef = "dev"
		if got := r.planResume(t); got.WorktreeKey != "" {
			t.Fatalf("key = %q", got.WorktreeKey)
		}
	})
	t.Run("not without a repo", func(t *testing.T) {
		r := newResumeEnv(t)
		r.prev.RepoURL, r.plan.RepoURL = "", ""
		if got := r.planResume(t); got.WorktreeKey != "" {
			t.Fatalf("key = %q", got.WorktreeKey)
		}
	})
	t.Run("not while prev holds area keys", func(t *testing.T) {
		r := newResumeEnv(t)
		if _, err := r.routes.CreateAgentSession(r.ctx, r.prev); err != nil {
			t.Fatal(err)
		}
		if _, err := r.svc.AgentSessionAreas(r.ctx, r.prev); err != nil {
			t.Fatal(err)
		}
		if got := r.planResume(t); got.WorktreeKey != "" {
			t.Fatalf("key = %q", got.WorktreeKey)
		}
	})
}

func TestAgentResumeSource(t *testing.T) {
	cases := []struct {
		name string
		sess routing.AgentSession
		want bool
	}{
		{"idle", routing.AgentSession{State: routing.AgentStateEnded, EndReason: routing.AgentEndIdle}, true},
		{"max duration", routing.AgentSession{State: routing.AgentStateEnded, EndReason: routing.AgentEndMaxDuration}, true},
		{"user stopped", routing.AgentSession{State: routing.AgentStateEnded, EndReason: routing.AgentEndUserStopped}, true},
		{"parent locked", routing.AgentSession{State: routing.AgentStateEnded, EndReason: routing.AgentEndParentLocked}, false},
		{"failed state resume", routing.AgentSession{State: routing.AgentStateFailed, ResumeMode: routing.AgentResumeState}, true},
		{"failed load", routing.AgentSession{State: routing.AgentStateFailed, ResumeMode: routing.AgentResumeLoadFailed}, false},
		{"failed fresh", routing.AgentSession{State: routing.AgentStateFailed}, false},
		{"ready", routing.AgentSession{State: routing.AgentStateReady}, false},
	}
	for _, c := range cases {
		if got := agentResumeSource(c.sess); got != c.want {
			t.Errorf("%s: %v, want %v", c.name, got, c.want)
		}
	}
}
