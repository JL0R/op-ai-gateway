// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package vm

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"op-ai-server-agent/internal/vmproto"
	"os"
	"path/filepath"
	"sync"
	"syscall"
	"time"
)

// qemuStderrFile is qemu's stderr in the run dir, truncated on every boot.
// A file and not a pipe: qemu must not die of EPIPE when the agent does.
const qemuStderrFile = "qemu.stderr"

// qemu.stderr is opened O_APPEND and checked every stderrCheckInterval while
// qemu runs: guest behaviour can make qemu's device code report errors, so a
// file over maxQEMUStderr is cut to its last keepQEMUStderr bytes behind
// stderrTruncatedMarker.
const (
	maxQEMUStderr         = 1 << 20
	keepQEMUStderr        = 64 << 10
	stderrCheckInterval   = 10 * time.Second
	stderrTruncatedMarker = "[agent: qemu.stderr truncated, older output dropped]\n"
)

var (
	errStartTimedOut = errors.New("vm: start timed out")
	errQEMUGone      = errors.New("vm: qemu exited")
)

// The guest network: passt's addresses (args.go).
var guestNet = vmproto.NetConfig{Address: "10.0.2.15", Prefix: 24, Gateway: "10.0.2.2", DNS: "10.0.2.3"}

// instance is one workload VM: its spec and state record, and the current
// boot (run).
type instance struct {
	id     string
	spec   InstanceSpec
	rootfs Rootfs
	rd     string
	// op serialises Start, Stop, Kill and Remove; a channel so that taking
	// it can give up on a ctx.
	op chan struct{}

	// logs keeps the instance's log lines across its boots and feeds the
	// readers of Logs and AttachStderr.
	logs *logHub

	// Guarded by Backend.mu.
	cid uint32
	st  InstanceState
	run *vmRun
}

