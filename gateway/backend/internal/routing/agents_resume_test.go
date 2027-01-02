// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package routing

import "testing"

func TestAgentSessionEffectiveWorktreeKey(t *testing.T) {
	if got := (AgentSession{ID: "ags_1"}).EffectiveWorktreeKey(); got != "ags_1" {
		t.Fatalf("empty key = %q, want the session id", got)
	}
	if got := (AgentSession{ID: "ags_2", WorktreeKey: "ags_1"}).EffectiveWorktreeKey(); got != "ags_1" {
		t.Fatalf("set key = %q, want ags_1", got)
	}
}

func TestAgentEndResumable(t *testing.T) {
	for _, r := range []string{AgentEndIdle, AgentEndMaxDuration, AgentEndUserStopped} {
		if !AgentEndResumable(r) {
			t.Errorf("%q should be resumable", r)
		}
	}
	for _, r := range []string{AgentEndParentLocked, AgentEndInstanceCrashed, AgentEndTaskDone, ""} {
		if AgentEndResumable(r) {
			t.Errorf("%q should not be resumable", r)
		}
	}
}
