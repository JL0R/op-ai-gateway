// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package acphub

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"op-ai-gateway/internal/acp"
	"op-ai-gateway/internal/routing"
	"time"
)

// recoverAll re-establishes every persisted non-terminal session after a gateway restart
// (spec §3). Each session recovers on its own goroutine; at most recoverConcurrency dials
// and handshakes run at once, backoff waits do not hold a slot.
func (h *Hub) recoverAll(ctx context.Context) {
	rows, err := h.d.Store.ActiveAgentSessions(ctx)
	if err != nil {
		h.log.Error("acphub: list active sessions for recovery", "err", err)
		return
	}
	for _, row := range rows {
		h.mu.Lock()
		_, live := h.sessions[row.ID]
		h.mu.Unlock()
		if live {
			continue
		}
		tpl, err := h.d.Store.AgentTemplateByID(ctx, row.TemplateID)
		if err != nil {
			h.log.Warn("acphub: template of a session to recover", "session", row.ID, "err", err)
			tpl = routing.AgentTemplate{ID: row.TemplateID}
		}
		s := newSession(h, tpl, tpl.ContainerID, row)
		// The previous process may have dialed the instance: its state is not untouched.
		s.recovering, s.dialed = true, true
		h.mu.Lock()
		h.sessions[row.ID] = s
		h.mu.Unlock()
		go s.loop()
		go s.recover(row)
	}
}

func (h *Hub) acquireRecover(ctx context.Context) bool {
	select {
	case h.recoverSem <- struct{}{}:
		return true
	case <-ctx.Done():
		return false
	}
}

func (h *Hub) releaseRecover() { <-h.recoverSem }

// recover reopens the relay (retrying with backoff while the instance's ServerAgent may not
// have reconnected yet, at most min(idle timeout, 10 min)), runs initialize and authenticate
// with the stored run token and the same provider name, then session/load (or
// session/resume) with the stored agent session id. Any failure ends the session
// gateway_restart_unrecoverable.
func (s *session) recover(row routing.AgentSession) {
	d := s.h.d
	unrecoverable := func(detail string) { s.postEnd(routing.AgentEndGatewayRestartUnrecoverable, detail) }
	if row.ACPSessionID == "" || s.containerID == "" {
		unrecoverable("the session has no agent session to load")
		return
	}
	tok, err := d.Tokens.Plain(s.ctx, row.ID)
	if err != nil {
		s.h.log.Error("acphub: run token for recovery", "session", s.id, "err", err)
		unrecoverable("the run token is not available")
		return
	}
	rwc, boot := s.dialRecoverRelay(row, s.lazyInstanceSpec(row, tok), unrecoverable)
	if rwc == nil {
		return
	}
	s.reattach(s.ctx, rwc, boot, row, tok, unrecoverable, func(acpID string, cfg json.RawMessage) {
		s.post(func() { s.becomeReady(acpID, cfg) })
	})
}

// reattach runs initialize and authenticate over a freshly dialed relay, then session/load
// (or session/resume) with the row's agent session id, and hands the result to ready. The
// updates session/load replays are history, not news: while it runs the session drops
// them (replaying), so neither the chat nor a frontend gets them, attached ones included.
// giveUp ends the session when the agent can neither load nor resume. The calls run under
// parent (bounded by startTimeout): when parent ends first (a stop, or for a live session
// the end of the hub's Run) reattach returns without making the session ready or ending
// it, so a session left by a shutdown is recovered by the next process. The caller holds
// a recovery slot; reattach releases it.
func (s *session) reattach(parent context.Context, rwc io.ReadWriteCloser, boot string, row routing.AgentSession, tok string,
	giveUp func(detail string), ready func(acpID string, cfg json.RawMessage),
) {
	defer s.h.releaseRecover()
	conn := s.openConn(rwc, boot)
	if conn == nil {
		return
	}
	ctx, cancel := context.WithTimeout(parent, startTimeout)
	defer cancel()
	failed := func(err error, step string) {
		if parent.Err() == nil {
			s.setupFailed(conn, err, step)
		}
	}
	init, step, err := s.handshake(ctx, conn, tok)
	if err != nil {
		failed(err, step)
		return
	}
	method := recoverMethod(init.AgentCapabilities)
	if method == "" {
		giveUp("the agent can neither load nor resume a session")
		return
	}
	req := acp.LoadSessionRequest{SessionID: row.ACPSessionID, CWD: workspaceCWD, MCPServers: s.mcpServers(ctx, row, init, tok)}
	cfg, err := s.loadSession(ctx, conn, method, req, false)
	if errors.Is(err, ErrSessionEnded) {
		return
	}
	if err != nil {
		failed(err, method)
		return
	}
	if parent.Err() != nil {
		return
	}
	ready(row.ACPSessionID, cfg)
}

