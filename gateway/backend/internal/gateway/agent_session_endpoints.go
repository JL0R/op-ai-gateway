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
	"op-ai-gateway/internal/portal"
	"op-ai-gateway/internal/routing"
	"strings"
)

// The agent session API and task runs (spec §8, §11).

// handlePortalAgentSessions backs GET /api/portal/agents/sessions: the
// caller's sessions; ?all=1 the sessions of the templates it manages (a system
// admin: every session, personal templates included), metadata only.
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
// POST /api/portal/agents/sessions/{id}/stop (the owner, a manager of the
// template or a system admin for a force stop; anyone else 404).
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
	case len(parts) == 2 && parts[0] != "" && parts[1] == "config":
		if !requireMethod(w, r, http.MethodPost) {
			return
		}
		s.setAgentSessionConfig(w, r, token, parts[0])
	default:
		writeJSON(w, http.StatusNotFound, apierror.Response("portal.not_found", "not found", ""))
	}
}

// agentConfigRequest is POST /api/portal/agents/sessions/{id}/config: one session config
// option (model, mode, effort, ...) and the value to set, as the agent offers them.
type agentConfigRequest struct {
	ConfigID string `json:"config_id"`
	Value    string `json:"value"`
}

// setAgentSessionConfig forwards session/set_config_option for the caller's own session
// bound to a chat (spec §3: the options are kept in the session and settable from any
// frontend). A session of anyone else, or one without a chat, is 404 like an unknown one; an
// option or value the agent refuses is 400 agents.config_option_invalid.
func (s *Server) setAgentSessionConfig(w http.ResponseWriter, r *http.Request, token auth.Token, id string) {
	var req agentConfigRequest
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<16)).Decode(&req); err != nil || req.ConfigID == "" {
		writeJSON(w, http.StatusBadRequest, apierror.Response(codeRequestInvalidJSON, "config_id and value are required", ""))
		return
	}
	if s.AgentHub == nil || s.Routes == nil {
		writeAgentSessionError(w, errAgentHubUnavailable)
		return
	}
	sess, err := s.Routes.AgentSessionByID(r.Context(), id)
	if isStoreNotFound(err) || (err == nil && (sess.UserID != token.UserID || sess.ChatID == "")) {
		writeAgentSessionError(w, portal.ErrAgentSessionNotFound)
		return
	}
	if err != nil {
		writeAgentSessionError(w, err)
		return
	}
	if !agentSessionLive(sess) {
		writeAgentSessionError(w, acphub.ErrSessionEnded)
		return
	}
	if err := s.AgentHub.SetConfigOption(r.Context(), sess.ID, req.ConfigID, req.Value); err != nil {
		var rpc *acp.RPCError
		if errors.As(err, &rpc) {
			writeJSON(w, http.StatusBadRequest, apierror.Response("agents.config_option_invalid", "the agent refused the option or its value", ""))
			return
		}
		writeAgentSessionError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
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
	row, chatID, wait, err := s.startAgentWithChat(ctx, token, plan, text, routing.AgentOriginTask)
	if err != nil {
		writeAgentSessionError(w, err)
		return
	}
	go s.agentTaskTurn(row.ID, chatID, wait, []acp.ContentBlock{{Type: "text", Text: text}})
	writeJSON(w, http.StatusCreated, map[string]string{"session_id": row.ID, "chat_id": chatID})
}

// startAgentWithChat is the one start path of sessions that bring their own chat (a task
// run, an external ACP session/new): it creates the agent chat titled after title,
// launches the session for plan into it, and drops the chat again when the launch fails.
func (s *Server) startAgentWithChat(ctx context.Context, token auth.Token, plan portal.AgentStartPlan, title, origin string) (routing.AgentSession, string, func(context.Context) (routing.AgentSession, error), error) {
	chatID, err := s.Portal.CreateAgentChat(ctx, token, title, portal.ChatRunSettings{AgentTemplateID: plan.Template.ID, RunAsTokenID: plan.ParentTokenID})
	if err != nil {
		return routing.AgentSession{}, "", nil, err
	}
	row, wait, err := s.launchAgentSession(ctx, token, plan, chatID, origin, plan.Model, acphub.ResumeSpec{})
	if err != nil {
		if derr := s.Portal.DeleteChat(context.WithoutCancel(ctx), token, chatID); derr != nil {
			slog.Warn("agents: drop the chat of a session that did not start", "chat", chatID, "origin", origin, "error", derr)
		}
		return routing.AgentSession{}, "", nil, err
	}
	return row, chatID, wait, nil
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
