// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package vm

import (
	"bufio"
	"bytes"
	"context"
	"crypto/rand"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"io"
	"net"
	"op-ai-server-agent/internal/vmproto"
	"strconv"
	"strings"
	"sync"
	"time"
)

// qmpTimeout bounds one QMP command of Pause or Unpause.
const qmpTimeout = 5 * time.Second

// vsockSuffix ends the host part of an instance address, "<id>.vsock:<port>".
const vsockSuffix = ".vsock"

// The log bounds: logRingBytes of lines are kept per instance for Logs'
// replay; a reader that falls logPendingMax behind the guest loses its
// stream (errLogOverrun) and re-attaches with since.
const (
	logRingBytes  = 1 << 20
	logPendingMax = 2 << 20
)

// The stream bytes of the Docker stdcopy framing.
const (
	streamStdout byte = 1
	streamStderr byte = 2
)

var (
	errControlClosed = errors.New("vm: control connection closed")
	errLogOverrun    = errors.New("vm: log reader fell behind")
	errStreamClosed  = errors.New("vm: log stream closed")
)

// ---- data connections ----

// Dial connects to a port inside an instance's guest. addr is
// "<id>.vsock:<port>": a data connection to the guest, its target header
// "tcp <port>", and the guest's reply. Errors: Error{not_found},
// Error{not_running}, Error{dial_failed}, or ctx's error.
func (b *Backend) Dial(ctx context.Context, addr string) (net.Conn, error) {
	host, ps, err := net.SplitHostPort(addr)
	id, ok := strings.CutSuffix(host, vsockSuffix)
	port, perr := strconv.Atoi(ps)
	if err != nil || !ok || id == "" || perr != nil || port < 1 || port > 65535 {
		return nil, &Error{Reason: ReasonDialFailed}
	}
	in := b.lookup(id)
	if in == nil {
		return nil, notFound()
	}
	return b.openData(ctx, in, vmproto.Target{Kind: "tcp", Port: port})
}

// Attach attaches to the stdio workload's stdin and stdout: a data
// connection with the target "stdio". The guest takes one at a time
// (Error{attach_busy} otherwise).
//
// The guest ends an attachment when its connection is half-closed, so
// there is no stdin EOF: closing stdin closes the whole attachment, as
// closeFn does (both idempotent), like a Docker attach. stdout reads
// io.EOF when the guest ends the attachment (the workload exited), an
// error after a close.
func (b *Backend) Attach(ctx context.Context, id string) (stdin io.WriteCloser, stdout io.Reader, closeFn func() error, err error) {
	in := b.lookup(id)
	if in == nil {
		return nil, nil, nil, notFound()
	}
	conn, err := b.openData(ctx, in, vmproto.Target{Kind: "stdio"})
	if err != nil {
		return nil, nil, nil, err
	}
	closeFn = sync.OnceValue(conn.Close)
	return stdioIn{w: conn, close: closeFn}, struct{ io.Reader }{conn}, closeFn, nil
}

// stdioIn is an attachment's stdin: closing it closes the attachment.
type stdioIn struct {
	w     io.Writer
	close func() error
}

func (s stdioIn) Write(p []byte) (int, error) { return s.w.Write(p) }

func (s stdioIn) Close() error { return s.close() }

// liveRun is in's current run while its workload runs, with in's CID.
func (b *Backend) liveRun(in *instance) (r *vmRun, cid uint32, ok bool) {
	b.mu.Lock()
	defer b.mu.Unlock()
	r = in.run
	if r == nil || !r.started || r.exited || r.ctl == nil || !r.qemu.alive() {
		return nil, 0, false
	}
	return r, in.cid, true
}

// openData opens a data connection to in's guest for t; the connection
// carries nothing but the stream once it returns.
func (b *Backend) openData(ctx context.Context, in *instance, t vmproto.Target) (net.Conn, error) {
	_, cid, ok := b.liveRun(in)
	if !ok {
		return nil, &Error{Reason: ReasonNotRunning}
	}
	conn, err := b.dial(ctx, cid, vmproto.DataPort)
	if err != nil {
		return nil, ctxOr(ctx, ReasonDialFailed)
	}
	disarm := armCancel(ctx, conn.SetDeadline)
	err = vmproto.WriteTarget(conn, t)
	if err == nil {
		// One byte per read: the bytes after the reply's newline belong to
		// the stream and must stay in the connection.
		err = vmproto.ReadTargetReply(bufio.NewReaderSize(oneByteReader{conn}, 16))
	}
	if disarm() {
		_ = conn.Close()
		return nil, ctx.Err()
	}
	if err != nil {
		_ = conn.Close()
		return nil, dataError(err)
	}
	return conn, nil
}

