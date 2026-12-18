package docker

import (
	"context"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestNegotiateAPIVersion(t *testing.T) {
	for _, tc := range []struct {
		engineMax, engineMin string
		want                 string
		ok                   bool
	}{
		{"1.47", "1.24", "1.41", true},  // a newer engine speaks the client max
		{"1.41", "1.12", "1.41", true},  // exactly the client's range
		{"1.57", "1.40", "1.41", true},  // a current engine
		{"1.40", "1.12", "", false},     // older than the client min
		{"1.50", "1.44", "", false},     // raised its minimum above the client max
		{"1.47", "", "1.41", true},      // no minimum reported
		{"2.0", "1.24", "1.41", true},   // a major ahead still caps at the client max
		{"1.9", "1.0", "", false},       // minors compare numerically, not as text
		{"", "1.24", "", false},         // no maximum: nothing to negotiate
		{"one.two", "1.24", "", false},  // unparseable
		{"1.47", "x.y", "", false},      // unparseable minimum
		{"1.410", "1.24", "1.41", true}, // 1.410 > 1.41
	} {
		got, err := NegotiateAPIVersion(tc.engineMax, tc.engineMin)
		if (err == nil) != tc.ok || got != tc.want {
			t.Errorf("NegotiateAPIVersion(%q, %q) = %q, %v; want %q ok=%v", tc.engineMax, tc.engineMin, got, err, tc.want, tc.ok)
		}
		if err != nil && ReasonOf(err) != ReasonAPIVersionUnsupported {
			t.Errorf("NegotiateAPIVersion(%q, %q) reason = %q", tc.engineMax, tc.engineMin, ReasonOf(err))
		}
	}
}

// versionedEngine answers GET /version with the given range (or status) and
// records every other path.
type versionedEngine struct {
	mu            sync.Mutex
	apiVersion    string
	minAPIVersion string
	versionStatus int    // non-zero: /version answers this status
	pingHeader    string // /_ping's API-Version header ("" = none)
	versionCalls  atomic.Int32
	pingCalls     atomic.Int32
	paths         []string
}

func (e *versionedEngine) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	e.mu.Lock()
	defer e.mu.Unlock()
	switch r.URL.Path {
	case "/version":
		e.versionCalls.Add(1)
		if e.versionStatus != 0 {
			w.WriteHeader(e.versionStatus)
			return
		}
		_, _ = fmt.Fprintf(w, `{"Version":"27.0.0","ApiVersion":%q,"MinAPIVersion":%q}`, e.apiVersion, e.minAPIVersion)
	case "/_ping":
		e.pingCalls.Add(1)
		if e.pingHeader != "" {
			w.Header().Set("API-Version", e.pingHeader)
		}
		_, _ = io.WriteString(w, "OK")
	default:
		e.paths = append(e.paths, r.URL.Path)
		_, _ = io.WriteString(w, `{"Id":"a","State":{"Status":"running","Running":true}}`)
	}
}

func (e *versionedEngine) set(apiVersion, minAPIVersion string) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.apiVersion, e.minAPIVersion = apiVersion, minAPIVersion
}

func (e *versionedEngine) seen() []string {
	e.mu.Lock()
	defer e.mu.Unlock()
	return append([]string(nil), e.paths...)
}

func newVersionedEngine(t *testing.T, apiVersion, minAPIVersion string) (*Client, *versionedEngine) {
	t.Helper()
	e := &versionedEngine{apiVersion: apiVersion, minAPIVersion: minAPIVersion}
	c, _ := fakeEngineRaw(t, e.ServeHTTP)
	return c, e
}

func TestClientUsesTheClientMaxOnANewerEngine(t *testing.T) {
	c, e := newVersionedEngine(t, "1.47", "1.24")
	for range 3 {
		if _, err := c.Inspect(t.Context(), "a"); err != nil {
			t.Fatal(err)
		}
	}
	if got := e.seen(); len(got) != 3 || got[0] != "/v1.41/containers/a/json" {
		t.Fatalf("paths = %v", got)
	}
	if n := e.versionCalls.Load(); n != 1 {
		t.Fatalf("/version calls = %d, want 1 (negotiated once, cached)", n)
	}
}

