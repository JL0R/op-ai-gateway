package workload

import (
	"context"
	"io/fs"
	"net"
	"net/http"
	"op-ai-server-agent/internal/sample"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"unicode/utf8"
)

// serve starts a Docker-API stand-in on a short unix socket path.
func serve(t *testing.T, h http.Handler) string {
	t.Helper()
	dir, err := os.MkdirTemp("/tmp", "wl")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	sock := filepath.Join(dir, "d.sock")
	l, err := net.Listen("unix", sock)
	if err != nil {
		t.Fatal(err)
	}
	srv := &http.Server{Handler: h}
	go func() { _ = srv.Serve(l) }()
	t.Cleanup(func() { _ = srv.Close() })
	return sock
}

func dockerOnly(sock string) Options {
	return Options{AllowDocker: true, DockerSocket: sock, GOOS: "linux", GOARCH: "amd64"}
}

func noSlash(t *testing.T, c *sample.WorkloadKindCaps) {
	t.Helper()
	if strings.Contains(c.Reason, "/") {
		t.Fatalf("reason %q contains a slash", c.Reason)
	}
}

func TestDockerUsable(t *testing.T) {
	sock := serve(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/version":
			_, _ = w.Write([]byte(`{"Version":"27.3.1"}`))
		case "/info":
			_, _ = w.Write([]byte(`{"SecurityOptions":["name=seccomp","name=rootless"]}`))
		default:
			http.NotFound(w, r)
		}
	}))
	c := New(dockerOnly(sock)).Caps(context.Background())
	d := c.Docker
	if !d.Allowed || !d.Available || d.Version != "27.3.1" || !d.Rootless || d.Reason != "" {
		t.Fatalf("docker = %+v", d)
	}
	if c.Native.Reason != "not_allowed" || c.QEMU.Reason != "not_allowed" {
		t.Fatalf("other kinds = %+v %+v", c.Native, c.QEMU)
	}
}

// An engine whose API range the agent's Docker client cannot speak is
// reachable but not usable: the kind says so, with the engine's version.
func TestDockerAPIVersionUnsupported(t *testing.T) {
	for _, tc := range []struct {
		name, body string
		available  bool
		reason     string
	}{
		{"engine minimum above its own maximum", `{"Version":"30.0.0","ApiVersion":"1.44","MinAPIVersion":"1.50"}`, false, "docker_api_unsupported"},
		{"engine older than the client", `{"Version":"19.03.0","ApiVersion":"1.40","MinAPIVersion":"1.12"}`, false, "docker_api_unsupported"},
		{"engine in range", `{"Version":"28.5.0","ApiVersion":"1.51","MinAPIVersion":"1.24"}`, true, ""},
		{"engine minimum raised above 1.41", `{"Version":"29.1.0","ApiVersion":"1.52","MinAPIVersion":"1.44"}`, true, ""},
		{"no API version reported", `{"Version":"27.3.1"}`, true, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			sock := serve(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path == "/version" {
					_, _ = w.Write([]byte(tc.body))
					return
				}
				http.NotFound(w, r)
			}))
			d := New(dockerOnly(sock)).Caps(context.Background()).Docker
			if d.Available != tc.available || d.Reason != tc.reason || d.Version == "" {
				t.Fatalf("docker = %+v", d)
			}
		})
	}
}

func TestDockerNoAccess(t *testing.T) {
	o := dockerOnly("/var/run/docker.sock")
	o.Stat = func(string) (fs.FileInfo, error) { return nil, nil }
	o.Dial = func(context.Context, string, string) (net.Conn, error) {
		return nil, &net.OpError{Op: "dial", Net: "unix", Err: os.NewSyscallError("connect", syscall.EACCES)}
	}
	d := New(o).Caps(context.Background()).Docker
	if d.Available || d.Reason != "docker_no_access" {
		t.Fatalf("docker = %+v", d)
	}
	noSlash(t, d)
}

func TestDockerSocketMissing(t *testing.T) {
	d := New(dockerOnly("/nonexistent/docker.sock")).Caps(context.Background()).Docker
	if d.Available || d.Reason != "docker_socket_missing" {
		t.Fatalf("docker = %+v", d)
	}
	noSlash(t, d)
}

func TestDockerUnreachable(t *testing.T) {
	sock := serve(t, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		http.Error(w, "boom", http.StatusInternalServerError)
	}))
	d := New(dockerOnly(sock)).Caps(context.Background()).Docker
	if d.Available || d.Reason != "docker_unreachable" {
		t.Fatalf("docker = %+v", d)
	}
	noSlash(t, d)
}

// TestDockerRefusedDial: a socket file that exists but whose daemon is gone
// (connect ECONNREFUSED, wrapped the way net.Dial returns it) is unreachable.
func TestDockerRefusedDial(t *testing.T) {
	o := dockerOnly("/run/docker.sock")
	o.Stat = func(string) (os.FileInfo, error) { return nil, nil }
	o.Dial = func(context.Context, string, string) (net.Conn, error) {
		return nil, &net.OpError{Op: "dial", Net: "unix", Err: os.NewSyscallError("connect", syscall.ECONNREFUSED)}
	}
	d := New(o).Caps(context.Background()).Docker
	if d.Available || d.Reason != "docker_unreachable" || !d.Allowed {
		t.Fatalf("docker = %+v", d)
	}
	noSlash(t, d)
}

func TestDockerWindowsUnsupported(t *testing.T) {
	o := dockerOnly("/x")
	o.GOOS = "windows"
	d := New(o).Caps(context.Background()).Docker
	if d.Available || d.Reason != "unsupported_os" || !d.Allowed {
		t.Fatalf("docker = %+v", d)
	}
}

func TestSanitizeVersion(t *testing.T) {
	// 70 two-byte runes: cut on a rune boundary at 64 runes, still valid UTF-8.
	long := strings.Repeat("é", 70)
	if got := sanitizeVersion(long); got != strings.Repeat("é", 64) || !utf8.ValidString(got) {
		t.Fatalf("long = %q (%d runes), want 64 whole runes", got, utf8.RuneCountInString(got))
	}
	// Control characters are dropped, printable text is kept.
	if got := sanitizeVersion("27.3\x00.1\n\x1b[0m"); got != "27.3.1[0m" {
		t.Fatalf("control = %q, want %q", got, "27.3.1[0m")
	}
	if got := sanitizeVersion("27.3.1"); got != "27.3.1" {
		t.Fatalf("plain = %q", got)
	}
}
