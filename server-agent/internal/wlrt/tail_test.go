// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package wlrt

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
	"unicode/utf8"
)

func TestStderrTailFiltersAndCaps(t *testing.T) {
	hub := newLogHub(time.Now)
	hub.configure("a", nil, "")
	sm := hub.newStreamMask("a")
	// 3 KiB of stdout, stderr totalling 6 KiB with multi-byte runes, events.
	hub.write("a", streamStdout, []byte(strings.Repeat("o", 3<<10)), sm)
	hub.event("a", eventStarted, nil)
	for range 6 {
		hub.write("a", streamStderr, []byte(strings.Repeat("é", 512)), sm) // 1 KiB each
	}
	// An odd last chunk shifts the 4 KiB cut into the middle of a rune.
	hub.write("a", streamStderr, []byte("x"), sm)
	hub.event("a", eventExited, nil)
	tl, ok, err := hub.lastStderr(context.Background(), "a")
	text, truncated := tl.Text, tl.Truncated
	if err != nil || !ok {
		t.Fatalf("lastStderr: ok=%v err=%v", ok, err)
	}
	if !truncated {
		t.Fatal("more than 4 KiB of stderr must report truncated")
	}
	// 6 KiB + 1 byte of stderr: the raw cut offset 2049 is the second byte of
	// a rune, so the tail starts one byte later, at 4095 bytes.
	if len(text) != stderrTailBytes-1 {
		t.Fatalf("tail is %d bytes, want %d (cut moved to a rune start)", len(text), stderrTailBytes-1)
	}
	if !utf8.ValidString(text) || !utf8.RuneStart(text[0]) || strings.ContainsAny(text, "o") || strings.Trim(text, "éx") != "" {
		t.Fatalf("tail is not clean stderr on a rune boundary: %q...", text[:20])
	}
	// Short stderr: all of it, not truncated.
	hub.configure("b", nil, "")
	hub.write("b", streamStderr, []byte("fatal: boom\n"), hub.newStreamMask("b"))
	if tl, _, _ := hub.lastStderr(context.Background(), "b"); tl.Text != "fatal: boom\n" || tl.Truncated || !tl.Live {
		t.Fatalf("short tail = %+v", tl)
	}
}

// tailText is the text of an InstanceLastStderr answer.
func tailText(t StderrTail, err error) (string, error) { return t.Text, err }

// instanceWithStderr starts agent instance key of definition "ag" whose stderr
// attach is the returned stream.
func instanceWithStderr(t *testing.T, key string, mut func(*ContainerSpec)) (*harness, *fakeStderr) {
	t.Helper()
	fd := newFakeDocker()
	streams := fd.queueStderr(1)
	h := newHarness(t, fd, nil)
	s := agentSpec("ag", 0)
	if mut != nil {
		mut(&s)
	}
	h.r.Apply(docOf(s))
	h.mustInstance("ag", key, map[string]string{"OP_SESSION_ID": "s1"}).release()
	return h, streams[0]
}

// Review Focus 1: output written right before the process exits is in the
// tail. The follower drains after the stop, and the tail is taken only once it
// has, so this does not depend on timing.
func TestTailIncludesOutputWrittenJustBeforeExit(t *testing.T) {
	key := ikey(1)
	h, st := instanceWithStderr(t, key, nil)
	st.write(t, muxFrame(2, "fatal: boom\n"))
	_ = st.pw.Close()
	if err := h.r.StopInstance(context.Background(), "ag", key); err != nil {
		t.Fatal(err)
	}
	tl, err := h.r.InstanceLastStderr(context.Background(), "ag", key)
	if err != nil || !strings.Contains(tl.Text, "fatal: boom") {
		t.Fatalf("tail = %q, err = %v", tl.Text, err)
	}
	if tl.Live {
		t.Fatal("a removed instance's retained tail must not read as live")
	}
}

// Same, with the stream still open when the stop comes: the grace period
// lets the follower take what the daemon had queued.
func TestTailIncludesOutputWrittenWhileStopping(t *testing.T) {
	key := ikey(1)
	h, st := instanceWithStderr(t, key, nil)
	st.write(t, muxFrame(2, "fatal: late\n"))
	if err := h.r.StopInstance(context.Background(), "ag", key); err != nil {
		t.Fatal(err)
	}
	text, err := tailText(h.r.InstanceLastStderr(context.Background(), "ag", key))
	if err != nil || !strings.Contains(text, "fatal: late") {
		t.Fatalf("tail = %q, err = %v", text, err)
	}
	if h.has(InstanceID("ag", key)) {
		t.Fatal("instance still in the table")
	}
}

