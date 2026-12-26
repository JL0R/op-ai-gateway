// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package acphub

import (
	"context"
	"errors"
	"op-ai-gateway/internal/routing"
	"slices"
	"sync"
	"testing"
	"time"
)

// revokeLog records RevokeAreas calls and serves AreaKeySessions from the ids not
// revoked yet (the keys a session still holds).
type revokeLog struct {
	mu      sync.Mutex
	held    []string
	revoked []string
}

func (l *revokeLog) install(h *Hub) {
	h.d.RevokeAreas = func(_ context.Context, id string) error {
		l.mu.Lock()
		defer l.mu.Unlock()
		l.revoked = append(l.revoked, id)
		l.held = slices.DeleteFunc(l.held, func(x string) bool { return x == id })
		return nil
	}
	h.d.AreaKeySessions = func(context.Context) ([]string, error) {
		l.mu.Lock()
		defer l.mu.Unlock()
		return slices.Clone(l.held), nil
	}
}

func (l *revokeLog) hold(id string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.held = append(l.held, id)
}

func (l *revokeLog) calls() []string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return slices.Clone(l.revoked)
}

func shortStopTimeout(t *testing.T) {
	t.Helper()
	prev := instanceStopTimeout
	instanceStopTimeout = 100 * time.Millisecond
	t.Cleanup(func() { instanceStopTimeout = prev })
}

// TestUnconfirmedStopKeepsAreaKeys: the session's area keys are revoked only after the
// router confirmed the instance stop. A failed stop, a stop that times out and a router
// that does not know the container (the instance may still be pushing there) keep them.
func TestUnconfirmedStopKeepsAreaKeys(t *testing.T) {
	cases := []struct {
		name string
		err  error
		hang bool
	}{
		{name: "stop error", err: errors.New("router answered 503 final_push_failed")},
		{name: "stop timeout", hang: true},
		{name: "unknown container", err: errors.New("the router does not know the container")},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			shortStopTimeout(t)
			f := newFixture(t, nil)
			var log revokeLog
			log.install(f.hub)
			s, _ := f.start()
			log.hold(s.ID)
			f.relay.setStop(tc.err, tc.hang)
			if err := f.hub.Stop(f.ctx, s.ID, routing.AgentEndUserStopped); err != nil {
				t.Fatal(err)
			}
			if got := log.calls(); len(got) != 0 {
				t.Fatalf("area keys revoked after an unconfirmed stop: %v", got)
			}
			if _, ok := f.hub.areaHoldOf(s.ID); !ok {
				t.Fatal("no hold for the sweep")
			}
		})
	}
}

// TestAreaSweepRevokesAfterALaterConfirmedStop: the sweep retries the stop of a session
// whose keys were kept and revokes them once the router confirms it.
func TestAreaSweepRevokesAfterALaterConfirmedStop(t *testing.T) {
	shortStopTimeout(t)
	f := newFixture(t, nil)
	var log revokeLog
	log.install(f.hub)
	s, _ := f.start()
	log.hold(s.ID)
	f.relay.setStop(errors.New("router unreachable"), false)
	if err := f.hub.Stop(f.ctx, s.ID, routing.AgentEndUserStopped); err != nil {
		t.Fatal(err)
	}
	f.hub.sweepAreaKeys(f.ctx)
	if got := log.calls(); len(got) != 0 {
		t.Fatalf("revoked while the stop still fails: %v", got)
	}
	f.relay.setStop(nil, false)
	f.hub.sweepAreaKeys(f.ctx)
	if got := log.calls(); !slices.Equal(got, []string{s.ID}) {
		t.Fatalf("revokes %v, want [%s]", got, s.ID)
	}
	if n := len(f.relay.stopped()); n != 3 {
		t.Fatalf("stops %d, want 3 (end, failed sweep, confirmed sweep)", n)
	}
	if _, ok := f.hub.areaHoldOf(s.ID); ok {
		t.Fatal("the hold outlived the revoke")
	}
	f.hub.sweepAreaKeys(f.ctx)
	if got := log.calls(); len(got) != 1 {
		t.Fatalf("revoked again: %v", got)
	}
}

// TestAreaSweepRevokesAtTheGraceDeadline: a stop that is never confirmed keeps the keys
// only until areaRevokeDeadline after the end (the ServerAgent deletes the working copies
// after its grace period anyway).
func TestAreaSweepRevokesAtTheGraceDeadline(t *testing.T) {
	shortStopTimeout(t)
	f := newFixture(t, nil)
	var log revokeLog
	log.install(f.hub)
	s, _ := f.start()
	log.hold(s.ID)
	f.relay.setStop(errors.New("router unreachable"), false)
	if err := f.hub.Stop(f.ctx, s.ID, routing.AgentEndUserStopped); err != nil {
		t.Fatal(err)
	}
	f.clock.Advance(areaRevokeDeadline - time.Minute)
	f.hub.sweepAreaKeys(f.ctx)
	if got := log.calls(); len(got) != 0 {
		t.Fatalf("revoked before the deadline: %v", got)
	}
	f.clock.Advance(2 * time.Minute)
	f.hub.sweepAreaKeys(f.ctx)
	if got := log.calls(); !slices.Equal(got, []string{s.ID}) {
		t.Fatalf("revokes %v at the deadline, want [%s]", got, s.ID)
	}
}

// TestAreaSweepAfterAGatewayRestart: keys of a session this process never held (it ended,
// or its start failed, before a restart) are settled from the session's row: its instance
// is stopped again and the keys go once that is confirmed; a live session is left alone.
func TestAreaSweepAfterAGatewayRestart(t *testing.T) {
	shortStopTimeout(t)
	f := newFixture(t, nil)
	var log revokeLog
	log.install(f.hub)
	s, _ := f.start()
	if err := f.hub.Stop(f.ctx, s.ID, routing.AgentEndUserStopped); err != nil {
		t.Fatal(err)
	}
	log.hold(s.ID)        // ended, keys left over by an earlier process
	log.hold("ags_other") // no row at all
	// A start that failed after its keys were minted leaves a failed row.
	failed, _ := f.start()
	if err := f.hub.Stop(f.ctx, failed.ID, routing.AgentEndUserStopped); err != nil {
		t.Fatal(err)
	}
	failedRow := f.row(failed.ID)
	failedRow.State, failedRow.EndReason = routing.AgentStateFailed, routing.AgentEndAgentError
	if err := f.store.UpdateAgentSession(f.ctx, failedRow); err != nil {
		t.Fatal(err)
	}
	stops, revokes := len(f.relay.stopped()), len(log.calls())
	log.hold(failed.ID)
	live, _ := f.start()
	log.hold(live.ID) // a live session owns its keys
	f.hub.mu.Lock()
	f.hub.areaHolds = map[string]areaHold{}
	f.hub.mu.Unlock()
	f.hub.sweepAreaKeys(f.ctx)
	got := log.calls()[revokes:]
	slices.Sort(got)
	want := []string{s.ID, failed.ID}
	slices.Sort(want)
	if !slices.Equal(got, want) {
		t.Fatalf("sweep revokes %v, want %v (ended and failed; a missing row waits for the deadline, a live session is its own)", got, want)
	}
	if n := len(f.relay.stopped()); n != stops+2 {
		t.Fatalf("stops %d, want %d (one retry from each row)", n, stops+2)
	}
}
