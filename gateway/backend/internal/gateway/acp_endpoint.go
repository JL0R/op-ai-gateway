// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package gateway

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"op-ai-gateway/internal/acp"
	"op-ai-gateway/internal/acphub"
	"op-ai-gateway/internal/apierror"
	"op-ai-gateway/internal/auth"
	"op-ai-gateway/internal/portal"
	"op-ai-gateway/internal/routing"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/coder/websocket"
)

// The external ACP endpoint (spec §7): GET /acp/<agent-slug> upgrades to a WebSocket whose
// text frames each carry one JSON-RPC message. To the client the gateway is the ACP agent;
// behind it every connection is a Frontend of the hub sessions it may see. A token sees
// exactly the sessions it is the parent of (and only of this template): every other id,
// another token's of the same user and an admin's included, is "session not found",
// exactly like an unknown one.

const (
	acpPathPrefix = "/acp/"
	// acpRecheckEvery is how often an open connection re-resolves its token and template.
	acpRecheckEvery = 60 * time.Second
	// acpReadLimit is the largest frame a client may send (the ACP line limit).
	acpReadLimit = 16 << 20
	// acpWriteTimeout bounds one write to the client.
	acpWriteTimeout = 30 * time.Second
	// acpFrontendBuffer is the frontend's own queue between the hub and the socket; the
	// hub drops a frontend 256 events behind, so this never fills before that.
	acpFrontendBuffer = 512
	// acpStartTimeout bounds how long session/new waits for the session to become ready.
	acpStartTimeout = 15 * time.Minute
	acpMaxListed    = 100
	// acpMaxInflight caps the requests one connection may have in flight at once.
	acpMaxInflight = 32
	acpMetaKey     = "op-ai-gateway"

	// acpCodeInvalidParams is JSON-RPC's invalid params; acpCodeSessionEnded is the gateway's
	// code for a session that has ended (not "not found": the caller owns it).
	acpCodeInvalidParams = -32602
	acpCodeSessionEnded  = -32001
)

var errACPSessionNotFound = &acp.RPCError{Code: acp.CodeSessionNotFound, Message: "session not found"}

// handleACP serves GET /acp/<slug>: method (405), the hub (503), bearer (401), scope
// (403 auth.insufficient_scope), the module (409 agents.module_disabled), the template
// (404 agents.not_found), the token's agent access (403 agents.access_none), then the
// upgrade. A run token (opagt_) never resolves here: runTokenPathAllowed covers /v1/,
// /mcp, /vault/v1/, /git/ and /broker/ only. An OAuth access token is refused explicitly.
func (s *Server) handleACP(w http.ResponseWriter, r *http.Request) {
	slug := strings.Trim(strings.TrimPrefix(r.URL.Path, acpPathPrefix), "/")
	if slug == "" || strings.Contains(slug, "/") {
		writeJSON(w, http.StatusNotFound, apierror.Response(codeAgentNotFound, msgAgentNotFound, ""))
		return
	}
	if !requireMethod(w, r, http.MethodGet) {
		return
	}
	if s.Portal == nil || s.AgentHub == nil || s.Routes == nil {
		writeAgentSessionError(w, errAgentHubUnavailable)
		return
	}
	header := r.Header.Get("Authorization")
	token, err := s.acpBearer(r.Context(), r, header, false)
	if err != nil {
		w.Header().Set("WWW-Authenticate", `Bearer realm="op-ai-gateway"`)
		writeJSON(w, http.StatusUnauthorized, apierror.Response("auth.invalid_token", "invalid bearer token", ""))
		return
	}
	if !token.HasScope(scopeGatewayUse) {
		writeJSON(w, http.StatusForbidden, apierror.Response("auth.insufficient_scope", "insufficient scope", ""))
		return
	}
	tpl, err := s.Portal.AuthorizeACPTemplate(r.Context(), token, slug)
	if err != nil {
		writeAgentSessionError(w, err)
		return
	}
	liftInferenceDeadlines(w)
	ws, err := websocket.Accept(w, r, &websocket.AcceptOptions{InsecureSkipVerify: true})
	if err != nil {
		return // Accept has answered the client itself
	}
	ws.SetReadLimit(acpReadLimit)
	s.serveACP(r.Context(), ws, header, token, tpl, slug)
}

// acpBearer resolves the Authorization header of an /acp request to a user API token.
// Anything else is auth.ErrBearerRefused: no bearer, a run token (never valid on this
// path), an OAuth access token, an unknown or inactive token. recheck reads without
// recording a use and tells a failed read (another error) from a refusal.
func (s *Server) acpBearer(ctx context.Context, r *http.Request, header string, recheck bool) (auth.Token, error) {
	secret, ok := auth.ExtractBearerSecret(header)
	if !ok || s.Tokens == nil || strings.HasPrefix(secret, portal.OAuthAccessTokenPrefix) {
		return auth.Token{}, auth.ErrBearerRefused
	}
	if _, handled, _ := s.resolveRunBearer(ctx, r, header); handled {
		return auth.Token{}, auth.ErrBearerRefused
	}
	var token auth.Token
	if rechecker, ok := s.Tokens.(auth.BearerRechecker); ok && recheck {
		var err error
		if token, err = rechecker.RecheckBearer(ctx, header); err != nil {
			return auth.Token{}, err
		}
	} else if token, ok = s.Tokens.LookupBearer(header); !ok {
		return auth.Token{}, auth.ErrBearerRefused
	}
	if token.IsService() || token.UserID == "" || token.ID == "" {
		return auth.Token{}, auth.ErrBearerRefused
	}
	return token, nil
}

