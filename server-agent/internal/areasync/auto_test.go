// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package areasync

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"op-ai-server-agent/internal/areaclient"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// dialer is a fake RTT dialer: one RTT for every connect, or a failure.
type dialer struct {
	rtt  atomic.Int64 // nanoseconds; negative: the connect fails
	seen atomic.Value // the last address dialled
}

func (d *dialer) dial(_ context.Context, addr string) (time.Duration, error) {
	d.seen.Store(addr)
	if r := d.rtt.Load(); r >= 0 {
		return time.Duration(r), nil
	}
	return 0, errors.New("refused")
}

func newDialer(rtt time.Duration) *dialer {
	d := &dialer{}
	d.rtt.Store(int64(rtt))
	return d
}

// runCopy runs c until the test ends.
func runCopy(t *testing.T, c *Copy) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		c.Run(ctx)
	}()
	t.Cleanup(func() { cancel(); <-done })
}

func TestAutoPicksLiveUnder10ms(t *testing.T) {
	st := newStore(t)
	d := newDialer(3 * time.Millisecond)
	c, _ := openCopy(t, st, func(s *Spec) { s.Mode = ModeAuto; s.Dial = d.dial })
	runCopy(t, c)
	waitFor(t, 5*time.Second, "live", func() bool { return c.State().Mode == ModeLive })
	if got := c.State(); got.RTTMillis != 3 || got.Path != PathDirect {
		t.Fatalf("state %+v", got)
	}
	if addr, _ := d.seen.Load().(string); addr == "" || addr != mustHostPort(t, st.srv.URL) {
		t.Fatalf("dialled %q", addr)
	}
}

func mustHostPort(t *testing.T, base string) string {
	t.Helper()
	u, err := url.Parse(base)
	if err != nil {
		t.Fatal(err)
	}
	return u.Host
}

func TestAutoMeasuresTheMedianOfThree(t *testing.T) {
	st := newStore(t)
	rtts := []time.Duration{50 * time.Millisecond, 4 * time.Millisecond, 6 * time.Millisecond}
	var n atomic.Int64
	c, _ := openCopy(t, st, func(s *Spec) {
		s.Mode = ModeAuto
		s.Dial = func(context.Context, string) (time.Duration, error) { return rtts[n.Add(1)%3], nil }
	})
	runCopy(t, c)
	waitFor(t, 5*time.Second, "live", func() bool { return c.State().Mode == ModeLive })
	if got := c.State().RTTMillis; got != 6 {
		t.Fatalf("median RTT %d ms, want 6", got)
	}
}

// newRelayFront serves the gateway relay's URL shape in front of st and
// returns the relay target for it: <root>/<area>/<rest> becomes
// /v1/areas/<area>/<rest> on the store.
func newRelayFront(t *testing.T, st *fakeStore, secret string) areaclient.Target {
	t.Helper()
	const root = "/api/agent/v1/area-relay"
	u, _ := url.Parse(st.srv.URL)
	proxy := &httputil.ReverseProxy{Rewrite: func(pr *httputil.ProxyRequest) {
		pr.SetURL(u)
		pr.Out.URL.Path = "/v1/areas/" + strings.TrimPrefix(pr.In.URL.Path, root+"/")
		pr.Out.URL.RawPath = ""
	}}
	front := httptest.NewServer(proxy)
	t.Cleanup(front.Close)
	return areaclient.Target{BaseURL: front.URL + root, Secret: secret}
}

func TestAutoFallsBackToRelayInterval(t *testing.T) {
	st := newStore(t)
	dead := httptest.NewServer(http.NotFoundHandler())
	deadURL := dead.URL
	dead.Close() // the direct target refuses
	d := newDialer(-1)
	c, dir := openCopy(t, st, func(s *Spec) {
		s.Mode, s.Dial, s.IntervalSeconds = ModeAuto, d.dial, 1
		s.Targets = []areaclient.Target{{BaseURL: deadURL, Secret: testRW}}
		s.Relay = []areaclient.Target{newRelayFront(t, st, testRW)}
	})
	writeLocal(t, dir, "/note.txt", "via relay")
	runCopy(t, c)
	waitFor(t, 10*time.Second, "the push through the relay", func() bool {
		got, ok := st.read(t, "/note.txt")
		return ok && got == "via relay"
	})
	if got := c.State(); got.Mode != ModeInterval || got.Path != PathRelay || got.Paused {
		t.Fatalf("state %+v", got)
	}
}

