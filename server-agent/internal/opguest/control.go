// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package opguest

import (
	"container/list"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"op-ai-server-agent/internal/vmproto"
	"os"
	"sync"
	"syscall"
	"time"
)

// guestLogRingBytes bounds the workload log lines queued for the agent while
// no control connection drains them; the oldest are dropped first.
const guestLogRingBytes = 256 << 10

// Guest is the op-guest runtime of one VM: the control and data servers and
// the supervisor of its one workload.
type Guest struct {
	starter       Starter
	clock         clock
	setup         func(vmproto.StartConfig) (string, error)
	prepare       func(vmproto.PrepareConfig) (int64, error)
	afterPrepared func(net.Conn)
	console       io.Writer // failure details; never sent to the agent

	helloMu sync.Mutex // serialises the replacement of the control connection

	mu   sync.Mutex
	cond *sync.Cond // queue or connection changed; waited on by the writer
	conn *ctrlConn  // the active control connection, nil while none
	idle chan struct{}
	q    outQueue

	cfg        *vmproto.StartConfig // set by the first start
	ready      bool                 // the root is set up and env, dir and cred resolved
	env        []string
	dir        string
	cred       Cred
	wl         *workload
	restarting bool
	lastExit   *vmproto.Exited
	execs      map[string]*execState
	execsDone  []string // finished exec ids, oldest first
}

// GuestOptions configures a Guest.
type GuestOptions struct {
	Starter Starter
	// LogRingBytes bounds the queued log lines; 0 means guestLogRingBytes.
	LogRingBytes int

	clock clock // tests only; nil → realClock{}
	// console receives failure details (tests only; nil → os.Stderr, the
	// serial console).
	console io.Writer
	// setup prepares the workload root on the first start (in run mode the
	// mounts, network and resolv.conf) and returns it; nil → no root.
	setup func(vmproto.StartConfig) (string, error)
	// prepare builds the rootfs in prepare mode; nil → not a preparation VM.
	prepare func(vmproto.PrepareConfig) (int64, error)
	// afterPrepared runs once the prepared frame is written (power-off).
	afterPrepared func(net.Conn)
}

// NewGuest returns a Guest with no control connection and no workload.
func NewGuest(o GuestOptions) *Guest {
	g := &Guest{
		starter:       o.Starter,
		clock:         o.clock,
		setup:         o.setup,
		prepare:       o.prepare,
		afterPrepared: o.afterPrepared,
		console:       o.console,
		idle:          make(chan struct{}),
		execs:         map[string]*execState{},
	}
	if g.clock == nil {
		g.clock = realClock{}
	}
	if g.console == nil {
		g.console = os.Stderr
	}
	g.cond = sync.NewCond(&g.mu)
	close(g.idle)
	g.q.limit = o.LogRingBytes
	if g.q.limit <= 0 {
		g.q.limit = guestLogRingBytes
	}
	return g
}

// ctrlConn is one control connection that completed its hello.
type ctrlConn struct {
	c    net.Conn
	done chan struct{} // closed when its writer has stopped
}

// ServeControl accepts control connections until ctx ends (then it returns
// nil) or l fails. One connection is active at a time: a new valid hello
// replaces it, and replies already queued for the old one are dropped.
// Events (log lines and the workload's exit) survive a reconnect.
func (g *Guest) ServeControl(ctx context.Context, l net.Listener) error {
	stop := context.AfterFunc(ctx, func() {
		_ = l.Close()
		g.mu.Lock()
		cc := g.conn
		g.mu.Unlock()
		if cc != nil {
			g.dropConn(cc)
		}
	})
	defer stop()
	for {
		c, err := l.Accept()
		if err != nil {
			if ctx.Err() != nil {
				return nil
			}
			return err
		}
		go g.handleControl(c)
	}
}

func (g *Guest) handleControl(c net.Conn) {
	m, err := vmproto.ReadMsg(c)
	if err != nil {
		_ = c.Close()
		return
	}
	switch {
	case m.Type != "hello" || m.Hello == nil:
		refuse(c, "hello_required")
		return
	case vmproto.CheckHello(*m.Hello) != nil:
		refuse(c, "guest_mismatch")
		return
	}
	cc := &ctrlConn{c: c, done: make(chan struct{})}
	g.install(cc)
	for {
		m, err := vmproto.ReadMsg(c)
		if err != nil {
			g.dropConn(cc)
			return
		}
		g.dispatch(cc, m)
	}
}

