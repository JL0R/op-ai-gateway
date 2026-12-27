// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package vm

import (
	"context"
	"errors"
	"io"
	"net"
	"op-ai-server-agent/internal/vmproto"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

// testWait bounds a wait that only a broken test reaches; it is never used
// to synchronise.
const testWait = 20 * time.Second

func fakeTools() Tools {
	return Tools{QEMU: "qemu", Virtiofsd: "virtiofsd", Passt: "passt", Machine: "q35", Arch: "x86_64", Kernel: "K", Initramfs: "I"}
}

// fakeProc is a started fake process. SIGKILL ends it with code -1; the
// fake guest ends a qemu with exit(0) on power-off.
type fakeProc struct {
	pid  int
	cmd  LaunchCmd
	done chan struct{}
	once sync.Once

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
	if s == os.Kill {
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

func (p *fakeProc) killed() bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	for _, s := range p.sigs {
		if s == os.Kill {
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

// fakeLauncher starts fake processes. A virtiofsd creates its socket file;
// a qemu boots its CID on the fake guest unless onQEMU says otherwise.
type fakeLauncher struct {
	guest *fakeGuest

	mu    sync.Mutex
	pid   int
	procs []*fakeProc
	// onQEMU, when set, runs for each qemu before it boots; returning false
	// keeps the guest from booting (the qemu is expected to exit itself).
	onQEMU func(p *fakeProc) bool
}

func (l *fakeLauncher) Start(ctx context.Context, c LaunchCmd) (Process, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	l.mu.Lock()
	l.pid++
	p := &fakeProc{pid: 1000 + l.pid, cmd: c, done: make(chan struct{})}
	l.procs = append(l.procs, p)
	onQEMU := l.onQEMU
	l.mu.Unlock()
	switch c.Path {
	case fakeTools().Virtiofsd:
		sock := argValue(c.Args, "--socket-path=")
		if err := os.WriteFile(sock, nil, 0o600); err != nil {
			return nil, err
		}
	case fakeTools().QEMU:
		if onQEMU != nil && !onQEMU(p) {
			return p, nil
		}
		l.guest.boot(qemuCID(c.Args), p)
	}
	return p, nil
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

// fakeGuest is the in-process vmproto peer of every booted fake qemu,
// reachable through dial. Per test it can answer hello with another
// version (helloProto) and decides how to answer prepare (onPrepare).
type fakeGuest struct {
	mu  sync.Mutex
	vms map[uint32]*fakeProc
	// helloProto is the Proto of hello_ok (0 → vmproto.Version).
	helloProto int
	// helloReply, when set, replaces hello_ok.
	helloReply *vmproto.Msg
	// onPrepare answers a prepare; nil → answerPrepared.
	onPrepare func(s *guestSession, cfg vmproto.PrepareConfig)
	// prepares receives every prepare request, before onPrepare runs.
	prepares chan prepEvent
}

func newFakeGuest() *fakeGuest {
	return &fakeGuest{vms: map[uint32]*fakeProc{}, prepares: make(chan prepEvent, 16)}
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
	if p == nil || p.exited() || port != vmproto.ControlPort {
		return nil, errors.New("fake vsock: connection reset")
	}
	a, b := net.Pipe()
	go g.serve(&guestSession{c: b, vm: p, cid: cid})
	return a, nil
}

// guestSession is one control connection on the guest side.
type guestSession struct {
	c   net.Conn
	vm  *fakeProc
	cid uint32
}

func (s *guestSession) send(m vmproto.Msg) { _ = vmproto.WriteMsg(s.c, m) }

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
	g.mu.Lock()
	proto, reply, onPrepare := g.helloProto, g.helloReply, g.onPrepare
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
	m, err = vmproto.ReadMsg(s.c)
	if err != nil || m.Type != "prepare" || m.Prepare == nil {
		return
	}
	g.prepares <- prepEvent{cid: s.cid, cfg: *m.Prepare}
	if onPrepare == nil {
		onPrepare = answerPrepared
	}
	onPrepare(s, *m.Prepare)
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
