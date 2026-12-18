// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package gateway

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"op-ai-gateway/internal/portal"
	"strings"
	"testing"
)

const workloadServerID = transfersServerID

type fakePortalWorkload struct {
	portal.API
	doc     portal.AgentWorkloadDocumentDTO
	err     error
	servers []string
}

func (f *fakePortalWorkload) AgentWorkloadDocument(_ context.Context, serverID string) (portal.AgentWorkloadDocumentDTO, error) {
	f.servers = append(f.servers, serverID)
	return f.doc, f.err
}
func (f *fakePortalWorkload) NetbirdOnly(context.Context) bool { return false }
func (f *fakePortalWorkload) CertMeshRequireTLSChecked(context.Context) bool {
	return false
}

func TestHandleAgentWorkloadConfig(t *testing.T) {
	fake := &fakePortalWorkload{doc: portal.AgentWorkloadDocumentDTO{ETag: "wl1", RouterPort: 8790, RouterToken: "tok", Containers: []portal.AgentWorkloadContainerDTO{}}}
	srv := NewTestServer()
	seedTestAgentToken(t, srv, "agt_wl", workloadServerID, "wl-secret")
	srv.Portal = fake
	const path = "/api/agent/v1/workload-config"

	rec := httptest.NewRecorder()
	srv.ServeHTTP(rec, transfersRequest(http.MethodGet, path, "wl-secret", "", nil))
	if rec.Code != http.StatusOK || rec.Header().Get("ETag") != `"wl1"` || rec.Header().Get("Cache-Control") != "no-store" {
		t.Fatalf("200: status %d, headers %v, body %s", rec.Code, rec.Header(), rec.Body.String())
	}
	var raw map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &raw); err != nil || raw["etag"] != "wl1" || raw["router_token"] != "tok" || raw["router_port"] != float64(8790) {
		t.Fatalf("body = %s (%v)", rec.Body.String(), err)
	}
	if len(fake.servers) != 1 || fake.servers[0] != workloadServerID {
		t.Fatalf("derived for %v, want only the agent's own server", fake.servers)
	}

	rec = httptest.NewRecorder()
	srv.ServeHTTP(rec, transfersRequest(http.MethodGet, path+"?server_id=other", "wl-secret", `"wl1"`, nil))
	if rec.Code != http.StatusNotModified || rec.Body.Len() != 0 {
		t.Fatalf("304: status %d, body %q", rec.Code, rec.Body.String())
	}
	if got := fake.servers[len(fake.servers)-1]; got != workloadServerID {
		t.Fatalf("a query parameter chose the server: %q", got)
	}

	rec = httptest.NewRecorder()
	srv.ServeHTTP(rec, transfersRequest(http.MethodGet, path, "", "", nil))
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("no bearer: status %d", rec.Code)
	}

	fake.doc.AwaitsAgentFeatures = true
	rec = httptest.NewRecorder()
	srv.ServeHTTP(rec, transfersRequest(http.MethodGet, path, "wl-secret", "", nil))
	if rec.Code != http.StatusServiceUnavailable || rec.Header().Get("Retry-After") != "1" || rec.Header().Get("ETag") != "" ||
		!strings.Contains(rec.Body.String(), "workload_config.agent_features_pending") {
		t.Fatalf("503: status %d headers %v body %s", rec.Code, rec.Header(), rec.Body.String())
	}
	fake.doc.AwaitsAgentFeatures = false

	fake.err = errors.New("sqlite: database is locked")
	rec = httptest.NewRecorder()
	srv.ServeHTTP(rec, transfersRequest(http.MethodGet, path, "wl-secret", "", nil))
	body := rec.Body.String()
	if rec.Code != http.StatusInternalServerError || rec.Header().Get("ETag") != "" || !strings.Contains(body, "workload_config.read_failed") || strings.Contains(body, "locked") {
		t.Fatalf("500: status %d body %s", rec.Code, body)
	}
}

func TestPushWorkloadDocumentGatedOnFeature(t *testing.T) {
	doc := portal.AgentWorkloadDocumentDTO{ETag: "wl-etag", RouterPort: 8790, Containers: []portal.AgentWorkloadContainerDTO{}}
	srv := NewTestServer()
	srv.Portal = &fakePortalWorkload{doc: doc}
	conn := &agentStreamConn{out: make(chan []byte, agentStreamQueueCapacity)}
	srv.AgentStreams.add(workloadServerID, conn)

	srv.PushWorkloadDocument(workloadServerID)
	if raw, ok := confirmNoFrameArrives(conn); ok {
		t.Fatalf("an agent without workload_docker got a push: %s", raw)
	}
	srv.AgentFeatures.Set(workloadServerID, []string{portal.AgentFeatureWorkloadRole})
	srv.PushWorkloadDocument(workloadServerID)
	if raw, ok := confirmNoFrameArrives(conn); ok {
		t.Fatalf("a workload_role-only agent got a push: %s", raw)
	}

	srv.AgentFeatures.Set(workloadServerID, []string{portal.AgentFeatureWorkloadDocker})
	srv.PushWorkloadDocument(workloadServerID)
	raw, ok := waitForFrame(conn)
	if !ok {
		t.Fatal("a declaring agent never received the push")
	}
	var f streamFrame
	if err := json.Unmarshal(raw, &f); err != nil || f.Type != "workload_config" {
		t.Fatalf("frame = %s (%v)", raw, err)
	}
	var got portal.AgentWorkloadDocumentDTO
	if err := json.Unmarshal(f.Data, &got); err != nil || got.ETag != "wl-etag" {
		t.Fatalf("pushed doc = %s (%v)", f.Data, err)
	}

	// A held or failed derivation pushes nothing.
	srv.Portal = &fakePortalWorkload{doc: portal.AgentWorkloadDocumentDTO{AwaitsAgentFeatures: true}}
	srv.PushWorkloadDocument(workloadServerID)
	if raw, ok := confirmNoFrameArrives(conn); ok {
		t.Fatalf("a held document was pushed: %s", raw)
	}
	srv.Portal = &fakePortalWorkload{err: errors.New("boom")}
	srv.PushWorkloadDocument(workloadServerID)
	if raw, ok := confirmNoFrameArrives(conn); ok {
		t.Fatalf("a failed derivation pushed: %s", raw)
	}
}
