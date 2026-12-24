// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package gateway

import (
	"context"
	"encoding/json"
	"errors"
	"log"
	"net/http"
	"op-ai-gateway/internal/apierror"
	"op-ai-gateway/internal/auth"
	"op-ai-gateway/internal/portal"
	"op-ai-gateway/internal/routing"
	"op-ai-gateway/internal/store"
	"strings"
)

// handlePortalChats serves the chat collection: GET lists the principal's chat
// summaries, POST creates a new chat (title + opaque content). Content bodies
// can exceed the default 1 MiB JSON limit, so the body is read at
// portal.MaxChatRequestBytes (the content cap plus the JSON envelope; over it
// the answer is the gateway's own 413 request.body_too_large), and the
// service stays the authority on the content cap itself (ErrChatTooLarge,
// 400).
func (s *Server) handlePortalChats(w http.ResponseWriter, r *http.Request) {
	token, ok := s.requireWebScope(w, r, scopeGatewayUse)
	if !ok {
		return
	}
	switch r.Method {
	case http.MethodGet:
		chats, err := s.Portal.ListChats(r.Context(), token)
		if err != nil {
			writeJSON(w, http.StatusInternalServerError, apierror.Response("portal.chat_list_failed", "chat list failed", ""))
			return
		}
		// MaxContentBytes (the text-document cap) rides along on the listing as
		// information. It used to feed the composer's image-capacity line, which
		// no longer exists (images live in chat_blobs); the portal does not
		// consume it any more.
		writeJSON(w, http.StatusOK, portal.ChatListResponse{Data: chats, MaxContentBytes: portal.MaxChatContentBytes})
	case http.MethodPost:
		raw, ok := readRawJSONLimit(w, r, portal.MaxChatRequestBytes)
		if !ok {
			return
		}
		var req portal.CreateChatRequest
		if err := json.Unmarshal(raw, &req); err != nil {
			writeJSON(w, http.StatusBadRequest, apierror.Response(codeRequestInvalidJSON, err.Error(), ""))
			return
		}
		dto, err := s.Portal.CreateChat(r.Context(), token, req)
		if err != nil {
			writePortalChatError(w, err)
			return
		}
		writeJSON(w, http.StatusCreated, dto)
	default:
		w.Header().Set("Allow", http.MethodGet+", "+http.MethodPost)
		writeJSON(w, http.StatusMethodNotAllowed, apierror.Response(codeRequestMethodNotAllowed, msgMethodNotAllowed, ""))
	}
}

// handlePortalChatItem dispatches everything under /api/portal/chats/: the
// single-chat CRUD (GET/PUT/DELETE on /{id}), the run sub-paths (start, SSE
// events, cancel), the active-runs list, the two audio mutations (delete one
// answer's audio, retroactive prune), the approval answer and the chat's MCP
// server list. Chat ids are "chat_"+hex so they never
// collide with the "runs" path segment.
func (s *Server) handlePortalChatItem(w http.ResponseWriter, r *http.Request) {
	suffix := strings.TrimPrefix(r.URL.Path, "/api/portal/chats/")
	parts := strings.Split(suffix, "/")
	// /api/portal/chats/runs/active
	if len(parts) == 2 && parts[0] == "runs" && parts[1] == "active" {
		s.handleActiveChatRuns(w, r)
		return
	}
	chatID := parts[0]
	switch {
	case len(parts) == 1: // /{id}
		s.handlePortalChatSingle(w, r, chatID)
	case len(parts) == 2 && parts[1] == "runs": // /{id}/runs
		s.handleStartChatRun(w, r, chatID)
	case len(parts) == 4 && parts[1] == "runs" && parts[3] == "events": // /{id}/runs/{runId}/events
		s.handleChatRunEvents(w, r, chatID, parts[2])
	case len(parts) == 4 && parts[1] == "runs" && parts[3] == "cancel": // /{id}/runs/{runId}/cancel
		s.handleCancelChatRun(w, r, chatID, parts[2])
	case len(parts) == 4 && parts[1] == "messages" && parts[3] == "audio": // /{id}/messages/{messageID}/audio
		s.handleDeleteMessageAudio(w, r, chatID, parts[2])
	case len(parts) == 3 && parts[1] == "audio" && parts[2] == "prune": // /{id}/audio/prune
		s.handlePruneChatAudio(w, r, chatID)
	case len(parts) == 2 && parts[1] == "events": // /{id}/events (an agent chat's session)
		s.handleAgentChatEvents(w, r, chatID)
	case len(parts) == 2 && parts[1] == "approvals": // /{id}/approvals
		s.handleChatApprovals(w, r, chatID)
	case len(parts) == 2 && parts[1] == "mcp-servers": // /{id}/mcp-servers
		s.handleChatMcpServers(w, r, chatID)
	case len(parts) == 2 && parts[1] == "sync": // /{id}/sync (an agent chat's sync state)
		s.handleChatSync(w, r, chatID)
	default:
		writeJSON(w, http.StatusNotFound, apierror.Response("portal.not_found", "not found", ""))
	}
}

