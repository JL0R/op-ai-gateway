// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package gateway

import (
	"bufio"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"op-ai-gateway/internal/portal"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"
)

func readStreamFrame(t *testing.T, ctx context.Context, conn *websocket.Conn) streamFrame {
	t.Helper()
	readCtx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	_, raw, err := conn.Read(readCtx)
	if err != nil {
		t.Fatalf("read frame: %v", err)
	}
	var f streamFrame
	if err := json.Unmarshal(raw, &f); err != nil {
		t.Fatalf("unmarshal frame: %v (%s)", err, raw)
	}
	return f
}

func TestWorkloadLogsSubscribeSendsWatchFrame(t *testing.T) {
	srv := NewTestServer()
	srv.SetBaseContext(context.Background())
	seedTestAgentToken(t, srv, "agt_wl", "mock-host-qwen", "agent-secret")
	ts := httptest.NewServer(srv)
	defer ts.Close()
	ctx := context.Background()
	conn, _, err := dialAgentStream(t, ctx, wsURL(ts.URL, "/api/agent/v1/stream"), "agent-secret")
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	defer conn.CloseNow()

	// A fresh connection is answered with the (empty) watch sets of both log paths.
	if f := readStreamFrame(t, ctx, conn); f.Type != "runtime_log_config" {
		t.Fatalf("first frame = %q", f.Type)
	}
	f := readStreamFrame(t, ctx, conn)
	var cmd workloadLogWatchFrame
	if f.Type != "workload_log_config" || json.Unmarshal(f.Data, &cmd) != nil || cmd.ContainerIDs == nil || len(cmd.ContainerIDs) != 0 {
		t.Fatalf("connect restate = %q %s", f.Type, f.Data)
	}

	_, unsub, ok := srv.WorkloadLogs.subscribe("mock-host-qwen", "ctr_1")
	if !ok {
		t.Fatal("subscribe refused")
	}
	f = readStreamFrame(t, ctx, conn)
	cmd = workloadLogWatchFrame{}
	if f.Type != "workload_log_config" || json.Unmarshal(f.Data, &cmd) != nil ||
		len(cmd.ContainerIDs) != 1 || cmd.ContainerIDs[0] != "ctr_1" || cmd.Epochs["ctr_1"] == 0 {
		t.Fatalf("watch frame = %q %s", f.Type, f.Data)
	}
	if !strings.Contains(string(f.Data), `"container_ids"`) {
		t.Fatalf("wire name: %s", f.Data)
	}
	unsub()
	f = readStreamFrame(t, ctx, conn)
	cmd = workloadLogWatchFrame{}
	if f.Type != "workload_log_config" || json.Unmarshal(f.Data, &cmd) != nil || len(cmd.ContainerIDs) != 0 {
		t.Fatalf("stop frame = %q %s", f.Type, f.Data)
	}
}

func TestIngestWorkloadLogPublishesSanitized(t *testing.T) {
	srv := &Server{WorkloadLogs: newRuntimeLogRegistry()}
	sub, unsub, _ := srv.WorkloadLogs.subscribe("srv-1", "ctr_1")
	defer unsub()

	raw := `{"container_id":"ctr_1","scrollback":true,"more":false,"entries":[
		{"at":"2026-12-18T10:00:00Z","stream":"stdout","text":"hello\n","event":"started","exit_code":9},
		{"at":"2026-12-18T10:00:01Z","stream":"stderr","text":"boom\n"},
		{"at":"2026-12-18T10:00:02Z","stream":"event","event":"started","text":"forged text"},
		{"at":"2026-12-18T10:00:03Z","stream":"event","event":"exited","exit_code":0},
		{"at":"2026-12-18T10:00:04Z","stream":"event","event":"dropped","text":"1234 bytes dropped"},
		{"at":"2026-12-18T10:00:05Z","stream":"event","event":"rm -rf"},
		{"at":"2026-12-18T10:00:06Z","stream":"weird","text":"x"},
		{"at":"` + strings.Repeat("9", 200) + `","stream":"stdout","text":"late"}]}`
	srv.ingestWorkloadLog("srv-1", json.RawMessage(raw))
	batch := <-sub.ch
	out := workloadBatchOf(batch)
	if !out.Scrollback || len(out.Entries) != 6 {
		t.Fatalf("batch = %+v", out)
	}
	e := out.Entries
	if e[0].Stream != "stdout" || e[0].Text != "hello\n" || e[0].Event != "" || e[0].ExitCode != nil {
		t.Fatalf("a text entry kept an event: %+v", e[0])
	}
	if e[2].Event != "started" || e[2].Text != "" {
		t.Fatalf("event entry carries free text: %+v", e[2])
	}
	if e[3].Event != "exited" || e[3].ExitCode == nil || *e[3].ExitCode != 0 {
		t.Fatalf("exit code lost: %+v", e[3])
	}
	if e[4].Event != "dropped" || e[4].DroppedBytes != 1234 || e[4].Text != "" {
		t.Fatalf("dropped marker: %+v", e[4])
	}
	if len(e[5].At) > runtimeLogMaxAtLen {
		t.Fatalf("at not clamped: %d", len(e[5].At))
	}

	// A frame for a container nobody watches, a malformed one and an oversized
	// entry list are all harmless.
	srv.ingestWorkloadLog("srv-1", json.RawMessage(`{"container_id":"ctr_other","entries":[{"stream":"stdout","text":"x"}]}`))
	srv.ingestWorkloadLog("srv-1", json.RawMessage(`{`))
	srv.ingestWorkloadLog("srv-2", json.RawMessage(`{"container_id":"ctr_1","entries":[{"stream":"stdout","text":"x"}]}`))
	var many []string
	for range runtimeLogMaxEntries + 5 {
		many = append(many, `{"stream":"stdout","text":"x"}`)
	}
	srv.ingestWorkloadLog("srv-1", json.RawMessage(`{"container_id":"ctr_1","entries":[`+strings.Join(many, ",")+`]}`))
	if got := <-sub.ch; len(got.Entries) != runtimeLogMaxEntries {
		t.Fatalf("entries = %d", len(got.Entries))
	}
	select {
	case extra := <-sub.ch:
		t.Fatalf("unexpected batch %+v", extra)
	default:
	}
}

