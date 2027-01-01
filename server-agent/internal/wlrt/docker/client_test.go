package docker

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net"
	"net/http"
	"os"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

// TestMain keeps the daemon text LoadImage logs out of the test output.
func TestMain(m *testing.M) {
	slog.SetDefault(slog.New(slog.DiscardHandler))
	os.Exit(m.Run())
}

// fakeEngine serves h behind an engine that reports API 1.47 (minimum 1.24)
// on GET /version and /_ping, so the client negotiates 1.41.
func fakeEngine(t *testing.T, h http.HandlerFunc) (*Client, string) {
	t.Helper()
	return fakeEngineRaw(t, func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/version":
			_, _ = io.WriteString(w, `{"Version":"27.0.0","ApiVersion":"1.47","MinAPIVersion":"1.24"}`)
		case "/_ping":
			w.Header().Set("API-Version", "1.47")
			_, _ = io.WriteString(w, "OK")
		default:
			h(w, r)
		}
	})
}

// fakeEngineRaw serves h as the whole engine, version endpoints included.
func fakeEngineRaw(t *testing.T, h http.HandlerFunc) (*Client, string) {
	t.Helper()
	dir, err := os.MkdirTemp("", "wl")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	sock := dir + "/d.sock"
	ln, err := net.Listen("unix", sock)
	if err != nil {
		t.Fatal(err)
	}
	srv := &http.Server{Handler: h, ReadHeaderTimeout: time.Second}
	go func() { _ = srv.Serve(ln) }()
	t.Cleanup(func() { _ = srv.Close() })
	dial := func(ctx context.Context, network, addr string) (net.Conn, error) {
		var d net.Dialer
		return d.DialContext(ctx, network, addr)
	}
	return New(sock, dial), sock
}

func reasonOf(t *testing.T, err error) string {
	t.Helper()
	var e *Error
	if !errors.As(err, &e) {
		t.Fatalf("want *Error, got %v", err)
	}
	return e.Reason
}

func TestClientPullSendsRegistryAuth(t *testing.T) {
	var gotAuth, gotFrom, gotPath string
	c, _ := fakeEngine(t, func(w http.ResponseWriter, r *http.Request) {
		gotAuth, gotFrom, gotPath = r.Header.Get("X-Registry-Auth"), r.URL.Query().Get("fromImage"), r.URL.Path
		_, _ = io.WriteString(w, `{"status":"Pulling"}`+"\n"+`{"status":"Digest: sha256:x"}`+"\n")
	})
	auth := `{"username":"u","password":"p"}`
	if err := c.Pull(t.Context(), "ghcr.io/a/b@sha256:abc", auth); err != nil {
		t.Fatal(err)
	}
	if gotPath != "/v1.41/images/create" || gotFrom != "ghcr.io/a/b@sha256:abc" {
		t.Errorf("path %q from %q", gotPath, gotFrom)
	}
	dec, err := base64.URLEncoding.DecodeString(gotAuth)
	if err != nil || string(dec) != auth {
		t.Errorf("X-Registry-Auth %q (%v)", gotAuth, err)
	}
	// No auth: header absent.
	gotAuth = "x"
	if err := c.Pull(t.Context(), "i@sha256:abc", ""); err != nil || gotAuth != "" {
		t.Errorf("err %v header %q", err, gotAuth)
	}
}

func TestClientPullInvalidAuthIsPullFailedWithoutEcho(t *testing.T) {
	c, _ := fakeEngine(t, func(http.ResponseWriter, *http.Request) { t.Error("daemon must not be called") })
	err := c.Pull(t.Context(), "i@sha256:abc", "not-json-hunter2")
	if reasonOf(t, err) != ReasonImagePullFailed || strings.Contains(err.Error(), "hunter2") {
		t.Fatalf("err = %v", err)
	}
}

func TestClientPullStreamError(t *testing.T) {
	c, _ := fakeEngine(t, func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, `{"status":"Pulling"}`+"\n"+`{"error":"denied: secret-registry-detail","errorDetail":{"message":"x"}}`+"\n")
	})
	err := c.Pull(t.Context(), "i@sha256:abc", "")
	if reasonOf(t, err) != ReasonImagePullFailed {
		t.Fatalf("err = %v", err)
	}
	if strings.Contains(err.Error(), "secret-registry-detail") {
		t.Errorf("daemon text leaked: %v", err)
	}
	c2, _ := fakeEngine(t, func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(404) })
	if reasonOf(t, c2.Pull(t.Context(), "i@sha256:abc", "")) != ReasonImagePullFailed {
		t.Error("404 pull must be image_pull_failed")
	}
}

