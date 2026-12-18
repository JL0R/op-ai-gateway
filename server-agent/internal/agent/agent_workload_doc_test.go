// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package agent

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"op-ai-server-agent/internal/config"
	"op-ai-server-agent/internal/sample"
	"op-ai-server-agent/internal/wlrt"
	"path/filepath"
	"sync"
	"testing"
	"time"
)

// fakeWorkloadSource is a document source with scripted answers.
type fakeWorkloadSource struct {
	mu         sync.Mutex
	loads      int
	pushes     []string
	doc        wlrt.Document
	held       bool
	loadChange bool
	retry      time.Duration
	retryEvery bool // answer every Load with a pending retry
}

func (f *fakeWorkloadSource) Load(context.Context) (wlrt.Document, bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.loads++
	if f.retryEvery {
		f.retry = 100 * time.Millisecond
	}
	return f.doc, f.loadChange, nil
}

func (f *fakeWorkloadSource) ApplyPushed(raw []byte) (wlrt.Document, bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.pushes = append(f.pushes, string(raw))
	var d wlrt.Document
	if err := json.Unmarshal(raw, &d); err != nil {
		return f.doc, false, err
	}
	changed := d.ETag != f.doc.ETag
	f.doc, f.held = d, true
	return d, changed, nil
}

func (f *fakeWorkloadSource) Held() bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.held
}

func (f *fakeWorkloadSource) RetryAfter() time.Duration {
	f.mu.Lock()
	defer f.mu.Unlock()
	d := f.retry
	f.retry = 0
	return d
}

func (f *fakeWorkloadSource) loadCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.loads
}

type fakeWorkloadRuntime struct {
	mu      sync.Mutex
	applied []string
}

func (r *fakeWorkloadRuntime) Apply(d wlrt.Document) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.applied = append(r.applied, d.ETag)
}
func (r *fakeWorkloadRuntime) Close() {}
func (r *fakeWorkloadRuntime) etags() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]string(nil), r.applied...)
}

type workloadPoster struct {
	capturePoster
	wake chan json.RawMessage
}

func (p *workloadPoster) WorkloadUpdates() <-chan json.RawMessage { return p.wake }

func runWorkloadAgent(t *testing.T, poster poster, deps Deps) (cancel func()) {
	t.Helper()
	deps.Poster = poster
	cfg := config.Config{Interval: time.Hour, SystemReportInterval: time.Hour}
	a := NewFromDeps(cfg, deps)
	ctx, c := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		_ = a.Run(ctx)
	}()
	return func() {
		c()
		<-done
	}
}

