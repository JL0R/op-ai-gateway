// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package wlrt

import (
	"context"
	"encoding/binary"
	"encoding/json"
	"io"
	"strconv"
	"strings"
	"testing"
	"time"
)

func init() {
	logTailGrace = 30 * time.Millisecond
	logBackoffFloor, logBackoffCeil = 2*time.Millisecond, 10*time.Millisecond
}

// muxFrame is one Docker multiplexed log frame (1 = stdout, 2 = stderr).
func muxFrame(stream byte, text string) []byte {
	b := make([]byte, 8, 8+len(text))
	b[0] = stream
	binary.BigEndian.PutUint32(b[4:], uint32(len(text)))
	return append(b, text...)
}

// logRun starts container "a" with its log follow stream wired to the
// returned pipe writer.
func logRun(t *testing.T, mut func(*ContainerSpec)) (*harness, io.WriteCloser) {
	t.Helper()
	fd := newFakeDocker()
	pr, pw := io.Pipe()
	fd.logStream = pr
	h := newHarness(t, fd, nil)
	t.Cleanup(func() { _ = pw.Close() })
	s := wspec("a", modePinned)
	if mut != nil {
		mut(&s)
	}
	h.r.Apply(docOf(s))
	h.waitState("a", StateRunning)
	return h, pw
}

type drained struct {
	scroll  []logBatch
	live    []logBatch
	entries []logEntry
}

func (h *harness) drainAll() drained {
	var d drained
	for _, raw := range h.r.DrainLogFrames() {
		var b logBatch
		if err := json.Unmarshal(raw, &b); err != nil {
			h.t.Fatalf("bad frame %s: %v", raw, err)
		}
		if b.Scrollback {
			d.scroll = append(d.scroll, b)
		} else {
			d.live = append(d.live, b)
		}
		d.entries = append(d.entries, b.Entries...)
	}
	return d
}

func (d drained) text() string {
	var sb strings.Builder
	for _, e := range d.entries {
		sb.WriteString(e.Text)
	}
	return sb.String()
}

// waitText drains until the accumulated live text contains want.
func (h *harness) waitText(want string) string {
	h.t.Helper()
	var all strings.Builder
	h.waitFor("log text "+want, func() bool {
		all.WriteString(h.drainAll().text())
		return strings.Contains(all.String(), want)
	})
	return all.String()
}

// retained reports whether container id's log ring holds text.
func (h *harness) retained(id, text string) bool {
	hub := h.r.logs
	hub.mu.Lock()
	defer hub.mu.Unlock()
	l := hub.logs[id]
	if l == nil {
		return false
	}
	for _, e := range l.ring.items() {
		if strings.Contains(e.Text, text) {
			return true
		}
	}
	return false
}

func (h *harness) watch(raw string) {
	h.t.Helper()
	if err := h.r.SetLogWatch(json.RawMessage(raw)); err != nil {
		h.t.Fatalf("SetLogWatch: %v", err)
	}
}

// Review Focus 4: a secret split across two writes is masked.
func TestLogsMaskSecrets(t *testing.T) {
	h, pw := logRun(t, nil)
	h.watch(`{"container_ids":["a"],"epochs":{"a":1}}`)
	h.drainAll() // the (empty) scrollback
	_, _ = pw.Write(muxFrame(1, "token=s3cr3t-"))
	_, _ = pw.Write(muxFrame(1, "value done\n"))
	got := h.waitText("done")
	if strings.Contains(got, "s3cr3t") {
		t.Fatalf("secret leaked into live frames: %q", got)
	}
	if !strings.Contains(got, "token=${secret:TOKEN} done") {
		t.Fatalf("live text = %q, want the mask in place of the secret", got)
	}
	// The retained history is masked too.
	h.watch(`{"container_ids":["a"],"epochs":{"a":2}}`)
	d := h.drainAll()
	if strings.Contains(d.text(), "s3cr3t") || !strings.Contains(d.text(), "${secret:TOKEN}") {
		t.Fatalf("scrollback text = %q", d.text())
	}
}

func TestLogsMaskRegistryPassword(t *testing.T) {
	h, pw := logRun(t, func(s *ContainerSpec) {
		s.RegistryAuth = `{"username":"u","password":"hunter2-registry"}`
	})
	h.watch(`{"container_ids":["a"],"epochs":{"a":1}}`)
	h.drainAll()
	_, _ = pw.Write(muxFrame(2, "login hunter2-registry ok\n"))
	got := h.waitText("ok")
	if strings.Contains(got, "hunter2") {
		t.Fatalf("registry password leaked: %q", got)
	}
}