// oneByteReader reads at most one byte per Read.
type oneByteReader struct{ r io.Reader }

func (o oneByteReader) Read(p []byte) (int, error) {
	if len(p) > 1 {
		p = p[:1]
	}
	return o.r.Read(p)
}

// dataError maps a failed data handshake to a reason; the guest's code is
// matched, never forwarded.
func dataError(err error) error {
	var re *vmproto.ReplyError
	if errors.As(err, &re) {
		switch re.Code {
		case "busy":
			return &Error{Reason: ReasonAttachBusy}
		case "not_running":
			return &Error{Reason: ReasonNotRunning}
		}
	}
	return &Error{Reason: ReasonDialFailed}
}

// ctxOr is ctx's error when it ended, else Error{reason}.
func ctxOr(ctx context.Context, reason string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	return &Error{Reason: reason}
}

// ---- control requests ----

// request is one exchange on the control connection. handle sees every
// frame the guest sends while the request is in flight (on the reader,
// under control.mu) and reports when the request's replies are complete.
type request struct {
	handle func(m vmproto.Msg) (complete bool)
	done   chan struct{}
	// err is errControlClosed when the connection ended first.
	err error
}

func newRequest(handle func(vmproto.Msg) bool) *request {
	return &request{handle: handle, done: make(chan struct{})}
}

// do sends msgs as one request and waits until it completes or ctx ends.
// sent reports whether the request went out: one that did stays in flight
// after a ctx error, and the next request waits until its replies are in,
// so no reply is ever taken for another request's.
func (c *control) do(ctx context.Context, rq *request, msgs ...vmproto.Msg) (sent bool, err error) {
	select {
	case c.slot <- struct{}{}:
	case <-c.closed:
		return false, errControlClosed
	case <-ctx.Done():
		return false, ctx.Err()
	}
	c.mu.Lock()
	switch {
	case isClosed(c.closed):
		err = errControlClosed
	case ctx.Err() != nil:
		err = ctx.Err()
	default:
		c.cur = rq
	}
	c.mu.Unlock()
	if err != nil {
		<-c.slot
		return false, err
	}
	for _, m := range msgs {
		if err := c.send(ctx, m); err != nil {
			c.close() // a frame may be half written
			return true, err
		}
	}
	select {
	case <-rq.done:
		return true, rq.err
	case <-ctx.Done():
		return true, ctx.Err()
	}
}

// deliver hands one guest frame to the request in flight.
func (c *control) deliver(m vmproto.Msg) {
	c.mu.Lock()
	defer c.mu.Unlock()
	rq := c.cur
	if rq == nil || !rq.handle(m) {
		return
	}
	c.cur = nil
	close(rq.done)
	<-c.slot
}

func isClosed(ch <-chan struct{}) bool {
	select {
	case <-ch:
		return true
	default:
		return false
	}
}

// ---- exec ----

// execEntry is an exec whose end the caller has not seen yet.
type execEntry struct {
	in  *instance
	run *vmRun
	ctl *control
	// done is closed once the guest reported the result, code.
	done chan struct{}
	code int
}

// execFinished records the result of exec id of run r.
func (b *Backend) execFinished(r *vmRun, id string, code int) {
	b.mu.Lock()
	defer b.mu.Unlock()
	e := b.execs[id]
	if e == nil || e.run != r || isClosed(e.done) {
		return
	}
	e.code = code
	close(e.done)
}

func (b *Backend) dropExec(id string) {
	b.mu.Lock()
	defer b.mu.Unlock()
	delete(b.execs, id)
}

