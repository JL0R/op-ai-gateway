// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package vm

import (
	"context"
	"errors"
	"io/fs"
	"net"
	"op-ai-server-agent/internal/vmproto"
	"os"
	"path/filepath"
	"strings"
	"sync"
)

// runDirs are the run dirs this process is creating: an instance's from
// Create until it is registered (its state is on disk by then), a
// preparation's for its whole run. Sweep leaves them alone: a retried sweep
// runs while this process creates VMs, and a run dir whose state is not
// written yet looks like what a crash left.
type runDirs struct {
	mu   sync.Mutex
	held map[string]bool
	// onCreate, when set (tests), is called once a run dir exists and
	// before its first state is written.
	onCreate func(rd string)
}

// hold marks the run dir name as being created; the func releases it.
func (d *runDirs) hold(name string) func() {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.held == nil {
		d.held = map[string]bool{}
	}
	d.held[name] = true
	return func() {
		d.mu.Lock()
		defer d.mu.Unlock()
		delete(d.held, name)
	}
}

func (d *runDirs) isHeld(name string) bool {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.held[name]
}

// create makes the run dir rd and writes its first state s.
func (d *runDirs) create(rd string, s InstanceState) error {
	if err := os.MkdirAll(rd, 0o700); err != nil {
		return err
	}
	if d.onCreate != nil {
		d.onCreate(rd)
	}
	return writeState(rd, s)
}

// Sweep handles, at startup, what an earlier agent left in <dir>/run: every
// instance.json of a VM this backend does not run (a run dir this process
// is creating, runDirs, is left alone). A preparation VM is SIGKILLed,
// never stopped gracefully. An instance for whose runtime id
// graceful is true is reconnected (hello) and stopped like Stop; any other
// is SIGKILLed. A pid is only signalled while /proc/<pid>/cmdline names
// the VM's sock dir (the state records no boot id or start time, so this
// is the identity proof against a reused pid). Then the run and sock dirs
// are removed, the CIDs released, and the rootfs cache swept.
func (b *Backend) Sweep(ctx context.Context, graceful func(runtimeID string) bool) error {
	run := filepath.Join(b.dir, "run")
	entries, err := os.ReadDir(run)
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	var (
		mu   sync.Mutex
		errs []error
		wg   sync.WaitGroup
	)
	addErr := func(err error) {
		if err != nil {
			mu.Lock()
			errs = append(errs, err)
			mu.Unlock()
		}
	}
	for _, e := range entries {
		// held before lookup: Create registers the instance before it
		// releases the hold, so one of the two always sees a run dir of
		// this process.
		if !e.IsDir() || b.runs.isHeld(e.Name()) || b.lookup(e.Name()) != nil {
			continue
		}
		rd := filepath.Join(run, e.Name())
		st, err := readState(rd)
		if err != nil && !errors.Is(err, errStateFormat) {
			// No readable record (a crash before its first write): no pid
			// to stop.
			addErr(os.RemoveAll(rd))
			continue
		}
		if st.CID != 0 && b.cids.isHeld(st.CID) {
			continue // a VM of this process (a preparation in flight)
		}
		wg.Go(func() { addErr(b.sweepOne(ctx, rd, st, graceful)) })
	}
	wg.Wait()
	addErr(b.cache.Sweep())
	return errors.Join(errs...)
}

// sweepOne stops or kills one leftover VM, then removes its dirs.
func (b *Backend) sweepOne(ctx context.Context, rd string, st InstanceState, graceful func(string) bool) error {
	ident := sockDir(b.dir, st.CID) + string(filepath.Separator)
	stopPoll := make(chan struct{})
	defer close(stopPoll)
	r := newRun()
	r.started = true
	r.qemu = b.leftoverProc(st.PIDs.QEMU, ident, stopPoll)
	if st.Kind != KindPrep {
		if p := b.leftoverProc(st.PIDs.Passt, ident, stopPoll); p != nil {
			r.helpers = append(r.helpers, p)
		}
	}
	for _, pid := range st.PIDs.Virtiofsd {
		if p := b.leftoverProc(pid, ident, stopPoll); p != nil {
			r.helpers = append(r.helpers, p)
		}
	}
	if st.Kind != KindPrep && r.qemu.alive() && graceful != nil && graceful(st.RuntimeID) {
		if conn := b.reconnect(ctx, st); conn != nil {
			ctl := newControl(conn)
			r.ctl = ctl
			go b.readControl(r, ctl)
		}
	}
	if r.ctl != nil {
		b.stopRun(ctx, r, st.QMPSocket, agentStopGrace)
	} else {
		b.killRun(ctx, r)
	}
	err := os.RemoveAll(rd)
	if st.CID != 0 {
		err = errors.Join(err, os.RemoveAll(sockDir(b.dir, st.CID)))
		b.cids.Release(st.CID)
	}
	return err
}

// reconnect says hello to a leftover's guest, which accepts a new control
// connection; nil when it does not answer within stopReplySlack.
func (b *Backend) reconnect(ctx context.Context, st InstanceState) net.Conn {
	hctx, cancel := b.clockCtx(ctx, stopReplySlack)
	defer cancel()
	conn, err := b.dial(hctx, st.CID, vmproto.ControlPort)
	if err != nil {
		return nil
	}
	if err := hello(hctx, conn, st.RuntimeID); err != nil {
		_ = conn.Close()
		return nil
	}
	return conn
}

// owns reports whether pid is a process of the VM whose sock dir is ident:
// its cmdline names a path below it.
func (b *Backend) owns(pid int, ident string) bool {
	cmd, err := b.cmdline(pid)
	return err == nil && strings.Contains(cmd, ident)
}

// leftoverProc is pid of an earlier agent's VM, nil for no pid. It is
// signalled only while owns holds; it counts as gone once owns fails
// (exited, a zombie, or a reused pid), checked after each signal and every
// socketPollInterval until stopPoll closes.
func (b *Backend) leftoverProc(pid int, ident string, stopPoll <-chan struct{}) *vmProc {
	if pid <= 0 {
		return nil
	}
	p := &vmProc{pid: pid, done: make(chan struct{})}
	p.gone = func() bool { return !b.owns(pid, ident) }
	p.sig = func(s os.Signal) {
		if b.owns(pid, ident) {
			_ = b.signalPid(pid, s)
		}
	}
	if p.gone() {
		p.markGone()
		return p
	}
	go func() {
		for {
			if b.cache.sleep(context.Background(), socketPollInterval, stopPoll) != nil {
				return
			}
			if p.gone() {
				p.markGone()
				return
			}
		}
	}()
	return p
}

// signalPid signals a process that is not a child of this agent.
func signalPid(pid int, sig os.Signal) error {
	p, err := os.FindProcess(pid)
	if err != nil {
		return err
	}
	defer func() { _ = p.Release() }()
	return p.Signal(sig)
}
