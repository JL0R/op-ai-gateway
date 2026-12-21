// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package acphub

import (
	"encoding/json"
	"sync/atomic"
)

// FrontendID names one attached frontend (a portal stream or an external ACP connection).
type FrontendID string

// Frontend receives a session's events. Deliver is called from a goroutine of the hub's
// own, one event at a time and in order; it may block, but a frontend that falls 256 events
// behind is dropped. A frontend that also implements DropNotifier learns that it was
// dropped (and should reconnect and attach again for a fresh snapshot).
type Frontend interface {
	ID() FrontendID
	Deliver(Event)
}

// DropNotifier is an optional Frontend extension: Dropped is called once, on a goroutine of
// its own, when the hub drops the frontend for falling behind; it may run while a Deliver is
// still blocked, so a frontend can use it to abort a stuck write.
type DropNotifier interface {
	Dropped()
}

// Event kinds.
const (
	EventAgentUpdate        = "agent_update"              // Raw: the session update
	EventPermission         = "agent_permission"          // Raw: the request params; RequestID
	EventPermissionResolved = "agent_permission_resolved" // Raw: the outcome; RequestID
	EventElicitation        = "agent_elicitation"         // Raw: the elicitation params; RequestID
	EventState              = "agent_state"               // State, EndReason; Raw {"detail"} if any
	EventTurnEnd            = "turn_end"                  // Raw: the prompt response or {"error"}
)

// Event is one thing a frontend is told. Kind is one of the Event* constants.
type Event struct {
	Kind      string
	Raw       json.RawMessage
	State     string
	EndReason string
	RequestID string
	// Turn and From identify a turn_end: the session's turn number (it only grows) and the
	// frontend that prompted the turn. A frontend that waits for the end of its own prompt
	// matches on the number Hub.PromptTurn returned, so a turn_end still queued from an
	// earlier turn never answers it. On a prompt echo From is the frontend that prompted.
	Turn int
	From FrontendID
	// Echo marks the prompt echo: the user_message_chunk updates the hub sends every other
	// frontend for a prompt. An external ACP client shows it as the user's message; a portal
	// stream drops it, because every portal tab reloads the stored prompt (origin included)
	// when the live turn starts.
	Echo bool
}

// fanoutBuffer is how far a frontend may fall behind before it is dropped.
const fanoutBuffer = 256

// sink delivers events to one frontend through a bounded buffer, so the session goroutine
// never blocks on a frontend. Only the session goroutine calls offer and the close methods.
type sink struct {
	f    Frontend
	ch   chan Event
	skip atomic.Bool // set on detach and drop: discard what is still buffered
}

func newSink(f Frontend) *sink {
	sk := &sink{f: f, ch: make(chan Event, fanoutBuffer)}
	go sk.run()
	return sk
}

func (sk *sink) run() {
	for ev := range sk.ch {
		if sk.skip.Load() {
			continue
		}
		sk.f.Deliver(ev)
	}
}

// offer queues ev; false when the buffer is full.
func (sk *sink) offer(ev Event) bool {
	select {
	case sk.ch <- ev:
		return true
	default:
		return false
	}
}

// detach stops delivery at once.
func (sk *sink) detach() {
	sk.skip.Store(true)
	close(sk.ch)
}

// drop stops delivery at once and tells the frontend.
func (sk *sink) drop() {
	sk.skip.Store(true)
	close(sk.ch)
	if dn, ok := sk.f.(DropNotifier); ok {
		go dn.Dropped()
	}
}

// finish delivers what is buffered (the session's terminal state among it) and stops.
func (sk *sink) finish() { close(sk.ch) }

// fanout offers ev to every attached frontend except the one named except, dropping the
// frontends whose buffer is full.
func (s *session) fanout(ev Event, except FrontendID) {
	for id, sk := range s.sinks {
		if id == except && except != "" {
			continue
		}
		if !sk.offer(ev) {
			s.h.log.Warn("acphub: frontend dropped for falling behind", "session", s.id)
			delete(s.sinks, id)
			sk.drop()
		}
	}
}

// attach registers f, replacing an earlier frontend with the same id.
func (s *session) attach(f Frontend) *sink {
	if old, ok := s.sinks[f.ID()]; ok {
		old.detach()
	}
	sk := newSink(f)
	s.sinks[f.ID()] = sk
	s.lastActivity = s.h.d.Now()
	s.taskWaitGen++ // a frontend answers now: no task permission wait runs
	return sk
}

// detach removes sk if it is still the frontend's sink.
func (s *session) detach(sk *sink) {
	id := sk.f.ID()
	if s.sinks[id] != sk {
		return
	}
	delete(s.sinks, id)
	sk.detach()
	s.lastActivity = s.h.d.Now()
	if s.isTask() && len(s.sinks) == 0 && s.hasPending(PendingPermission) {
		s.armTaskWait()
	}
}
