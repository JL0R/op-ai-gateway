// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package gateway

import (
	"bufio"
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"op-ai-gateway/internal/portal"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

const relayArea = "far_0123456789abcdef0123456789abcdef"

// relayPortal knows two bearers: an agent's, and the gateway's own admin
// secret (which the portal refuses for the relay).
type relayPortal struct {
	portal.API
	target portal.StorageListenerTarget
	err    error
	asked  func(areaID, bearer string)
}

func (p *relayPortal) AreaRelayTarget(_ context.Context, areaID, bearer string) (portal.StorageListenerTarget, error) {
	if p.asked != nil {
		p.asked(areaID, bearer)
	}
	if p.err != nil {
		return portal.StorageListenerTarget{}, p.err
	}
	if areaID != relayArea || bearer != "agent-bearer" {
		return portal.StorageListenerTarget{}, portal.ErrAreaRelayUnauthorized
	}
	return p.target, nil
}

// relayServer mounts the relay on a real HTTP server in front of upstream.
func relayServer(t *testing.T, upstream http.Handler) (*httptest.Server, *relayPortal) {
	t.Helper()
	up := httptest.NewServer(upstream)
	t.Cleanup(up.Close)
	p := &relayPortal{target: portal.StorageListenerTarget{BaseURL: up.URL}}
	s := &Server{Portal: p}
	s.storageListener = newStorageListenerClient(func(context.Context) (string, error) { return "", nil })
	mux := http.NewServeMux()
	mux.HandleFunc(areaRelayRoot, s.handleAreaRelay)
	gw := httptest.NewServer(mux)
	t.Cleanup(gw.Close)
	return gw, p
}

func relayRequest(t *testing.T, method, url, bearer string, body io.Reader) *http.Response {
	t.Helper()
	req, err := http.NewRequest(method, url, body)
	if err != nil {
		t.Fatal(err)
	}
	if bearer != "" {
		req.Header.Set("Authorization", "Bearer "+bearer)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	return resp
}

func TestRelayForwardsStreamWithoutBuffering(t *testing.T) {
	release := make(chan struct{})
	var once sync.Once
	// A deferred release runs before the servers' cleanups, which would wait
	// for the open stream.
	defer once.Do(func() { close(release) })
	var gotPath, gotQuery, gotAuth, gotCookie, gotFwd string
	gw, _ := relayServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath, gotQuery, gotAuth = r.URL.EscapedPath(), r.URL.RawQuery, r.Header.Get("Authorization")
		gotCookie, gotFwd = r.Header.Get("Cookie"), r.Header.Get("X-Forwarded-For")
		w.Header().Set("Content-Type", "application/x-ndjson")
		w.Header().Set("Set-Cookie", "upstream=1")
		_, _ = io.WriteString(w, `{"heartbeat":true}`+"\n")
		w.(http.Flusher).Flush()
		<-release // the stream stays open; only the heartbeat is out
		_, _ = io.WriteString(w, `{"seq":1}`+"\n")
	}))

	req, _ := http.NewRequest(http.MethodGet, gw.URL+"/api/agent/v1/area-relay/"+relayArea+"/journal/stream?from=7&x=a%2Fb", nil)
	req.Header.Set("Authorization", "Bearer agent-bearer")
	req.Header.Set("Cookie", "session=gateway-cookie")
	req.Header.Set("X-Forwarded-For", "10.0.0.9")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	line := make(chan string, 1)
	go func() {
		l, _ := bufio.NewReader(resp.Body).ReadString('\n')
		line <- l
	}()
	select {
	case l := <-line:
		if l != `{"heartbeat":true}`+"\n" {
			t.Fatalf("first line %q", l)
		}
	case <-time.After(time.Second):
		t.Fatal("the heartbeat did not arrive through the relay within 1 s: the stream is buffered")
	}
	if resp.Header.Get("Set-Cookie") != "" {
		t.Fatal("an upstream cookie reached the agent")
	}
	if gotPath != "/v1/areas/"+relayArea+"/journal/stream" || gotQuery != "from=7&x=a%2Fb" {
		t.Fatalf("upstream got %s?%s", gotPath, gotQuery)
	}
	if gotAuth != "Bearer agent-bearer" || gotCookie != "" || gotFwd != "" {
		t.Fatalf("upstream headers: auth %q cookie %q forwarded-for %q", gotAuth, gotCookie, gotFwd)
	}
}

func TestRelayStreamsTheRequestBodyAndMethod(t *testing.T) {
	var method, ctype string
	var body []byte
	gw, _ := relayServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		method, ctype = r.Method, r.Header.Get("Content-Type")
		body, _ = io.ReadAll(r.Body)
		w.Header().Set("ETag", "v9")
		w.WriteHeader(http.StatusConflict)
		_, _ = io.WriteString(w, `{"code":"area.conflict"}`)
	}))
	payload := strings.Repeat("0123456789", 100_000)
	req, _ := http.NewRequest(http.MethodPost, gw.URL+"/api/agent/v1/area-relay/"+relayArea+"/journal", strings.NewReader(payload))
	req.Header.Set("Authorization", "Bearer agent-bearer")
	req.Header.Set("Content-Type", "application/octet-stream")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	answer, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != http.StatusConflict || resp.Header.Get("ETag") != "v9" || string(answer) != `{"code":"area.conflict"}` {
		t.Fatalf("answer %d %q %v", resp.StatusCode, answer, resp.Header)
	}
	if method != http.MethodPost || ctype != "application/octet-stream" || string(body) != payload {
		t.Fatalf("upstream got %s %q, %d bytes", method, ctype, len(body))
	}
}

// unauthorizedAnswer is what the storage listener answers to a key it does
// not know (internal/areastore, route).
const unauthorizedAnswer = `{"code":"area.unauthorized"}` + "\n"