func TestAutoRemeasuresAndSwitchesWithoutLosingWork(t *testing.T) {
	old := remeasureEvery
	remeasureEvery = 50 * time.Millisecond
	t.Cleanup(func() { remeasureEvery = old })
	st := newStore(t)
	d := newDialer(2 * time.Millisecond)
	c, dir := openCopy(t, st, func(s *Spec) { s.Mode, s.Dial, s.IntervalSeconds = ModeAuto, d.dial, 1 })
	runCopy(t, c)
	waitFor(t, 5*time.Second, "live", func() bool { return c.State().Mode == ModeLive })
	d.rtt.Store(int64(40 * time.Millisecond))
	waitFor(t, 5*time.Second, "interval", func() bool { return c.State().Mode == ModeInterval })
	writeLocal(t, dir, "/pending.txt", "kept")
	d.rtt.Store(int64(time.Millisecond))
	waitFor(t, 5*time.Second, "live again", func() bool { return c.State().Mode == ModeLive })
	waitFor(t, 10*time.Second, "the push", func() bool {
		got, ok := st.read(t, "/pending.txt")
		return ok && got == "kept"
	})
}

func TestStartEndPullsOnRunAndPushesOnClose(t *testing.T) {
	st := newStore(t)
	st.put(t, "/from-area.txt", []byte("remote"))
	c, dir := openCopy(t, st, func(s *Spec) { s.Mode = ModeStartEnd })
	runCopy(t, c)
	waitFor(t, 5*time.Second, "the start pull", func() bool {
		got, ok := readLocal(t, dir, "/from-area.txt")
		return ok && got == "remote"
	})
	writeLocal(t, dir, "/mine.txt", "local")
	time.Sleep(100 * time.Millisecond)
	if _, ok := st.read(t, "/mine.txt"); ok {
		t.Fatal("start_end pushed before Close")
	}
	if err := c.Close(context.Background()); err != nil {
		t.Fatal(err)
	}
	if got, ok := st.read(t, "/mine.txt"); !ok || got != "local" {
		t.Fatalf("after Close: %q %v", got, ok)
	}
}

// flaky fronts a store and, while down, cuts every connection.
type flaky struct {
	srv  *httptest.Server
	down atomic.Bool
}

func newFlaky(t *testing.T, st *fakeStore) *flaky {
	t.Helper()
	u, _ := url.Parse(st.srv.URL)
	proxy := httputil.NewSingleHostReverseProxy(u)
	f := &flaky{}
	f.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if f.down.Load() {
			if conn, _, err := w.(http.Hijacker).Hijack(); err == nil {
				_ = conn.Close()
			}
			return
		}
		proxy.ServeHTTP(w, r)
	}))
	t.Cleanup(f.srv.Close)
	return f
}

func TestPausedWhileNoTargetCatchesUp(t *testing.T) {
	st := newStore(t)
	f := newFlaky(t, st)
	c, dir := openCopy(t, st, func(s *Spec) {
		s.IntervalSeconds = 1
		s.Targets = []areaclient.Target{{BaseURL: f.srv.URL, Secret: testRW}}
	})
	mustPull(t, c)
	f.down.Store(true)
	writeLocal(t, dir, "/offline.txt", "made while away")
	runCopy(t, c)
	waitFor(t, 10*time.Second, "pause", func() bool { return c.State().Paused })
	if got, ok := readLocal(t, dir, "/offline.txt"); !ok || got != "made while away" {
		t.Fatal("local work was lost while paused")
	}
	writeLocal(t, dir, "/second.txt", "still working")
	waitFor(t, 10*time.Second, "both files pending", func() bool { return c.State().PendingLocal == 2 })
	st.put(t, "/remote-meanwhile.txt", []byte("remote"))
	f.down.Store(false)
	waitFor(t, 10*time.Second, "catch-up", func() bool {
		a, ok1 := st.read(t, "/offline.txt")
		b, ok2 := st.read(t, "/second.txt")
		r, ok3 := readLocal(t, dir, "/remote-meanwhile.txt")
		return ok1 && ok2 && ok3 && a == "made while away" && b == "still working" && r == "remote"
	})
	waitFor(t, 5*time.Second, "unpause", func() bool { return !c.State().Paused })
}

