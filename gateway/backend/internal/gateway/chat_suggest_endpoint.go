// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package gateway

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"op-ai-gateway/internal/apierror"
	"op-ai-gateway/internal/auth"
	"op-ai-gateway/internal/compat"
	"op-ai-gateway/internal/portal"
	"op-ai-gateway/internal/provider"
	"op-ai-gateway/internal/routing"
	"strings"
	"time"
)

// chatSuggestMaxBytes caps the body of a suggestion request: a draft of at most a few
// thousand characters and six short history turns are far below it.
const chatSuggestMaxBytes int64 = 64 << 10

// chatSuggestTimeout is the server's ceiling on one suggestion, upstream call included.
// A suggestion later than this is no use to someone typing.
const chatSuggestTimeout = 15 * time.Second

// The stable codes of POST /api/portal/chat-suggest.
const (
	codeSuggestModelRequired   = "suggest.model_required"
	codeSuggestPrefixRequired  = "suggest.prefix_required"
	codeChatSuggestUnavailable = "portal.chat_suggest_unavailable"
	codeChatSuggestNotReady    = "portal.chat_suggest_not_ready"
)

// errChatSuggestIneligible is the cause of a gate refusal; it goes to the log only.
var errChatSuggestIneligible = errors.New("not a local, non-group chat or fim model")

// handlePortalChatSuggest serves POST /api/portal/chat-suggest: it continues the draft in
// the portal chat composer by a few words and answers {"suggestion": "..."} (possibly
// ""), the ghost text the browser shows after the caret and inserts on Tab.
//
// It is NON-COMMITTING by construction, not by care. The request names no chat -- the
// browser sends the draft and the last few turns as plain text -- so the handler has no
// thread to read, extend or save; it starts no run, writes no turn and stores nothing.
//
// Auth is requireWebScope(gateway:use), as voice-chat-synth's: a session cookie on this
// POST also needs the X-OP-CSRF header (403 auth.csrf_required), a bearer token does not,
// and a service token is refused 401 whatever it carries. A session may name one of its
// own tokens in X-OP-Run-As-Token (runAsPrincipal, as the /v1 handlers do), so a
// suggestion runs as the principal the thread runs as; another user's token is refused.
// The thread's server override is not sent; a run-as token's own one applies through the
// preflight.
//
// In order:
//
//  1. The body is read under chatSuggestMaxBytes (413 past it) and must be one JSON
//     object of this shape (400 request.invalid_json). A blank model is 400
//     suggest.model_required, a prefix that is missing or not a string 400
//     suggest.prefix_required; an empty prefix is a draft.
//  2. Everything after runs under chatSuggestTimeout.
//  3. The model must be a row of the principal's own listing (portal Models) that is
//     local, no group, and a chat or fim model; otherwise 400
//     portal.chat_suggest_unavailable, the cause logged at Debug only.
//  4. A draft with no text on either side of the cursor is answered "" here, without
//     admission and without an upstream call.
//  5. The draft is trimmed to the model's window (fitChatSuggestDraft) and built into a
//     /v1/completions body when the row is fim (FIM wins), else a /v1/chat/completions
//     body at the lowest reasoning effort the model offers. That body goes through its
//     endpoint's own parser and the one preflight (inferencePreflight: allowlist,
//     overrides, admitPrincipal, whose refusals are answered as they are) and is relayed
//     by the core of that endpoint (relayCompletions or complete) with LoadedOnly set: a
//     suggestion is served only by an instance that has the model loaded, never parks,
//     signals no demand and never loads anything. A preflight that moved the request to
//     another model (a model override, an alias, the unknown-model redirect) is refused
//     400 portal.chat_suggest_unavailable before the relay: the gate judged the named
//     model's row, not the one that would answer.
//  6. The core answers into a buffer. Its routing.no_loaded_instance refusal becomes 409
//     portal.chat_suggest_not_ready; any other non-2xx reaches the browser with the core's
//     status, Content-Type and body (502 when the core set no status). A 2xx is cleaned
//     (cleanSuggestion) into the one line to offer.
//
// Billing is inherited whole: the core records the usage row of the call -- one row per
// suggestion that reaches it, for the principal, its loaded-only refusal included -- with
// the token's capture rule, and the request counts against the principal's limits like
// any other. A refusal before step 5 and a blank draft spend and record nothing; a request
// the preflight moved to another model has been admitted but records no row.
//
// The server's 30 s read and write deadlines are lifted (liftInferenceDeadlines) before the
// body is read, as the cores lift them.
func (s *Server) handlePortalChatSuggest(w http.ResponseWriter, r *http.Request) {
	if !requireMethod(w, r, http.MethodPost) {
		return
	}
	token, ok := s.requireWebScope(w, r, scopeGatewayUse)
	if !ok {
		return
	}
	token, ok = s.runAsPrincipal(w, r, token)
	if !ok {
		return
	}
	liftInferenceDeadlines(w)
	in, ok := readChatSuggestRequest(w, r)
	if !ok {
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), chatSuggestTimeout)
	defer cancel()
	r = r.WithContext(ctx)
	row, err := s.chatSuggestModel(ctx, token, in.Model)
	if err != nil {
		slog.Debug("chat suggestion refused: the model cannot make suggestions", "model", in.Model, "err", err)
		writeChatSuggestUnavailable(w)
		return
	}
	if strings.TrimSpace(*in.Prefix) == "" && strings.TrimSpace(in.Suffix) == "" {
		writeJSON(w, http.StatusOK, map[string]string{"suggestion": ""})
		return
	}
	var (
		d    chatSuggestDraft
		text string
		buf  = &suggestBuffer{header: http.Header{}}
	)
	if row.FIM {
		d = fitChatSuggestDraft(in, row.ContextSize, chatSuggestFIMMaxTokens)
		text, ok = s.suggestFIM(w, r, buf, token, in.Model, d)
	} else {
		d = fitChatSuggestDraft(in, row.ContextSize, chatSuggestChatMaxTokens)
		text, ok = s.suggestChat(w, r, buf, token, in.Model, d, suggestEffortOf(row))
	}
	if !ok {
		return
	}
	if !buf.succeeded() {
		writeSuggestRefusal(w, buf)
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{"suggestion": cleanSuggestion(text, d, !row.FIM)})
}

