// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package gateway

import (
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"op-ai-gateway/internal/apierror"
	"op-ai-gateway/internal/inference"
	"op-ai-gateway/internal/provider"
	"strings"
)

// completionsRewrite is what relayCompletionsResponse does to a /v1/completions
// answer (nativeRelay.completionsRewrite): translate is the target's FIM wire
// translator, clientModel the model the client asked for (the answer's model),
// created the answer's created (unix seconds at the gateway). The answer's id
// is cmpl- plus the gateway's request id, known only inside proxyNative.
type completionsRewrite struct {
	translate   func(body []byte, clientModel, id string, created int64) ([]byte, inference.Usage, error)
	clientModel string
	created     int64
}

// relayCompletionsResponse finishes a /v1/completions request, modeled on
// relayDecisionsResponse: it reads the upstream answer up to
// completionsBodyLimit through io.LimitReader(limit+1), so exceeding the bound
// is detected rather than cut, then decides and writes:
//
//   - a 2xx is translated into OpenAI's text_completion and recorded with the
//     tokens the upstream reported (the translator's usage, so the passthrough
//     usage scanner needs no FIM shapes);
//   - a non-2xx keeps its status and becomes the gateway's
//     completions.upstream_error envelope carrying the upstream's own message;
//   - an answer over the bound, broken off, or not translatable is the
//     gateway's 502 completions.upstream_error.
//
// Every outcome records exactly one usage row.
func (s *Server) relayCompletionsResponse(w http.ResponseWriter, r *http.Request, ex nativeExchange, resp *provider.ProxyResponse, rw *completionsRewrite) {
	body, readErr := io.ReadAll(io.LimitReader(resp.Body, completionsBodyLimit+1))
	switch {
	case readErr != nil:
		_, errorCode := s.nativeTerminalStatus(r, resp.StatusCode, ex.req, ex.serverName, false, readErr, ex.start)
		s.failCompletionsRelay(w, r, ex, resp, errorCode, "the completions upstream's response could not be read in full")
		return
	case len(body) > completionsBodyLimit:
		slog.Error("completions upstream response exceeds the buffer bound; refused instead of truncated", "id", ex.id, "path", r.URL.Path, "model", ex.req.Model, "server", ex.serverName, "limit_bytes", completionsBodyLimit)
		s.failCompletionsRelay(w, r, ex, resp, codeCompletionsUpstreamError, "the completions upstream's response is larger than the gateway buffers")
		return
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		// writeDecisionsAnswer's nativeTerminalStatus logs the upstream error.
		s.writeDecisionsAnswer(w, r, ex, resp, decisionsAnswer{body: completionsUpstreamErrorBody(resp.StatusCode, body), contentType: jsonContentType})
		return
	}
	out, usage, err := rw.translate(body, rw.clientModel, "cmpl-"+ex.id, rw.created)
	if err != nil {
		slog.Warn("completions upstream answer could not be translated", "path", r.URL.Path, "model", ex.req.Model, "server", ex.serverName, "err", err)
		s.failCompletionsRelay(w, r, ex, resp, codeCompletionsUpstreamError, err.Error())
		return
	}
	// writeDecisionsAnswer is endpoint-neutral: it writes the answer under the
	// upstream's status with its Content-Length and records the row with this
	// usage, ex.endpoint and the flavor's billing unit.
	s.writeDecisionsAnswer(w, r, ex, resp, decisionsAnswer{body: out, contentType: jsonContentType, usage: usage})
}

// failCompletionsRelay answers a /v1/completions request whose upstream
// answer cannot be relayed with the gateway's own 502
// completions.upstream_error carrying message, and records it as a failed
// relay with errorCode on the row and resp's headers (the upstream did answer).
func (s *Server) failCompletionsRelay(w http.ResponseWriter, r *http.Request, ex nativeExchange, resp *provider.ProxyResponse, errorCode, message string) {
	s.writeDecisionsGatewayError(w, r, ex, resp.Header, decisionsGatewayError{
		status:    http.StatusBadGateway,
		code:      codeCompletionsUpstreamError,
		errorCode: errorCode,
		message:   message,
	})
}

// completionsUpstreamErrorBody is the gateway envelope a non-2xx FIM answer
// becomes: code completions.upstream_error, type upstream_error, and a message
// naming the upstream's status and -- when one of the known shapes yields it --
// its own message. The status itself is relayed by the caller.
func completionsUpstreamErrorBody(status int, body []byte) []byte {
	message := fmt.Sprintf("the completions upstream answered %d", status)
	if upstream := completionsUpstreamMessage(body); upstream != "" {
		message += ": " + upstream
	}
	// Marshal cannot fail on this type (strings only).
	out, _ := json.Marshal(apierror.Body{Error: apierror.ErrorBody{
		Code:    codeCompletionsUpstreamError,
		Message: message,
		Type:    decisionsUpstreamErrorType,
	}})
	return out
}

// completionsUpstreamMessage extracts a FIM upstream's own error message:
// Ollama's {"error":"..."} string, or the shapes decisionsUpstreamMessage
// reads (llama.cpp's {"error":{"message":...}}, FastAPI's detail). Anything
// else yields "".
func completionsUpstreamMessage(body []byte) string {
	var plain struct {
		Error string `json:"error"`
	}
	if json.Unmarshal(body, &plain) == nil {
		if m := strings.TrimSpace(plain.Error); m != "" {
			return m
		}
	}
	return decisionsUpstreamMessage(body)
}
