// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package wlrt

import (
	"context"
	"errors"
	"io"
	"net"
	"op-ai-server-agent/internal/wlrt/docker"
	"op-ai-server-agent/internal/wlrt/vm"
	"regexp"
	"strconv"
	"strings"
	"time"
)

// Optional backend surfaces the runtime asserts on its vm backend (the
// Docker backend implements none of them).
type (
	// preparing reports the memory of the image preparations in flight,
	// which admission counts like a pending start.
	preparing interface{ PreparingMB() int }
	// closer handles every instance when the agent stops (Close).
	closer interface{ CloseAll(ctx context.Context) }
	// sweeper handles at startup what an earlier agent left; graceful says,
	// per runtime id, whether the leftover is stopped with grace.
	sweeper interface {
		Sweep(ctx context.Context, graceful func(runtimeID string) bool) error
	}
	// imageCollector removes the images no reference in keep names and no
	// created instance uses, also those an earlier agent left.
	imageCollector interface {
		GCImages(ctx context.Context, keep []string) error
	}
)

// vmAPI is the vm.Backend surface the adapter uses (*vm.Backend).
type vmAPI interface {
	Prepare(ctx context.Context, image, auth string) error
	Create(ctx context.Context, s vm.InstanceSpec) (string, error)
	Start(ctx context.Context, id string) error
	Stop(ctx context.Context, id string, grace time.Duration) error
	Kill(ctx context.Context, id string) error
	Remove(ctx context.Context, id string) error
	Inspect(ctx context.Context, id string) (vm.Info, error)
	List(ctx context.Context) ([]vm.Info, error)
	Logs(ctx context.Context, id string, since time.Time, stdout bool) (io.ReadCloser, error)
	Attach(ctx context.Context, id string) (stdin io.WriteCloser, stdout io.Reader, closeFn func() error, err error)
	AttachStderr(ctx context.Context, id string) (io.ReadCloser, error)
	Restart(ctx context.Context, id string, grace time.Duration) error
	Stats(ctx context.Context, id string) (vm.Stats, error)
	RemoveImage(ctx context.Context, ref string) error
	GCImages(ctx context.Context, keep []string) error
	Pause(ctx context.Context, id string) error
	Unpause(ctx context.Context, id string) error
	Exec(ctx context.Context, id string, cmd []string) (execID string, code int, err error)
	ExecRunning(ctx context.Context, execID string) (bool, error)
	Dial(ctx context.Context, addr string) (net.Conn, error)
	Usable() string
	PreparingMB() int
	Sweep(ctx context.Context, graceful func(runtimeID string) bool) error
	CloseAll(ctx context.Context)
}

var _ vmAPI = (*vm.Backend)(nil)

// vmBackend is a vm.Backend as the runtime's vm backend: every dockerAPI
// call maps onto the same-named VM operation, and every error is reduced to
// a stable reason code (*docker.Error), never a message: a VM error can
// carry a path or guest text.
type vmBackend struct{ b vmAPI }

// NewVMBackend is b as the runtime's vm backend (Options.VM).
func NewVMBackend(b *vm.Backend) backend { return &vmBackend{b: b} }

var (
	_ backend        = (*vmBackend)(nil)
	_ preparing      = (*vmBackend)(nil)
	_ closer         = (*vmBackend)(nil)
	_ sweeper        = (*vmBackend)(nil)
	_ imageCollector = (*vmBackend)(nil)
)

// reasonCodeRe is the shape of a reason the gateway accepts.
var reasonCodeRe = regexp.MustCompile(`^[a-z_]{1,64}$`)

// vmErr reduces a VM error to what the runtime may see: a *vm.Error's
// reason as a *docker.Error; a context's end as the bare context error
// (callers tell a deadline from a failure, e.g. an exec that outlived its
// bound); anything else -- an fs or random-source error whose text may
// name a path -- as fallback.
func vmErr(err error, fallback string) error {
	if err == nil {
		return nil
	}
	if ve, ok := errors.AsType[*vm.Error](err); ok {
		if reasonCodeRe.MatchString(ve.Reason) {
			return &docker.Error{Reason: ve.Reason}
		}
		return &docker.Error{Reason: fallback}
	}
	switch {
	case errors.Is(err, context.Canceled):
		return context.Canceled
	case errors.Is(err, context.DeadlineExceeded):
		return context.DeadlineExceeded
	}
	return &docker.Error{Reason: fallback}
}

