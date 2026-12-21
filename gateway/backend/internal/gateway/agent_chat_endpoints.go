// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package gateway

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"op-ai-gateway/internal/acp"
	"op-ai-gateway/internal/acphub"
	"op-ai-gateway/internal/apierror"
	"op-ai-gateway/internal/auth"
	"op-ai-gateway/internal/portal"
	"op-ai-gateway/internal/routing"
	"op-ai-gateway/internal/store"
	"slices"
	"strings"
	"sync"
	"time"
)

// Agent chats in the portal chat run endpoints (spec §4), the session API and
// task runs (spec §8). An agent chat is a chat whose settings carry
// agent_template_id: its first run starts the session, later runs prompt it,
// its approvals answer the agent's permission requests, and its run events
// stream the session's events.

const (
	pathPortalAgentSessions = "/api/portal/agents/sessions"
	// agentChatBackgroundTimeout bounds the work a first run or a task does
	// after the 201: waiting for the session and sending the prompt.
	agentChatBackgroundTimeout = 15 * time.Minute
	agentSSEBuffer             = 64
	agentSSEHeartbeat          = 25 * time.Second
	maxAgentTaskBodyBytes      = 1 << 20
)

// agentSessionErrRows map the agent session sentinels; the template rows (not
// found, module off) come along.
var agentSessionErrRows = slices.Concat([]errRow{
	{err: portal.ErrAgentParentRequired, status: http.StatusBadRequest, code: "portal.run_as_token_required", msg: "an agent session needs a parent token (run_as_token_id)"},
	{err: portal.ErrAgentAccessNone, status: http.StatusForbidden, code: "agents.access_none", msg: "the parent token has no access to this agent template"},
	{err: portal.ErrAgentRepoNotAllowed, status: http.StatusBadRequest, code: "agents.repo_not_allowed", msg: "the template does not allow this repository"},
	{err: portal.ErrAgentSessionNotFound, status: http.StatusNotFound, code: "agents.session_not_found", msg: "agent session not found"},
	{err: portal.ErrAgentServiceNotSupported, status: http.StatusBadRequest, code: "agents.service_not_supported", msg: "agent sessions belong to a user"},
	{err: portal.ErrAgentKeyRequired, status: http.StatusConflict, code: "agents.key_required", msg: "agent sessions need the capture encryption key"},
	{err: portal.ErrVaultEntryNotUsable, status: http.StatusBadRequest, code: "vault.entry_not_usable", msg: "a selected vault entry is not usable"},
	{err: portal.ErrVaultNameAmbiguous, status: http.StatusBadRequest, code: "vault.name_ambiguous", msg: "two selected vault entries have the same name"},
	{err: acphub.ErrMaxSessions, status: http.StatusConflict, code: "agents.max_sessions", msg: "the template's session limit is reached"},
	{err: acphub.ErrBusy, status: http.StatusConflict, code: "portal.agent_session_busy", msg: "the agent session is running a turn"},
	{err: acphub.ErrNotReady, status: http.StatusConflict, code: "portal.agent_session_busy", msg: "the agent session is not ready yet"},
	{err: acphub.ErrSessionEnded, status: http.StatusConflict, code: "portal.agent_session_ended", msg: "the agent session has ended"},
	{err: acphub.ErrSessionNotFound, status: http.StatusConflict, code: "portal.agent_session_ended", msg: "the agent session has ended"},
	{err: acphub.ErrParentUnknown, status: http.StatusServiceUnavailable, code: "agents.parent_unknown", msg: "the parent token could not be checked"},
	{err: acphub.ErrPermissionResolved, status: http.StatusConflict, code: "chat.no_pending_approval", msg: "no pending approval for this call"},
	{err: acphub.ErrPermissionNotFound, status: http.StatusConflict, code: "chat.no_pending_approval", msg: "no pending approval for this call"},
	{err: acphub.ErrInvalidOption, status: http.StatusBadRequest, code: "chat.approval_option_invalid", msg: "the option is not offered"},
	{err: acphub.ErrInvalidAnswer, status: http.StatusBadRequest, code: "chat.approval_option_invalid", msg: "the answer must be a JSON object"},
	{err: errAgentPromptInvalid, status: http.StatusBadRequest, code: "agents.prompt_invalid", msg: "the prompt must carry text"},
	{err: errAgentHubUnavailable, status: http.StatusServiceUnavailable, code: "agents.hub_unavailable", msg: "agent sessions are not available on this server"},
}, agentTemplateErrRows, portalRunErrRows)

