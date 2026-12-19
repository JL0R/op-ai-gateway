// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package mcpgw

import (
	"testing"
	"time"
)

func TestRateLimitPerInstanceAndPrincipal(t *testing.T) {
	now := time.Date(2026, 12, 19, 10, 0, 0, 0, time.UTC)
	rl := newRateLimiter(func() time.Time { return now })

	for i := range 30 {
		if ok, _ := rl.allow("srv_1", "user:u1", 30); !ok {
			t.Fatalf("call %d refused; want the first 30 allowed", i+1)
		}
		now = now.Add(time.Second)
	}
	ok, retry := rl.allow("srv_1", "user:u1", 30)
	if ok {
		t.Fatal("31st call allowed; want refused")
	}
	if retry <= 0 {
		t.Fatalf("retryAfter = %v; want > 0", retry)
	}

	// Another principal on the same server, and the same principal on another
	// server, have their own windows.
	if ok, _ := rl.allow("srv_1", "service:s1", 30); !ok {
		t.Fatal("other principal refused; want its own window")
	}
	if ok, _ := rl.allow("srv_2", "user:u1", 30); !ok {
		t.Fatal("other server refused; want its own window")
	}

	// The window slides: 60 s after the first call it has left the window, so
	// exactly one more call fits.
	now = time.Date(2026, 12, 19, 10, 1, 0, 0, time.UTC)
	if ok, _ := rl.allow("srv_1", "user:u1", 30); !ok {
		t.Fatal("call after the oldest left the window refused; want allowed")
	}
	if ok, _ := rl.allow("srv_1", "user:u1", 30); ok {
		t.Fatal("second call in the same second allowed; want refused (window still holds 30)")
	}

	// A full minute of silence empties the window.
	now = now.Add(2 * time.Minute)
	for i := range 30 {
		if ok, _ := rl.allow("srv_1", "user:u1", 30); !ok {
			t.Fatalf("call %d after the window emptied refused", i+1)
		}
	}
}

func TestRateLimitSweepDropsIdleKeys(t *testing.T) {
	now := time.Date(2026, 12, 19, 10, 0, 0, 0, time.UTC)
	rl := newRateLimiter(func() time.Time { return now })
	rl.allow("srv_1", "user:u1", 30)
	now = now.Add(3 * time.Minute)
	rl.allow("srv_2", "user:u2", 30)
	rl.mu.Lock()
	defer rl.mu.Unlock()
	if _, ok := rl.windows[rateKey{server: "srv_1", principal: "user:u1"}]; ok {
		t.Fatal("idle window kept; want it swept")
	}
}