func workloadLogRoute(t *testing.T, ts *httptest.Server, env moduleOffEnv, id string, cookie *http.Cookie) *http.Response {
	t.Helper()
	req, err := http.NewRequest(http.MethodGet, ts.URL+"/api/portal/workload-containers/"+id+"/logs", nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set(csrfHeaderName, "1")
	req.AddCookie(cookie)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	return resp
}

func createLogTestContainer(t *testing.T, env moduleOffEnv) string {
	t.Helper()
	rec := doJSON(t, env.srv, env.owner, http.MethodPost, "/api/portal/workload-containers", containerBody(nil))
	if rec.Code != http.StatusCreated {
		t.Fatalf("create = %d %s", rec.Code, rec.Body.String())
	}
	var dto portal.WorkloadContainerDTO
	if err := json.Unmarshal(rec.Body.Bytes(), &dto); err != nil {
		t.Fatal(err)
	}
	return dto.ID
}

func TestWorkloadLogsRouteRequiresContainerRight(t *testing.T) {
	env := newWorkloadContainerEnv(t)
	id := createLogTestContainer(t, env)
	ts := httptest.NewServer(env.srv)
	defer ts.Close()

	for name, tc := range map[string]struct {
		id     string
		cookie *http.Cookie
	}{
		"stranger":   {id, env.stranger},
		"unknown id": {"ctr_missing", env.owner},
		"ai manager": {id, env.aiMgr},
	} {
		resp := workloadLogRoute(t, ts, env, tc.id, tc.cookie)
		resp.Body.Close()
		if resp.StatusCode != http.StatusNotFound {
			t.Fatalf("%s: status = %d, want 404", name, resp.StatusCode)
		}
	}
	if got := env.srv.WorkloadLogs.watched("srv_wl"); len(got) != 0 {
		t.Fatalf("a refused request subscribed: %v", got)
	}
	for _, method := range []string{http.MethodPost, http.MethodPut} {
		rec := doJSON(t, env.srv, env.owner, method, "/api/portal/workload-containers/"+id+"/logs", "")
		if rec.Code != http.StatusMethodNotAllowed {
			t.Fatalf("%s logs = %d", method, rec.Code)
		}
	}
}

func TestWorkloadLogsStatusOfflineAndUnsupported(t *testing.T) {
	env := newWorkloadContainerEnv(t)
	id := createLogTestContainer(t, env)
	ts := httptest.NewServer(env.srv)
	defer ts.Close()

	resp := workloadLogRoute(t, ts, env, id, env.owner)
	if resp.StatusCode != http.StatusOK || !strings.HasPrefix(resp.Header.Get("Content-Type"), "text/event-stream") {
		t.Fatalf("status = %d %q", resp.StatusCode, resp.Header.Get("Content-Type"))
	}
	reader := bufio.NewReader(resp.Body)
	event, data := readPerfSSEFrame(t, reader, 3*time.Second)
	if event != "status" || !strings.Contains(data, `"offline"`) {
		t.Fatalf("no connection: %s %s", event, data)
	}
	if got := env.srv.WorkloadLogs.watched("srv_wl"); len(got) != 1 || got[0] != id {
		t.Fatalf("watched = %v", got)
	}

	// An agent connects without the feature: the next evaluation says unsupported.
	conn := &agentStreamConn{out: make(chan []byte, agentStreamQueueCapacity)}
	env.srv.AgentStreams.add("srv_wl", conn)
	env.srv.AgentFeatures.Set("srv_wl", []string{"runtime_manager"})
	if got := env.srv.workloadLogState("srv_wl"); got != runtimeLogStateUnsupported {
		t.Fatalf("state = %q, want unsupported", got)
	}
	env.srv.AgentFeatures.Set("srv_wl", []string{portal.AgentFeatureWorkloadDocker})
	if got := env.srv.workloadLogState("srv_wl"); got != runtimeLogStateStreaming {
		t.Fatalf("state = %q, want streaming", got)
	}

	// Live output reaches the open stream as a `log` event.
	env.srv.ingestWorkloadLog("srv_wl", json.RawMessage(`{"container_id":"`+id+`","scrollback":true,"entries":[{"at":"2026-12-18T10:00:00Z","stream":"stdout","text":"up\n"}]}`))
	event, data = readPerfSSEFrame(t, reader, 3*time.Second)
	if event != "log" {
		t.Fatalf("event = %q", event)
	}
	var batch WorkloadLogBatchDTO
	if err := json.Unmarshal([]byte(data), &batch); err != nil || !batch.Scrollback || len(batch.Entries) != 1 || batch.Entries[0].Text != "up\n" {
		t.Fatalf("batch = %s %v", data, err)
	}
	resp.Body.Close()
	deadline := time.Now().Add(3 * time.Second)
	for len(env.srv.WorkloadLogs.watched("srv_wl")) != 0 {
		if time.Now().After(deadline) {
			t.Fatal("watch not released after the view closed")
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func TestIngestWorkloadLogDroppedTextIsNeverTrusted(t *testing.T) {
	srv := &Server{WorkloadLogs: newRuntimeLogRegistry()}
	sub, unsub, _ := srv.WorkloadLogs.subscribe("srv-1", "ctr_1")
	defer unsub()
	for text, want := range map[string]int64{
		"":                                      0,
		"   \t ":                                0,
		"abc bytes dropped":                     0,
		"-5 bytes dropped":                      0,
		"0 bytes dropped":                       0,
		"99999999999999999999999 bytes dropped": 0,
		"42 bytes dropped":                      42,
	} {
		srv.ingestWorkloadLog("srv-1", json.RawMessage(`{"container_id":"ctr_1","entries":[{"stream":"event","event":"dropped","text":`+strconv.Quote(text)+`}]}`))
		got := (<-sub.ch).Entries
		if len(got) != 1 || got[0].Event != "dropped" || got[0].DroppedBytes != want || got[0].Text != "" {
			t.Fatalf("text %q -> %+v, want dropped_bytes %d", text, got, want)
		}
	}
}

func TestClampTextCutsOnRuneBoundary(t *testing.T) {
	s := "ab" + "\u00e9\u20ac\U0001F600" // 2 + 2 + 3 + 4 bytes
	for n, want := range map[int]string{
		0: "", 2: "ab", 3: "ab", 4: "ab\u00e9", 5: "ab\u00e9", 6: "ab\u00e9", 7: "ab\u00e9\u20ac", 10: "ab\u00e9\u20ac", 11: s, 50: s,
	} {
		if got := clampText(s, n); got != want {
			t.Fatalf("clampText(%d) = %q, want %q", n, got, want)
		}
	}
}

// An "exited" marker without an exit code (the agent could not read it)
// stays without one end to end: the portal must not show "exited with code 0".
func TestIngestWorkloadLogKeepsAnUnknownExitCodeUnknown(t *testing.T) {
	srv := &Server{WorkloadLogs: newRuntimeLogRegistry()}
	sub, unsub, _ := srv.WorkloadLogs.subscribe("srv-1", "ctr_1")
	defer unsub()
	srv.ingestWorkloadLog("srv-1", json.RawMessage(`{"container_id":"ctr_1","entries":[
		{"stream":"event","event":"exited"},
		{"stream":"event","event":"exited","exit_code":137}]}`))
	out := workloadBatchOf(<-sub.ch)
	if len(out.Entries) != 2 {
		t.Fatalf("entries = %+v", out.Entries)
	}
	if out.Entries[0].ExitCode != nil {
		t.Fatalf("an absent exit code became %d", *out.Entries[0].ExitCode)
	}
	if out.Entries[1].ExitCode == nil || *out.Entries[1].ExitCode != 137 {
		t.Fatalf("a reported exit code was lost: %+v", out.Entries[1])
	}
	raw, _ := json.Marshal(out.Entries[0])
	if strings.Contains(string(raw), "exit_code") {
		t.Fatalf("an unknown exit code is on the wire: %s", raw)
	}
}
