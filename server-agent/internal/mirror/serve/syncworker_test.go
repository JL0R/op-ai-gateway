// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package serve

import (
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"op-ai-server-agent/internal/mirror"
	"op-ai-server-agent/internal/transfer"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

// fastSync is short worker tuning: the first pass 50 ms after a pair
// appears, no jitter (a 1 ns range draws 0), partial passes 20 ms apart, an
// hour between full passes. Terminal results linger a minute, so a test
// polling for one never misses it (only the linger test shortens it).
func fastSync(o *Options) {
	o.sync.initialDelay = 50 * time.Millisecond
	o.sync.initialJitter = time.Nanosecond
	o.sync.interval = time.Hour
	o.sync.intervalJitter = time.Nanosecond
	o.sync.partialDelay = 20 * time.Millisecond
	o.sync.reportLinger = time.Minute
}

// withSync is fastSync followed by mod.
func withSync(mod func(*Options)) func(*Options) {
	return func(o *Options) {
		fastSync(o)
		if mod != nil {
			mod(o)
		}
	}
}

func syncOf(m *transfer.MirrorReport, source, peer string) (transfer.MirrorSyncResult, bool) {
	if m == nil {
		return transfer.MirrorSyncResult{}, false
	}
	for _, r := range m.Sync {
		if r.Source == source && r.PeerServerID == peer {
			return r, true
		}
	}
	return transfer.MirrorSyncResult{}, false
}

// syncState returns the result of (source, peer) once state accepts it.
func waitSyncState(t *testing.T, s *Service, source, peer string, ok func(transfer.MirrorSyncResult) bool) transfer.MirrorSyncResult {
	t.Helper()
	r := waitReport(t, s, func(m *transfer.MirrorReport) bool {
		res, found := syncOf(m, source, peer)
		return found && ok(res)
	})
	res, _ := syncOf(r, source, peer)
	return res
}

func stateIs(state string) func(transfer.MirrorSyncResult) bool {
	return func(r transfer.MirrorSyncResult) bool { return r.State == state }
}

// eventually polls cond until it holds or d passes.
func eventually(t *testing.T, d time.Duration, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(d)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("never: %s", what)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func (p *syncPeer) indexTimes() []time.Time {
	p.mu.Lock()
	defer p.mu.Unlock()
	return append([]time.Time{}, p.indexAt...)
}

func (p *syncPeer) mostInFlight() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.maxInFlight
}

func tmpCount(e *svcEnv) int {
	des, err := os.ReadDir(filepath.Join(e.s.opts.Dir, "tmp"))
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return -1
	}
	return len(des)
}

func entriesN(n int) []syncEntry {
	var out []syncEntry
	for i := range n {
		out = append(out, syncEntry{key: fmt.Sprintf("files/%02d.whl", i), data: "data " + strconv.Itoa(i)})
	}
	return out
}

func TestSyncWorkerFirstPassAfterInitialDelay(t *testing.T) {
	peer := newSyncPeer(t, entriesN(2)...)
	e := newPuller(t, withSync(func(o *Options) { o.sync.reportLinger = 100 * time.Millisecond }))
	applied := time.Now()
	e.s.Apply(docOf(pullerSection(peer.endpoint(t))))
	res := waitSyncState(t, e.s, "pypi", "peer-1", stateIs(stateDone))
	if res.Pulled != 2 || res.Listed != 2 || res.Code != "" {
		t.Fatalf("pass %+v", res)
	}
	at := peer.indexTimes()
	if len(at) != 1 || at[0].Sub(applied) < 50*time.Millisecond {
		t.Fatalf("index requests at %v after the Apply at %v", at, applied)
	}
	// The terminal result leaves the report after the linger.
	eventually(t, 2*time.Second, "the result leaves the report", func() bool { return e.s.Report().Mirror == nil })
	if left := time.Now(); left.Sub(res.FinishedAt) < 100*time.Millisecond {
		t.Fatalf("the result left %v after the end, before the linger", left.Sub(res.FinishedAt))
	}
}

