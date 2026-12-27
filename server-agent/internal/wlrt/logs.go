// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package wlrt

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"op-ai-server-agent/internal/wlrt/docker"
	"sort"
	"strconv"
	"sync"
	"time"
	"unicode/utf8"
)

// Container logs: the follow stream of each running container feeds a
// byte-bounded ring (always, whether or not anyone watches) and, for watched
// containers, a bounded live queue the agent drains onto the workload_log
// frame. The shape mirrors internal/runtime's LogStore (retention always,
// streaming on demand, scrollback replay on a new epoch) but is much smaller:
// a container has one process, no instances and no log files, so one ring and
// one queue per container suffice. It is a separate implementation, not a
// shared one, because LogStore's records, markers and drain rotation are
// built around those model-specific units.
//
// Secret values never reach the ring or the queue: every write is masked
// first, with the bytes that could still begin a secret held back until the
// next write (a secret split over two writes is masked).
const (
	// logRingBytes bounds one container's retained history (text plus
	// per-entry overhead).
	logRingBytes = 256 << 10
	// logPendingBytes bounds one watched container's live queue.
	logPendingBytes = 64 << 10
	// logDrainBudget bounds the live bytes one DrainLogFrames returns.
	logDrainBudget = 128 << 10
	// logBatchBytes bounds the charged size of one frame's entries. A frame's
	// JSON is at most ~6x its text (escapes) plus per-entry envelope, so a
	// batch stays far below the gateway's 1 MiB frame limit by construction.
	logBatchBytes = 64 << 10
	// logEntryText bounds one entry's text; longer output is split.
	logEntryText = 16 << 10
	// logEntryOverhead is charged per entry on top of its text.
	logEntryOverhead = 64
	// maxWatchedContainers caps one workload_log_config command.
	maxWatchedContainers = 64
)

// Log stream names. Lifecycle events travel on the "event" stream.
const (
	streamStdout = "stdout"
	streamStderr = "stderr"
	streamEvent  = "event"
)

// Lifecycle event names.
const (
	eventStarted = "started"
	eventExited  = "exited"
	eventStopped = "stopped"
	eventDropped = "dropped"
)

// logEntry is one record of a container's log (the workload_log wire shape).
type logEntry struct {
	At       time.Time `json:"at"`
	Stream   string    `json:"stream"`
	Text     string    `json:"text,omitempty"`
	Event    string    `json:"event,omitempty"`
	ExitCode *int      `json:"exit_code,omitempty"`
}

func (e logEntry) size() int { return len(e.Text) + logEntryOverhead }

// logBatch is one workload_log payload.
type logBatch struct {
	ContainerID string     `json:"container_id"`
	Scrollback  bool       `json:"scrollback"`
	More        bool       `json:"more"`
	Entries     []logEntry `json:"entries"`
}

// logWatchCommand is the workload_log_config payload.
type logWatchCommand struct {
	ContainerIDs []string          `json:"container_ids"`
	Epochs       map[string]uint64 `json:"epochs,omitempty"`
}

// clog is one container's log state.
type clog struct {
	masker *secretMasker
	// followers are the streamMasks bound to this log that are still
	// running, so a live mask push (mask_push.go) can swap their masker.
	// Per log, not per id: a follower of a superseded log never gets the
	// next generation's masker. Guarded by logHub.mu.
	followers map[*streamMask]struct{}

	ring        entryQ
	ringDropped int64 // text bytes evicted from the ring so far
	pending     entryQ
	dropped     int64 // text bytes lost from pending since the last drain
}

// entryQ is a FIFO of entries with a byte charge. Trimming advances a head
// index and compacts only when half the backing slice is dead, so a push onto
// a full queue is amortised O(1) (no copy of the retained entries per line).
type entryQ struct {
	buf   []logEntry
	head  int
	bytes int
}

func (q *entryQ) len() int          { return len(q.buf) - q.head }
func (q *entryQ) items() []logEntry { return q.buf[q.head:] }

func (q *entryQ) push(e logEntry) {
	q.buf = append(q.buf, e)
	q.bytes += e.size()
}