// serveACP runs one admitted connection until it ends.
func (s *Server) serveACP(parent context.Context, ws *websocket.Conn, header string, token auth.Token, tpl routing.AgentTemplate, slug string) {
	ctx, cancel := context.WithCancel(context.WithoutCancel(parent))
	defer cancel()
	c := &acpConn{
		s: s, ws: ws, token: token, tpl: tpl, ctx: ctx, id: acphub.FrontendID(acphub.FrontendPrefixACP + compactHex(8)),
		fronts: map[string]*acpFrontend{}, attachL: map[string]*sync.Mutex{},
		inflight: make(chan struct{}, s.acpInflightCap()), ready: make(chan struct{}),
	}
	c.conn = acp.NewConn(&acpWSStream{ws: ws, ctx: ctx}, c, acp.Options{Logger: slog.Default()})
	close(c.ready)
	go s.recheckACP(ctx, c, header, slug)
	<-c.conn.Done()
	cancel()
	c.closeAll()
	_ = ws.CloseNow()
	if s.acpOnClose != nil {
		s.acpOnClose(c)
	}
}

// recheckACP re-checks the connection's token and template every minute; a refusal closes
// the socket with 1008. A read that failed is not a refusal: the connection stays until the
// next check.
func (s *Server) recheckACP(ctx context.Context, c *acpConn, header, slug string) {
	after := s.acpRecheckAfter
	if after == nil {
		after = time.After
	}
	for {
		select {
		case <-ctx.Done():
			return
		case <-after(acpRecheckEvery):
		}
		reason := s.acpRefusal(ctx, c, header, slug)
		if ctx.Err() != nil {
			return
		}
		if reason != "" {
			slog.InfoContext(ctx, "acp connection closed", "reason", reason, "token_id", c.token.ID)
			_ = c.ws.Close(websocket.StatusPolicyViolation, reason)
			_ = c.conn.Close()
			return
		}
	}
}

// acpRefusal is "" while the connection may stay open, else the close reason.
func (s *Server) acpRefusal(ctx context.Context, c *acpConn, header, slug string) string {
	r := (&http.Request{URL: &url.URL{Path: acpPathPrefix + slug}}).WithContext(ctx)
	token, err := s.acpBearer(ctx, r, header, true)
	switch {
	case errors.Is(err, auth.ErrBearerRefused):
		return "token_revoked"
	case err != nil:
		slog.WarnContext(ctx, "acp: the token re-read failed; the connection stays until the next check", "token_id", c.token.ID, "error", err)
		return ""
	}
	if token.ID != c.token.ID || !token.HasScope(scopeGatewayUse) {
		return "token_revoked"
	}
	tpl, err := s.Portal.AuthorizeACPTemplate(ctx, token, slug)
	switch {
	case errors.Is(err, portal.ErrAgentsModuleDisabled):
		return "module_disabled"
	case errors.Is(err, portal.ErrAgentAccessNone):
		return "access_none"
	case errors.Is(err, portal.ErrAgentNotFound):
		return "agent_not_found"
	case err != nil:
		slog.WarnContext(ctx, "acp: the access re-check failed; the connection stays until the next check", "token_id", c.token.ID, "error", err)
		return ""
	}
	if tpl.ID != c.tpl.ID {
		return "agent_changed"
	}
	return ""
}

// ---- the WebSocket as a line stream ----

// acpWSStream adapts a WebSocket (one JSON-RPC message per text frame) to the newline
// framed stream acp.Conn speaks: a frame read becomes one line, a write (one message
// plus its newline) becomes one frame.
type acpWSStream struct {
	ws      *websocket.Conn
	ctx     context.Context
	pending []byte
}

func (a *acpWSStream) Read(p []byte) (int, error) {
	for len(a.pending) == 0 {
		typ, data, err := a.ws.Read(a.ctx)
		if err != nil {
			return 0, io.EOF
		}
		if typ != websocket.MessageText {
			continue
		}
		var buf bytes.Buffer
		if json.Compact(&buf, data) != nil {
			buf.Reset()
			buf.Write(bytes.ReplaceAll(data, []byte("\n"), []byte(" ")))
		}
		buf.WriteByte('\n')
		a.pending = buf.Bytes()
	}
	n := copy(p, a.pending)
	a.pending = a.pending[n:]
	return n, nil
}

func (a *acpWSStream) Write(p []byte) (int, error) {
	ctx, cancel := context.WithTimeout(a.ctx, acpWriteTimeout)
	defer cancel()
	if err := a.ws.Write(ctx, websocket.MessageText, bytes.TrimRight(p, "\n")); err != nil {
		return 0, err
	}
	return len(p), nil
}

func (a *acpWSStream) Close() error {
	return a.ws.CloseNow()
}

// ---- the connection as the ACP agent ----