// Exec runs cmd in instance id's guest with the workload's env, dir and
// user, and waits for its exit code; its output is discarded. When ctx
// ends first, execID names the exec, which keeps running in the guest, and
// ExecRunning tells when it ended.
//
// The exec is followed by exec_status for its id as a barrier: the guest
// answers frames in order, so a refusal is the error before the barrier's
// reply (exec_unknown), and an accepted exec is the first exec_result with
// its id. Errors: Error{not_found}, Error{not_running}, Error{exec_failed}
// (refused, or the VM went away), or ctx's error.
func (b *Backend) Exec(ctx context.Context, id string, cmd []string) (execID string, code int, err error) {
	in := b.lookup(id)
	if in == nil {
		return "", 0, notFound()
	}
	r, _, ok := b.liveRun(in)
	if !ok {
		return "", 0, &Error{Reason: ReasonNotRunning}
	}
	if len(cmd) == 0 {
		return "", 0, &Error{Reason: ReasonExecFailed}
	}
	execID, err = randomID("vx-")
	if err != nil {
		return "", 0, &Error{Reason: ReasonExecFailed}
	}
	b.mu.Lock()
	e := &execEntry{in: in, run: r, ctl: r.ctl, done: make(chan struct{})}
	b.execs[execID] = e
	b.mu.Unlock()

	var accepted bool
	refusals := 0
	rq := newRequest(func(m vmproto.Msg) bool {
		switch {
		case m.Type == "exec_result" && m.ExecResult.ID == execID:
			accepted = refusals == 0
			return true
		case m.Type == "error":
			refusals++
			return refusals == 2
		}
		return false
	})
	sent, err := e.ctl.do(ctx, rq,
		vmproto.Msg{Type: "exec", Exec: &vmproto.Exec{ID: execID, Argv: cmd}},
		vmproto.Msg{Type: "exec_status", Exec: &vmproto.Exec{ID: execID}})
	switch {
	case err != nil && sent && ctx.Err() != nil:
		return execID, 0, ctx.Err() // the guest may run it: ExecRunning tells
	case err != nil:
		b.dropExec(execID)
		return "", 0, ctxOr(ctx, ReasonExecFailed)
	case !accepted:
		b.dropExec(execID)
		return "", 0, &Error{Reason: ReasonExecFailed}
	}
	select {
	case <-e.done:
	case <-e.ctl.closed:
		if !isClosed(e.done) {
			b.dropExec(execID)
			return execID, 0, &Error{Reason: ReasonExecFailed}
		}
	case <-ctx.Done():
		return execID, 0, ctx.Err()
	}
	b.dropExec(execID)
	return execID, e.code, nil
}

// ExecRunning reports whether exec execID (from Exec) still runs: it asks
// the guest with exec_status unless the result is already in. An exec this
// backend does not know, or whose VM connection is gone, has ended.
func (b *Backend) ExecRunning(ctx context.Context, execID string) (bool, error) {
	b.mu.Lock()
	e := b.execs[execID]
	b.mu.Unlock()
	if e == nil {
		return false, nil
	}
	if isClosed(e.done) || isClosed(e.ctl.closed) {
		b.dropExec(execID)
		return false, nil
	}
	var running bool
	rq := newRequest(func(m vmproto.Msg) bool {
		switch {
		case m.Type == "exec_result" && m.ExecResult.ID == execID:
			running = m.ExecResult.Running
			return true
		case m.Type == "error":
			return true // exec_unknown: it ended and its result was taken
		}
		return false
	})
	if _, err := e.ctl.do(ctx, rq, vmproto.Msg{Type: "exec_status", Exec: &vmproto.Exec{ID: execID}}); err != nil {
		if ctx.Err() != nil {
			return false, ctx.Err()
		}
		running = false // the connection is gone
	}
	if !running {
		b.dropExec(execID)
	}
	return running, nil
}

func randomID(prefix string) (string, error) {
	var r [8]byte
	if _, err := rand.Read(r[:]); err != nil {
		return "", err
	}
	return prefix + hex.EncodeToString(r[:]), nil
}

// ---- restart, pause, stats ----