func TestLogWatchScrollbackAndEpoch(t *testing.T) {
	h, pw := logRun(t, nil)
	_, _ = pw.Write(muxFrame(1, "one\n"))
	// Retention is unconditional: wait until "one" is in the ring before the
	// first watch, so it arrives as scrollback and not as live output.
	h.waitFor("one retained", func() bool { return h.retained("a", "one") })
	h.watch(`{"container_ids":["a"],"epochs":{"a":1}}`)
	var d drained
	h.waitFor("scrollback with one", func() bool {
		d = h.drainAll()
		return strings.Contains(d.text(), "one")
	})
	if len(d.scroll) != 1 || d.scroll[0].More || d.scroll[0].ContainerID != "a" || len(d.live) != 0 {
		t.Fatalf("first drain = %+v, want one final scrollback batch", d)
	}
	var started bool
	for _, e := range d.entries {
		started = started || (e.Event == eventStarted && e.Stream == streamEvent)
	}
	if !started {
		t.Fatalf("no started event in scrollback %+v", d.entries)
	}
	if d := h.drainAll(); len(d.entries) != 0 {
		t.Fatalf("idle drain = %+v, want nothing", d)
	}
	_, _ = pw.Write(muxFrame(1, "two\n"))
	var live drained
	h.waitFor("live two", func() bool {
		live = h.drainAll()
		return strings.Contains(live.text(), "two")
	})
	if len(live.scroll) != 0 || strings.Contains(live.text(), "one") {
		t.Fatalf("live drain = %+v, want only the new output", live)
	}
	h.watch(`{"container_ids":["a"],"epochs":{"a":1}}`) // same epoch: no replay
	if d := h.drainAll(); len(d.scroll) != 0 {
		t.Fatalf("same epoch replayed: %+v", d)
	}
	h.watch(`{"container_ids":["a"],"epochs":{"a":2}}`) // a new viewer: replay
	d = h.drainAll()
	if len(d.scroll) != 1 || !strings.Contains(d.text(), "one") || !strings.Contains(d.text(), "two") {
		t.Fatalf("epoch bump drain = %+v, want full scrollback", d)
	}
}

func TestLogFramesNotSentWithoutWatch(t *testing.T) {
	h, pw := logRun(t, nil)
	_, _ = pw.Write(muxFrame(1, "noisy\n"))
	h.settled()
	if f := h.r.DrainLogFrames(); f != nil {
		t.Fatalf("frames without a watch: %s", f)
	}
	// A watch on another container streams nothing for this one.
	h.watch(`{"container_ids":["other"],"epochs":{}}`)
	for _, raw := range h.r.DrainLogFrames() {
		if strings.Contains(string(raw), `"container_id":"a"`) {
			t.Fatalf("frame for an unwatched container: %s", raw)
		}
	}
	// A malformed command watches nothing.
	if err := h.r.SetLogWatch(json.RawMessage(`{`)); err == nil {
		t.Fatal("malformed command accepted")
	}
	if f := h.r.DrainLogFrames(); f != nil {
		t.Fatalf("frames after a malformed watch: %s", f)
	}
}

func TestLogWatchCappedAt64(t *testing.T) {
	h, _ := logRun(t, nil)
	ids := make([]string, 70)
	for i := range ids {
		ids[i] = "c" + string(rune('A'+i%26)) + string(rune('a'+i/26))
	}
	raw, _ := json.Marshal(logWatchCommand{ContainerIDs: ids})
	h.watch(string(raw))
	if n := len(h.r.DrainLogFrames()); n != 64 {
		t.Fatalf("watched %d containers, want the cap of 64", n)
	}
	h.r.logs.mu.Lock()
	n := len(h.r.logs.logs)
	h.r.logs.mu.Unlock()
	if n != 1 { // only the real container "a": watched unknown ids create no state
		t.Fatalf("hub holds %d container logs, want 1", n)
	}
}

