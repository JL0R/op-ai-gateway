// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package opguest

import (
	"bufio"
	"bytes"
	"errors"
	"io"
	"net"
	"op-ai-server-agent/internal/vmproto"
	"testing"
	"time"
)

func dataConn(t *testing.T, tg *testGuest, target vmproto.Target) (net.Conn, *bufio.Reader, error) {
	t.Helper()
	c := dial(t, tg.dataAddr)
	if err := vmproto.WriteTarget(c, target); err != nil {
		t.Fatal(err)
	}
	br := bufio.NewReader(c)
	return c, br, readReply(t, br)
}

func wantRefused(t *testing.T, err error, code string) {
	t.Helper()
	var re *vmproto.ReplyError
	if !errors.As(err, &re) || re.Code != code {
		t.Fatalf("reply = %v, want err %s", err, code)
	}
}

// waitStdioFree waits until no data connection holds the workload's stdio.
func (tg *testGuest) waitStdioFree(t *testing.T) {
	t.Helper()
	tg.g.mu.Lock()
	free := tg.g.wl.stdio.free
	tg.g.mu.Unlock()
	select {
	case <-free:
	case <-time.After(ioDeadline):
		t.Fatal("stdio attachment never released")
	}
}

func TestDataStdioOneAtATime(t *testing.T) {
	tg := startGuest(t, nil)
	c := tg.hello(t)
	tg.start(t, c, vmproto.StartConfig{Argv: []string{"/bin/mcp"}, Stdio: true})
	if _, _, err := dataConn(t, tg, vmproto.Target{Kind: "stdio"}); err != nil {
		t.Fatalf("first stdio conn: %v", err)
	}
	_, _, err := dataConn(t, tg, vmproto.Target{Kind: "stdio"})
	wantRefused(t, err, "busy")
}

func TestDataStdioRefusedWithoutStdioWorkload(t *testing.T) {
	tg := startGuest(t, nil)
	_, _, err := dataConn(t, tg, vmproto.Target{Kind: "stdio"})
	wantRefused(t, err, "not_running")
	c := tg.hello(t)
	tg.start(t, c, vmproto.StartConfig{Argv: []string{"/bin/app"}})
	_, _, err = dataConn(t, tg, vmproto.Target{Kind: "stdio"})
	wantRefused(t, err, "not_stdio")
}

func TestStdoutHeldUntilDataConn(t *testing.T) {
	tg := startGuest(t, nil)
	c := tg.hello(t)
	p := tg.start(t, c, vmproto.StartConfig{Argv: []string{"/bin/mcp"}, Stdio: true})

	payload := make([]byte, 1<<20)
	for i := range payload {
		payload[i] = byte(i * 7)
	}
	wrote := make(chan error, 1)
	go func() {
		// Blocks until the guest reads: nothing reads stdout before a
		// data connection arrives.
		_, err := p.outW.Write(payload)
		wrote <- err
	}()

	dc, br, err := dataConn(t, tg, vmproto.Target{Kind: "stdio"})
	if err != nil {
		t.Fatal(err)
	}
	got := make([]byte, len(payload))
	if _, err := io.ReadFull(br, got); err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got, payload) {
		t.Fatal("stdout bytes differ from what the workload wrote")
	}
	if err := <-wrote; err != nil {
		t.Fatal(err)
	}

	// stdin flows to the workload.
	writeAll(t, dc, "ping\n")
	in := make([]byte, 5)
	if _, err := io.ReadFull(p.stdinR, in); err != nil || string(in) != "ping\n" {
		t.Fatalf("stdin = %q, %v", in, err)
	}

	// stdout of a stdio workload never became log frames.
	p.exit(0, "")
	wantType(t, c, "exited")
	if _, err := io.ReadAll(br); err != nil {
		t.Fatalf("stdio conn after exit: %v", err)
	}
}

