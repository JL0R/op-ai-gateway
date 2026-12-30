package docker

import (
	"context"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"strings"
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
		{"1.47", "1.24", "1.41", true},  // an engine that accepts the floor speaks it
		{"1.41", "1.12", "1.41", true},  // exactly the floor
		{"1.57", "1.40", "1.41", true},  // a current engine with a low minimum
		{"1.52", "1.44", "1.44", true},  // a raised minimum (Docker 29) is spoken
		{"1.60", "1.55", "1.55", true},  // a later raise needs no new client
		{"1.44", "1.44", "1.44", true},  // a single-version engine above the floor
		{"2.3", "2.1", "2.1", true},     // a major ahead with its own minimum
		{"2.0", "1.24", "1.41", true},   // a major ahead still speaks the floor
		{"1.47", "", "1.41", true},      // no minimum reported: the floor
		{"1.410", "1.24", "1.41", true}, // 1.410 > 1.41
		{"1.40", "1.12", "", false},     // ends below the floor
		{"1.44", "1.50", "", false},     // minimum above its own maximum
		{"1.9", "1.0", "", false},       // minors compare numerically, not as text
		{"", "1.24", "", false},         // no maximum: nothing to negotiate
		{"one.two", "1.24", "", false},  // unparseable
		{"1.47", "x.y", "", false},      // unparseable minimum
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
	plain400      bool   // versioned calls answer a 400 that is not about the version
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
		if e.plain400 {
			w.WriteHeader(http.StatusBadRequest)
			_, _ = io.WriteString(w, `{"message":"invalid reference format"}`)
			return
		}
		if tooNew(r.URL.Path, e.apiVersion) {
			// What dockerd answers a client above its maximum.
			w.WriteHeader(http.StatusBadRequest)
			_, _ = fmt.Fprintf(w, `{"message":"client version %s is too new. Maximum supported API version is %s"}`, pathVersion(r.URL.Path), e.apiVersion)
			return
		}
		if tooOld(r.URL.Path, e.minAPIVersion) {
			// What dockerd answers a client below its minimum.
			w.WriteHeader(http.StatusBadRequest)
			_, _ = fmt.Fprintf(w, `{"message":"client version %s is too old. Minimum supported API version is %s, please upgrade your client to a newer version"}`, pathVersion(r.URL.Path), e.minAPIVersion)
			return
		}
		if strings.HasSuffix(r.URL.Path, "/start") {
			w.WriteHeader(http.StatusNoContent)
			return
		}
		_, _ = io.WriteString(w, `{"Id":"a","State":{"Status":"running","Running":true}}`)
	}
}

// pathVersion is the x.y of path's /v<x.y>/ prefix.
func pathVersion(path string) string {
	v, _, _ := strings.Cut(strings.TrimPrefix(path, "/v"), "/")
	return v
}

// comparePathVersion orders path's /v<x.y>/ prefix against v; ok is false
// when either does not parse.
func comparePathVersion(path, v string) (cmp int, ok bool) {
	pMajor, pMinor, ok1 := parseAPIVersion(pathVersion(path))
	vMajor, vMinor, ok2 := parseAPIVersion(v)
	if !ok1 || !ok2 {
		return 0, false
	}
	return compareAPIVersions(pMajor, pMinor, vMajor, vMinor), true
}

// tooOld reports whether the /v<x.y>/ prefix of path is below minimum.
func tooOld(path, minimum string) bool {
	c, ok := comparePathVersion(path, minimum)
	return ok && c < 0
}