func TestClientCreateStartInspect(t *testing.T) {
	var created CreateConfig
	var createName string
	var calls []string
	c, _ := fakeEngine(t, func(w http.ResponseWriter, r *http.Request) {
		calls = append(calls, r.Method+" "+r.URL.Path)
		switch {
		case r.URL.Path == "/v1.41/networks/create":
			var b map[string]any
			_ = json.NewDecoder(r.Body).Decode(&b)
			if b["Name"] != "op-wl-c1" || b["Driver"] != "bridge" {
				t.Errorf("network body %v", b)
			}
			w.WriteHeader(201)
			_, _ = io.WriteString(w, `{"Id":"net1"}`)
		case r.URL.Path == "/v1.41/containers/create":
			createName = r.URL.Query().Get("name")
			_ = json.NewDecoder(r.Body).Decode(&created)
			w.WriteHeader(201)
			_, _ = io.WriteString(w, `{"Id":"abc123","Warnings":[]}`)
		case r.URL.Path == "/v1.41/containers/abc123/start":
			w.WriteHeader(204)
		case r.URL.Path == "/v1.41/containers/abc123/json":
			_, _ = io.WriteString(w, `{"Id":"abc123","Image":"sha256:imgid","Config":{"Image":"ghcr.io/a/b@sha256:dead","Labels":{"op.workload":"1"}},
			"State":{"Status":"running","Running":true,"ExitCode":0,"OOMKilled":false,"StartedAt":"2026-12-18T10:00:00.5Z"},
			"NetworkSettings":{"Ports":{"8080/tcp":[{"HostIp":"127.0.0.1","HostPort":"49153"}]}}}`)
		case r.URL.Path == "/v1.41/networks/net1":
			w.WriteHeader(204)
		default:
			t.Errorf("unexpected %s %s", r.Method, r.URL)
			w.WriteHeader(500)
		}
	})
	ctx := t.Context()
	nid, err := c.CreateNetwork(ctx, "op-wl-c1", map[string]string{"op.workload": "1"})
	if err != nil || nid != "net1" {
		t.Fatalf("network %q %v", nid, err)
	}
	cfg := CreateConfig{Image: "ghcr.io/a/b@sha256:dead", HostConfig: HostConfig{Memory: 1 << 28, MemorySwap: 1 << 28, PidsLimit: 512, NetworkMode: "op-wl-c1"}}
	id, err := c.Create(ctx, "op-wl-c1", cfg)
	if err != nil || id != "abc123" {
		t.Fatalf("create %q %v", id, err)
	}
	if createName != "op-wl-c1" || created.Image != cfg.Image || created.HostConfig.NetworkMode != "op-wl-c1" {
		t.Errorf("create sent name=%q cfg=%+v", createName, created)
	}
	if err := c.Start(ctx, id); err != nil {
		t.Fatal(err)
	}
	info, err := c.Inspect(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	if info.State != "running" || !info.Running || info.HostPort != 49153 || info.ImageDigest != "sha256:dead" || info.ExitCode != 0 {
		t.Errorf("info %+v", info)
	}
	if info.StartedAt.IsZero() {
		t.Error("StartedAt not parsed")
	}
	if err := c.RemoveNetwork(ctx, "net1"); err != nil {
		t.Fatal(err)
	}
	if len(calls) != 5 {
		t.Errorf("calls %v", calls)
	}
}

func TestClientCreateRefusesMissingLimits(t *testing.T) {
	c, _ := fakeEngine(t, func(http.ResponseWriter, *http.Request) { t.Error("daemon must not be called") })
	_, err := c.Create(t.Context(), "n", CreateConfig{Image: "i"})
	if reasonOf(t, err) != ReasonLimitsUnsupported {
		t.Fatalf("err = %v", err)
	}
}

func TestClientCreateLimitsUnsupported(t *testing.T) {
	cfg := CreateConfig{Image: "i", HostConfig: HostConfig{Memory: 1 << 28, MemorySwap: 1 << 28, PidsLimit: 1, NetworkMode: "op-wl-c1"}}
	removed := false
	c, _ := fakeEngine(t, func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/v1.41/containers/create" && !removed:
			w.WriteHeader(201)
			_, _ = io.WriteString(w, `{"Id":"w1","Warnings":["Your kernel does not support swap limit capabilities or the cgroup is not mounted. Memory limited without swap."]}`)
		case r.Method == http.MethodDelete && r.URL.Path == "/v1.41/containers/w1":
			removed = true
			w.WriteHeader(204)
		}
	})
	_, err := c.Create(t.Context(), "n", cfg)
	if reasonOf(t, err) != ReasonLimitsUnsupported || !removed || strings.Contains(err.Error(), "cleanup") {
		t.Fatalf("warning case: err %v removed %v", err, removed)
	}
	c2, _ := fakeEngine(t, func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(500)
		_, _ = io.WriteString(w, `{"message":"NanoCPUs can not be set, as your kernel does not support CPU CFS scheduler"}`)
	})
	_, err = c2.Create(t.Context(), "n", cfg)
	if reasonOf(t, err) != ReasonLimitsUnsupported || strings.Contains(err.Error(), "NanoCPUs") {
		t.Fatalf("error case: %v", err)
	}
}