func TestSyncWorkerToggleChurn(t *testing.T) {
	peer := newSyncPeer(t, entriesN(1)...)
	// A longer first delay than fastSync's keeps a scheduler hiccup in the
	// 10 ms toggles from starting a pass of an intermediate document.
	const initial = 250 * time.Millisecond
	e := newPuller(t, withSync(func(o *Options) { o.sync.initialDelay = initial }))
	on := pullerSection(peer.endpoint(t))
	off := pullerSection(peer.endpoint(t))
	off.Sources[0].Sync = false
	var last time.Time
	for i := range 20 {
		if i > 0 {
			time.Sleep(10 * time.Millisecond)
		}
		last = time.Now()
		if i%2 == 1 {
			e.s.Apply(docOf(on))
		} else {
			e.s.Apply(docOf(off))
		}
	}
	waitSyncState(t, e.s, "pypi", "peer-1", stateIs(stateDone))
	at := peer.indexTimes()
	if len(at) == 0 || at[0].Sub(last) < initial {
		t.Fatalf("first index request %v after the last Apply, want at least %v", at, initial)
	}
	time.Sleep(200 * time.Millisecond)
	if afters, _ := peer.requests(); len(afters) != 1 {
		t.Fatalf("index requests %q, want one pass", afters)
	}
}

func TestSyncWorkerCancelsOnRemoval(t *testing.T) {
	x := syncEntry{key: "files/x.whl", data: strings.Repeat("x", 4096)}
	peer := newSyncPeer(t, x)
	started, cancelled := make(chan struct{}), make(chan struct{})
	var once sync.Once
	peer.set(nil, func(w http.ResponseWriter, r *http.Request, se syncEntry) {
		w.Header().Set("Content-Length", strconv.Itoa(len(se.data)))
		w.Header().Set(mirror.HeaderSHA256, hexSum([]byte(se.data)))
		_, _ = w.Write([]byte(se.data[:100]))
		_ = http.NewResponseController(w).Flush()
		once.Do(func() { close(started) })
		<-r.Context().Done()
		close(cancelled)
	})
	e := newPuller(t, fastSync)
	on := pullerSection(peer.endpoint(t))
	e.s.Apply(docOf(on))
	select {
	case <-started:
	case <-time.After(10 * time.Second):
		t.Fatal("the pass never asked for the blob")
	}
	if res, ok := syncOf(e.s.Report().Mirror, "pypi", "peer-1"); !ok || res.State != stateRunning {
		t.Fatalf("running pass not reported: %+v %v", res, ok)
	}
	off := pullerSection(peer.endpoint(t))
	off.Sources[0].Sync = false
	e.s.Apply(docOf(off))
	select {
	case <-cancelled:
	case <-time.After(10 * time.Second):
		t.Fatal("the blob request was not cancelled")
	}
	eventually(t, 5*time.Second, "tmp/ empty", func() bool { return tmpCount(e) == 0 })
	if _, ok := e.s.st.Lookup("pypi", x.key); ok {
		t.Fatal("the cancelled pull was stored")
	}
	if r := e.s.Report(); r.Mirror != nil {
		t.Fatalf("a removed pair is reported: %+v", r.Mirror.Sync)
	}
}

func TestSyncWorkerSequential(t *testing.T) {
	peer := newSyncPeer(t, entriesN(3)...)
	peer.set(nil, func(w http.ResponseWriter, _ *http.Request, se syncEntry) {
		time.Sleep(20 * time.Millisecond)
		serveSyncEntry(w, se)
	})
	e := newPuller(t, fastSync)
	m := pullerSection(peer.endpoint(t))
	other := pypiSpec("other")
	other.Sync = true
	other.SyncPeers = m.Sources[0].SyncPeers
	m.Sources = append(m.Sources, other)
	e.s.Apply(docOf(m))
	waitReport(t, e.s, func(r *transfer.MirrorReport) bool {
		a, okA := syncOf(r, "pypi", "peer-1")
		b, okB := syncOf(r, "other", "peer-1")
		return okA && okB && a.State == stateDone && b.State == stateDone
	})
	if n := peer.mostInFlight(); n != 1 {
		t.Fatalf("the peer saw %d requests at once", n)
	}
	if _, ok := e.s.st.Lookup("other", "files/02.whl"); !ok {
		t.Fatal("the second source was not synced")
	}
}

