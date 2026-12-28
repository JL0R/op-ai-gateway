// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package vm

import (
	"context"
	"net"
	"testing"
	"time"
)

// A cancel callback that already started must be finished once disarm
// returns; otherwise it could poison a deadline set afterwards.
func TestArmCancelDisarmWaitsForCallback(t *testing.T) {
	a, b := net.Pipe()
	defer func() { _ = a.Close(); _ = b.Close() }()
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	disarm := armCancel(ctx, a.SetDeadline)
	if !disarm() {
		t.Fatal("disarm must report that the cancel callback fired")
	}
	// The callback is done: a fresh deadline must stick.
	if err := a.SetDeadline(time.Now().Add(time.Hour)); err != nil {
		t.Fatal(err)
	}
	read := make(chan error, 1)
	go func() { _, err := a.Read(make([]byte, 1)); read <- err }()
	select {
	case err := <-read:
		t.Fatalf("read returned early (stale past deadline?): %v", err)
	case <-time.After(100 * time.Millisecond):
	}
}

func TestArmCancelDisarmBeforeCancel(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	fired := false
	disarm := armCancel(ctx, func(time.Time) error { fired = true; return nil })
	if disarm() {
		t.Fatal("disarm reported a callback that never ran")
	}
	cancel()
	time.Sleep(20 * time.Millisecond)
	if fired {
		t.Fatal("callback ran after disarm")
	}
}
