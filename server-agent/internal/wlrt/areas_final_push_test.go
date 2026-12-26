// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package wlrt

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"op-ai-server-agent/internal/areastore"
	"op-ai-server-agent/internal/wlrt/docker"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// newFlakyAreaServer is newAreaServer with a switch: while down is set,
// every connection is cut before the storage listener sees the request (no
// "push" is recorded for it).
func newFlakyAreaServer(t *testing.T, fd *fakeDocker) (*httptest.Server, *atomic.Bool) {
	t.Helper()
	svc := areastore.New(t.TempDir(), time.Now)
	t.Cleanup(func() { _ = svc.Close() })
	svc.SetHeartbeat(20 * time.Millisecond)
	svc.Apply(areaGrants())
	h := svc.Handler()
	down := &atomic.Bool{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if down.Load() {
			if conn, _, err := w.(http.Hijacker).Hijack(); err == nil {
				_ = conn.Close()
			}
			return
		}
		if r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/journal") && fd != nil {
			fd.mu.Lock()
			fd.record("push")
			fd.mu.Unlock()
		}
		h.ServeHTTP(w, r)
	}))
	t.Cleanup(srv.Close)
	return srv, down
}

// fastAreaRetries shortens the final push bound and its retry backoff.
func fastAreaRetries(t *testing.T) {
	t.Helper()
	first, maxWait, push := areaRetryFirst, areaRetryMax, areaFinalPushTimeout
	areaRetryFirst, areaRetryMax, areaFinalPushTimeout = 20*time.Millisecond, 50*time.Millisecond, 2*time.Second
	t.Cleanup(func() { areaRetryFirst, areaRetryMax, areaFinalPushTimeout = first, maxWait, push })
}

// startWithWork starts instance key of "ag" with one rw area on srv and lets
// the agent write a file into the workspace.
func startWithWork(t *testing.T, h *harness, dir, key string, srv *httptest.Server) {
	t.Helper()
	res := h.ensureWithAreas("ag", key, []InstanceArea{testArea(srv, testAreaA, "/me", "rw")})
	if res.err != nil {
		t.Fatal(res.err)
	}
	res.release()
	work := workDir(dir, InstanceID("ag", key), testAreaA)
	if err := os.WriteFile(filepath.Join(work, "notes.txt"), []byte("written by the agent"), 0o644); err != nil {
		t.Fatal(err)
	}
}

// order is the Docker stop/kill/remove calls and the pushes in calls, by kind.
func order(calls []string) string {
	var out []string
	for _, c := range calls {
		for _, k := range []string{"stop", "kill", "remove"} {
			if strings.HasPrefix(c, k+" ") {
				out = append(out, k)
			}
		}
		if c == "push" {
			out = append(out, "push")
		}
	}
	return strings.Join(out, ",")
}

func pushes(fd *fakeDocker) int {
	n := 0
	for _, c := range fd.allCalls() {
		if c == "push" {
			n++
		}
	}
	return n
}

func syncOf(h *harness, key string) (state, sync string) {
	st, _ := h.status("ag")
	for _, in := range st.Instances {
		if in.Key == key {
			return in.State, in.Sync
		}
	}
	return "", ""
}

// TestFailedFinalPushRetriesAndReports: a final push that fails keeps the
// working copy, is reported (instance status sync.final_push_failed, a stop
// answer final_push_failed instead of success), and is retried until it
// succeeds; only then is the instance plainly gone.
func TestFailedFinalPushRetriesAndReports(t *testing.T) {
	fastAreaRetries(t)
	fd := newFakeDocker()
	h, dir := areaHarness(t, fd, nil)
	srv, down := newFlakyAreaServer(t, fd)
	key := ikey(1)
	iid := InstanceID("ag", key)
	startWithWork(t, h, dir, key, srv)
	down.Store(true)

	var un ErrUnavailable
	if err := h.r.StopInstance(context.Background(), "ag", key); !errors.As(err, &un) || un.Reason != ReasonFinalPushFailed {
		t.Fatalf("stop with a failed final push: %v", err)
	}
	h.settled()
	if state, sync := syncOf(h, key); state != StateStopped || sync != codeFinalPushFailed {
		t.Fatalf("instance status %q %q, want stopped %s", state, sync, codeFinalPushFailed)
	}
	if err := h.r.StopInstance(context.Background(), "ag", key); !errors.As(err, &un) || un.Reason != ReasonFinalPushFailed {
		t.Fatalf("second stop while the push is pending: %v", err)
	}
	if !exists(filepath.Join(workDir(dir, iid, testAreaA), "notes.txt")) {
		t.Fatal("the unpushed work is gone")
	}
	if n := pushes(fd); n != 0 {
		t.Fatalf("%d pushes while the area was unreachable", n)
	}

	down.Store(false)
	h.waitFor("the retried push", func() bool { return pushes(fd) > 0 })
	h.waitFor("the pending report cleared", func() bool { _, sync := syncOf(h, key); return sync == "" })
	if err := h.r.StopInstance(context.Background(), "ag", key); !errors.Is(err, ErrNotFound) {
		t.Fatalf("stop after the retried push: %v", err)
	}
}

