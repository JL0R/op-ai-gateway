// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package wlrt

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

const pushedSecret = "s3cr3t-value-123"

func ringText(h *logHub, id string) string {
	h.mu.Lock()
	defer h.mu.Unlock()
	var sb strings.Builder
	if l := h.logs[id]; l != nil {
		for _, e := range l.ring.items() {
			sb.WriteString(e.Text)
		}
	}
	return sb.String()
}

func TestMaskPushMasksLaterOutput(t *testing.T) {
	hub := newLogHub(time.Now)
	hub.configure("a", nil, "")
	follower := hub.newStreamMask("a")
	n, err := hub.addMask("a", []MaskValue{{Name: "api", Value: pushedSecret}})
	if err != nil || n != 1 {
		t.Fatalf("addMask = %d, %v", n, err)
	}
	// A running follower (bound before the push) and a later one are masked.
	hub.write("a", streamStderr, []byte("boom "+pushedSecret+"\n"), follower)
	hub.write("a", streamStderr, []byte("again "+pushedSecret+"\n"), hub.newStreamMask("a"))
	got := ringText(hub, "a")
	if strings.Contains(got, pushedSecret) || strings.Count(got, "${secret:vault:api}") != 2 {
		t.Fatalf("ring = %q", got)
	}
}

func TestMaskPushSplitAcrossWrites(t *testing.T) {
	hub := newLogHub(time.Now)
	hub.configure("a", nil, "")
	follower := hub.newStreamMask("a")
	if _, err := hub.addMask("a", []MaskValue{{Name: "api", Value: pushedSecret}}); err != nil {
		t.Fatal(err)
	}
	hub.write("a", streamStderr, []byte("x "+pushedSecret[:7]), follower)
	hub.write("a", streamStderr, []byte(pushedSecret[7:]+" y\n"), follower)
	got := ringText(hub, "a")
	if strings.Contains(got, pushedSecret[:7]) || !strings.Contains(got, "${secret:vault:api}") {
		t.Fatalf("ring = %q", got)
	}
}

// A push in the middle of a held-back prefix: the held bytes are rescanned
// with the new masker, so a value that completes after the push is masked.
func TestMaskPushWhilePrefixHeld(t *testing.T) {
	hub := newLogHub(time.Now)
	hub.configure("a", map[string]string{"OLD": "old-secret-value"}, "")
	follower := hub.newStreamMask("a")
	hub.write("a", streamStderr, []byte("old-sec"), follower) // held back
	if _, err := hub.addMask("a", []MaskValue{{Name: "api", Value: pushedSecret}}); err != nil {
		t.Fatal(err)
	}
	hub.write("a", streamStderr, []byte("ret-value ok "+pushedSecret+"\n"), follower)
	got := ringText(hub, "a")
	if strings.Contains(got, pushedSecret) || strings.Contains(got, "old-sec") {
		t.Fatalf("ring = %q", got)
	}
}

func TestMaskPushShortValueNotMasked(t *testing.T) {
	hub := newLogHub(time.Now)
	hub.configure("a", nil, "")
	follower := hub.newStreamMask("a")
	n, err := hub.addMask("a", []MaskValue{{Name: "short", Value: "1234567"}})
	if err != nil || n != 0 {
		t.Fatalf("addMask = %d, %v; want 0, nil", n, err)
	}
	hub.write("a", streamStderr, []byte("1234567\n"), follower)
	if got := ringText(hub, "a"); got != "1234567\n" {
		t.Fatalf("ring = %q", got)
	}
}

func TestMaskPushDedupesAndCaps(t *testing.T) {
	hub := newLogHub(time.Now)
	hub.configure("a", map[string]string{"START": "start-secret-value"}, "")
	vals := []MaskValue{{Name: "api", Value: pushedSecret}}
	for range 2 {
		if n, err := hub.addMask("a", vals); err != nil || n != 1 {
			t.Fatalf("addMask = %d, %v", n, err)
		}
	}
	count := func() int {
		hub.mu.Lock()
		defer hub.mu.Unlock()
		return len(hub.logs["a"].masker.pairs)
	}
	if got := count(); got != 2 {
		t.Fatalf("pairs after two identical pushes = %d, want 2", got)
	}
	// Fill up to the cap: 2 held + 254 more.
	for batch := 0; batch < 8; batch++ {
		var vs []MaskValue
		for i := 0; i < 32 && batch*32+i < 254; i++ {
			vs = append(vs, MaskValue{Name: "n", Value: fmt.Sprintf("filler-value-%04d", batch*32+i)})
		}
		if len(vs) == 0 {
			break
		}
		if _, err := hub.addMask("a", vs); err != nil {
			t.Fatalf("batch %d: %v", batch, err)
		}
	}
	if got := count(); got != maxMaskPairs {
		t.Fatalf("pairs = %d, want %d", got, maxMaskPairs)
	}
	// One more distinct value is over the cap; a duplicate or a short one is not.
	if _, err := hub.addMask("a", []MaskValue{{Name: "x", Value: "one-too-many-value"}}); !errors.Is(err, ErrMaskLimit) {
		t.Fatalf("over the cap: %v, want ErrMaskLimit", err)
	}
	if got := count(); got != maxMaskPairs {
		t.Fatalf("a refused push changed the masker: %d pairs", got)
	}
	if n, err := hub.addMask("a", []MaskValue{{Name: "x", Value: pushedSecret}, {Name: "s", Value: "short"}}); err != nil || n != 1 {
		t.Fatalf("duplicate + short at the cap: %d, %v", n, err)
	}
}