func TestRetainedTailExpiresAfter60s(t *testing.T) {
	key := ikey(1)
	h, st := instanceWithStderr(t, key, nil)
	st.write(t, muxFrame(2, "gone soon\n"))
	_ = st.pw.Close()
	if err := h.r.StopInstance(context.Background(), "ag", key); err != nil {
		t.Fatal(err)
	}
	h.adv(59 * time.Second)
	if text, err := tailText(h.r.InstanceLastStderr(context.Background(), "ag", key)); err != nil || !strings.Contains(text, "gone soon") {
		t.Fatalf("at 59 s: %q, %v", text, err)
	}
	h.adv(2 * time.Second)
	if _, err := h.r.InstanceLastStderr(context.Background(), "ag", key); !errors.Is(err, ErrNotFound) {
		t.Fatalf("at 61 s: err = %v, want ErrNotFound", err)
	}
}

func TestRetainedTailsCappedAt256(t *testing.T) {
	hub := newLogHub(time.Now)
	for i := range maxRetainedTails + 1 {
		id := InstanceID("ag", ikey(i))
		hub.configure(id, nil, "")
		hub.write(id, streamStderr, []byte("x"), hub.newStreamMask(id))
		hub.mu.Lock()
		hub.retainLocked(id, time.Now())
		hub.mu.Unlock()
	}
	get := func(i int) bool {
		_, ok, _ := hub.lastStderr(context.Background(), InstanceID("ag", ikey(i)))
		return ok
	}
	if get(0) {
		t.Fatal("the oldest tail survived the 257th")
	}
	if !get(1) || !get(maxRetainedTails) {
		t.Fatal("a newer tail was evicted")
	}
	if len(hub.tails) != maxRetainedTails || len(hub.tailOrder) != maxRetainedTails {
		t.Fatalf("tails=%d order=%d", len(hub.tails), len(hub.tailOrder))
	}
}

func TestTailIsMasked(t *testing.T) {
	key := ikey(1)
	h, st := instanceWithStderr(t, key, nil)
	st.write(t, muxFrame(2, "boom with s3cr3t-value inside\n"))
	_ = st.pw.Close()
	if err := h.r.StopInstance(context.Background(), "ag", key); err != nil {
		t.Fatal(err)
	}
	text, err := tailText(h.r.InstanceLastStderr(context.Background(), "ag", key))
	if err != nil || strings.Contains(text, "s3cr3t-value") || !strings.Contains(text, "${secret:TOKEN}") {
		t.Fatalf("tail = %q, err = %v", text, err)
	}
}

func TestLiveInstanceTailAndUnknownKey(t *testing.T) {
	key := ikey(1)
	h, st := instanceWithStderr(t, key, nil)
	st.write(t, muxFrame(2, "warming up\n"))
	h.waitFor("stderr recorded", func() bool { return h.retained(InstanceID("ag", key), "warming up") })
	if tl, err := h.r.InstanceLastStderr(context.Background(), "ag", key); err != nil || tl.Text != "warming up\n" || !tl.Live {
		t.Fatalf("live tail = %+v, %v", tl, err)
	}
	if _, err := h.r.InstanceLastStderr(context.Background(), "ag", ikey(9)); !errors.Is(err, ErrNotFound) {
		t.Fatalf("unknown key: %v", err)
	}
}

