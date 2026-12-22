// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package main

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/coder/websocket"
)

// syncBuf is a bytes.Buffer safe for the bridge goroutines and the polling test.
type syncBuf struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (s *syncBuf) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.Write(p)
}

func (s *syncBuf) String() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.String()
}

func (s *syncBuf) Len() int { return len(s.String()) }

func envFn(m map[string]string) func(string) string { return func(k string) string { return m[k] } }

// echoServer answers every text frame with "echo:<frame>" and records the bearer header.
func echoServer(t *testing.T, auth *atomic.Value, closeAfter int) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		auth.Store(r.Header.Get("Authorization"))
		ws, err := websocket.Accept(w, r, nil)
		if err != nil {
			return
		}
		n := 0
		for {
			typ, data, err := ws.Read(context.Background())
			if err != nil {
				return
			}
			n++
			_ = ws.Write(context.Background(), typ, append([]byte("echo:"), data...))
			if closeAfter > 0 && n >= closeAfter {
				_ = ws.Close(websocket.StatusGoingAway, "bye")
				return
			}
		}
	}))
	t.Cleanup(srv.Close)
	return srv
}

func TestBridgePumpsBothWays(t *testing.T) {
	var auth atomic.Value
	srv := echoServer(t, &auth, 0)
	pr, pw := io.Pipe()
	var out, errb syncBuf
	done := make(chan int, 1)
	go func() {
		done <- run([]string{srv.URL + "/acp/codex"}, envFn(map[string]string{"OP_ACP_TOKEN": "tok"}), pr, &out, &errb)
	}()
	_, _ = pw.Write([]byte("{\"a\":1}\n{\"b\":2}\n"))
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) && strings.Count(out.String(), "\n") < 2 {
		time.Sleep(10 * time.Millisecond)
	}
	_ = pw.Close()
	if code := <-done; code != 0 {
		t.Fatalf("exit = %d, stderr %q", code, errb.String())
	}
	if got := out.String(); got != "echo:{\"a\":1}\necho:{\"b\":2}\n" {
		t.Fatalf("stdout = %q", got)
	}
	if got := auth.Load(); got != "Bearer tok" {
		t.Fatalf("authorization = %v", got)
	}
}

func TestBridgeMissingToken(t *testing.T) {
	var out, errb syncBuf
	code := run([]string{"wss://example.invalid/acp/x"}, envFn(nil), strings.NewReader(""), &out, &errb)
	if code != 2 || !strings.Contains(errb.String(), "OP_ACP_TOKEN is not set") {
		t.Fatalf("code %d stderr %q", code, errb.String())
	}
	if out.Len() != 0 {
		t.Fatalf("stdout = %q", out.String())
	}
}

func TestBridgeStdinEOFClosesCleanly(t *testing.T) {
	var auth atomic.Value
	srv := echoServer(t, &auth, 0)
	var out, errb syncBuf
	code := run([]string{srv.URL + "/acp/codex"}, envFn(map[string]string{"OP_ACP_TOKEN": "tok"}), strings.NewReader(""), &out, &errb)
	if code != 0 {
		t.Fatalf("exit = %d, stderr %q", code, errb.String())
	}
}

func TestBridgeClosedSocketExitsOne(t *testing.T) {
	var auth atomic.Value
	srv := echoServer(t, &auth, 1)
	pr, pw := io.Pipe()
	defer pw.Close()
	var out, errb syncBuf
	done := make(chan int, 1)
	go func() {
		done <- run([]string{srv.URL + "/acp/codex"}, envFn(map[string]string{"OP_ACP_TOKEN": "tok"}), pr, &out, &errb)
	}()
	_, _ = pw.Write([]byte("{}\n"))
	select {
	case code := <-done:
		if code != 1 || !strings.Contains(errb.String(), "bye") {
			t.Fatalf("code %d stderr %q", code, errb.String())
		}
	case <-time.After(5 * time.Second):
		t.Fatal("bridge did not exit on a closed socket")
	}
}

func TestBridgeUsageAndSchemes(t *testing.T) {
	var out, errb syncBuf
	if code := run(nil, envFn(map[string]string{"OP_ACP_TOKEN": "t"}), strings.NewReader(""), &out, &errb); code != 2 {
		t.Fatalf("no args: code %d", code)
	}
	for in, want := range map[string]string{
		"https://h/acp/x": "wss://h/acp/x",
		"wss://h/acp/x":   "wss://h/acp/x",
	} {
		got, err := dialURL(in)
		if err != nil || got != want {
			t.Fatalf("dialURL(%q) = %q, %v", in, got, err)
		}
	}
	if _, err := dialURL("ftp://h/x"); err == nil {
		t.Fatal("ftp accepted")
	}
}

// TestBridgeCleartextOnlyToLoopback pins M4: http:// and ws:// would send OP_ACP_TOKEN in
// clear, so they are accepted only for a loopback host; https and wss go anywhere.
func TestBridgeCleartextOnlyToLoopback(t *testing.T) {
	for in, want := range map[string]string{
		"http://127.0.0.1:8080/acp/x": "ws://127.0.0.1:8080/acp/x",
		"ws://localhost/acp/x":        "ws://localhost/acp/x",
		"http://[::1]:9/acp/x":        "ws://[::1]:9/acp/x",
		"http://127.1.2.3/acp/x":      "ws://127.1.2.3/acp/x",
		"https://gw.example/acp/x":    "wss://gw.example/acp/x",
	} {
		if got, err := dialURL(in); err != nil || got != want {
			t.Errorf("dialURL(%q) = %q, %v; want %q", in, got, err, want)
		}
	}
	for _, in := range []string{
		"http://gw.example/acp/x", "ws://gw.example/acp/x", "http://10.0.0.5/acp/x",
		"ws://localhost.evil.example/acp/x", "http://0.0.0.0/acp/x",
	} {
		if got, err := dialURL(in); err == nil {
			t.Errorf("dialURL(%q) = %q, want a refusal", in, got)
		}
	}
	var out, errb syncBuf
	code := run([]string{"http://gw.example/acp/x"}, envFn(map[string]string{"OP_ACP_TOKEN": "t"}), strings.NewReader(""), &out, &errb)
	if code != 2 || !strings.Contains(errb.String(), "loopback") || out.String() != "" {
		t.Fatalf("cleartext to a remote host: code %d stderr %q", code, errb.String())
	}
}
