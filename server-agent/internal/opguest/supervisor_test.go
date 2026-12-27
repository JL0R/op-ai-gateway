// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package opguest

import (
	"errors"
	"fmt"
	"op-ai-server-agent/internal/vmproto"
	"strings"
	"syscall"
	"testing"
	"time"
)

func TestStartRunsWorkloadAndReportsExit(t *testing.T) {
	root := t.TempDir()
	writeFile(t, root, "etc/passwd", "root:x:0:0::/root:/bin/sh\napp:x:1000:1000::/home/app:/bin/sh\n")
	writeFile(t, root, "etc/group", "root:x:0:\napp:x:1000:\nvideo:x:44:app\n")
	writeFile(t, root, ".op/config.json", `{"config":{"Env":["PATH=/img/bin","IMG=1"]}}`)
	var setups []vmproto.StartConfig
	tg := startGuest(t, func(o *GuestOptions) {
		o.setup = func(cfg vmproto.StartConfig) (string, error) {
			setups = append(setups, cfg)
			return root, nil
		}
	})
	c := tg.hello(t)
	p := tg.start(t, c, vmproto.StartConfig{
		Argv: []string{"/bin/app", "serve"}, Env: []string{"IMG=2", "A=1"},
		WorkingDir: "/srv", User: "app", Port: 8080, ScratchMB: 512,
	})
	if len(setups) != 1 || setups[0].ScratchMB != 512 {
		t.Fatalf("setup calls = %+v", setups)
	}
	if strings.Join(p.argv, " ") != "/bin/app serve" || p.dir != "/srv" || p.stdio {
		t.Fatalf("proc argv %q dir %q stdio %v", p.argv, p.dir, p.stdio)
	}
	if got := strings.Join(p.env, ","); got != "PATH=/img/bin,IMG=2,A=1" {
		t.Fatalf("env = %s", got)
	}
	if p.cred.UID != 1000 || p.cred.GID != 1000 || fmt.Sprint(p.cred.Groups) != "[44]" {
		t.Fatalf("cred = %+v", p.cred)
	}
	writeAll(t, p.errW, "boot\n")
	wantLog(t, c, "stderr", "boot\n")
	p.exit(3, "")
	m := wantType(t, c, "exited")
	if m.Exited.Code != 3 || m.Exited.Signal != "" {
		t.Fatalf("exited = %+v", m.Exited)
	}
	// A second start is refused: the guest runs one workload.
	send(t, c, vmproto.Msg{Type: "start", Start: &vmproto.StartConfig{Argv: []string{"/bin/app"}}})
	wantError(t, c, "already_started")
	tg.starter.noneStarted(t)
}

func TestStartFailures(t *testing.T) {
	t.Run("starter error", func(t *testing.T) {
		tg := startGuest(t, nil)
		tg.starter.err = errors.New("exec format error: /bin/app")
		c := tg.hello(t)
		send(t, c, vmproto.Msg{Type: "start", Start: &vmproto.StartConfig{Argv: []string{"/bin/app"}}})
		wantError(t, c, "start_failed")
	})
	t.Run("unknown user", func(t *testing.T) {
		tg := startGuest(t, nil)
		c := tg.hello(t)
		send(t, c, vmproto.Msg{Type: "start", Start: &vmproto.StartConfig{Argv: []string{"/bin/app"}, User: "nobody"}})
		wantError(t, c, "user_unknown")
		tg.starter.noneStarted(t)
	})
	t.Run("setup error", func(t *testing.T) {
		tg := startGuest(t, func(o *GuestOptions) {
			o.setup = func(vmproto.StartConfig) (string, error) { return "", errors.New("mount /dev/vda: no such device") }
		})
		c := tg.hello(t)
		send(t, c, vmproto.Msg{Type: "start", Start: &vmproto.StartConfig{Argv: []string{"/bin/app"}}})
		wantError(t, c, "setup_failed")
		tg.starter.noneStarted(t)
	})
	t.Run("no argv", func(t *testing.T) {
		tg := startGuest(t, nil)
		c := tg.hello(t)
		send(t, c, vmproto.Msg{Type: "start", Start: &vmproto.StartConfig{}})
		wantError(t, c, "bad_request")
	})
}

