// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package gateway

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"io"
	"net/http"
	"op-ai-gateway/internal/acp"
	"op-ai-gateway/internal/acphub"
	"op-ai-gateway/internal/apierror"
	"op-ai-gateway/internal/portal"
	"op-ai-gateway/internal/routing"
	"sync"
	"time"
)

// Agent event streams. Every portal stream is one frontend attached to the
// chat's hub session, next to every other frontend of that session (spec §4,
// §7): a run's stream (GET /chats/{id}/runs/{run}/events) ends with the run's
// turn, the chat's stream (GET /chats/{id}/events) follows the session itself,
// with or without a portal run, so a task run or a session started over ACP can
// be watched and answered from the portal too.

const (
	agentSSEBuffer    = 64
	agentSSEHeartbeat = 25 * time.Second
	// agentEndGrace is how long a run's stream waits, after the session ended,
	// for the run's own outcome (a failed start records its error then).
	agentEndGrace = 2 * time.Second
	// agentStatusEnded is the done status of a chat stream whose session ended.
	agentStatusEnded = "ended"
	// agentStatusIdle and agentRunRunning are the chat stream's snapshot
	// status: no turn runs, or one does.
	agentStatusIdle = "idle"
)

// sseFrontend is one SSE stream attached to a session.
type sseFrontend struct {
	id       acphub.FrontendID
	ch       chan acphub.Event
	gone     chan struct{}
	dropped  chan struct{}
	dropOnce sync.Once
	// abort unblocks a write stuck on a slow client; set before Attach.
	abort func()
}

func newSSEFrontend() *sseFrontend {
	var b [8]byte
	_, _ = rand.Read(b[:])
	return &sseFrontend{
		id: acphub.FrontendID(agentSSEFrontendPrefix + hex.EncodeToString(b[:])), ch: make(chan acphub.Event, agentSSEBuffer),
		gone: make(chan struct{}), dropped: make(chan struct{}),
	}
}

func (f *sseFrontend) ID() acphub.FrontendID { return f.id }

// Deliver forwards e to the stream, except a prompt echo: the portal shows the
// stored prompt, which the live turn's start reloads, so the echo would repeat
// it with a false "via ACP" origin.
func (f *sseFrontend) Deliver(e acphub.Event) {
	if e.Echo {
		return
	}
	select {
	case f.ch <- e:
	case <-f.gone:
	case <-f.dropped:
	}
}

// Dropped: the hub dropped the stream for falling behind. The stream is closed
// (without done), aborting a write stuck on the slow client, so the browser
// reconnects and attaches again for a fresh snapshot.
func (f *sseFrontend) Dropped() {
	f.dropOnce.Do(func() {
		close(f.dropped)
		if f.abort != nil {
			f.abort()
		}
	})
}

type agentPendingDTO struct {
	RequestID string          `json:"request_id"`
	Kind      string          `json:"kind"`
	Params    json.RawMessage `json:"params"`
}

type agentLiveDTO struct {
	Updates []json.RawMessage `json:"updates"`
}

type agentSnapshotDTO struct {
	Kind          string            `json:"kind"`
	Status        string            `json:"status"`
	SessionID     string            `json:"session_id"`
	State         string            `json:"state"`
	EndReason     string            `json:"end_reason,omitempty"`
	ConfigOptions json.RawMessage   `json:"config_options,omitempty"`
	Pending       []agentPendingDTO `json:"pending"`
	Live          *agentLiveDTO     `json:"live,omitempty"`
	ElapsedMs     int64             `json:"elapsed_ms"`
}

type agentDoneDTO struct {
	Kind       string `json:"kind"`
	Status     string `json:"status"`
	StopReason string `json:"stop_reason,omitempty"`
	Error      string `json:"error,omitempty"`
	EndReason  string `json:"end_reason,omitempty"`
	ElapsedMs  int64  `json:"elapsed_ms"`
}

// agentStream is one open event stream.
type agentStream struct {
	w       http.ResponseWriter
	flusher http.Flusher
	f       *sseFrontend
	// run is the portal run a run stream follows; nil for a chat stream.
	run *agentRun
}

// openAgentStream writes the SSE headers; false (after an error answer) when
// the writer cannot stream.
func openAgentStream(w http.ResponseWriter, run *agentRun) (*agentStream, bool) {
	flusher, ok := w.(http.Flusher)
	if !ok {
		writeJSON(w, http.StatusInternalServerError, apierror.Response("usage.stream_unsupported", "streaming unsupported", ""))
		return nil, false
	}
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("Connection", "keep-alive")
	w.WriteHeader(http.StatusOK)
	rc := http.NewResponseController(w)
	_ = rc.SetWriteDeadline(time.Time{})
	f := newSSEFrontend()
	f.abort = func() { _ = rc.SetWriteDeadline(time.Now()) }
	return &agentStream{w: w, flusher: flusher, f: f, run: run}, true
}