func TestClientRefusesAnEngineOutsideItsRange(t *testing.T) {
	for _, tc := range []struct{ name, max, min string }{
		{"engine older than the client min", "1.40", "1.12"},
		{"engine minimum above the client max", "1.50", "1.44"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c, e := newVersionedEngine(t, tc.max, tc.min)
			_, err := c.Inspect(t.Context(), "a")
			if ReasonOf(err) != ReasonAPIVersionUnsupported {
				t.Fatalf("err = %v, want %s", err, ReasonAPIVersionUnsupported)
			}
			if err := c.Start(t.Context(), "a"); ReasonOf(err) != ReasonAPIVersionUnsupported {
				t.Fatalf("start err = %v", err)
			}
			if got := e.seen(); len(got) != 0 {
				t.Fatalf("versioned calls reached the engine: %v", got)
			}
			// A refusal is not cached: an engine upgraded in place is picked up.
			e.set("1.45", "1.24")
			if _, err := c.Inspect(t.Context(), "a"); err != nil {
				t.Fatalf("after the engine changed: %v", err)
			}
		})
	}
}

func TestClientFallsBackToPingWithoutVersion(t *testing.T) {
	c, e := newVersionedEngine(t, "", "")
	e.versionStatus = http.StatusNotFound
	e.pingHeader = "1.45"
	if _, err := c.Inspect(t.Context(), "a"); err != nil {
		t.Fatal(err)
	}
	if got := e.seen(); len(got) != 1 || got[0] != "/v1.41/containers/a/json" {
		t.Fatalf("paths = %v", got)
	}
	if e.pingCalls.Load() != 1 {
		t.Fatalf("/_ping calls = %d", e.pingCalls.Load())
	}

	c2, e2 := newVersionedEngine(t, "", "")
	e2.versionStatus = http.StatusInternalServerError
	e2.pingHeader = "1.39"
	if _, err := c2.Inspect(t.Context(), "a"); ReasonOf(err) != ReasonAPIVersionUnsupported {
		t.Fatalf("old engine via ping: err = %v", err)
	}
}

func TestClientVersionRefusedIsNoAccess(t *testing.T) {
	c, e := newVersionedEngine(t, "", "")
	e.versionStatus = http.StatusForbidden
	if _, err := c.Inspect(t.Context(), "a"); ReasonOf(err) != ReasonNoAccess {
		t.Fatalf("err = %v, want %s", err, ReasonNoAccess)
	}
}

func TestClientWithoutAnyVersionKeepsDaemonError(t *testing.T) {
	c, e := newVersionedEngine(t, "", "")
	e.versionStatus = http.StatusInternalServerError
	if _, err := c.Inspect(t.Context(), "a"); ReasonOf(err) != ReasonDaemonError {
		t.Fatalf("err = %v, want %s", err, ReasonDaemonError)
	}
	if got := e.seen(); len(got) != 0 {
		t.Fatalf("versioned calls reached the engine: %v", got)
	}
}

// A connection-level failure drops the negotiated version, so a daemon that
// restarted with another API range is negotiated afresh.
func TestClientRenegotiatesAfterAConnectionFailure(t *testing.T) {
	dir, err := os.MkdirTemp("", "wl")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	sock := dir + "/d.sock"
	e := &versionedEngine{apiVersion: "1.47", minAPIVersion: "1.24"}
	start := func() *http.Server {
		_ = os.Remove(sock)
		ln, err := net.Listen("unix", sock)
		if err != nil {
			t.Fatal(err)
		}
		srv := &http.Server{Handler: e, ReadHeaderTimeout: time.Second}
		go func() { _ = srv.Serve(ln) }()
		return srv
	}
	srv := start()
	c := New(sock, func(ctx context.Context, network, addr string) (net.Conn, error) {
		var d net.Dialer
		return d.DialContext(ctx, network, addr)
	})
	if _, err := c.Inspect(t.Context(), "a"); err != nil {
		t.Fatal(err)
	}
	_ = srv.Close()
	if _, err := c.Inspect(t.Context(), "a"); ReasonOf(err) != ReasonUnreachable {
		t.Fatalf("daemon down: err = %v", err)
	}
	e.set("1.50", "1.44") // the upgraded daemon refuses 1.41
	srv = start()
	t.Cleanup(func() { _ = srv.Close() })
	if _, err := c.Inspect(t.Context(), "a"); ReasonOf(err) != ReasonAPIVersionUnsupported {
		t.Fatalf("after the restart: err = %v, want %s", err, ReasonAPIVersionUnsupported)
	}
	if n := e.versionCalls.Load(); n != 2 {
		t.Fatalf("/version calls = %d, want 2", n)
	}
}
