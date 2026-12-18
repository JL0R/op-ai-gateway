package workload

import (
	"context"
	"io"
	"io/fs"
	"net"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestCapsNilWithoutOptIn(t *testing.T) {
	if c := New(Options{GOOS: "linux"}).Caps(context.Background()); c != nil {
		t.Fatalf("caps = %+v, want nil", c)
	}
}

func TestNativeAvailableWhenAllowed(t *testing.T) {
	c := New(Options{AllowNative: true, GOOS: "windows"}).Caps(context.Background())
	if !c.Native.Allowed || !c.Native.Available || c.Native.Reason != "" {
		t.Fatalf("native = %+v", c.Native)
	}
	if c.Docker == nil || c.QEMU == nil {
		t.Fatal("all three kinds must be present")
	}
}

func TestNotAllowedKindIsNotProbed(t *testing.T) {
	boom := func() { panic("probed a kind that is not allowed") }
	o := Options{
		AllowNative: true, GOOS: "linux", GOARCH: "amd64",
		Dial:     func(context.Context, string, string) (net.Conn, error) { boom(); return nil, nil },
		Stat:     func(string) (fs.FileInfo, error) { boom(); return nil, nil },
		OpenRW:   func(string) (io.Closer, error) { boom(); return nil, nil },
		LookPath: func(string) (string, error) { boom(); return "", nil },
		Version:  func(context.Context, string) (string, error) { boom(); return "", nil },
	}
	c := New(o).Caps(context.Background())
	if c.Docker.Allowed || c.Docker.Available || c.Docker.Reason != "not_allowed" || c.QEMU.Reason != "not_allowed" {
		t.Fatalf("caps = %+v %+v", c.Docker, c.QEMU)
	}
}

func TestCapsCachedFiveMinutes(t *testing.T) {
	var mu sync.Mutex
	now := time.Unix(1000, 0)
	var stats atomic.Int32
	o := Options{
		AllowDocker: true, DockerSocket: "/x", GOOS: "linux",
		Now: func() time.Time { mu.Lock(); defer mu.Unlock(); return now },
		Stat: func(string) (fs.FileInfo, error) {
			stats.Add(1)
			return nil, fs.ErrNotExist
		},
	}
	p := New(o)
	first := p.Caps(context.Background())
	if stats.Load() != 1 || first.Docker.Reason != "docker_socket_missing" {
		t.Fatalf("stats=%d caps=%+v", stats.Load(), first.Docker)
	}
	mu.Lock()
	now = now.Add(4 * time.Minute)
	mu.Unlock()
	if p.Caps(context.Background()) != first || stats.Load() != 1 {
		t.Fatal("a read within five minutes must not probe")
	}
	mu.Lock()
	now = now.Add(2 * time.Minute)
	mu.Unlock()
	stale := p.Caps(context.Background())
	if stale != first {
		t.Fatal("a stale read returns the cached value")
	}
	p.Caps(context.Background()) // second stale read must not start a second refresh
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		p.mu.Lock()
		done := !p.busy && p.caps != first
		p.mu.Unlock()
		if done {
			break
		}
		time.Sleep(5 * time.Millisecond)
	}
	if n := stats.Load(); n != 2 {
		t.Fatalf("probes = %d, want exactly one background refresh", n)
	}
	if p.Caps(context.Background()) == first {
		t.Fatal("cache not replaced by the refresh")
	}
}

func TestResolveDockerSocket(t *testing.T) {
	env := func(v string) func(string) string {
		return func(k string) string {
			if k == "DOCKER_HOST" {
				return v
			}
			return ""
		}
	}
	cases := []struct{ setting, host, want string }{
		{"/s/docker.sock", "unix:///run/user/1000/docker.sock", "/s/docker.sock"},
		{"", "unix:///run/user/1000/docker.sock", "/run/user/1000/docker.sock"},
		{"", "tcp://10.0.0.1:2375", "/var/run/docker.sock"},
		{"", "", "/var/run/docker.sock"},
	}
	for _, c := range cases {
		if got := ResolveDockerSocket(c.setting, env(c.host)); got != c.want {
			t.Errorf("(%q,%q) = %q, want %q", c.setting, c.host, got, c.want)
		}
	}
}
