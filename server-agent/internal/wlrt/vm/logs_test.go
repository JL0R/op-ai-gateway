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
	"reflect"
	"testing"
	"time"
)

// frame is one demultiplexed stdcopy frame.
type frame struct {
	stream byte
	data   string
}

// readFrame reads one stdcopy frame: an 8-byte header [stream,0,0,0,len
// BE32] and the payload.
func readFrame(t *testing.T, r io.Reader) (frame, error) {
	t.Helper()
	var hdr [8]byte
	if _, err := io.ReadFull(r, hdr[:]); err != nil {
		return frame{}, err
	}
	if hdr[1] != 0 || hdr[2] != 0 || hdr[3] != 0 {
		t.Fatalf("header %v: bytes 1-3 not zero", hdr)
	}
	p := make([]byte, binary.BigEndian.Uint32(hdr[4:]))
	if _, err := io.ReadFull(r, p); err != nil {
		t.Fatalf("payload: %v", err)
	}
	return frame{stream: hdr[0], data: string(p)}, nil
}

// readFrames reads frames until the stream ends cleanly.
func readFrames(t *testing.T, r io.Reader) []frame {
	t.Helper()
	var out []frame
	for {
		f, err := readFrame(t, r)
		if errors.Is(err, io.EOF) {
			return out
		}
		if err != nil {
			t.Fatalf("read: %v", err)
		}
		out = append(out, f)
	}
}

func logMsg(stream, line string) vmproto.Msg {
	return vmproto.Msg{Type: "log", Log: &vmproto.Log{Stream: stream, Line: []byte(line)}}
}

func TestLogsStdcopyFraming(t *testing.T) {
	h := newVMHarness(t)
	id := h.createStart(t, testSpec("ctr_a"))
	ctx := context.Background()
	gs := h.g.session(h.cidOf(t, id))

	follow, err := h.b.Logs(ctx, id, time.Time{}, true)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = follow.Close() }()
	gs.send(logMsg("stderr", "old\n"))
	if f, err := readFrame(t, follow); err != nil || f != (frame{2, "old\n"}) {
		t.Fatalf("first frame = %+v, %v", f, err)
	}
	h.clk.Advance(time.Second)
	since := h.clk.Now()
	gs.send(logMsg("stdout", "out\n"))
	gs.send(logMsg("stderr", "err\n"))
	for _, want := range []frame{{1, "out\n"}, {2, "err\n"}} {
		if f, err := readFrame(t, follow); err != nil || f != want {
			t.Fatalf("frame = %+v, %v; want %+v", f, err, want)
		}
	}
	gs.send(exitedMsg(0))
	if rest := readFrames(t, follow); len(rest) != 0 {
		t.Fatalf("frames after the exit: %+v", rest)
	}

	rc, err := h.b.Logs(ctx, id, since, true)
	if err != nil {
		t.Fatal(err)
	}
	raw, err := io.ReadAll(rc)
	if err != nil {
		t.Fatal(err)
	}
	want := append([]byte{1, 0, 0, 0, 0, 0, 0, 4}, "out\n"...)
	want = append(want, 2, 0, 0, 0, 0, 0, 0, 4)
	want = append(want, "err\n"...)
	if !bytes.Equal(raw, want) {
		t.Fatalf("Logs since = %v, want %v", raw, want)
	}
	_, err = h.b.Logs(ctx, "vm-unknown", since, true)
	assertReason(t, err, ReasonNotFound)
}

func TestLogsStdoutFalseIsStderrOnly(t *testing.T) {
	h := newVMHarness(t)
	id := h.createStart(t, testSpec("ctr_a"))
	gs := h.g.session(h.cidOf(t, id))
	gs.send(logMsg("stdout", "secret\n"))
	gs.send(logMsg("stderr", "err\n"))
	gs.send(logMsg("other", "dropped\n"))
	gs.send(exitedMsg(0))
	h.waitExited(t, id)
	rc, err := h.b.Logs(context.Background(), id, time.Time{}, false)
	if err != nil {
		t.Fatal(err)
	}
	if got := readFrames(t, rc); !reflect.DeepEqual(got, []frame{{2, "err\n"}}) {
		t.Fatalf("frames = %+v, want only the stderr line", got)
	}
}

