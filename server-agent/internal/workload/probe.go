// Package workload probes which workload kinds (native, Docker, QEMU virtual
// machines) this host may run (local opt-in) and can run (Docker reachable,
// KVM usable, QEMU binary present). The result feeds the sample's workload
// block; reasons are stable codes, never paths or raw error text.
package workload

import (
	"context"
	"io"
	"io/fs"
	"net"
	"op-ai-server-agent/internal/sample"
	"op-ai-server-agent/internal/wlrt/docker"
	"os"
	"os/exec"
	"strings"
	"sync"
	"time"
)

// Reason codes reported when a kind is not available.
const (
	ReasonNotAllowed          = "not_allowed"
	ReasonUnsupportedOS       = "unsupported_os"
	ReasonDockerSocketMissing = "docker_socket_missing"
	ReasonDockerNoAccess      = "docker_no_access"
	ReasonDockerUnreachable   = "docker_unreachable"
	// ReasonDockerAPIUnsupported: Docker answers, but its Engine API range
	// does not overlap the agent's Docker client's (docker.NegotiateAPIVersion).
	ReasonDockerAPIUnsupported = docker.ReasonAPIVersionUnsupported
	ReasonKVMMissing           = "kvm_missing"
	ReasonKVMNoAccess          = "kvm_no_access"
	ReasonQEMUBinaryMissing    = "qemu_binary_missing"
)

// cacheTTL is how long a probe result stays fresh.
const cacheTTL = 5 * time.Minute

// Options configures a Prober. Unset functions get real defaults.
type Options struct {
	AllowNative, AllowDocker, AllowQEMU bool
	// DockerSocket is the resolved socket path (see ResolveDockerSocket).
	DockerSocket string
	GOOS, GOARCH string
	Getenv       func(string) string
	Dial         func(ctx context.Context, network, addr string) (net.Conn, error)
	Stat         func(string) (fs.FileInfo, error)
	OpenRW       func(string) (io.Closer, error)
	LookPath     func(string) (string, error)
	// Version runs `<bin> --version` with a timeout and returns its output.
	Version func(ctx context.Context, bin string) (string, error)
	Now     func() time.Time
}

// Prober computes and caches the workload capabilities.
type Prober struct {
	o Options

	mu   sync.Mutex
	caps *sample.WorkloadCaps
	at   time.Time
	have bool
	busy bool
}

// New builds a Prober, filling unset functions with real implementations.
func New(o Options) *Prober {
	if o.Getenv == nil {
		o.Getenv = os.Getenv
	}
	if o.Dial == nil {
		o.Dial = func(ctx context.Context, network, addr string) (net.Conn, error) {
			var d net.Dialer
			return d.DialContext(ctx, network, addr)
		}
	}
	if o.Stat == nil {
		o.Stat = os.Stat
	}
	if o.OpenRW == nil {
		o.OpenRW = func(p string) (io.Closer, error) { return os.OpenFile(p, os.O_RDWR, 0) }
	}
	if o.LookPath == nil {
		o.LookPath = exec.LookPath
	}
	if o.Version == nil {
		o.Version = runVersion
	}
	if o.Now == nil {
		o.Now = time.Now
	}
	return &Prober{o: o}
}

func runVersion(ctx context.Context, bin string) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, bin, "--version")
	// A child that keeps stdout open past the kill must not outlive the
	// timeout: Wait gives up on the pipe after WaitDelay.
	cmd.WaitDelay = time.Second
	out, err := cmd.Output()
	return string(out), err
}

// Caps returns the workload capabilities, nil when no opt-in is set. The first
// call probes synchronously; later calls return the cached value and, once it
// is older than five minutes, start one background refresh.
func (p *Prober) Caps(ctx context.Context) *sample.WorkloadCaps {
	if !p.o.AllowNative && !p.o.AllowDocker && !p.o.AllowQEMU {
		return nil
	}
	p.mu.Lock()
	if !p.have {
		p.mu.Unlock()
		caps := p.probe(ctx)
		p.mu.Lock()
		defer p.mu.Unlock()
		if !p.have {
			p.caps, p.at, p.have = caps, p.o.Now(), true
		}
		return p.caps
	}
	defer p.mu.Unlock()
	if !p.busy && p.o.Now().Sub(p.at) >= cacheTTL {
		p.busy = true
		go p.refresh()
	}
	return p.caps
}

func (p *Prober) refresh() {
	caps := p.probe(context.Background())
	p.mu.Lock()
	p.caps, p.at, p.busy = caps, p.o.Now(), false
	p.mu.Unlock()
}

func (p *Prober) probe(ctx context.Context) *sample.WorkloadCaps {
	notAllowed := func() *sample.WorkloadKindCaps {
		return &sample.WorkloadKindCaps{Reason: ReasonNotAllowed}
	}
	c := &sample.WorkloadCaps{Native: notAllowed(), Docker: notAllowed(), QEMU: notAllowed()}
	if p.o.AllowNative {
		c.Native = &sample.WorkloadKindCaps{Allowed: true, Available: true}
	}
	if p.o.AllowDocker {
		c.Docker = p.probeDocker(ctx)
	}
	if p.o.AllowQEMU {
		c.QEMU = p.probeQEMU(ctx)
	}
	return c
}

// ResolveDockerSocket returns the socket path: the setting, else a unix://
// DOCKER_HOST, else /var/run/docker.sock.
func ResolveDockerSocket(setting string, getenv func(string) string) string {
	if setting != "" {
		return setting
	}
	if getenv != nil {
		if h := strings.TrimSpace(getenv("DOCKER_HOST")); strings.HasPrefix(h, "unix://") {
			if p := strings.TrimPrefix(h, "unix://"); p != "" {
				return p
			}
		}
	}
	return "/var/run/docker.sock"
}