// readChatSuggestRequest reads and validates the body. On a refusal it has written the
// response and ok is false. prefix is decoded on its own so that a missing or non-string
// one is told from a wrong-typed suffix or history.
func readChatSuggestRequest(w http.ResponseWriter, r *http.Request) (chatSuggestInput, bool) {
	body, ok := readRawJSONLimit(w, r, chatSuggestMaxBytes)
	if !ok {
		return chatSuggestInput{}, false
	}
	var wire struct {
		Model   string            `json:"model"`
		Prefix  json.RawMessage   `json:"prefix"`
		Suffix  string            `json:"suffix"`
		History []chatSuggestTurn `json:"history"`
	}
	if err := json.Unmarshal(body, &wire); err != nil {
		writeJSON(w, http.StatusBadRequest, apierror.Response(codeRequestInvalidJSON, err.Error(), ""))
		return chatSuggestInput{}, false
	}
	in := chatSuggestInput{Model: strings.TrimSpace(wire.Model), Suffix: wire.Suffix, History: wire.History}
	if in.Model == "" {
		writeJSON(w, http.StatusBadRequest, apierror.Response(codeSuggestModelRequired, "model is required", ""))
		return chatSuggestInput{}, false
	}
	var prefix *string
	if len(wire.Prefix) == 0 || json.Unmarshal(wire.Prefix, &prefix) != nil || prefix == nil {
		writeJSON(w, http.StatusBadRequest, apierror.Response(codeSuggestPrefixRequired, "prefix must be a string", ""))
		return chatSuggestInput{}, false
	}
	in.Prefix = prefix
	return in, true
}

// chatSuggestModel is the principal's listing row of model when it is eligible for
// suggestions: local, not a group, and a chat or fim model -- the predicate the portal's
// picker applies to the same row.
func (s *Server) chatSuggestModel(ctx context.Context, token auth.Token, model string) (portal.ModelDTO, error) {
	if s.Portal == nil {
		return portal.ModelDTO{}, errors.New("no portal service")
	}
	for _, row := range s.Portal.Models(ctx, token).Data {
		if row.ID != model {
			continue
		}
		if !row.Local || row.IsGroup || (row.Role != string(routing.RoleChat) && !row.FIM) {
			return portal.ModelDTO{}, errChatSuggestIneligible
		}
		return row, nil
	}
	return portal.ModelDTO{}, errors.New("not in the principal's model listing")
}

// suggestEffortOf is the cheapest reasoning effort row offers, "" for none.
func suggestEffortOf(row portal.ModelDTO) string {
	if row.Reasoning == nil {
		return ""
	}
	return lowestSuggestEffort(row.Reasoning.Levels)
}