func (*vmBackend) Kind() string { return IsolationVM }

func (*vmBackend) Addr(id string, port int) string {
	return id + vsockHostSuffix + ":" + strconv.Itoa(port)
}

// Dial returns the guest connection as is (it half-closes: the router's
// proxy relies on CloseWrite).
func (v *vmBackend) Dial(ctx context.Context, addr string) (net.Conn, error) {
	conn, err := v.b.Dial(ctx, addr)
	if err != nil {
		return nil, vmErr(err, vm.ReasonDialFailed)
	}
	return conn, nil
}

func (*vmBackend) Adopts() bool { return false }

func (v *vmBackend) Usable() string { return v.b.Usable() }

func (v *vmBackend) PreparingMB() int { return v.b.PreparingMB() }

func (v *vmBackend) CloseAll(ctx context.Context) { v.b.CloseAll(ctx) }

func (v *vmBackend) Sweep(ctx context.Context, graceful func(runtimeID string) bool) error {
	return vmErr(v.b.Sweep(ctx, graceful), vm.ReasonStartFailed)
}

// Pull pulls and prepares image (its pull time counts as pulling).
func (v *vmBackend) Pull(ctx context.Context, image, registryAuth string) error {
	return vmErr(v.b.Prepare(ctx, image, registryAuth), vm.ReasonRootfsPrepareFailed)
}

// CreateNetwork is a no-op: every VM has its own user-mode network.
func (*vmBackend) CreateNetwork(_ context.Context, name string, _ map[string]string) (string, error) {
	return name, nil
}

// RemoveNetwork is a no-op (CreateNetwork).
func (*vmBackend) RemoveNetwork(context.Context, string) error { return nil }

// Create maps the Docker create config the policy builder made onto an
// instance spec. A config without a memory limit is refused (start_failed)
// rather than booted with -m 0, and so is a mount that is not a bind mount.
func (v *vmBackend) Create(ctx context.Context, name string, cfg docker.CreateConfig) (string, error) {
	spec, ok := instanceSpecOf(name, cfg)
	if !ok {
		return "", &docker.Error{Reason: vm.ReasonStartFailed}
	}
	id, err := v.b.Create(ctx, spec)
	return id, vmErr(err, vm.ReasonStartFailed)
}

// instanceSpecOf is cfg (made for container name) as a VM instance spec;
// false when it cannot run as a VM.
func instanceSpecOf(name string, cfg docker.CreateConfig) (vm.InstanceSpec, bool) {
	memMB := cfg.HostConfig.Memory >> 20
	if memMB <= 0 {
		return vm.InstanceSpec{}, false
	}
	s := vm.InstanceSpec{
		RuntimeID: strings.TrimPrefix(name, docker.NetworkPrefix),
		Image:     cfg.Image,
		SpecHash:  cfg.Labels["op.workload.spec"],
		Args:      cfg.Cmd,
		Env:       cfg.Env,
		MemoryMB:  int(memMB),
		VCPUs:     vm.VCPUs(cfg.HostConfig.NanoCPUs),
		Stdio:     cfg.OpenStdin,
		Labels:    cfg.Labels,
	}
	for key := range cfg.ExposedPorts {
		// The policy builder exposes at most one "<port>/tcp".
		p, proto, _ := strings.Cut(key, "/")
		port, err := strconv.Atoi(p)
		if err != nil || port < 1 || port > 65535 || proto != "tcp" {
			return vm.InstanceSpec{}, false
		}
		s.Port = port
	}
	for _, m := range cfg.HostConfig.Mounts {
		if m.Type != docker.MountTypeBind {
			return vm.InstanceSpec{}, false
		}
		s.Mounts = append(s.Mounts, vm.Mount{Source: m.Source, Target: m.Target, ReadOnly: m.ReadOnly})
	}
	return s, true
}

func (v *vmBackend) Start(ctx context.Context, id string) error {
	return vmErr(v.b.Start(ctx, id), vm.ReasonStartFailed)
}

func (v *vmBackend) Stop(ctx context.Context, id string, grace time.Duration) error {
	return vmErr(v.b.Stop(ctx, id, grace), vm.ReasonStartFailed)
}

func (v *vmBackend) Kill(ctx context.Context, id string) error {
	return vmErr(v.b.Kill(ctx, id), vm.ReasonStartFailed)
}

func (v *vmBackend) Remove(ctx context.Context, id string) error {
	return vmErr(v.b.Remove(ctx, id), vm.ReasonStartFailed)
}

