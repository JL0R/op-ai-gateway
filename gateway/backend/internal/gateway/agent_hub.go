// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package gateway

import (
	"context"
	"errors"
	"log/slog"
	"net/url"
	"op-ai-gateway/internal/acphub"
	"op-ai-gateway/internal/portal"
	"op-ai-gateway/internal/routing"
	"strings"
	"sync"
	"time"
)

// The session hub (internal/acphub) in the gateway: its collaborators are the
// agent relay, the portal's run tokens, instance environment and chat
// documents. The chat sink is wrapped so the portal chat runs learn when the
// turn they prompted starts and ends.

// agentHubStopTimeout bounds an asynchronous session stop.
const agentHubStopTimeout = 30 * time.Second

// Frontend id prefixes of the portal: a chat run's prompts come from
// "portal:run:<run id>", every SSE stream attaches as "portal:sse:<random>".
const (
	agentRunFrontendPrefix = "portal:run:"
	agentSSEFrontendPrefix = "portal:sse:"
	agentTaskFrontendID    = "task:"
)

// newAgentHubDeps builds the hub's collaborators from the server.
func (s *Server) newAgentHubDeps() acphub.Deps {
	return acphub.Deps{
		Store:  s.Routes,
		Relay:  agentRelay{s: s},
		Tokens: agentHubTokens{s: s},
		Env:    agentHubEnv{s: s},
		Chat:   agentChatHooks{inner: portal.AgentChatSink{W: s.Portal}, runs: s.agentRuns},
		MCPForSession: func(ctx context.Context, sess routing.AgentSession) bool {
			return s.Portal.AgentSessionMCP(ctx, sess)
		},
		PublicURL:       agentGatewayURL(s.PublicURL),
		InstanceKey:     AgentInstanceKey,
		ServerAgentLost: s.agentServerLost,
		RevokeAreas: func(ctx context.Context, sessionID string) error {
			return s.Portal.RevokeAgentSessionAreas(ctx, sessionID)
		},
		AreaKeySessions: func(ctx context.Context) ([]string, error) {
			return s.Portal.AgentSessionsWithAreaKeys(ctx)
		},
		ProjectAccessLost: func(ctx context.Context) (map[string]string, error) {
			return s.Portal.ProjectAccessLostAgentSessions(ctx)
		},
		StateArea: func(ctx context.Context, sessionID, stateDir string) (bool, error) {
			return s.Portal.AgentSessionHasStateArea(ctx, sessionID, stateDir)
		},
		Logger: slog.Default(),
	}
}

// agentGatewayURL is the URL agent workloads reach the gateway by: the origin (scheme and
// host) of the public URL. OP_AI_GATEWAY_PUBLIC_URL carries the portal's base path for the
// mail links, but /v1, /mcp, /git, /vault/v1 and /broker are served at the origin, so a
// path is dropped (#585). Plain HTTP and the unconfigured default stay as they are; a value
// without a scheme and host is handed on trimmed.
func agentGatewayURL(publicURL string) string {
	raw := strings.TrimSpace(publicURL)
	u, err := url.Parse(raw)
	if err != nil || u.Scheme == "" || u.Host == "" {
		return strings.TrimRight(raw, "/")
	}
	return u.Scheme + "://" + u.Host
}

// RunAgentHub closes the chat turns a previous process left live (a turn that
// was running when the gateway stopped is lost: the session comes back ready
// and the chat marks the turn stop_reason "interrupted"), then runs the hub:
// it re-establishes the persisted sessions and runs the session timers until
// ctx ends.
func (s *Server) RunAgentHub(ctx context.Context) {
	if s.AgentHub == nil {
		return
	}
	if rows, err := s.Routes.ActiveAgentSessions(ctx); err != nil {
		slog.Error("agents: list active sessions to close their interrupted turns", "error", err)
	} else {
		for _, row := range rows {
			if row.ChatID == "" {
				continue
			}
			if err := s.Portal.AgentChatMarkInterrupted(ctx, row.ChatID); err != nil {
				slog.Warn("agents: close an interrupted turn", "session", row.ID, "error", err)
			}
		}
	}
	s.AgentHub.Run(ctx)
}

// stopAgentSessionAsync ends a session in the background (the caller may be
// running on the session's own goroutine).
func (s *Server) stopAgentSessionAsync(sessionID, reason string) {
	hub := s.AgentHub
	if hub == nil {
		return
	}
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), agentHubStopTimeout)
		defer cancel()
		if err := hub.Stop(ctx, sessionID, reason); err != nil && !errors.Is(err, acphub.ErrSessionEnded) {
			slog.Warn("agents: stop session", "session", sessionID, "reason", reason, "error", err)
		}
	}()
}

// agentHubTokens is the hub's Tokens over the portal's run tokens.
type agentHubTokens struct{ s *Server }

