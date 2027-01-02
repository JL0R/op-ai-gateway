// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package gwapi

import (
	"regexp"
	"testing"
	"time"
)

func TestBootIDIsStableHex(t *testing.T) {
	a, b := BootID(), BootID()
	if !regexp.MustCompile(`^[0-9a-f]{32}$`).MatchString(a) || a != b {
		t.Fatalf("BootID() = %q then %q, want 32 stable lowercase hex characters", a, b)
	}
}

// The first refusal runs the handler once; later ones and one without a
// handler do nothing.
func TestReportRefusalRunsTheHandlerOnce(t *testing.T) {
	SetRefusalHandler(nil)
	t.Cleanup(func() { SetRefusalHandler(nil) })
	ReportRefusal("before a handler") // no handler: nothing
	got := make(chan string, 4)
	SetRefusalHandler(func(reason string) { got <- reason })
	ReportRefusal(RefusedConcurrentProcess)
	ReportRefusal("second")
	select {
	case r := <-got:
		if r != RefusedConcurrentProcess {
			t.Fatalf("reason = %q", r)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("handler did not run")
	}
	select {
	case r := <-got:
		t.Fatalf("handler ran twice (%q)", r)
	case <-time.After(50 * time.Millisecond):
	}
}
