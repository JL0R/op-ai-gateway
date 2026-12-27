// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package vm

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"op-ai-server-agent/internal/vmproto"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"
)

// testWait bounds a wait that only a broken test reaches; it is never used
// to synchronise.
const testWait = 20 * time.Second

func fakeTools() Tools {
	return Tools{QEMU: "qemu", Virtiofsd: "virtiofsd", Passt: "passt", Machine: "q35", Arch: "x86_64", Kernel: "K", Initramfs: "I"}
}

// fakeProc is a started fake process. SIGKILL ends it with code -1, and so
// does SIGTERM when termExits is set (a helper); the fake guest ends a qemu
// with exit(0) on power-off.
type fakeProc struct {
	pid       int
	cmd       LaunchCmd
	done      chan struct{}
	once      sync.Once
	l         *fakeLauncher // records signals when set
	termExits bool

	mu   sync.Mutex
	code int
	sigs []os.Signal
}

func (p *fakeProc) Pid() int { return p.pid }

func (p *fakeProc) Wait() error {
	<-p.done
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.code != 0 {
		return errors.New("fake: exit " + strconv.Itoa(p.code))
	}
	return nil
}

func (p *fakeProc) ExitCode() int {
	select {
	case <-p.done:
		p.mu.Lock()
		defer p.mu.Unlock()
		return p.code
	default:
		return -1
	}
}

func (p *fakeProc) Signal(s os.Signal) error {
	p.mu.Lock()
	p.sigs = append(p.sigs, s)
	p.mu.Unlock()
	if p.l != nil {
		p.l.record(p, s)
	}
	if s == os.Kill || (s == syscall.SIGTERM && p.termExits) {
		p.exit(-1)
	}
	return nil
}

func (p *fakeProc) exit(code int) {
	p.once.Do(func() {
		p.mu.Lock()
		p.code = code
		p.mu.Unlock()
		close(p.done)
	})
}

func (p *fakeProc) exited() bool {
	select {
	case <-p.done:
		return true
	default:
		return false
	}
}

func (p *fakeProc) killed() bool { return p.got(os.Kill) }

// got reports whether p received sig.
func (p *fakeProc) got(sig os.Signal) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	for _, s := range p.sigs {
		if s == sig {
			return true
		}
	}
	return false
}

// argValue returns the value of the first "<prefix><value>" in args.
func argValue(args []string, prefix string) string {
	for _, a := range args {
		if v, ok := strings.CutPrefix(a, prefix); ok {
			return v
		}
	}
	return ""
}

// qemuCID extracts the guest CID from a qemu argv.
func qemuCID(args []string) uint32 {
	for _, a := range args {
		if _, v, ok := strings.Cut(a, "guest-cid="); ok {
			n, _ := strconv.ParseUint(v, 10, 32)
			return uint32(n)
		}
	}
	return 0
}

// fakeLauncher starts fake processes. A virtiofsd or passt creates its
// socket file; a qemu boots its CID on the fake guest unless onQEMU says
// otherwise, and serves QMP on its socket when qmp is set.
type fakeLauncher struct {
	guest *fakeGuest
	// qmp, when set, makes every qemu serve QMP (set before the first Start).
	qmp *fakeQMP
	// helpersIgnoreTerm keeps passt and virtiofsd alive on SIGTERM.
	helpersIgnoreTerm bool

	mu    sync.Mutex
	pid   int
	procs []*fakeProc
	// onQEMU, when set, runs for each qemu before it boots; returning false
	// keeps the guest from booting (the qemu is expected to exit itself).
	onQEMU func(p *fakeProc) bool
	// events are the signals sent to the processes, "<path>:<signal>", in
	// order; sigs receives each one as well.
	events []string
	sigs   chan string
}

