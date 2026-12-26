// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package gateway

import (
	"encoding/json"
	"hash/fnv"
	"net/http"
	"op-ai-gateway/internal/apierror"
	"op-ai-gateway/internal/portal"
	"sync"
)

// maxChatApprovalBodyBytes bounds an approval answer: a list of call ids and
// booleans.
const maxChatApprovalBodyBytes = 64 << 10

// chatApprovalLocks serialize approval answers per chat (striped by chat id):
// the check for waiting calls, the run reservation and the claim happen under
// one lock, so of two answers racing for the same calls exactly one starts a
// continuation and the other finds nothing waiting (409
// chat.no_pending_approval) rather than the other's run (409
// portal.chat_run_active). The lock is held for two document reads and one
// write, never for a run.
var chatApprovalLocks [32]sync.Mutex

func chatApprovalLock(chatID string) *sync.Mutex {
	h := fnv.New32a()
	_, _ = h.Write([]byte(chatID))
	return &chatApprovalLocks[h.Sum32()%uint32(len(chatApprovalLocks))]
}

// handleChatApprovals backs POST /api/portal/chats/{id}/approvals: the user's
// answer to the calls the chat's last answer waits for. It starts a
// continuation run with the normal run limits (409 portal.chat_run_active when
// a run holds the chat, 429 portal.chat_run_limit at the per-user cap) and
// answers 201 with the run id; 409 chat.no_pending_approval when nothing (or
// not every named call) waits.
func (s *Server) handleChatApprovals(w http.ResponseWriter, r *http.Request, chatID string) {
	token, ok := s.requireWebScope(w, r, scopeGatewayUse)
	if !ok {
		return
	}
	if !requireMethod(w, r, http.MethodPost) {
		return
	}
	raw, ok := readRawJSONLimit(w, r, maxChatApprovalBodyBytes)
	if !ok {
		return
	}
	var req portal.ChatApprovalRequest
	if err := json.Unmarshal(raw, &req); err != nil {
		writeJSON(w, http.StatusBadRequest, apierror.Response(codeRequestInvalidJSON, err.Error(), ""))
		return
	}
	if s.Portal != nil && s.Routes != nil {
		stored, err := s.Portal.AgentChatSettings(r.Context(), token, chatID)
		if err != nil {
			writePortalRunError(w, err)
			return
		}
		if stored.AgentTemplateID != "" {
			// The agent session -- and so every turn of an agent chat -- is the
			// creator's; another member answers none of its requests.
			acc, err := s.Portal.ChatAccess(r.Context(), token, chatID)
			if err != nil {
				writePortalRunError(w, err)
				return
			}
			if !acc.Creator || !acc.Write {
				writePortalRunError(w, portal.ErrPrincipalForbidden)
				return
			}
			s.answerAgentApprovals(w, r, token, chatID, stored, raw)
			return
		}
	}
	lock := chatApprovalLock(chatID)
	lock.Lock()
	defer lock.Unlock()
	pending, err := s.Portal.ChatPendingApproval(r.Context(), token, chatID)
	if err != nil {
		writePortalRunError(w, err)
		return
	}
	if len(pending) == 0 {
		writePortalRunError(w, portal.ErrChatNoPendingApproval)
		return
	}
	run, runCtx, err := s.reserveRun(token, chatID)
	if err != nil {
		writePortalRunError(w, err)
		return
	}
	cont, err := s.Portal.PrepareChatApprovalRun(r.Context(), token, chatID, req)
	if err != nil {
		s.releaseRun(run)
		writePortalRunError(w, err)
		return
	}
	s.launchRun(runCtx, token, run, PrepareRunResult{History: cont.History, Settings: cont.Settings, Continuation: &cont})
	writeJSON(w, http.StatusCreated, startRunResponse{RunID: run.ID, ChatID: chatID, Status: "running", ElapsedMs: run.elapsedMs()})
}

// handleChatMcpServers backs GET /api/portal/chats/{id}/mcp-servers: the MCP
// servers the chat may offer tools from (the chat's server picker), as
// references under data, for the caller asking: a session caller follows the
// chat's run-as token or the owner's full grant, a bearer caller is bound by
// its own token's MCP set (portal.ChatMcpServers).
func (s *Server) handleChatMcpServers(w http.ResponseWriter, r *http.Request, chatID string) {
	token, ok := s.requireWebScope(w, r, scopeGatewayUse)
	if !ok {
		return
	}
	if !requireMethod(w, r, http.MethodGet) {
		return
	}
	data, err := s.Portal.ChatMcpServers(r.Context(), token, chatID)
	if err != nil {
		writePortalChatError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"data": data})
}