func refuse(c net.Conn, code string) {
	_ = vmproto.WriteMsg(c, errMsg(code))
	_ = c.Close()
}

func errMsg(code string) vmproto.Msg {
	return vmproto.Msg{Type: "error", Error: &vmproto.Error{Code: code}}
}

// install makes cc the active connection after the old one's writer has
// stopped, so frames keep their order across the switch.
func (g *Guest) install(cc *ctrlConn) {
	g.helloMu.Lock()
	defer g.helloMu.Unlock()
	g.mu.Lock()
	old := g.conn
	g.mu.Unlock()
	if old != nil {
		g.dropConn(old)
		<-old.done
	}
	g.mu.Lock()
	g.conn = cc
	g.idle = make(chan struct{})
	g.q.pushFront(outEntry{msg: vmproto.Msg{Type: "hello_ok", Hello: &vmproto.Hello{Proto: vmproto.Version}}, to: cc})
	g.cond.Broadcast()
	g.mu.Unlock()
	go g.writeLoop(cc)
}

// dropConn retires cc if it is still the active connection and closes it.
func (g *Guest) dropConn(cc *ctrlConn) {
	g.mu.Lock()
	if g.conn == cc {
		g.conn = nil
		g.q.dropReplies()
		close(g.idle)
		g.cond.Broadcast()
	}
	g.mu.Unlock()
	_ = cc.c.Close()
}

// writeLoop writes queued frames to cc until it is no longer active. A
// frame whose write fails stays queued if it is an event.
func (g *Guest) writeLoop(cc *ctrlConn) {
	defer close(cc.done)
	for {
		g.mu.Lock()
		for g.conn == cc && g.q.empty() {
			g.cond.Wait()
		}
		if g.conn != cc {
			g.mu.Unlock()
			return
		}
		e := g.q.pop(g.clock.Now())
		g.mu.Unlock()
		if err := vmproto.WriteMsg(cc.c, e.msg); err != nil {
			if e.to == nil {
				g.mu.Lock()
				g.q.pushFront(e)
				g.mu.Unlock()
			}
			g.dropConn(cc)
			return
		}
		if e.after != nil {
			e.after(cc.c)
		}
	}
}

// reply queues m for cc only; it is dropped if cc is gone by then.
func (g *Guest) reply(cc *ctrlConn, m vmproto.Msg) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.replyLocked(cc, m)
}

func (g *Guest) replyLocked(cc *ctrlConn, m vmproto.Msg) {
	if g.conn == cc {
		g.q.push(outEntry{msg: m, to: cc})
		g.cond.Broadcast()
	}
}

// emitLocked queues an event for whichever connection is active, now or
// after a reconnect.
func (g *Guest) emitLocked(m vmproto.Msg) {
	g.q.push(outEntry{msg: m})
	g.cond.Broadcast()
}

func (g *Guest) emitLog(stream string, line []byte) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.emitLocked(vmproto.Msg{Type: "log", Log: &vmproto.Log{Stream: stream, Line: line, At: g.clock.Now()}})
}

func (g *Guest) dispatch(cc *ctrlConn, m vmproto.Msg) {
	switch m.Type {
	case "start":
		if m.Start == nil {
			g.reply(cc, errMsg("bad_request"))
			return
		}
		g.start(cc, *m.Start)
	case "stop":
		g.stop(cc, graceOf(m.Stop))
	case "restart":
		go g.restart(cc, graceOf(m.Stop))
	case "signal":
		if m.Signal == nil {
			g.reply(cc, errMsg("bad_request"))
			return
		}
		g.signal(cc, m.Signal.Name)
	case "exec":
		if m.Exec == nil || m.Exec.ID == "" || len(m.Exec.Argv) == 0 {
			g.reply(cc, errMsg("bad_request"))
			return
		}
		g.exec(cc, *m.Exec)
	case "exec_status":
		if m.Exec == nil || m.Exec.ID == "" {
			g.reply(cc, errMsg("bad_request"))
			return
		}
		g.execStatus(cc, m.Exec.ID)
	case "prepare":
		if g.prepare == nil || m.Prepare == nil {
			g.reply(cc, errMsg("not_prepare_mode"))
			return
		}
		go g.runPrepare(cc, *m.Prepare)
	default:
		g.reply(cc, errMsg("unknown_type"))
	}
}

// defaultGrace applies to a stop or restart without a payload.
const defaultGrace = 10 * time.Second