func TestStdoutKeptAcrossDataConns(t *testing.T) {
	tg := startGuest(t, nil)
	c := tg.hello(t)
	p := tg.start(t, c, vmproto.StartConfig{Argv: []string{"/bin/mcp"}, Stdio: true})
	dc, br, err := dataConn(t, tg, vmproto.Target{Kind: "stdio"})
	if err != nil {
		t.Fatal(err)
	}
	writeAll(t, p.outW, "a")
	if b, err := br.ReadByte(); err != nil || b != 'a' {
		t.Fatalf("first conn read %q, %v", b, err)
	}
	_ = dc.Close()
	tg.waitStdioFree(t)

	go func() { _, _ = io.WriteString(p.outW, "b") }()
	_, br2, err := dataConn(t, tg, vmproto.Target{Kind: "stdio"})
	if err != nil {
		t.Fatal(err)
	}
	if b, err := br2.ReadByte(); err != nil || b != 'b' {
		t.Fatalf("second conn read %q, %v", b, err)
	}
}

// TestStdioReleasedWhileStdinBlocked: a client leaves while input it sent
// is queued for a workload that is not reading stdin, but is writing
// stdout. The attachment must still be released, and a new client must
// get the stdio stream.
func TestStdioReleasedWhileStdinBlocked(t *testing.T) {
	tg := startGuest(t, nil)
	c := tg.hello(t)
	p := tg.start(t, c, vmproto.StartConfig{Argv: []string{"/bin/mcp"}, Stdio: true})
	dc, _, err := dataConn(t, tg, vmproto.Target{Kind: "stdio"})
	if err != nil {
		t.Fatal(err)
	}
	writeAll(t, dc, "request-1\n")
	// One byte read proves the first request is in the guest's stdin
	// writer, which now blocks on the rest of it: the workload reads no
	// more.
	one := make([]byte, 1)
	if _, err := io.ReadFull(p.stdinR, one); err != nil {
		t.Fatal(err)
	}
	// The second request can only wait for the stdin writer.
	writeAll(t, dc, "request-2\n")
	_ = dc.Close()

	// The workload keeps answering; its stdout writes fail on the gone
	// client sooner or later.
	stopWriting := make(chan struct{})
	writerDone := make(chan struct{})
	go func() {
		defer close(writerDone)
		for {
			select {
			case <-stopWriting:
				return
			default:
			}
			if _, err := io.WriteString(p.outW, "response\n"); err != nil {
				return
			}
		}
	}()
	tg.waitStdioFree(t)
	_, br, err := dataConn(t, tg, vmproto.Target{Kind: "stdio"})
	if err != nil {
		t.Fatalf("re-attach: %v", err)
	}
	close(stopWriting)
	if _, err := br.ReadString('\n'); err != nil {
		t.Fatalf("re-attached stdout: %v", err)
	}
	p.exit(0, "")
	<-writerDone
}

func TestDataTCPDialsGuestLoopback(t *testing.T) {
	echo := loopbackListener(t)
	defer func() { _ = echo.Close() }()
	go func() {
		c, err := echo.Accept()
		if err != nil {
			return
		}
		defer func() { _ = c.Close() }()
		_, _ = io.Copy(c, c)
	}()
	port := echo.Addr().(*net.TCPAddr).Port

	tg := startGuest(t, nil)
	dc, br, err := dataConn(t, tg, vmproto.Target{Kind: "tcp", Port: port})
	if err != nil {
		t.Fatalf("tcp target: %v", err)
	}
	writeAll(t, dc, "hello")
	got := make([]byte, 5)
	if _, err := io.ReadFull(br, got); err != nil || string(got) != "hello" {
		t.Fatalf("echo = %q, %v", got, err)
	}

	closed := loopbackListener(t)
	closedPort := closed.Addr().(*net.TCPAddr).Port
	_ = closed.Close()
	_, _, err = dataConn(t, tg, vmproto.Target{Kind: "tcp", Port: closedPort})
	wantRefused(t, err, "dial_failed")
}

func TestDataBadTarget(t *testing.T) {
	tg := startGuest(t, nil)
	c := dial(t, tg.dataAddr)
	writeAll(t, c, "udp 53\n")
	wantRefused(t, readReply(t, bufio.NewReader(c)), "bad_target")
}