type acpConn struct {
	// ready closes once conn is set: acp.Conn starts reading (and calling the handler) inside
	// NewConn, before serveACP has stored it.
	ready    chan struct{}
	inflight chan struct{} // one slot per request in flight (acp.Conn serves each in its own goroutine)
	s        *Server
	ws       *websocket.Conn
	conn     *acp.Conn
	token    auth.Token
	tpl      routing.AgentTemplate
	ctx      context.Context
	id       acphub.FrontendID

	mu      sync.Mutex
	closed  bool
	fronts  map[string]*acpFrontend // hub session id -> this connection's attachment
	attachL map[string]*sync.Mutex  // serializes attaches per session id
}

func (c *acpConn) closeAll() {
	c.mu.Lock()
	c.closed = true
	fronts := c.fronts
	c.fronts = map[string]*acpFrontend{}
	c.mu.Unlock()
	for _, f := range fronts {
		f.stop()
	}
}

// HandleNotification serves session/cancel; every other notification (including
// $/cancel_request from the client) is ignored.
func (c *acpConn) HandleNotification(ctx context.Context, method string, params json.RawMessage) {
	<-c.ready
	if method != acp.MethodSessionCancel {
		return
	}
	var req acp.CancelNotification
	if json.Unmarshal(params, &req) != nil {
		return
	}
	if _, ok, err := c.visible(ctx, req.SessionID); ok && err == nil {
		_ = c.s.AgentHub.Cancel(req.SessionID)
	}
}

// HandleRequest serves the client's requests.
func (c *acpConn) HandleRequest(ctx context.Context, method string, params json.RawMessage) (any, *acp.RPCError) {
	<-c.ready
	select {
	case c.inflight <- struct{}{}:
		defer func() { <-c.inflight }()
	default:
		// A client pipelining past the cap is not a client to serve: close the socket
		// (1008) instead of answering, so a flood cannot back up responses behind a
		// reader that never reads.
		slog.Warn("acp: too many requests in flight; closing", "token_id", c.token.ID)
		go func() {
			_ = c.ws.Close(websocket.StatusPolicyViolation, "too_many_requests")
			_ = c.conn.Close()
		}()
		return nil, &acp.RPCError{Code: acp.CodeBusy, Message: "too many requests in flight", Data: json.RawMessage(`{"reason":"rate_limited"}`)}
	}
	res, err := c.dispatch(ctx, method, params)
	if err == nil {
		return res, nil
	}
	var rerr *acp.RPCError
	if errors.As(err, &rerr) {
		return nil, rerr
	}
	return nil, c.mapError(err)
}

func (c *acpConn) dispatch(ctx context.Context, method string, params json.RawMessage) (any, error) {
	switch method {
	case acp.MethodInitialize:
		// Prompt capabilities are the template's agent's own, from its last successful
		// initialize; until one has happened, text only.
		prompt, _ := c.s.AgentHub.PromptCapabilities(c.tpl.ID)
		return acp.InitializeResponse{
			ProtocolVersion: acp.ProtocolVersion,
			AgentCapabilities: acp.AgentCapabilities{
				LoadSession:         true,
				PromptCapabilities:  prompt,
				SessionCapabilities: acp.SessionCapabilities{List: emptyObject(), Resume: emptyObject(), Close: emptyObject()},
			},
			AgentInfo:   &acp.Implementation{Name: "op-ai-gateway", Title: "OnPrem AI Gateway"},
			AuthMethods: []acp.AuthMethod{},
		}, nil
	case acp.MethodAuthenticate:
		return struct{}{}, nil
	case acp.MethodSessionNew:
		return c.newSession(ctx, params)
	case acp.MethodSessionList:
		return c.list(ctx)
	case acp.MethodSessionLoad:
		return c.load(ctx, params, true)
	case acp.MethodSessionResume:
		return c.load(ctx, params, false)
	case acp.MethodSessionPrompt:
		return c.prompt(ctx, params)
	case acp.MethodSessionSetConfig:
		return c.setConfig(ctx, params)
	case acp.MethodSessionSetMode:
		return c.setMode(ctx, params)
	case acp.MethodSessionClose:
		return c.closeSession(ctx, params)
	default:
		return nil, &acp.RPCError{Code: acp.CodeMethodNotFound, Message: "method not found"}
	}
}

// acpInflightCap is the per-connection in-flight request cap.
func (s *Server) acpInflightCap() int {
	if s.acpMaxInflight > 0 {
		return s.acpMaxInflight
	}
	return acpMaxInflight
}

func emptyObject() *json.RawMessage {
	raw := json.RawMessage(`{}`)
	return &raw
}

func invalidParams() error {
	return &acp.RPCError{Code: acpCodeInvalidParams, Message: "invalid params"}
}