// TestPendingFinalPushGivenUpAtTheGrace: copies that never reach their area
// keep retrying only within the grace period; the grace delete gives them up.
func TestPendingFinalPushGivenUpAtTheGrace(t *testing.T) {
	fastAreaRetries(t)
	fd := newFakeDocker()
	h, dir := areaHarness(t, fd, nil)
	srv, down := newFlakyAreaServer(t, fd)
	key := ikey(1)
	iid := InstanceID("ag", key)
	startWithWork(t, h, dir, key, srv)
	down.Store(true)
	if err := h.r.StopInstance(context.Background(), "ag", key); err == nil {
		t.Fatal("stop succeeded with a failed final push")
	}
	h.settled()
	h.adv(61 * time.Minute)
	h.waitFor("working copy deleted", func() bool { return !exists(filepath.Join(dir, iid)) })
	h.waitFor("the pending report cleared", func() bool { _, sync := syncOf(h, key); return sync == "" })
	if err := h.r.StopInstance(context.Background(), "ag", key); !errors.Is(err, ErrNotFound) {
		t.Fatalf("stop after the grace: %v", err)
	}
	down.Store(false)
	time.Sleep(100 * time.Millisecond)
	if n := pushes(fd); n != 0 {
		t.Fatalf("%d pushes after the copies were given up", n)
	}
}

// TestFailedDockerStopNeverPushesWhileTheContainerRuns: the copies push only
// once the container writes no more -- after a kill when the stop fails,
// after the removal when the kill fails too, and not at all while the
// container cannot even be removed (then once a retry removed it).
func TestFailedDockerStopNeverPushesWhileTheContainerRuns(t *testing.T) {
	daemon := &docker.Error{Reason: docker.ReasonDaemonError}
	cases := []struct {
		name                     string
		stopErr, killErr, rmErr  error
		want                     string
		wantStopFailure          bool
		wantPushAfterRemoveRetry bool
	}{
		{name: "stop fails", stopErr: daemon, want: "stop,kill,push,remove"},
		{name: "stop and kill fail", stopErr: daemon, killErr: daemon, want: "stop,kill,remove,push"},
		{name: "nothing works", stopErr: daemon, killErr: daemon, rmErr: daemon, want: "stop,kill,remove", wantStopFailure: true, wantPushAfterRemoveRetry: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			fastAreaRetries(t)
			fd := newFakeDocker()
			h, dir := areaHarness(t, fd, nil)
			srv := newAreaServer(t, fd)
			key := ikey(1)
			startWithWork(t, h, dir, key, srv)
			fd.mu.Lock()
			fd.stopErr, fd.killErr, fd.removeErr = tc.stopErr, tc.killErr, tc.rmErr
			fd.mu.Unlock()
			// A container Docker cannot remove keeps the instance in the
			// table until a later sweep: the stop does not return success.
			ctx, cancel := context.WithTimeout(context.Background(), 500*time.Millisecond)
			defer cancel()
			if err := h.r.StopInstance(ctx, "ag", key); (err != nil) != tc.wantStopFailure {
				t.Fatalf("stop: %v (want a failure: %v)", err, tc.wantStopFailure)
			}
			if got := order(fd.allCalls()); !strings.HasPrefix(got, tc.want) || (!tc.wantPushAfterRemoveRetry && got != tc.want) {
				t.Fatalf("order %s, want %s (calls %v)", got, tc.want, fd.allCalls())
			}
			if !tc.wantPushAfterRemoveRetry {
				return
			}
			time.Sleep(100 * time.Millisecond)
			if n := pushes(fd); n != 0 {
				t.Fatalf("%d pushes while the container could not be removed", n)
			}
			fd.mu.Lock()
			fd.removeErr = nil
			fd.mu.Unlock()
			h.waitFor("the push after the retried removal", func() bool { return pushes(fd) > 0 })
			calls := order(fd.allCalls())
			if !strings.HasSuffix(calls, "remove,push") {
				t.Fatalf("order %s: the push did not follow a removal", calls)
			}
		})
	}
}