// Restart restarts instance id's workload: the guest stops it (SIGTERM,
// SIGKILL after grace) and starts it again in the same VM, answering
// started. An instance whose workload does not run is started (Start). A
// restart that fails, times out (grace + stopReplySlack + startTimeout on
// the clock) or is given up by ctx ends the VM, so the next Start boots it
// afresh. Errors: Error{start_failed}, Error{start_timeout}, Error{exited},
// Start's errors, or ctx's error.
//
// The log readers stay attached across the restart: the VM, and so the
// stream, goes on.
func (b *Backend) Restart(ctx context.Context, id string, grace time.Duration) error {
	in := b.lookup(id)
	if in == nil {
		return notFound()
	}
	if err := in.lock(ctx); err != nil {
		return err
	}
	defer in.unlock()
	r, _, live := b.liveRun(in)
	if !live {
		return b.startLocked(ctx, in)
	}
	b.mu.Lock()
	ctl := r.ctl
	b.mu.Unlock()
	rctx, cancel := b.clockCtx(ctx, grace+stopReplySlack+startTimeout)
	defer cancel()
	started := false
	rq := newRequest(func(m vmproto.Msg) bool {
		switch m.Type {
		case "started":
			started = true
			return true
		case "error":
			return true
		}
		return false
	})
	_, err := ctl.do(rctx, rq, vmproto.Msg{Type: "restart", Stop: &vmproto.Stop{GraceMS: int(grace / time.Millisecond)}})
	if err == nil && started {
		b.mu.Lock()
		r.startedAt = b.clk.Now()
		in.st.StartedAt = r.startedAt
		st := in.st
		b.mu.Unlock()
		// Best effort: the start time in the state is informational.
		_ = writeState(in.rd, st)
		return nil
	}
	b.killRun(context.WithoutCancel(ctx), r)
	switch {
	case ctx.Err() != nil:
		return ctx.Err()
	case err == nil:
		return &Error{Reason: ReasonStartFailed}
	case rctx.Err() != nil:
		return &Error{Reason: ReasonStartTimeout}
	default:
		return &Error{Reason: ReasonExited}
	}
}

// Pause stops the VM's vCPUs (QMP stop). Errors: Error{not_found},
// Error{not_running}, Error{qmp_failed}, or ctx's error.
func (b *Backend) Pause(ctx context.Context, id string) error {
	in := b.lookup(id)
	if in == nil {
		return notFound()
	}
	r, _, ok := b.liveRun(in)
	if !ok {
		return &Error{Reason: ReasonNotRunning}
	}
	b.mu.Lock()
	qmp := in.st.QMPSocket
	b.mu.Unlock()
	if err := b.qmpCommand(ctx, qmp, "stop"); err != nil {
		return err
	}
	b.mu.Lock()
	r.paused = true
	b.mu.Unlock()
	return nil
}

// Unpause resumes a paused VM (QMP cont); one that is not paused counts as
// unpaused. Errors: Error{not_found}, Error{qmp_failed}, or ctx's error.
func (b *Backend) Unpause(ctx context.Context, id string) error {
	in := b.lookup(id)
	if in == nil {
		return notFound()
	}
	b.mu.Lock()
	r, qmp := in.run, in.st.QMPSocket
	paused := r != nil && r.paused && r.qemu.alive()
	b.mu.Unlock()
	if !paused {
		return nil
	}
	if err := b.qmpCommand(ctx, qmp, "cont"); err != nil {
		return err
	}
	b.mu.Lock()
	r.paused = false
	b.mu.Unlock()
	return nil
}

// qmpCommand runs one QMP command on its own connection, bounded by
// qmpTimeout on the clock. Errors: ctx's, or Error{qmp_failed}.
func (b *Backend) qmpCommand(ctx context.Context, path, cmd string) error {
	qctx, cancel := b.clockCtx(ctx, qmpTimeout)
	defer cancel()
	q, err := DialQMP(qctx, path)
	if err == nil {
		_, err = q.Execute(qctx, cmd, nil)
		_ = q.Close()
	}
	if err != nil {
		return ctxOr(ctx, ReasonQMPFailed)
	}
	return nil
}

// Stats is an instance's resource use: the CPU time and resident memory of
// its qemu and helpers.
type Stats struct{ CPUNanos, MemoryBytes uint64 }

// Stats sums the use of instance id's qemu, virtiofsd and passt. A helper
// that cannot be read (it just exited) is left out. Errors:
// Error{not_found}, Error{not_running} (no qemu), Error{stats_unavailable}
// (qemu's use cannot be read).
func (b *Backend) Stats(_ context.Context, id string) (Stats, error) {
	in := b.lookup(id)
	if in == nil {
		return Stats{}, notFound()
	}
	r := b.runOf(in)
	if r == nil {
		return Stats{}, &Error{Reason: ReasonNotRunning}
	}
	b.mu.Lock()
	qemu, procs := r.qemu, r.procs()
	b.mu.Unlock()
	if !qemu.alive() {
		return Stats{}, &Error{Reason: ReasonNotRunning}
	}
	var st Stats
	for _, p := range procs {
		if !p.alive() {
			continue
		}
		cpu, rss, err := b.procStat(p.pid)
		if err != nil {
			if p == qemu {
				return Stats{}, &Error{Reason: ReasonStatsUnavailable}
			}
			continue
		}
		st.CPUNanos += cpu
		st.MemoryBytes += rss
	}
	return st, nil
}