// mapError turns a failure into the client's JSON-RPC error. Messages never quote a
// request value.
func (c *acpConn) mapError(err error) *acp.RPCError {
	var se *acphub.StartError
	switch {
	case errors.Is(err, acphub.ErrSessionNotFound):
		return errACPSessionNotFound
	case errors.Is(err, acphub.ErrSessionEnded):
		return &acp.RPCError{Code: acpCodeSessionEnded, Message: "the session has ended"}
	case errors.Is(err, acphub.ErrBusy):
		return busyError("the session is running a turn", "busy")
	case errors.Is(err, acphub.ErrNotReady):
		return busyError("the session is not ready yet", "not_ready")
	case errors.Is(err, acphub.ErrMaxSessions):
		return busyError("the template's session limit is reached", "max_sessions")
	case errors.Is(err, acphub.ErrInvalidOption):
		return &acp.RPCError{Code: acpCodeInvalidParams, Message: "the option is not offered"}
	case errors.Is(err, portal.ErrAgentRepoNotAllowed), errors.Is(err, portal.ErrAgentRepoURLInvalid), errors.Is(err, portal.ErrAgentFieldInvalid):
		return &acp.RPCError{Code: acpCodeInvalidParams, Message: "the repository is not allowed for this agent"}
	case errors.As(err, &se):
		return &acp.RPCError{Code: acp.CodeInternal, Message: "the agent session could not start (" + se.EndReason + ")"}
	}
	for _, row := range agentSessionErrRows {
		if errors.Is(err, row.err) {
			return &acp.RPCError{Code: acp.CodeInternal, Message: row.msg}
		}
	}
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return &acp.RPCError{Code: acp.CodeInternal, Message: "the request did not complete"}
	}
	slog.Warn("acp: request failed", "token_id", c.token.ID, "error", err)
	return &acp.RPCError{Code: acp.CodeInternal, Message: "internal error"}
}

// busyError is -32000 with a machine-readable reason in data.
func busyError(msg, reason string) *acp.RPCError {
	return &acp.RPCError{Code: acp.CodeBusy, Message: msg, Data: json.RawMessage(`{"reason":"` + reason + `"}`)}
}

// agentRPCError passes an agent's own JSON-RPC error (code and message) through.
func agentRPCError(err error) error {
	var rerr *acp.RPCError
	if errors.As(err, &rerr) {
		return &acp.RPCError{Code: rerr.Code, Message: rerr.Message}
	}
	return err
}

// visible is the session row when this token may reach it: it is the session's parent
// token and the session is of this connection's template (and of the token's user). Every
// other case, unknown ids included, is ok=false; a store failure is the error.
func (c *acpConn) visible(ctx context.Context, sessionID string) (routing.AgentSession, bool, error) {
	if sessionID == "" {
		return routing.AgentSession{}, false, nil
	}
	row, err := c.s.Routes.AgentSessionByID(ctx, sessionID)
	if isStoreNotFound(err) {
		return routing.AgentSession{}, false, nil
	}
	if err != nil {
		return routing.AgentSession{}, false, err
	}
	if row.ParentTokenID != c.token.ID || row.TemplateID != c.tpl.ID || row.UserID != c.token.UserID {
		return routing.AgentSession{}, false, nil
	}
	return row, true, nil
}

// mustSee is visible as an error: not visible is "session not found".
func (c *acpConn) mustSee(ctx context.Context, sessionID string) (routing.AgentSession, error) {
	row, ok, err := c.visible(ctx, sessionID)
	if err != nil {
		return routing.AgentSession{}, err
	}
	if !ok {
		return routing.AgentSession{}, errACPSessionNotFound
	}
	return row, nil
}

// ---- session/new, list, load, resume, close ----

type acpNewMeta struct {
	Gateway struct {
		Repo *portal.AgentRepoInput `json:"repo"`
	} `json:"op-ai-gateway"`
}

// newSession starts a session through the portal's start path (the same checks and the
// same launch as a portal chat), with the bearer token as its parent and the token's
// vault selection. The client's cwd and mcpServers are not used: the hub gives the agent
// the gateway's own /mcp.
func (c *acpConn) newSession(ctx context.Context, params json.RawMessage) (any, error) {
	var req struct {
		Meta json.RawMessage `json:"_meta"`
	}
	if json.Unmarshal(params, &req) != nil {
		return nil, invalidParams()
	}
	var meta acpNewMeta
	if len(req.Meta) > 0 {
		_ = json.Unmarshal(req.Meta, &meta) // tolerant: other _meta keys are not ours
	}
	plan, err := c.s.Portal.PrepareAgentStart(ctx, c.token, portal.AgentStartInput{
		TemplateID: c.tpl.ID, Repo: meta.Gateway.Repo, ParentTokenID: c.token.ID,
	})
	if err != nil {
		return nil, err
	}
	row, _, wait, err := c.s.startAgentWithChat(ctx, c.token, plan, "ACP session", routing.AgentOriginACP)
	if err != nil {
		return nil, err
	}
	wctx, cancel := context.WithTimeout(ctx, acpStartTimeout)
	defer cancel()
	if _, err := wait(wctx); err != nil {
		return nil, err
	}
	_, snap, err := c.attach(row.ID, nil)
	if err != nil {
		return nil, err
	}
	out := map[string]any{"sessionId": row.ID}
	if len(snap.ConfigOptions) > 0 {
		out["configOptions"] = snap.ConfigOptions
	}
	return out, nil
}