func TestLogsRecordExitEvent(t *testing.T) {
	h, _ := logRun(t, nil)
	st, _ := h.status("a")
	h.fd.crash(st.DockerID, 3)
	h.adv(monitorInterval)
	epoch := 0
	h.waitFor("exited event", func() bool {
		epoch++
		h.watch(`{"container_ids":["a"],"epochs":{"a":` + strconv.Itoa(epoch) + `}}`)
		for _, e := range h.drainAll().entries {
			if e.Event == eventExited && e.ExitCode != nil && *e.ExitCode == 3 {
				return true
			}
		}
		return false
	})
}

func mux(frames ...[]byte) io.ReadCloser {
	var b []byte
	for _, f := range frames {
		b = append(b, f...)
	}
	return io.NopCloser(strings.NewReader(string(b)))
}

func TestLogFollowerReattachesAfterCleanEOF(t *testing.T) {
	fd := newFakeDocker()
	pr, pw := io.Pipe()
	fd.logQueue = []io.ReadCloser{mux(muxFrame(1, "one\n")), pr}
	h := newHarness(t, fd, nil)
	t.Cleanup(func() { _ = pw.Close() })
	h.r.Apply(docOf(wspec("a", modePinned)))
	h.waitState("a", StateRunning)
	h.watch(`{"container_ids":["a"],"epochs":{"a":1}}`)
	h.waitFor("second attach", func() bool { return fd.logAttaches() >= 2 })
	_, _ = pw.Write(muxFrame(1, "two\n"))
	var all strings.Builder
	h.waitFor("both lines", func() bool {
		all.WriteString(h.drainAll().text())
		return strings.Contains(all.String(), "one") && strings.Contains(all.String(), "two")
	})
}

// A replay that repeats the last line before the break does not duplicate it.
func TestLogFollowerDropsRepeatedLastLineOnReattach(t *testing.T) {
	fd := newFakeDocker()
	fd.logQueue = []io.ReadCloser{mux(muxFrame(1, "a\nb\n")), mux(muxFrame(1, "b\nc\n"))}
	h := newHarness(t, fd, nil)
	h.r.Apply(docOf(wspec("a", modePinned)))
	h.waitState("a", StateRunning)
	h.waitFor("two attaches", func() bool { return fd.logAttaches() >= 3 })
	h.watch(`{"container_ids":["a"],"epochs":{"a":1}}`)
	if got := h.drainAll().text(); got != "a\nb\nc\n" {
		t.Fatalf("history = %q, want a b c once each", got)
	}
}

func TestLogFollowerEndsAfterStopAndRemoval(t *testing.T) {
	fd := newFakeDocker()
	h := newHarness(t, fd, nil)
	s := wspec("a", modePinned)
	h.r.Apply(docOf(s))
	h.waitState("a", StateRunning)
	s.AdminState, s.SpecHash = adminForceStop, "h2"
	h.r.Apply(docOf(s))
	h.waitState("a", StateStopped)
	h.waitFor("follower ended", func() bool {
		n := fd.logAttaches()
		time.Sleep(60 * time.Millisecond)
		return fd.logAttaches() == n
	})
	h.r.Apply(docOf())
	h.waitFor("forgotten", func() bool { var n int; h.r.call(func() { n = len(h.r.ctrs) }); return n == 0 })
	n := fd.logAttaches()
	time.Sleep(60 * time.Millisecond)
	if fd.logAttaches() != n {
		t.Fatal("log attaches continue after removal")
	}
}

// Output written by a follower after its container was removed is never
// recorded, masked or not, and watching unknown ids creates no state.
func TestLogsNothingRecordedAfterRemoval(t *testing.T) {
	old := logTailGrace
	logTailGrace = 500 * time.Millisecond
	t.Cleanup(func() { logTailGrace = old })
	h, pw := logRun(t, nil)
	h.r.Apply(docOf())
	h.waitFor("forgotten", func() bool { var n int; h.r.call(func() { n = len(h.r.ctrs) }); return n == 0 })
	go func() { _, _ = pw.Write(muxFrame(1, "late s3cr3t-value\n")) }()
	time.Sleep(30 * time.Millisecond)
	h.watch(`{"container_ids":["a"],"epochs":{"a":1}}`)
	d := h.drainAll()
	if strings.Contains(d.text(), "s3cr3t") || len(d.entries) != 0 {
		t.Fatalf("recorded after removal: %+v", d.entries)
	}
	h.r.logs.mu.Lock()
	n := len(h.r.logs.logs)
	h.r.logs.mu.Unlock()
	if n != 0 {
		t.Fatalf("hub still holds %d container logs", n)
	}
}

