// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package main

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"
)

type fakeGitHubSourceChecker struct {
	mu    sync.Mutex
	calls []time.Time
	err   error
	ctxOK bool
}

func (f *fakeGitHubSourceChecker) RunGitHubSourceChecks(ctx context.Context, now time.Time) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	_, f.ctxOK = ctx.Deadline()
	f.calls = append(f.calls, now)
	return f.err
}

func (f *fakeGitHubSourceChecker) count() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.calls)
}

func TestGitHubSourceCheckLoopTicksAndStops(t *testing.T) {
	checker := &fakeGitHubSourceChecker{err: errors.New("store down")}
	at := time.Date(2026, 12, 16, 10, 0, 0, 0, time.UTC)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		runGitHubSourceCheckLoop(ctx, checker, 5*time.Millisecond, func() time.Time { return at })
	}()
	deadline := time.Now().Add(5 * time.Second)
	for checker.count() < 2 {
		if time.Now().After(deadline) {
			t.Fatal("the loop did not tick twice (an error of a pass must not stop it)")
		}
		time.Sleep(time.Millisecond)
	}
	cancel()
	<-done
	checker.mu.Lock()
	defer checker.mu.Unlock()
	if !checker.calls[0].Equal(at) || !checker.ctxOK {
		t.Fatalf("pass got now %v (want %v), deadline set %v", checker.calls[0], at, checker.ctxOK)
	}
}

func TestGitHubSourceCheckLoopHasNoImmediatePass(t *testing.T) {
	checker := &fakeGitHubSourceChecker{}
	stop := startGitHubSourceCheckLoop(checker, time.Hour)
	time.Sleep(20 * time.Millisecond)
	stop()
	if n := checker.count(); n != 0 {
		t.Fatalf("passes before the first tick = %d, want 0", n)
	}
}
