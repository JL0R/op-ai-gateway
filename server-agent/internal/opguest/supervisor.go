// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package opguest

import (
	"bufio"
	"bytes"
	"errors"
	"fmt"
	"io"
	"op-ai-server-agent/internal/vmproto"
	"os"
	"slices"
	"strings"
	"sync"
	"syscall"
	"time"
)

// Starter starts a process in the workload root as cred, in dir.
type Starter interface {
	Start(argv, env []string, dir string, cred Cred, stdio bool) (Proc, error)
}

// Proc is a started process. Stdin is nil unless it was started with stdio.
// Stdout and Stderr end at EOF once the process (and whatever shares its
// output) is gone; a reader that is also an io.Closer is closed after EOF.
type Proc interface {
	Pid() int
	Wait() (code int, signal string)
	Signal(os.Signal) error
	Stdin() io.WriteCloser
	Stdout() io.Reader
	Stderr() io.Reader
}

const (
	// maxLogLine splits longer output lines into frames of this size.
	maxLogLine = 16 << 10
	// logDrainTimeout bounds how long an exit waits for the output pipes to
	// reach EOF; a daemonised child may hold them open.
	logDrainTimeout = 2 * time.Second
	// maxExecResults bounds the finished exec results kept for exec_status.
	maxExecResults = 64
)

// workload is one run of the start config; a restart makes a new one.
type workload struct {
	proc      Proc
	done      chan struct{} // closed once the exit is recorded
	exited    bool
	quiet     bool // the exit is part of a restart: no exited frame
	killTimer timer
	stdio     *stdioSession // nil unless the workload speaks stdio
}

type execState struct {
	running bool
	code    int
	done    chan struct{}
}

// ErrExecNotFound marks a start whose executable is not in the image (or not
// in its PATH): the guest's exec_not_found code.
var ErrExecNotFound = errors.New("opguest: executable not found")

// startCode is the stable code of a failed launch.
func startCode(err error) string {
	if errors.Is(err, ErrExecNotFound) {
		return vmproto.CodeExecNotFound
	}
	return vmproto.CodeStartFailed
}

// codeError carries the stable code sent to the agent; err is the detail,
// which goes to the guest console only.
type codeError struct {
	code string
	err  error
}

func (e *codeError) Error() string { return e.code + ": " + e.err.Error() }

func (g *Guest) fail(cc *ctrlConn, code string, err error) {
	fmt.Fprintf(g.console, "op-guest: %s: %v\n", code, err)
	g.reply(cc, errMsg(code))
}