func (c *acpConn) list(ctx context.Context) (any, error) {
	rows, err := c.s.Routes.AgentSessionsByParentToken(ctx, c.token.ID, c.tpl.ID)
	if err != nil {
		return nil, err
	}
	rows = slices.DeleteFunc(rows, func(r routing.AgentSession) bool {
		return r.ParentTokenID != c.token.ID || r.TemplateID != c.tpl.ID || r.UserID != c.token.UserID
	})
	slices.SortStableFunc(rows, func(a, b routing.AgentSession) int { return b.LastActivityAt.Compare(a.LastActivityAt) })
	if len(rows) > acpMaxListed {
		rows = rows[:acpMaxListed]
	}
	infos := make([]acp.SessionInfo, 0, len(rows))
	for _, r := range rows {
		meta, _ := json.Marshal(map[string]any{acpMetaKey: map[string]string{"state": r.State, "origin": r.Origin}})
		infos = append(infos, acp.SessionInfo{
			SessionID: r.ID, UpdatedAt: r.LastActivityAt.UTC().Format(time.RFC3339), Meta: meta,
		})
	}
	return acp.ListSessionsResponse{Sessions: infos}, nil
}

// load attaches this connection to one of its token's sessions. session/load first
// replays the chat document as session/update notifications (then the live turn, then the
// open requests), session/resume does not replay. An ended session can still be loaded
// for its history; resuming one is an error.
func (c *acpConn) load(ctx context.Context, params json.RawMessage, replay bool) (any, error) {
	var req acp.LoadSessionRequest
	if json.Unmarshal(params, &req) != nil {
		return nil, invalidParams()
	}
	row, err := c.mustSee(ctx, req.SessionID)
	if err != nil {
		return nil, err
	}
	var history []json.RawMessage
	if replay {
		if history, err = c.s.Portal.AgentChatMessages(ctx, row); err != nil {
			return nil, err
		}
	}
	_, snap, err := c.attach(row.ID, history)
	if errors.Is(err, acphub.ErrSessionEnded) && replay {
		if err := c.sendHistory(row.ID, history); err != nil {
			return nil, err
		}
		return struct{}{}, nil
	}
	if err != nil {
		return nil, err
	}
	out := map[string]any{}
	if len(snap.ConfigOptions) > 0 {
		out["configOptions"] = snap.ConfigOptions
	}
	return out, nil
}

func (c *acpConn) closeSession(ctx context.Context, params json.RawMessage) (any, error) {
	var req struct {
		SessionID string `json:"sessionId"`
	}
	if json.Unmarshal(params, &req) != nil {
		return nil, invalidParams()
	}
	if _, err := c.mustSee(ctx, req.SessionID); err != nil {
		return nil, err
	}
	c.mu.Lock()
	f := c.fronts[req.SessionID]
	delete(c.fronts, req.SessionID)
	c.mu.Unlock()
	if f != nil {
		f.stop()
	}
	return struct{}{}, nil
}

// sessionLock serializes the attaches to one session on this connection, so two concurrent
// loads cannot leave c.fronts pointing at a frontend the hub has replaced.
func (c *acpConn) sessionLock(sessionID string) *sync.Mutex {
	c.mu.Lock()
	defer c.mu.Unlock()
	l := c.attachL[sessionID]
	if l == nil {
		l = &sync.Mutex{}
		c.attachL[sessionID] = l
	}
	return l
}

// attach makes this connection a frontend of the session. history is replayed first when
// non-nil. Events the hub delivers meanwhile wait in the frontend's queue and follow.
func (c *acpConn) attach(sessionID string, history []json.RawMessage) (*acpFrontend, acphub.Snapshot, error) {
	l := c.sessionLock(sessionID)
	l.Lock()
	defer l.Unlock()
	return c.attachLocked(sessionID, history)
}

func (c *acpConn) attachLocked(sessionID string, history []json.RawMessage) (*acpFrontend, acphub.Snapshot, error) {
	f := newACPFrontend(c, sessionID)
	snap, detach, err := c.s.AgentHub.Attach(sessionID, f)
	if err != nil {
		return nil, acphub.Snapshot{}, err
	}
	f.detach = detach
	c.mu.Lock()
	if c.closed {
		// The connection ended while this attach ran: nobody will stop it later.
		c.mu.Unlock()
		f.stop()
		return nil, acphub.Snapshot{}, context.Canceled
	}
	old := c.fronts[sessionID]
	c.fronts[sessionID] = f
	c.mu.Unlock()
	if old != nil {
		old.cancelPrompt()
		old.stopQuiet() // the hub replaced its sink with ours; do not detach ours
	}
	if err := c.sendHistory(sessionID, history); err != nil {
		f.stop()
		return nil, acphub.Snapshot{}, err
	}
	if snap.Live != nil {
		for _, u := range snap.Live.Updates {
			if err := c.notifyUpdate(sessionID, u); err != nil {
				f.stop()
				return nil, acphub.Snapshot{}, err
			}
		}
	}
	for _, p := range snap.Pending {
		if p.Kind == acphub.PendingPermission {
			f.raisePermission(p.RequestID, p.Raw)
		}
	}
	go f.pump()
	return f, snap, nil
}

func (c *acpConn) sendHistory(sessionID string, messages []json.RawMessage) error {
	for _, u := range chatReplayUpdates(messages) {
		if err := c.notifyUpdate(sessionID, u); err != nil {
			return err
		}
	}
	return nil
}

func (c *acpConn) notifyUpdate(sessionID string, update json.RawMessage) error {
	return c.conn.Notify(c.ctx, acp.MethodSessionUpdate, acp.SessionNotification{SessionID: sessionID, Update: update})
}

