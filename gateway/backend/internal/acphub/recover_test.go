// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package acphub

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"op-ai-gateway/internal/acp"
	"op-ai-gateway/internal/routing"
	"testing"
	"time"
)

const testStateDir = "/home/node/.codex"

// stateFixture is an eofFixture whose template has a state_dir (unless
// stateDir is "") and whose sessions keep their state in a state area as far
// as Deps.StateArea is concerned (hasState). The environment counts its
// builds, so a re-created instance shows as a build.
func stateFixture(t *testing.T, stateDir string, hasState bool, edits ...func(*routing.AgentTemplate)) (*fixture, *countingEnv) {
	t.Helper()
	f := eofFixture(t, func(tpl *routing.AgentTemplate) {
		tpl.StateDir = stateDir
		for _, edit := range edits {
			edit(tpl)
		}
	})
	env := &countingEnv{}
	f.hub.d.Env = env
	f.hub.d.StateArea = func(_ context.Context, _, dir string) (bool, error) {
		if dir != stateDir {
			t.Errorf("state area asked for state dir %q, want the start's %q", dir, stateDir)
		}
		return hasState, nil
	}
	return f, env
}

// forgetInstances makes the fake router lose every instance, as a restarted
// ServerAgent's adoption removes them: the next dial must create one, so a
// lazy spec is built.
func (r *fakeRelay) forgetInstances() {
	r.mu.Lock()
	defer r.mu.Unlock()
	clear(r.byKey)
}

// wantReloaded waits for the redial that re-creates the instance (a dial
// whose lazy spec was built) and the session/load of the stored agent
// session over it, and checks that the session is ready again, not ended,
// with its run token and the frontend still attached.
func (f *fixture) wantReloaded(s routing.AgentSession, fe *testFrontend, env *countingEnv, boot string) {
	f.t.Helper()
	a2 := recv(f.t, f.relay.dialed, "the redial that re-creates the instance")
	f.waitState(s.ID, routing.AgentStateReady)
	var load acp.LoadSessionRequest
	if err := json.Unmarshal(a2.call(f.t, acp.MethodSessionLoad), &load); err != nil || load.SessionID != "acp-1" || load.CWD != workspaceCWD {
		f.t.Fatalf("load %+v %v", load, err)
	}
	if n := env.calls.Load(); n != 2 {
		f.t.Fatalf("%d environment builds, want 2 (the start and the re-created instance)", n)
	}
	noMoreEnds(f.t, fe)
	if row := f.row(s.ID); row.State != routing.AgentStateReady || row.EndReason != "" || row.EndedAt != nil {
		f.t.Fatalf("row %+v, want ready", row)
	}
	if f.tokens.isRevoked(s.ID) || len(f.relay.stopped()) != 0 {
		f.t.Fatalf("token revoked (%v) or instance stopped (%v)", f.tokens.isRevoked(s.ID), f.relay.stopped())
	}
	sess, _ := f.hub.lookup(s.ID)
	var got string
	_ = sess.call(context.Background(), func() error { got = sess.relayBootID; return nil })
	if got != boot {
		f.t.Fatalf("relay boot id %q, want the new process %q", got, boot)
	}
	if err := f.hub.Prompt(f.ctx, s.ID, fe.ID(), nil); err != nil {
		f.t.Fatal(err)
	}
	fe.next(f.t, kind(EventTurnEnd))
}

// A ServerAgent restart (the probe answers with another boot id) no longer ends a
// session whose template has a state_dir and which keeps its state in a state area:
// the hub dials the relay again, the router of the new process creates the instance
// with the same environment and areas (the lazy spec is built), and session/load
// reloads the agent session as after a gateway restart.
func TestSessionSurvivesAgentRestartWithStateArea(t *testing.T) {
	f, env := stateFixture(t, testStateDir, true)
	f.relay.bootFor = func(n int) string {
		if n == 1 {
			return bootA
		}
		return bootB
	}
	f.relay.setTails(tailAnswer{tail: Tail{BootID: bootB}, err: ErrInstanceGone})
	f.relay.script = func(n int) agentScript {
		if n == 1 {
			return agentScript{}
		}
		return agentScript{replay: 2}
	}
	s, a, fe := f.attached()
	f.relay.forgetInstances()
	a.kill()
	f.waitState(s.ID, routing.AgentStateStarting)
	f.clock.WaitWaiter(t, recoverBackoffFirst)
	f.clock.Advance(recoverBackoffFirst)
	f.wantReloaded(s, fe, env, bootB)
}

