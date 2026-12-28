// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package wlrt

import (
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"strconv"
	"strings"
	"time"
)

// Isolation kinds of a workload container.
const (
	IsolationContainer = "container"
	IsolationVM        = "vm"
)

// backend is one isolation's instance surface. Docker value types
// (docker.ContainerInfo, Mount, Stats, AttachedStream, CreateConfig,
// ContainerSummary, *docker.Error reasons) are the runtime's carrier types
// for every backend.
type backend interface {
	dockerAPI
	// Kind is IsolationContainer or IsolationVM.
	Kind() string
	// Addr is where instance id serves port: "127.0.0.1:<port>" for a
	// Docker container, "<id>.vsock:<port>" for a VM.
	Addr(id string, port int) string
	// Dial connects to an address Addr answered.
	Dial(ctx context.Context, addr string) (net.Conn, error)
	// Adopts reports whether instances that outlived the agent are adopted
	// at startup (Docker) rather than only swept (VM).
	Adopts() bool
	// Usable is "" when instances can run, else a stable kind reason.
	Usable() string
}

// dockerBackend is the Docker Engine as a backend: containers publish their
// port on loopback and are reached over tcp.
type dockerBackend struct{ dockerAPI }

func (dockerBackend) Kind() string { return IsolationContainer }

func (dockerBackend) Addr(_ string, port int) string { return "127.0.0.1:" + strconv.Itoa(port) }

func (dockerBackend) Dial(ctx context.Context, addr string) (net.Conn, error) {
	var d net.Dialer
	return d.DialContext(ctx, "tcp", addr)
}

func (dockerBackend) Adopts() bool { return true }

func (dockerBackend) Usable() string { return "" }

// errNoVMBackend: a vsock address was dialled on a runtime without a vm
// backend.
var errNoVMBackend = errors.New("wlrt: no vm backend")

// vsockHostSuffix marks the host part of a VM instance's address.
const vsockHostSuffix = ".vsock"

// backendFor is the backend spec's instances run on by its isolation; nil
// when there is none here (no Docker client, no vm backend, an unknown
// isolation). block refuses every spec without one.
func (r *Runtime) backendFor(spec ContainerSpec) backend {
	switch spec.isolation() {
	case IsolationContainer:
		return r.dockerBE
	case IsolationVM:
		return r.vmBackend()
	}
	return nil
}

// backendOf is the backend c's container runs on: the one recorded at its
// start or adoption; a container without one is a Docker container (nil when
// there is no Docker client either).
func (r *Runtime) backendOf(c *ctr) backend {
	if c.be != nil {
		return c.be
	}
	return r.dockerBE
}

// vmBackend is the runtime's vm backend; nil = none.
func (r *Runtime) vmBackend() backend { return r.o.VM }

// dial connects to an instance address: a host ending in ".vsock" through
// the vm backend, anything else over tcp.
func (r *Runtime) dial(ctx context.Context, network, addr string) (net.Conn, error) {
	if host, _, err := net.SplitHostPort(addr); err == nil && strings.HasSuffix(host, vsockHostSuffix) {
		vm := r.vmBackend()
		if vm == nil {
			return nil, errNoVMBackend
		}
		return vm.Dial(ctx, addr)
	}
	var d net.Dialer
	return d.DialContext(ctx, network, addr)
}

// Transport is the round tripper that reaches the runtime's instances (the
// router's reverse proxy): no proxy, every connection through dial.
func (r *Runtime) Transport() http.RoundTripper { return r.transport }

func newInstanceTransport(dial dialFunc) *http.Transport {
	t := http.DefaultTransport.(*http.Transport).Clone()
	t.Proxy = nil
	t.DialContext = dial
	return t
}

// dialFunc dials network/addr (net.Dialer.DialContext's shape).
type dialFunc = func(ctx context.Context, network, addr string) (net.Conn, error)

// healthCheckVia is one readiness probe of addr over dial: HTTP GET path
// answering 2xx when a health path is set, else a connection that the peer
// keeps open (see tcpReady). Each probe uses its own connection.
func healthCheckVia(ctx context.Context, dial dialFunc, addr, path string) bool {
	ctx, cancel := context.WithTimeout(ctx, healthProbeTimeout)
	defer cancel()
	if path == "" {
		return tcpReady(ctx, dial, addr)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://"+addr+path, http.NoBody)
	if err != nil {
		return false
	}
	client := &http.Client{
		Transport: &http.Transport{Proxy: nil, DisableKeepAlives: true, DialContext: dial},
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
	resp, err := client.Do(req)
	if err != nil {
		return false
	}
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 64<<10))
	_ = resp.Body.Close()
	return resp.StatusCode >= 200 && resp.StatusCode < 300
}

// defaultHealthCheck is healthCheckVia over plain tcp.
func defaultHealthCheck(ctx context.Context, addr, path string) bool {
	var d net.Dialer
	return healthCheckVia(ctx, d.DialContext, addr, path)
}

// tcpReady dials addr and then reads for tcpSettle. Docker's port proxy
// accepts on the published port before the app listens and then closes the
// connection (EOF or reset): that is not ready. A connection that stays open
// quietly (read deadline) or sends data is ready.
func tcpReady(ctx context.Context, dial dialFunc, addr string) bool {
	conn, err := dial(ctx, "tcp", addr)
	if err != nil {
		return false
	}
	defer func() { _ = conn.Close() }()
	deadline := time.Now().Add(tcpSettle)
	if dl, ok := ctx.Deadline(); ok && dl.Before(deadline) {
		deadline = dl
	}
	if err := conn.SetReadDeadline(deadline); err != nil {
		return false
	}
	var b [1]byte
	_, err = conn.Read(b[:])
	if err == nil {
		return true
	}
	var ne net.Error
	return errors.As(err, &ne) && ne.Timeout()
}