// pop removes the n oldest entries.
func (q *entryQ) pop(n int) (text int64) {
	for ; n > 0 && q.head < len(q.buf); n-- {
		e := q.buf[q.head]
		q.buf[q.head] = logEntry{}
		q.head++
		q.bytes -= e.size()
		text += int64(len(e.Text))
	}
	if q.head == len(q.buf) {
		q.buf, q.head, q.bytes = q.buf[:0], 0, 0
	} else if q.head >= 64 && q.head*2 >= len(q.buf) {
		n := copy(q.buf, q.buf[q.head:])
		clear(q.buf[n:])
		q.buf, q.head = q.buf[:n], 0
	}
	return text
}

// trim drops the oldest entries while the charge exceeds max (the newest
// always stays) and returns the text bytes dropped.
func (q *entryQ) trim(maxBytes int) (text int64) {
	n, b := 0, q.bytes
	for it := q.items(); b > maxBytes && n < len(it)-1; n++ {
		b -= it[n].size()
	}
	return q.pop(n)
}

func (q *entryQ) reset() { *q = entryQ{} }

// logHub holds every container's log state under one mutex: writers are the
// per-container follow goroutines, readers the agent's flush loop.
type logHub struct {
	mu   sync.Mutex
	logs map[string]*clog
	now  func() time.Time

	watching map[string]bool
	epoch    map[string]uint64
	// due: a snapshot has been asked for; the value says whether the
	// container was already watched (an existing viewer's live stream must
	// not be interrupted: its queue goes out first). replay holds what is
	// left of an in-flight history replay, ready marking that one exists
	// (an empty history is still an answer).
	due    map[string]bool
	replay map[string][]logEntry
	ready  map[string]bool

	// Removed instances' stderr tails (tail.go), guarded by mu too.
	tails     map[string]retainedTail
	tailOrder []string // ids in retention order, oldest first
	draining  map[string]*drain
}

func newLogHub(now func() time.Time) *logHub {
	return &logHub{
		logs:     map[string]*clog{},
		now:      now,
		watching: map[string]bool{},
		epoch:    map[string]uint64{},
		due:      map[string]bool{},
		replay:   map[string][]logEntry{},
		ready:    map[string]bool{},
		tails:    map[string]retainedTail{},
		draining: map[string]*drain{},
	}
}

func streamIdx(stream string) int {
	if stream == streamStderr {
		return 1
	}
	return 0
}

// configure sets container id's masked secret values: its spec secrets and
// the registry auth credential. Followers already running keep the masker
// they started with (see streamMask), so a rotated secret still masks its old
// value in the old container's late output.
func (h *logHub) configure(id string, secrets map[string]string, registryAuth string) {
	m := newSecretMasker(maskPairsFor(secrets, registryAuth))
	h.mu.Lock()
	defer h.mu.Unlock()
	h.supersedeDrainLocked(id)
	l := h.logs[id]
	if l == nil {
		l = &clog{}
		h.logs[id] = l
	}
	if l.masker.same(m) {
		return
	}
	l.masker = m
}

// maskPairsFor lists the values to mask, in a stable order. The registry
// credential is masked both as given and, when it decodes (plain or base64
// JSON with a "password"), as the password it carries.
func maskPairsFor(secrets map[string]string, registryAuth string) []maskPair {
	names := make([]string, 0, len(secrets))
	for n := range secrets {
		names = append(names, n)
	}
	sort.Strings(names)
	pairs := make([]maskPair, 0, len(names)+2)
	for _, n := range names {
		pairs = append(pairs, maskPair{value: secrets[n], mask: "${secret:" + n + "}"})
	}
	if registryAuth != "" {
		pairs = append(pairs, maskPair{value: registryAuth, mask: "${registry_auth}"})
		if pw := registryPassword(registryAuth); pw != "" {
			pairs = append(pairs, maskPair{value: pw, mask: "${registry_password}"})
		}
	}
	return pairs
}