// Without a state_dir a ServerAgent restart still ends the session instance_lost,
// even if a state area were there; with a state_dir but no state area (the server's
// agent has no area_sync) it does too. Nothing is dialed again.
func TestSessionWithoutStateDirStillEndsInstanceLost(t *testing.T) {
	for _, tc := range []struct {
		name     string
		stateDir string
		hasState bool
	}{
		{"no state dir", "", true},
		{"no state area", testStateDir, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f, _ := stateFixture(t, tc.stateDir, tc.hasState)
			f.relay.setTails(tailAnswer{tail: Tail{BootID: bootB}, err: ErrInstanceGone})
			s, a, fe := f.attached()
			a.kill()
			f.wantEnd(fe, s.ID, routing.AgentEndInstanceLost, "")
			f.relay.mu.Lock()
			dials := f.relay.dials
			f.relay.mu.Unlock()
			if dials != 1 {
				t.Fatalf("%d dials, want no redial", dials)
			}
		})
	}
}

// A restart found during a live recovery (the router was unreachable at the EOF, then
// answers with another boot id) re-creates the instance of a session with a state
// area too, instead of ending it instance_lost.
func TestStateAreaSessionRecoversARestartFoundLater(t *testing.T) {
	f, env := stateFixture(t, testStateDir, true)
	f.relay.bootFor = func(n int) string {
		if n == 1 {
			return bootA
		}
		return bootB
	}
	s, fe := enterRecovery(t, f, tailAnswer{tail: Tail{BootID: bootB}, err: ErrInstanceGone})
	f.relay.forgetInstances()
	f.clock.WaitWaiter(t, recoverBackoffFirst)
	f.clock.Advance(recoverBackoffFirst)
	f.wantReloaded(s, fe, env, bootB)
}

// A spec-hash change drops the definition's instances: a session with a state area is
// not ended. Its relay EOF follows (the same process removed the instance), and instead
// of instance_crashed the instance is re-created with the new spec and the session
// reloaded. A session without a state_dir on the same definition ends instance_lost at
// once, before the EOF.
func TestDroppedInstanceRecoversWithStateArea(t *testing.T) {
	f, env := stateFixture(t, testStateDir, true)
	f.relay.setTails(tailAnswer{tail: Tail{BootID: bootA}, err: ErrInstanceGone})
	f.relay.script = func(n int) agentScript {
		if n == 1 {
			return agentScript{}
		}
		return agentScript{replay: 1}
	}
	s, a, fe := f.attached()
	if n := f.hub.DropContainerInstances("wc_1"); n != 1 {
		t.Fatalf("DropContainerInstances = %d, want 1", n)
	}
	f.relay.forgetInstances()
	a.kill()
	f.waitState(s.ID, routing.AgentStateStarting)
	f.clock.WaitWaiter(t, recoverBackoffFirst)
	f.clock.Advance(recoverBackoffFirst)
	f.wantReloaded(s, fe, env, bootA)

	// The recovery cleared the drop: a later crash of the instance is a crash again.
	sess, _ := f.hub.lookup(s.ID)
	if sess.instanceDropped() {
		t.Fatal("the drop mark outlived the recovery")
	}
}

func TestDroppedInstanceWithoutStateDirEndsInstanceLost(t *testing.T) {
	f, _ := stateFixture(t, "", true)
	s, _, fe := f.attached()
	if n := f.hub.DropContainerInstances("wc_1"); n != 1 {
		t.Fatalf("DropContainerInstances = %d, want 1", n)
	}
	f.wantEnd(fe, s.ID, routing.AgentEndInstanceLost, "")
	if n := f.hub.DropContainerInstances("wc_2"); n != 0 {
		t.Fatalf("another definition: %d", n)
	}
}

