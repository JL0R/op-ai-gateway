// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package transfer

import (
	"bytes"
	"encoding/json"
	"log/slog"
	"os"
	"path/filepath"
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

// A failed write of the document's disk cache is logged with the errno
// text, never the cache path the *fs.PathError names.
func TestCacheWriteFailureLogNamesNoPath(t *testing.T) {
	buf := &lockedBuffer{}
	prev := slog.Default()
	// No timestamp: t.TempDir's last element is a counter like "001", which a
	// millisecond timestamp can contain by chance.
	slog.SetDefault(slog.New(slog.NewJSONHandler(buf, &slog.HandlerOptions{Level: slog.LevelDebug, ReplaceAttr: dropTime})))
	t.Cleanup(func() { slog.SetDefault(prev) })

	dir := t.TempDir()
	notDir := filepath.Join(dir, "agent-state")
	if err := os.WriteFile(notDir, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	// The cache's directory is a regular file: MkdirAll fails for real.
	s := NewGatewaySource("http://127.0.0.1:1", "tok", nil, filepath.Join(notDir, "transfers.json"), nil)
	s.persist(Document{ETag: "e1"})

	var line map[string]any
	for l := range strings.SplitSeq(strings.TrimSpace(buf.String()), "\n") {
		var m map[string]any
		if json.Unmarshal([]byte(l), &m) == nil && strings.Contains(m["msg"].(string), "write document disk cache failed") {
			line = m
		}
	}
	if line == nil {
		t.Fatalf("no cache write failure logged:\n%s", buf.String())
	}
	errText, _ := line["error"].(string)
	if errText == "" || strings.ContainsAny(errText, `/\`) {
		t.Fatalf("error = %q, want a path-free errno text", errText)
	}
	for _, bad := range []string{dir, filepath.ToSlash(dir), filepath.Base(dir), "agent-state", "transfers.json"} {
		if strings.Contains(buf.String(), bad) {
			t.Fatalf("the log names %q:\n%s", bad, buf.String())
		}
	}
}

// dropTime removes the record's timestamp so a path check cannot match digits
// in it.
func dropTime(groups []string, a slog.Attr) slog.Attr {
	if len(groups) == 0 && a.Key == slog.TimeKey {
		return slog.Attr{}
	}
	return a
}