func TestMaskPushKeepsStartSecrets(t *testing.T) {
	hub := newLogHub(time.Now)
	hub.configure("a", map[string]string{"START": "start-secret-value"}, "reg-auth-credential")
	follower := hub.newStreamMask("a")
	if _, err := hub.addMask("a", []MaskValue{{Name: "api", Value: pushedSecret}}); err != nil {
		t.Fatal(err)
	}
	hub.write("a", streamStderr, []byte("start-secret-value reg-auth-credential "+pushedSecret+"\n"), follower)
	got := ringText(hub, "a")
	for _, leak := range []string{"start-secret-value", "reg-auth-credential", pushedSecret} {
		if strings.Contains(got, leak) {
			t.Fatalf("ring leaks %q: %q", leak, got)
		}
	}
	if !strings.Contains(got, "${secret:START}") || !strings.Contains(got, "${registry_auth}") {
		t.Fatalf("placeholders lost: %q", got)
	}
}

// A push reaches only the id's current log: followers of a superseded
// generation keep their own masker, and an unknown or removed instance is
// ErrNotFound.
func TestMaskPushIsPerLog(t *testing.T) {
	hub := newLogHub(time.Now)
	hub.configure("a", nil, "")
	oldFollower := hub.newStreamMask("a")
	hub.mu.Lock()
	hub.supersedeDrainLocked("a")
	hub.retainLocked("a", time.Now())
	hub.mu.Unlock()
	hub.configure("a", nil, "")
	_ = hub.newStreamMask("a")
	live := hub.current("a")
	if _, err := hub.addMask("a", []MaskValue{{Name: "api", Value: pushedSecret}}); err != nil {
		t.Fatal(err)
	}
	if oldFollower.m != nil {
		t.Fatal("a follower of a superseded log was given the new masker")
	}
	if _, err := hub.addMask("nope", []MaskValue{{Name: "api", Value: pushedSecret}}); !errors.Is(err, ErrNotFound) {
		t.Fatalf("unknown id: %v", err)
	}
	hub.forget("a")
	hub.mu.Lock()
	n := len(live.followers)
	hub.mu.Unlock()
	if n != 0 {
		t.Fatalf("forget left %d registrations", n)
	}
}

// An instance that is removed but whose ring is kept for a pending drain is
// not live: the push is ErrNotFound. The state is reached by a real stop whose
// stderr stream stays open, so the follower drains for logTailGrace.
func TestMaskPushNotLiveWhileDraining(t *testing.T) {
	oldGrace := logTailGrace
	logTailGrace = 5 * time.Second
	t.Cleanup(func() { logTailGrace = oldGrace })
	key := ikey(1)
	h, st := instanceWithStderr(t, key, nil)
	id := InstanceID("ag", key)
	if n, err := h.r.AddInstanceMask(context.Background(), "ag", key, []MaskValue{{Name: "api", Value: pushedSecret}}); err != nil || n != 1 {
		t.Fatalf("live push: %d, %v", n, err)
	}
	st.write(t, muxFrame(2, "x "+pushedSecret+"\n"))
	h.waitFor("masked output", func() bool { return h.retained(id, "${secret:vault:api}") })
	if h.retained(id, pushedSecret) {
		t.Fatal("secret in ring")
	}
	stopped := make(chan error, 1)
	go func() { stopped <- h.r.StopInstance(context.Background(), "ag", key) }()
	h.waitFor("pending drain", func() bool {
		h.r.logs.mu.Lock()
		defer h.r.logs.mu.Unlock()
		return h.r.logs.draining[id] != nil
	})
	if _, err := h.r.AddInstanceMask(context.Background(), "ag", key, []MaskValue{{Name: "api", Value: "another-secret-1"}}); !errors.Is(err, ErrNotFound) {
		t.Fatalf("draining: %v, want ErrNotFound", err)
	}
	_ = st.pw.Close() // the follower ends, the drain completes
	if err := <-stopped; err != nil {
		t.Fatal(err)
	}
	if _, err := h.r.AddInstanceMask(context.Background(), "ag", ikey(9), nil); !errors.Is(err, ErrNotFound) {
		t.Fatalf("unknown key: %v", err)
	}
}