// loadSession sends method (session/load or session/resume) with req and returns the
// config options of the answer. The updates the agent replays meanwhile are history, not
// news: replaying is set on the session goroutine first, so onUpdate drops them (config
// option updates are still taken) until the session is ready or the caller clears it.
// resuming marks the load a state resume's (resumeLoading). ErrSessionEnded when the
// session ended before the call.
func (s *session) loadSession(ctx context.Context, conn *acp.Conn, method string, req acp.LoadSessionRequest, resuming bool) (json.RawMessage, error) {
	if !s.post(func() { s.replaying, s.resumeLoading = true, resuming }) {
		return nil, ErrSessionEnded
	}
	var res struct {
		ConfigOptions json.RawMessage `json:"configOptions"`
	}
	err := conn.Call(ctx, method, req, &res)
	return res.ConfigOptions, err
}

// recoverWindow is how long a recovery retries: min(idle timeout, 10 min).
func recoverWindow(tpl routing.AgentTemplate) time.Duration {
	return min(secondsOr(tpl.IdleTimeoutSeconds, defaultIdleTimeoutSecs), recoverWindowMax)
}

// dialRecoverRelay dials the instance's relay until it answers, backing off between tries
// for at most the recovery window. It returns the connection and its boot id with a
// recovery slot held (the caller releases it), or nil when the session context ended or the
// window closed (the session then already ends unrecoverable).
func (s *session) dialRecoverRelay(row routing.AgentSession, env InstanceSpec, unrecoverable func(string)) (io.ReadWriteCloser, string) {
	d := s.h.d
	deadline := d.Now().Add(recoverWindow(s.tpl))
	backoff := recoverBackoffFirst
	for {
		if !s.h.acquireRecover(s.ctx) {
			return nil, ""
		}
		// Each attempt is bounded, so a hung dial holds no slot for long. The relay
		// connection outlives the dial context (the router's 101 hands it over).
		dctx, dcancel := context.WithTimeout(s.ctx, dialAttemptTimeout)
		rwc, boot, err := d.Relay.Dial(dctx, s.containerID, row.InstanceKey, env)
		dcancel()
		if err == nil {
			return rwc, boot
		}
		s.h.releaseRecover()
		if s.ctx.Err() != nil {
			return nil, ""
		}
		s.h.log.Info("acphub: agent relay not reachable yet", "session", s.id, "err", err)
		left := deadline.Sub(d.Now())
		if left <= 0 {
			unrecoverable("the agent instance could not be reached")
			return nil, ""
		}
		// The last wait is cut to the window, so one more try runs at its end.
		if !s.backoffWait(s.ctx, min(backoff, left)) {
			return nil, ""
		}
		backoff = min(backoff*2, recoverBackoffCap)
	}
}

// backoffWait waits d on the hub's clock; false when ctx ended first.
func (s *session) backoffWait(ctx context.Context, d time.Duration) bool {
	select {
	case <-s.h.d.After(d):
		return true
	case <-ctx.Done():
		return false
	}
}

// Live recovery details.
const (
	detailNotBack            = "the workload server did not come back"
	detailUnreachableAtStart = "the workload server became unreachable during the start"
	// detailStateAreaLeased: the instance could not start because another live run of
	// the session holds its state area's lease.
	detailStateAreaLeased = "the agent state is held by another run of this session"
	// detailLoadFailed: a state resume's agent ended while loading the handed-over thread.
	detailLoadFailed = "the agent could not load its earlier conversation"
)

