// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package gateway

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"op-ai-gateway/internal/acp"
	"op-ai-gateway/internal/acphub"
	"op-ai-gateway/internal/apierror"
	"op-ai-gateway/internal/auth"
	"op-ai-gateway/internal/mcpgw"
	"op-ai-gateway/internal/portal"
	"op-ai-gateway/internal/routing"
	"op-ai-gateway/internal/store"
	"slices"
	"strings"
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
	maxAgentTaskBodyBytes      = 1 << 20
)

// agentSessionErrRows map the agent session sentinels; the template rows (not
// found, module off) come along.
var agentSessionErrRows = slices.Concat([]errRow{
	{err: portal.ErrAgentParentRequired, status: http.StatusBadRequest, code: "portal.run_as_token_required", msg: "an agent session needs a parent token (run_as_token_id)"},
	{err: portal.ErrAgentAccessNone, status: http.StatusForbidden, code: "agents.access_none", msg: "the parent token has no access to this agent template"},
	{err: portal.ErrAgentModelNotAllowed, status: http.StatusBadRequest, code: "agents.model_not_allowed", msg: "the token does not reach this model"},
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
	{err: acphub.ErrDocumentFull, status: http.StatusConflict, code: "portal.agent_document_full", msg: "the chat document is full; start a new chat"},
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
	// prev is the ended session a new_session run resumes; zero for a first run
	// and for a binding that is not the caller's own session on this chat.
	var prev routing.AgentSession
	if stored.AgentSessionID != "" {
		// Only the caller's own session bound to this very chat is prompted;
		// any other binding counts as no live session.
		sess, bound, err := s.boundAgentSession(ctx, token, chatID, stored.AgentSessionID)
		switch {
		case err != nil:
			writeAgentSessionError(w, err)
			return
		case bound && agentSessionLive(sess):
			s.promptAgentChat(w, r, token, chatID, sess.ID, blocks)
			return
		case !req.NewSession:
			writeAgentSessionError(w, acphub.ErrSessionEnded)
			return
		case bound:
			prev = sess
		}
	}
	if req.Settings.AgentTemplateID == "" {
		req.Settings.AgentTemplateID = stored.AgentTemplateID
	}
	if req.Settings.RunAsTokenID == "" {
		req.Settings.RunAsTokenID = stored.RunAsTokenID
	}
	// A model the request carries is checked by PrepareAgentStart (unreachable:
	// 400). Without one the chat's stored model is reused, but only while the
	// parent token still reaches it; otherwise it is dropped for this start, so a
	// stale choice cannot wedge the chat (the agent default applies).
	droppedModel := ""
	if req.Settings.Model == "" && stored.Model != "" {
		if s.storedModelReachable(ctx, token, req.Settings.RunAsTokenID, stored.Model) {
			req.Settings.Model = stored.Model
		} else {
			droppedModel = stored.Model
		}
	}
	if req.Settings.Repo == nil {
		req.Settings.Repo = stored.Repo
	}
	if req.Settings.VaultEntryIDs == nil {
		req.Settings.VaultEntryIDs = stored.VaultEntryIDs
	}
	plan, err := s.Portal.PrepareAgentStart(ctx, token, portal.AgentStartInput{
		TemplateID: req.Settings.AgentTemplateID, Repo: req.Settings.Repo, ParentTokenID: req.Settings.RunAsTokenID,
		VaultEntryIDs: req.Settings.VaultEntryIDs, Model: req.Settings.Model,
	})
	if err != nil {
		writeAgentSessionError(w, err)
		return
	}
	// The dropped choice stays in the chat settings: nothing is lost if the
	// token reaches the model again, and the next start re-checks it.
	bindModel := plan.Model
	if droppedModel != "" {
		bindModel = droppedModel
	}
	var resume acphub.ResumeSpec
	if prev.ID != "" {
		rp, err := s.Portal.PlanAgentResume(ctx, token, chatID, prev, plan)
		if err != nil {
			writeAgentSessionError(w, err)
			return
		}
		resume = acphub.ResumeSpec{
			Mode: rp.Mode, ResumedFrom: rp.ResumedFrom, ACPSessionID: rp.ACPSessionID,
			WorktreeKey: rp.WorktreeKey, Transcript: rp.Transcript,
		}
	}
	row, wait, err := s.launchAgentSession(ctx, token, plan, chatID, routing.AgentOriginPortal, bindModel, resume)
	if err != nil {
		writeAgentSessionError(w, err)
		return
	}
	if resume.Mode != "" {
		slog.Info("agents: session resumes", "session_id", row.ID, "from", resume.ResumedFrom, "mode", resume.Mode)
	}
	if droppedModel != "" {
		slog.Info("agents: stored model no longer reachable; using the agent default",
			"template_id", plan.Template.ID, "session_id", row.ID, "model", droppedModel)
	}
	run := s.agentRuns.add(token.UserID, chatID, row.ID)
	go s.agentFirstTurn(run, token, wait, blocks)
	writeJSON(w, http.StatusCreated, startRunResponse{RunID: run.ID, ChatID: chatID, Status: agentRunRunning, Kind: "agent"})
}

// storedModelReachable reports whether the parent token named by runAsID (a
// bearer is its own parent) still lists model among its agent models. A parent
// that cannot be resolved counts as not reaching it: PrepareAgentStart then
// answers the real refusal.
func (s *Server) storedModelReachable(ctx context.Context, token auth.Token, runAsID, model string) bool {
	parent := token
	if token.ID == "" {
		var err error
		if parent, err = s.Portal.AuthorizeRunAsToken(ctx, token, runAsID); err != nil {
			return false
		}
	}
	return slices.ContainsFunc(s.Portal.AgentModels(ctx, parent), func(m portal.ModelDTO) bool { return m.ID == model })
}

// boundAgentSession is the hub session an agent chat names, when it belongs to
// the caller and is bound to exactly this chat; bound is false for every other
// case (no session, an unknown one, another user's, another chat's), so a
// chat document can never point an operation at a session it does not own.
// Every agent operation on a chat goes through it: prompts, approvals and
// elicitation answers, cancel, stream attach and the stop before a delete.
func (s *Server) boundAgentSession(ctx context.Context, token auth.Token, chatID, sessionID string) (routing.AgentSession, bool, error) {
	if sessionID == "" || token.UserID == "" || s.Routes == nil {
		return routing.AgentSession{}, false, nil
	}
	sess, err := s.Routes.AgentSessionByID(ctx, sessionID)
	if isStoreNotFound(err) {
		return routing.AgentSession{}, false, nil
	}
	if err != nil {
		return routing.AgentSession{}, false, err
	}
	if sess.UserID != token.UserID || sess.ChatID != chatID {
		return routing.AgentSession{}, false, nil
	}
	return sess, true, nil
}

func agentSessionLive(sess routing.AgentSession) bool {
	return sess.State != routing.AgentStateEnded && sess.State != routing.AgentStateFailed
}

func isStoreNotFound(err error) bool {
	return errors.Is(err, store.ErrNotFound)
}

// launchAgentSession launches the session of plan for chatID and stores its
// settings in the chat. A chat that cannot take them stops the session again.
func (s *Server) launchAgentSession(ctx context.Context, token auth.Token, plan portal.AgentStartPlan, chatID, origin, bindModel string, resume acphub.ResumeSpec) (routing.AgentSession, func(context.Context) (routing.AgentSession, error), error) {
	row, wait, err := s.AgentHub.Launch(ctx, acphub.StartRequest{
		UserID: plan.UserID, TemplateID: plan.Template.ID, ParentTokenID: plan.ParentTokenID, Origin: origin, ChatID: chatID,
		Repo: acphub.RepoSpec{URL: plan.RepoURL, Ref: plan.RepoRef}, VaultEntryIDs: plan.VaultEntryIDs, Model: plan.Model, Template: plan.Template,
		Resume: resume,
	})
	if err != nil {
		return routing.AgentSession{}, nil, err
	}
	vault := slices.Clone(plan.VaultEntryIDs)
	if vault == nil {
		vault = []string{}
	}
	if err := s.Portal.BindAgentChat(ctx, token, chatID, portal.ChatRunSettings{
		AgentTemplateID: plan.Template.ID, AgentSessionID: row.ID, RunAsTokenID: plan.ParentTokenID, Model: bindModel,
		Repo: &portal.AgentRepoInput{URL: plan.RepoURL, Ref: plan.RepoRef}, VaultEntryIDs: &vault,
	}); err != nil {
		s.stopAgentSessionAsync(row.ID, routing.AgentEndUserStopped)
		return routing.AgentSession{}, nil, err
	}
	return row, wait, nil
}

// agentFirstTurn waits for a launched session and sends the run's prompt. A
// start that fails, or a prompt the session does not take, is written into
// the chat as the prompt and an error answer, which also ends the run. A
// resumed session records how it resumed on the chat's divider first (the hub
// may have corrected the mode), so no later write races the mark.
func (s *Server) agentFirstTurn(run *agentRun, owner auth.Token, wait func(context.Context) (routing.AgentSession, error), blocks []acp.ContentBlock) {
	ctx, cancel := context.WithTimeout(context.Background(), agentChatBackgroundTimeout)
	defer cancel()
	row, err := wait(ctx)
	if err == nil && row.ResumeMode != "" {
		if merr := s.Portal.MarkAgentResume(ctx, owner, run.ChatID, row.ID, row.ResumeMode); merr != nil {
			slog.Warn("agents: mark the resume divider", "session_id", row.ID, "chat", run.ChatID, "error", merr)
		}
	}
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
// wins (an answered request is 409 chat.no_pending_approval). Only the chat's
// owner answers, and only on the session bound to this chat: any other
// binding answers 409 chat.no_pending_approval like an unknown request.
func (s *Server) answerAgentApprovals(w http.ResponseWriter, r *http.Request, token auth.Token, chatID string, stored portal.ChatRunSettings, raw []byte) {
	if !s.requireAgentsModule(w, r) {
		return
	}
	if s.AgentHub == nil {
		writeAgentSessionError(w, errAgentHubUnavailable)
		return
	}
	var req agentApprovalRequest
	if err := json.Unmarshal(raw, &req); err != nil {
		writeJSON(w, http.StatusBadRequest, apierror.Response(codeRequestInvalidJSON, err.Error(), ""))
		return
	}
	sess, bound, err := s.boundAgentSession(r.Context(), token, chatID, stored.AgentSessionID)
	if err != nil {
		writeAgentSessionError(w, err)
		return
	}
	if len(req.Decisions) == 0 || !bound {
		writeAgentSessionError(w, acphub.ErrPermissionNotFound)
		return
	}
	from := acphub.FrontendID(agentSSEFrontendPrefix + "approval")
	for _, d := range req.Decisions {
		var err error
		if len(d.Response) > 0 {
			err = s.AgentHub.AnswerElicitation(sess.ID, d.CallID, d.Response, from)
		} else {
			err = s.AgentHub.AnswerPermission(sess.ID, d.CallID, d.OptionID, from)
		}
		if err != nil {
			writeAgentSessionError(w, err)
			return
		}
	}
	writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
}

// chatSyncState is one entry of GET /api/portal/chats/{id}/sync: the sync
// state of one of the agent session's working copies (mode, the path to the
// area -- direct or relay --, round-trip time, local changes not pushed yet,
// last push and pull, conflict copies, paused, and the last problem code). A
// file root has its root path; the session's state area has kind "state" and
// no root.
type chatSyncState struct {
	Root         string     `json:"root"`
	Kind         string     `json:"kind,omitempty"`
	Mode         string     `json:"mode"`
	Path         string     `json:"path"`
	RTTMillis    int        `json:"rtt_ms"`
	PendingLocal int        `json:"pending_local"`
	LastPush     *time.Time `json:"last_push"`
	LastPull     *time.Time `json:"last_pull"`
	Conflicts    int        `json:"conflicts"`
	Paused       bool       `json:"paused"`
	Error        string     `json:"error"`
}

// chatSyncTimeout bounds the router call of a sync state read.
const chatSyncTimeout = 5 * time.Second

// handleChatSync is GET /api/portal/chats/{id}/sync: the sync state per root of
// the chat's live agent session, {"data":[...]}. Every reader of the chat may
// call it (the members of a shared project chat included); anyone else gets the
// chat routes' 404. A chat without a live agent session, a session whose
// instance is gone or unreachable, and a server whose agent keeps no area
// working copies answer an empty list. The session's state area is listed
// (kind "state", no root) only while it has a problem or is paused; the
// session owner's own roots (/me and below) only to the session owner.
//
// The access check reads the chat's settings like the sibling events route:
// the session id lives only in the sealed chat document, so there is no
// lighter lookup.
func (s *Server) handleChatSync(w http.ResponseWriter, r *http.Request, chatID string) {
	token, ok := s.requireWebScope(w, r, scopeGatewayUse)
	if !ok || !s.requireAgentsModule(w, r) || !requireMethod(w, r, http.MethodGet) {
		return
	}
	stored, err := s.Portal.AgentChatSettings(r.Context(), token, chatID)
	if err != nil {
		writePortalChatError(w, err)
		return
	}
	data, err := s.chatSyncStates(r.Context(), token.UserID, chatID, stored.AgentSessionID)
	if err != nil {
		writePortalChatError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string][]chatSyncState{"data": data})
}

// chatSyncStates reads the sync states of session sessionID's instance, when it
// is the live session bound to chatID, as callerID may see them.
func (s *Server) chatSyncStates(ctx context.Context, callerID, chatID, sessionID string) ([]chatSyncState, error) {
	out := []chatSyncState{}
	if sessionID == "" || s.Routes == nil {
		return out, nil
	}
	sess, err := s.Routes.AgentSessionByID(ctx, sessionID)
	if isStoreNotFound(err) {
		return out, nil
	}
	if err != nil {
		return nil, err
	}
	if sess.ChatID != chatID || !agentSessionLive(sess) || sess.InstanceKey == "" {
		return out, nil
	}
	tpl, err := s.Routes.AgentTemplateByID(ctx, sess.TemplateID)
	if isStoreNotFound(err) {
		return out, nil
	}
	if err != nil {
		return nil, err
	}
	ctx, cancel := context.WithTimeout(ctx, chatSyncTimeout)
	defer cancel()
	read := agentRelay{s: s}.AreaStates
	if s.agentSyncStates != nil {
		read = s.agentSyncStates
	}
	states, err := read(ctx, tpl.ContainerID, sess.InstanceKey)
	if err != nil {
		if !chatSyncReadExpected(err) {
			slog.Warn("agents: read the sync state of a session", "session", sess.ID, "error", err)
		}
		return out, nil
	}
	return appendVisibleChatSyncStates(out, states, callerID == sess.UserID), nil
}

// chatSyncReadExpected reports whether a failed sync state read is an
// expected one (the instance gone, the router unreachable, the read timed
// out) that is not logged.
func chatSyncReadExpected(err error) bool {
	return errors.Is(err, acphub.ErrInstanceGone) || errors.Is(err, acphub.ErrRouterUnreachable) || errors.Is(err, context.DeadlineExceeded)
}

// appendVisibleChatSyncStates appends to out the entries of states the
// caller sees (owner: the caller is the session owner).
func appendVisibleChatSyncStates(out []chatSyncState, states []mcpgw.AreaSyncState, owner bool) []chatSyncState {
	for _, st := range states {
		if !chatSyncVisible(st, owner) {
			continue
		}
		e := chatSyncState{
			Root: st.Root, Mode: st.Mode, Path: st.Path, RTTMillis: st.RTTMillis, PendingLocal: st.PendingLocal,
			LastPush: st.LastPush, LastPull: st.LastPull, Conflicts: st.Conflicts, Paused: st.Paused, Error: st.Error,
		}
		if st.Kind != "" {
			e.Root, e.Kind = "", st.Kind
		}
		out = append(out, e)
	}
	return out
}

// chatSyncVisible reports whether a sync state entry is shown: the state area
// only while it has a problem (a lost lease above all) or is paused, a file
// root always -- except the session owner's personal roots (/me and below:
// their groups' areas too) to anyone but the owner, as a shared project
// chat's reader sees the chat, not the creator's files.
func chatSyncVisible(st mcpgw.AreaSyncState, owner bool) bool {
	switch {
	case st.Kind == portal.AgentAreaKindState:
		return st.Error != "" || st.Paused
	case st.Kind != "", st.Root == "":
		return false
	case !owner && (st.Root == "/me" || strings.HasPrefix(st.Root, "/me/")):
		return false
	}
	return true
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
	sess, bound, err := s.boundAgentSession(ctx, token, chatID, stored.AgentSessionID)
	if err != nil || !bound || !agentSessionLive(sess) {
		return err
	}
	err = s.AgentHub.Stop(ctx, sess.ID, routing.AgentEndUserStopped)
	if errors.Is(err, acphub.ErrSessionEnded) || errors.Is(err, acphub.ErrSessionNotFound) {
		return nil
	}
	return err
}