// ---- images ----

// PreparingMB is the memory of the preparation VMs in flight.
func (b *Backend) PreparingMB() int { return b.cache.PreparingMB() }

// InUseImages returns the image digests of every created instance: the
// in-use set a rootfs GC must keep.
func (b *Backend) InUseImages() map[string]bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	out := make(map[string]bool, len(b.instances))
	for _, in := range b.instances {
		out[in.rootfs.Digest] = true
	}
	return out
}

// RemoveImage removes the prepared rootfs of ref and the blobs no other
// image and no preparation in flight needs. It never removes an image a
// created instance uses (Error{image_in_use}); Create cannot pick the
// image up meanwhile. Errors: Error{not_found} (no prepared rootfs for
// ref), Error{image_in_use}, Error{image_remove_failed}.
func (b *Backend) RemoveImage(_ context.Context, ref string) error {
	b.imgMu.Lock()
	defer b.imgMu.Unlock()
	rootfs, ok := b.src.Lookup(ref)
	if !ok {
		return notFound()
	}
	inUse := b.InUseImages()
	if inUse[rootfs.Digest] {
		return &Error{Reason: ReasonImageInUse}
	}
	if err := b.cache.Remove(rootfs.Digest, inUse); err != nil {
		return &Error{Reason: ReasonImageRemoveFailed}
	}
	return nil
}

// ---- logs ----

// Logs returns instance id's log as a Docker stdcopy stream (an 8-byte
// header [stream,0,0,0,len BE32] per line, stream 1 stdout and 2 stderr):
// the kept lines received at or after since, then, while the workload
// runs, the lines as they arrive until it exits. stderr always, stdout
// when stdout is set. ctx ending ends the stream with its error. Lines are
// stamped with the agent's clock when they arrive (the guest's clock is
// not trusted); the last logRingBytes of lines are kept across boots.
func (b *Backend) Logs(ctx context.Context, id string, since time.Time, stdout bool) (io.ReadCloser, error) {
	in := b.lookup(id)
	if in == nil {
		return nil, notFound()
	}
	h := in.logs
	s := newLogStream(h, stdout)
	h.mu.Lock()
	for _, f := range h.ring {
		if f.at.Before(since) || (f.stream == streamStdout && !stdout) {
			continue
		}
		writeFrame(&s.buf, f.stream, f.line)
	}
	if r := b.runOf(in); r != nil && !h.closed && !isClosed(r.exitCh) {
		s.run = r
		h.subs[s] = struct{}{}
	} else {
		s.err = io.EOF
	}
	h.mu.Unlock()
	if s.err == nil {
		s.unhook = context.AfterFunc(ctx, func() { s.abort(ctx.Err()) })
	}
	return s, nil
}

// AttachStderr returns the workload's stderr lines as stdcopy stream-2
// frames, from now on: of the current run when the workload runs, else of
// the next run Start boots, so an attach made before Start misses nothing.
// The stream ends when that workload exits (a boot that fails before the
// workload started hands it on to the next one) or the instance is
// removed. ctx bounds nothing after the return, like a Docker attach.
func (b *Backend) AttachStderr(_ context.Context, id string) (io.ReadCloser, error) {
	in := b.lookup(id)
	if in == nil {
		return nil, notFound()
	}
	h := in.logs
	s := newLogStream(h, false)
	s.next = true
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.closed {
		s.err = io.EOF
		return s, nil
	}
	if r := b.runOf(in); r != nil && !isClosed(r.exitCh) {
		s.run = r
	}
	h.subs[s] = struct{}{}
	return s, nil
}

// logFrame is one kept log line.
type logFrame struct {
	stream byte
	line   []byte
	at     time.Time
}

// logHub keeps an instance's log lines and feeds its live readers. Its
// lock may take Backend.mu inside, never the other way round.
type logHub struct {
	mu     sync.Mutex
	ring   []logFrame
	bytes  int
	subs   map[*logStream]struct{}
	closed bool // the instance is removed
}

