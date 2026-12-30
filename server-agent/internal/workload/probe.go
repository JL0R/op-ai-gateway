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
	// ends below 1.41, the agent's Docker client's floor
	// (docker.NegotiateAPIVersion).
	ReasonDockerAPIUnsupported = docker.ReasonAPIVersionUnsupported
	ReasonKVMMissing           = "kvm_missing"
	ReasonKVMNoAccess          = "kvm_no_access"
	ReasonQEMUBinaryMissing    = "qemu_binary_missing"

	// Reasons of the vm kind (qemu with the VM isolation runtime).
	ReasonMachineUnsupported = "machine_unsupported"
	ReasonVhostVsockMissing  = "vhost_vsock_missing"
	ReasonVhostVsockNoAccess = "vhost_vsock_no_access"
	ReasonVirtiofsdMissing   = "virtiofsd_missing"
	ReasonPasstMissing       = "passt_missing"
	ReasonGuestMissing       = "guest_missing"
	ReasonGuestMismatch      = "guest_mismatch"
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
	// Run runs `<bin> <args...>` with a timeout and returns its stdout.
	Run func(ctx context.Context, bin string, args ...string) (string, error)
	// GuestCheck reports why the guest bundle is unusable: "" = usable, else
	// a reason code. Nil means no bundle (guest_missing).
	GuestCheck func(ctx context.Context) string
	// RequireVM reports the local "containers only in VMs" policy in the caps.
	RequireVM bool
	Now       func() time.Time
}

// VMHost holds the tools the probe resolved for the vm kind. Arch is the
// QEMU/kernel vocabulary (x86_64 or aarch64); it selects machine and console.
// The guest bundle uses GOARCH (amd64/arm64) instead.
type VMHost struct{ QEMU, Virtiofsd, Passt, Machine, Arch string }

// Prober computes and caches the workload capabilities.
type Prober struct {
	o Options

	mu   sync.Mutex
	caps *sample.WorkloadCaps
	host VMHost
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
	if o.Run == nil {
		o.Run = runCommand
	}
	if o.Now == nil {
		o.Now = time.Now
	}
	return &Prober{o: o}
}

func runVersion(ctx context.Context, bin string) (string, error) {
	return runCommand(ctx, bin, "--version")
}

func runCommand(ctx context.Context, bin string, args ...string) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, bin, args...)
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
	caps, _ := p.cached(ctx)
	return caps
}

// cached is Caps with the resolved tools of the same probe, read under one
// lock so a refresh cannot pair one probe's caps with another's tools.
func (p *Prober) cached(ctx context.Context) (*sample.WorkloadCaps, VMHost) {
	if !p.o.AllowNative && !p.o.AllowDocker && !p.o.AllowQEMU {
		return nil, VMHost{}
	}
	p.mu.Lock()
	if !p.have {
		p.mu.Unlock()
		caps, host := p.probe(ctx)
		p.mu.Lock()
		defer p.mu.Unlock()
		if !p.have {
			p.caps, p.host, p.at, p.have = caps, host, p.o.Now(), true
		}
		return p.caps, p.host
	}
	defer p.mu.Unlock()
	if !p.busy && p.o.Now().Sub(p.at) >= cacheTTL {
		p.busy = true
		go p.refresh()
	}
	return p.caps, p.host
}

func (p *Prober) refresh() {
	caps, host := p.probe(context.Background())
	p.mu.Lock()
	p.caps, p.host, p.at, p.busy = caps, host, p.o.Now(), false
	p.mu.Unlock()
}

// VMHost returns the cached probe's resolved tools and the QEMU kind reason:
// "" when the vm kind is usable, not_allowed without the opt-in.
func (p *Prober) VMHost(ctx context.Context) (VMHost, string) {
	caps, host := p.cached(ctx)
	if caps == nil || caps.QEMU == nil {
		return VMHost{}, ReasonNotAllowed
	}
	return host, caps.QEMU.Reason
}

func (p *Prober) probe(ctx context.Context) (*sample.WorkloadCaps, VMHost) {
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
	var host VMHost
	if p.o.AllowQEMU {
		c.QEMU, host = p.probeQEMU(ctx)
	}
	c.RequireVM = p.o.RequireVM
	return c, host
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
