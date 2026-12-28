// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package opguest

import (
	"bufio"
	"bytes"
	"context"
	"io"
	"net"
	"op-ai-server-agent/internal/vmproto"
	"strconv"
	"sync"
)

const stdioChunk = 32 << 10

// ServeData accepts data connections until ctx ends (then it returns nil)
// or l fails. Each opens with a target header: "tcp <p>" is spliced to
// 127.0.0.1:<p> inside the guest, "stdio" to the workload's stdin and
// stdout, one connection at a time.
func (g *Guest) ServeData(ctx context.Context, l net.Listener) error {
	stop := context.AfterFunc(ctx, func() { _ = l.Close() })
	defer stop()
	for {
		c, err := l.Accept()
		if err != nil {
			if ctx.Err() != nil {
				return nil
			}
			return err
		}
		go g.handleData(ctx, c)
	}
}

func (g *Guest) handleData(ctx context.Context, c net.Conn) {
	// ReadTarget consumes the header byte by byte, but br may hold bytes the
	// peer sent after it; the stream is read from br from here on.
	br := bufio.NewReader(c)
	t, err := vmproto.ReadTarget(br)
	if err != nil {
		refuseData(c, "bad_target")
		return
	}
	if t.Kind == "stdio" {
		g.attachStdio(c, br)
		return
	}
	var d net.Dialer
	up, err := d.DialContext(ctx, "tcp", net.JoinHostPort("127.0.0.1", strconv.Itoa(t.Port)))
	if err != nil {
		refuseData(c, "dial_failed")
		return
	}
	if err := vmproto.WriteTargetReply(c, "ok"); err != nil {
		_ = up.Close()
		_ = c.Close()
		return
	}
	splice(c, br, up)
}

func refuseData(c net.Conn, code string) {
	_ = vmproto.WriteTargetReply(c, code)
	_ = c.Close()
}

// splice copies both ways, passing each direction's EOF on as a half-close.
func splice(c net.Conn, fromC io.Reader, up net.Conn) {
	var wg sync.WaitGroup
	wg.Go(func() {
		_, _ = io.Copy(up, fromC)
		closeWrite(up)
	})
	_, _ = io.Copy(c, up)
	closeWrite(c)
	wg.Wait()
	_ = c.Close()
	_ = up.Close()
}

func closeWrite(c net.Conn) {
	if cw, ok := c.(interface{ CloseWrite() error }); ok {
		_ = cw.CloseWrite()
		return
	}
	_ = c.Close()
}

// stdioSession holds a stdio workload's stdin and stdout between data
// connections. Its stdout is read one chunk ahead and only as fast as an
// attached connection takes it, so the workload is back-pressured while
// none is attached. A chunk a dropped connection did not take stays
// pending for the next one.
type stdioSession struct {
	in      io.WriteCloser
	out     chan []byte // stdout chunks; closed at EOF or on retire
	inCh    chan []byte
	retired chan struct{} // closed when a restart replaces this run

	// Guarded by Guest.mu; pending and eof belong to the attached
	// connection, handed over by busy.
	busy    bool
	free    chan struct{} // closed while no connection is attached
	pending []byte
	eof     bool
}

func newStdioSession(in io.WriteCloser, out io.Reader) *stdioSession {
	s := &stdioSession{
		in:      in,
		out:     make(chan []byte),
		inCh:    make(chan []byte),
		retired: make(chan struct{}),
		free:    make(chan struct{}),
	}
	close(s.free)
	go s.readStdout(out)
	go s.writeStdin()
	return s
}

func (s *stdioSession) readStdout(r io.Reader) {
	defer close(s.out)
	if r == nil {
		return
	}
	defer closeReader(r)
	buf := make([]byte, stdioChunk)
	for {
		n, err := r.Read(buf)
		if n > 0 {
			select {
			case s.out <- bytes.Clone(buf[:n]):
			case <-s.retired:
				return
			}
		}
		if err != nil {
			return
		}
	}
}

// writeStdin feeds the workload's stdin; once that fails (the workload
// exited) it keeps taking input and discards it, so no connection blocks.
func (s *stdioSession) writeStdin() {
	broken := s.in == nil
	for {
		select {
		case b := <-s.inCh:
			if !broken {
				if _, err := s.in.Write(b); err != nil {
					broken = true
				}
			}
		case <-s.retired:
			return
		}
	}
}

// end closes stdin once the workload exited; stdout drains to EOF.
func (s *stdioSession) end() {
	if s.in != nil {
		_ = s.in.Close()
	}
}

func (s *stdioSession) retire() { close(s.retired) }

func (g *Guest) attachStdio(c net.Conn, br *bufio.Reader) {
	g.mu.Lock()
	var s *stdioSession
	code := ""
	switch wl := g.wl; {
	case wl == nil:
		code = "not_running"
	case wl.stdio == nil:
		code = "not_stdio"
	case wl.stdio.eof:
		code = "not_running"
	case wl.stdio.busy:
		code = "busy"
	default:
		s = wl.stdio
		s.busy = true
		s.free = make(chan struct{})
	}
	g.mu.Unlock()
	if s == nil {
		refuseData(c, code)
		return
	}
	defer g.releaseStdio(s)
	if err := vmproto.WriteTargetReply(c, "ok"); err != nil {
		_ = c.Close()
		return
	}
	connDone := make(chan struct{}) // the connection's read side ended
	stop := make(chan struct{})     // the attachment is over
	var wg sync.WaitGroup
	wg.Go(func() {
		defer close(connDone)
		s.feedStdin(br, stop)
	})
	g.pumpStdout(s, c, connDone)
	_ = c.Close()
	close(stop)
	wg.Wait()
}

// feedStdin passes what the connection sends on to stdin until the
// connection ends (its EOF ends the attachment, as closing a Docker attach
// does) or the attachment stops. Input still waiting for a workload that
// does not read stdin is then discarded, so a gone client never holds the
// attachment.
func (s *stdioSession) feedStdin(r io.Reader, stop <-chan struct{}) {
	buf := make([]byte, stdioChunk)
	for {
		n, err := r.Read(buf)
		if n > 0 {
			select {
			case s.inCh <- bytes.Clone(buf[:n]):
			case <-stop:
				return
			case <-s.retired:
				return
			}
		}
		if err != nil {
			return
		}
	}
}

// pumpStdout writes stdout to c until stdout ends, c fails or the
// connection's read side ended.
func (g *Guest) pumpStdout(s *stdioSession, c net.Conn, connDone <-chan struct{}) {
	for {
		chunk := s.pending
		s.pending = nil
		if chunk == nil {
			select {
			case b, ok := <-s.out:
				if !ok {
					g.mu.Lock()
					s.eof = true
					g.mu.Unlock()
					return
				}
				chunk = b
			case <-connDone:
				return
			}
		}
		if n, err := c.Write(chunk); err != nil {
			if n < len(chunk) {
				s.pending = chunk[n:]
			}
			return
		}
	}
}

func (g *Guest) releaseStdio(s *stdioSession) {
	g.mu.Lock()
	defer g.mu.Unlock()
	s.busy = false
	close(s.free)
}
