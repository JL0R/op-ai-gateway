// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package vm

import (
	"context"
	"fmt"
	"op-ai-server-agent/internal/vmproto"
	"strings"
	"sync"
	"testing"
)

// warnLog records the warnings a test's backend or cache logs.
type warnLog struct {
	mu    sync.Mutex
	lines []string
}

func (w *warnLog) warn(msg string, args ...any) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.lines = append(w.lines, msg+" "+strings.TrimSpace(fmt.Sprintln(args...)))
}

func (w *warnLog) all() string {
	w.mu.Lock()
	defer w.mu.Unlock()
	return strings.Join(w.lines, "\n")
}

// TestStartLogsTheGuestCode pins that a guest's start refusal reaches the
// agent log as its stable code with the instance, while the reason the
// runtime (and the gateway) sees stays start_failed; a code the agent does
// not know is never logged as sent.
func TestStartLogsTheGuestCode(t *testing.T) {
	for code, want := range map[string]string{
		vmproto.CodeWorkdirMissing: vmproto.CodeWorkdirMissing,
		vmproto.CodeExecNotFound:   vmproto.CodeExecNotFound,
		"made_up_by_the_guest":     "unrecognised",
	} {
		t.Run(code, func(t *testing.T) {
			h := newVMHarness(t)
			var w warnLog
			h.b.warn = w.warn
			id, err := h.b.Create(context.Background(), testSpec("ctr_a"))
			if err != nil {
				t.Fatal(err)
			}
			h.g.onStart = func(s *guestSession, _ vmproto.StartConfig) {
				s.send(vmproto.Msg{Type: "error", Error: &vmproto.Error{Code: code}})
			}
			assertReason(t, h.b.Start(context.Background(), id), ReasonStartFailed)
			got := w.all()
			if !strings.Contains(got, "code "+want) || !strings.Contains(got, "instance ctr_a") {
				t.Fatalf("warnings = %q, want code %s for instance ctr_a", got, want)
			}
			if want != code && strings.Contains(got, code) {
				t.Fatalf("warnings = %q carry the guest's unknown code", got)
			}
		})
	}
}

// TestRestartLogsTheGuestCode pins the same for a restart the guest refuses
// (its relaunch failed): the code with the instance, the reason start_failed.
func TestRestartLogsTheGuestCode(t *testing.T) {
	for code, want := range map[string]string{
		vmproto.CodeExecNotFound: vmproto.CodeExecNotFound,
		"made_up_by_the_guest":   "unrecognised",
	} {
		t.Run(code, func(t *testing.T) {
			h := newVMHarness(t)
			var w warnLog
			h.b.warn = w.warn
			h.g.onRestart = func(s *guestSession, _ *vmproto.Stop) {
				s.send(vmproto.Msg{Type: "error", Error: &vmproto.Error{Code: code}})
			}
			id := h.createStart(t, testSpec("ctr_a"))
			assertReason(t, h.b.Restart(context.Background(), id, 0), ReasonStartFailed)
			got := w.all()
			if !strings.Contains(got, "code "+want) || !strings.Contains(got, "instance ctr_a") {
				t.Fatalf("warnings = %q, want code %s for instance ctr_a", got, want)
			}
			if want != code && strings.Contains(got, code) {
				t.Fatalf("warnings = %q carry the guest's unknown code", got)
			}
		})
	}
}

// TestEnsureLogsTheGuestCode pins the same for a preparation: the image
// digest and the guest's code are logged, the reason stays
// rootfs_prepare_failed.
func TestEnsureLogsTheGuestCode(t *testing.T) {
	h := newPrepHarness(t)
	var w warnLog
	h.c.warn = w.warn
	h.g.setOnPrepare(answerError(vmproto.CodeRootfsNoSpace))
	img := testImage(1)
	_, err := h.c.Ensure(context.Background(), img)
	assertReason(t, err, ReasonRootfsPrepareFailed)
	got := w.all()
	if !strings.Contains(got, "code "+vmproto.CodeRootfsNoSpace) || !strings.Contains(got, img.Digest) {
		t.Fatalf("warnings = %q, want the code and the image digest", got)
	}
}

// TestResolveLogsThePullCode pins that a failed VM pull logs the pull's own
// stable code with the image digest, while the caller sees only
// image_pull_failed.
func TestResolveLogsThePullCode(t *testing.T) {
	h := newPrepHarness(t)
	src := newOCISource(h.puller, h.c)
	var w warnLog
	src.warn = w.warn
	digest := testDigest(0xabc)
	_, err := src.Resolve(context.Background(), "127.0.0.1:1/app@"+digest, "")
	assertReason(t, err, ReasonImagePullFailed)
	got := w.all()
	if !strings.Contains(got, "code registry_unreachable") || !strings.Contains(got, digest) {
		t.Fatalf("warnings = %q, want the pull code and the digest", got)
	}
	if strings.Contains(got, "127.0.0.1:1") {
		t.Fatalf("warnings = %q name the registry", got)
	}
}