var (
	errAgentPromptInvalid  = errors.New("agents.prompt_invalid")
	errAgentHubUnavailable = errors.New("agents.hub_unavailable")
)

func writeAgentSessionError(w http.ResponseWriter, err error) {
	writeMappedError(w, err, agentSessionErrRows, http.StatusInternalServerError, codeAgentFailed, "agent request failed")
}

// agentPromptBlocks turns a chat user message (a string, or parts of which the
// text parts count) into ACP text blocks; false when there is no text.
func agentPromptBlocks(raw json.RawMessage) ([]acp.ContentBlock, bool) {
	text := strings.TrimSpace(portal.MessageText(raw))
	if text == "" {
		return nil, false
	}
	return []acp.ContentBlock{{Type: "text", Text: text}}, true
}

// agentChatOf reports whether the run start addresses an agent chat: the
// request names a template, or the stored settings do.
func (s *Server) agentChatOf(ctx context.Context, token auth.Token, chatID string, req startRunRequest) (portal.ChatRunSettings, bool, error) {
	stored, err := s.Portal.AgentChatSettings(ctx, token, chatID)
	if err != nil {
		return portal.ChatRunSettings{}, false, err
	}
	return stored, stored.AgentTemplateID != "" || req.Settings.AgentTemplateID != "", nil
}

// startAgentChatRun is POST /api/portal/chats/{id}/runs on an agent chat. The
// first run (or one with new_session after the session ended) checks the start
// and launches the session, answering once its row exists; the prompt follows
// when the session is ready. A later run prompts the chat's session: 409
// portal.agent_session_busy while a turn runs, 409 portal.agent_session_ended
// once it ended.
func (s *Server) startAgentChatRun(w http.ResponseWriter, r *http.Request, token auth.Token, chatID string, req startRunRequest) {
	if !s.requireAgentsModule(w, r) {
		return
	}
	hub := s.AgentHub
	if hub == nil {
		writeAgentSessionError(w, errAgentHubUnavailable)
		return
	}
	blocks, ok := agentPromptBlocks(req.UserMessage)
	if !ok {
		writeAgentSessionError(w, errAgentPromptInvalid)
		return
	}
	ctx := r.Context()
	// One start per chat at a time: two first runs racing must not start two sessions.
	lock := chatApprovalLock(chatID)
	lock.Lock()
	defer lock.Unlock()
	stored, err := s.Portal.AgentChatSettings(ctx, token, chatID)
	if err != nil {
		writeAgentSessionError(w, err)
		return
	}
	if stored.AgentSessionID != "" {
		sess, err := s.Routes.AgentSessionByID(ctx, stored.AgentSessionID)
		switch {
		case err == nil && sess.UserID != token.UserID:
			writeAgentSessionError(w, portal.ErrChatNotFound)
			return
		case err == nil && sess.State != routing.AgentStateEnded && sess.State != routing.AgentStateFailed:
			s.promptAgentChat(w, r, token, chatID, sess.ID, blocks)
			return
		case err != nil && !isStoreNotFound(err):
			writeAgentSessionError(w, err)
			return
		case !req.NewSession:
			writeAgentSessionError(w, acphub.ErrSessionEnded)
			return
		}
	}
	if req.Settings.AgentTemplateID == "" {
		req.Settings.AgentTemplateID = stored.AgentTemplateID
	}
	if req.Settings.RunAsTokenID == "" {
		req.Settings.RunAsTokenID = stored.RunAsTokenID
	}
	if req.Settings.Repo == nil {
		req.Settings.Repo = stored.Repo
	}
	if req.Settings.VaultEntryIDs == nil {
		req.Settings.VaultEntryIDs = stored.VaultEntryIDs
	}
	plan, err := s.Portal.PrepareAgentStart(ctx, token, portal.AgentStartInput{
		TemplateID: req.Settings.AgentTemplateID, Repo: req.Settings.Repo, ParentTokenID: req.Settings.RunAsTokenID,
		VaultEntryIDs: req.Settings.VaultEntryIDs,
	})
	if err != nil {
		writeAgentSessionError(w, err)
		return
	}
	row, wait, err := s.launchAgentSession(ctx, token, plan, chatID, routing.AgentOriginPortal)
	if err != nil {
		writeAgentSessionError(w, err)
		return
	}
	run := s.agentRuns.add(token.UserID, chatID, row.ID)
	go s.agentFirstTurn(run, wait, blocks)
	writeJSON(w, http.StatusCreated, startRunResponse{RunID: run.ID, ChatID: chatID, Status: agentRunRunning, Kind: "agent"})
}