func TestSupervisorStopGraceThenKill(t *testing.T) {
	t.Run("still alive after the grace", func(t *testing.T) {
		tg := startGuest(t, nil)
		c := tg.hello(t)
		p := tg.start(t, c, vmproto.StartConfig{Argv: []string{"/bin/app"}})
		send(t, c, vmproto.Msg{Type: "stop", Stop: &vmproto.Stop{GraceMS: 10000}})
		p.wantSignal(t, syscall.SIGTERM)
		tg.clk.Advance(9999 * time.Millisecond)
		p.noSignal(t)
		tg.clk.Advance(time.Millisecond)
		p.wantSignal(t, syscall.SIGKILL)
		p.exit(137, "SIGKILL")
		m := wantType(t, c, "exited")
		if m.Exited.Code != 137 || m.Exited.Signal != "SIGKILL" {
			t.Fatalf("exited = %+v", m.Exited)
		}
	})
	t.Run("exits within the grace", func(t *testing.T) {
		tg := startGuest(t, nil)
		c := tg.hello(t)
		p := tg.start(t, c, vmproto.StartConfig{Argv: []string{"/bin/app"}})
		send(t, c, vmproto.Msg{Type: "stop", Stop: &vmproto.Stop{GraceMS: 10000}})
		p.wantSignal(t, syscall.SIGTERM)
		tg.clk.Advance(5 * time.Second)
		p.exit(0, "")
		wantType(t, c, "exited")
		tg.clk.Advance(5 * time.Second)
		p.noSignal(t)
		// Stop after the exit answers with the recorded exit.
		send(t, c, vmproto.Msg{Type: "stop", Stop: &vmproto.Stop{GraceMS: 10000}})
		if m := wantType(t, c, "exited"); m.Exited.Code != 0 {
			t.Fatalf("exited = %+v", m.Exited)
		}
	})
	t.Run("zero grace kills at once", func(t *testing.T) {
		tg := startGuest(t, nil)
		c := tg.hello(t)
		p := tg.start(t, c, vmproto.StartConfig{Argv: []string{"/bin/app"}})
		send(t, c, vmproto.Msg{Type: "stop", Stop: &vmproto.Stop{}})
		p.wantSignal(t, syscall.SIGTERM)
		p.wantSignal(t, syscall.SIGKILL)
	})
	t.Run("before start", func(t *testing.T) {
		tg := startGuest(t, nil)
		c := tg.hello(t)
		send(t, c, vmproto.Msg{Type: "stop", Stop: &vmproto.Stop{GraceMS: 10000}})
		wantError(t, c, "not_started")
	})
}

func TestSignalForwarded(t *testing.T) {
	tg := startGuest(t, nil)
	c := tg.hello(t)
	p := tg.start(t, c, vmproto.StartConfig{Argv: []string{"/bin/app"}})
	send(t, c, vmproto.Msg{Type: "signal", Signal: &vmproto.Signal{Name: "SIGHUP"}})
	p.wantSignal(t, syscall.SIGHUP)
	send(t, c, vmproto.Msg{Type: "signal", Signal: &vmproto.Signal{Name: "SIGNOPE"}})
	wantError(t, c, "bad_signal")
}