func (l *fakeLauncher) Start(ctx context.Context, c LaunchCmd) (Process, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	l.mu.Lock()
	l.pid++
	p := &fakeProc{pid: 1000 + l.pid, cmd: c, done: make(chan struct{}), l: l}
	p.termExits = (c.Path == fakeTools().Virtiofsd || c.Path == fakeTools().Passt) && !l.helpersIgnoreTerm
	l.procs = append(l.procs, p)
	onQEMU := l.onQEMU
	l.mu.Unlock()
	switch c.Path {
	case fakeTools().Virtiofsd:
		sock := argValue(c.Args, "--socket-path=")
		if err := os.WriteFile(sock, nil, 0o600); err != nil {
			return nil, err
		}
	case fakeTools().Passt:
		if err := os.WriteFile(passtSocketArg(c.Args), nil, 0o600); err != nil {
			return nil, err
		}
	case fakeTools().QEMU:
		if l.qmp != nil {
			if err := l.qmp.serve(qmpPathArg(c.Args), p); err != nil {
				return nil, err
			}
		}
		if onQEMU != nil && !onQEMU(p) {
			return p, nil
		}
		l.guest.boot(qemuCID(c.Args), p)
	}
	return p, nil
}

func (l *fakeLauncher) record(p *fakeProc, s os.Signal) {
	ev := p.cmd.Path + ":" + s.String()
	l.mu.Lock()
	l.events = append(l.events, ev)
	ch := l.sigs
	l.mu.Unlock()
	if ch != nil {
		ch <- ev
	}
}

// signalEvents returns the recorded signal events.
func (l *fakeLauncher) signalEvents() []string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return append([]string(nil), l.events...)
}

// passtSocketArg is the value after passt's --socket.
func passtSocketArg(args []string) string {
	for i, a := range args {
		if a == "--socket" && i+1 < len(args) {
			return args[i+1]
		}
	}
	return ""
}

// qmpPathArg is the socket path of qemu's -qmp unix:<path>,... argument.
func qmpPathArg(args []string) string {
	for i, a := range args {
		if a == "-qmp" && i+1 < len(args) {
			v := strings.TrimPrefix(args[i+1], "unix:")
			path, _, _ := strings.Cut(v, ",")
			return path
		}
	}
	return ""
}

// fakeQMP is the QMP server of every fake qemu: it answers each command
// with an empty return and, unless ignoreQuit, exits the qemu on quit after
// the reply. cmds receives every command.
type fakeQMP struct {
	ignoreQuit bool
	cmds       chan string
}

func newFakeQMP(ignoreQuit bool) *fakeQMP {
	return &fakeQMP{ignoreQuit: ignoreQuit, cmds: make(chan string, 64)}
}

func (q *fakeQMP) serve(path string, p *fakeProc) error {
	ln, err := net.Listen("unix", path)
	if err != nil {
		return err
	}
	go func() {
		<-p.done
		_ = ln.Close()
	}()
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go q.session(c, p)
		}
	}()
	return nil
}

func (q *fakeQMP) session(c net.Conn, p *fakeProc) {
	defer func() { _ = c.Close() }()
	_, _ = c.Write([]byte(`{"QMP":{"version":{},"capabilities":[]}}` + "\n"))
	sc := bufio.NewScanner(c)
	for sc.Scan() {
		var req struct {
			Execute string `json:"execute"`
		}
		_ = json.Unmarshal(sc.Bytes(), &req)
		q.cmds <- req.Execute
		_, _ = c.Write([]byte(`{"return":{}}` + "\n"))
		if req.Execute == "quit" && !q.ignoreQuit {
			p.exit(0)
			return
		}
	}
}

// waitCmd waits for the QMP command cmd.
func (q *fakeQMP) waitCmd(t *testing.T, cmd string) {
	t.Helper()
	for {
		select {
		case c := <-q.cmds:
			if c == cmd {
				return
			}
		case <-time.After(testWait):
			t.Fatalf("qemu never received QMP %s", cmd)
		}
	}
}

// started returns the processes launched with path, in start order.
func (l *fakeLauncher) started(path string) []*fakeProc {
	l.mu.Lock()
	defer l.mu.Unlock()
	var out []*fakeProc
	for _, p := range l.procs {
		if p.cmd.Path == path {
			out = append(out, p)
		}
	}
	return out
}

// prepEvent is a prepare request the fake guest received.
type prepEvent struct {
	cid uint32
	cfg vmproto.PrepareConfig
}

// startEvent is a start request the fake guest received.
type startEvent struct {
	cid uint32
	cfg vmproto.StartConfig
}

// stopEvent is a stop request the fake guest received.
type stopEvent struct {
	cid     uint32
	graceMS int
}