// handleAgentRunEvents streams an agent chat run: a snapshot (state, pending
// requests, the live turn), then agent_update, agent_permission,
// agent_elicitation, agent_permission_resolved and agent_state as they happen,
// and done when the run's turn ends (with its stop reason) or the session
// ends. A stream the hub drops for being slow is closed without done: the
// browser reconnects.
func (s *Server) handleAgentRunEvents(w http.ResponseWriter, r *http.Request, run *agentRun) {
	st, ok := openAgentStream(w, run)
	if !ok {
		return
	}
	defer close(st.f.gone)
	snap, detach, err := s.AgentHub.Attach(run.SessionID, st.f)
	if err == nil {
		defer detach()
	} else {
		snap = s.endedSnapshot(r.Context(), run.SessionID)
	}
	status, _, _, elapsed := run.view()
	if !st.write("snapshot", agentSnapshot(snap, status, elapsed)) {
		return
	}
	if status != agentRunRunning || err != nil {
		st.write("done", agentDone(run, snap.EndReason))
		return
	}
	st.pump(r.Context())
}

// handleAgentChatEvents backs GET /api/portal/chats/{id}/events: the stream of
// the chat's hub session for its owner, whether or not a portal run is active
// (a task run, a session started over ACP, another tab's run). It carries the
// same events as a run's stream; a turn's end is agent_turn_end and the stream
// goes on, done comes when the session ends. While it is open the session has
// a frontend attached (a task's permission request waits for an answer).
func (s *Server) handleAgentChatEvents(w http.ResponseWriter, r *http.Request, chatID string) {
	token, ok := s.requireWebScope(w, r, scopeGatewayUse)
	if !ok || !s.requireAgentsModule(w, r) {
		return
	}
	if !requireMethod(w, r, http.MethodGet) {
		return
	}
	if s.AgentHub == nil {
		writeAgentSessionError(w, errAgentHubUnavailable)
		return
	}
	stored, err := s.Portal.AgentChatSettings(r.Context(), token, chatID)
	if err != nil {
		writeAgentSessionError(w, err)
		return
	}
	sess, bound, err := s.boundAgentSession(r.Context(), token, chatID, stored.AgentSessionID)
	if err != nil {
		writeAgentSessionError(w, err)
		return
	}
	if !bound {
		writeAgentSessionError(w, portal.ErrAgentSessionNotFound)
		return
	}
	st, ok := openAgentStream(w, nil)
	if !ok {
		return
	}
	defer close(st.f.gone)
	snap, detach, err := s.AgentHub.Attach(sess.ID, st.f)
	if err != nil {
		snap = s.endedSnapshot(r.Context(), sess.ID)
		st.write("snapshot", agentSnapshot(snap, agentStatusEnded, 0))
		st.write("done", chatStreamDone(snap.State, snap.EndReason, ""))
		return
	}
	defer detach()
	status, elapsed := agentStatusIdle, int64(0)
	if snap.Live != nil {
		status = agentRunRunning
		if active := s.agentRuns.forSession(token.UserID, sess.ID); active != nil {
			_, _, _, elapsed = active.view()
		}
	}
	if !st.write("snapshot", agentSnapshot(snap, status, elapsed)) {
		return
	}
	st.pump(r.Context())
}

// endedSnapshot is the snapshot of a session the hub no longer runs.
func (s *Server) endedSnapshot(ctx context.Context, sessionID string) acphub.Snapshot {
	snap := acphub.Snapshot{SessionID: sessionID, State: routing.AgentStateEnded}
	if row, err := s.Routes.AgentSessionByID(ctx, sessionID); err == nil {
		snap.State, snap.EndReason = row.State, row.EndReason
	}
	return snap
}

func agentSnapshot(snap acphub.Snapshot, status string, elapsed int64) agentSnapshotDTO {
	d := agentSnapshotDTO{
		Kind: "agent", Status: status, SessionID: snap.SessionID, State: snap.State, EndReason: snap.EndReason,
		ConfigOptions: snap.ConfigOptions, Pending: []agentPendingDTO{}, ElapsedMs: elapsed,
	}
	for _, p := range snap.Pending {
		d.Pending = append(d.Pending, agentPendingDTO{RequestID: p.RequestID, Kind: p.Kind, Params: p.Raw})
	}
	if snap.Live != nil {
		d.Live = &agentLiveDTO{Updates: snap.Live.Updates}
		if d.Live.Updates == nil {
			d.Live.Updates = []json.RawMessage{}
		}
	}
	return d
}

// agentDone is the done event of a finished run.
func agentDone(run *agentRun, endReason string) agentDoneDTO {
	status, stopReason, errMsg, elapsed := run.view()
	if status == agentRunRunning {
		status = agentRunCanceled
	}
	return agentDoneDTO{Kind: "agent", Status: status, StopReason: stopReason, Error: errMsg, EndReason: endReason, ElapsedMs: elapsed}
}

