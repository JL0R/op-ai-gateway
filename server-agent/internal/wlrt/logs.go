// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package wlrt

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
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
	carry  [2]maskCarry // stdout, stderr

	ring    []logEntry
	bytes   int
	pending []logEntry
	pendB   int
	dropped int64 // bytes lost from pending since the last drain
}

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
	}
}

func streamIdx(stream string) int {
	if stream == streamStderr {
		return 1
	}
	return 0
}

// configure sets container id's masked secret values: its spec secrets and
// the registry auth credential. A changed set flushes what the old masker
// held back first.
func (h *logHub) configure(id string, secrets map[string]string, registryAuth string) {
	m := newSecretMasker(maskPairsFor(secrets, registryAuth))
	h.mu.Lock()
	defer h.mu.Unlock()
	l := h.logs[id]
	if l == nil {
		l = &clog{}
		h.logs[id] = l
	}
	if l.masker.same(m) {
		return
	}
	h.flushLocked(id, l, streamStdout)
	h.flushLocked(id, l, streamStderr)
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
func (h *logHub) write(id, stream string, b []byte) {
	if len(b) == 0 {
		return
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	l := h.logs[id]
	if l == nil {
		return
	}
	h.recordLocked(id, l, stream, l.masker.mask(&l.carry[streamIdx(stream)], b, false))
}

// flush resolves what the masker still holds back on stream (the stream
// ended: nothing can complete a split value any more).
func (h *logHub) flush(id, stream string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if l := h.logs[id]; l != nil {
		h.flushLocked(id, l, stream)
	}
}

func (h *logHub) flushLocked(id string, l *clog, stream string) {
	st := &l.carry[streamIdx(stream)]
	if st.empty() {
		return
	}
	h.recordLocked(id, l, stream, l.masker.mask(st, nil, true))
}

// event records a lifecycle entry.
func (h *logHub) event(id, event string, exit *int) {
	h.mu.Lock()
	defer h.mu.Unlock()
	l := h.logs[id]
	if l == nil {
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
	l.ring = append(l.ring, e)
	l.bytes += e.size()
	cut := 0
	for l.bytes > logRingBytes && cut < len(l.ring)-1 {
		l.bytes -= l.ring[cut].size()
		cut++
	}
	if cut > 0 {
		l.ring = append([]logEntry(nil), l.ring[cut:]...)
	}
	if !h.watching[id] {
		return
	}
	l.pending = append(l.pending, e)
	l.pendB += e.size()
	cut = 0
	for l.pendB > logPendingBytes && cut < len(l.pending)-1 {
		l.pendB -= l.pending[cut].size()
		l.dropped += int64(len(l.pending[cut].Text))
		cut++
	}
	if cut > 0 {
		l.pending = append([]logEntry(nil), l.pending[cut:]...)
	}
}

// forget drops a container's history (it left the document).
func (h *logHub) forget(id string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	delete(h.logs, id)
	h.dropWatchLocked(id)
}

func (h *logHub) dropWatchLocked(id string) {
	delete(h.watching, id)
	delete(h.epoch, id)
	delete(h.due, id)
	delete(h.replay, id)
	delete(h.ready, id)
	if l := h.logs[id]; l != nil {
		l.pending, l.pendB, l.dropped = nil, 0, 0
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
		l := h.logs[id]
		if l == nil {
			l = &clog{}
			h.logs[id] = l
		}
		if hadViewer, due := h.due[id]; due {
			if cut := h.takeLive(id, l, &budget); hadViewer && cut != nil {
				// The existing viewer is still owed its live output: it goes
				// out first and the replay begins next interval.
				out = append(out, *cut)
				continue
			}
			delete(h.due, id)
			h.replay[id] = append([]logEntry(nil), l.ring...)
			h.ready[id] = true
			l.pending, l.pendB, l.dropped = nil, 0, 0
		}
		if h.ready[id] {
			chunk, rest := splitChunk(h.replay[id], logBatchBytes)
			if len(rest) == 0 {
				delete(h.replay, id)
				delete(h.ready, id)
			} else {
				h.replay[id] = rest
			}
			out = append(out, logBatch{ContainerID: id, Scrollback: true, More: len(rest) > 0, Entries: nonNil(chunk)})
			continue
		}
		if b := h.takeLive(id, l, &budget); b != nil {
			out = append(out, *b)
		}
	}
	return out
}

// takeLive cuts up to the remaining budget (and one batch) from l's queue.
func (h *logHub) takeLive(id string, l *clog, budget *int) *logBatch {
	if len(l.pending) == 0 && l.dropped == 0 {
		return nil
	}
	if *budget <= 0 {
		return nil
	}
	var entries []logEntry
	if l.dropped > 0 {
		entries = append(entries, logEntry{At: l.pending0At(h.now()), Stream: streamEvent, Event: eventDropped, Text: strconv.FormatInt(l.dropped, 10) + " bytes dropped"})
		l.dropped = 0
	}
	chunk, rest := splitChunk(l.pending, min(*budget, logBatchBytes))
	entries = append(entries, chunk...)
	for _, e := range chunk {
		*budget -= e.size()
		l.pendB -= e.size()
	}
	l.pending = rest
	if len(rest) == 0 {
		l.pending, l.pendB = nil, 0
	}
	return &logBatch{ContainerID: id, Entries: entries}
}

func (l *clog) pending0At(def time.Time) time.Time {
	if len(l.pending) > 0 {
		return l.pending[0].At
	}
	return def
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
	// logRetryDelay paces re-attaching to a log stream that broke.
	logRetryDelay = 2 * time.Second
	// logMaxRetries bounds consecutive failed attaches.
	logMaxRetries = 5
	// logTailGrace is how long a follow of a removed container may keep
	// reading the output the daemon still has queued.
	logTailGrace = 2 * time.Second
)

// follow copies the output of Docker container dockerID into container id's
// log until the stream ends cleanly (the container exited), ctx ends, or
// attaching keeps failing. Output is masked per write; what the masker holds
// back is released when a stream ends.
func (h *logHub) follow(ctx context.Context, d dockerAPI, id, dockerID string, now func() time.Time) {
	var since time.Time
	fails := 0
	for ctx.Err() == nil {
		rc, err := d.Logs(ctx, dockerID, since)
		if err == nil {
			err = docker.Demux(rc, func(stream string, b []byte) { h.write(id, stream, b) })
			_ = rc.Close()
			h.flush(id, streamStdout)
			h.flush(id, streamStderr)
			if err == nil {
				return
			}
			fails = 0
		}
		if ctx.Err() != nil || docker.ReasonOf(err) == docker.ReasonNotFound {
			return
		}
		fails++
		if fails > logMaxRetries {
			return
		}
		since = now()
		select {
		case <-ctx.Done():
			return
		case <-time.After(logRetryDelay):
		}
	}
}

// followLogs starts reading c's Docker container (owner only). An earlier
// follower of the same container is superseded.
func (r *Runtime) followLogs(c *ctr) {
	r.stopFollow(c)
	if c.dockerID == "" || r.o.Docker == nil {
		return
	}
	ctx, cancel := context.WithCancel(r.ctx)
	c.logCancel = cancel
	id, dockerID, d, now := c.id, c.dockerID, r.o.Docker, r.o.Now
	r.wg.Add(1)
	go func() {
		defer r.wg.Done()
		defer cancel()
		r.logs.follow(ctx, d, id, dockerID, now)
	}()
}

// stopFollow lets c's follower finish what the daemon still has queued, then
// cancels it (owner only).
func (r *Runtime) stopFollow(c *ctr) {
	if c.logCancel == nil {
		return
	}
	time.AfterFunc(logTailGrace, c.logCancel)
	c.logCancel = nil
}