// fakeGuest is the in-process vmproto peer of every booted fake qemu,
// reachable through dial. Per test it can answer hello with another
// version (helloProto) and decides how to answer prepare (onPrepare),
// start (onStart) and stop (onStop).
type fakeGuest struct {
	mu  sync.Mutex
	vms map[uint32]*fakeProc
	// helloProto is the Proto of hello_ok (0 → vmproto.Version).
	helloProto int
	// helloReply, when set, replaces hello_ok.
	helloReply *vmproto.Msg
	// onPrepare answers a prepare; nil → answerPrepared.
	onPrepare func(s *guestSession, cfg vmproto.PrepareConfig)
	// onStart answers a start; nil → started.
	onStart func(s *guestSession, cfg vmproto.StartConfig)
	// onStop answers a stop; nil → exited{0}.
	onStop func(s *guestSession, st *vmproto.Stop)
	// sessions is the latest control session per CID.
	sessions map[uint32]*guestSession
	// prepares receives every prepare request, before onPrepare runs.
	prepares chan prepEvent
	// starts receives every start request, before onStart runs.
	starts chan startEvent
	// stops receives every stop request: after onStop has run, or before
	// the default exited reply.
	stops chan stopEvent
	// hellos receives the CID of every hello.
	hellos chan uint32

	// onRestart answers a restart; nil → started.
	onRestart func(s *guestSession, st *vmproto.Stop)
	// restarts receives every restart request, after onRestart has run.
	restarts chan restartEvent
	// execHold keeps every exec running until finishExec; otherwise an
	// exec ends at once with execCode. execRefuse, when set, refuses
	// every exec with that error code.
	execHold   bool
	execCode   int
	execRefuse string
	// execs is the exec table: running or finished, until exec_status
	// reports the result.
	execs map[string]*fakeExec
	// execReqs receives every exec request; statusReqs the ID of every
	// exec_status.
	execReqs   chan vmproto.Exec
	statusReqs chan string
	// dataHeaders receives the raw target header of every data connection.
	dataHeaders chan string
	// stdioBusy: a stdio attachment is open; stdioFree receives one value
	// each time one ends.
	stdioBusy bool
	stdioFree chan struct{}
}

// restartEvent is a restart request the fake guest received.
type restartEvent struct {
	s       *guestSession
	graceMS int
}

// fakeExec is one exec the fake guest runs.
type fakeExec struct {
	s       *guestSession
	running bool
	code    int
}

func newFakeGuest() *fakeGuest {
	return &fakeGuest{
		vms: map[uint32]*fakeProc{}, sessions: map[uint32]*guestSession{},
		prepares: make(chan prepEvent, 16), starts: make(chan startEvent, 64),
		stops: make(chan stopEvent, 64), hellos: make(chan uint32, 64),
		restarts: make(chan restartEvent, 16), execs: map[string]*fakeExec{},
		execReqs: make(chan vmproto.Exec, 64), statusReqs: make(chan string, 64),
		dataHeaders: make(chan string, 64), stdioFree: make(chan struct{}, 16),
	}
}

// session returns the latest control session of cid.
func (g *fakeGuest) session(cid uint32) *guestSession {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.sessions[cid]
}

func (g *fakeGuest) boot(cid uint32, p *fakeProc) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.vms[cid] = p
}

// dial is the fake VsockDialer: a pipe to the guest of a running qemu.
func (g *fakeGuest) dial(ctx context.Context, cid, port uint32) (net.Conn, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	g.mu.Lock()
	p := g.vms[cid]
	g.mu.Unlock()
	if p == nil || p.exited() || (port != vmproto.ControlPort && port != vmproto.DataPort) {
		return nil, errors.New("fake vsock: connection reset")
	}
	a, b := net.Pipe()
	if port == vmproto.DataPort {
		go g.serveData(b)
		return a, nil
	}
	go g.serve(&guestSession{c: b, vm: p, cid: cid})
	return a, nil
}