// recoverLive recovers a live session whose relay to the agent process boot ended while
// the router was unreachable or the instance kept running (ADR-179). Until the window ends
// (until) it waits with the recovery backoff, then probes the router:
//   - another process answered: the ServerAgent restarted and its adoption removed the
//     instance, instance_lost -- or, for a session with a state area, the instance is
//     created anew (see recreate);
//   - the same process, the instance removed (its retained tail or a 404):
//     instance_crashed with the tail's last line (lost, as above, when a definition
//     change dropped it);
//   - the same process, the instance running: the relay is dialed again (a dial that
//     reaches another process is instance_lost) and reattach runs initialize,
//     authenticate and session/load;
//   - no answer: another try.
//
// With recreate (a session with a state area whose instance is lost) the loop does not
// probe: each try dials the relay with the lazy instance spec, accepting whichever agent
// process answers, so its router creates the instance with the session's environment and
// areas, and reattach reloads the agent session from the state the state area kept.
//
// When the window ends without an answer the session ends instance_lost. The loop, its
// reattach included, ends with the session (a stop) and with the hub's Run (shutdown: the
// session is neither made ready nor ended, and the next process recovers it). Results for
// a relay that moved on (gen) are dropped. Off the session goroutine; every state change
// is posted. One probe and its answer are liveRecoverer.probe, the redial and reattach
// liveRecoverer.redialReattach.
func (s *session) recoverLive(gen int, boot string, recreate bool, row routing.AgentSession, until time.Time) {
	h, d := s.h, s.h.d
	ctx, cancel := context.WithCancel(s.ctx)
	stop := context.AfterFunc(h.life, cancel)
	defer func() {
		stop()
		cancel()
		if h.recoverExitHook != nil {
			h.recoverExitHook(s.id)
		}
	}()
	r := &liveRecoverer{s: s, gen: gen, boot: boot, recreate: recreate, row: row}
	backoff := recoverBackoffFirst
	for {
		left := until.Sub(d.Now())
		if left <= 0 {
			s.postRelayEnd(gen, routing.AgentEndInstanceLost, detailNotBack)
			return
		}
		if !s.backoffWait(ctx, min(backoff, left)) {
			return
		}
		backoff = min(backoff*2, recoverBackoffCap)
		if !r.probe(ctx) {
			return
		}
	}
}

// liveRecoverer is the state of one recoverLive loop: the relay generation and agent
// process boot it recovers, whether it creates the instance anew (recreate: any agent
// process will do), the session's row, and the run token and instance environment read
// at the first try that dials. It runs off the session goroutine, on recoverLive's.
type liveRecoverer struct {
	s        *session
	gen      int
	boot     string
	recreate bool
	row      routing.AgentSession
	tok      string
	env      InstanceSpec
	// envRead: tok and env were read (by an earlier probe).
	envRead bool
}

// probe asks the router once and acts on its answer; false when the loop ends (the session
// ended or was made ready, or ctx ended), true for another try. A recreating loop dials at
// once.
func (r *liveRecoverer) probe(ctx context.Context) bool {
	s := r.s
	if r.recreate {
		return r.redialReattach(ctx)
	}
	t, err := s.probeTail(ctx, r.row.InstanceKey)
	if ctx.Err() != nil {
		return false
	}
	switch classifyProbe(r.boot, t, err) {
	case probeRestarted:
		return r.lost(ctx)
	case probeCrashed:
		if s.instanceDropped() {
			return r.lost(ctx)
		}
		s.postRelayEnd(r.gen, routing.AgentEndInstanceCrashed, crashDetail(t, err))
		return false
	case probeLive:
		return r.redialReattach(ctx)
	case probeNone:
		s.h.log.Info("acphub: agent router not reachable yet", "session", s.id, "err", err)
	}
	return true
}

// lost handles an instance found lost during the recovery: a session with a state area
// goes on recreating it, any other ends instance_lost.
func (r *liveRecoverer) lost(ctx context.Context) bool {
	if !r.s.hasStateArea(ctx) {
		r.s.postRelayEnd(r.gen, routing.AgentEndInstanceLost, "")
		return false
	}
	r.recreate = true
	return r.redialReattach(ctx)
}