func (v *vmBackend) Restart(ctx context.Context, id string, grace time.Duration) error {
	return vmErr(v.b.Restart(ctx, id, grace), vm.ReasonStartFailed)
}

// Inspect reports the guest port as HostPort: the instance is reached at
// Addr(id, port) through Dial, and a zero port would read as no_port.
func (v *vmBackend) Inspect(ctx context.Context, id string) (docker.ContainerInfo, error) {
	i, err := v.b.Inspect(ctx, id)
	if err != nil {
		return docker.ContainerInfo{}, vmErr(err, vm.ReasonStartFailed)
	}
	return docker.ContainerInfo{
		ID: i.ID, State: i.State, Running: i.Running, ExitCode: i.ExitCode,
		StartedAt: i.StartedAt, FinishedAt: i.FinishedAt, HostPort: i.Port,
		ImageDigest: i.ImageDigest, Labels: i.Labels, User: i.User,
	}, nil
}

// ListLabelled lists the instances whose labels match label: "k=v" (the
// value equal) or "k" (the label set). A leftover of an earlier agent
// carries no labels, so it is never listed (Sweep handles it). Image stays
// empty: an instance records only its digest, and nothing reads the image
// of a backend that never adopts.
func (v *vmBackend) ListLabelled(ctx context.Context, label string) ([]docker.ContainerSummary, error) {
	list, err := v.b.List(ctx)
	if err != nil {
		return nil, vmErr(err, vm.ReasonStartFailed)
	}
	k, want, hasValue := strings.Cut(label, "=")
	var out []docker.ContainerSummary
	for _, i := range list {
		got, ok := i.Labels[k]
		if !ok || (hasValue && got != want) {
			continue
		}
		out = append(out, docker.ContainerSummary{ID: i.ID, Names: []string{"/" + i.ID}, State: i.State, Labels: i.Labels})
	}
	return out, nil
}

func (v *vmBackend) Logs(ctx context.Context, id string, since time.Time, stdout bool) (io.ReadCloser, error) {
	rc, err := v.b.Logs(ctx, id, since, stdout)
	if err != nil {
		return nil, vmErr(err, vm.ReasonStartFailed)
	}
	return rc, nil
}

func (v *vmBackend) Attach(ctx context.Context, id string) (*docker.AttachedStream, error) {
	stdin, stdout, closeFn, err := v.b.Attach(ctx, id)
	if err != nil {
		return nil, vmErr(err, vm.ReasonDialFailed)
	}
	return &docker.AttachedStream{Stdin: stdin, Stdout: stdout, Close: closeFn}, nil
}

func (v *vmBackend) AttachStderr(ctx context.Context, id string) (io.ReadCloser, error) {
	rc, err := v.b.AttachStderr(ctx, id)
	if err != nil {
		return nil, vmErr(err, vm.ReasonStartFailed)
	}
	return rc, nil
}

func (v *vmBackend) Stats(ctx context.Context, id string) (docker.Stats, error) {
	st, err := v.b.Stats(ctx, id)
	if err != nil {
		return docker.Stats{}, vmErr(err, vm.ReasonStatsUnavailable)
	}
	return docker.Stats{CPUTotalNanos: st.CPUNanos, MemoryBytes: st.MemoryBytes}, nil
}

func (v *vmBackend) RemoveImage(ctx context.Context, ref string) error {
	return vmErr(v.b.RemoveImage(ctx, ref), vm.ReasonImageRemoveFailed)
}

func (v *vmBackend) GCImages(ctx context.Context, keep []string) error {
	return vmErr(v.b.GCImages(ctx, keep), vm.ReasonImageRemoveFailed)
}

func (v *vmBackend) Pause(ctx context.Context, id string) error {
	return vmErr(v.b.Pause(ctx, id), vm.ReasonQMPFailed)
}

func (v *vmBackend) Unpause(ctx context.Context, id string) error {
	return vmErr(v.b.Unpause(ctx, id), vm.ReasonQMPFailed)
}

func (v *vmBackend) Exec(ctx context.Context, id string, cmd []string) (string, int, error) {
	execID, code, err := v.b.Exec(ctx, id, cmd)
	return execID, code, vmErr(err, vm.ReasonExecFailed)
}

func (v *vmBackend) ExecRunning(ctx context.Context, execID string) (bool, error) {
	running, err := v.b.ExecRunning(ctx, execID)
	return running, vmErr(err, vm.ReasonExecFailed)
}