// A state area another live run holds refuses the instance's start: the session ends
// agent_error with that reason instead of a generic unreachable instance.
func TestStateAreaLeasedFailsTheStart(t *testing.T) {
	f, _ := stateFixture(t, testStateDir, true)
	f.relay.mu.Lock()
	f.relay.dialErr = fmt.Errorf("%w: area_leased", ErrStateAreaLeased)
	f.relay.mu.Unlock()
	_, err := f.hub.Start(f.ctx, f.startReq())
	var se *StartError
	if !errors.As(err, &se) || se.EndReason != routing.AgentEndAgentError || se.Detail != detailStateAreaLeased {
		t.Fatalf("Start = %v, want agent_error %q", err, detailStateAreaLeased)
	}
}

// A live recovery whose probe found the instance running but whose redial reaches
// another agent process (the ServerAgent restarted between the probe and the dial):
// with a state area that dial already made the new router create the instance from
// the lazy spec, so the session is reloaded over it; without one it ends
// instance_lost as before.
func TestLiveRecoveryRedialToANewProcess(t *testing.T) {
	for _, tc := range []struct {
		name     string
		stateDir string
	}{{"state area", testStateDir}, {"no state dir", ""}} {
		t.Run(tc.name, func(t *testing.T) {
			f, env := stateFixture(t, tc.stateDir, true)
			f.relay.bootFor = func(n int) string {
				if n == 1 {
					return bootA
				}
				return bootB
			}
			s, fe := enterRecovery(t, f, tailAnswer{tail: Tail{BootID: bootA, Live: true}})
			f.relay.forgetInstances()
			f.clock.WaitWaiter(t, recoverBackoffFirst)
			f.clock.Advance(recoverBackoffFirst)
			if tc.stateDir == "" {
				f.wantEnd(fe, s.ID, routing.AgentEndInstanceLost, "")
				return
			}
			f.wantReloaded(s, fe, env, bootB)
		})
	}
}

// A drop mark no relay EOF followed expires: a crash of the instance after
// instanceDropWindow is instance_crashed, not a state area recovery.
func TestDropMarkExpires(t *testing.T) {
	f, _ := stateFixture(t, testStateDir, true)
	f.relay.setTails(tailAnswer{tail: Tail{Text: "fatal: out of memory\n", BootID: bootA}})
	s, a, fe := f.attached()
	if n := f.hub.DropContainerInstances("wc_1"); n != 1 {
		t.Fatalf("DropContainerInstances = %d, want 1", n)
	}
	sess, _ := f.hub.lookup(s.ID)
	if !sess.instanceDropped() {
		t.Fatal("no drop mark")
	}
	f.clock.Advance(instanceDropWindow)
	if sess.instanceDropped() {
		t.Fatal("the drop mark outlived its window")
	}
	a.kill()
	f.wantEnd(fe, s.ID, routing.AgentEndInstanceCrashed, "fatal: out of memory")
}

// A state area still leased (the old run's lease not run out yet, another run of the
// session) refuses the re-created instance: the recovery keeps trying with its backoff
// and, when the window passes, ends the session instance_lost as any recovery does.
func TestStateRecoveryRetriesALeasedStateArea(t *testing.T) {
	f, _ := stateFixture(t, testStateDir, true, func(tpl *routing.AgentTemplate) { tpl.IdleTimeoutSeconds = 10 })
	f.relay.setTails(tailAnswer{tail: Tail{BootID: bootB}, err: ErrInstanceGone})
	s, a, fe := f.attached()
	recv(t, f.relay.dialTries, "the start's dial")
	f.relay.mu.Lock()
	f.relay.dialErr = fmt.Errorf("%w: area_leased", ErrStateAreaLeased)
	f.relay.mu.Unlock()
	f.relay.forgetInstances()
	a.kill()
	f.waitState(s.ID, routing.AgentStateStarting)
	for _, step := range []time.Duration{2 * time.Second, 4 * time.Second, 4 * time.Second} {
		f.clock.WaitWaiter(t, step)
		f.clock.Advance(step)
		recv(t, f.relay.dialTries, "a redial refused as leased")
	}
	f.wantEnd(fe, s.ID, routing.AgentEndInstanceLost, detailNotBack)
}