func TestClientStopRemoveListNotFound(t *testing.T) {
	var stopT string
	c, _ := fakeEngine(t, func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/v1.41/containers/a/stop":
			stopT = r.URL.Query().Get("t")
			w.WriteHeader(304)
		case r.Method == http.MethodPost && r.URL.Path == "/v1.41/containers/a/kill":
			w.WriteHeader(204)
		case r.Method == http.MethodPost && r.URL.Path == "/v1.41/containers/exited/kill":
			w.WriteHeader(409)
		case r.Method == http.MethodDelete && r.URL.Path == "/v1.41/containers/a":
			if r.URL.Query().Get("force") != "true" {
				t.Error("remove must force")
			}
			w.WriteHeader(204)
		case r.URL.Path == "/v1.41/containers/json":
			if r.URL.Query().Get("all") != "true" || !strings.Contains(r.URL.Query().Get("filters"), `"op.workload=1"`) {
				t.Errorf("query %v", r.URL.Query())
			}
			_, _ = io.WriteString(w, `[{"Id":"a","Names":["/op-wl-c1"],"Image":"i","State":"exited","Labels":{"op.workload.container":"c1"}}]`)
		default:
			w.WriteHeader(404)
			_, _ = io.WriteString(w, `{"message":"No such container: zzz"}`)
		}
	})
	ctx := t.Context()
	if err := c.Stop(ctx, "a", 7*time.Second); err != nil || stopT != "7" {
		t.Fatalf("stop %v t=%q", err, stopT)
	}
	if err := c.Kill(ctx, "a"); err != nil {
		t.Fatalf("kill: %v", err)
	}
	if err := c.Kill(ctx, "exited"); err != nil {
		t.Fatalf("kill of a stopped container: %v", err)
	}
	if err := c.Kill(ctx, "zzz"); ReasonOf(err) != ReasonNotFound {
		t.Fatalf("kill of a missing container: %v", err)
	}
	if err := c.Remove(ctx, "a"); err != nil {
		t.Fatal(err)
	}
	l, err := c.ListLabelled(ctx, "op.workload=1")
	if err != nil || len(l) != 1 || l[0].ID != "a" || l[0].State != "exited" || l[0].Labels["op.workload.container"] != "c1" {
		t.Fatalf("list %+v %v", l, err)
	}
	err = c.Remove(ctx, "zzz")
	if reasonOf(t, err) != ReasonNotFound {
		t.Fatalf("err = %v", err)
	}
	if _, err := c.Inspect(ctx, "zzz"); reasonOf(t, err) != ReasonNotFound {
		t.Fatalf("inspect err = %v", err)
	}
	if err := c.RemoveImage(ctx, "i@sha256:abc"); reasonOf(t, err) != ReasonNotFound {
		t.Fatalf("rmi err = %v", err)
	}
}

func TestClientNoAccessReason(t *testing.T) {
	if os.Getuid() == 0 {
		t.Skip("root bypasses socket permissions")
	}
	c, sock := fakeEngine(t, func(http.ResponseWriter, *http.Request) {})
	if err := os.Chmod(sock, 0); err != nil {
		t.Fatal(err)
	}
	_, err := c.Inspect(t.Context(), "a")
	if reasonOf(t, err) != ReasonNoAccess {
		t.Fatalf("err = %v", err)
	}
}

func TestClientUnreachableReason(t *testing.T) {
	dir, _ := os.MkdirTemp("", "wl")
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	c := New(dir+"/none.sock", func(ctx context.Context, n, a string) (net.Conn, error) {
		var d net.Dialer
		return d.DialContext(ctx, n, a)
	})
	if reasonOf(t, c.Start(t.Context(), "a")) != ReasonUnreachable {
		t.Fatal("want docker_unreachable")
	}
	c2 := New("/x", func(context.Context, string, string) (net.Conn, error) { return nil, &net.OpError{Err: syscall.EPERM} })
	if reasonOf(t, c2.Start(t.Context(), "a")) != ReasonNoAccess {
		t.Fatal("want docker_no_access")
	}
}