func TestSyncWorkerOtherPairsContinue(t *testing.T) {
	cases := []struct {
		name string
		// peerA returns the first pair's peer (listed before B).
		peerA func(t *testing.T) transfer.MirrorEndpoint
	}{
		{"closed port", func(t *testing.T) transfer.MirrorEndpoint {
			dead := httptest.NewServer(http.NotFoundHandler())
			ep := endpointOf(t, dead, "peer-a", false)
			dead.Close()
			return ep
		}},
		{"stalled index", func(t *testing.T) transfer.MirrorEndpoint {
			p := newSyncPeer(t, entriesN(1)...)
			p.set(func(_ http.ResponseWriter, r *http.Request) { <-r.Context().Done() }, nil)
			return endpointOf(t, p.srv, "peer-a", false)
		}},
		{"stalled blob", func(t *testing.T) transfer.MirrorEndpoint {
			p := newSyncPeer(t, syncEntry{key: "files/a-only.whl", data: "a"})
			p.set(nil, func(_ http.ResponseWriter, r *http.Request, _ syncEntry) { <-r.Context().Done() })
			return endpointOf(t, p.srv, "peer-a", false)
		}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			bEntries := entriesN(2)
			b := newSyncPeer(t, bEntries...)
			// The 200 ms bounds hold peer A's stall short. Under load they
			// can also end one of B's passes partial after its first entry;
			// a continuation pass then pulls the rest and ends done with
			// Pulled 1. So B is judged by what it stored, not by one pass.
			e := newPuller(t, withSync(func(o *Options) {
				o.sync.pageDeadline = 200 * time.Millisecond
				o.sync.passBound = 200 * time.Millisecond
			}))
			start := time.Now()
			e.s.Apply(docOf(pullerSection(c.peerA(t), endpointOf(t, b.srv, "peer-b", false))))
			var a, res transfer.MirrorSyncResult
			var ok bool
			waitReport(t, e.s, func(m *transfer.MirrorReport) bool {
				a, ok = syncOf(m, "pypi", "peer-a")
				var bOK bool
				res, bOK = syncOf(m, "pypi", "peer-b")
				return bOK && res.State == stateDone
			})
			if d := time.Since(start); d > 5*time.Second {
				t.Fatalf("peer B waited %v", d)
			}
			if res.Failed != 0 || res.Code != "" {
				t.Fatalf("peer B pass %+v", res)
			}
			for _, en := range bEntries {
				if _, ok := e.s.st.Lookup("pypi", en.key); !ok {
					t.Fatalf("peer B's %s not synced; last pass %+v", en.key, res)
				}
			}
			if !ok || a.State == stateDone && a.Failed == 0 {
				t.Fatalf("peer A result %+v (%v)", a, ok)
			}
			if c.name != "stalled blob" && (a.State != stateFailed || a.Code != codePeerUnreachable) {
				t.Fatalf("peer A result %+v", a)
			}
		})
	}
}