func newLogHub() *logHub { return &logHub{subs: map[*logStream]struct{}{}} }

func streamOf(name string) (byte, bool) {
	switch name {
	case "stdout":
		return streamStdout, true
	case "stderr":
		return streamStderr, true
	}
	return 0, false
}

// writeFrame appends one stdcopy frame.
func writeFrame(buf *bytes.Buffer, stream byte, line []byte) {
	var hdr [8]byte
	hdr[0] = stream
	binary.BigEndian.PutUint32(hdr[4:], uint32(len(line)))
	buf.Write(hdr[:])
	buf.Write(line)
}

// add keeps one line of run r, received at at, and hands it to r's
// readers. A line of an unknown stream, or an empty one, is dropped.
func (h *logHub) add(r *vmRun, l *vmproto.Log, at time.Time) {
	stream, ok := streamOf(l.Stream)
	if !ok || len(l.Line) == 0 {
		return
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	h.ring = append(h.ring, logFrame{stream: stream, line: l.Line, at: at})
	h.bytes += len(l.Line)
	for h.bytes > logRingBytes && len(h.ring) > 1 {
		h.bytes -= len(h.ring[0].line)
		h.ring[0] = logFrame{}
		h.ring = h.ring[1:]
	}
	for s := range h.subs {
		if s.run != r || (stream == streamStdout && !s.stdout) {
			continue
		}
		writeFrame(&s.buf, stream, l.Line)
		if s.buf.Len() > logPendingMax {
			s.endLocked(errLogOverrun)
			continue
		}
		s.wake()
	}
}

// beginRun binds the readers waiting for the next run to r.
func (h *logHub) beginRun(r *vmRun) {
	h.mu.Lock()
	defer h.mu.Unlock()
	for s := range h.subs {
		if s.run == nil {
			s.run = r
		}
	}
}

// endRun ends r's readers once r's workload ended; a reader waiting for a
// workload's start waits for the next run when r never started one.
func (h *logHub) endRun(r *vmRun, started bool) {
	h.mu.Lock()
	defer h.mu.Unlock()
	for s := range h.subs {
		if s.run != r {
			continue
		}
		if s.next && !started {
			s.run = nil
			continue
		}
		s.endLocked(io.EOF)
	}
}

// closeAll ends every reader: the instance is removed.
func (h *logHub) closeAll() {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.closed = true
	for s := range h.subs {
		s.endLocked(io.EOF)
	}
}

// logStream is one reader of a logHub: the frames not yet read, and how
// the stream ends once they are.
type logStream struct {
	h      *logHub
	stdout bool
	// next: a run that ends before its workload started hands the stream
	// on to the next run (AttachStderr).
	next bool
	// Guarded by h.mu.
	run    *vmRun // nil: waiting for the next run
	buf    bytes.Buffer
	err    error // set: no frame is added any more; Read returns it once buf is drained
	notify chan struct{}
	unhook func() bool
}

func newLogStream(h *logHub, stdout bool) *logStream {
	return &logStream{h: h, stdout: stdout, notify: make(chan struct{}, 1)}
}

func (s *logStream) wake() {
	select {
	case s.notify <- struct{}{}:
	default:
	}
}

// endLocked ends the stream with err after what is buffered (h.mu held).
func (s *logStream) endLocked(err error) {
	if s.err == nil {
		s.err = err
	}
	delete(s.h.subs, s)
	s.wake()
}

// abort ends the stream with err at once, dropping what is buffered.
func (s *logStream) abort(err error) {
	s.h.mu.Lock()
	defer s.h.mu.Unlock()
	s.buf.Reset()
	if !errors.Is(s.err, errStreamClosed) {
		s.err = err
	}
	delete(s.h.subs, s)
	s.wake()
}

func (s *logStream) Read(p []byte) (int, error) {
	for {
		s.h.mu.Lock()
		if s.buf.Len() > 0 {
			n, _ := s.buf.Read(p)
			s.h.mu.Unlock()
			return n, nil
		}
		err := s.err
		s.h.mu.Unlock()
		if err != nil {
			return 0, err
		}
		<-s.notify
	}
}

// Close ends the stream; Read then fails.
func (s *logStream) Close() error {
	if s.unhook != nil {
		s.unhook()
	}
	s.abort(errStreamClosed)
	return nil
}
