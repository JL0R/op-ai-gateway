// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package gateway

import (
	"context"
	"encoding/json"
	"log/slog"
	"net/http"
	"op-ai-gateway/internal/apierror"
	"op-ai-gateway/internal/portal"
)

// maxWorkloadDocumentBytes bounds the marshalled workload document the gateway
// sends: the agent reads at most 1 MiB of one WebSocket frame
// (maxAgentFrameBytes, the agent's gwapi.MaxWSFrameBytes) and of one HTTP
// response (gwapi.MaxResponseBytes), and a frame over its read limit closes
// the agent's whole connection. The portal keeps every document under its
// write-time budget (768 KiB); this is the backstop with room for the frame
// envelope.
const maxWorkloadDocumentBytes = int(maxAgentFrameBytes) - 64<<10

// The static answer for every workload document read failure: the cause
// (a store error, an oversized document) is logged, never sent.
const (
	codeWorkloadConfigReadFailed = "workload_config.read_failed"
	msgWorkloadConfigReadFailed  = "could not derive workload document"
)

// handleAgentWorkloadConfig serves ONE agent its workload document -- the
// desired state of the Docker containers of its own server, with the router
// port and token. Like handleAgentTransfers the server comes only from the
// agent token, a conditional GET answers 304, and a failed derivation is a
// static 500: the agent keeps the last document it applied on every answer but
// 200, and the gateway never serves a document it did not derive (an empty one
// in particular would make the agent stop every container). The document
// carries secrets, so it is never cached.
func (s *Server) handleAgentWorkloadConfig(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	if !requireMethod(w, r, http.MethodGet) {
		return
	}
	principal, ok := s.authenticateAgent(w, r)
	if !ok {
		return
	}
	serverID := principal.ServerID
	if s.Portal == nil {
		writeJSON(w, http.StatusInternalServerError, apierror.Response(codeWorkloadConfigReadFailed, msgWorkloadConfigReadFailed, ""))
		return
	}
	dto, err := s.Portal.AgentWorkloadDocument(r.Context(), serverID)
	if err != nil {
		// Deliberately static: err.Error() could carry store internals.
		slog.Error("agent workload document derivation failed", "server_id", serverID, "err", err)
		writeJSON(w, http.StatusInternalServerError, apierror.Response(codeWorkloadConfigReadFailed, msgWorkloadConfigReadFailed, ""))
		return
	}
	// A document derived while the agent's declaration is unknown is held: 503,
	// no document, no ETag. The ingest pushes once the declaration arrives.
	if dto.AwaitsAgentFeatures {
		w.Header().Set("Retry-After", "1")
		writeJSON(w, http.StatusServiceUnavailable, apierror.Response("workload_config.agent_features_pending", "the workload document is held until the agent declares its features", ""))
		return
	}
	raw, err := json.Marshal(dto)
	if err == nil && len(raw) > maxWorkloadDocumentBytes {
		slog.Warn("agent workload document too large to serve; the agent keeps its last one",
			"server_id", serverID, "bytes", len(raw), "max_bytes", maxWorkloadDocumentBytes)
		writeJSON(w, http.StatusInternalServerError, apierror.Response(codeWorkloadConfigReadFailed, msgWorkloadConfigReadFailed, ""))
		return
	}
	w.Header().Set("ETag", `"`+dto.ETag+`"`)
	if etagMatches(r.Header.Get("If-None-Match"), dto.ETag) {
		w.WriteHeader(http.StatusNotModified)
		return
	}
	writeJSON(w, http.StatusOK, dto)
}

// PushWorkloadDocument is the WS push of serverID's current workload document,
// the twin of PushTransferDocument on its own per-server worker. It returns at
// once; see runtimeConfigPusher for the ordering and coalescing rules.
func (s *Server) PushWorkloadDocument(serverID string) {
	s.workloadPush.notify(serverID, s.pushRuntimeConfigSpacing, s.pushWorkloadDocumentPass)
}

// pushWorkloadDocumentPass derives serverID's document and enqueues it as a
// workload_config frame on every open connection of the server. It is gated on
// the agent having declared workload_docker (a binary without it would not
// understand the frame); a held, failed or timed-out derivation, and a
// document over maxWorkloadDocumentBytes, pushes nothing
// -- the agent's poll is the backstop and the gateway never pushes a document
// it did not derive.
func (s *Server) pushWorkloadDocumentPass(serverID string) (sent bool) {
	if !s.AgentFeatures.Has(serverID, portal.AgentFeatureWorkloadDocker) || s.Portal == nil {
		return false
	}
	timeout := s.pushRuntimeConfigTimeout
	if timeout <= 0 {
		timeout = defaultPushRuntimeConfigTimeout
	}
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	dto, err := s.Portal.AgentWorkloadDocument(ctx, serverID)
	if err != nil {
		slog.Debug("push workload document: derive failed", "server_id", serverID, "err", err)
		return false
	}
	if dto.AwaitsAgentFeatures {
		slog.Debug("push workload document: held", "server_id", serverID)
		return false
	}
	b, err := json.Marshal(dto)
	if err != nil {
		slog.Debug("push workload document: marshal failed", "server_id", serverID, "err", err)
		return false
	}
	if len(b) > maxWorkloadDocumentBytes {
		// One frame over the agent's read limit would close its connection.
		slog.Warn("push workload document: too large to push; the agent keeps its last one",
			"server_id", serverID, "bytes", len(b), "max_bytes", maxWorkloadDocumentBytes)
		return false
	}
	return s.AgentStreams.NotifyWorkloadDocument(serverID, b) > 0
}