func TestSyncWorkerPartialContinues(t *testing.T) {
	entries := entriesN(5)
	peer := newSyncPeer(t, entries...)
	e := newPuller(t, withSync(func(o *Options) { o.sync.maxPulls = 2 }))
	e.s.Apply(docOf(pullerSection(peer.endpoint(t))))
	res := waitSyncState(t, e.s, "pypi", "peer-1", stateIs(stateDone))
	if res.Pulled != 1 || res.Listed != 1 {
		t.Fatalf("last pass %+v", res)
	}
	afters, _ := peer.requests()
	if len(afters) != 3 || afters[0] != "" || afters[1] != entries[1].key || afters[2] != entries[3].key {
		t.Fatalf("index afters %q", afters)
	}
	for _, en := range entries {
		if _, ok := e.s.st.Lookup("pypi", en.key); !ok {
			t.Fatalf("%s not synced", en.key)
		}
	}
}

func TestSyncWorkerEndpointChange(t *testing.T) {
	entries := entriesN(3)
	old := newSyncPeer(t, entries...)
	asked, cancelled := make(chan struct{}), make(chan struct{})
	old.set(nil, func(w http.ResponseWriter, r *http.Request, se syncEntry) {
		if se.key == entries[0].key {
			serveSyncEntry(w, se)
			return
		}
		close(asked)
		<-r.Context().Done()
		close(cancelled)
	})
	moved := newSyncPeer(t, entries...)
	e := newPuller(t, withSync(func(o *Options) { o.sync.maxPulls = 1 }))
	e.s.Apply(docOf(pullerSection(endpointOf(t, old.srv, "peer-1", false))))
	select {
	case <-asked:
	case <-time.After(10 * time.Second):
		t.Fatal("the second pass never asked for its blob")
	}
	e.s.Apply(docOf(pullerSection(endpointOf(t, moved.srv, "peer-1", false))))
	select {
	case <-cancelled:
	case <-time.After(10 * time.Second):
		t.Fatal("the old pass was not cancelled")
	}
	waitSyncState(t, e.s, "pypi", "peer-1", stateIs(stateDone))
	if afters, _ := old.requests(); len(afters) != 2 || afters[1] != entries[0].key {
		t.Fatalf("old peer index afters %q", afters)
	}
	if afters, _ := moved.requests(); len(afters) == 0 || afters[0] != "" {
		t.Fatalf("moved peer index afters %q, want a start from \"\"", afters)
	}
	for _, en := range entries {
		if _, ok := e.s.st.Lookup("pypi", en.key); !ok {
			t.Fatalf("%s not synced", en.key)
		}
	}
}

func TestSyncWorkerPairCap(t *testing.T) {
	logs := &lockedBuffer{}
	e := newPuller(t, nil) // production delays: no pass starts
	e.s.log = slog.New(slog.NewTextHandler(logs, nil))
	ep := func(i int) transfer.MirrorEndpoint {
		return transfer.MirrorEndpoint{ServerID: fmt.Sprintf("peer-%02d", i), Host: "peer.example.com", Port: 9000 + i}
	}
	peers := []transfer.MirrorEndpoint{
		{Host: "peer.example.com", Port: 9000},                   // no server id
		{ServerID: "no-host", Port: 9000},                        // no host
		{ServerID: "port-0", Host: "peer.example.com"},           // no port
		{ServerID: "port-big", Host: "h.example", Port: 1 << 16}, // port out of range
	}
	for i := range 70 {
		peers = append(peers, ep(i))
	}
	peers = append(peers, ep(0)) // a duplicate server id
	m := pullerSection(peers...)
	off := pypiSpec("off") // served, sync off
	off.SyncPeers = []transfer.MirrorEndpoint{ep(80)}
	unknown := transfer.MirrorSourceSpec{Name: "unknown", Type: "nope", Sync: true, SyncPeers: []transfer.MirrorEndpoint{ep(81)}}
	m.Sources = append(m.Sources, off, unknown)
	e.s.Apply(docOf(m))

	e.s.mu.Lock()
	n := len(e.s.syncs)
	first := e.s.syncs[syncPair{source: "pypi", peer: ep(0)}.id()]
	last := e.s.syncs[syncPair{source: "pypi", peer: ep(63)}.id()]
	dropped := e.s.syncs[syncPair{source: "pypi", peer: ep(64)}.id()]
	var due time.Time
	if first != nil {
		due = first.due
	}
	e.s.mu.Unlock()
	if n != maxSyncPairs || first == nil || first.order != 0 || last == nil || last.order != 63 || dropped != nil {
		t.Fatalf("%d pairs scheduled (first %v, last %v, 65th %v)", n, first, last, dropped)
	}
	if c := strings.Count(logs.String(), "sync pairs over the cap"); c != 1 {
		t.Fatalf("%d cap warnings, want 1:\n%s", c, logs.String())
	}
	// An unchanged pair keeps its schedule.
	e.s.Apply(docOf(m))
	e.s.mu.Lock()
	again := e.s.syncs[syncPair{source: "pypi", peer: ep(0)}.id()]
	e.s.mu.Unlock()
	if again != first || !again.due.Equal(due) {
		t.Fatal("an unchanged pair was rescheduled")
	}
}