func isStoreNotFound(err error) bool {
	return errors.Is(err, store.ErrNotFound)
}

// launchAgentSession launches the session of plan for chatID and stores its
// settings in the chat. A chat that cannot take them stops the session again.
func (s *Server) launchAgentSession(ctx context.Context, token auth.Token, plan portal.AgentStartPlan, chatID, origin string) (routing.AgentSession, func(context.Context) (routing.AgentSession, error), error) {
	row, wait, err := s.AgentHub.Launch(ctx, acphub.StartRequest{
		UserID: plan.UserID, TemplateID: plan.Template.ID, ParentTokenID: plan.ParentTokenID, Origin: origin, ChatID: chatID,
		Repo: acphub.RepoSpec{URL: plan.RepoURL, Ref: plan.RepoRef}, VaultEntryIDs: plan.VaultEntryIDs, Template: plan.Template,
	})
	if err != nil {
		return routing.AgentSession{}, nil, err
	}
	vault := slices.Clone(plan.VaultEntryIDs)
	if vault == nil {
		vault = []string{}
	}
	if err := s.Portal.BindAgentChat(ctx, token, chatID, portal.ChatRunSettings{
		AgentTemplateID: plan.Template.ID, AgentSessionID: row.ID, RunAsTokenID: plan.ParentTokenID,
		Repo: &portal.AgentRepoInput{URL: plan.RepoURL, Ref: plan.RepoRef}, VaultEntryIDs: &vault,
	}); err != nil {
		s.stopAgentSessionAsync(row.ID, routing.AgentEndUserStopped)
		return routing.AgentSession{}, nil, err
	}
	return row, wait, nil
}

// agentFirstTurn waits for a launched session and sends the run's prompt. A
// start that fails, or a prompt the session does not take, is written into
// the chat as the prompt and an error answer, which also ends the run.
func (s *Server) agentFirstTurn(run *agentRun, wait func(context.Context) (routing.AgentSession, error), blocks []acp.ContentBlock) {
	ctx, cancel := context.WithTimeout(context.Background(), agentChatBackgroundTimeout)
	defer cancel()
	row, err := wait(ctx)
	if err == nil {
		err = s.AgentHub.Prompt(ctx, row.ID, run.frontendID(), blocks)
	}
	if err == nil {
		return
	}
	detail := agentStartFailure(err)
	s.recordAgentFailure(ctx, run.ChatID, run.frontendID(), blocks, detail)
	s.agentRuns.finish(run, agentRunError, "", detail)
}

// agentStartFailure is the chat's words for a failed start or prompt.
func agentStartFailure(err error) string {
	var se *acphub.StartError
	switch {
	case errors.As(err, &se) && se.Detail != "":
		return "the agent session could not start (" + se.EndReason + "): " + se.Detail
	case errors.As(err, &se):
		return "the agent session could not start (" + se.EndReason + ")"
	case errors.Is(err, context.DeadlineExceeded):
		return "the agent session did not become ready in time"
	default:
		return "the agent session did not take the prompt"
	}
}