// serveData is the guest's data port: it records the target header, then
// echoes what it reads for "tcp <port>" and for the one "stdio" attachment
// at a time (a second one is refused busy).
func (g *fakeGuest) serveData(c net.Conn) {
	defer func() { _ = c.Close() }()
	var line []byte
	one := make([]byte, 1)
	for len(line) < 64 {
		if _, err := io.ReadFull(c, one); err != nil {
			return
		}
		if one[0] == '\n' {
			break
		}
		line = append(line, one[0])
	}
	hdr := string(line)
	g.dataHeaders <- hdr + "\n"
	switch {
	case strings.HasPrefix(hdr, "tcp "):
		_ = vmproto.WriteTargetReply(c, "ok")
		_, _ = io.Copy(c, c)
	case hdr == "stdio":
		g.mu.Lock()
		busy := g.stdioBusy
		g.stdioBusy = true
		g.mu.Unlock()
		if busy {
			_ = vmproto.WriteTargetReply(c, "busy")
			return
		}
		_ = vmproto.WriteTargetReply(c, "ok")
		_, _ = io.Copy(c, c)
		g.mu.Lock()
		g.stdioBusy = false
		g.mu.Unlock()
		g.stdioFree <- struct{}{}
	default:
		_ = vmproto.WriteTargetReply(c, "bad_target")
	}
}

// exec runs one fake exec: refused, held, or ended at once.
func (g *fakeGuest) exec(s *guestSession, e vmproto.Exec) {
	g.execReqs <- e
	g.mu.Lock()
	refuse, hold, code := g.execRefuse, g.execHold, g.execCode
	if refuse == "" {
		g.execs[e.ID] = &fakeExec{s: s, running: hold, code: code}
	}
	g.mu.Unlock()
	switch {
	case refuse != "":
		s.send(vmproto.Msg{Type: "error", Error: &vmproto.Error{Code: refuse}})
	case !hold:
		s.send(vmproto.Msg{Type: "exec_result", ExecResult: &vmproto.ExecResult{ID: e.ID, Code: code}})
	}
}

// execStatus answers exec_status as the real guest does: running, or the
// result (then forgotten), or exec_unknown.
func (g *fakeGuest) execStatus(s *guestSession, id string) {
	g.statusReqs <- id
	g.mu.Lock()
	fe := g.execs[id]
	if fe != nil && !fe.running {
		delete(g.execs, id)
	}
	g.mu.Unlock()
	switch {
	case fe == nil:
		s.send(vmproto.Msg{Type: "error", Error: &vmproto.Error{Code: "exec_unknown"}})
	case fe.running:
		s.send(vmproto.Msg{Type: "exec_result", ExecResult: &vmproto.ExecResult{ID: id, Running: true}})
	default:
		s.send(vmproto.Msg{Type: "exec_result", ExecResult: &vmproto.ExecResult{ID: id, Code: fe.code}})
	}
}

// finishExec ends a held exec with code and sends its result to the
// session that asked.
func (g *fakeGuest) finishExec(t *testing.T, id string, code int) {
	t.Helper()
	g.mu.Lock()
	fe := g.execs[id]
	if fe != nil {
		fe.running, fe.code = false, code
	}
	g.mu.Unlock()
	if fe == nil {
		t.Fatalf("no exec %s", id)
	}
	fe.s.send(vmproto.Msg{Type: "exec_result", ExecResult: &vmproto.ExecResult{ID: id, Code: code}})
}

// guestSession is one control connection on the guest side.
type guestSession struct {
	c   net.Conn
	vm  *fakeProc
	cid uint32
	wmu sync.Mutex
}

func (s *guestSession) send(m vmproto.Msg) {
	s.wmu.Lock()
	defer s.wmu.Unlock()
	_ = vmproto.WriteMsg(s.c, m)
}

// awaitClose blocks until the agent closes the connection (or it fails).
func (s *guestSession) awaitClose() {
	_, _ = io.Copy(io.Discard, s.c)
}

