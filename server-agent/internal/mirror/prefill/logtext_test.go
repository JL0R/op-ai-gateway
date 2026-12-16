// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package prefill

import (
	"context"
	"errors"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

// A prefill whose private tree cannot be created (its temporary directory
// is a regular file, so MkdirTemp fails for real) logs the run and the
// errno text, never the temporary directory's path.
func TestTreeFailureLogNamesNoPath(t *testing.T) {
	dir := t.TempDir()
	notDir := filepath.Join(dir, "agent-tmp")
	if err := os.WriteFile(notDir, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	e := newRouted(t)
	serveDemo(e)
	f := &fakeNPM{lock: map[string]string{"demo-pkg@^1.0.0": demoLock}}
	r := newNPMRunner(t, f, func(o *Options) { o.TempDir = notDir })
	logs := logBuffer(r)
	res, _ := runNPM(r, npmPrefillRun(nil, "demo-pkg@^1.0.0"), e, f)
	wantCode(t, res, 0, "mirror.prefill_resolve_failed")
	out := logs.String()
	if !strings.Contains(out, "npm prefill could not create its directory") || !strings.Contains(out, "run=run-npm") {
		t.Fatalf("no tree failure line for the run:\n%s", out)
	}
	m := regexp.MustCompile(`could not create its directory.* error="?([^"\n]*)`).FindStringSubmatch(out)
	if m == nil || m[1] == "" || strings.ContainsAny(m[1], `/\`) {
		t.Fatalf("error field %q is not a path-free errno text:\n%s", m, out)
	}
	for _, bad := range []string{dir, filepath.Base(dir), "agent-tmp", "op-mirror-npm-"} {
		if strings.Contains(out, bad) {
			t.Fatalf("the log names %q:\n%s", bad, out)
		}
	}
}

// logErr names a tool that ran and failed by its exit status, a known
// sentinel by its own text, and nothing else by its text.
func TestPrefillLogErr(t *testing.T) {
	if _, err := exec.LookPath("false"); err != nil {
		t.Skip("no false(1) on this host")
	}
	err := exec.Command("false").Run()
	if got := logErr(err); got != "exit status 1" {
		t.Fatalf("logErr(exit) = %q", got)
	}
	if got := logErr(errors.Join(errors.New("/tmp/op-mirror-npm-1/package-lock.json"), errLockfileTooLarge)); got != errLockfileTooLarge.Error() {
		t.Fatalf("logErr(sentinel) = %q", got)
	}
	if got := logErr(&statusError{what: "project page", url: "http://127.0.0.1:1/r/<redacted>/pypi/simple/demo/", status: 502}); got != "project page answered 502" {
		t.Fatalf("logErr(status) = %q", got)
	}
}

// A fetch that cannot reach the endpoint logs the redacted URL and the
// transport class, never the run token.
func TestFetchFailureLogsRedactedURL(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := ln.Addr().String()
	_ = ln.Close() // nothing listens there now: the dial is refused
	r := newRunner(&fakeUV{})
	logs := logBuffer(r)
	base := "http://" + addr + "/r/" + token + "/"
	if _, code := r.fetchDoc(context.Background(), "run-1", base+"pypi/simple/demo/", nil, 0); code == "" {
		t.Fatal("fetchDoc succeeded")
	}
	if _, code := r.fetchArtifact(context.Background(), "run-1", base+"pypi/files/demo.whl", nil); code == "" {
		t.Fatal("fetchArtifact succeeded")
	}
	out := logs.String()
	for _, msg := range []string{"prefill document fetch failed", "prefill file fetch failed"} {
		line := ""
		for l := range strings.SplitSeq(out, "\n") {
			if strings.Contains(l, msg) {
				line = l
			}
		}
		if !strings.Contains(line, "/r/<redacted>/") || !strings.Contains(line, "error=") || strings.Contains(line, "unclassified") {
			t.Errorf("%s: %q", msg, line)
		}
	}
	if strings.Contains(out, token) {
		t.Fatalf("the run token reached the log:\n%s", out)
	}
}