// recordAgentFailure writes the prompt and an error answer into the chat.
func (s *Server) recordAgentFailure(ctx context.Context, chatID string, from acphub.FrontendID, blocks []acp.ContentBlock, detail string) {
	sink := agentChatHooks{inner: portal.AgentChatSink{W: s.Portal}, runs: s.agentRuns}
	if err := sink.AppendTurn(ctx, chatID, acphub.ChatMessage{Role: acphub.RoleUser, From: from, Prompt: blocks}); err != nil {
		slog.Warn("agents: record a failed start", "chat", chatID, "error", err)
		return
	}
	if err := sink.Commit(ctx, chatID, acphub.ChatMessage{Role: acphub.RoleAssistant, Error: detail}); err != nil {
		slog.Warn("agents: record a failed start", "chat", chatID, "error", err)
	}
}

// promptAgentChat prompts the chat's live session as a new run.
func (s *Server) promptAgentChat(w http.ResponseWriter, r *http.Request, token auth.Token, chatID, sessionID string, blocks []acp.ContentBlock) {
	run := s.agentRuns.add(token.UserID, chatID, sessionID)
	if err := s.AgentHub.Prompt(r.Context(), sessionID, run.frontendID(), blocks); err != nil {
		s.agentRuns.remove(run)
		writeAgentSessionError(w, err)
		return
	}
	writeJSON(w, http.StatusCreated, startRunResponse{RunID: run.ID, ChatID: chatID, Status: agentRunRunning, Kind: "agent"})
}

// agentApprovalRequest is POST /api/portal/chats/{id}/approvals on an agent
// chat: per pending request (call_id) the chosen option, or for a form
// elicitation the response object ({"action", "content"}).
type agentApprovalRequest struct {
	Decisions []struct {
		CallID   string          `json:"call_id"`
		OptionID string          `json:"option_id"`
		Response json.RawMessage `json:"response,omitempty"`
	} `json:"decisions"`
}

// answerAgentApprovals answers the agent's pending requests; the first answer
// wins (an answered request is 409 chat.no_pending_approval).
func (s *Server) answerAgentApprovals(w http.ResponseWriter, stored portal.ChatRunSettings, raw []byte) {
	if s.AgentHub == nil {
		writeAgentSessionError(w, errAgentHubUnavailable)
		return
	}
	var req agentApprovalRequest
	if err := json.Unmarshal(raw, &req); err != nil {
		writeJSON(w, http.StatusBadRequest, apierror.Response(codeRequestInvalidJSON, err.Error(), ""))
		return
	}
	if len(req.Decisions) == 0 || stored.AgentSessionID == "" {
		writeAgentSessionError(w, acphub.ErrPermissionNotFound)
		return
	}
	from := acphub.FrontendID(agentSSEFrontendPrefix + "approval")
	for _, d := range req.Decisions {
		var err error
		if len(d.Response) > 0 {
			err = s.AgentHub.AnswerElicitation(stored.AgentSessionID, d.CallID, d.Response, from)
		} else {
			err = s.AgentHub.AnswerPermission(stored.AgentSessionID, d.CallID, d.OptionID, from)
		}
		if err != nil {
			writeAgentSessionError(w, err)
			return
		}
	}
	writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
}

// ---- run events ----