func waitWorkload(t *testing.T, what string, ok func() bool) {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if ok() {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for %s", what)
}

func TestAgentWorkloadFrameTriggersSync(t *testing.T) {
	poster := &workloadPoster{wake: make(chan json.RawMessage, 1)}
	src := &fakeWorkloadSource{}
	rt := &fakeWorkloadRuntime{}
	stop := runWorkloadAgent(t, poster, Deps{WorkloadDocs: src, WorkloadRuntime: rt})
	defer stop()

	// Startup sync: nothing held yet, so nothing is applied.
	waitWorkload(t, "startup load", func() bool { return src.loadCount() >= 1 })
	if got := rt.etags(); len(got) != 0 {
		t.Fatalf("applied before any document is held: %v", got)
	}
	poster.wake <- json.RawMessage(`{"etag":"w1","router_port":9100,"containers":[]}`)
	waitWorkload(t, "apply of the pushed document", func() bool { return len(rt.etags()) == 1 })
	if got := rt.etags(); got[0] != "w1" {
		t.Fatalf("applied %v, want [w1]", got)
	}
	// The same document pushed again is not a change.
	poster.wake <- json.RawMessage(`{"etag":"w1","router_port":9100,"containers":[]}`)
	time.Sleep(100 * time.Millisecond)
	if got := rt.etags(); len(got) != 1 {
		t.Fatalf("unchanged push re-applied: %v", got)
	}
}

func TestAgentWorkloadAppliesCachedDocumentOnce(t *testing.T) {
	poster := &workloadPoster{wake: make(chan json.RawMessage, 1)}
	src := &fakeWorkloadSource{doc: wlrt.Document{ETag: "cached"}, held: true}
	rt := &fakeWorkloadRuntime{}
	stop := runWorkloadAgent(t, poster, Deps{WorkloadDocs: src, WorkloadRuntime: rt})
	defer stop()
	waitWorkload(t, "apply of the held document", func() bool { return len(rt.etags()) == 1 })
	poster.wake <- nil // reconnect: resync, 304-like (changed=false)
	waitWorkload(t, "second load", func() bool { return src.loadCount() >= 2 })
	time.Sleep(50 * time.Millisecond)
	if got := rt.etags(); len(got) != 1 {
		t.Fatalf("held document re-applied without a change: %v", got)
	}
}

func TestAgentWorkloadPendingRetriesAfterHeader(t *testing.T) {
	poster := &workloadPoster{wake: make(chan json.RawMessage, 1)}
	src := &fakeWorkloadSource{retry: 20 * time.Millisecond}
	rt := &fakeWorkloadRuntime{}
	stop := runWorkloadAgent(t, poster, Deps{WorkloadDocs: src, WorkloadRuntime: rt})
	defer stop()
	waitWorkload(t, "retry load after Retry-After", func() bool { return src.loadCount() >= 2 })
	if got := rt.etags(); len(got) != 0 {
		t.Fatalf("applied while pending: %v", got)
	}
}

func TestAgentWorkloadSourceWithoutRuntimeStillLoads(t *testing.T) {
	poster := &workloadPoster{wake: make(chan json.RawMessage, 1)}
	src := &fakeWorkloadSource{doc: wlrt.Document{ETag: "e"}, held: true}
	stop := runWorkloadAgent(t, poster, Deps{WorkloadDocs: src})
	defer stop()
	waitWorkload(t, "load without a runtime", func() bool { return src.loadCount() >= 1 })
}

func TestAgentNoWorkloadRuntimeWithoutOptIn(t *testing.T) {
	poster := &workloadPoster{wake: make(chan json.RawMessage, 1)}
	rt := &fakeWorkloadRuntime{}
	// A runtime without a source (the opt-in builds both) must never be driven,
	// and a frame must not be consumed.
	stop := runWorkloadAgent(t, poster, Deps{WorkloadRuntime: rt})
	poster.wake <- json.RawMessage(`{"etag":"w1","containers":[]}`)
	time.Sleep(100 * time.Millisecond)
	stop()
	if got := rt.etags(); len(got) != 0 {
		t.Fatalf("runtime applied without opt-in: %v", got)
	}
	if len(poster.wake) != 1 {
		t.Fatal("agent consumed workload frames without opt-in")
	}
}

func TestAgentWorkloadPendingKeepsOneRetryChain(t *testing.T) {
	poster := &workloadPoster{wake: make(chan json.RawMessage, 1)}
	src := &fakeWorkloadSource{retryEvery: true}
	stop := runWorkloadAgent(t, poster, Deps{WorkloadDocs: src})
	defer stop()
	waitWorkload(t, "startup load", func() bool { return src.loadCount() >= 1 })
	// Extra triggers while the gateway stays pending must not start chains.
	for i := 0; i < 3; i++ {
		poster.wake <- nil
		time.Sleep(10 * time.Millisecond)
	}
	start := src.loadCount()
	time.Sleep(1050 * time.Millisecond)
	// One chain at 100 ms => about 10 loads per second; two chains would be ~20.
	if n := src.loadCount() - start; n > 13 {
		t.Fatalf("%d loads in 1 s with a 100 ms Retry-After: more than one retry chain", n)
	}
}

func TestAgentWorkloadStopsRetryTimerOnExit(t *testing.T) {
	poster := &workloadPoster{wake: make(chan json.RawMessage, 1)}
	src := &fakeWorkloadSource{retryEvery: true}
	stop := runWorkloadAgent(t, poster, Deps{WorkloadDocs: src})
	waitWorkload(t, "startup load", func() bool { return src.loadCount() >= 1 })
	stop()
	n := src.loadCount()
	time.Sleep(300 * time.Millisecond)
	if src.loadCount() != n {
		t.Fatal("a load ran after Run exited")
	}
}

func TestAgentWorkloadWrongKeyCacheAppliesNothing(t *testing.T) {
	good := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"etag":"v1","router_token":"T","containers":[{"id":"c1","secrets":{"K":"V"}}]}`))
	}))
	defer good.Close()
	down := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
	}))
	defer down.Close()
	cache := filepath.Join(t.TempDir(), "wl.json")
	seed := wlrt.NewGatewaySource(good.URL, "t", nil, cache, []byte("0123456789abcdef0123456789abcdef"))
	if _, _, err := seed.Load(context.Background()); err != nil {
		t.Fatal(err)
	}
	src := wlrt.NewGatewaySource(down.URL, "t", nil, cache, []byte("ffffffffffffffffffffffffffffffff"))
	rt := &fakeWorkloadRuntime{}
	poster := &workloadPoster{wake: make(chan json.RawMessage, 1)}
	stop := runWorkloadAgent(t, poster, Deps{WorkloadDocs: src, WorkloadRuntime: rt})
	time.Sleep(200 * time.Millisecond)
	stop()
	if got := rt.etags(); len(got) != 0 {
		t.Fatalf("applied a document from an unopenable cache: %v", got)
	}
}

type statusWorkloadRuntime struct {
	fakeWorkloadRuntime
	mu    sync.Mutex
	st    []sample.WorkloadContainerStatus
	trans chan struct{}
}

func (r *statusWorkloadRuntime) Status() []sample.WorkloadContainerStatus {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]sample.WorkloadContainerStatus(nil), r.st...)
}

func (r *statusWorkloadRuntime) Transitions() <-chan struct{} { return r.trans }

type sharedWorkloadCaps struct{ caps *sample.WorkloadCaps }

func (h sharedWorkloadCaps) Caps(context.Context) *sample.WorkloadCaps { return h.caps }

func TestAgentWorkloadStatusInSampleAndDoorbell(t *testing.T) {
	poster := &workloadPoster{wake: make(chan json.RawMessage, 1)}
	shared := &sample.WorkloadCaps{Docker: &sample.WorkloadKindCaps{Allowed: true, Available: true}}
	rt := &statusWorkloadRuntime{trans: make(chan struct{}, 1)}
	stop := runWorkloadAgent(t, poster, Deps{
		WorkloadDocs: &fakeWorkloadSource{}, WorkloadRuntime: rt, Workload: sharedWorkloadCaps{shared},
	})
	defer stop()
	waitWorkload(t, "first sample", func() bool { return poster.count() >= 1 })
	n := poster.count()

	rt.mu.Lock()
	rt.st = []sample.WorkloadContainerStatus{{ID: "c1", State: "running", DockerID: "d1"}}
	rt.mu.Unlock()
	rt.trans <- struct{}{}
	waitWorkload(t, "doorbell sample", func() bool { return poster.count() > n })
	s := poster.last()
	if s.Workload == nil || len(s.Workload.Containers) != 1 || s.Workload.Containers[0].ID != "c1" {
		t.Fatalf("sample workload = %+v", s.Workload)
	}
	if s.Workload.Docker == nil || !s.Workload.Docker.Available {
		t.Fatalf("kind caps lost in the merge: %+v", s.Workload)
	}
	if shared.Containers != nil {
		t.Fatal("the prober's shared caps were mutated")
	}
}