// putSyncResults schedules n pairs far in the future, each with a terminal
// result that just ended, and returns their results.
func putSyncResults(s *Service, n int) []transfer.MirrorSyncResult {
	s.mu.Lock()
	defer s.mu.Unlock()
	now := s.opts.Now()
	var out []transfer.MirrorSyncResult
	for i := range n {
		p := syncPair{source: "pypi", peer: transfer.MirrorEndpoint{ServerID: fmt.Sprintf("peer-%02d", i), Host: "peer.example.com", Port: 9000}}
		res := transfer.MirrorSyncResult{
			Source: p.source, PeerServerID: p.peer.ServerID, State: stateDone,
			StartedAt: now.Add(-time.Second), FinishedAt: now, Listed: 12345, Pulled: 678, PulledBytes: 1 << 30,
		}
		s.syncs[p.id()] = &syncState{pair: p, order: i, due: now.Add(time.Hour), result: &res, endedAt: now}
		out = append(out, res)
	}
	return out
}

// TestReportSyncWithinBudget: the sync results come out of the prefill
// budget: two prefill results that fit beside the list results alone no
// longer fit with the sync results, so the second is deferred.
func TestReportSyncWithinBudget(t *testing.T) {
	runner := &sizedRunner{sizes: map[string]int{"first": 500 << 10, "second": 132 << 10}}
	e := newSvc(t, func(o *Options) { o.Prefill = runner })
	src := []transfer.MirrorRouteSource{{Name: "pypi", Type: "pypi"}}
	m := section(true)
	m.Prefill = []transfer.MirrorPrefillRun{{RunID: "first", Sources: src}, {RunID: "second", Sources: src}}
	m.CacheLists = []transfer.MirrorCacheList{{ID: "l1", Source: "pypi"}, {ID: "l2", Source: "pypi", Prefix: "files/"}}
	e.s.Apply(docOf(m))
	r := waitReport(t, e.s, func(r *transfer.MirrorReport) bool {
		return len(r.Prefill) == 2 && r.Prefill[0].State == stateDone && r.Prefill[1].State == stateDone &&
			listDone("l1")(r) && listDone("l2")(r)
	})
	need := transfer.EncodedLen(r.Prefill[0]) + transfer.EncodedLen(r.Prefill[1])
	budget := transfer.MaxPrefillReportBytes - transfer.EncodedLen(r.CacheLists)
	if need > budget {
		t.Fatalf("precondition: the prefill results (%d) do not fit the budget %d", need, budget)
	}
	syncs := putSyncResults(e.s, transfer.MaxSyncResults)
	if need <= budget-transfer.EncodedLen(syncs) {
		t.Fatalf("precondition: the prefill results (%d) still fit beside the sync results (%d of %d)", need, transfer.EncodedLen(syncs), budget)
	}
	got := e.s.Report().Mirror
	if len(got.Sync) != transfer.MaxSyncResults || got.Sync[0].PeerServerID != "peer-00" || got.Sync[63].PeerServerID != "peer-63" {
		t.Fatalf("%d sync results", len(got.Sync))
	}
	if got.Prefill[0].State != stateDone || got.Prefill[1].State != stateRunning || len(got.Prefill[1].Artifacts) != 0 {
		t.Fatalf("second prefill result not deferred: %s, %d artifacts", got.Prefill[1].State, len(got.Prefill[1].Artifacts))
	}
	raw, _ := json.Marshal(got)
	if len(raw) > transfer.MaxPrefillReportBytes+(4<<10) {
		t.Fatalf("report %d bytes", len(raw))
	}
}