func TestLogsEventFollowsLastOutput(t *testing.T) {
	h, pw := logRun(t, nil)
	_, _ = pw.Write(muxFrame(1, "last words\n"))
	s := wspec("a", modePinned)
	s.AdminState, s.SpecHash = adminForceStop, "h2"
	h.r.Apply(docOf(s))
	h.waitState("a", StateStopped)
	h.watch(`{"container_ids":["a"],"epochs":{"a":1}}`)
	var order []string
	h.waitFor("stopped event", func() bool {
		for _, e := range h.drainAll().entries {
			if e.Text != "" {
				order = append(order, "text")
			}
			if e.Event != "" {
				order = append(order, e.Event)
			}
		}
		return len(order) > 0 && order[len(order)-1] == eventStopped
	})
	if strings.Join(order, ",") != "started,text,stopped" {
		t.Fatalf("order = %v, want started,text,stopped", order)
	}
}

func TestLogsMaskSecretSplitOnStderr(t *testing.T) {
	h, pw := logRun(t, nil)
	h.watch(`{"container_ids":["a"],"epochs":{"a":1}}`)
	h.drainAll()
	_, _ = pw.Write(muxFrame(2, "err s3cr3t"))
	_, _ = pw.Write(muxFrame(2, "-value end\n"))
	got := h.waitText("end")
	if strings.Contains(got, "s3cr3t") || !strings.Contains(got, "err ${secret:TOKEN} end") {
		t.Fatalf("stderr text = %q", got)
	}
}

// Policy: values shorter than 8 bytes are not masked (they would shred output).
func TestLogsShortSecretNotMasked(t *testing.T) {
	h, pw := logRun(t, func(s *ContainerSpec) { s.Secrets = map[string]string{"PIN": "1234567"} })
	h.watch(`{"container_ids":["a"],"epochs":{"a":1}}`)
	h.drainAll()
	_, _ = pw.Write(muxFrame(1, "pin=1234567 end\n"))
	if got := h.waitText("end"); !strings.Contains(got, "1234567") {
		t.Fatalf("short secret was masked: %q", got)
	}
}

func TestLogCapsEmitDroppedEvent(t *testing.T) {
	hub := newLogHub(time.Now)
	hub.configure("a", nil, "")
	hub.setWatch([]string{"a"}, map[string]uint64{"a": 1})
	hub.drain() // empty scrollback
	line := []byte(strings.Repeat("x", 4<<10) + "\n")
	for range 20 { // 80 KiB: over the 64 KiB live queue
		hub.write("a", streamStdout, line, &streamMask{})
	}
	live := hub.drain()
	if len(live) != 1 || live[0].Scrollback || live[0].Entries[0].Event != eventDropped {
		t.Fatalf("live drain = %+v, want a dropped event first", live)
	}
	for range 100 { // 400 KiB: over the 256 KiB ring
		hub.write("a", streamStdout, line, &streamMask{})
	}
	hub.drain()
	hub.setWatch([]string{"a"}, map[string]uint64{"a": 2})
	var scroll []logBatch
	for {
		b := hub.drain()
		scroll = append(scroll, b...)
		if len(b) == 0 || !b[0].More {
			break
		}
	}
	if len(scroll) < 2 || !scroll[0].Scrollback || scroll[0].Entries[0].Event != eventDropped {
		t.Fatalf("scrollback = %d batches, first %+v, want chunks led by a dropped event", len(scroll), scroll[0].Entries[0])
	}
	if !scroll[0].More || scroll[len(scroll)-1].More {
		t.Fatal("scrollback chunk flags wrong")
	}
}

// A push onto a full ring must not copy the retained entries.
func TestLogRingAppendIsAmortised(t *testing.T) {
	hub := newLogHub(time.Now)
	hub.configure("a", nil, "")
	hub.setWatch([]string{"a"}, map[string]uint64{"a": 1})
	hub.mu.Lock()
	defer hub.mu.Unlock()
	l := hub.logs["a"]
	e := logEntry{Stream: streamStdout, Text: "line of output"}
	for range 10000 { // fill both queues past their caps
		hub.appendLocked("a", l, e)
	}
	allocs := testing.AllocsPerRun(5000, func() { hub.appendLocked("a", l, e) })
	if allocs > 0.1 {
		t.Fatalf("append to a full ring allocates %.2f times per line, want amortised ~0", allocs)
	}
	if l.ring.bytes > logRingBytes {
		t.Fatalf("ring holds %d bytes, over its cap", l.ring.bytes)
	}
}

