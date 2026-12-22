// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package acphub

import (
	"context"
	"encoding/json"
	"io"
	"op-ai-gateway/internal/acp"
	"op-ai-gateway/internal/routing"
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
		s.recovering = true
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
	env, err := d.Env.InstanceEnv(s.ctx, row, tok)
	if err != nil {
		s.h.log.Error("acphub: instance env for recovery", "session", s.id, "err", err)
		unrecoverable("the instance environment could not be built")
		return
	}
	rwc := s.dialRecoverRelay(row, env, unrecoverable)
	if rwc == nil {
		return
	}
	defer s.h.releaseRecover()

	conn := s.openConn(rwc)
	if conn == nil {
		return
	}
	ctx, cancel := context.WithTimeout(s.ctx, startTimeout)
	defer cancel()
	init, step, err := s.handshake(ctx, conn, tok)
	if err != nil {
		s.setupFailed(conn, err, step)
		return
	}
	method := recoverMethod(init.AgentCapabilities)
	if method == "" {
		unrecoverable("the agent can neither load nor resume a session")
		return
	}
	// The updates session/load replays are history, not news.
	if !s.post(func() { s.replaying = true }) {
		return
	}
	var res struct {
		ConfigOptions json.RawMessage `json:"configOptions"`
	}
	req := acp.LoadSessionRequest{SessionID: row.ACPSessionID, CWD: workspaceCWD, MCPServers: s.mcpServers(ctx, row, init, tok)}
	if err := conn.Call(ctx, method, req, &res); err != nil {
		s.setupFailed(conn, err, method)
		return
	}
	acpID := row.ACPSessionID
	s.post(func() { s.becomeReady(acpID, res.ConfigOptions) })
}

// dialRecoverRelay dials the instance's relay until it answers, backing off between tries
// for at most the recovery window. It returns the connection with a recovery slot held (the
// caller releases it), or nil when the session context ended or the window closed (the
// session then already ends unrecoverable).
func (s *session) dialRecoverRelay(row routing.AgentSession, env map[string]string, unrecoverable func(string)) io.ReadWriteCloser {
	d := s.h.d
	window := min(secondsOr(s.tpl.IdleTimeoutSeconds, defaultIdleTimeoutSecs), recoverWindowMax)
	deadline := d.Now().Add(window)
	backoff := recoverBackoffFirst
	for {
		if !s.h.acquireRecover(s.ctx) {
			return nil
		}
		// Each attempt is bounded, so a hung dial holds no slot for long. The relay
		// connection outlives the dial context (the router's 101 hands it over).
		dctx, dcancel := context.WithTimeout(s.ctx, dialAttemptTimeout)
		rwc, _, err := d.Relay.Dial(dctx, s.containerID, row.InstanceKey, env)
		dcancel()
		if err == nil {
			return rwc
		}
		s.h.releaseRecover()
		if s.ctx.Err() != nil {
			return nil
		}
		s.h.log.Info("acphub: agent relay not reachable yet", "session", s.id, "err", err)
		left := deadline.Sub(d.Now())
		if left <= 0 {
			unrecoverable("the agent instance could not be reached")
			return nil
		}
		// The last wait is cut to the window, so one more try runs at its end.
		select {
		case <-d.After(min(backoff, left)):
		case <-s.ctx.Done():
			return nil
		}
		backoff = min(backoff*2, recoverBackoffCap)
	}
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
