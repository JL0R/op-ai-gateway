// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

//go:build linux

package opguest

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"op-ai-server-agent/internal/vmproto"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"

	"golang.org/x/sys/unix"
)

// Main is op-guest as the VM's PID 1. It mounts the base filesystems, loads
// the bundle's modules, reaps zombies and serves the vsock ports in the mode
// the kernel command line names (op.mode=run|prepare). It does not return
// on success; on a fatal error it powers the VM off.
func Main() int {
	if os.Getpid() != 1 {
		fmt.Fprintln(os.Stderr, "op-guest: must run as the VM's init (PID 1)")
		return 2
	}
	err := run()
	fmt.Fprintf(os.Stderr, "op-guest: %v\n", err)
	powerOff()
	return 1
}

func run() error {
	if err := mountBase(); err != nil {
		return err
	}
	loadModules(modulesOrder)
	r := newReaper()
	go r.run()

	cmdline, err := os.ReadFile("/proc/cmdline")
	if err != nil {
		return err
	}
	mode, err := modeOf(string(cmdline))
	if err != nil {
		return err
	}
	ctl, err := listenVsock(vmproto.ControlPort)
	if err != nil {
		return fmt.Errorf("listen control port: %w", err)
	}
	data, err := listenVsock(vmproto.DataPort)
	if err != nil {
		return fmt.Errorf("listen data port: %w", err)
	}
	ctl, data = hostOnly(ctl), hostOnly(data)

	o := GuestOptions{Starter: &execStarter{reaper: r, root: newRoot}}
	switch mode {
	case "run":
		o.setup = setupRun
	case "prepare":
		o.prepare = func(cfg vmproto.PrepareConfig) (int64, error) { return prepareRootfs(r, cfg) }
		o.afterPrepared = func(c net.Conn) {
			flushControl(c)
			powerOff()
		}
	}
	g := NewGuest(o)
	ctx := context.Background()
	errc := make(chan error, 2)
	go func() { errc <- g.ServeControl(ctx, ctl) }()
	go func() { errc <- g.ServeData(ctx, data) }()
	return <-errc
}

// modeOf reads op.mode from the kernel command line.
func modeOf(cmdline string) (string, error) {
	for _, f := range strings.Fields(cmdline) {
		if v, ok := strings.CutPrefix(f, "op.mode="); ok {
			if v == "run" || v == "prepare" {
				return v, nil
			}
			return "", fmt.Errorf("unknown op.mode %q", v)
		}
	}
	return "", errors.New("op.mode missing from the kernel command line")
}

// guestHostname is the hostname of every workload VM. The start config
// carries no instance id, and a fixed name keeps the guest free of host
// detail; Docker uses the container id instead.
const guestHostname = "op-workload"

// setupRun prepares the run-mode root for the first start: the overlay,
// the shares, the system mounts, resolv.conf, the hostname, /etc/hosts when
// the image has none, and the network.
func setupRun(cfg vmproto.StartConfig) (string, error) {
	if err := setupRoot(cfg); err != nil {
		return "", err
	}
	if cfg.Net.DNS != "" {
		if err := writeResolvConf(newRoot, cfg.Net.DNS); err != nil {
			return "", err
		}
	}
	if err := unix.Sethostname([]byte(guestHostname)); err != nil {
		return "", fmt.Errorf("sethostname: %w", err)
	}
	if err := writeHostsIfMissing(newRoot, guestHostname); err != nil {
		return "", err
	}
	if err := configureNet(cfg.Net); err != nil {
		return "", err
	}
	return newRoot, nil
}

func powerOff() {
	unix.Sync()
	_ = unix.Reboot(unix.LINUX_REBOOT_CMD_POWER_OFF)
}

// signalByName resolves "SIGxxx" with the kernel's numbering.
func signalByName(name string) (os.Signal, bool) {
	s := unix.SignalNum(name)
	return s, s != 0
}

// reaper is PID 1's wait loop. It reaps every child, orphans included, and
// hands the status of a process started through it to that process's
// waiter. start registers the waiter under the same lock the loop takes
// before its lookup, so a child that exits at once is still delivered.
type reaper struct {
	mu      sync.Mutex
	waiters map[int]*waiter
}

type waiter struct {
	done   atomic.Bool
	status chan unix.WaitStatus
}

func newReaper() *reaper { return &reaper{waiters: map[int]*waiter{}} }

func (r *reaper) run() {
	ch := make(chan os.Signal, 1)
	signal.Notify(ch, unix.SIGCHLD)
	for {
		r.reapAll()
		<-ch
	}
}

func (r *reaper) reapAll() {
	for {
		var ws unix.WaitStatus
		pid, err := unix.Wait4(-1, &ws, unix.WNOHANG, nil)
		if errors.Is(err, unix.EINTR) {
			continue
		}
		if err != nil || pid <= 0 {
			return
		}
		r.mu.Lock()
		w := r.waiters[pid]
		delete(r.waiters, pid)
		r.mu.Unlock()
		if w != nil {
			w.done.Store(true)
			w.status <- ws
		}
	}
}

func (r *reaper) forkExec(path string, argv []string, attr *syscall.ProcAttr) (int, *waiter, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	pid, err := syscall.ForkExec(path, argv, attr)
	if err != nil {
		return 0, nil, err
	}
	w := &waiter{status: make(chan unix.WaitStatus, 1)}
	r.waiters[pid] = w
	return pid, w, nil
}