// handlePortalChatSingle serves a single chat: GET opens (decrypts) it, PUT
// saves title+content, DELETE cancels any active run then removes it. All are
// owner-scoped in the service; a foreign or missing chat is 404 with no
// existence leak.
func (s *Server) handlePortalChatSingle(w http.ResponseWriter, r *http.Request, id string) {
	token, ok := s.requireWebScope(w, r, scopeGatewayUse)
	if !ok {
		return
	}
	if id == "" {
		writeJSON(w, http.StatusNotFound, apierror.Response("portal.chat_not_found", "chat not found", ""))
		return
	}
	switch r.Method {
	case http.MethodGet:
		dto, err := s.Portal.GetChat(r.Context(), token, id)
		if err != nil {
			writePortalChatError(w, err)
			return
		}
		writeJSON(w, http.StatusOK, dto)
	case http.MethodPut:
		// The server owns the transcript tail while a run is live for this
		// chat: SaveChat below writes the WHOLE document, so a save racing an
		// active run would silently overwrite whatever the run has already
		// committed (a checkpoint) or is about to commit (the terminal turn) --
		// data loss whose window an image or speech run stretches from seconds to
		// minutes. Reuses the same sentinel the run-start endpoint returns for
		// "already active" (ErrRunAlreadyActive), through THIS handler's own
		// mapper (writePortalChatError) rather than reaching across to
		// writePortalRunError -- every handler in this package calls only its
		// own write*Error function, and the response is identical either way
		// because the row lives once in sharedErrorMap (error_map.go), read by
		// both mappers. The two audio mutations (portal_chat_audio_endpoints.go)
		// rewrite the document the same way and share this guard.
		if s.chatRunActive(r.Context(), token.UserID, id) {
			writePortalChatError(w, ErrRunAlreadyActive)
			return
		}
		raw, ok := readRawJSONLimit(w, r, portal.MaxChatRequestBytes)
		if !ok {
			return
		}
		var req portal.UpdateChatRequest
		if err := json.Unmarshal(raw, &req); err != nil {
			writeJSON(w, http.StatusBadRequest, apierror.Response(codeRequestInvalidJSON, err.Error(), ""))
			return
		}
		dto, err := s.Portal.SaveChat(r.Context(), token, id, req)
		if err != nil {
			writePortalChatError(w, err)
			return
		}
		writeJSON(w, http.StatusOK, dto)
	case http.MethodDelete:
		// Only the chat's creator, while they may still write it, deletes it;
		// nothing is torn down for anyone else (another member of a shared
		// chat, or a creator demoted to reader, must not cancel its run).
		acc, err := s.Portal.ChatAccess(r.Context(), token, id)
		if err != nil {
			writePortalChatError(w, err)
			return
		}
		if !acc.Creator || !acc.Write {
			writePortalChatError(w, portal.ErrPrincipalForbidden)
			return
		}
		if s.ChatRuns != nil {
			s.ChatRuns.cancelChat(id) // tear down an active run before deleting
		}
		// An agent chat's session goes first: deleting the chat drops its
		// session row (cascade), which must not happen under a live session.
		if err := s.stopAgentChatSession(r.Context(), token, id); err != nil {
			writePortalChatError(w, err)
			return
		}
		if err := s.Portal.DeleteChat(r.Context(), token, id); err != nil {
			writePortalChatError(w, err)
			return
		}
		writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
	default:
		w.Header().Set("Allow", http.MethodGet+", "+http.MethodPut+", "+http.MethodDelete)
		writeJSON(w, http.StatusMethodNotAllowed, apierror.Response(codeRequestMethodNotAllowed, msgMethodNotAllowed, ""))
	}
}