// agentDoneAtEnd is the done event of a run whose session ended: the run's own
// outcome once it has one; else a failed session is an error with its detail,
// and a session that ended otherwise mid-run canceled it.
func agentDoneAtEnd(run *agentRun, ev acphub.Event) agentDoneDTO {
	select {
	case <-run.done:
	case <-time.After(agentEndGrace):
	}
	d := agentDone(run, ev.EndReason)
	if status, _, _, _ := run.view(); status == agentRunRunning && ev.State == routing.AgentStateFailed {
		d.Status = agentRunError
		if d.Error = eventDetail(ev); d.Error == "" {
			d.Error = "the agent session failed (" + ev.EndReason + ")"
		}
	}
	return d
}

// chatStreamDone is the done event of a chat stream whose session ended.
func chatStreamDone(state, endReason, detail string) agentDoneDTO {
	d := agentDoneDTO{Kind: "agent", Status: agentStatusEnded, EndReason: endReason, Error: detail}
	if state == routing.AgentStateFailed {
		d.Status = agentRunError
	}
	return d
}

func eventDetail(ev acphub.Event) string {
	var detail struct {
		Detail string `json:"detail"`
	}
	_ = json.Unmarshal(ev.Raw, &detail)
	return detail.Detail
}

// turnEndDone reads a turn_end event (the prompt response, or {"error"}).
func turnEndDone(ev acphub.Event) agentDoneDTO {
	var res struct {
		StopReason string          `json:"stopReason"`
		Error      json.RawMessage `json:"error"`
	}
	_ = json.Unmarshal(ev.Raw, &res)
	done := agentDoneDTO{Kind: "agent", Status: agentRunCompleted, StopReason: res.StopReason}
	switch {
	case len(res.Error) > 0:
		done.Status, done.Error = agentRunError, "the agent refused the turn"
	case res.StopReason == acp.StopCancelled:
		done.Status = agentRunCanceled
	}
	return done
}

// pump writes the session's events until the stream ends: the run's done (a
// run stream), the session's end, a drop, the client going away or a failed
// write.
func (st *agentStream) pump(ctx context.Context) {
	var runDone <-chan struct{}
	if st.run != nil {
		runDone = st.run.done
	}
	var grace <-chan time.Time
	heartbeat := time.NewTicker(agentSSEHeartbeat)
	defer heartbeat.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-st.f.dropped:
			return
		case <-runDone:
			// The run ended. Its turn_end normally follows right behind the
			// commit that ended it (and the events before it are still on their
			// way, in order): keep streaming for a grace period, then end with
			// the run's own outcome, for a run whose turn_end never comes (a
			// prompt the session refused after it was ready, say).
			runDone, grace = nil, time.After(agentEndGrace)
		case <-grace:
			st.write("done", agentDone(st.run, ""))
			return
		case ev := <-st.f.ch:
			if !st.event(ev) {
				return
			}
		case <-heartbeat.C:
			if _, err := io.WriteString(st.w, ": ping\n\n"); err != nil {
				return
			}
			st.flusher.Flush()
		}
	}
}

// event writes one hub event; false ends the stream (after done, or a failed
// write).
func (st *agentStream) event(ev acphub.Event) bool {
	switch ev.Kind {
	case acphub.EventAgentUpdate:
		return st.write("agent_update", map[string]any{"update": ev.Raw})
	case acphub.EventPermission, acphub.EventElicitation:
		return st.write(ev.Kind, map[string]any{"request_id": ev.RequestID, "params": ev.Raw})
	case acphub.EventPermissionResolved:
		var res struct {
			Outcome json.RawMessage `json:"outcome"`
		}
		_ = json.Unmarshal(ev.Raw, &res)
		return st.write(ev.Kind, map[string]any{"request_id": ev.RequestID, "outcome": res.Outcome})
	case acphub.EventState:
		detail := eventDetail(ev)
		if !st.write(ev.Kind, map[string]any{"state": ev.State, "end_reason": ev.EndReason, "detail": detail}) {
			return false
		}
		if ev.State != routing.AgentStateEnded && ev.State != routing.AgentStateFailed {
			return true
		}
		if st.run != nil {
			st.write("done", agentDoneAtEnd(st.run, ev))
		} else {
			st.write("done", chatStreamDone(ev.State, ev.EndReason, detail))
		}
		return false
	case acphub.EventTurnEnd:
		done := turnEndDone(ev)
		if st.run == nil {
			return st.write("agent_turn_end", done)
		}
		_, _, _, done.ElapsedMs = st.run.view()
		st.write("done", done)
		return false
	default:
		return true
	}
}

func (st *agentStream) write(name string, v any) bool {
	return writeAgentEvent(st.w, st.flusher, name, v)
}

func writeAgentEvent(w http.ResponseWriter, flusher http.Flusher, name string, v any) bool {
	payload, err := json.Marshal(v)
	if err != nil {
		return false
	}
	if _, err := io.WriteString(w, "event: "+name+"\ndata: "+string(payload)+"\n\n"); err != nil {
		return false
	}
	flusher.Flush()
	return true
}