// TestReportSyncEncoding pins the sync part on the wire: a mirror part with
// only sync results, a running result without finished_at.
func TestReportSyncEncoding(t *testing.T) {
	e := newSvc(t, nil)
	putSyncResults(e.s, 1)
	e.s.mu.Lock()
	for _, st := range e.s.syncs {
		st.result.State, st.result.FinishedAt = stateRunning, time.Time{}
		st.cancel = func() {}
	}
	e.s.mu.Unlock()
	raw, err := json.Marshal(e.s.Report())
	if err != nil {
		t.Fatal(err)
	}
	var v struct {
		Mirror struct {
			Sync []map[string]any `json:"sync"`
		} `json:"mirror"`
	}
	if err := json.Unmarshal(raw, &v); err != nil || len(v.Mirror.Sync) != 1 {
		t.Fatalf("report %s (%v)", raw, err)
	}
	s := v.Mirror.Sync[0]
	if s["source"] != "pypi" || s["peer_server_id"] != "peer-00" || s["state"] != stateRunning || s["listed"] != float64(12345) || s["pulled_bytes"] != float64(1<<30) {
		t.Fatalf("sync result %s", raw)
	}
	if _, ok := s["finished_at"]; ok {
		t.Fatalf("a running result carries finished_at: %s", raw)
	}
	if _, ok := s["code"]; ok {
		t.Fatalf("a result without a code carries one: %s", raw)
	}
}

// TestSyncWorkerSkipsKeyCutThreeTimes: a peer that trickles one key gets
// its pull cut in three passes in a row; the fourth pass counts the key as
// failed and moves on, so the keys after it arrive.
func TestSyncWorkerSkipsKeyCutThreeTimes(t *testing.T) {
	slow := syncEntry{key: "files/0-slow.whl", data: strings.Repeat("s", 4096)}
	good := syncEntry{key: "files/1-good.whl", data: "good"}
	peer := newSyncPeer(t, slow, good)
	peer.set(nil, func(w http.ResponseWriter, r *http.Request, se syncEntry) {
		if se.key == good.key {
			serveSyncEntry(w, se)
			return
		}
		trickle(w, r, http.StatusOK, se.data, map[string]string{
			"Content-Length": strconv.Itoa(len(se.data)), mirror.HeaderSHA256: hexSum([]byte(se.data)),
		})
	})
	e := newPuller(t, withSync(func(o *Options) {
		o.sync.passBound = 100 * time.Millisecond
		o.sync.pageDeadline = 50 * time.Millisecond
	}))
	e.s.Apply(docOf(pullerSection(peer.endpoint(t))))
	res := waitSyncState(t, e.s, "pypi", "peer-1", stateIs(stateDone))
	if res.Failed != 1 || res.Pulled != 1 || res.Listed != 2 {
		t.Fatalf("pass %+v", res)
	}
	if _, ok := e.s.st.Lookup("pypi", good.key); !ok {
		t.Fatal("the key after the trickling one never arrived")
	}
	if _, ok := e.s.st.Lookup("pypi", slow.key); ok {
		t.Fatal("the cut key was stored")
	}
	afters, blobs := peer.requests()
	slowPulls := 0
	for _, k := range blobs {
		if k == slow.key {
			slowPulls++
		}
	}
	if slowPulls != maxPullCuts || len(afters) != maxPullCuts+1 {
		t.Fatalf("%d pulls of the slow key, index afters %q", slowPulls, afters)
	}
	tmpEmpty(t, e)
}

