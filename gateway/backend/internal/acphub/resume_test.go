// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package acphub

import (
	"errors"
	"op-ai-gateway/internal/routing"
	"testing"
)

// TestEndSetsStateCleanOnRemovedStop: a stop the router answered by removing the instance
// (its final push done) marks the ended row's state clean.
func TestEndSetsStateCleanOnRemovedStop(t *testing.T) {
	f := newFixture(t, nil)
	s, _ := f.start()
	if err := f.hub.Stop(f.ctx, s.ID, routing.AgentEndUserStopped); err != nil {
		t.Fatal(err)
	}
	if !f.row(s.ID).StateClean {
		t.Fatal("StateClean = false after a removed stop")
	}
}

// TestEndNotCleanOnNotFoundStop: a router that no longer knew the instance says nothing
// about its saved state.
func TestEndNotCleanOnNotFoundStop(t *testing.T) {
	f := newFixture(t, nil)
	f.relay.setStopResult(StopNotFound)
	s, _ := f.start()
	if err := f.hub.Stop(f.ctx, s.ID, routing.AgentEndUserStopped); err != nil {
		t.Fatal(err)
	}
	if f.row(s.ID).StateClean {
		t.Fatal("StateClean = true after a not-found stop")
	}
}

// TestEndNotCleanOnFailedStop: an unconfirmed stop leaves the state not clean.
func TestEndNotCleanOnFailedStop(t *testing.T) {
	shortStopTimeout(t)
	f := newFixture(t, nil)
	f.relay.setStop(errors.New("router unreachable"), false)
	s, _ := f.start()
	if err := f.hub.Stop(f.ctx, s.ID, routing.AgentEndUserStopped); err != nil {
		t.Fatal(err)
	}
	if f.row(s.ID).StateClean {
		t.Fatal("StateClean = true after a failed stop")
	}
}

// TestStateResumeWithoutDialInheritsClean: a state resume that never opened a relay left
// the handed-over state untouched, so it is clean although no stop removed anything.
func TestStateResumeWithoutDialInheritsClean(t *testing.T) {
	f := newFixture(t, func(tpl *routing.AgentTemplate) { tpl.StateDir = "/state" })
	f.relay.dialErr = errors.New("no route")
	req := f.startReq()
	req.Resume = ResumeSpec{Mode: routing.AgentResumeState, ResumedFrom: "ags_old", ACPSessionID: "acp-old"}
	f.relay.setStopResult(StopNotFound)
	if _, err := f.hub.Start(f.ctx, req); err == nil {
		t.Fatal("start succeeded without a relay")
	}
	rows, err := f.store.AgentSessionsByUser(f.ctx, "usr_1")
	if err != nil || len(rows) != 1 {
		t.Fatalf("rows = %v, %v", rows, err)
	}
	if !rows[0].StateClean {
		t.Fatal("StateClean = false for a state resume that never dialed")
	}

	// The same failed start as a fresh one is not clean.
	req.Resume = ResumeSpec{}
	if _, err := f.hub.Start(f.ctx, req); err == nil {
		t.Fatal("start succeeded without a relay")
	}
	rows, _ = f.store.AgentSessionsByUser(f.ctx, "usr_1")
	for _, r := range rows {
		if r.ResumeMode == "" && r.StateClean {
			t.Fatal("a fresh session that never dialed is clean")
		}
	}
}

// TestLaunchStoresResumeFields: Launch copies the resume input and the template's state
// directory onto the new row; a state resume takes the ended session's ACP session id.
func TestLaunchStoresResumeFields(t *testing.T) {
	f := newFixture(t, func(tpl *routing.AgentTemplate) { tpl.StateDir = "/state" })
	req := f.startReq()
	req.Resume = ResumeSpec{Mode: routing.AgentResumeState, ResumedFrom: "ags_old", ACPSessionID: "acp-old", WorktreeKey: "ags_first", Transcript: "text"}
	row, _, err := f.hub.Launch(f.ctx, req)
	if err != nil {
		t.Fatal(err)
	}
	if row.ResumedFrom != "ags_old" || row.ResumeMode != routing.AgentResumeState || row.WorktreeKey != "ags_first" ||
		row.StateDir != "/state" || row.ACPSessionID != "acp-old" {
		t.Fatalf("row = %+v", row)
	}

	req.Resume = ResumeSpec{Mode: routing.AgentResumeTranscript, ResumedFrom: "ags_old", ACPSessionID: "acp-old", Transcript: "text"}
	row, _, err = f.hub.Launch(f.ctx, req)
	if err != nil {
		t.Fatal(err)
	}
	if row.ResumeMode != routing.AgentResumeTranscript || row.ACPSessionID != "" || row.StateDir != "/state" {
		t.Fatalf("transcript row = %+v", row)
	}

	req.Resume = ResumeSpec{}
	row, _, err = f.hub.Launch(f.ctx, req)
	if err != nil {
		t.Fatal(err)
	}
	if row.ResumedFrom != "" || row.ResumeMode != "" || row.StateDir != "/state" {
		t.Fatalf("fresh row = %+v", row)
	}
}
