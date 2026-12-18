// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package wlrt

import (
	"encoding/binary"
	"encoding/json"
	"io"
	"strconv"
	"strings"
	"testing"
)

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
	// Retention is unconditional: wait until "one" is in the ring.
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