func TestRestartStartsAgainWithoutExited(t *testing.T) {
	tg := startGuest(t, nil)
	c := tg.hello(t)
	p := tg.start(t, c, vmproto.StartConfig{Argv: []string{"/bin/app"}, Env: []string{"A=1"}})
	send(t, c, vmproto.Msg{Type: "restart", Stop: &vmproto.Stop{GraceMS: 10000}})
	p.wantSignal(t, syscall.SIGTERM)
	p.exit(143, "SIGTERM")
	// The old process's exit is part of the restart: no exited frame.
	wantType(t, c, "started")
	p2 := tg.starter.next(t)
	if strings.Join(p2.argv, " ") != "/bin/app" || !strings.Contains(strings.Join(p2.env, ","), "A=1") {
		t.Fatalf("restarted proc argv %q env %q", p2.argv, p2.env)
	}
	p2.exit(1, "")
	if m := wantType(t, c, "exited"); m.Exited.Code != 1 {
		t.Fatalf("exited = %+v", m.Exited)
	}
}

func TestExecSurvivesControlDrop(t *testing.T) {
	tg := startGuest(t, nil)
	c := tg.hello(t)
	tg.start(t, c, vmproto.StartConfig{Argv: []string{"/bin/app"}, Env: []string{"A=1"}, WorkingDir: "/w"})
	send(t, c, vmproto.Msg{Type: "exec", Exec: &vmproto.Exec{ID: "ex1", Argv: []string{"/bin/snap", "now"}}})
	ep := tg.starter.next(t)
	if strings.Join(ep.argv, " ") != "/bin/snap now" || ep.dir != "/w" || !strings.Contains(strings.Join(ep.env, ","), "A=1") {
		t.Fatalf("exec argv %q dir %q env %q", ep.argv, ep.dir, ep.env)
	}
	tg.drop(t, c)

	c2 := tg.hello(t)
	send(t, c2, vmproto.Msg{Type: "exec_status", Exec: &vmproto.Exec{ID: "ex1"}})
	if m := wantType(t, c2, "exec_result"); m.ExecResult.ID != "ex1" || !m.ExecResult.Running {
		t.Fatalf("exec_result = %+v, want running", m.ExecResult)
	}
	writeAll(t, ep.outW, "snapshot output\n")
	ep.exit(7, "")
	tg.g.mu.Lock()
	done := tg.g.execs["ex1"].done
	tg.g.mu.Unlock()
	<-done

	send(t, c2, vmproto.Msg{Type: "exec_status", Exec: &vmproto.Exec{ID: "ex1"}})
	if m := wantType(t, c2, "exec_result"); m.ExecResult.ID != "ex1" || m.ExecResult.Running || m.ExecResult.Code != 7 {
		t.Fatalf("exec_result = %+v, want code 7", m.ExecResult)
	}
	// A reported result is forgotten.
	send(t, c2, vmproto.Msg{Type: "exec_status", Exec: &vmproto.Exec{ID: "ex1"}})
	wantError(t, c2, "exec_unknown")
}

func TestExecResultSentToAsker(t *testing.T) {
	tg := startGuest(t, nil)
	c := tg.hello(t)
	tg.start(t, c, vmproto.StartConfig{Argv: []string{"/bin/app"}})
	send(t, c, vmproto.Msg{Type: "exec", Exec: &vmproto.Exec{ID: "ex2", Argv: []string{"/bin/true"}}})
	tg.starter.next(t).exit(0, "")
	if m := wantType(t, c, "exec_result"); m.ExecResult.ID != "ex2" || m.ExecResult.Running || m.ExecResult.Code != 0 {
		t.Fatalf("exec_result = %+v", m.ExecResult)
	}
	send(t, c, vmproto.Msg{Type: "exec", Exec: &vmproto.Exec{ID: "ex2", Argv: []string{"/bin/true"}}})
	wantError(t, c, "exec_duplicate")
}

func TestExecBeforeStartRefused(t *testing.T) {
	tg := startGuest(t, nil)
	c := tg.hello(t)
	send(t, c, vmproto.Msg{Type: "exec", Exec: &vmproto.Exec{ID: "ex", Argv: []string{"/bin/true"}}})
	wantError(t, c, "not_started")
}
