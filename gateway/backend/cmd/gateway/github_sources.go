// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package main

import (
	"context"
	"log/slog"
	"time"
)

// githubSourceCheckInterval is how often the scheduler looks for GitHub
// sources whose check is due; each source's own interval (15 minutes to 7
// days) decides whether it is.
const githubSourceCheckInterval = time.Minute

// githubSourceCheckPassTimeout bounds one pass: it reads the store and puts
// list requests into documents (the answers are applied when the agents
// report them), so a stalled store must not wedge the loop.
const githubSourceCheckPassTimeout = 30 * time.Second

// githubSourceChecker is the one operation this loop drives; portal.API
// implements it.
type githubSourceChecker interface {
	RunGitHubSourceChecks(ctx context.Context, now time.Time) error
}

// runGitHubSourceCheckLoop asks the portal for the due GitHub source checks
// on a fixed interval until ctx is cancelled. There is no immediate pass:
// right after a start the agents' features are not known yet, and the
// sources keep their last check across restarts.
func runGitHubSourceCheckLoop(ctx context.Context, checker githubSourceChecker, interval time.Duration, now func() time.Time) {
	runLoop(ctx, loopOpts{
		Interval: func() time.Duration { return interval },
		Pass:     func(ctx context.Context) { checkGitHubSourcesOnce(ctx, checker, now()) },
	})
}

// startGitHubSourceCheckLoop launches runGitHubSourceCheckLoop in a
// goroutine and returns the cancel func that stops it (and waits for it). A
// package var so a test can substitute it.
var startGitHubSourceCheckLoop = func(checker githubSourceChecker, interval time.Duration) context.CancelFunc {
	return startCancellable(func(ctx context.Context) {
		runGitHubSourceCheckLoop(ctx, checker, interval, func() time.Time { return time.Now().UTC() })
	})
}

// checkGitHubSourcesOnce runs one bounded pass; an error is logged and the
// loop goes on.
func checkGitHubSourcesOnce(ctx context.Context, checker githubSourceChecker, now time.Time) {
	ctx, cancel := context.WithTimeout(ctx, githubSourceCheckPassTimeout)
	defer cancel()
	if err := checker.RunGitHubSourceChecks(ctx, now); err != nil {
		slog.Warn("github source checks failed", "err", err)
	}
}