// execStarter starts workload and exec processes chrooted into root, each
// in its own process group.
type execStarter struct {
	reaper *reaper
	root   string
}

func (s *execStarter) Start(argv, env []string, dir string, cred Cred, stdio bool) (Proc, error) {
	if len(argv) == 0 {
		return nil, errors.New("empty argv")
	}
	path, err := lookPathIn(s.root, argv[0], env)
	if err != nil {
		return nil, err
	}
	if dir == "" {
		dir = "/" // never leave the cwd outside the chroot
	}
	files, mine, theirs, err := openStdio(stdio)
	if err != nil {
		return nil, err
	}
	defer closeAll(theirs)
	attr := &syscall.ProcAttr{
		Dir:   dir,
		Env:   env,
		Files: []uintptr{files[0].Fd(), files[1].Fd(), files[2].Fd()},
		Sys: &syscall.SysProcAttr{
			Chroot:     s.root,
			Credential: &syscall.Credential{Uid: cred.UID, Gid: cred.GID, Groups: cred.Groups},
			Setpgid:    true,
		},
	}
	pid, w, err := s.reaper.forkExec(path, argv, attr)
	if err != nil {
		closeAll(mine)
		if errors.Is(err, syscall.ENOENT) {
			// The working dir exists (resolve made it), so the program or
			// its interpreter is what is missing.
			err = fmt.Errorf("%w: %w", ErrExecNotFound, err)
		}
		return nil, err
	}
	p := &execProc{pid: pid, w: w}
	if stdio {
		p.stdin, mine = mine[0], mine[1:]
	}
	p.stdout, p.stderr = mine[0], mine[1]
	return p, nil
}

// openStdio opens the child's standard files: files are the child's ends
// (stdin a pipe when stdio is set, else /dev/null; stdout and stderr
// pipes), mine the parent's ends (stdin's writer when stdio is set, then
// the stdout and stderr readers), theirs the child's ends to close once it
// started. On an error every file opened so far is closed.
func openStdio(stdio bool) (files [3]*os.File, mine, theirs []*os.File, err error) {
	defer func() {
		if err != nil {
			closeAll(mine)
			closeAll(theirs)
		}
	}()
	if stdio {
		r, w, err := os.Pipe()
		if err != nil {
			return files, nil, nil, err
		}
		files[0], mine, theirs = r, append(mine, w), append(theirs, r)
	} else {
		null, err := os.Open(os.DevNull)
		if err != nil {
			return files, nil, nil, err
		}
		files[0], theirs = null, append(theirs, null)
	}
	for i := 1; i <= 2; i++ {
		r, w, err := os.Pipe()
		if err != nil {
			return files, mine, theirs, err
		}
		files[i], mine, theirs = w, append(mine, r), append(theirs, w)
	}
	return files, mine, theirs, nil
}

func closeAll(fs []*os.File) {
	for _, f := range fs {
		_ = f.Close()
	}
}

// lookPathIn resolves a bare command name through env's PATH inside root;
// the returned path is as the chrooted process sees it.
func lookPathIn(root, file string, env []string) (string, error) {
	if strings.Contains(file, "/") {
		return file, nil
	}
	path := strings.TrimPrefix(defaultPath, "PATH=")
	for _, e := range env {
		if v, ok := strings.CutPrefix(e, "PATH="); ok {
			path = v
		}
	}
	for _, dir := range filepath.SplitList(path) {
		if !strings.HasPrefix(dir, "/") {
			continue
		}
		candidate := filepath.Join(dir, file)
		p, err := scopedPath(root, candidate)
		if err != nil {
			continue
		}
		if fi, err := os.Stat(p); err == nil && fi.Mode().IsRegular() && fi.Mode()&0o111 != 0 {
			return candidate, nil
		}
	}
	return "", fmt.Errorf("%w: %q not in PATH", ErrExecNotFound, file)
}

type execProc struct {
	pid    int
	w      *waiter
	stdin  *os.File
	stdout *os.File
	stderr *os.File

	once   sync.Once
	code   int
	signal string
}

func (p *execProc) Pid() int { return p.pid }

// Wait returns the exit code (128+n for a signal) and kills what is left
// of the process group, as a container's processes end with its init.
func (p *execProc) Wait() (int, string) {
	p.once.Do(func() {
		ws := <-p.w.status
		switch {
		case ws.Signaled():
			p.code, p.signal = 128+int(ws.Signal()), unix.SignalName(ws.Signal())
		default:
			p.code = ws.ExitStatus()
		}
		_ = unix.Kill(-p.pid, unix.SIGKILL)
	})
	return p.code, p.signal
}

func (p *execProc) Signal(s os.Signal) error {
	if p.w.done.Load() {
		return os.ErrProcessDone
	}
	sig, ok := s.(syscall.Signal)
	if !ok {
		return fmt.Errorf("unsupported signal %v", s)
	}
	return unix.Kill(p.pid, sig)
}

func (p *execProc) Stdin() io.WriteCloser {
	if p.stdin == nil {
		return nil
	}
	return p.stdin
}

func (p *execProc) Stdout() io.Reader { return p.stdout }
func (p *execProc) Stderr() io.Reader { return p.stderr }