func (g *Guest) start(cc *ctrlConn, cfg vmproto.StartConfig) {
	if len(cfg.Argv) == 0 {
		g.reply(cc, errMsg("bad_request"))
		return
	}
	g.mu.Lock()
	if g.cfg != nil {
		g.replyLocked(cc, errMsg("already_started"))
		g.mu.Unlock()
		return
	}
	g.cfg = &cfg
	g.mu.Unlock()

	if err := g.resolve(cfg); err != nil {
		var ce *codeError
		if errors.As(err, &ce) {
			g.fail(cc, ce.code, ce.err)
		}
		return
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	if err := g.launchLocked(cfg); err != nil {
		code := startCode(err)
		fmt.Fprintf(g.console, "op-guest: %s: %v\n", code, err)
		g.replyLocked(cc, errMsg(code))
		return
	}
	g.replyLocked(cc, vmproto.Msg{Type: "started"})
}

// resolve sets up the root once and fixes the env, dir and cred every run
// of the workload (and every exec) uses.
func (g *Guest) resolve(cfg vmproto.StartConfig) error {
	root := ""
	if g.setup != nil {
		r, err := g.setup(cfg)
		if err != nil {
			return &codeError{vmproto.CodeSetupFailed, err}
		}
		root = r
	}
	img, err := imageEnv(root)
	if err != nil {
		return &codeError{vmproto.CodeBadImageConfig, err}
	}
	cred, err := ResolveUser(root, cfg.User)
	if err != nil {
		return &codeError{vmproto.CodeUserUnknown, err}
	}
	home, err := homeDir(root, cred.UID)
	if err != nil {
		return &codeError{vmproto.CodeUserUnknown, err}
	}
	dir := cfg.WorkingDir
	if dir == "" {
		dir = "/"
	}
	if err := makeWorkdir(root, dir); err != nil {
		return &codeError{vmproto.CodeWorkdirMissing, err}
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	g.env, g.dir, g.cred, g.ready = withHome(MergeEnv(img, cfg.Env), home), dir, cred, true
	return nil
}

// makeWorkdir creates a missing working dir inside root, root-owned with
// mode 0755, as Docker does when it creates a container. A root of "" (a
// guest without a root filesystem, as in tests) has nothing to create.
func makeWorkdir(root, dir string) error {
	if root == "" {
		return nil
	}
	p, err := scopedPath(root, dir)
	if err != nil {
		return err
	}
	return os.MkdirAll(p, 0o755)
}

// launchLocked starts a run of cfg and its output pumps. The caller holds
// g.mu, so a reply it queues next precedes the run's first log line.
func (g *Guest) launchLocked(cfg vmproto.StartConfig) error {
	p, err := g.starter.Start(cfg.Argv, g.env, g.dir, g.cred, cfg.Stdio)
	if err != nil {
		return err
	}
	if old := g.wl; old != nil && old.stdio != nil {
		old.stdio.retire()
	}
	wl := &workload{proc: p, done: make(chan struct{})}
	var pumps sync.WaitGroup
	pumps.Go(func() { g.pumpLines(p.Stderr(), "stderr") })
	if cfg.Stdio {
		wl.stdio = newStdioSession(p.Stdin(), p.Stdout())
	} else {
		pumps.Go(func() { g.pumpLines(p.Stdout(), "stdout") })
	}
	g.wl = wl
	go g.supervise(wl, &pumps)
	return nil
}

// supervise records the run's exit once its log output is drained, so the
// exited frame follows the last log line.
func (g *Guest) supervise(wl *workload, pumps *sync.WaitGroup) {
	code, sig := wl.proc.Wait()
	g.waitDrained(pumps)
	g.mu.Lock()
	wl.exited = true
	if wl.killTimer != nil {
		wl.killTimer.Stop()
	}
	g.lastExit = &vmproto.Exited{Code: code, Signal: sig}
	if !wl.quiet {
		g.emitLocked(vmproto.Msg{Type: "exited", Exited: &vmproto.Exited{Code: code, Signal: sig}})
	}
	close(wl.done)
	g.mu.Unlock()
	if wl.stdio != nil {
		wl.stdio.end()
	}
}

func (g *Guest) waitDrained(pumps *sync.WaitGroup) {
	drained := make(chan struct{})
	go func() {
		pumps.Wait()
		close(drained)
	}()
	expired := make(chan struct{})
	t := g.clock.AfterFunc(logDrainTimeout, func() { close(expired) })
	select {
	case <-drained:
	case <-expired:
	}
	t.Stop()
}

// pumpLines turns r into log frames of at most maxLogLine bytes, each line
// with its newline.
func (g *Guest) pumpLines(r io.Reader, stream string) {
	if r == nil {
		return
	}
	defer closeReader(r)
	br := bufio.NewReaderSize(r, maxLogLine)
	for {
		line, err := br.ReadSlice('\n')
		if len(line) > 0 {
			g.emitLog(stream, bytes.Clone(line))
		}
		if err != nil && !errors.Is(err, bufio.ErrBufferFull) {
			return
		}
	}
}

func drain(r io.Reader) {
	if r == nil {
		return
	}
	_, _ = io.Copy(io.Discard, r)
	closeReader(r)
}

func closeReader(r io.Reader) {
	if c, ok := r.(io.Closer); ok {
		_ = c.Close()
	}
}

// stop sends SIGTERM now and SIGKILL after grace if the run is still alive.
// Its answer is the exited event; a run that already ended answers with
// its recorded exit.
func (g *Guest) stop(cc *ctrlConn, grace time.Duration) {
	g.mu.Lock()
	wl := g.wl
	switch {
	case wl == nil:
		g.replyLocked(cc, errMsg("not_started"))
		g.mu.Unlock()
		return
	case wl.exited:
		ex := *g.lastExit
		g.replyLocked(cc, vmproto.Msg{Type: "exited", Exited: &ex})
		g.mu.Unlock()
		return
	}
	g.armKillLocked(wl, grace)
	g.mu.Unlock()
	g.terminate(wl, grace)
}

// armKillLocked starts the grace timer before SIGTERM is sent, so the grace
// counts from the moment the workload is asked to stop. A second stop keeps
// the first deadline.
func (g *Guest) armKillLocked(wl *workload, grace time.Duration) {
	if wl.killTimer == nil && grace > 0 {
		wl.killTimer = g.clock.AfterFunc(grace, func() { g.killIfAlive(wl) })
	}
}

func (g *Guest) terminate(wl *workload, grace time.Duration) {
	_ = wl.proc.Signal(syscall.SIGTERM)
	if grace == 0 {
		g.killIfAlive(wl)
	}
}

func (g *Guest) killIfAlive(wl *workload) {
	g.mu.Lock()
	alive := !wl.exited
	g.mu.Unlock()
	if alive {
		_ = wl.proc.Signal(syscall.SIGKILL)
	}
}

func (g *Guest) signal(cc *ctrlConn, name string) {
	sig, ok := signalByName(normalizeSignal(name))
	if !ok {
		g.reply(cc, errMsg("bad_signal"))
		return
	}
	g.mu.Lock()
	wl := g.wl
	if wl == nil || wl.exited {
		g.replyLocked(cc, errMsg("not_running"))
		g.mu.Unlock()
		return
	}
	g.mu.Unlock()
	if err := wl.proc.Signal(sig); err != nil {
		g.fail(cc, "signal_failed", err)
	}
}

// normalizeSignal maps "hup", "HUP" and "SIGHUP" to "SIGHUP".
func normalizeSignal(name string) string {
	n := strings.ToUpper(name)
	if !strings.HasPrefix(n, "SIG") {
		n = "SIG" + n
	}
	return n
}

// restart stops the current run like stop (without its exited frame) and
// starts the start config again, answering started.
func (g *Guest) restart(cc *ctrlConn, grace time.Duration) {
	g.mu.Lock()
	switch {
	case !g.ready:
		g.replyLocked(cc, errMsg("not_started"))
		g.mu.Unlock()
		return
	case g.restarting:
		g.replyLocked(cc, errMsg("busy"))
		g.mu.Unlock()
		return
	}
	g.restarting = true
	cfg := *g.cfg
	wl := g.wl
	alive := wl != nil && !wl.exited
	if alive {
		wl.quiet = true
		g.armKillLocked(wl, grace)
	}
	g.mu.Unlock()
	if alive {
		g.terminate(wl, grace)
		<-wl.done
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	g.restarting = false
	if err := g.launchLocked(cfg); err != nil {
		code := startCode(err)
		fmt.Fprintf(g.console, "op-guest: %s: %v\n", code, err)
		g.replyLocked(cc, errMsg(code))
		return
	}
	g.replyLocked(cc, vmproto.Msg{Type: "started"})
}

// exec runs a command with the workload's env, dir and user. Its result is
// sent to the asker when it ends and kept for exec_status either way.
func (g *Guest) exec(cc *ctrlConn, e vmproto.Exec) {
	g.mu.Lock()
	if !g.ready {
		g.replyLocked(cc, errMsg("not_started"))
		g.mu.Unlock()
		return
	}
	if _, dup := g.execs[e.ID]; dup {
		g.replyLocked(cc, errMsg("exec_duplicate"))
		g.mu.Unlock()
		return
	}
	st := &execState{running: true, done: make(chan struct{})}
	g.execs[e.ID] = st
	env, dir, cred := g.env, g.dir, g.cred
	g.mu.Unlock()

	p, err := g.starter.Start(e.Argv, env, dir, cred, false)
	if err != nil {
		fmt.Fprintf(g.console, "op-guest: exec %s: %v\n", e.ID, err)
		g.finishExec(cc, e.ID, st, 127) // the shell's "command not found"
		return
	}
	go func() {
		var pumps sync.WaitGroup
		pumps.Go(func() { drain(p.Stdout()) })
		pumps.Go(func() { drain(p.Stderr()) })
		code, _ := p.Wait()
		g.waitDrained(&pumps)
		g.finishExec(cc, e.ID, st, code)
	}()
}

func (g *Guest) finishExec(cc *ctrlConn, id string, st *execState, code int) {
	g.mu.Lock()
	defer g.mu.Unlock()
	st.running, st.code = false, code
	close(st.done)
	g.execsDone = append(g.execsDone, id)
	for len(g.execsDone) > maxExecResults {
		delete(g.execs, g.execsDone[0])
		g.execsDone = g.execsDone[1:]
	}
	g.replyLocked(cc, vmproto.Msg{Type: "exec_result", ExecResult: &vmproto.ExecResult{ID: id, Code: code}})
}

// execStatus answers exec_result for id: running, or its code, after which
// the result is forgotten.
func (g *Guest) execStatus(cc *ctrlConn, id string) {
	g.mu.Lock()
	defer g.mu.Unlock()
	st, ok := g.execs[id]
	switch {
	case !ok:
		g.replyLocked(cc, errMsg("exec_unknown"))
	case st.running:
		g.replyLocked(cc, vmproto.Msg{Type: "exec_result", ExecResult: &vmproto.ExecResult{ID: id, Running: true}})
	default:
		g.replyLocked(cc, vmproto.Msg{Type: "exec_result", ExecResult: &vmproto.ExecResult{ID: id, Code: st.code}})
		delete(g.execs, id)
		g.execsDone = slices.DeleteFunc(g.execsDone, func(s string) bool { return s == id })
	}
}