func TestClientErrorsCarryNoDaemonText(t *testing.T) {
	c, sock := fakeEngine(t, func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(500)
		_, _ = io.WriteString(w, `{"message":"boom TOPSECRET-DAEMON-TEXT"}`)
	})
	ctx := t.Context()
	_, err1 := c.Inspect(ctx, "a")
	err2 := c.Start(ctx, "a")
	err3 := c.Stop(ctx, "a", time.Second)
	_, err4 := c.CreateNetwork(ctx, "n", nil)
	for i, err := range []error{err1, err2, err3, err4} {
		if err == nil {
			t.Fatalf("%d: expected error", i)
		}
		if strings.Contains(err.Error(), "TOPSECRET") || strings.Contains(err.Error(), sock) {
			t.Errorf("%d: leaked: %v", i, err)
		}
	}
}

func TestClientRefusesRedirects(t *testing.T) {
	c, _ := fakeEngine(t, func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "/elsewhere", http.StatusFound)
	})
	if err := c.Start(t.Context(), "a"); err == nil {
		t.Fatal("redirect must be an error")
	}
}

func frame(stream byte, s string) []byte {
	h := make([]byte, 8)
	h[0] = stream
	binary.BigEndian.PutUint32(h[4:], uint32(len(s)))
	return append(h, s...)
}

func TestDemuxSplitsStreams(t *testing.T) {
	var buf bytes.Buffer
	buf.Write(frame(1, "out1\n"))
	buf.Write(frame(2, "err1\n"))
	buf.Write(frame(1, "out2\n"))
	var got []string
	err := Demux(&buf, func(stream string, b []byte) { got = append(got, stream+":"+string(b)) })
	if err != nil {
		t.Fatal(err)
	}
	want := []string{"stdout:out1\n", "stderr:err1\n", "stdout:out2\n"}
	if strings.Join(got, "|") != strings.Join(want, "|") {
		t.Errorf("got %v", got)
	}
	// Truncated frame is an error; oversize frame is refused.
	if err := Demux(bytes.NewReader(frame(1, "abcdef")[:11]), func(string, []byte) {}); err == nil {
		t.Error("truncated frame must error")
	}
	big := make([]byte, 8)
	big[0] = 1
	binary.BigEndian.PutUint32(big[4:], 1<<30)
	if err := Demux(bytes.NewReader(big), func(string, []byte) {}); err == nil {
		t.Error("oversize frame must error")
	}
}

func TestClientLogs(t *testing.T) {
	c, _ := fakeEngine(t, func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		if q.Get("stdout") != "1" || q.Get("stderr") != "1" || q.Get("follow") != "1" || q.Get("since") == "" {
			t.Errorf("query %v", q)
		}
		_, _ = w.Write(frame(1, "hello\n"))
	})
	rc, err := c.Logs(t.Context(), "a", time.Unix(1700000000, 0), true)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = rc.Close() }()
	var got string
	if err := Demux(rc, func(s string, b []byte) { got += s + ":" + string(b) }); err != nil || got != "stdout:hello\n" {
		t.Fatalf("%q %v", got, err)
	}
}

func TestStatsParsesCPU(t *testing.T) {
	c, _ := fakeEngine(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("stream") != "false" {
			t.Errorf("query %v", r.URL.Query())
		}
		_, _ = io.WriteString(w, `{"cpu_stats":{"cpu_usage":{"total_usage":123456789}},
		"memory_stats":{"usage":10000,"stats":{"inactive_file":4000}}}`)
	})
	s, err := c.Stats(t.Context(), "a")
	if err != nil || s.CPUTotalNanos != 123456789 || s.MemoryBytes != 6000 {
		t.Fatalf("%+v %v", s, err)
	}
}

func TestClientPullRejectsBadRegistryAuth(t *testing.T) {
	c, _ := fakeEngine(t, func(http.ResponseWriter, *http.Request) { t.Error("daemon must not be called") })
	for _, a := range []string{`"x"`, `x`, `[]`, `{}`, `{"username":"","password":"p"}`, `null`} {
		if err := c.Pull(t.Context(), "i@sha256:abc", a); reasonOf(t, err) != ReasonImagePullFailed {
			t.Errorf("auth %q: err = %v", a, err)
		}
	}
}

func TestClientPullOversizeLine(t *testing.T) {
	c, _ := fakeEngine(t, func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, `{"status":"`)
		chunk := strings.Repeat("a", 64<<10)
		for range 20 { // 1.25 MiB without a newline
			if _, err := io.WriteString(w, chunk); err != nil {
				return
			}
		}
		_, _ = io.WriteString(w, "\"}\n")
	})
	if err := c.Pull(t.Context(), "i@sha256:abc", ""); reasonOf(t, err) != ReasonImagePullFailed {
		t.Fatalf("err = %v", err)
	}
}