func TestRouterMask(t *testing.T) {
	key := ikey(1)
	h, st := instanceWithStderr(t, key, nil)
	host := stdioRouter(t, h)
	do := func(method, path string, body []byte) (*http.Response, string) {
		t.Helper()
		req, _ := http.NewRequest(method, "http://"+host+path, bytes.NewReader(body))
		req.Header.Set("Authorization", "Bearer "+testToken)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = resp.Body.Close() }()
		b, _ := io.ReadAll(resp.Body)
		return resp, string(b)
	}
	path := "/c/ag/u/" + key + "/mask"
	// instanceWithStderr's definition has one start-time secret (TOKEN).
	const startPairs = 1
	pairCount := func() int {
		h.r.logs.mu.Lock()
		defer h.r.logs.mu.Unlock()
		return len(h.r.logs.logs[InstanceID("ag", key)].masker.pairs)
	}
	if got := pairCount(); got != startPairs {
		t.Fatalf("start pairs = %d, want %d", got, startPairs)
	}
	push := func(vals []MaskValue) []byte {
		b, _ := json.Marshal(struct {
			Values []MaskValue `json:"values"`
		}{vals})
		return b
	}
	resp, body := do(http.MethodPost, path, []byte(`{"values":[{"name":"api","value":"`+pushedSecret+`"}]}`))
	if resp.StatusCode != 200 || strings.TrimSpace(body) != `{"masked":1}` || resp.Header.Get(HeaderBootID) != BootID() {
		t.Fatalf("push: %d %s", resp.StatusCode, body)
	}
	if ct := resp.Header.Get("Content-Type"); ct != "application/json" {
		t.Fatalf("push: Content-Type %q", ct)
	}
	st.write(t, muxFrame(2, "leak "+pushedSecret+"\n"))
	id := InstanceID("ag", key)
	h.waitFor("masked", func() bool { return h.retained(id, "${secret:vault:api}") })
	if h.retained(id, pushedSecret) {
		t.Fatal("secret in ring")
	}

	many := make([]MaskValue, 33)
	for i := range many {
		many[i] = MaskValue{Name: "n", Value: fmt.Sprintf("value-number-%03d", i)}
	}
	big := push([]MaskValue{{Name: "n", Value: strings.Repeat("v", 64<<10)}})
	for _, c := range []struct {
		name string
		body []byte
		code string
	}{
		{"bad json", []byte(`{"values":`), "invalid_mask_request"},
		{"33 values", push(many), "invalid_mask_request"},
		{"over 64 KiB", big, "invalid_mask_request"},
		{"empty name", push([]MaskValue{{Name: "", Value: pushedSecret}}), "invalid_mask_request"},
		{"name with }", push([]MaskValue{{Name: "a}b", Value: pushedSecret}}), "invalid_mask_request"},
		{"uppercase name", push([]MaskValue{{Name: "Api", Value: pushedSecret}}), "invalid_mask_request"},
	} {
		resp, body := do(http.MethodPost, path, c.body)
		if resp.StatusCode != 400 || !strings.Contains(body, c.code) || resp.Header.Get(RouterErrorHeader) == "" {
			t.Errorf("%s: %d %s", c.name, resp.StatusCode, body)
		}
	}
	// Fill the masker to exactly maxMaskPairs (start secret + the push above
	// + fillers), then one more distinct value is over the cap.
	fill := maxMaskPairs - pairCount()
	for i := 0; i < fill; {
		var vs []MaskValue
		for ; len(vs) < 32 && i < fill; i++ {
			vs = append(vs, MaskValue{Name: "n", Value: fmt.Sprintf("filler-value-%04d", i)})
		}
		if resp, body := do(http.MethodPost, path, push(vs)); resp.StatusCode != 200 {
			t.Fatalf("filling: %d %s", resp.StatusCode, body)
		}
	}
	if got := pairCount(); got != maxMaskPairs {
		t.Fatalf("pairs = %d, want %d", got, maxMaskPairs)
	}
	resp, body = do(http.MethodPost, path, push([]MaskValue{{Name: "n", Value: "one-too-many-value"}}))
	if resp.StatusCode != 400 || !strings.Contains(body, "mask_limit") {
		t.Fatalf("over the cap: %d %s", resp.StatusCode, body)
	}
	resp, body = do(http.MethodPost, "/c/ag/u/"+ikey(9)+"/mask", push(many[:1]))
	if resp.StatusCode != 404 || !strings.Contains(body, "instance_not_found") {
		t.Fatalf("unknown key: %d %s", resp.StatusCode, body)
	}
	resp, _ = do(http.MethodGet, path, nil)
	if resp.StatusCode != 405 || resp.Header.Get("Allow") != http.MethodPost {
		t.Fatalf("GET: %d Allow=%q", resp.StatusCode, resp.Header.Get("Allow"))
	}
}