// TestCancelledStopPushRetriedAtClose: a stop pipeline still running when the
// agent stops has its push cancelled with the runtime; the set stays
// registered, so Close makes the final push after all.
func TestCancelledStopPushRetriedAtClose(t *testing.T) {
	fd := newFakeDocker()
	h, dir := areaHarness(t, fd, nil)
	srv := newAreaServer(t, fd)
	key := ikey(1)
	startWithWork(t, h, dir, key, srv)
	gate := make(chan struct{})
	fd.mu.Lock()
	fd.stopGate = gate
	fd.mu.Unlock()
	t.Cleanup(func() { close(gate) })
	stopped := make(chan error, 1)
	go func() { stopped <- h.r.StopInstance(context.Background(), "ag", key) }()
	h.waitFor("the Docker stop", func() bool { return len(fd.callsWith("stop ")) > 0 })
	h.r.Close()
	if n := pushes(fd); n == 0 {
		t.Fatalf("Close made no final push (calls %v)", fd.allCalls())
	}
	if got := order(fd.allCalls()); strings.Index(got, "push") < strings.Index(got, "kill") {
		t.Fatalf("pushed before the container was stopped or killed: %s", got)
	}
	select {
	case <-stopped:
	case <-time.After(5 * time.Second):
		t.Fatal("StopInstance did not return after Close")
	}
}

// TestShutdownStopsContainersBeforeFinalPush: when the agent stops, the
// containers of instances with working copies are stopped before the copies
// push, so nothing written after the push is lost when the next agent
// removes them.
func TestShutdownStopsContainersBeforeFinalPush(t *testing.T) {
	fd := newFakeDocker()
	h, dir := areaHarness(t, fd, nil)
	srv := newAreaServer(t, fd)
	startWithWork(t, h, dir, ikey(1), srv)
	h.r.Close()
	if got := order(fd.allCalls()); got != "stop,push" {
		t.Fatalf("order at shutdown %s, want stop,push (calls %v)", got, fd.allCalls())
	}

	t.Run("a container that will not stop is killed first", func(t *testing.T) {
		fd := newFakeDocker()
		h, dir := areaHarness(t, fd, nil)
		srv := newAreaServer(t, fd)
		startWithWork(t, h, dir, ikey(1), srv)
		fd.mu.Lock()
		fd.stopErr = &docker.Error{Reason: docker.ReasonDaemonError}
		fd.mu.Unlock()
		h.r.Close()
		if got := order(fd.allCalls()); got != "stop,kill,push" {
			t.Fatalf("order at shutdown %s, want stop,kill,push", got)
		}
	})

	t.Run("a container that cannot be stopped is not pushed past", func(t *testing.T) {
		fd := newFakeDocker()
		h, dir := areaHarness(t, fd, nil)
		srv := newAreaServer(t, fd)
		startWithWork(t, h, dir, ikey(1), srv)
		fd.mu.Lock()
		fd.stopErr = &docker.Error{Reason: docker.ReasonDaemonError}
		fd.killErr = fd.stopErr
		fd.mu.Unlock()
		h.r.Close()
		if got := order(fd.allCalls()); got != "stop,kill" {
			t.Fatalf("order at shutdown %s, want stop,kill", got)
		}
	})
}

// TestNoAreasOnWindows: a Windows runtime ignores the areas directory (Docker
// bind mounts take a POSIX source path), so no instance gets a working copy
// there; the agent does not declare area_sync on Windows either.
func TestNoAreasOnWindows(t *testing.T) {
	h, _ := areaHarness(t, newFakeDocker(), func(o *Options) { o.GOOS = "windows" })
	if h.r.o.AreasDir != "" {
		t.Fatalf("a Windows runtime keeps the areas directory %q", h.r.o.AreasDir)
	}
}