// suggestFIM runs d through the completions core into buf and returns the answer's text.
// ok is false when the preflight has already answered w.
func (s *Server) suggestFIM(w http.ResponseWriter, r *http.Request, buf *suggestBuffer, token auth.Token, model string, d chatSuggestDraft) (string, bool) {
	raw := chatSuggestFIMBody(model, d)
	creq, perr := compat.ParseCompletionsRequest(raw)
	if perr != nil {
		writeRequestError(w, perr)
		return "", false
	}
	pf, handled := s.inferencePreflight(w, r, token, raw, completionsInferenceShape(creq.Model))
	if handled {
		return "", false
	}
	if !keepsSuggestModel(w, model, pf) {
		return "", false
	}
	pf.Req.LoadedOnly = true
	s.relayCompletions(buf, r, completionsCall{token: token, req: pf.Req, raw: raw, creq: creq})
	if !buf.succeeded() {
		return "", true
	}
	var answer struct {
		Choices []struct {
			Text string `json:"text"`
		} `json:"choices"`
	}
	if err := json.Unmarshal(buf.body.Bytes(), &answer); err != nil || len(answer.Choices) == 0 {
		slog.Warn("chat suggestion: the completions answer has no text", "model", model, "err", err)
		return "", true
	}
	return answer.Choices[0].Text, true
}

// suggestChat runs d through the buffered chat core into buf and returns the answer's
// text. ok is false when the preflight has already answered w.
func (s *Server) suggestChat(w http.ResponseWriter, r *http.Request, buf *suggestBuffer, token auth.Token, model string, d chatSuggestDraft, effort string) (string, bool) {
	raw := chatSuggestChatBody(model, d, effort)
	req, err := compat.ParseOpenAIChatCompletions(raw)
	if err != nil {
		writeRequestError(w, err)
		return "", false
	}
	pf, handled := s.inferencePreflight(w, r, token, raw, inferenceShape{apiFlavor: "openai_chat_completions", endpoint: endpointChat, model: req.Model})
	if handled {
		return "", false
	}
	if !keepsSuggestModel(w, model, pf) {
		return "", false
	}
	req = pf.mergeInto(req)
	req.LoadedOnly = true
	s.logInferenceRequest(r, token, req)
	var text string
	s.complete(buf, r, token, req, raw, func(resp provider.Response) any {
		text = resp.Text
		return compat.OpenAIChatResponse("chatcmpl_mock", req.Model, resp.Text, resp.ToolCalls, resp.Usage)
	})
	return text, true
}

// keepsSuggestModel refuses, as the gate does, a suggestion the preflight moved to another
// model (the principal's model override, an alias or the unknown-model redirect): the leg
// and the window were chosen from model's listing row, which says nothing about the model
// that would answer. ok is false when it has answered w.
func keepsSuggestModel(w http.ResponseWriter, model string, pf preflight) bool {
	if pf.Req.Model == model {
		return true
	}
	slog.Debug("chat suggestion refused: the preflight moved the request to another model", "model", model, "effective_model", pf.Req.Model)
	writeChatSuggestUnavailable(w)
	return false
}

// writeChatSuggestUnavailable answers 400 portal.chat_suggest_unavailable; the cause is
// the caller's to log.
func writeChatSuggestUnavailable(w http.ResponseWriter) {
	writeJSON(w, http.StatusBadRequest, apierror.Response(codeChatSuggestUnavailable, "the model cannot make prompt suggestions", ""))
}

// writeSuggestRefusal answers a core's failure: the loaded-only refusal as 409
// portal.chat_suggest_not_ready, anything else with the core's status, Content-Type and
// body. A core that wrote nothing at all is answered 502 provider.unavailable, and one
// that wrote a body without a status 502 with that body.
func writeSuggestRefusal(w http.ResponseWriter, buf *suggestBuffer) {
	var body apierror.Body
	if json.Unmarshal(buf.body.Bytes(), &body) == nil && body.Error.Code == routing.ErrNoLoadedInstance.Error() {
		writeJSON(w, http.StatusConflict, apierror.Response(codeChatSuggestNotReady, "the suggestion model is not loaded", ""))
		return
	}
	if buf.body.Len() == 0 && buf.status == 0 {
		writeJSON(w, http.StatusBadGateway, apierror.Response(provider.ErrUnavailable.Error(), "the suggestion model gave no answer", ""))
		return
	}
	status := buf.status
	if status == 0 {
		status = http.StatusBadGateway
	}
	if ct := buf.header.Get(contentTypeHeader); ct != "" {
		w.Header().Set(contentTypeHeader, ct)
	}
	w.WriteHeader(status)
	_, _ = w.Write(buf.body.Bytes())
}

// suggestBuffer is the http.ResponseWriter a suggestion's core answers into: it keeps the
// headers, the status and the body, and sends nothing. It is no http.Flusher; both cores
// answer a non-streaming request whole.
type suggestBuffer struct {
	header http.Header
	status int
	body   bytes.Buffer
}

func (b *suggestBuffer) Header() http.Header { return b.header }

// succeeded reports a 2xx answer.
func (b *suggestBuffer) succeeded() bool { return b.status >= 200 && b.status < 300 }

func (b *suggestBuffer) WriteHeader(status int) {
	if b.status == 0 {
		b.status = status
	}
}

func (b *suggestBuffer) Write(p []byte) (int, error) {
	b.WriteHeader(http.StatusOK)
	return b.body.Write(p)
}
