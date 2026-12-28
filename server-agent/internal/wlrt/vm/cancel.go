// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package vm

import (
	"context"
	"sync"
	"time"
)

// pastDeadline is a deadline that has already expired.
func pastDeadline() time.Time { return time.Unix(1, 0) }

// armCancel makes ctx's cancellation expire the connection deadline via set.
// The returned disarm reports whether the cancel callback fired. When it
// did, disarm has waited for the callback to finish, so a deadline set after
// disarm cannot be overwritten by a late callback (context's stop function
// does not wait for a callback that already started). disarm is idempotent.
func armCancel(ctx context.Context, set func(time.Time) error) (disarm func() (fired bool)) {
	done := make(chan struct{})
	stop := context.AfterFunc(ctx, func() {
		defer close(done)
		_ = set(pastDeadline())
	})
	var once sync.Once
	var fired bool
	return func() bool {
		once.Do(func() {
			if !stop() {
				<-done
				fired = true
			}
		})
		return fired
	}
}