func TestClientStartLimitsAndNetworkCreateNotMapped(t *testing.T) {
	c, _ := fakeEngine(t, func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(500)
		_, _ = io.WriteString(w, `{"message":"failed to write to cgroup memory.max: not supported"}`)
	})
	if err := c.Start(t.Context(), "a"); reasonOf(t, err) != ReasonLimitsUnsupported {
		t.Fatalf("start err = %v", err)
	}
	if _, err := c.CreateNetwork(t.Context(), "n", nil); reasonOf(t, err) != ReasonDaemonError {
		t.Fatalf("network err = %v", err)
	}
}

func TestClientCreateRefusesForeignNetworks(t *testing.T) {
	c, _ := fakeEngine(t, func(http.ResponseWriter, *http.Request) { t.Error("daemon must not be called") })
	for _, n := range []string{"", "host", "none", "bridge", "container:abc", "op-wl-"} {
		cfg := CreateConfig{Image: "i", HostConfig: HostConfig{Memory: 1, MemorySwap: 1, PidsLimit: 1, NetworkMode: n}}
		if _, err := c.Create(t.Context(), "n", cfg); reasonOf(t, err) != ReasonDaemonError {
			t.Errorf("network %q: err = %v", n, err)
		}
	}
}

func TestClientCreateRefusesNonBindMounts(t *testing.T) {
	c, _ := fakeEngine(t, func(http.ResponseWriter, *http.Request) { t.Error("daemon must not be called") })
	for name, m := range map[string]Mount{
		"volume":          {Type: "volume", Source: "data", Target: "/data"},
		"tmpfs":           {Type: "tmpfs", Target: "/tmp/x"},
		"relative target": {Type: MountTypeBind, Source: "/srv/w", Target: "workspace"},
		"relative source": {Type: MountTypeBind, Source: "w", Target: "/workspace"},
	} {
		cfg := CreateConfig{Image: "i", HostConfig: HostConfig{Memory: 1, MemorySwap: 1, PidsLimit: 1, NetworkMode: "op-wl-c1", Mounts: []Mount{m}}}
		if _, err := c.Create(t.Context(), "n", cfg); reasonOf(t, err) != ReasonDaemonError {
			t.Errorf("%s: err = %v", name, err)
		}
	}
}

func TestClientCreateSendsBindMounts(t *testing.T) {
	var body map[string]any
	c, _ := fakeEngine(t, func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewDecoder(r.Body).Decode(&body)
		w.WriteHeader(201)
		_, _ = io.WriteString(w, `{"Id":"m1","Warnings":[]}`)
	})
	cfg := CreateConfig{Image: "i", HostConfig: HostConfig{
		Memory: 1, MemorySwap: 1, PidsLimit: 1, NetworkMode: "op-wl-c1",
		Mounts: []Mount{{Type: MountTypeBind, Source: "/srv/w/i/far_1/work", Target: "/workspace/me", ReadOnly: true}},
	}}
	if _, err := c.Create(t.Context(), "n", cfg); err != nil {
		t.Fatal(err)
	}
	hc, _ := body["HostConfig"].(map[string]any)
	mounts, _ := hc["Mounts"].([]any)
	if len(mounts) != 1 {
		t.Fatalf("HostConfig = %v", hc)
	}
	m := mounts[0].(map[string]any)
	if m["Type"] != "bind" || m["Source"] != "/srv/w/i/far_1/work" || m["Target"] != "/workspace/me" || m["ReadOnly"] != true {
		t.Errorf("mount = %v", m)
	}
	for _, k := range []string{"Binds", "Volumes", "Tmpfs"} {
		if _, ok := hc[k]; ok {
			t.Errorf("HostConfig key %s present", k)
		}
	}
}

func TestClientCreateCleanupFailureSurfaced(t *testing.T) {
	cfg := CreateConfig{Image: "i", HostConfig: HostConfig{Memory: 1, MemorySwap: 1, PidsLimit: 1, NetworkMode: "op-wl-c1"}}
	c, _ := fakeEngine(t, func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodDelete {
			w.WriteHeader(500)
			return
		}
		w.WriteHeader(201)
		_, _ = io.WriteString(w, `{"Id":"w1","Warnings":["No swap limit support"]}`)
	})
	_, err := c.Create(t.Context(), "n", cfg)
	var e *Error
	if !errors.As(err, &e) || e.Reason != ReasonLimitsUnsupported || !e.CleanupFailed {
		t.Fatalf("err = %v", err)
	}
}

func TestClientLogsOmitsZeroSince(t *testing.T) {
	c, _ := fakeEngine(t, func(w http.ResponseWriter, r *http.Request) {
		if _, has := r.URL.Query()["since"]; has {
			t.Errorf("since sent: %v", r.URL.Query())
		}
	})
	rc, err := c.Logs(t.Context(), "a", time.Time{}, true)
	if err != nil {
		t.Fatal(err)
	}
	_ = rc.Close()
}