// redialReattach dials the relay of a running instance again (or, recreating, of whatever
// instance the router has or creates) and runs reattach over it, reading the run token
// and instance environment first if no earlier try did. It returns whether the loop
// should try again: only a dial that reached no agent process is another try. Ready is
// posted only while the session is not ending and its relay is still gen; it clears a
// definition change's drop mark.
func (r *liveRecoverer) redialReattach(ctx context.Context) bool {
	s, gen := r.s, r.gen
	if !r.envRead {
		var detail string
		if r.tok, r.env, detail = s.liveRecoverEnv(ctx, r.row); detail != "" {
			s.postRelayEnd(gen, routing.AgentEndAgentError, detail)
			return false
		}
		r.envRead = true
	}
	rwc, boot, retry := s.redialLive(ctx, gen, r.boot, r.recreate, r.row.InstanceKey, r.env)
	if rwc == nil {
		return retry
	}
	s.reattach(ctx, rwc, boot, r.row, r.tok,
		func(detail string) { s.postRelayEnd(gen, routing.AgentEndAgentError, detail) },
		func(acpID string, cfg json.RawMessage) {
			s.post(func() {
				if !s.ending && gen == s.relayGen {
					s.droppedAt.Store(0)
					s.becomeReady(acpID, cfg)
				}
			})
		})
	return false
}

// liveRecoverEnv reads the session's run token and makes the lazy instance spec of the
// redial; a non-empty detail names what failed.
func (s *session) liveRecoverEnv(ctx context.Context, row routing.AgentSession) (tok string, env InstanceSpec, detail string) {
	tok, err := s.h.d.Tokens.Plain(ctx, row.ID)
	if err != nil {
		s.h.log.Error("acphub: run token for recovery", "session", s.id, "err", err)
		return "", InstanceSpec{}, "the run token is not available"
	}
	return tok, s.lazyInstanceSpec(row, tok), ""
}

// lazyInstanceSpec is the spec of a recovery redial: the environment and the areas are
// built only if the router has to create the instance. A build that fails is logged and
// fails that dial, which the recovery retries within its window.
func (s *session) lazyInstanceSpec(row routing.AgentSession, tok string) InstanceSpec {
	return InstanceSpec{Build: func(ctx context.Context) (InstanceSpec, error) {
		spec, err := s.h.d.Env.InstanceEnv(ctx, row, tok)
		if err != nil {
			s.h.log.Error("acphub: instance env for recovery", "session", s.id, "err", err)
		}
		return spec, err
	}}
}

// redialLive dials the relay again within a recovery slot. It returns the connection with
// the slot held and the boot id of its agent process, or nil and whether the loop should
// try again: a failed dial is another try. A dial that reached another agent process (the
// ServerAgent restarted between the probe and the dial) ends the session instance_lost,
// unless anyBoot (a recreating recovery) accepts it or the session has a state area: the
// dial with the lazy spec made the new process's router create the instance with the
// session's environment and areas, so it is the state area recovery's instance.
func (s *session) redialLive(ctx context.Context, gen int, boot string, anyBoot bool, key string, env InstanceSpec) (io.ReadWriteCloser, string, bool) {
	if !s.h.acquireRecover(ctx) {
		return nil, "", false
	}
	dctx, dcancel := context.WithTimeout(ctx, dialAttemptTimeout)
	rwc, got, err := s.h.d.Relay.Dial(dctx, s.containerID, key, env)
	dcancel()
	switch {
	case err != nil:
		s.h.releaseRecover()
		s.h.log.Info("acphub: agent relay not reachable yet", "session", s.id, "err", err)
		return nil, "", ctx.Err() == nil
	case anyBoot:
		return rwc, got, true
	case got != boot:
		if got != "" && s.hasStateArea(ctx) {
			return rwc, got, true
		}
		_ = rwc.Close()
		s.h.releaseRecover()
		if got == "" {
			return nil, "", true // no boot id: no answer
		}
		s.postRelayEnd(gen, routing.AgentEndInstanceLost, "")
		return nil, "", false
	}
	return rwc, got, true
}

// recoverMethod is the call that reattaches the stored agent session: session/load when the
// agent can load one, else session/resume, else "" (neither).
func recoverMethod(caps acp.AgentCapabilities) string {
	switch {
	case caps.LoadSession:
		return acp.MethodSessionLoad
	case caps.SessionCapabilities.Resume != nil:
		return acp.MethodSessionResume
	default:
		return ""
	}
}