func (g *fakeGuest) serve(s *guestSession) {
	defer func() { _ = s.c.Close() }()
	m, err := vmproto.ReadMsg(s.c)
	if err != nil || m.Type != "hello" {
		return
	}
	select {
	case g.hellos <- s.cid:
	default:
	}
	g.mu.Lock()
	proto, reply, onPrepare, onStart, onStop, onRestart := g.helloProto, g.helloReply, g.onPrepare, g.onStart, g.onStop, g.onRestart
	g.sessions[s.cid] = s
	g.mu.Unlock()
	if proto == 0 {
		proto = vmproto.Version
	}
	if reply != nil {
		s.send(*reply)
		s.awaitClose()
		return
	}
	s.send(vmproto.Msg{Type: "hello_ok", Hello: &vmproto.Hello{Proto: proto}})
	for {
		m, err = vmproto.ReadMsg(s.c)
		if err != nil {
			return
		}
		switch {
		case m.Type == "prepare" && m.Prepare != nil:
			g.prepares <- prepEvent{cid: s.cid, cfg: *m.Prepare}
			if onPrepare == nil {
				onPrepare = answerPrepared
			}
			onPrepare(s, *m.Prepare)
			return
		case m.Type == "start" && m.Start != nil:
			g.starts <- startEvent{cid: s.cid, cfg: *m.Start}
			if onStart == nil {
				s.send(vmproto.Msg{Type: "started"})
				continue
			}
			onStart(s, *m.Start)
		case m.Type == "stop":
			ev := stopEvent{cid: s.cid}
			if m.Stop != nil {
				ev.graceMS = m.Stop.GraceMS
			}
			if onStop == nil {
				// Recorded before the reply, so it is seen before the
				// agent moves on.
				g.stops <- ev
				s.send(vmproto.Msg{Type: "exited", Exited: &vmproto.Exited{Code: 0}})
				continue
			}
			// Recorded after onStop, so a timer it arms is armed then.
			onStop(s, m.Stop)
			g.stops <- ev
		case m.Type == "restart":
			ev := restartEvent{s: s}
			if m.Stop != nil {
				ev.graceMS = m.Stop.GraceMS
			}
			if onRestart == nil {
				s.send(vmproto.Msg{Type: "started"})
			} else {
				onRestart(s, m.Stop)
			}
			g.restarts <- ev
		case m.Type == "exec" && m.Exec != nil:
			g.exec(s, *m.Exec)
		case m.Type == "exec_status" && m.Exec != nil:
			g.execStatus(s, m.Exec.ID)
		default:
			return
		}
	}
}

// waitStart returns the next start request the guest received.
func (g *fakeGuest) waitStart(t *testing.T) startEvent {
	t.Helper()
	select {
	case e := <-g.starts:
		return e
	case <-time.After(testWait):
		t.Fatal("the guest never received start")
		return startEvent{}
	}
}

// waitStop returns the next stop request the guest received.
func (g *fakeGuest) waitStop(t *testing.T) stopEvent {
	t.Helper()
	select {
	case e := <-g.stops:
		return e
	case <-time.After(testWait):
		t.Fatal("the guest never received stop")
		return stopEvent{}
	}
}

// answerPrepared is the real guest's success path: prepared, then wait for
// the agent to close, then power off.
func answerPrepared(s *guestSession, _ vmproto.PrepareConfig) {
	s.send(vmproto.Msg{Type: "prepared", Prepared: &vmproto.Prepared{Bytes: 4096}})
	s.awaitClose()
	s.vm.exit(0)
}

// answerError sends one error frame and stays up until the agent leaves.
func answerError(code string) func(*guestSession, vmproto.PrepareConfig) {
	return func(s *guestSession, _ vmproto.PrepareConfig) {
		s.send(vmproto.Msg{Type: "error", Error: &vmproto.Error{Code: code}})
		s.awaitClose()
	}
}

// answerNever holds the prepare until the agent closes the connection.
func answerNever(s *guestSession, _ vmproto.PrepareConfig) { s.awaitClose() }

// answerAfter holds the prepare until release is closed, then succeeds.
func answerAfter(release <-chan struct{}) func(*guestSession, vmproto.PrepareConfig) {
	return func(s *guestSession, cfg vmproto.PrepareConfig) {
		<-release
		answerPrepared(s, cfg)
	}
}

// waitPrepare returns the next prepare request the guest received.
func (g *fakeGuest) waitPrepare(t *testing.T) prepEvent {
	t.Helper()
	select {
	case e := <-g.prepares:
		return e
	case <-time.After(testWait):
		t.Fatal("the guest never received prepare")
		return prepEvent{}
	}
}

// sockDirsOf lists <dir>/sock/*.
func sockDirsOf(t *testing.T, dir string) []string {
	t.Helper()
	m, err := filepath.Glob(filepath.Join(dir, "sock", "*"))
	if err != nil {
		t.Fatal(err)
	}
	return m
}