func TestRouterLastStderr(t *testing.T) {
	key := ikey(1)
	h, st := instanceWithStderr(t, key, nil)
	host := stdioRouter(t, h)
	get := func(method, path string) (*http.Response, string) {
		t.Helper()
		req, _ := http.NewRequest(method, "http://"+host+path, nil)
		req.Header.Set("Authorization", "Bearer "+testToken)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = resp.Body.Close() }()
		b, _ := io.ReadAll(resp.Body)
		return resp, string(b)
	}
	st.write(t, muxFrame(2, "fatal: boom\n"))
	h.waitFor("recorded", func() bool { return h.retained(InstanceID("ag", key), "fatal: boom") })
	check := func(when string, live bool) {
		t.Helper()
		resp, body := get(http.MethodGet, "/c/ag/u/"+key+"/last-stderr")
		var out struct {
			Text      string `json:"text"`
			Truncated bool   `json:"truncated"`
			Live      *bool  `json:"live"`
		}
		if resp.StatusCode != 200 || json.Unmarshal([]byte(body), &out) != nil || !strings.Contains(out.Text, "fatal: boom") || out.Truncated ||
			out.Live == nil || *out.Live != live {
			t.Fatalf("%s: %d %s", when, resp.StatusCode, body)
		}
		if resp.Header.Get(HeaderBootID) == "" {
			t.Fatalf("%s: no boot id header", when)
		}
		if ct := resp.Header.Get("Content-Type"); ct != "application/json" {
			t.Fatalf("%s: Content-Type %q", when, ct)
		}
	}
	check("live", true)
	resp, _ := get(http.MethodDelete, "/c/ag/u/"+key)
	if resp.StatusCode != http.StatusNoContent {
		t.Fatalf("delete: %d", resp.StatusCode)
	}
	check("after removal", false)
	resp, body := get(http.MethodGet, "/c/ag/u/"+ikey(9)+"/last-stderr")
	if resp.StatusCode != 404 || !strings.Contains(body, "instance_not_found") || resp.Header.Get(HeaderBootID) != BootID() {
		t.Fatalf("unknown key: %d %s boot id %q", resp.StatusCode, body, resp.Header.Get(HeaderBootID))
	}
	resp, _ = get(http.MethodPost, "/c/ag/u/"+key+"/last-stderr")
	if resp.StatusCode != 405 || resp.Header.Get("Allow") != http.MethodGet || resp.Header.Get(HeaderBootID) != BootID() {
		t.Fatalf("POST: %d Allow=%q boot id %q", resp.StatusCode, resp.Header.Get("Allow"), resp.Header.Get(HeaderBootID))
	}
}

// An MCP per-user container has no such route: the request is proxied to the
// MCP server as before.
func TestRouterLastStderrIsAgentOnly(t *testing.T) {
	var gotPath string
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.Path
		_, _ = io.WriteString(w, "from upstream")
	}))
	defer up.Close()
	fe := &fakeEnsurer{addr: hostOf(up), wtype: "mcp", lastErr: ErrNotFound}
	srv := routerServer(t, fe)
	req, _ := http.NewRequest(http.MethodGet, srv.URL+"/c/m/u/"+ikey(1)+"/last-stderr", nil)
	req.Header.Set("Authorization", "Bearer "+testToken)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	b, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != 200 || string(b) != "from upstream" || gotPath != "/last-stderr" {
		t.Fatalf("%d %q path %q", resp.StatusCode, b, gotPath)
	}
}