func (in *instance) lock(ctx context.Context) error {
	select {
	case in.op <- struct{}{}:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (in *instance) unlock() { <-in.op }

// vmRun is one boot of a VM: its processes, the control connection to its
// guest, and how it ended. A leftover of an earlier agent is a vmRun too,
// built from its state (sweep.go).
type vmRun struct {
	// exitCh closes once the workload is known to have ended: the guest
	// reported exited, or qemu is gone.
	exitCh chan struct{}
	// logs is the instance's log hub (nil for a leftover).
	logs *logHub

	// Guarded by Backend.mu.
	qemu       *vmProc
	helpers    []*vmProc // passt first, then one virtiofsd per mount
	ctl        *control
	started    bool
	exited     bool
	exitCode   int
	startedAt  time.Time
	finishedAt time.Time
	// paused: QMP stop was sent and no cont since.
	paused bool
}

func newRun() *vmRun { return &vmRun{exitCh: make(chan struct{})} }

// gone records r's end when its qemu is gone: with qemu's own exit code
// before the guest started the workload, unknown (-1) after.
func (b *Backend) qemuGone(r *vmRun) {
	b.mu.Lock()
	q, started := r.qemu, r.started
	b.mu.Unlock()
	if q == nil || q.alive() {
		return
	}
	code := -1
	if !started && q.code != nil {
		code = q.code()
	}
	b.recordExit(r, code)
}

// procsOf returns r's processes.
func (b *Backend) procsOf(r *vmRun) []*vmProc {
	b.mu.Lock()
	defer b.mu.Unlock()
	return r.procs()
}

// procs returns qemu (when set) and the helpers; b.mu is held.
func (r *vmRun) procs() []*vmProc {
	var out []*vmProc
	if r.qemu != nil {
		out = append(out, r.qemu)
	}
	return append(out, r.helpers...)
}

// vmProc is one VM process: a child of this agent, or a leftover of an
// earlier agent known only by its pid (sweep.go).
type vmProc struct {
	pid  int
	done chan struct{} // closed once the process is gone
	once sync.Once
	// sig delivers a signal; a leftover's checks the pid's identity first.
	sig func(os.Signal)
	// code is a child's exit code (nil for a leftover).
	code func() int
	// gone, for a leftover, re-checks whether the pid is gone.
	gone func() bool
}

func childProc(p Process) *vmProc {
	v := &vmProc{pid: p.Pid(), done: make(chan struct{}), code: p.ExitCode}
	v.sig = func(s os.Signal) { _ = p.Signal(s) }
	go func() {
		_ = p.Wait()
		v.markGone()
	}()
	return v
}

func (p *vmProc) markGone() { p.once.Do(func() { close(p.done) }) }

func (p *vmProc) alive() bool {
	if p == nil {
		return false
	}
	select {
	case <-p.done:
		return false
	default:
		return true
	}
}

func (p *vmProc) signal(s os.Signal) {
	if !p.alive() {
		return
	}
	p.sig(s)
	if p.gone != nil && p.gone() {
		p.markGone()
	}
}

func (p *vmProc) kill() { p.signal(os.Kill) }

// doneOf is p's done channel; nil (never ready) for no process.
func doneOf(p *vmProc) <-chan struct{} {
	if p == nil {
		return nil
	}
	return p.done
}

// control is the agent's side of the guest's control connection. Requests
// that the guest answers (exec, exec_status, restart) run one at a time:
// the guest's error frames carry no request id, so only the request in
// flight can own one (io.go).
type control struct {
	conn net.Conn
	wmu  sync.Mutex
	once sync.Once
	// closed is closed with the connection.
	closed chan struct{}
	// slot holds a token while a request is in flight; the reader frees it
	// once the request's replies are in, close frees it otherwise.
	slot chan struct{}

	mu  sync.Mutex
	cur *request
}

func newControl(conn net.Conn) *control {
	return &control{conn: conn, closed: make(chan struct{}), slot: make(chan struct{}, 1)}
}

// send writes one frame (sendFrames).
func (c *control) send(ctx context.Context, m vmproto.Msg) error {
	_, err := c.sendFrames(ctx, m)
	return err
}

// sendFrames writes msgs in one write, so a request's frames go out
// together or not at all. ctx ending aborts the write: when nothing was
// written the connection stays usable (its expired deadline is cleared)
// and written is false; a frame cut short closes the connection. A write
// that completed before the abort took hold keeps the connection too.
func (c *control) sendFrames(ctx context.Context, msgs ...vmproto.Msg) (written bool, err error) {
	var buf bytes.Buffer
	for _, m := range msgs {
		if err := vmproto.WriteMsg(&buf, m); err != nil {
			return false, err
		}
	}
	c.wmu.Lock()
	defer c.wmu.Unlock()
	if err := ctx.Err(); err != nil {
		return false, err
	}
	disarm := armCancel(ctx, c.conn.SetWriteDeadline)
	n, err := c.conn.Write(buf.Bytes())
	fired := disarm()
	switch {
	case err == nil:
		if fired {
			_ = c.conn.SetWriteDeadline(time.Time{})
		}
		return true, nil
	case n == 0 && fired:
		_ = c.conn.SetWriteDeadline(time.Time{})
		return false, ctx.Err()
	case fired:
		c.close()
		return true, ctx.Err()
	default:
		c.close()
		return n > 0, err
	}
}

// close closes the connection and fails the request in flight.
func (c *control) close() {
	if c == nil {
		return
	}
	c.once.Do(func() {
		_ = c.conn.Close()
		close(c.closed)
		c.mu.Lock()
		defer c.mu.Unlock()
		if rq := c.cur; rq != nil {
			c.cur = nil
			rq.err = errControlClosed
			close(rq.done)
			<-c.slot
		}
	})
}

// clockCtx is ctx, also cancelled once d has passed on the backend clock.
// The timer is armed when clockCtx returns, so a test that sees the effect
// of the next step can advance the clock.
func (b *Backend) clockCtx(ctx context.Context, d time.Duration) (context.Context, context.CancelFunc) {
	cctx, cancel := context.WithCancel(ctx)
	t := b.clk.AfterFunc(d, cancel)
	return cctx, func() {
		t.Stop()
		cancel()
	}
}

func (b *Backend) runOf(in *instance) *vmRun {
	b.mu.Lock()
	defer b.mu.Unlock()
	return in.run
}

// recordExit records how r ended (the first record wins), closes its
// exitCh, and then ends the log readers that follow r.
func (b *Backend) recordExit(r *vmRun, code int) {
	b.mu.Lock()
	if r.exited {
		b.mu.Unlock()
		return
	}
	r.exited, r.exitCode, r.finishedAt = true, code, b.clk.Now()
	close(r.exitCh)
	started := r.started
	b.mu.Unlock()
	if r.logs != nil {
		r.logs.endRun(r, started)
	}
}

// Start boots instance id: passt, one virtiofsd per mount, then qemu; then
// the guest's hello and the start config, until the guest reports started.
// A qemu that reports its CID in use is retried on a new CID (at most
// maxCIDTries boots). Errors: Error{exited} (qemu exited early),
// Error{start_timeout}, Error{guest_mismatch}, Error{start_failed}, or
// ctx's error.
func (b *Backend) Start(ctx context.Context, id string) error {
	in := b.lookup(id)
	if in == nil {
		return notFound()
	}
	if err := in.lock(ctx); err != nil {
		return err
	}
	defer in.unlock()
	return b.startLocked(ctx, in)
}

// startLocked is Start with the instance's op lock held.
func (b *Backend) startLocked(ctx context.Context, in *instance) error {
	if r := b.runOf(in); r != nil && anyAlive(b.procsOf(r)) {
		b.mu.Lock()
		running := r.started && !r.exited
		b.mu.Unlock()
		if running {
			return nil
		}
		b.killRun(ctx, r) // the workload exited, its VM is still up
	}
	tools, reason := b.host(ctx)
	if reason != "" {
		return &Error{Reason: reason}
	}
	for attempt := 1; ; attempt++ {
		r := newRun()
		r.logs = in.logs
		b.mu.Lock()
		in.run = r
		b.mu.Unlock()
		in.logs.beginRun(r)
		err := b.boot(ctx, in, r, tools)
		if err == nil {
			return nil
		}
		b.qemuGone(r) // an early exit keeps qemu's code
		b.killRun(context.WithoutCancel(ctx), r)
		if !errors.Is(err, errCIDInUse) || attempt >= maxCIDTries {
			return startError(ctx, err)
		}
		if err := b.renewCID(in); err != nil {
			return startError(ctx, err)
		}
	}
}

func anyAlive(procs []*vmProc) bool {
	for _, p := range procs {
		if p.alive() {
			return true
		}
	}
	return false
}

// startError maps a failed boot to what Start returns: an *Error, or ctx's
// error when the caller gave up.
func startError(ctx context.Context, err error) error {
	var e *Error
	switch {
	case errors.As(err, &e):
		return e
	case errors.Is(err, errCIDInUse):
		return &Error{Reason: ReasonExited}
	case ctx.Err() != nil:
		return ctx.Err()
	default:
		return &Error{Reason: ReasonStartFailed}
	}
}

// renewCID taboos the instance's CID (qemu reported it in use) and moves
// the instance to a fresh one.
func (b *Backend) renewCID(in *instance) error {
	b.mu.Lock()
	old := in.cid
	b.mu.Unlock()
	_ = os.RemoveAll(sockDir(b.dir, old))
	b.cids.Taboo(old)
	cid, err := b.cids.Reserve(func() map[uint32]bool { return stateCIDs(b.dir) })
	if err != nil {
		return err
	}
	b.mu.Lock()
	in.cid = cid
	in.st.CID, in.st.QMPSocket = cid, qmpSocket(b.dir, cid)
	st := in.st
	b.mu.Unlock()
	return writeState(in.rd, st)
}

// boot runs one boot attempt of in on its current CID, bounded by
// startTimeout on the clock.
func (b *Backend) boot(ctx context.Context, in *instance, r *vmRun, tools Tools) error {
	pctx, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)
	t := b.clk.AfterFunc(startTimeout, func() { cancel(errStartTimedOut) })
	defer t.Stop()

	err := b.launchAll(pctx, in, r, tools)
	if err == nil {
		err = b.handshake(pctx, cancel, in, r)
	}
	if err == nil {
		return nil
	}
	switch context.Cause(pctx) {
	case errStartTimedOut:
		return &Error{Reason: ReasonStartTimeout}
	case errQEMUGone:
		if isCIDInUse(fileTail(filepath.Join(in.rd, qemuStderrFile))) {
			return errCIDInUse
		}
		return &Error{Reason: ReasonExited}
	}
	return err
}

// launchAll starts passt, the virtiofsds and qemu, recording each pid in
// instance.json as soon as it runs.
func (b *Backend) launchAll(ctx context.Context, in *instance, r *vmRun, tools Tools) error {
	b.mu.Lock()
	cid := in.cid
	in.st.PIDs, in.st.StartedAt, in.st.Proto = PIDs{}, time.Time{}, vmproto.Version
	b.mu.Unlock()
	sd := sockDir(b.dir, cid)
	if err := os.RemoveAll(sd); err != nil {
		return err
	}
	if err := os.MkdirAll(sd, 0o700); err != nil {
		return err
	}
	// passt and virtiofsd get /dev/null for stdout and stderr (nil).
	passt, err := b.startHelper(ctx, in, r, LaunchCmd{Path: tools.Passt, Args: passtArgs(netSocket(b.dir, cid), passtPidfile(b.dir, cid))},
		func(st *InstanceState, pid int) { st.PIDs.Passt = pid })
	if err != nil {
		return err
	}
	if err := b.cache.waitSocket(ctx, netSocket(b.dir, cid), passt.done); err != nil {
		return err
	}
	shares := make([]Share, len(in.spec.Mounts))
	for i, m := range in.spec.Mounts {
		sock := shareSocket(b.dir, cid, i)
		vfs, err := b.startHelper(ctx, in, r, LaunchCmd{Path: tools.Virtiofsd, Args: virtiofsdArgs(sock, m.Source, m.ReadOnly)},
			func(st *InstanceState, pid int) { st.PIDs.Virtiofsd = append(st.PIDs.Virtiofsd, pid) })
		if err != nil {
			return err
		}
		if err := b.cache.waitSocket(ctx, sock, vfs.done); err != nil {
			return err
		}
		shares[i] = Share{Tag: fmt.Sprintf("m%d", i), Socket: sock}
	}
	stderrPath := filepath.Join(in.rd, qemuStderrFile)
	stderr, err := os.OpenFile(stderrPath, os.O_WRONLY|os.O_CREATE|os.O_TRUNC|os.O_APPEND, 0o600)
	if err != nil {
		return err
	}
	q, err := b.launch.Start(ctx, LaunchCmd{
		Path: tools.QEMU,
		Args: qemuArgs(tools, MachineSpec{
			MemoryMB: in.spec.MemoryMB, VCPUs: max(1, in.spec.VCPUs), Mode: "run",
			Disks:  []Disk{{Path: in.rootfs.Path, ReadOnly: true}},
			Shares: shares, CID: cid, NetSocket: netSocket(b.dir, cid), QMPSocket: qmpSocket(b.dir, cid),
		}),
		Stderr: stderr,
	})
	_ = stderr.Close() // qemu holds its own descriptor
	if err != nil {
		return err
	}
	qp := childProc(q)
	b.mu.Lock()
	r.qemu = qp
	in.st.PIDs.QEMU = qp.pid
	st := in.st
	b.mu.Unlock()
	go func() {
		<-qp.done
		b.qemuGone(r)
		b.mu.Lock()
		ctl := r.ctl
		b.mu.Unlock()
		ctl.close()
	}()
	b.capStderr(stderrPath, qp.done)
	return writeState(in.rd, st)
}

// capStderr keeps path below maxQEMUStderr until done closes.
func (b *Backend) capStderr(path string, done <-chan struct{}) {
	var check func()
	check = func() {
		select {
		case <-done:
			return
		default:
		}
		_ = capFile(path, maxQEMUStderr, keepQEMUStderr)
		b.clk.AfterFunc(stderrCheckInterval, check)
	}
	b.clk.AfterFunc(stderrCheckInterval, check)
}

// capFile cuts the file at path to stderrTruncatedMarker plus its last keep
// bytes once it is larger than limit. The writer must append (O_APPEND), so
// its next write lands after the kept tail; a line it writes meanwhile may be
// lost, which a diagnostics file can afford.
func capFile(path string, limit, keep int64) error {
	f, err := os.OpenFile(path, os.O_RDWR|os.O_APPEND, 0)
	if err != nil {
		return err
	}
	defer func() { _ = f.Close() }()
	fi, err := f.Stat()
	if err != nil || fi.Size() <= limit {
		return err
	}
	tail := make([]byte, min(keep, fi.Size()))
	n, err := f.ReadAt(tail, fi.Size()-int64(len(tail)))
	if err != nil && !errors.Is(err, io.EOF) {
		return err
	}
	if err := f.Truncate(0); err != nil {
		return err
	}
	_, err = f.Write(append([]byte(stderrTruncatedMarker), tail[:n]...))
	return err
}

func (b *Backend) startHelper(ctx context.Context, in *instance, r *vmRun, c LaunchCmd, record func(*InstanceState, int)) (*vmProc, error) {
	p, err := b.launch.Start(ctx, c)
	if err != nil {
		return nil, err
	}
	vp := childProc(p)
	b.mu.Lock()
	r.helpers = append(r.helpers, vp)
	record(&in.st, vp.pid)
	st := in.st
	b.mu.Unlock()
	return vp, writeState(in.rd, st)
}

// handshake connects to the guest, says hello and sends the start config,
// then waits for started. A qemu exit cancels ctx with errQEMUGone.
func (b *Backend) handshake(ctx context.Context, cancel context.CancelCauseFunc, in *instance, r *vmRun) error {
	go func() {
		select {
		case <-r.qemu.done:
			cancel(errQEMUGone)
		case <-ctx.Done():
		}
	}()
	b.mu.Lock()
	cid := in.cid
	b.mu.Unlock()
	conn, err := b.helloGuest(ctx, cid, in.spec.RuntimeID)
	if err != nil {
		return err
	}
	ctl := newControl(conn)
	ok := false
	defer func() {
		if !ok {
			ctl.close()
		}
	}()
	if err := ctl.send(ctx, vmproto.Msg{Type: "start", Start: b.startConfig(in)}); err != nil {
		return err
	}
	disarm := armCancel(ctx, conn.SetReadDeadline)
	err = b.awaitStarted(conn, r, in)
	if disarm() {
		return ctx.Err()
	}
	if err != nil {
		return err
	}
	b.mu.Lock()
	r.ctl, r.started, r.startedAt = ctl, true, b.clk.Now()
	in.st.StartedAt = r.startedAt
	st := in.st
	b.mu.Unlock()
	ok = true
	go b.readControl(r, ctl)
	if !r.qemu.alive() {
		// qemu died between started and here: the watcher may have run
		// before ctl was set.
		ctl.close()
	}
	return writeState(in.rd, st)
}

// awaitStarted reads frames until the guest answers the start: started, or
// an error (Error{start_failed}; the guest's code goes to the agent log
// only). Other frames are handled as they would be after the start.
func (b *Backend) awaitStarted(conn net.Conn, r *vmRun, in *instance) error {
	for {
		m, err := readGuestMsg(conn)
		switch {
		case errors.Is(err, vmproto.ErrInvalidMsg):
		case err != nil:
			return err
		case m.Type == "started":
			return nil
		case m.Type == "error":
			b.warn("workload: the VM guest refused the start", "instance", in.spec.RuntimeID, "vm", in.id, "code", guestCode(m))
			return &Error{Reason: ReasonStartFailed}
		default:
			b.onGuestMsg(r, m)
		}
	}
}

// helloGuest dials the guest's control port until it listens, then says
// hello. A guest that answers with another protocol version, or refuses
// the hello, is Error{guest_mismatch}; a connection that fails during the
// hello is dialled again.
func (b *Backend) helloGuest(ctx context.Context, cid uint32, rid string) (net.Conn, error) {
	for {
		conn, err := b.dial(ctx, cid, vmproto.ControlPort)
		if err == nil {
			err = hello(ctx, conn, rid)
			if err == nil {
				return conn, nil
			}
			_ = conn.Close()
			var e *Error
			if errors.As(err, &e) {
				return nil, err
			}
		}
		if err := b.cache.sleep(ctx, dialRetryInterval, nil); err != nil {
			return nil, err
		}
	}
}

// hello sends hello and reads the guest's answer; ctx aborts the exchange.
func hello(ctx context.Context, conn net.Conn, rid string) error {
	disarm := armCancel(ctx, conn.SetDeadline)
	err := vmproto.WriteMsg(conn, vmproto.Msg{Type: "hello", Hello: &vmproto.Hello{Proto: vmproto.Version, InstanceID: rid}})
	var m vmproto.Msg
	if err == nil {
		m, err = readGuestMsg(conn)
	}
	if disarm() {
		return ctx.Err()
	}
	switch {
	case errors.Is(err, vmproto.ErrInvalidMsg):
		return &Error{Reason: ReasonGuestMismatch}
	case err != nil:
		return err
	case m.Type == "hello_ok" && vmproto.CheckHello(*m.Hello) == nil:
		return nil
	default:
		// hello_ok with another version, error{guest_mismatch}, or any
		// other answer.
		return &Error{Reason: ReasonGuestMismatch}
	}
}

// startConfig is the start config the guest receives for in.
func (b *Backend) startConfig(in *instance) *vmproto.StartConfig {
	cfg := in.rootfs.Config
	sc := &vmproto.StartConfig{
		Argv: argv(cfg, in.spec.Args), Env: in.spec.Env,
		WorkingDir: cfg.WorkingDir, User: cfg.User,
		Port: in.spec.Port, Stdio: in.spec.Stdio, ScratchMB: b.scratchMB, Net: guestNet,
	}
	for i, m := range in.spec.Mounts {
		sc.Mounts = append(sc.Mounts, vmproto.GuestMount{Tag: fmt.Sprintf("m%d", i), Target: m.Target, ReadOnly: m.ReadOnly})
	}
	return sc
}

// readControl reads the guest's frames until the connection ends. A frame
// that fails validation is skipped; guest text is never forwarded.
func (b *Backend) readControl(r *vmRun, ctl *control) {
	for {
		m, err := readGuestMsg(ctl.conn)
		if errors.Is(err, vmproto.ErrInvalidMsg) {
			continue
		}
		if err != nil {
			ctl.close()
			return
		}
		b.onGuestMsg(r, m)
		ctl.deliver(m)
	}
}

// onGuestMsg handles one guest frame for the run's state: the workload's
// exit, a log line, an exec's result.
func (b *Backend) onGuestMsg(r *vmRun, m vmproto.Msg) {
	switch m.Type {
	case "exited":
		b.recordExit(r, m.Exited.Code)
	case "log":
		if r.logs != nil {
			r.logs.add(r, m.Log, b.clk.Now())
		}
	case "exec_result":
		if !m.ExecResult.Running {
			b.execFinished(r, m.ExecResult.ID, m.ExecResult.Code)
		}
	}
}

// Stop stops instance id: stop{grace} to the guest, then up to grace +
// stopReplySlack for it to report exited; QMP quit and up to quitTimeout
// for qemu to go; SIGKILL; then the helpers get SIGTERM, helperStopTimeout,
// and SIGKILL. When ctx ends, what is left is SIGKILLed at once.
func (b *Backend) Stop(ctx context.Context, id string, grace time.Duration) error {
	in := b.lookup(id)
	if in == nil {
		return notFound()
	}
	if err := in.lock(ctx); err != nil {
		return err
	}
	defer in.unlock()
	r := b.runOf(in)
	if r == nil {
		return nil
	}
	b.mu.Lock()
	qmp := in.st.QMPSocket
	b.mu.Unlock()
	b.stopRun(ctx, r, qmp, grace)
	return nil
}

func (b *Backend) stopRun(ctx context.Context, r *vmRun, qmp string, grace time.Duration) {
	b.mu.Lock()
	ctl, qemu, exited, paused := r.ctl, r.qemu, r.exited, r.paused
	b.mu.Unlock()
	if paused && qemu.alive() && ctx.Err() == nil {
		// A paused guest cannot hear the stop: resume it first.
		if b.qmpCommand(ctx, qmp, "cont") == nil {
			b.mu.Lock()
			r.paused = false
			b.mu.Unlock()
		}
	}
	if ctl != nil && !exited && qemu.alive() && ctx.Err() == nil {
		sctx, cancel := b.clockCtx(ctx, grace+stopReplySlack)
		msg := vmproto.Msg{Type: "stop", Stop: &vmproto.Stop{GraceMS: int(grace / time.Millisecond)}}
		if ctl.send(sctx, msg) == nil {
			select {
			case <-r.exitCh:
			case <-qemu.done:
			case <-sctx.Done():
			}
		}
		cancel()
	}
	if qemu.alive() && ctx.Err() == nil {
		qctx, cancel := b.clockCtx(ctx, quitTimeout)
		if q, err := DialQMP(qctx, qmp); err == nil {
			_, _ = q.Execute(qctx, "quit", nil)
			_ = q.Close()
			select {
			case <-qemu.done:
			case <-qctx.Done():
			}
		}
		cancel()
	}
	killWaitAll(ctx, qemu)
	b.stopHelpers(ctx, r.helpersSnapshot(b))
	b.recordExit(r, -1)
	ctl.close()
}

func (r *vmRun) helpersSnapshot(b *Backend) []*vmProc {
	b.mu.Lock()
	defer b.mu.Unlock()
	return append([]*vmProc(nil), r.helpers...)
}

// stopHelpers sends SIGTERM, waits up to helperStopTimeout, and SIGKILLs
// what is left; with ctx ended it SIGKILLs at once.
func (b *Backend) stopHelpers(ctx context.Context, helpers []*vmProc) {
	if ctx.Err() == nil {
		hctx, cancel := b.clockCtx(ctx, helperStopTimeout)
		for _, p := range helpers {
			p.signal(syscall.SIGTERM)
		}
		for _, p := range helpers {
			select {
			case <-doneOf(p):
			case <-hctx.Done():
			}
		}
		cancel()
	}
	killWaitAll(ctx, helpers...)
}

// killRun SIGKILLs every process of r, waits for them (or ctx) and closes
// the control connection.
func (b *Backend) killRun(ctx context.Context, r *vmRun) {
	b.mu.Lock()
	procs, ctl := r.procs(), r.ctl
	b.mu.Unlock()
	killWaitAll(ctx, procs...)
	b.recordExit(r, -1)
	ctl.close()
}

// killWaitAll SIGKILLs the live processes and waits until they are gone
// or ctx ends.
func killWaitAll(ctx context.Context, procs ...*vmProc) {
	for _, p := range procs {
		p.kill()
	}
	for _, p := range procs {
		if !p.alive() {
			continue
		}
		select {
		case <-p.done:
		case <-ctx.Done():
			return
		}
	}
}

// fileTail returns the last tailBytes of path, "" when it cannot be read.
func fileTail(path string) string {
	f, err := os.Open(path)
	if err != nil {
		return ""
	}
	defer func() { _ = f.Close() }()
	if fi, err := f.Stat(); err == nil && fi.Size() > tailBytes {
		if _, err := f.Seek(fi.Size()-tailBytes, io.SeekStart); err != nil {
			return ""
		}
	}
	var tb tailBuffer
	if _, err := io.Copy(&tb, f); err != nil {
		return ""
	}
	return tb.String()
}