// A restart with a rotated secret: the old container's late output is still
// masked with the old value, not just the new one.
func TestLogsOldFollowerMasksItsOwnSecretsAfterRotation(t *testing.T) {
	old := logTailGrace
	logTailGrace = 400 * time.Millisecond
	t.Cleanup(func() { logTailGrace = old })
	fd := newFakeDocker()
	pr1, pw1 := io.Pipe()
	pr2, pw2 := io.Pipe()
	fd.logQueue = []io.ReadCloser{pr1, pr2}
	h := newHarness(t, fd, nil)
	t.Cleanup(func() { _ = pw1.Close(); _ = pw2.Close() })
	s := wspec("a", modePinned)
	h.r.Apply(docOf(s))
	first := h.waitState("a", StateRunning)
	s.Secrets, s.SpecHash = map[string]string{"TOKEN": "rotated-secret-1"}, "h2"
	h.r.Apply(docOf(s))
	h.waitFor("old container stopped", func() bool { return len(fd.callsWith("stop "+first.DockerID)) > 0 })
	go func() { _, _ = pw1.Write(muxFrame(1, "late s3cr3t-value\n")) }()
	h.waitFor("restarted", func() bool {
		st, _ := h.status("a")
		return st.State == StateRunning && st.DockerID != first.DockerID
	})
	h.watch(`{"container_ids":["a"],"epochs":{"a":1}}`)
	var all strings.Builder
	h.waitFor("late line", func() bool {
		all.WriteString(h.drainAll().text())
		return strings.Contains(all.String(), "late")
	})
	if strings.Contains(all.String(), "s3cr3t") || !strings.Contains(all.String(), "late ${secret:TOKEN}") {
		t.Fatalf("old value not masked after rotation: %q", all.String())
	}
}

// A spec-change restart records the old container's stop before the new
// container's start.
func TestLogsRestartEventOrder(t *testing.T) {
	fd := newFakeDocker()
	pr1, pw1 := io.Pipe()
	pr2, pw2 := io.Pipe()
	fd.logQueue = []io.ReadCloser{pr1, pr2}
	h := newHarness(t, fd, nil)
	t.Cleanup(func() { _ = pw1.Close(); _ = pw2.Close() })
	s := wspec("a", modePinned)
	h.r.Apply(docOf(s))
	first := h.waitState("a", StateRunning)
	_, _ = pw1.Write(muxFrame(1, "old\n"))
	s.SpecHash = "h2"
	h.r.Apply(docOf(s))
	h.waitFor("restarted", func() bool {
		st, _ := h.status("a")
		return st.State == StateRunning && st.DockerID != first.DockerID
	})
	h.watch(`{"container_ids":["a"],"epochs":{"a":1}}`)
	var order []string
	h.waitFor("both starts", func() bool {
		for _, e := range h.drainAll().entries {
			if e.Text != "" {
				order = append(order, "text")
			}
			if e.Event != "" {
				order = append(order, e.Event)
			}
		}
		return strings.Join(order, ",") == "started,text,stopped,started"
	})
}

// A follower started while the container's log did not exist has no mask and
// fails closed: it records nothing, even once the log is re-added.
func TestLogFollowerWithoutMaskFailsClosed(t *testing.T) {
	fd := newFakeDocker()
	fd.logStream = io.NopCloser(strings.NewReader(string(muxFrame(1, "leak s3cr3t-value\n"))))
	hub := newLogHub(time.Now)
	sm := hub.newStreamMask("x")
	if sm != nil {
		t.Fatal("mask found for an unknown container")
	}
	hub.configure("x", map[string]string{"TOKEN": "s3cr3t-value"}, "") // re-added within the grace
	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	hub.follow(ctx, logSource{d: fd, id: "x", dockerID: "d1", now: time.Now, stdout: true}, sm)
	hub.setWatch([]string{"x"}, map[string]uint64{"x": 1})
	for _, b := range hub.drain() {
		if len(b.Entries) != 0 {
			t.Fatalf("unmasked follower recorded %+v", b.Entries)
		}
	}
}