func (t agentHubTokens) Mint(ctx context.Context, sess routing.AgentSession) (string, error) {
	tpl, err := t.s.Routes.AgentTemplateByID(ctx, sess.TemplateID)
	if err != nil {
		return "", err
	}
	return t.s.Portal.MintRunToken(ctx, sess, portal.AgentRunTokenTTL(tpl))
}

func (t agentHubTokens) Plain(ctx context.Context, sessionID string) (string, error) {
	return t.s.Portal.RunTokenPlain(ctx, sessionID)
}

func (t agentHubTokens) Revoke(ctx context.Context, sessionID string) error {
	return t.s.Portal.RevokeRunToken(ctx, sessionID)
}

// ParentUsable asks the portal; while the agents module is off the answer is
// undecided for the parent and the session is ended module_disabled instead.
func (t agentHubTokens) ParentUsable(ctx context.Context, sess routing.AgentSession) (bool, error) {
	ok, err := t.s.Portal.AgentParentUsable(ctx, sess)
	if errors.Is(err, portal.ErrAgentsModuleDisabled) {
		t.s.stopAgentSessionAsync(sess.ID, routing.AgentEndModuleDisabled)
	}
	return ok, err
}

// agentHubEnv is the hub's Env over the portal.
type agentHubEnv struct{ s *Server }

// InstanceEnv builds the session's environment and, when its chat has areas and the
// workload server's agent declares area_sync, its areas (portal.AgentSessionAreas, encoded
// for X-OP-Instance-Areas); an instance with areas also gets OP_WORKSPACE_DIR. Neither is
// logged.
func (e agentHubEnv) InstanceEnv(ctx context.Context, sess routing.AgentSession, runToken string) (acphub.InstanceSpec, error) {
	areas, err := e.s.Portal.AgentSessionAreas(ctx, sess)
	if err != nil {
		return acphub.InstanceSpec{}, err
	}
	header, err := portal.EncodeInstanceAreas(areas)
	if err != nil {
		return acphub.InstanceSpec{}, err
	}
	env, err := e.s.Portal.AgentInstanceEnv(ctx, sess, runToken, agentGatewayURL(e.s.PublicURL), areas)
	if err != nil {
		return acphub.InstanceSpec{}, err
	}
	return acphub.InstanceSpec{Env: env, Areas: header}, nil
}

// agentChatHooks is the portal chat sink plus the run registry's view of the
// turns: the user message a chat run prompted binds the run to the turn, the
// commit ends it.
type agentChatHooks struct {
	inner acphub.ChatSink
	runs  *agentRunRegistry
}

func (h agentChatHooks) AppendTurn(ctx context.Context, chatID string, msg acphub.ChatMessage) error {
	err := h.inner.AppendTurn(ctx, chatID, msg)
	h.runs.turnStarted(chatID, msg.From)
	return err
}

func (h agentChatHooks) Checkpoint(ctx context.Context, chatID string, live acphub.ChatMessage) error {
	return h.inner.Checkpoint(ctx, chatID, live)
}

func (h agentChatHooks) Commit(ctx context.Context, chatID string, final acphub.ChatMessage) error {
	err := h.inner.Commit(ctx, chatID, final)
	h.runs.turnEnded(chatID, final)
	return err
}

// ---- agent chat runs ----

// Agent run statuses (the chat run vocabulary).
const (
	agentRunRunning   = "running"
	agentRunCompleted = "completed"
	agentRunCanceled  = "canceled"
	agentRunError     = "error"
)

// agentRun is one prompt of a portal agent chat: the turn it started, from the
// POST until the turn's commit.
type agentRun struct {
	ID        string
	ChatID    string
	UserID    string
	SessionID string
	startedAt time.Time

	mu         sync.Mutex
	status     string
	stopReason string
	errMsg     string
	endedAt    time.Time
	done       chan struct{}
}

func (r *agentRun) frontendID() acphub.FrontendID {
	return acphub.FrontendID(agentRunFrontendPrefix + r.ID)
}

// view is the run's status, stop reason, error and age.
func (r *agentRun) view() (status, stopReason, errMsg string, elapsedMs int64) {
	r.mu.Lock()
	defer r.mu.Unlock()
	end := time.Now()
	if !r.endedAt.IsZero() {
		end = r.endedAt
	}
	return r.status, r.stopReason, r.errMsg, end.Sub(r.startedAt).Milliseconds()
}

// finish ends the run once; false when it had ended already.
func (r *agentRun) finish(status, stopReason, errMsg string) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.status != agentRunRunning {
		return false
	}
	r.status, r.stopReason, r.errMsg, r.endedAt = status, stopReason, errMsg, time.Now()
	close(r.done)
	return true
}

// agentRunRegistry holds the portal agent chat runs: by id, and per chat the
// run whose turn is live.
type agentRunRegistry struct {
	mu     sync.Mutex
	byID   map[string]*agentRun
	active map[string]*agentRun
	evict  time.Duration
}

