// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

//go:build unix

package vm

import (
	"context"
	"syscall"
	"testing"
	"time"
)

func TestLauncherNotBoundToCtx(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	p, err := NewLauncher().Start(ctx, LaunchCmd{Path: "sleep", Args: []string{"5"}})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = p.Signal(syscall.SIGKILL); _ = p.Wait() })
	cancel()
	time.Sleep(200 * time.Millisecond)
	if err := p.Signal(syscall.Signal(0)); err != nil || p.ExitCode() != -1 {
		t.Fatalf("process died with ctx: %v exit=%d", err, p.ExitCode())
	}
	if err := p.Signal(syscall.SIGKILL); err != nil {
		t.Fatal(err)
	}
	if err := p.Wait(); err == nil {
		t.Fatal("killed process must report an error")
	}
	if p.ExitCode() != -1 {
		t.Fatalf("exit code %d", p.ExitCode())
	}
}

func TestLauncherCapturesStderr(t *testing.T) {
	var tb tailBuffer
	p, err := NewLauncher().Start(context.Background(), LaunchCmd{Path: "sh", Args: []string{"-c", "echo unable to set guest cid >&2; exit 3"}, Stderr: &tb})
	if err != nil {
		t.Fatal(err)
	}
	_ = p.Wait()
	if p.ExitCode() != 3 || !isCIDInUse(tb.String()) {
		t.Fatalf("exit=%d stderr=%q", p.ExitCode(), tb.String())
	}
}