func TestClientPauseUnpause(t *testing.T) {
	var calls []string
	c, _ := fakeEngine(t, func(w http.ResponseWriter, r *http.Request) {
		calls = append(calls, r.Method+" "+r.URL.Path)
		switch r.URL.Path {
		case "/v1.41/containers/a/pause", "/v1.41/containers/a/unpause":
			w.WriteHeader(204)
		case "/v1.41/containers/running/unpause":
			w.WriteHeader(409) // not paused
			_, _ = io.WriteString(w, `{"message":"Container running is not paused"}`)
		case "/v1.41/containers/stopped/pause":
			w.WriteHeader(409)
			_, _ = io.WriteString(w, `{"message":"Container stopped is not running"}`)
		default:
			w.WriteHeader(404)
			_, _ = io.WriteString(w, `{"message":"No such container"}`)
		}
	})
	ctx := t.Context()
	if err := c.Pause(ctx, "a"); err != nil {
		t.Fatalf("pause: %v", err)
	}
	if err := c.Unpause(ctx, "a"); err != nil {
		t.Fatalf("unpause: %v", err)
	}
	if err := c.Unpause(ctx, "running"); err != nil {
		t.Fatalf("unpause of a running container: %v", err)
	}
	if err := c.Pause(ctx, "stopped"); ReasonOf(err) != ReasonDaemonError {
		t.Fatalf("pause of a stopped container: %v", err)
	}
	if err := c.Pause(ctx, "zzz"); ReasonOf(err) != ReasonNotFound {
		t.Fatalf("pause of a missing container: %v", err)
	}
	if calls[0] != "POST /v1.41/containers/a/pause" || calls[1] != "POST /v1.41/containers/a/unpause" {
		t.Fatalf("calls %v", calls)
	}
}

func TestClientExecRunsToItsExitCode(t *testing.T) {
	var created map[string]any
	var started map[string]any
	polls := 0
	c, _ := fakeEngine(t, func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/v1.41/containers/a/exec":
			_ = json.NewDecoder(r.Body).Decode(&created)
			w.WriteHeader(201)
			_, _ = io.WriteString(w, `{"Id":"ex1"}`)
		case r.Method == http.MethodPost && r.URL.Path == "/v1.41/exec/ex1/start":
			_ = json.NewDecoder(r.Body).Decode(&started)
			w.WriteHeader(200)
		case r.Method == http.MethodGet && r.URL.Path == "/v1.41/exec/ex1/json":
			polls++
			if polls < 3 {
				_, _ = io.WriteString(w, `{"Running":true,"ExitCode":0}`)
				return
			}
			_, _ = io.WriteString(w, `{"Running":false,"ExitCode":3}`)
		default:
			w.WriteHeader(404)
			_, _ = io.WriteString(w, `{"message":"No such container"}`)
		}
	})
	prev := execPollEvery
	execPollEvery = time.Millisecond
	t.Cleanup(func() { execPollEvery = prev })
	execID, code, err := c.Exec(t.Context(), "a", []string{"pg_dump", "-f", "/var/lib/data/dump.sql"})
	if err != nil || code != 3 || polls != 3 || execID != "ex1" {
		t.Fatalf("exec = %q %d, %v after %d polls", execID, code, err, polls)
	}
	if running, err := c.ExecRunning(t.Context(), "ex1"); err != nil || running {
		t.Fatalf("ended exec running = %v, %v", running, err)
	}
	if running, err := c.ExecRunning(t.Context(), "gone"); err != nil || running {
		t.Fatalf("unknown exec running = %v, %v", running, err)
	}
	cmd, _ := created["Cmd"].([]any)
	if len(cmd) != 3 || cmd[0] != "pg_dump" || created["AttachStdout"] != false || created["AttachStderr"] != false || created["Tty"] != false {
		t.Fatalf("exec create body %v", created)
	}
	if started["Detach"] != true {
		t.Fatalf("exec start body %v", started)
	}
	if _, _, err := c.Exec(t.Context(), "zzz", []string{"true"}); ReasonOf(err) != ReasonNotFound {
		t.Fatalf("exec in a missing container: %v", err)
	}
	if _, _, err := c.Exec(t.Context(), "a", nil); err == nil {
		t.Fatal("an empty command was sent")
	}
}