// A session redials the same instance key, so an instance can be re-created
// while its predecessor's drain is pending. The new one starts on a log of its
// own, the old one's tail is retained as it was, and a reader that waits on
// the old drain is released at once.
func TestRecreatedKeyDuringDrainStartsFresh(t *testing.T) {
	oldGrace, oldWait := logTailGrace, lastDrainWait
	logTailGrace, lastDrainWait = 400*time.Millisecond, 3*time.Second
	t.Cleanup(func() { logTailGrace, lastDrainWait = oldGrace, oldWait })

	key := ikey(1)
	id := InstanceID("ag", key)
	fd := newFakeDocker()
	streams := fd.queueStderr(2)
	h := newHarness(t, fd, nil)
	h.r.Apply(docOf(agentSpec("ag", 0)))
	env := map[string]string{"OP_SESSION_ID": "s1"}
	h.mustInstance("ag", key, env).release()
	streams[0].write(t, muxFrame(2, "old: crashed\n"))
	if err := h.r.StopInstance(context.Background(), "ag", key); err != nil {
		t.Fatal(err)
	}
	// The old follower is still draining (its stream is open). A reader waits.
	type res struct {
		text string
		err  error
	}
	got := make(chan res, 1)
	go func() {
		text, err := tailText(h.r.InstanceLastStderr(context.Background(), "ag", key))
		got <- res{text, err}
	}()
	h.mustInstance("ag", key, env).release()
	select {
	case r := <-got:
		if r.err != nil {
			t.Fatalf("reader: %v", r.err)
		}
	case <-time.After(time.Second):
		t.Fatal("the reader of the superseded drain was not released")
	}
	// Late output of the old process goes nowhere near the new instance.
	streams[0].write(t, muxFrame(2, "old: late\n"))
	streams[1].write(t, muxFrame(2, "new: hello\n"))
	h.waitFor("new line", func() bool { return h.retained(id, "new: hello") })
	if text, err := tailText(h.r.InstanceLastStderr(context.Background(), "ag", key)); err != nil || text != "new: hello\n" {
		t.Fatalf("new instance tail = %q, %v", text, err)
	}
	h.r.logs.mu.Lock()
	for _, e := range h.r.logs.logs[id].ring.items() {
		if e.Event == eventExited || e.Event == eventStopped || strings.Contains(e.Text, "old:") {
			t.Errorf("new instance's ring holds the old one's entry %+v", e)
		}
	}
	old := h.r.logs.tails[id]
	pending := h.r.logs.draining[id]
	h.r.logs.mu.Unlock()
	if pending != nil {
		t.Fatal("superseded drain still registered")
	}
	if !strings.Contains(old.text, "old: crashed") || strings.Contains(old.text, "new:") {
		t.Fatalf("old generation's retained tail = %q", old.text)
	}
	// The superseded drain's closure runs once the old follower is done; it
	// must not retain or delete what now belongs to the new instance.
	time.Sleep(logTailGrace + 100*time.Millisecond)
	if text, err := tailText(h.r.InstanceLastStderr(context.Background(), "ag", key)); err != nil || text != "new: hello\n" {
		t.Fatalf("after the old drain ended: tail = %q, %v", text, err)
	}
	h.r.logs.mu.Lock()
	live := h.r.logs.logs[id] != nil
	h.r.logs.mu.Unlock()
	if !live {
		t.Fatal("the old drain's closure retired the new instance's live log")
	}
	// Once the new one is removed, its own tail replaces the old one.
	_ = streams[1].pw.Close()
	if err := h.r.StopInstance(context.Background(), "ag", key); err != nil {
		t.Fatal(err)
	}
	text, err := tailText(h.r.InstanceLastStderr(context.Background(), "ag", key))
	if err != nil || text != "new: hello\n" {
		t.Fatalf("tail after the second removal = %q, %v", text, err)
	}
}

// Two removals of one id in a row: only the newest drain retains anything.
func TestSupersededDrainClosureDoesNothing(t *testing.T) {
	hub := newLogHub(time.Now)
	hub.configure("a", nil, "")
	hub.write("a", streamStderr, []byte("first\n"), hub.newStreamMask("a"))
	hub.mu.Lock()
	d1 := &drain{done: make(chan struct{}), removedAt: time.Now()}
	hub.draining["a"] = d1
	hub.mu.Unlock()
	hub.configure("a", nil, "") // re-created: supersedes d1
	select {
	case <-d1.done:
	default:
		t.Fatal("superseded drain not finished")
	}
	hub.mu.Lock()
	defer hub.mu.Unlock()
	if hub.draining["a"] != nil || !strings.Contains(hub.tails["a"].text, "first") || hub.logs["a"] == nil || hub.logs["a"].ring.len() != 0 {
		t.Fatalf("draining=%v tails=%v log=%v", hub.draining["a"], hub.tails["a"], hub.logs["a"])
	}
}

// A read does not wait for a drain longer than lastDrainWait: the gateway's
// probe would time out and a crash would read as no answer.
func TestLastStderrWaitIsCapped(t *testing.T) {
	old := lastDrainWait
	lastDrainWait = 20 * time.Millisecond
	t.Cleanup(func() { lastDrainWait = old })
	hub := newLogHub(time.Now)
	hub.configure("a", nil, "")
	hub.write("a", streamStderr, []byte("so far\n"), hub.newStreamMask("a"))
	hub.mu.Lock()
	hub.draining["a"] = &drain{done: make(chan struct{})} // a drain that never ends
	hub.mu.Unlock()
	start := time.Now()
	tl, ok, err := hub.lastStderr(context.Background(), "a")
	if err != nil || !ok || tl.Text != "so far\n" || tl.Live {
		t.Fatalf("text=%q ok=%v err=%v", tl.Text, ok, err)
	}
	if d := time.Since(start); d < 15*time.Millisecond || d > time.Second {
		t.Fatalf("waited %v, want about the cap", d)
	}
}