// sseFrontend is one SSE stream attached to a session.
type sseFrontend struct {
	id       acphub.FrontendID
	ch       chan acphub.Event
	gone     chan struct{}
	dropped  chan struct{}
	dropOnce sync.Once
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

func (f *sseFrontend) Deliver(e acphub.Event) {
	select {
	case f.ch <- e:
	case <-f.gone:
	}
}

// Dropped: the hub dropped the stream for falling behind; the handler closes
// it so the browser reconnects and attaches again for a fresh snapshot.
func (f *sseFrontend) Dropped() { f.dropOnce.Do(func() { close(f.dropped) }) }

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

// handleAgentRunEvents streams an agent chat run: a snapshot (state, pending
// requests, the live turn), then agent_update, agent_permission,
// agent_elicitation, agent_permission_resolved and agent_state as they happen,
// and done when the turn ends (with its stop reason) or the session ends. A
// stream the hub drops for being slow is closed without done: the browser
// reconnects.
func (s *Server) handleAgentRunEvents(w http.ResponseWriter, r *http.Request, run *agentRun) {
	flusher, ok := w.(http.Flusher)
	if !ok {
		writeJSON(w, http.StatusInternalServerError, apierror.Response("usage.stream_unsupported", "streaming unsupported", ""))
		return
	}
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("Connection", "keep-alive")
	w.WriteHeader(http.StatusOK)
	_ = http.NewResponseController(w).SetWriteDeadline(time.Time{})

	f := newSSEFrontend()
	defer close(f.gone)
	snap, detach, err := s.AgentHub.Attach(run.SessionID, f)
	if err == nil {
		defer detach()
	} else {
		snap = acphub.Snapshot{SessionID: run.SessionID, State: routing.AgentStateEnded}
		if row, rerr := s.Routes.AgentSessionByID(r.Context(), run.SessionID); rerr == nil {
			snap.State, snap.EndReason = row.State, row.EndReason
		}
	}
	status, _, _, elapsed := run.view()
	if !writeAgentEvent(w, flusher, "snapshot", agentSnapshot(snap, status, elapsed)) {
		return
	}
	if status != agentRunRunning || err != nil {
		writeAgentEvent(w, flusher, "done", agentDone(run, snap.EndReason))
		return
	}
	heartbeat := time.NewTicker(agentSSEHeartbeat)
	defer heartbeat.Stop()
	for {
		select {
		case <-r.Context().Done():
			return
		case <-f.dropped:
			return
		case ev := <-f.ch:
			if !s.writeAgentHubEvent(w, flusher, run, ev) {
				return
			}
		case <-heartbeat.C:
			if _, err := io.WriteString(w, ": ping\n\n"); err != nil {
				return
			}
			flusher.Flush()
		}
	}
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

func agentDone(run *agentRun, endReason string) agentDoneDTO {
	status, stopReason, errMsg, elapsed := run.view()
	if status == agentRunRunning {
		status = agentRunCanceled
	}
	return agentDoneDTO{Kind: "agent", Status: status, StopReason: stopReason, Error: errMsg, EndReason: endReason, ElapsedMs: elapsed}
}

// writeAgentHubEvent writes one hub event; false ends the stream (after done,
// or a failed write).
func (s *Server) writeAgentHubEvent(w http.ResponseWriter, flusher http.Flusher, run *agentRun, ev acphub.Event) bool {
	switch ev.Kind {
	case acphub.EventAgentUpdate:
		return writeAgentEvent(w, flusher, "agent_update", map[string]any{"update": ev.Raw})
	case acphub.EventPermission, acphub.EventElicitation:
		return writeAgentEvent(w, flusher, ev.Kind, map[string]any{"request_id": ev.RequestID, "params": ev.Raw})
	case acphub.EventPermissionResolved:
		var res struct {
			Outcome json.RawMessage `json:"outcome"`
		}
		_ = json.Unmarshal(ev.Raw, &res)
		return writeAgentEvent(w, flusher, ev.Kind, map[string]any{"request_id": ev.RequestID, "outcome": res.Outcome})
	case acphub.EventState:
		var detail struct {
			Detail string `json:"detail"`
		}
		_ = json.Unmarshal(ev.Raw, &detail)
		if !writeAgentEvent(w, flusher, ev.Kind, map[string]any{"state": ev.State, "end_reason": ev.EndReason, "detail": detail.Detail}) {
			return false
		}
		if ev.State == routing.AgentStateEnded || ev.State == routing.AgentStateFailed {
			writeAgentEvent(w, flusher, "done", agentDone(run, ev.EndReason))
			return false
		}
		return true
	case acphub.EventTurnEnd:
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
		_, _, _, done.ElapsedMs = run.view()
		writeAgentEvent(w, flusher, "done", done)
		return false
	default:
		return true
	}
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

// ---- the session API ----

// handlePortalAgentSessions backs GET /api/portal/agents/sessions: the
// caller's sessions; ?all=1 the sessions of the templates it manages, metadata
// only.
func (s *Server) handlePortalAgentSessions(w http.ResponseWriter, r *http.Request) {
	token, ok := s.requireWebScope(w, r, scopeGatewayUse)
	if !ok || !s.requireAgentsModule(w, r) {
		return
	}
	if !requireMethod(w, r, http.MethodGet) {
		return
	}
	list, err := s.Portal.ListAgentSessions(r.Context(), token, r.URL.Query().Get("all") == "1")
	if err != nil {
		writeAgentSessionError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, list)
}

// handlePortalAgentSessionItem backs GET /api/portal/agents/sessions/{id} and
// POST /api/portal/agents/sessions/{id}/stop (the owner, or a manager of the
// template for a force stop).
func (s *Server) handlePortalAgentSessionItem(w http.ResponseWriter, r *http.Request) {
	token, ok := s.requireWebScope(w, r, scopeGatewayUse)
	if !ok || !s.requireAgentsModule(w, r) {
		return
	}
	parts := strings.Split(strings.Trim(strings.TrimPrefix(r.URL.Path, pathPortalAgentSessions+"/"), "/"), "/")
	switch {
	case len(parts) == 1 && parts[0] != "":
		if !requireMethod(w, r, http.MethodGet) {
			return
		}
		dto, err := s.Portal.GetAgentSession(r.Context(), token, parts[0])
		if err != nil {
			writeAgentSessionError(w, err)
			return
		}
		writeJSON(w, http.StatusOK, dto)
	case len(parts) == 2 && parts[0] != "" && parts[1] == "stop":
		if !requireMethod(w, r, http.MethodPost) {
			return
		}
		s.stopAgentSession(w, r, token, parts[0])
	default:
		writeJSON(w, http.StatusNotFound, apierror.Response("portal.not_found", "not found", ""))
	}
}

func (s *Server) stopAgentSession(w http.ResponseWriter, r *http.Request, token auth.Token, id string) {
	sess, err := s.Portal.AuthorizeAgentSessionStop(r.Context(), token, id)
	if err != nil {
		writeAgentSessionError(w, err)
		return
	}
	if sess.State == routing.AgentStateEnded || sess.State == routing.AgentStateFailed {
		writeAgentSessionError(w, acphub.ErrSessionEnded)
		return
	}
	if s.AgentHub == nil {
		writeAgentSessionError(w, errAgentHubUnavailable)
		return
	}
	if err := s.AgentHub.Stop(r.Context(), sess.ID, routing.AgentEndUserStopped); err != nil {
		writeAgentSessionError(w, err)
		return
	}
	dto, err := s.Portal.GetAgentSession(r.Context(), token, sess.ID)
	if err != nil {
		writeAgentSessionError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, dto)
}

// agentTaskRequest is POST /api/portal/agents/{slug}/tasks (spec §8).
type agentTaskRequest struct {
	Prompt        string                 `json:"prompt"`
	Repo          *portal.AgentRepoInput `json:"repo"`
	ParentTokenID string                 `json:"parent_token_id"`
	VaultEntryIDs *[]string              `json:"vault_entry_ids"`
}

// handleAgentTask starts a task run: a session with its own chat that gets the
// prompt and ends task_done when the turn ends. 201 {session_id, chat_id}.
func (s *Server) handleAgentTask(w http.ResponseWriter, r *http.Request, token auth.Token, slug string) {
	if !requireMethod(w, r, http.MethodPost) {
		return
	}
	if s.AgentHub == nil {
		writeAgentSessionError(w, errAgentHubUnavailable)
		return
	}
	raw, ok := readRawJSONLimit(w, r, maxAgentTaskBodyBytes)
	if !ok {
		return
	}
	var req agentTaskRequest
	if err := json.Unmarshal(raw, &req); err != nil {
		writeJSON(w, http.StatusBadRequest, apierror.Response(codeRequestInvalidJSON, err.Error(), ""))
		return
	}
	text := strings.TrimSpace(req.Prompt)
	if text == "" {
		writeAgentSessionError(w, errAgentPromptInvalid)
		return
	}
	ctx := r.Context()
	tpl, err := s.Routes.AgentTemplateBySlug(ctx, slug)
	if err != nil {
		if isStoreNotFound(err) {
			err = portal.ErrAgentNotFound
		}
		writeAgentSessionError(w, err)
		return
	}
	plan, err := s.Portal.PrepareAgentStart(ctx, token, portal.AgentStartInput{
		TemplateID: tpl.ID, Repo: req.Repo, ParentTokenID: req.ParentTokenID, VaultEntryIDs: req.VaultEntryIDs,
	})
	if err != nil {
		writeAgentSessionError(w, err)
		return
	}
	chatID, err := s.Portal.CreateAgentChat(ctx, token, text, portal.ChatRunSettings{AgentTemplateID: tpl.ID, RunAsTokenID: plan.ParentTokenID})
	if err != nil {
		writeAgentSessionError(w, err)
		return
	}
	row, wait, err := s.launchAgentSession(ctx, token, plan, chatID, routing.AgentOriginTask)
	if err != nil {
		if derr := s.Portal.DeleteChat(context.WithoutCancel(ctx), token, chatID); derr != nil {
			slog.Warn("agents: drop the chat of a task that did not start", "chat", chatID, "error", derr)
		}
		writeAgentSessionError(w, err)
		return
	}
	go s.agentTaskTurn(row.ID, chatID, wait, []acp.ContentBlock{{Type: "text", Text: text}})
	writeJSON(w, http.StatusCreated, map[string]string{"session_id": row.ID, "chat_id": chatID})
}

// agentTaskTurn waits for the task's session and sends its prompt; the hub
// ends the session when the turn ends. A failure is written into the chat and
// ends the session.
func (s *Server) agentTaskTurn(sessionID, chatID string, wait func(context.Context) (routing.AgentSession, error), blocks []acp.ContentBlock) {
	ctx, cancel := context.WithTimeout(context.Background(), agentChatBackgroundTimeout)
	defer cancel()
	from := acphub.FrontendID(agentTaskFrontendID + sessionID)
	_, err := wait(ctx)
	if err == nil {
		err = s.AgentHub.Prompt(ctx, sessionID, from, blocks)
	}
	if err == nil {
		return
	}
	s.recordAgentFailure(ctx, chatID, from, blocks, agentStartFailure(err))
	s.stopAgentSessionAsync(sessionID, routing.AgentEndTaskDone)
}

// stopAgentChatSession stops the live session of an agent chat before the chat
// is deleted. A chat that is no agent chat, or whose session ended, is a no-op.
func (s *Server) stopAgentChatSession(ctx context.Context, token auth.Token, chatID string) error {
	if s.Portal == nil || s.Routes == nil || s.AgentHub == nil {
		return nil
	}
	stored, err := s.Portal.AgentChatSettings(ctx, token, chatID)
	if err != nil || stored.AgentSessionID == "" {
		return err
	}
	sess, err := s.Routes.AgentSessionByID(ctx, stored.AgentSessionID)
	switch {
	case isStoreNotFound(err):
		return nil
	case err != nil:
		return err
	case sess.UserID != token.UserID || sess.State == routing.AgentStateEnded || sess.State == routing.AgentStateFailed:
		return nil
	}
	err = s.AgentHub.Stop(ctx, sess.ID, routing.AgentEndUserStopped)
	if errors.Is(err, acphub.ErrSessionEnded) || errors.Is(err, acphub.ErrSessionNotFound) {
		return nil
	}
	return err
}