func registryPassword(auth string) string {
	var v struct {
		Password string `json:"password"`
	}
	if json.Unmarshal([]byte(auth), &v) == nil && v.Password != "" {
		return v.Password
	}
	for _, enc := range []*base64.Encoding{base64.StdEncoding, base64.URLEncoding, base64.RawURLEncoding, base64.RawStdEncoding} {
		if raw, err := enc.DecodeString(auth); err == nil && json.Unmarshal(raw, &v) == nil && v.Password != "" {
			return v.Password
		}
	}
	return ""
}

// write masks b and records it as output of container id on stream. Output
// of a container the hub does not know (removed meanwhile) is dropped.
func (h *logHub) write(id, stream string, b []byte, sm *streamMask) {
	if len(b) == 0 {
		return
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	l := h.logs[id]
	if l == nil || sm != nil && sm.l != nil && sm.l != l {
		return // removed, or the id now belongs to a newer instance
	}
	if sm == nil {
		return // no mask known: fail closed, record nothing
	}
	h.recordLocked(id, l, stream, sm.mask(stream, b, false))
}

// flush resolves what sm still holds back on stream (the stream ended:
// nothing can complete a split value any more).
func (h *logHub) flush(id, stream string, sm *streamMask) {
	h.mu.Lock()
	defer h.mu.Unlock()
	l := h.logs[id]
	if l == nil || sm == nil || sm.l != nil && sm.l != l || sm.carry[streamIdx(stream)].empty() {
		return
	}
	h.recordLocked(id, l, stream, sm.mask(stream, nil, true))
}

// streamMask is one follower's masking state: the masker that was current
// when the follower started and the bytes it holds back per stream. A nil
// streamMask (no container log existed when the follower started) fails
// closed: its output is dropped, never recorded unmasked.
type streamMask struct {
	l     *clog // the log this follower writes to; nil: not checked
	m     *secretMasker
	carry [2]maskCarry // stdout, stderr
}

func (sm *streamMask) mask(stream string, b []byte, final bool) string {
	return sm.m.mask(&sm.carry[streamIdx(stream)], b, final)
}

// current returns id's log, to bind later events to it (see eventOn).
func (h *logHub) current(id string) *clog {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.logs[id]
}

// newStreamMask binds a follower to container id's current masker and
// registers it with the log, so a later mask push reaches it. It returns nil
// when id has no log yet (the follower then fails closed, see streamMask).
func (h *logHub) newStreamMask(id string) *streamMask {
	h.mu.Lock()
	defer h.mu.Unlock()
	if l := h.logs[id]; l != nil {
		sm := &streamMask{m: l.masker, l: l}
		if l.followers == nil {
			l.followers = map[*streamMask]struct{}{}
		}
		l.followers[sm] = struct{}{}
		return sm
	}
	return nil
}

// endStreamMask unregisters a follower that has ended (nil is a no-op).
func (h *logHub) endStreamMask(sm *streamMask) {
	if sm == nil || sm.l == nil {
		return
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	delete(sm.l.followers, sm)
}

// event records a lifecycle entry.
func (h *logHub) event(id, event string, exit *int) {
	h.eventOn(id, nil, event, exit)
}

// eventOn records a lifecycle entry on id's log; with a non-nil only, just
// when that is still id's log (an instance re-created under the same id has a
// log of its own, which a predecessor's late events must not enter).
func (h *logHub) eventOn(id string, only *clog, event string, exit *int) {
	h.mu.Lock()
	defer h.mu.Unlock()
	l := h.logs[id]
	if l == nil || only != nil && only != l {
		return
	}
	var code *int
	if exit != nil {
		v := *exit
		code = &v
	}
	h.appendLocked(id, l, logEntry{At: h.now(), Stream: streamEvent, Event: event, ExitCode: code})
}

// recordLocked appends already-masked text, split into bounded entries on
// rune boundaries.
func (h *logHub) recordLocked(id string, l *clog, stream, text string) {
	for text != "" {
		n := min(len(text), logEntryText)
		for n < len(text) && n > 0 && !utf8.RuneStart(text[n]) {
			n--
		}
		if n == 0 {
			n = min(len(text), logEntryText)
		}
		h.appendLocked(id, l, logEntry{At: h.now(), Stream: stream, Text: text[:n]})
		text = text[n:]
	}
}

// appendLocked adds e to the ring (trimmed to its cap) and, for a watched
// container, to the live queue (oldest dropped and counted past its cap).
func (h *logHub) appendLocked(id string, l *clog, e logEntry) {
	l.ring.push(e)
	l.ringDropped += l.ring.trim(logRingBytes)
	if !h.watching[id] {
		return
	}
	l.pending.push(e)
	l.dropped += l.pending.trim(logPendingBytes)
}

// forget drops a container's history (it left the document). The watch
// request stays: a container that returns under the same id is streamed again.
func (h *logHub) forget(id string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if l := h.logs[id]; l != nil {
		clear(l.followers)
	}
	delete(h.logs, id)
	delete(h.replay, id)
	delete(h.ready, id)
}

func (h *logHub) dropWatchLocked(id string) {
	delete(h.watching, id)
	delete(h.epoch, id)
	delete(h.due, id)
	delete(h.replay, id)
	delete(h.ready, id)
	if l := h.logs[id]; l != nil {
		l.pending.reset()
		l.dropped = 0
	}
}

// setWatch replaces the watch set. A container new to the set, or whose epoch
// changed, gets a fresh history replay (taken in drain, atomically with the
// cut of its live queue); one that leaves the set loses its queue and replay.
func (h *logHub) setWatch(ids []string, epochs map[string]uint64) {
	next := make(map[string]bool, len(ids))
	for _, id := range ids {
		if id != "" {
			next[id] = true
		}
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	for id := range h.watching {
		if !next[id] {
			h.dropWatchLocked(id)
		}
	}
	for id := range next {
		if h.watching[id] && h.epoch[id] == epochs[id] {
			continue
		}
		h.epoch[id] = epochs[id]
		delete(h.replay, id)
		delete(h.ready, id)
		h.due[id] = h.watching[id]
	}
	h.watching = next
}

// drain returns the batches queued since the last call: per watched
// container either the next chunk of its history replay or its live output.
// Nothing watched means nothing returned, however much the containers write.
// A watched id the hub has no state for gets an empty scrollback and creates
// nothing.
func (h *logHub) drain() []logBatch {
	h.mu.Lock()
	defer h.mu.Unlock()
	if len(h.watching) == 0 {
		return nil
	}
	ids := make([]string, 0, len(h.watching))
	for id := range h.watching {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	budget := logDrainBudget
	var out []logBatch
	for _, id := range ids {
		if b, ok := h.drainOneLocked(id, &budget); ok {
			out = append(out, b)
		}
	}
	return out
}

// drainOneLocked is drain for one watched id: a due replay begins (unless
// the existing viewer is still owed its live output, which goes out first),
// a running replay yields its next chunk, else the live output within the
// budget. ok is false when nothing goes out. h.mu is held.
func (h *logHub) drainOneLocked(id string, budget *int) (logBatch, bool) {
	l := h.logs[id]
	if l == nil {
		l = &clog{} // scratch: never stored
	}
	if hadViewer, due := h.due[id]; due {
		if hadViewer && l.pending.len() > 0 && *budget > 0 {
			// The existing viewer is still owed its live output: it goes
			// out first and the replay begins next interval.
			return *h.takeLive(id, l, budget), true
		}
		delete(h.due, id)
		h.beginReplayLocked(id, l)
	}
	if h.ready[id] {
		return h.nextReplayChunkLocked(id), true
	}
	if l.pending.len() == 0 && l.dropped == 0 || *budget <= 0 {
		return logBatch{}, false
	}
	return *h.takeLive(id, l, budget), true
}

// beginReplayLocked snapshots l's history (a dropped marker first when the
// ring lost output) as id's replay and discards its queued live output, which
// the replay covers. h.mu is held.
func (h *logHub) beginReplayLocked(id string, l *clog) {
	snap := make([]logEntry, 0, l.ring.len()+1)
	if l.ringDropped > 0 {
		at := h.now()
		if l.ring.len() > 0 {
			at = l.ring.items()[0].At
		}
		snap = append(snap, droppedEntry(at, l.ringDropped))
	}
	h.replay[id] = append(snap, l.ring.items()...)
	h.ready[id] = true
	l.pending.reset()
	l.dropped = 0
}

// nextReplayChunkLocked cuts the next scrollback batch from id's replay and
// ends the replay with its last chunk. h.mu is held.
func (h *logHub) nextReplayChunkLocked(id string) logBatch {
	chunk, rest := splitChunk(h.replay[id], logBatchBytes)
	if len(rest) == 0 {
		delete(h.replay, id)
		delete(h.ready, id)
	} else {
		h.replay[id] = rest
	}
	return logBatch{ContainerID: id, Scrollback: true, More: len(rest) > 0, Entries: nonNil(chunk)}
}

func droppedEntry(at time.Time, n int64) logEntry {
	return logEntry{At: at, Stream: streamEvent, Event: eventDropped, Text: strconv.FormatInt(n, 10) + " bytes dropped"}
}

// takeLive cuts up to the remaining budget (and one batch) from l's queue.
// The caller checked that there is something to take.
func (h *logHub) takeLive(id string, l *clog, budget *int) *logBatch {
	var entries []logEntry
	if l.dropped > 0 {
		at := h.now()
		if l.pending.len() > 0 {
			at = l.pending.items()[0].At
		}
		entries = append(entries, droppedEntry(at, l.dropped))
		l.dropped = 0
	}
	chunk, _ := splitChunk(l.pending.items(), min(*budget, logBatchBytes))
	entries = append(entries, chunk...) // copies: pop zeroes the queue's slots
	for _, e := range chunk {
		*budget -= e.size()
	}
	l.pending.pop(len(chunk))
	return &logBatch{ContainerID: id, Entries: nonNil(entries)}
}

// splitChunk takes entries from the front while their charged size fits max
// (always at least one).
func splitChunk(es []logEntry, maxBytes int) (chunk, rest []logEntry) {
	n, used := 0, 0
	for n < len(es) {
		s := es[n].size()
		if n > 0 && used+s > maxBytes {
			break
		}
		used += s
		n++
	}
	return es[:n], es[n:]
}

func nonNil(es []logEntry) []logEntry {
	if es == nil {
		return []logEntry{}
	}
	return es
}

// ---- Runtime surface ----

// SetLogWatch applies a gateway workload_log_config payload
// ({"container_ids":[...],"epochs":{id:n}}): the full set of containers whose
// output is streamed. Empty or malformed means watch nothing (the error is
// returned for a malformed one); the set is capped at maxWatchedContainers.
func (r *Runtime) SetLogWatch(raw json.RawMessage) error {
	var cmd logWatchCommand
	var err error
	if len(raw) > 0 {
		if err = json.Unmarshal(raw, &cmd); err != nil {
			cmd = logWatchCommand{}
			err = errors.New("malformed workload_log_config payload")
		}
	}
	if len(cmd.ContainerIDs) > maxWatchedContainers {
		cmd.ContainerIDs = cmd.ContainerIDs[:maxWatchedContainers]
	}
	r.logs.setWatch(cmd.ContainerIDs, cmd.Epochs)
	return err
}

// DrainLogFrames returns the workload_log payloads queued since the last
// call, one marshaled batch each. Nothing is returned for an unwatched fleet.
func (r *Runtime) DrainLogFrames() []json.RawMessage {
	batches := r.logs.drain()
	if len(batches) == 0 {
		return nil
	}
	out := make([]json.RawMessage, 0, len(batches))
	for _, b := range batches {
		raw, err := json.Marshal(b)
		if err != nil {
			slog.Debug("workload: marshal log batch failed", "container", b.ContainerID)
			continue
		}
		out = append(out, raw)
	}
	return out
}

// ---- follow ----

var (
	// logBackoffFloor and logBackoffCeil pace re-attaching to a log stream that
	// ended or broke while the container is still the running one: the delay
	// doubles from min to max and resets once a stream delivered bytes.
	logBackoffFloor = 1 * time.Second
	logBackoffCeil  = 30 * time.Second
	// logTailGrace is how long a follower of a stopped or removed container
	// may keep reading the output the daemon still has queued, before it is
	// cancelled; the stop events are recorded after it ends.
	logTailGrace = 2 * time.Second
)

// maxLastLine bounds the remembered last line used to drop a duplicate after
// a re-attach.
const maxLastLine = 4 << 10

// follow copies the output of Docker container dockerID into container id's
// log until ctx ends (the owner cancels it when the container stops, is
// removed, or the runtime closes). A stream that ends cleanly or breaks is
// re-attached with a bounded backoff: while the container runs, a gap in its
// log must not be permanent. Output is masked per write; what the masker
// holds back is released whenever a stream ends. It returns once ctx ends or
// the daemon no longer knows the container.
//
// Re-attaching asks for output since the last chunk received (nanosecond
// granular). Residual risk: a line the daemon stamped before that instant
// but delivered after it is missed, and a line straddling it may repeat. The
// last complete line of each stream is remembered and dropped from the start
// of the replay when it repeats exactly, which covers the common case.
//
// A stdio container (src.stdout false) runs with the log driver "none", so
// there is no log to read or replay: its stderr comes from a stderr-only
// attach (src.first, made before the start, then fresh ones). An attach
// stream ends when the process stops; one that lasted at least the backoff
// floor is re-attached at once, so the stderr of a restarted process (a
// relay restart) is caught from its start (an attach to a stopped container
// waits for the start).
func (h *logHub) follow(ctx context.Context, src logSource, sm *streamMask) {
	f := &logFollowState{h: h, logSource: src, sm: sm}
	defer f.closeFirst()
	defer h.endStreamMask(sm)
	backoff := logBackoffFloor
	for ctx.Err() == nil {
		began := time.Now()
		got, err := f.attach(ctx)
		if got {
			backoff = logBackoffFloor
		}
		if ctx.Err() != nil || (err != nil && docker.ReasonOf(err) == docker.ReasonNotFound) {
			return
		}
		if !f.stdout && err == nil && time.Since(began) >= logBackoffFloor {
			backoff = logBackoffFloor
			continue // the process stopped: wait for the next one at once
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(backoff):
		}
		backoff = min(backoff*2, logBackoffCeil)
	}
}

// logFollowState is what follow carries from one attach to the next: where
// the next attach resumes and, per stream, the last complete line with
// whether the next chunk may repeat it. It is used by the follow goroutine
// alone.
type logFollowState struct {
	h *logHub
	logSource
	sm *streamMask

	since  time.Time
	last   [2][]byte // last complete line per stream
	dedupe [2]bool   // the next chunk per stream may repeat last
}

// logSource is where a follower reads: Docker container dockerID of
// container id, through GET /logs (stdout and stderr) or, when stdout is
// false (a stdio container: its stdout is the JSON-RPC stream with tool
// arguments, results and per-user credentials, never log output), through
// stderr-only attaches, the first of them first when set.
type logSource struct {
	d        dockerAPI
	id       string
	dockerID string
	now      func() time.Time
	stdout   bool
	first    io.ReadCloser
}

// closeFirst releases a first attach that was never read.
func (f *logFollowState) closeFirst() {
	if f.first != nil {
		_ = f.first.Close()
		f.first = nil
	}
}

// open opens the next stream to read.
func (f *logFollowState) open(ctx context.Context) (io.ReadCloser, error) {
	switch {
	case f.first != nil:
		rc := f.first
		f.first = nil
		return rc, nil
	case !f.stdout:
		return f.d.AttachStderr(ctx, f.dockerID)
	default:
		return f.d.Logs(ctx, f.dockerID, f.since, true)
	}
}

// attach reads the container's log since the last chunk received until the
// stream ends, breaks or ctx ends, then releases what the masker holds back.
// got reports whether any output arrived; err is the open or read error.
func (f *logFollowState) attach(ctx context.Context) (got bool, err error) {
	rc, err := f.open(ctx)
	if err != nil {
		return false, err
	}
	// Cancelling ctx must end a read blocked on a quiet stream.
	unhook := context.AfterFunc(ctx, func() { _ = rc.Close() })
	err = docker.Demux(rc, func(stream string, b []byte) {
		if f.chunk(stream, b) {
			got = true
		}
	})
	unhook()
	_ = rc.Close()
	f.h.flush(f.id, streamStdout, f.sm)
	f.h.flush(f.id, streamStderr, f.sm)
	// Only GET /logs replays (since); an attach never repeats a line, and a
	// restarted process may print the same line again legitimately.
	f.dedupe = [2]bool{f.stdout, f.stdout}
	return got, err
}

// chunk records one demuxed chunk: the repeat of the stream's last line at
// the start of a re-attach is dropped, and the chunk's last complete line is
// remembered. It reports whether anything was left to write.
func (f *logFollowState) chunk(stream string, b []byte) bool {
	if stream == streamStdout && !f.stdout {
		return false // requested without stdout: a daemon sending it anyway is ignored
	}
	i := streamIdx(stream)
	if f.dedupe[i] {
		f.dedupe[i] = false
		if len(f.last[i]) > 0 && bytes.HasPrefix(b, f.last[i]) {
			b = b[len(f.last[i]):]
		}
	}
	if len(b) == 0 {
		return false
	}
	f.since = f.now()
	if b[len(b)-1] == '\n' {
		start := bytes.LastIndexByte(b[:len(b)-1], '\n') + 1
		if len(b)-start <= maxLastLine {
			f.last[i] = append(f.last[i][:0], b[start:]...)
		}
	}
	f.h.write(f.id, stream, b, f.sm)
	return true
}

// logFollower is the running follow goroutine of one Docker container.
type logFollower struct {
	cancel context.CancelFunc
	done   chan struct{}
}

// followLogs starts reading c's Docker container (owner only); first is a
// stderr attach made before the start (stdio containers; nil otherwise),
// which the follower reads first or closes. An earlier follower of the same
// container is superseded.
func (r *Runtime) followLogs(c *ctr, first io.ReadCloser) {
	r.stopFollow(c, nil)
	prev := c.prevTail
	c.prevTail = nil
	be := r.backendOf(c)
	if c.dockerID == "" || be == nil {
		if first != nil {
			_ = first.Close()
		}
		r.logs.event(c.id, eventStarted, nil)
		return
	}
	sm := r.logs.newStreamMask(c.id)
	ctx, cancel := context.WithCancel(r.ctx)
	f := &logFollower{cancel: cancel, done: make(chan struct{})}
	c.follower = f
	id := c.id
	src := logSource{d: be, id: id, dockerID: c.dockerID, now: r.o.Now, stdout: !c.runningStdio, first: first}
	r.wg.Add(1)
	go func() {
		defer r.wg.Done()
		defer close(f.done)
		defer cancel()
		defer r.logs.endStreamMask(sm) // every exit path, the wait on prev included
		if prev != nil {
			// The previous container's stop events come first.
			select {
			case <-prev:
			case <-ctx.Done():
				if src.first != nil {
					_ = src.first.Close()
				}
				return
			}
		}
		r.logs.event(id, eventStarted, nil)
		r.logs.follow(ctx, src, sm)
	}()
}

// stopFollow lets c's follower finish what the daemon still has queued (at
// most logTailGrace), cancels it, and then runs after, so lifecycle events
// land behind the last output (owner only; after may be nil). Without a
// follower after runs at once.
func (r *Runtime) stopFollow(c *ctr, after func()) {
	f := c.follower
	c.follower = nil
	if f == nil {
		if after != nil {
			after()
		}
		return
	}
	tail := make(chan struct{})
	c.prevTail = tail
	r.wg.Add(1)
	go func() {
		defer r.wg.Done()
		defer close(tail)
		t := time.NewTimer(logTailGrace)
		defer t.Stop()
		select {
		case <-f.done:
		case <-t.C:
		case <-r.ctx.Done():
		}
		f.cancel()
		<-f.done
		if after != nil {
			after()
		}
	}()
}