// An exec that outlives its context is answered with its id, so the caller
// can tell later whether it still runs.
func TestClientExecTimeoutKeepsTheID(t *testing.T) {
	c, _ := fakeEngine(t, func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/v1.41/containers/a/exec":
			w.WriteHeader(201)
			_, _ = io.WriteString(w, `{"Id":"ex2"}`)
		case r.Method == http.MethodPost && r.URL.Path == "/v1.41/exec/ex2/start":
			w.WriteHeader(200)
		default:
			_, _ = io.WriteString(w, `{"Running":true,"ExitCode":0}`)
		}
	})
	prev := execPollEvery
	execPollEvery = time.Millisecond
	t.Cleanup(func() { execPollEvery = prev })
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Millisecond)
	defer cancel()
	execID, _, err := c.Exec(ctx, "a", []string{"sleep", "inf"})
	if execID != "ex2" || !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("exec = %q, %v", execID, err)
	}
	if running, err := c.ExecRunning(t.Context(), "ex2"); err != nil || !running {
		t.Fatalf("running = %v, %v", running, err)
	}
}

func TestClientInspectReadsTheConfiguredUser(t *testing.T) {
	c, _ := fakeEngine(t, func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, `{"Id":"a","Config":{"Image":"i@sha256:x","User":"999:998"},"State":{"Status":"created"}}`)
	})
	info, err := c.Inspect(t.Context(), "a")
	if err != nil || info.User != "999:998" {
		t.Fatalf("info %+v, %v", info, err)
	}
}

func TestInfoDetectsContainerdStore(t *testing.T) {
	status := `[["Backing Filesystem","extfs"],["Supports d_type","true"]]`
	c, _ := fakeEngine(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1.41/info" {
			w.WriteHeader(404)
			return
		}
		_, _ = io.WriteString(w, `{"Driver":"x","DockerRootDir":"/srv/docker","DriverStatus":`+status+`}`)
	})
	info, err := c.Info(t.Context())
	if err != nil || info.ContainerdStore || info.DockerRootDir != "/srv/docker" {
		t.Fatalf("classic: %+v %v", info, err)
	}
	status = `[["driver-type","io.containerd.snapshotter.v1"]]`
	info, err = c.Info(t.Context())
	if err != nil || !info.ContainerdStore {
		t.Fatalf("containerd: %+v %v", info, err)
	}
	status = `null`
	if info, err = c.Info(t.Context()); err != nil || info.ContainerdStore {
		t.Fatalf("no DriverStatus: %+v %v", info, err)
	}
}

func TestLoadImageStreamsBody(t *testing.T) {
	archive := bytes.Repeat([]byte("tar-bytes "), 100_000) // larger than any pipe buffer
	var got []byte
	var query, ctype string
	answer := func(w http.ResponseWriter) {
		_, _ = io.WriteString(w, `{"stream":"Loaded image: op-images.invalid/a:1\n"}`+"\r\n")
	}
	c, sock := fakeEngine(t, func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != "/v1.41/images/load" {
			w.WriteHeader(404)
			return
		}
		query, ctype = r.URL.RawQuery, r.Header.Get("Content-Type")
		got, _ = io.ReadAll(r.Body)
		answer(w)
	})
	pr, pw := io.Pipe()
	go func() {
		_, err := pw.Write(archive)
		_ = pw.CloseWithError(err)
	}()
	if err := c.LoadImage(t.Context(), pr); err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got, archive) || query != "quiet=1" || ctype != "application/x-tar" {
		t.Fatalf("body %d bytes (want %d), query %q, content type %q", len(got), len(archive), query, ctype)
	}

	// A load can fail behind HTTP 200: the error is only in the stream.
	for name, body := range map[string]string{
		"error":        `{"errorDetail":{"message":"invalid image JSON TOPSECRET /var/lib/docker"},"error":"invalid image JSON TOPSECRET /var/lib/docker"}`,
		"error detail": `{"stream":"x"}` + "\n" + `{"errorDetail":{"message":"TOPSECRET"}}`,
		"not json":     `TOPSECRET`,
	} {
		answer = func(w http.ResponseWriter) { _, _ = io.WriteString(w, body) }
		err := c.LoadImage(t.Context(), bytes.NewReader(archive))
		if ReasonOf(err) != ReasonImageLoadFailed {
			t.Errorf("%s: err = %v", name, err)
		} else if strings.Contains(err.Error(), "TOPSECRET") || strings.Contains(err.Error(), sock) {
			t.Errorf("%s: daemon text leaked: %v", name, err)
		}
	}
	answer = func(w http.ResponseWriter) {
		w.WriteHeader(500)
		_, _ = io.WriteString(w, `{"message":"TOPSECRET"}`)
	}
	if err := c.LoadImage(t.Context(), bytes.NewReader(archive)); ReasonOf(err) != ReasonDaemonError || strings.Contains(err.Error(), "TOPSECRET") {
		t.Errorf("HTTP 500: err = %v", err)
	}
}

