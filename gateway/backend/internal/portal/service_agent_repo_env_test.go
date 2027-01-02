// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package portal

import (
	"op-ai-gateway/internal/routing"
	"testing"
)

func TestAgentEnvSetsRepoDirsWithAreas(t *testing.T) {
	me := []InstanceAreaDTO{{Root: "/me", Access: "rw"}}
	got := agentRepoEnv("ags_1", "https://git.example/acme/app.git", me)
	want := map[string]string{
		EnvRepoDir:     "/workspace/me/repos/app",
		EnvWorktreeDir: "/workspace/me/repos/app/.worktrees/ags_1",
		EnvBranch:      "op/ags_1",
	}
	for k, v := range want {
		if got[k] != v {
			t.Errorf("%s = %q, want %q", k, got[k], v)
		}
	}
	project := []InstanceAreaDTO{{Root: "/me", Access: "rw"}, {Root: "/project/Alpha", Access: "rw"}, {Root: "/project/Alpha/chat", Access: "rw"}}
	got = agentRepoEnv("ags_2", "https://git.example/acme/app.git", project)
	if got[EnvRepoDir] != "/workspace/project/Alpha/repos/app" {
		t.Errorf("project repo dir = %q", got[EnvRepoDir])
	}
}

func TestAgentEnvUnchangedWithoutAreas(t *testing.T) {
	url := "https://git.example/acme/app.git"
	cases := map[string][]InstanceAreaDTO{
		"no areas":           nil,
		"read-only me":       {{Root: "/me", Access: "ro"}},
		"reader of project":  {{Root: "/me", Access: "rw"}, {Root: "/project/Alpha", Access: "ro"}, {Root: "/project/Alpha/chat", Access: "rw"}},
		"no owner all root":  {{Root: "/chat", Access: "rw"}},
		"project root only":  {{Root: "/project/Alpha", Access: "rw"}},
		"project w/o all rt": {{Root: "/me", Access: "rw"}, {Root: "/project/Alpha/chat", Access: "rw"}},
	}
	for name, areas := range cases {
		if got := agentRepoEnv("ags_1", url, areas); got != nil {
			t.Errorf("%s: got %v, want none", name, got)
		}
	}
	if got := agentRepoEnv("ags_1", "", []InstanceAreaDTO{{Root: "/me", Access: "rw"}}); got != nil {
		t.Errorf("no repo: got %v", got)
	}
}

func TestRepoDirNameIsSanitized(t *testing.T) {
	cases := map[string]string{
		"https://u:p@git.example/acme/app.git?x=1": "app",
		"https://git.example/acme/app/":            "app",
		"https://git.example/acme/..":              "repo",
		"https://git.example/acme/.git":            "repo",
		"https://git.example/":                     "repo",
		"https://git.example/acme/a%2Fb.git":       "b",
	}
	for in, want := range cases {
		if got := repoDirName(in); got != want {
			t.Errorf("repoDirName(%q) = %q, want %q", in, got, want)
		}
	}
}

// TestAgentRepoEnvInheritedKey: a resumed session works in the worktree and
// on the branch of the session it resumes, named by the inherited key.
func TestAgentRepoEnvInheritedKey(t *testing.T) {
	me := []InstanceAreaDTO{{Root: "/me", Access: "rw"}}
	resumed := routing.AgentSession{ID: "ags_2", WorktreeKey: "ags_1"}
	got := agentRepoEnv(resumed.EffectiveWorktreeKey(), "https://git.example/acme/app.git", me)
	if got[EnvWorktreeDir] != "/workspace/me/repos/app/.worktrees/ags_1" || got[EnvBranch] != "op/ags_1" {
		t.Errorf("env = %v, want the worktree and branch of ags_1", got)
	}
}

// TestAgentInstanceEnvResumedUsesSourceWorktree: the instance env of a resumed
// session names the worktree and branch of the inherited key, not its own id.
func TestAgentInstanceEnvResumedUsesSourceWorktree(t *testing.T) {
	x := newVaultFixture(t)
	resumed := x.sess
	resumed.ID, resumed.WorktreeKey = "ags_resumed", x.sess.ID
	resumed.RepoURL, resumed.RepoRef = "https://git.example/acme/app.git", "main"
	env, err := x.s.AgentInstanceEnv(x.ctx, resumed, "run-token", "http://gw.example.test:8080", []InstanceAreaDTO{{Root: "/me", Access: "rw"}})
	if err != nil {
		t.Fatal(err)
	}
	if want := "/workspace/me/repos/app/.worktrees/" + x.sess.ID; env[EnvWorktreeDir] != want {
		t.Errorf("%s = %q, want %q", EnvWorktreeDir, env[EnvWorktreeDir], want)
	}
	if want := "op/" + x.sess.ID; env[EnvBranch] != want {
		t.Errorf("%s = %q, want %q", EnvBranch, env[EnvBranch], want)
	}
	if env[EnvSessionID] != "ags_resumed" {
		t.Errorf("%s = %q, want the resumed session's own id", EnvSessionID, env[EnvSessionID])
	}
}