// tooNew reports whether the /v<x.y>/ prefix of path is above maximum.
func tooNew(path, maximum string) bool {
	c, ok := comparePathVersion(path, maximum)
	return ok && c > 0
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

func TestClientSpeaksTheFloorOnAnEngineThatAcceptsIt(t *testing.T) {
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

// An engine whose minimum is above the floor (Docker 29: 1.44) is spoken
// at that minimum: the lowest version it accepts.
func TestClientSpeaksTheEngineMinimumAboveTheFloor(t *testing.T) {
	c, e := newVersionedEngine(t, "1.52", "1.44")
	for range 2 {
		if _, err := c.Inspect(t.Context(), "a"); err != nil {
			t.Fatal(err)
		}
	}
	if err := c.Start(t.Context(), "a"); err != nil {
		t.Fatal(err)
	}
	got := e.seen()
	if len(got) != 3 || got[0] != "/v1.44/containers/a/json" || got[2] != "/v1.44/containers/a/start" {
		t.Fatalf("paths = %v", got)
	}
	if n := e.versionCalls.Load(); n != 1 {
		t.Fatalf("/version calls = %d, want 1", n)
	}
}

func TestClientRefusesAnEngineOutsideItsRange(t *testing.T) {
	for _, tc := range []struct{ name, max, min string }{
		{"engine older than the floor", "1.40", "1.12"},
		{"engine minimum above its own maximum", "1.44", "1.50"},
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
	e.set("1.52", "1.44") // the upgraded daemon refuses 1.41
	srv = start()
	t.Cleanup(func() { _ = srv.Close() })
	if _, err := c.Inspect(t.Context(), "a"); err != nil {
		t.Fatalf("after the restart: %v", err)
	}
	if got := e.seen(); got[len(got)-1] != "/v1.44/containers/a/json" {
		t.Fatalf("paths = %v, want the last at /v1.44", got)
	}
	if n := e.versionCalls.Load(); n != 2 {
		t.Fatalf("/version calls = %d, want 2", n)
	}
	e.set("1.40", "1.12") // a downgraded daemon ends below the floor
	_ = srv.Close()
	if _, err := c.Inspect(t.Context(), "a"); ReasonOf(err) != ReasonUnreachable {
		t.Fatalf("daemon down again: err = %v", err)
	}
	srv = start()
	if _, err := c.Inspect(t.Context(), "a"); ReasonOf(err) != ReasonAPIVersionUnsupported {
		t.Fatalf("after the downgrade: err = %v, want %s", err, ReasonAPIVersionUnsupported)
	}
}

// A daemon that raised its minimum without the client seeing a connection
// failure (an in-place change, or a restart the transport redials quietly)
// answers 400 "client version ... is too old": the client re-negotiates at
// once and sends that same call again at the new minimum.
func TestClientRenegotiatesOnAClientVersionRefusal(t *testing.T) {
	c, e := newVersionedEngine(t, "1.47", "1.24")
	if _, err := c.Inspect(t.Context(), "a"); err != nil {
		t.Fatal(err)
	}
	e.set("1.52", "1.44")
	for i := range 2 {
		if _, err := c.Inspect(t.Context(), "a"); err != nil {
			t.Fatalf("call %d: %v", i, err)
		}
	}
	if err := c.Start(t.Context(), "a"); err != nil {
		t.Fatalf("start: %v", err)
	}
	want := []string{"/v1.41/containers/a/json", "/v1.41/containers/a/json", "/v1.44/containers/a/json", "/v1.44/containers/a/json", "/v1.44/containers/a/start"}
	if got := e.seen(); strings.Join(got, " ") != strings.Join(want, " ") {
		t.Fatalf("paths = %v, want %v", got, want)
	}
	if n := e.versionCalls.Load(); n != 2 {
		t.Fatalf("/version calls = %d, want 2 (one re-negotiation)", n)
	}
	// A daemon downgraded below the floor answers "too new": that same call
	// is refused with docker_api_unsupported.
	e.set("1.40", "1.12")
	for i := range 2 {
		if _, err := c.Inspect(t.Context(), "a"); ReasonOf(err) != ReasonAPIVersionUnsupported {
			t.Fatalf("downgraded call %d: err = %v, want %s", i, err, ReasonAPIVersionUnsupported)
		}
	}
	// Accepting the floor again: the next call negotiates and succeeds.
	e.set("1.47", "1.24")
	if _, err := c.Inspect(t.Context(), "a"); err != nil {
		t.Fatalf("after the engine accepted 1.41 again: %v", err)
	}
}

// The review's reproduction: the daemon restarts with a higher minimum and
// no call in between, so the transport redials without an error.
func TestClientRenegotiatesAfterAQuietDaemonRestart(t *testing.T) {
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
	e.set("1.52", "1.44")
	srv = start()
	t.Cleanup(func() { _ = srv.Close() })
	for i := range 3 {
		if _, err := c.Inspect(t.Context(), "a"); err != nil {
			t.Fatalf("call %d after the restart: %v", i, err)
		}
	}
	if got := e.seen(); got[len(got)-1] != "/v1.44/containers/a/json" {
		t.Fatalf("paths = %v, want the last at /v1.44", got)
	}
	if n := e.versionCalls.Load(); n != 2 {
		t.Fatalf("/version calls = %d, want 2 (one re-negotiation)", n)
	}
}

// A 400 that is not about the version (a bad request) stays docker_error and
// does not re-negotiate.
func TestClientPlainBadRequestKeepsTheVersion(t *testing.T) {
	c, e := newVersionedEngine(t, "1.47", "1.24")
	e.plain400 = true
	for range 3 {
		if _, err := c.Inspect(t.Context(), "a"); ReasonOf(err) != ReasonDaemonError {
			t.Fatalf("err = %v, want %s", err, ReasonDaemonError)
		}
	}
	if n := e.versionCalls.Load(); n != 1 {
		t.Fatalf("/version calls = %d, want 1", n)
	}
}
