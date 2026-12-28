// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package vm

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"io"
	"op-ai-server-agent/internal/vmproto"
	"sync"
	"time"
)

// The log bounds: logRingBytes of lines, each charged logFrameOverhead on
// top of its bytes, are kept per instance for Logs' replay; a reader that falls logPendingMax behind the guest loses its
// stream (errLogOverrun) and re-attaches with since.
const (
	logRingBytes  = 1 << 20
	logPendingMax = 2 << 20
	// logFrameOverhead is what a kept line costs beyond its bytes: the
	// logFrame and the line's own allocation, charged against logRingBytes.
	logFrameOverhead = 64
)

// The stream bytes of the Docker stdcopy framing.
const (
	streamStdout byte = 1
	streamStderr byte = 2
)

var (
	errLogOverrun   = errors.New("vm: log reader fell behind")
	errStreamClosed = errors.New("vm: log stream closed")
)

// Logs returns instance id's log as a Docker stdcopy stream (an 8-byte
// header [stream,0,0,0,len BE32] per line, stream 1 stdout and 2 stderr):
// the kept lines received at or after since, then, while the workload
// runs, the lines as they arrive until it exits. stderr always, stdout
// when stdout is set. ctx ending ends the stream with its error. Lines are
// stamped with the agent's clock when they arrive (the guest's clock is
// not trusted); the latest lines within logRingBytes (each charged
// logFrameOverhead) are kept across boots.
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
	h.bytes += len(l.Line) + logFrameOverhead
	for h.bytes > logRingBytes && len(h.ring) > 1 {
		h.bytes -= len(h.ring[0].line) + logFrameOverhead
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