func newAgentRunRegistry() *agentRunRegistry {
	return &agentRunRegistry{byID: map[string]*agentRun{}, active: map[string]*agentRun{}, evict: runEvictionDelay}
}

func (g *agentRunRegistry) add(userID, chatID, sessionID string) *agentRun {
	r := &agentRun{
		ID: "run_" + compactHex(16), ChatID: chatID, UserID: userID, SessionID: sessionID, startedAt: time.Now(),
		status: agentRunRunning, done: make(chan struct{}),
	}
	g.mu.Lock()
	g.byID[r.ID] = r
	g.mu.Unlock()
	return r
}

func (g *agentRunRegistry) remove(r *agentRun) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.byID[r.ID] == r {
		delete(g.byID, r.ID)
	}
	if g.active[r.ChatID] == r {
		delete(g.active, r.ChatID)
	}
}

// get is the user's run in chat.
func (g *agentRunRegistry) get(userID, chatID, runID string) *agentRun {
	g.mu.Lock()
	defer g.mu.Unlock()
	r := g.byID[runID]
	if r == nil || r.UserID != userID || r.ChatID != chatID {
		return nil
	}
	return r
}

// turnStarted binds the run that sent the prompt to the chat's live turn.
func (g *agentRunRegistry) turnStarted(chatID string, from acphub.FrontendID) {
	id, ok := strings.CutPrefix(string(from), agentRunFrontendPrefix)
	if !ok {
		return
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	if r := g.byID[id]; r != nil && r.ChatID == chatID {
		g.active[chatID] = r
	}
}

// turnEnded finishes the chat's live run with the turn's outcome.
func (g *agentRunRegistry) turnEnded(chatID string, final acphub.ChatMessage) {
	g.mu.Lock()
	r := g.active[chatID]
	delete(g.active, chatID)
	g.mu.Unlock()
	if r == nil {
		return
	}
	status := agentRunCompleted
	switch {
	case final.Error != "":
		status = agentRunError
	case final.StopReason == "cancelled":
		status = agentRunCanceled
	}
	g.finish(r, status, final.StopReason, final.Error)
}

// finish ends r and drops it after the eviction delay, so a late subscriber
// still learns how it ended.
func (g *agentRunRegistry) finish(r *agentRun, status, stopReason, errMsg string) {
	if r.finish(status, stopReason, errMsg) {
		time.AfterFunc(g.evict, func() { g.remove(r) })
	}
}

// activeForUser lists the user's running agent runs.
func (g *agentRunRegistry) activeForUser(userID string) []*agentRun {
	g.mu.Lock()
	defer g.mu.Unlock()
	var out []*agentRun
	for _, r := range g.byID {
		if r.UserID != userID {
			continue
		}
		if st, _, _, _ := r.view(); st == agentRunRunning {
			out = append(out, r)
		}
	}
	return out
}

// chatActive reports whether the user's chat has a running agent run.
func (g *agentRunRegistry) chatActive(userID, chatID string) bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	for _, r := range g.byID {
		if r.UserID == userID && r.ChatID == chatID {
			if st, _, _, _ := r.view(); st == agentRunRunning {
				return true
			}
		}
	}
	return false
}

// forSession is the user's running run on a session, or nil.
func (g *agentRunRegistry) forSession(userID, sessionID string) *agentRun {
	g.mu.Lock()
	defer g.mu.Unlock()
	for _, r := range g.byID {
		if r.UserID == userID && r.SessionID == sessionID {
			if st, _, _, _ := r.view(); st == agentRunRunning {
				return r
			}
		}
	}
	return nil
}

// EndProjectMemberAgentSessions ends, with reason, every running agent session
// of userID whose chat belongs to project projectID: the portal's project
// member hook (member_removed: a member left or was removed, or the project was
// deleted; role_changed: the member got another role). The stops run in the
// background, each through the normal end, which stops the instance (its final
// push) and then revokes the session's area keys.
func (s *Server) EndProjectMemberAgentSessions(ctx context.Context, projectID, userID, reason string) {
	if s.AgentHub == nil || s.Portal == nil {
		return
	}
	endProjectMemberAgentSessions(ctx, s.Portal.ProjectMemberAgentSessions, s.stopAgentSessionAsync, projectID, userID, reason)
}

func endProjectMemberAgentSessions(ctx context.Context, list func(ctx context.Context, projectID, userID string) ([]string, error),
	stop func(sessionID, reason string), projectID, userID, reason string,
) {
	// A row that could not be decided is skipped by the list and reported in err; the
	// decided sessions still end.
	ids, err := list(ctx, projectID, userID)
	if err != nil {
		slog.Error("agents: list a project member's sessions", "project", projectID, "reason", reason, "error", err)
	}
	for _, id := range ids {
		stop(id, reason)
	}
}
