package images

import (
	"context"
	"log/slog"
	"op-ai-server-agent/internal/ociimage/ocitest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
)

// attrRecorder is a slog handler that keeps every record's message and
// attribute values.
type attrRecorder struct {
	mu   *sync.Mutex
	recs *[]map[string]string
}

func (h attrRecorder) Enabled(context.Context, slog.Level) bool { return true }

func (h attrRecorder) Handle(_ context.Context, r slog.Record) error {
	m := map[string]string{"msg": r.Message}
	r.Attrs(func(a slog.Attr) bool {
		m[a.Key] = a.Value.String()
		return true
	})
	h.mu.Lock()
	*h.recs = append(*h.recs, m)
	h.mu.Unlock()
	return nil
}
func (h attrRecorder) WithAttrs([]slog.Attr) slog.Handler { return h }
func (h attrRecorder) WithGroup(string) slog.Handler      { return h }

// TestAgentImageLogNoPaths: the lines of a failed import carry the stable
// fields and no attribute value holds the images root or the staged path.
func TestAgentImageLogNoPaths(t *testing.T) {
	var recs []map[string]string
	prev := slog.Default()
	slog.SetDefault(slog.New(attrRecorder{mu: &sync.Mutex{}, recs: &recs}))
	t.Cleanup(func() { slog.SetDefault(prev) })

	c := &calls{}
	ts := newTestStore(t, newFakeDocker(c, false), nil, c)
	r := ts.stage(t, ocitest.LoadableImage(t, "linux/amd64"), "job-1", "agent-codex", "1.2.0", "linux/amd64")
	bad := r
	bad.Path = t.TempDir()
	if code := codeOf(t, ts.Import(t.Context(), bad, noPhase)); code != CodeImportFailed {
		t.Fatalf("code %q", code)
	}

	// A malformed index is set aside: its line names the class, not the file.
	if err := os.MkdirAll(filepath.Dir(ts.opts.IndexPath), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(ts.opts.IndexPath, []byte("{not json"), 0o600); err != nil {
		t.Fatal(err)
	}
	ts.reopen(t)

	if len(recs) == 0 {
		t.Fatal("no log line for a failed import")
	}
	var failed bool
	for _, m := range recs {
		if !strings.HasPrefix(m["msg"], "workload image: ") {
			t.Errorf("line %q lacks the workload image prefix", m["msg"])
		}
		for k, v := range m {
			if v == "" {
				t.Errorf("line %q: empty attribute %q", m["msg"], k)
			}
			if strings.Contains(v, ts.opts.Dir) || strings.Contains(v, bad.Path) || strings.Contains(v, filepath.Dir(ts.opts.IndexPath)) {
				t.Errorf("line %q: attribute %q holds a path: %q", m["msg"], k, v)
			}
		}
		if m["state"] == StateFailed && m["code"] == CodeImportFailed && m["image"] == "agent-codex" && m["version"] == "1.2.0" && m["job"] == "job-1" {
			failed = true
		}
	}
	var aside bool
	for _, m := range recs {
		aside = aside || strings.HasPrefix(m["msg"], "workload image: index unusable")
	}
	if !aside {
		t.Errorf("no line for the unusable index: %v", recs)
	}
	if !failed {
		t.Errorf("no failed line with image, version, job and code: %v", recs)
	}
}