// chatRunActive reports whether a run is live for the user's chat: the guard of
// every chat-document write that is not the run itself (PUT /chats/{id} and the
// two audio mutations), each of which replaces the WHOLE document and so would
// overwrite whatever the run has checkpointed or is about to commit. Keyed by
// the chat: in a shared project chat another member's run counts too. The
// caller must be able to read the chat: for any other chat this reports
// false, so the write that follows answers its own 404 and a run in someone
// else's chat is never revealed. A nil ChatRuns (a Server built without one, as
// tests do) has no runs and must not panic, like the DELETE case of
// handlePortalChatSingle.
//
// The check and the write that follows it are not one atomic step: a run started
// between them is not seen. That window is the one PUT has always had.
//
// An agent chat counts as active while its session runs a turn, whoever sent
// the prompt (a portal run, a task, an ACP client): the hub rewrites the
// document on every checkpoint, so a whole-document write would race it. The
// lookup goes by the sessions of the chat's owner (its creator, whose agent
// sessions they are), never by the chat's (client-written) settings.
func (s *Server) chatRunActive(ctx context.Context, userID, chatID string) bool {
	acc, err := s.Portal.ChatAccess(ctx, auth.Token{UserID: userID}, chatID)
	if err != nil {
		// A chat the caller may not read is not theirs to hear about; a failed
		// read counts as active (the write is refused, not raced).
		return !errors.Is(err, portal.ErrChatNotFound) && !isStoreNotFound(err)
	}
	if s.ChatRuns != nil && s.ChatRuns.Get(chatID) != nil {
		return true
	}
	owner := acc.OwnerUserID
	if s.agentRuns.chatActive(owner, chatID) {
		return true
	}
	return s.agentChatPrompting(ctx, owner, chatID)
}

// agentChatPrompting reports whether one of the user's sessions bound to chatID
// runs a turn. A failed read counts as prompting (the write is refused, not
// raced).
func (s *Server) agentChatPrompting(ctx context.Context, userID, chatID string) bool {
	if s.Routes == nil || userID == "" {
		return false
	}
	rows, err := s.Routes.AgentSessionsByUser(ctx, userID)
	if err != nil {
		return true
	}
	for _, r := range rows {
		if r.ChatID == chatID && (r.State == routing.AgentStatePrompting || r.State == routing.AgentStateAwaitingPermission) {
			return true
		}
	}
	return false
}

// portalChatErrRows are writePortalChatError's mapper-specific rows (checked
// before sharedErrorMap); portal.ErrChatNotFound and portal.ErrChatTooLarge
// map identically in writePortalRunError and live in sharedErrorMap instead.
// store.ErrNotFound maps to a different code in other mappers, so it stays
// here (mirroring the original combined portal.ErrChatNotFound/
// store.ErrNotFound case: both still resolve to portal.chat_not_found, one
// via the shared row, one via this one).
var portalChatErrRows = []errRow{
	{err: store.ErrNotFound, status: http.StatusNotFound, code: "portal.chat_not_found", msg: "chat not found"},
	{err: portal.ErrChatTitleInvalid, status: http.StatusBadRequest, code: "portal.chat_title_invalid", msg: "chat title is invalid"},
	{err: portal.ErrChatAudioKeepLastInvalid, status: http.StatusBadRequest, code: "portal.chat_audio_keep_last_invalid", msg: "keep_last must be a whole number of at least 0"},
}

// writePortalChatError maps the chat service's error sentinels (plus, via
// sharedErrorMap, ErrRunAlreadyActive -- not a chat-service error, but a
// sentinel the PUT case and the two audio-mutation handlers pass it directly) to
// HTTP responses: not-found (missing or foreign, no leak) -> 404, title/size and
// audio-count validation -> 400, an active run -> 409, everything else
// (seal/open/cipher/store failures) -> 500. The 500 arm never echoes chat content;
// only the error is logged.
func writePortalChatError(w http.ResponseWriter, err error) {
	if writeMappedError(w, err, portalChatErrRows, 0, "", "") {
		return
	}
	log.Printf("portal: chat operation failed: %v", err)
	writeJSON(w, http.StatusInternalServerError, apierror.Response("portal.chat_failed", "chat operation failed", ""))
}