// shortBackoff shortens the journal subscription's reconnect backoff, so a
// test that cuts and restores the connection does not race the doubling
// (1 s up to 30 s) against its own wait. Call it before the copy is opened:
// cleanups run in reverse, so the copy's Run has ended when the values are
// restored.
func shortBackoff(t *testing.T) {
	t.Helper()
	lo, hi := minBackoff, maxBackoff
	minBackoff, maxBackoff = 10*time.Millisecond, 100*time.Millisecond
	t.Cleanup(func() { minBackoff, maxBackoff = lo, hi })
}

func TestLiveCatchesUpAfterPause(t *testing.T) {
	shortBackoff(t)
	st := newStore(t)
	f := newFlaky(t, st)
	c, dir := openCopy(t, st, func(s *Spec) {
		s.Mode = ModeLive
		s.Targets = []areaclient.Target{{BaseURL: f.srv.URL, Secret: testRW}}
	})
	mustPull(t, c)
	f.down.Store(true)
	writeLocal(t, dir, "/offline.txt", "away")
	runCopy(t, c)
	waitFor(t, 10*time.Second, "pause", func() bool { return c.State().Paused })
	f.down.Store(false)
	waitFor(t, 15*time.Second, "live catch-up push", func() bool {
		got, ok := st.read(t, "/offline.txt")
		return ok && got == "away"
	})
}

// TestCloseKeepsTheCopyWhenTheFinalPushFails: a final push that cannot reach
// the area leaves the copy open, so a later Close pushes the work; Abort
// gives up without a push.
func TestCloseKeepsTheCopyWhenTheFinalPushFails(t *testing.T) {
	st := newStore(t)
	f := newFlaky(t, st)
	c, dir := openCopy(t, st, func(s *Spec) {
		s.Mode = ModeStartEnd
		s.Targets = []areaclient.Target{{BaseURL: f.srv.URL, Secret: testRW}}
	})
	mustPull(t, c)
	writeLocal(t, dir, "/late.txt", "written before the stop")
	f.down.Store(true)
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	if err := c.Close(ctx); err == nil {
		t.Fatal("Close succeeded although nothing was reachable")
	}
	f.down.Store(false)
	if err := c.Close(context.Background()); err != nil {
		t.Fatalf("second Close: %v", err)
	}
	if got, ok := st.read(t, "/late.txt"); !ok || got != "written before the stop" {
		t.Fatalf("after the retried Close: %q %v", got, ok)
	}

	other, dir2 := openCopy(t, st, func(s *Spec) {
		s.Mode = ModeStartEnd
		s.Targets = []areaclient.Target{{BaseURL: f.srv.URL, Secret: testRW}}
	})
	mustPull(t, other)
	writeLocal(t, dir2, "/never.txt", "given up")
	if err := other.Abort(); err != nil {
		t.Fatal(err)
	}
	if err := other.Close(context.Background()); err != nil {
		t.Fatalf("Close after Abort: %v", err)
	}
	if _, ok := st.read(t, "/never.txt"); ok {
		t.Fatal("Abort pushed")
	}
}

// TestCatchUpKicksAreThrottled: clean reconnects once a second with the same
// unpushable change waiting kick a push only when the change count moves or
// maxBackoff has passed since the last kick; a pause always kicks.
func TestCatchUpKicksAreThrottled(t *testing.T) {
	var k catchUpKicks
	now := testNow
	kicks := 0
	for range 90 { // 90 reconnects, one per second
		if k.due(now, false, 1) {
			kicks++
		}
		now = now.Add(time.Second)
	}
	if want := 3; kicks != want { // at 0 s, 30 s and 60 s
		t.Fatalf("%d kicks in 90 clean reconnects, want %d", kicks, want)
	}
	if !k.due(now, false, 2) {
		t.Error("a changed count of waiting changes did not kick")
	}
	if !k.due(now, true, 2) {
		t.Error("a pause did not kick")
	}
	if k.due(now.Add(time.Hour), false, 0) {
		t.Error("kicked with nothing waiting")
	}
	// A queue that emptied and fills again with the same count is a new
	// change: it kicks at once, not a maxBackoff after the last kick.
	var fresh catchUpKicks
	if !fresh.due(testNow, false, 1) {
		t.Fatal("the first waiting change did not kick")
	}
	fresh.due(testNow.Add(time.Second), false, 0)
	if !fresh.due(testNow.Add(2*time.Second), false, 1) {
		t.Error("a new change after the queue emptied did not kick")
	}
}