func assertUnauthorized(t *testing.T, name string, resp *http.Response) {
	t.Helper()
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != http.StatusUnauthorized || string(b) != unauthorizedAnswer ||
		resp.Header.Get("WWW-Authenticate") != "Bearer" || resp.Header.Get("Content-Type") != "application/json" ||
		resp.Header.Get("Cache-Control") != "no-store" {
		t.Fatalf("%s: %d %q %v, want the listener's 401", name, resp.StatusCode, b, resp.Header)
	}
}

func TestRelayRefusesGatewayAdminSecret(t *testing.T) {
	var reached bool
	gw, _ := relayServer(t, http.HandlerFunc(func(http.ResponseWriter, *http.Request) { reached = true }))
	base := gw.URL + "/api/agent/v1/area-relay/"
	// The portal refuses the gateway's own secret; the relay answers as the
	// listener would for an unknown key, like every other refusal.
	assertUnauthorized(t, "admin secret", relayRequest(t, http.MethodGet, base+relayArea+"/usage", "gateway-admin-secret", nil))
	assertUnauthorized(t, "unknown bearer", relayRequest(t, http.MethodGet, base+relayArea+"/usage", "nope", nil))
	assertUnauthorized(t, "no bearer", relayRequest(t, http.MethodGet, base+relayArea+"/usage", "", nil))
	assertUnauthorized(t, "unknown area", relayRequest(t, http.MethodGet, base+"far_other/usage", "agent-bearer", nil))
	req, _ := http.NewRequest(http.MethodGet, base+relayArea+"/usage", nil)
	req.Header.Set("Authorization", "Basic YWdlbnQ6cHc=")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	assertUnauthorized(t, "basic auth", resp)
	if reached {
		t.Fatal("a refused request reached the storage listener")
	}
}

func TestRelayRefusesPathsThatEscapeTheAreaRoutes(t *testing.T) {
	var reached atomic.Bool
	_, rp := relayServer(t, http.HandlerFunc(func(http.ResponseWriter, *http.Request) { reached.Store(true) }))
	call := func(p string) *httptest.ResponseRecorder {
		t.Helper()
		// The handler is called directly: the mux would redirect an unclean
		// path before it got here, which must not be what keeps it safe.
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodGet, "/", nil)
		parsed, err := http.NewRequest(http.MethodGet, "http://gw"+areaRelayRoot+p, nil)
		if err != nil {
			t.Fatalf("%q: %v", p, err)
		}
		req.URL = parsed.URL
		req.Header.Set("Authorization", "Bearer agent-bearer")
		// The target is the upstream the reached flag watches.
		s := &Server{Portal: &relayPortal{target: rp.target}}
		s.storageListener = newStorageListenerClient(func(context.Context) (string, error) { return "", nil })
		s.handleAreaRelay(rec, req)
		return rec
	}
	// A clean path through the same call does reach the upstream, so the
	// flag below can tell an escaping path that got through.
	call(relayArea + "/usage")
	if !reached.Load() {
		t.Fatal("a clean path never reached the upstream: the check below would be vacuous")
	}
	reached.Store(false)
	for _, p := range []string{
		relayArea + "/../far_other/usage",
		relayArea + "/chunks/../../far_other/usage",
		relayArea + "/chunks/%2e%2e/usage",
		relayArea + "/chunks/%2E%2E/usage",
		relayArea + "/chunks%2F..%2Fusage",
		relayArea + "/chunks/a%2Fb",
		relayArea + "/chunks/a%5Cb",
		relayArea + "/chunks\\..\\usage",
		relayArea + "//usage",
		relayArea + "/usage/",
		relayArea + "/",
		relayArea,
		"",
		"%2e%2e/" + relayArea + "/usage",
		relayArea + "%2Fusage",
		relayArea + "/chunks/%00x",
	} {
		assertUnauthorized(t, p, call(p).Result())
	}
	if reached.Load() {
		t.Fatal("an escaping path reached the storage listener")
	}
}

func TestRelayAnswersUnavailableWhenTheStorageServerIsGone(t *testing.T) {
	gw, p := relayServer(t, http.NotFoundHandler())
	p.target.BaseURL = "http://127.0.0.1:1" // nothing listens
	resp := relayRequest(t, http.MethodGet, gw.URL+"/api/agent/v1/area-relay/"+relayArea+"/usage", "agent-bearer", nil)
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != http.StatusServiceUnavailable || string(b) != `{"code":"area.unavailable"}`+"\n" {
		t.Fatalf("answer %d %q", resp.StatusCode, b)
	}
	p.err = portal.ErrStorageAgentUnreachable
	resp = relayRequest(t, http.MethodGet, gw.URL+"/api/agent/v1/area-relay/"+relayArea+"/usage", "agent-bearer", nil)
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusServiceUnavailable {
		t.Fatalf("unreachable storage agent answered %d", resp.StatusCode)
	}
}

func TestRelayDoesNotRetryAFailedRequest(t *testing.T) {
	var hits int
	var mu sync.Mutex
	gw, _ := relayServer(t, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		mu.Lock()
		hits++
		mu.Unlock()
		w.WriteHeader(http.StatusInsufficientStorage)
	}))
	resp := relayRequest(t, http.MethodPost, gw.URL+"/api/agent/v1/area-relay/"+relayArea+"/journal", "agent-bearer", strings.NewReader("x"))
	_ = resp.Body.Close()
	mu.Lock()
	defer mu.Unlock()
	if resp.StatusCode != http.StatusInsufficientStorage || hits != 1 {
		t.Fatalf("status %d after %d upstream calls", resp.StatusCode, hits)
	}
}