// An MCP per-user container has no such route: the request reaches the MCP
// server unchanged.
func TestRouterMaskIsAgentOnly(t *testing.T) {
	var gotPath, gotBody string
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		gotPath, gotBody = r.URL.Path, string(b)
		_, _ = io.WriteString(w, "from upstream")
	}))
	defer up.Close()
	fe := &fakeEnsurer{addr: hostOf(up), wtype: "mcp", maskErr: ErrNotFound}
	srv := routerServer(t, fe)
	req, _ := http.NewRequest(http.MethodPost, srv.URL+"/c/m/u/"+ikey(1)+"/mask", strings.NewReader(`{"values":[]}`))
	req.Header.Set("Authorization", "Bearer "+testToken)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	b, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != 200 || string(b) != "from upstream" || gotPath != "/mask" || gotBody != `{"values":[]}` {
		t.Fatalf("%d %q path %q body %q", resp.StatusCode, b, gotPath, gotBody)
	}
}

// A follower that ended is no longer registered.
func TestMaskPushFollowerEndUnregisters(t *testing.T) {
	hub := newLogHub(time.Now)
	hub.configure("a", nil, "")
	sm := hub.newStreamMask("a")
	l := hub.current("a")
	hub.endStreamMask(sm)
	hub.mu.Lock()
	n := len(l.followers)
	hub.mu.Unlock()
	if n != 0 {
		t.Fatalf("%d followers registered after the follower ended", n)
	}
}

// M1: a push merges per follower. A follower that started before a rotation
// still masks the value the log no longer holds.
func TestMaskPushKeepsRotatedOutValueInOlderFollower(t *testing.T) {
	const rotated = "rotated-out-secret"
	hub := newLogHub(time.Now)
	hub.configure("a", map[string]string{"OLD": rotated}, "")
	older := hub.newStreamMask("a")
	hub.configure("a", map[string]string{"NEW": "brand-new-secret"}, "") // rotation: the log drops OLD
	if _, err := hub.addMask("a", []MaskValue{{Name: "api", Value: pushedSecret}}); err != nil {
		t.Fatal(err)
	}
	hub.write("a", streamStderr, []byte(rotated+" "+pushedSecret+"\n"), older)
	got := ringText(hub, "a")
	if strings.Contains(got, rotated) || strings.Contains(got, pushedSecret) {
		t.Fatalf("older follower leaks: %q", got)
	}
	if !strings.Contains(got, "${secret:OLD}") || !strings.Contains(got, "${secret:vault:api}") {
		t.Fatalf("placeholders: %q", got)
	}
}

// I1: a follower cancelled while it waits for the previous follower's tail
// unregisters from its log.
func TestMaskPushFollowerCancelledWhileWaitingUnregisters(t *testing.T) {
	oldGrace := logTailGrace
	logTailGrace = 50 * time.Millisecond
	t.Cleanup(func() { logTailGrace = oldGrace })
	h := newHarness(t, newFakeDocker(), nil)
	h.r.logs.configure("x", nil, "")
	c := &ctr{id: "x", dockerID: "d1", prevTail: make(chan struct{})} // never closes
	h.r.followLogs(c, nil)
	h.r.logs.mu.Lock()
	l := h.r.logs.logs["x"]
	n := len(l.followers)
	h.r.logs.mu.Unlock()
	if n != 1 {
		t.Fatalf("registered followers = %d, want 1", n)
	}
	h.r.stopFollow(c, nil)
	h.waitFor("follower unregistered", func() bool {
		h.r.logs.mu.Lock()
		defer h.r.logs.mu.Unlock()
		return len(l.followers) == 0
	})
}