// frontendOf is the connection's attachment to a session, attaching without a replay when
// the client prompts a session it has not loaded on this connection.
func (c *acpConn) frontendOf(ctx context.Context, sessionID string) (*acpFrontend, error) {
	if _, err := c.mustSee(ctx, sessionID); err != nil {
		return nil, err
	}
	l := c.sessionLock(sessionID)
	l.Lock()
	defer l.Unlock()
	c.mu.Lock()
	f := c.fronts[sessionID]
	c.mu.Unlock()
	if f != nil && !f.isStopped() {
		return f, nil
	}
	f, _, err := c.attachLocked(sessionID, nil)
	return f, err
}

// ---- prompt and options ----

func (c *acpConn) prompt(ctx context.Context, params json.RawMessage) (any, error) {
	var req acp.PromptRequest
	if json.Unmarshal(params, &req) != nil || len(req.Prompt) == 0 {
		return nil, invalidParams()
	}
	f, err := c.frontendOf(ctx, req.SessionID)
	if err != nil {
		return nil, err
	}
	w, ok := f.beginPrompt()
	if !ok {
		return nil, acphub.ErrBusy
	}
	defer f.endPrompt(w)
	turn, err := c.s.AgentHub.PromptTurn(ctx, req.SessionID, c.id, req.Prompt)
	if err != nil {
		return nil, err
	}
	f.awaitTurn(w, turn)
	select {
	case res := <-w.ch:
		return res.result, res.err
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

func (c *acpConn) setConfig(ctx context.Context, params json.RawMessage) (any, error) {
	var req acp.SetConfigOptionRequest
	if json.Unmarshal(params, &req) != nil || req.ConfigID == "" {
		return nil, invalidParams()
	}
	var value string
	if json.Unmarshal(req.Value, &value) != nil {
		return nil, invalidParams() // the hub forwards string values only
	}
	if _, err := c.mustSee(ctx, req.SessionID); err != nil {
		return nil, err
	}
	if err := c.s.AgentHub.SetConfigOption(ctx, req.SessionID, req.ConfigID, value); err != nil {
		return nil, agentRPCError(err)
	}
	out := map[string]any{}
	if snap, err := c.s.AgentHub.Snapshot(req.SessionID); err == nil && len(snap.ConfigOptions) > 0 {
		out["configOptions"] = snap.ConfigOptions
	}
	return out, nil
}

func (c *acpConn) setMode(ctx context.Context, params json.RawMessage) (any, error) {
	var req acp.SetModeRequest
	if json.Unmarshal(params, &req) != nil || req.ModeID == "" {
		return nil, invalidParams()
	}
	if _, err := c.mustSee(ctx, req.SessionID); err != nil {
		return nil, err
	}
	if err := c.s.AgentHub.SetMode(ctx, req.SessionID, req.ModeID); err != nil {
		return nil, agentRPCError(err)
	}
	return struct{}{}, nil
}

// ---- the connection's frontend on one session ----

type acpPromptResult struct {
	result json.RawMessage
	err    error
}

// acpPromptWait is the prompt a connection waits on; turn is the hub's number of the turn it
// started (0 until Hub.PromptTurn returned).
type acpPromptWait struct {
	ch   chan acpPromptResult
	turn int
}

// acpEndsKept is how many recent turn ends a frontend remembers, for a turn that ended
// before its prompt call returned.
const acpEndsKept = 16

// acpPerm is a permission request sent to the client and not answered yet.
type acpPerm struct {
	id       int64
	haveID   bool
	canceled bool
	cancel   context.CancelFunc
}

// acpFrontend is one connection's attachment to one hub session. The hub never blocks on
// it: Deliver queues, pump writes. A client that falls behind is dropped by the hub and
// the socket is closed, so it reconnects and loads afresh.
type acpFrontend struct {
	c         *acpConn
	sessionID string
	ch        chan acphub.Event
	gone      chan struct{}
	goneOnce  sync.Once
	detach    func()

	mu     sync.Mutex
	waiter *acpPromptWait
	ends   map[int]acpPromptResult // recent turn ends by turn number
	perms  map[string]*acpPerm
}

func newACPFrontend(c *acpConn, sessionID string) *acpFrontend {
	return &acpFrontend{
		c: c, sessionID: sessionID, ch: make(chan acphub.Event, acpFrontendBuffer), gone: make(chan struct{}),
		perms: map[string]*acpPerm{}, ends: map[int]acpPromptResult{},
	}
}

func (f *acpFrontend) ID() acphub.FrontendID { return f.c.id }

func (f *acpFrontend) Deliver(ev acphub.Event) {
	select {
	case f.ch <- ev:
	case <-f.gone:
	}
}

// Dropped: the hub dropped this frontend for falling behind. The socket is closed so the
// client reconnects and loads the session again.
func (f *acpFrontend) Dropped() {
	f.goneOnce.Do(func() { close(f.gone) })
	_ = f.c.ws.Close(websocket.StatusTryAgainLater, "slow_consumer")
	_ = f.c.conn.Close()
}

func (f *acpFrontend) isStopped() bool {
	select {
	case <-f.gone:
		return true
	default:
		return false
	}
}

// stop detaches from the hub (the session keeps running) and ends the pump.
func (f *acpFrontend) stop() {
	if f.detach != nil {
		f.detach()
	}
	f.cancelPrompt()
	f.stopQuiet()
}

// cancelPrompt answers the prompt this connection waits on with stop reason cancelled: the
// client let go of the session (session/close, a re-attach). The session's turn itself is
// not cancelled.
func (f *acpFrontend) cancelPrompt() {
	f.mu.Lock()
	w := f.waiter
	f.mu.Unlock()
	if w != nil {
		select {
		case w.ch <- acpPromptResult{result: json.RawMessage(`{"stopReason":"cancelled"}`)}:
		default:
		}
	}
}

// stopQuiet ends the pump and the open requests without touching the hub attachment.
func (f *acpFrontend) stopQuiet() {
	f.goneOnce.Do(func() { close(f.gone) })
	f.mu.Lock()
	perms := f.perms
	f.perms = map[string]*acpPerm{}
	f.mu.Unlock()
	for _, p := range perms {
		p.cancel()
	}
}

func (f *acpFrontend) beginPrompt() (*acpPromptWait, bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.waiter != nil {
		return nil, false
	}
	f.waiter = &acpPromptWait{ch: make(chan acpPromptResult, 1)}
	return f.waiter, true
}

func (f *acpFrontend) endPrompt(w *acpPromptWait) {
	f.mu.Lock()
	if f.waiter == w {
		f.waiter = nil
	}
	f.mu.Unlock()
}

func (f *acpFrontend) failPrompt(err error) {
	f.mu.Lock()
	w := f.waiter
	f.mu.Unlock()
	if w != nil {
		select {
		case w.ch <- acpPromptResult{err: err}:
		default:
		}
	}
}

// pump writes the hub's events to the client in order.
func (f *acpFrontend) pump() {
	for {
		select {
		case <-f.gone:
			return
		case ev := <-f.ch:
			if !f.event(ev) {
				return
			}
		}
	}
}

// event handles one hub event; false ends the pump (the session ended).
func (f *acpFrontend) event(ev acphub.Event) bool {
	switch ev.Kind {
	case acphub.EventAgentUpdate:
		_ = f.c.notifyUpdate(f.sessionID, ev.Raw)
	case acphub.EventPermission:
		f.raisePermission(ev.RequestID, ev.Raw)
	case acphub.EventPermissionResolved:
		f.withdrawPermission(ev.RequestID)
	case acphub.EventTurnEnd:
		f.turnEnd(ev)
	case acphub.EventState:
		if ev.State == routing.AgentStateEnded || ev.State == routing.AgentStateFailed {
			f.failPrompt(acphub.ErrSessionEnded)
			f.c.mu.Lock()
			if f.c.fronts[f.sessionID] == f {
				delete(f.c.fronts, f.sessionID)
			}
			f.c.mu.Unlock()
			f.goneOnce.Do(func() { close(f.gone) })
			return false
		}
	}
	// agent_elicitation: ACP has no stable form elicitation towards a client; the portal
	// answers those.
	return true
}

// turnEnd records a turn's end and answers the prompt this connection waits on when it is
// that turn's: the end of an earlier turn, still queued behind this one, matches nothing.
// A turn the hub interrupted (its relay was lost) answers with the ACP stop reason
// cancelled, since interrupted is no ACP stop reason.
func (f *acpFrontend) turnEnd(ev acphub.Event) {
	var res struct {
		StopReason string          `json:"stopReason"`
		Error      json.RawMessage `json:"error"`
	}
	out := acpPromptResult{result: ev.Raw}
	if json.Unmarshal(ev.Raw, &res) == nil {
		switch {
		case len(res.Error) > 0:
			out = acpPromptResult{err: &acp.RPCError{Code: acp.CodeInternal, Message: "the agent refused the turn"}}
		case res.StopReason == acphub.StopInterrupted:
			out = acpPromptResult{result: json.RawMessage(`{"stopReason":"cancelled"}`)}
		}
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	f.ends[ev.Turn] = out
	delete(f.ends, ev.Turn-acpEndsKept)
	if w := f.waiter; w != nil && w.turn != 0 && w.turn == ev.Turn {
		select {
		case w.ch <- out:
		default:
		}
	}
}

// awaitTurn binds the waiter to the turn Hub.PromptTurn started; the turn may have ended
// already.
func (f *acpFrontend) awaitTurn(w *acpPromptWait, turn int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	w.turn = turn
	if out, ok := f.ends[turn]; ok {
		select {
		case w.ch <- out:
		default:
		}
	}
}

// raisePermission sends the hub's permission request to the client as a
// session/request_permission request (the agent's own session id swapped for the hub's;
// gateway MCP approvals carry their _meta marker along) and feeds a selected option into
// the hub. The first answer wins there: a client that answers late gets nothing further.
func (f *acpFrontend) raisePermission(requestID string, raw json.RawMessage) {
	ctx, cancel := context.WithCancel(f.c.ctx)
	p := &acpPerm{cancel: cancel}
	f.mu.Lock()
	if f.isStopped() {
		f.mu.Unlock()
		cancel()
		return
	}
	f.perms[requestID] = p
	f.mu.Unlock()
	params := withSessionID(raw, f.sessionID)
	go func() {
		defer cancel()
		var res acp.RequestPermissionResponse
		err := f.c.conn.CallObserved(ctx, acp.MethodRequestPermission, params, &res, func(id int64) {
			f.mu.Lock()
			p.id, p.haveID = id, true
			late := p.canceled
			f.mu.Unlock()
			if late {
				f.sendCancel(id)
			}
		})
		f.mu.Lock()
		if f.perms[requestID] == p {
			delete(f.perms, requestID)
		}
		f.mu.Unlock()
		if err != nil || res.Outcome.Outcome != acp.OutcomeSelected {
			return // withdrawn, the connection ended, or the client cancelled its own card
		}
		switch err := f.c.s.AgentHub.AnswerPermission(f.sessionID, requestID, res.Outcome.OptionID, f.c.id); {
		case err == nil, errors.Is(err, acphub.ErrPermissionResolved), errors.Is(err, acphub.ErrPermissionNotFound),
			errors.Is(err, acphub.ErrSessionEnded), errors.Is(err, acphub.ErrSessionNotFound):
			// Another frontend answered first (expected), or the session is gone.
		default:
			slog.Debug("acp: permission answer not accepted", "session", f.sessionID, "error", err)
		}
	}()
}

// withdrawPermission handles a request resolved elsewhere (portal, timeout, withdrawn,
// session end): ACP's $/cancel_request tells the client to drop its card, and a late
// client response is ignored.
func (f *acpFrontend) withdrawPermission(requestID string) {
	f.mu.Lock()
	p := f.perms[requestID]
	delete(f.perms, requestID)
	var id int64
	var send bool
	if p != nil {
		p.canceled = true
		id, send = p.id, p.haveID
	}
	f.mu.Unlock()
	if p == nil {
		return
	}
	if send {
		f.sendCancel(id)
	}
	p.cancel()
}

func (f *acpFrontend) sendCancel(id int64) {
	_ = f.c.conn.Notify(f.c.ctx, acp.MethodCancelRequest, acp.CancelRequestNotification{RequestID: id})
}

// withSessionID swaps the sessionId member of a request's params for the hub's session id.
func withSessionID(raw json.RawMessage, sessionID string) json.RawMessage {
	var m map[string]json.RawMessage
	if json.Unmarshal(raw, &m) != nil || m == nil {
		m = map[string]json.RawMessage{}
	}
	id, _ := json.Marshal(sessionID)
	m["sessionId"] = id
	out, err := json.Marshal(m)
	if err != nil {
		return raw
	}
	return out
}

// ---- the chat document as a replay ----

// chatReplayUpdates turns a chat document's messages into the session updates a client
// replays on session/load: a user message as user_message_chunk; an assistant message as
// its thoughts, plan, tool calls and text. A message still pending is the live turn, which
// the snapshot supplies.
func chatReplayUpdates(messages []json.RawMessage) []json.RawMessage {
	var out replayUpdates
	for _, raw := range messages {
		var m replayMessage
		if json.Unmarshal(raw, &m) != nil || m.Status == acphub.StatusPending {
			continue
		}
		switch m.Role {
		case acphub.RoleUser:
			out.text("user_message_chunk", m.Content)
		case acphub.RoleAssistant:
			out.assistant(m)
		}
	}
	return out
}

// replayMessage is the part of a stored chat message chatReplayUpdates reads.
type replayMessage struct {
	Role      string                 `json:"role"`
	Content   string                 `json:"content"`
	Reasoning string                 `json:"reasoning"`
	Status    string                 `json:"status"`
	Plan      json.RawMessage        `json:"plan"`
	Calls     []acphub.AgentToolCall `json:"agent_tool_calls"`
}

// replayUpdates collects the session updates chatReplayUpdates builds.
type replayUpdates []json.RawMessage

func (r *replayUpdates) add(v map[string]any) {
	if raw, err := json.Marshal(v); err == nil {
		*r = append(*r, raw)
	}
}

// text adds a text chunk update of kind, unless s is empty.
func (r *replayUpdates) text(kind, s string) {
	if s != "" {
		r.add(map[string]any{"sessionUpdate": kind, "content": map[string]string{"type": "text", "text": s}})
	}
}

// assistant adds an assistant message's thoughts, plan, tool calls and text, in that order.
func (r *replayUpdates) assistant(m replayMessage) {
	r.text("agent_thought_chunk", m.Reasoning)
	if len(m.Plan) > 0 && string(m.Plan) != "null" {
		r.add(map[string]any{"sessionUpdate": "plan", "entries": m.Plan})
	}
	for _, call := range m.Calls {
		r.add(toolCallReplayUpdate(call))
	}
	r.text("agent_message_chunk", m.Content)
}

// toolCallReplayUpdate is the tool_call update for a stored call: id and title always, the
// other fields when set.
func toolCallReplayUpdate(call acphub.AgentToolCall) map[string]any {
	u := map[string]any{"sessionUpdate": "tool_call", "toolCallId": call.ID, "title": call.Title}
	if call.Kind != "" {
		u["kind"] = call.Kind
	}
	if call.Status != "" {
		u["status"] = call.Status
	}
	if len(call.Content) > 0 {
		u["content"] = call.Content
	}
	if len(call.Locations) > 0 {
		u["locations"] = call.Locations
	}
	return u
}