func TestLogsCancelledCtxEndsStream(t *testing.T) {
	h := newVMHarness(t)
	id := h.createStart(t, testSpec("ctr_a"))
	ctx, cancel := context.WithCancel(context.Background())
	rc, err := h.b.Logs(ctx, id, time.Time{}, true)
	if err != nil {
		t.Fatal(err)
	}
	cancel()
	if _, err := readFrame(t, rc); !errors.Is(err, context.Canceled) {
		t.Fatalf("read after cancel: %v, want context.Canceled", err)
	}
}

func TestAttachStderrBeforeStart(t *testing.T) {
	h := newVMHarness(t)
	id, err := h.b.Create(context.Background(), testSpec("ctr_a"))
	if err != nil {
		t.Fatal(err)
	}
	rc, err := h.b.AttachStderr(context.Background(), id)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = rc.Close() }()
	h.g.onStart = func(s *guestSession, _ vmproto.StartConfig) {
		s.send(logMsg("stderr", "early\n"))
		s.send(vmproto.Msg{Type: "started"})
		s.send(logMsg("stdout", "out\n"))
		s.send(logMsg("stderr", "late\n"))
		s.send(exitedMsg(0))
	}
	if err := h.b.Start(context.Background(), id); err != nil {
		t.Fatal(err)
	}
	if got := readFrames(t, rc); !reflect.DeepEqual(got, []frame{{2, "early\n"}, {2, "late\n"}}) {
		t.Fatalf("frames = %+v", got)
	}
}

func TestAttachStderrSurvivesFailedBoot(t *testing.T) {
	h := newVMHarness(t)
	id, err := h.b.Create(context.Background(), testSpec("ctr_a"))
	if err != nil {
		t.Fatal(err)
	}
	rc, err := h.b.AttachStderr(context.Background(), id)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = rc.Close() }()
	h.g.onStart = func(s *guestSession, _ vmproto.StartConfig) {
		s.send(vmproto.Msg{Type: "error", Error: &vmproto.Error{Code: "user_unknown"}})
	}
	assertReason(t, h.b.Start(context.Background(), id), ReasonStartFailed)
	h.g.mu.Lock()
	h.g.onStart = func(s *guestSession, _ vmproto.StartConfig) {
		s.send(vmproto.Msg{Type: "started"})
		s.send(logMsg("stderr", "second boot\n"))
		s.send(exitedMsg(0))
	}
	h.g.mu.Unlock()
	if err := h.b.Start(context.Background(), id); err != nil {
		t.Fatal(err)
	}
	if got := readFrames(t, rc); !reflect.DeepEqual(got, []frame{{2, "second boot\n"}}) {
		t.Fatalf("frames = %+v", got)
	}
}

func TestRemoveEndsLogStreams(t *testing.T) {
	h := newVMHarness(t)
	id, err := h.b.Create(context.Background(), testSpec("ctr_a"))
	if err != nil {
		t.Fatal(err)
	}
	rc, err := h.b.AttachStderr(context.Background(), id)
	if err != nil {
		t.Fatal(err)
	}
	if err := h.b.Remove(context.Background(), id); err != nil {
		t.Fatal(err)
	}
	if got := readFrames(t, rc); len(got) != 0 {
		t.Fatalf("frames = %+v", got)
	}
}

func TestLogRingChargesPerLineOverhead(t *testing.T) {
	h := newLogHub()
	r := newRun()
	for range 100_000 {
		h.add(r, &vmproto.Log{Stream: "stderr", Line: []byte("x")}, time.Time{})
	}
	if h.bytes > logRingBytes {
		t.Fatalf("accounted %d bytes, bound %d", h.bytes, logRingBytes)
	}
	if limit := logRingBytes / (1 + logFrameOverhead); len(h.ring) > limit {
		t.Fatalf("%d one-byte lines kept, at most %d fit the bound", len(h.ring), limit)
	}
	if want := len(h.ring) * (1 + logFrameOverhead); h.bytes != want {
		t.Fatalf("accounted %d bytes for %d lines, want %d", h.bytes, len(h.ring), want)
	}
}
