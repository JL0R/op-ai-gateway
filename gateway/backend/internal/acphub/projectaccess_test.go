// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package acphub

import (
	"context"
	"errors"
	"op-ai-gateway/internal/routing"
	"testing"
	"time"
)

// TestProjectAccessSweepEndsSessionsWithTheListedReason: the sweep ends a live session
// whose user lost the project access with the reason the portal names (the retry of a
// member hook that did not end it), leaves the other live sessions alone, and skips ids
// that are not live here and reasons a caller may not give.
func TestProjectAccessSweepEndsSessionsWithTheListedReason(t *testing.T) {
	f := newFixture(t, nil)
	removed, _ := f.start()
	demoted, _ := f.start()
	kept, _ := f.start()
	f.hub.d.ProjectAccessLost = func(context.Context) (map[string]string, error) {
		return map[string]string{
			removed.ID:    routing.AgentEndMemberRemoved,
			demoted.ID:    routing.AgentEndRoleChanged,
			"ags_unknown": routing.AgentEndMemberRemoved,
			kept.ID:       routing.AgentEndAgentError, // not a Stop reason: ignored
		}, nil
	}
	f.hub.sweepProjectAccess(f.ctx)
	waitRowEnded(t, f, removed.ID)
	waitRowEnded(t, f, demoted.ID)
	if row := f.row(removed.ID); row.EndReason != routing.AgentEndMemberRemoved {
		t.Fatalf("removed member's session ended %q, want member_removed", row.EndReason)
	}
	if row := f.row(demoted.ID); row.EndReason != routing.AgentEndRoleChanged {
		t.Fatalf("demoted member's session ended %q, want role_changed", row.EndReason)
	}
	if row := f.row(kept.ID); row.State != routing.AgentStateReady {
		t.Fatalf("an unlisted session is %q, want ready", row.State)
	}
}

// waitRowEnded waits until the stored row of session id is ended (the ends run on the
// sessions' goroutines in any order).
func waitRowEnded(t *testing.T, f *fixture, id string) {
	t.Helper()
	deadline := time.Now().Add(testWait)
	for f.row(id).State != routing.AgentStateEnded {
		if time.Now().After(deadline) {
			t.Fatalf("session %s never ended", id)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// TestSweepProjectAccessEndsPartialResult: a lookup that failed for one row still
// returns the rows that were decided; the sweep ends those sessions and logs the error.
func TestSweepProjectAccessEndsPartialResult(t *testing.T) {
	f := newFixture(t, nil)
	removed, _ := f.start()
	f.hub.d.ProjectAccessLost = func(context.Context) (map[string]string, error) {
		return map[string]string{removed.ID: routing.AgentEndMemberRemoved}, errors.New("row lookup failed")
	}
	f.hub.sweepProjectAccess(f.ctx)
	waitRowEnded(t, f, removed.ID)
	if row := f.row(removed.ID); row.EndReason != routing.AgentEndMemberRemoved {
		t.Fatalf("session ended %q, want member_removed", row.EndReason)
	}
}