func TestLoadImageVersionRefusedIsNotResent(t *testing.T) {
	loads := 0
	c, _ := fakeEngine(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/v1.41/images/load" {
			loads++
			_, _ = io.Copy(io.Discard, r.Body)
			w.WriteHeader(400)
			_, _ = io.WriteString(w, `{"message":"client version 1.41 is too old"}`)
		}
	})
	if err := c.LoadImage(t.Context(), bytes.NewReader([]byte("tar"))); ReasonOf(err) != ReasonDaemonError {
		t.Fatalf("err = %v", err)
	}
	if loads != 1 {
		t.Errorf("%d loads: a streamed body cannot be sent twice", loads)
	}
}

func TestInspectImageNotFound(t *testing.T) {
	c, _ := fakeEngine(t, func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1.41/images/op-images.invalid/classic:1.2.0/json":
			// As Docker 29 answers in the classic store (Task 13 live run).
			_, _ = io.WriteString(w, `{"Id":"sha256:aaa","RepoTags":["op-images.invalid/classic:1.2.0"],"RepoDigests":[],`+
				`"GraphDriver":{"Name":"overlay2","Data":{"MergedDir":"/var/lib/docker/overlay2/x/merged"}}}`)
		case "/v1.41/images/op-images.invalid/containerd:1.2.0/json":
			// As Docker 29 answers in the containerd store.
			_, _ = io.WriteString(w, `{"Id":"sha256:bbb","RepoTags":["op-images.invalid/containerd:1.2.0"],`+
				`"RepoDigests":["op-images.invalid/containerd@sha256:bbb"],"GraphDriver":{"Name":"overlayfs","Data":null}}`)
		case "/v1.41/images/op-images.invalid/pulled:1/json":
			// A classic-store image pulled from a registry: its repo digest
			// is the manifest's, not the ID.
			_, _ = io.WriteString(w, `{"Id":"sha256:ccc","RepoDigests":["r.example/p@sha256:ddd"],"GraphDriver":{"Name":"overlay2","Data":{"UpperDir":"/x"}}}`)
		default:
			w.WriteHeader(404)
			_, _ = io.WriteString(w, `{"message":"No such image: TOPSECRET"}`)
		}
	})
	if _, err := c.InspectImage(t.Context(), "sha256:eee"); ReasonOf(err) != ReasonNotFound || strings.Contains(err.Error(), "TOPSECRET") {
		t.Fatalf("err = %v", err)
	}
	for ref, want := range map[string]ImageInfo{
		"op-images.invalid/classic:1.2.0":    {ID: "sha256:aaa", ConfigDigest: "sha256:aaa"},
		"op-images.invalid/containerd:1.2.0": {ID: "sha256:bbb"},
		"op-images.invalid/pulled:1":         {ID: "sha256:ccc", ConfigDigest: "sha256:ccc"},
	} {
		got, err := c.InspectImage(t.Context(), ref)
		if err != nil || got.ID != want.ID || got.ConfigDigest != want.ConfigDigest {
			t.Errorf("%s: %+v %v, want %+v", ref, got, err, want)
		}
	}
}

// TestLoadImageLogsNoDaemonText: a failed load logs its HTTP status and a
// reason class, never the daemon's words (which can carry paths).
func TestLoadImageLogsNoDaemonText(t *testing.T) {
	var buf bytes.Buffer
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&buf, nil)))
	t.Cleanup(func() { slog.SetDefault(prev) })
	body := ""
	status := http.StatusOK
	c, _ := fakeEngine(t, func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		w.WriteHeader(status)
		_, _ = io.WriteString(w, body)
	})
	for _, tc := range []struct {
		status int
		body   string
		reason string
	}{
		{200, `{"error":"open /var/lib/docker/tmp/TOPSECRET: no such file","errorDetail":{"message":"open /var/lib/docker/tmp/TOPSECRET"}}`, "reason=stream_error"},
		{200, `TOPSECRET /var/lib/docker`, "reason=stream_unreadable"},
		{500, `{"message":"TOPSECRET /var/lib/docker"}`, "reason=http_error"},
	} {
		buf.Reset()
		status, body = tc.status, tc.body
		if err := c.LoadImage(t.Context(), bytes.NewReader([]byte("tar"))); err == nil {
			t.Fatalf("%s: no error", tc.reason)
		}
		out := buf.String()
		if strings.Contains(out, "TOPSECRET") || strings.Contains(out, "/var/lib/docker") {
			t.Errorf("the log carries daemon text: %s", out)
		}
		if !strings.Contains(out, tc.reason) || !strings.Contains(out, "http_status="+strconv.Itoa(tc.status)) {
			t.Errorf("log %q, want %s and the status", out, tc.reason)
		}
	}
}