// TestSyncWorkerFailureCapKeepsCursor (F1): a pass ended by the failure cap
// keeps its cursor, so 20 bad keys followed by 3 good ones deliver the good
// ones within two passes.
func TestSyncWorkerFailureCapKeepsCursor(t *testing.T) {
	var entries []syncEntry
	for i := range 23 {
		entries = append(entries, syncEntry{key: fmt.Sprintf("files/%02d.whl", i), data: "data"})
	}
	peer := newSyncPeer(t, entries...)
	peer.set(nil, func(w http.ResponseWriter, _ *http.Request, se syncEntry) {
		if se.key < entries[20].key {
			w.Header().Set(mirror.HeaderSHA256, hexSum([]byte("not it")))
			_, _ = w.Write([]byte(se.data))
			return
		}
		serveSyncEntry(w, se)
	})
	e := newPuller(t, withSync(func(o *Options) { o.sync.interval = 30 * time.Millisecond }))
	e.s.Apply(docOf(pullerSection(peer.endpoint(t))))
	eventually(t, 10*time.Second, "the good keys arrive", func() bool {
		for _, en := range entries[20:] {
			if _, ok := e.s.st.Lookup("pypi", en.key); !ok {
				return false
			}
		}
		return true
	})
	if afters, _ := peer.requests(); len(afters) < 2 || afters[0] != "" || afters[1] != entries[15].key {
		t.Fatalf("index afters %q", afters)
	}
}

// TestSyncWorkerCloseDuringBlockedPass: Close returns promptly while a pass
// waits on a hanging blob, and the blob request is cancelled.
func TestSyncWorkerCloseDuringBlockedPass(t *testing.T) {
	peer := newSyncPeer(t, entriesN(1)...)
	started, cancelled := make(chan struct{}), make(chan struct{})
	peer.set(nil, func(_ http.ResponseWriter, r *http.Request, _ syncEntry) {
		close(started)
		<-r.Context().Done()
		close(cancelled)
	})
	e := newPuller(t, fastSync)
	e.s.Apply(docOf(pullerSection(peer.endpoint(t))))
	select {
	case <-started:
	case <-time.After(10 * time.Second):
		t.Fatal("the pass never asked for the blob")
	}
	closed := make(chan error, 1)
	go func() { closed <- e.s.Close() }()
	select {
	case err := <-closed:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("Close did not return while a pass was blocked")
	}
	select {
	case <-cancelled:
	case <-time.After(2 * time.Second):
		t.Fatal("the blob request was not cancelled")
	}
}

// TestSyncPairsFromServedSpec: with two specs of one name, the pairs come
// from the spec that is served (its sync toggle and peers), never from an
// earlier spec of that name that is not.
func TestSyncPairsFromServedSpec(t *testing.T) {
	e := newPuller(t, nil) // production delays: no pass starts
	p := transfer.MirrorEndpoint{ServerID: "peer-p", Host: "p.example.com", Port: 9000}
	q := transfer.MirrorEndpoint{ServerID: "peer-q", Host: "q.example.com", Port: 9000}
	m := pullerSection()
	m.Sources = []transfer.MirrorSourceSpec{
		{Name: "pypi", Type: "unsupported", Sync: true, SyncPeers: []transfer.MirrorEndpoint{p}},
		m.Sources[0],
	}
	m.Sources[1].SyncPeers = []transfer.MirrorEndpoint{q}
	e.s.Apply(docOf(m))
	e.s.mu.Lock()
	defer e.s.mu.Unlock()
	if len(e.s.syncs) != 1 || e.s.syncs[syncPair{source: "pypi", peer: q}.id()] == nil {
		t.Fatalf("pairs %v, want only pypi from peer-q", e.s.syncs)
	}
}