func graceOf(s *vmproto.Stop) time.Duration {
	if s == nil {
		return defaultGrace
	}
	return max(time.Duration(s.GraceMS)*time.Millisecond, 0)
}

// runPrepare builds the rootfs, answers prepared and then lets the guest
// power off. A failure sends only the code: the error text carries image
// entry names, which are untrusted, so it goes to the console alone.
func (g *Guest) runPrepare(cc *ctrlConn, cfg vmproto.PrepareConfig) {
	n, err := g.prepare(cfg)
	if err != nil {
		fmt.Fprintf(g.console, "op-guest: prepare: %v\n", err)
		g.reply(cc, errMsg(prepareCode(err)))
		return
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.conn == cc {
		g.q.push(outEntry{msg: vmproto.Msg{Type: "prepared", Prepared: &vmproto.Prepared{Bytes: n}}, to: cc, after: g.afterPrepared})
		g.cond.Broadcast()
	}
}

// prepareCode is the stable code of a failed preparation: a full rootfs
// image, a malformed or escaping layer, or the fallback.
func prepareCode(err error) string {
	switch {
	case errors.Is(err, syscall.ENOSPC):
		return vmproto.CodeRootfsNoSpace
	case errors.Is(err, ErrLayerInvalid), errors.Is(err, ErrEscape):
		return vmproto.CodeLayerInvalid
	}
	return vmproto.CodeRootfsPrepareFailed
}

// outEntry is one queued frame: a reply for one connection (to set) or an
// event for any (to nil). after runs once the frame is written.
type outEntry struct {
	msg   vmproto.Msg
	to    *ctrlConn
	after func(net.Conn)
}

func (e outEntry) logBytes() int {
	if e.msg.Type != "log" || e.msg.Log == nil {
		return 0
	}
	return len(e.msg.Log.Line)
}

// outQueue keeps frames in order. Log lines count against limit; past it
// the oldest log lines are dropped and one stderr notice with the count is
// sent ahead of what is left. Other frames are never dropped by the bound.
type outQueue struct {
	all          list.List // of outEntry
	logs         list.List // of *list.Element in all, oldest first
	limit        int
	logBytes     int
	droppedLines int
	droppedBytes int
}

func (q *outQueue) empty() bool { return q.all.Len() == 0 && q.droppedLines == 0 }

func (q *outQueue) push(e outEntry) {
	el := q.all.PushBack(e)
	if n := e.logBytes(); n > 0 {
		q.logs.PushBack(el)
		q.logBytes += n
		q.trim()
	}
}

func (q *outQueue) pushFront(e outEntry) {
	el := q.all.PushFront(e)
	if n := e.logBytes(); n > 0 {
		q.logs.PushFront(el)
		q.logBytes += n
		q.trim()
	}
}

func (q *outQueue) trim() {
	for q.logBytes > q.limit {
		first := q.logs.Front()
		el := first.Value.(*list.Element)
		n := el.Value.(outEntry).logBytes()
		q.logs.Remove(first)
		q.all.Remove(el)
		q.logBytes -= n
		q.droppedLines++
		q.droppedBytes += n
	}
}

// pop returns the next frame. The drop notice goes ahead of the oldest
// log line left (or alone once nothing else is queued), so it sits where
// the dropped lines were. The queue must not be empty.
func (q *outQueue) pop(now time.Time) outEntry {
	front := q.all.Front()
	if q.droppedLines > 0 && (front == nil || front.Value.(outEntry).logBytes() > 0) {
		line := fmt.Sprintf("op-guest: dropped %d log lines (%d bytes) the agent did not read in time\n", q.droppedLines, q.droppedBytes)
		q.droppedLines, q.droppedBytes = 0, 0
		return outEntry{msg: vmproto.Msg{Type: "log", Log: &vmproto.Log{Stream: "stderr", Line: []byte(line), At: now}}}
	}
	e := front.Value.(outEntry)
	q.all.Remove(front)
	if n := e.logBytes(); n > 0 {
		q.logs.Remove(q.logs.Front())
		q.logBytes -= n
	}
	return e
}

// dropReplies removes every reply; only events outlive their connection.
func (q *outQueue) dropReplies() {
	for el := q.all.Front(); el != nil; {
		nextEl := el.Next()
		if el.Value.(outEntry).to != nil {
			q.all.Remove(el)
		}
		el = nextEl
	}
}
