// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package forward

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"testing"
)

type lockedBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (l *lockedBuffer) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.Write(p)
}

func (l *lockedBuffer) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.String()
}

// A client config that cannot be written (the home's .config is a regular
// file, so creating pip's directory fails for real) is logged with its
// report name and the errno text, never the path below the home.
func TestConfigWriteFailureLogNamesNoPath(t *testing.T) {
	buf := &lockedBuffer{}
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(buf, &slog.HandlerOptions{Level: slog.LevelDebug})))
	t.Cleanup(func() { slog.SetDefault(prev) })

	home := t.TempDir()
	if err := os.WriteFile(filepath.Join(home, ".config"), []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	st := newStorage(t, ok("index"))
	c := newTestClient(t, Options{Port: freePort(t), Home: home})
	c.Apply(docWith(testSection(st.endpoint(t, "s1"))))

	out := buf.String()
	m := regexp.MustCompile(`writing the client config failed" file=pip\.conf error="?([^"\n]*)`).FindStringSubmatch(out)
	if m == nil {
		t.Fatalf("no write failure line for pip.conf:\n%s", out)
	}
	if m[1] == "" || strings.ContainsAny(m[1], `/\`) {
		t.Fatalf("error field %q is not a path-free errno text", m[1])
	}
	for _, bad := range []string{home, filepath.ToSlash(home), filepath.Base(home), ".config"} {
		if strings.Contains(out, bad) {
			t.Fatalf("the log names %q:\n%s", bad, out)
		}
	}
}

type codedHelperErr struct {
	code string
	err  error
}

func (e *codedHelperErr) Error() string     { return e.code + ": " + e.err.Error() }
func (e *codedHelperErr) Unwrap() error     { return e.err }
func (e *codedHelperErr) ErrorCode() string { return e.code }

// A failed WSL mirror-config removal logs the helper error's code (the
// install package's fixed codes), never the helper's message, which may
// name paths inside the distro.
func TestWSLFailureLogsTheCode(t *testing.T) {
	buf := &lockedBuffer{}
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(buf, &slog.HandlerOptions{Level: slog.LevelDebug})))
	t.Cleanup(func() { slog.SetDefault(prev) })

	helperErr := &codedHelperErr{code: "copy.io_failed", err: errors.New("mirror-config: open /home/u/.config/pip/pip.conf: read-only file system")}
	h := &fakeHelper{distro: "Ubuntu", running: true, features: bothFeatures, err: helperErr}
	if wslCleanupDone(context.Background(), h) {
		t.Fatal("a failed removal counted as done")
	}
	out := buf.String()
	if !strings.Contains(out, `WSL mirror-config remove failed" distro=Ubuntu error=copy.io_failed`) {
		t.Fatalf("no coded failure line:\n%s", out)
	}
	if strings.Contains(out, "/home/u") || strings.Contains(out, "pip.conf") {
		t.Fatalf("the log names the helper's path:\n%s", out)
	}
}
