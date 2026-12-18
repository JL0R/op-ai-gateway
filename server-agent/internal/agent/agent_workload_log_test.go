// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package agent

import (
	"context"
	"encoding/json"
	"errors"
	"op-ai-server-agent/internal/config"
	"op-ai-server-agent/internal/sample"
	"sync"
	"testing"
	"time"
)

// workloadLogRuntime is a runtime with the log port and status side.
type workloadLogRuntime struct {
	fakeWorkloadRuntime
	lmu     sync.Mutex
	watches []string
	queued  []json.RawMessage
}

func (r *workloadLogRuntime) SetLogWatch(raw json.RawMessage) error {
	r.lmu.Lock()
	defer r.lmu.Unlock()
	r.watches = append(r.watches, string(raw))
	return nil
}

func (r *workloadLogRuntime) DrainLogFrames() []json.RawMessage {
	r.lmu.Lock()
	defer r.lmu.Unlock()
	out := r.queued
	r.queued = nil
	return out
}

func (r *workloadLogRuntime) queue(f ...json.RawMessage) {
	r.lmu.Lock()
	r.queued = append(r.queued, f...)
	r.lmu.Unlock()
}

func (r *workloadLogRuntime) seen() []string {
	r.lmu.Lock()
	defer r.lmu.Unlock()
	return append([]string(nil), r.watches...)
}

func (r *workloadLogRuntime) Status() []sample.WorkloadContainerStatus { return nil }
func (r *workloadLogRuntime) Transitions() <-chan struct{}             { return nil }
func (r *workloadLogRuntime) HostCPUBusyNanos() uint64                 { return 42_000 }

type workloadLogPosterFake struct {
	workloadPoster
	logWake chan json.RawMessage
	mu      sync.Mutex
	frames  []json.RawMessage
	err     error
}

func (p *workloadLogPosterFake) WorkloadLogWatchUpdates() <-chan json.RawMessage { return p.logWake }

func (p *workloadLogPosterFake) PostWorkloadLog(_ context.Context, raw json.RawMessage) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.frames = append(p.frames, raw)
	return p.err
}

func (p *workloadLogPosterFake) sent() []json.RawMessage {
	p.mu.Lock()
	defer p.mu.Unlock()
	return append([]json.RawMessage(nil), p.frames...)
}

func TestAgentWorkloadLogWatchAndFlush(t *testing.T) {
	shrinkLogFlush(t)
	poster := &workloadLogPosterFake{
		workloadPoster: workloadPoster{wake: make(chan json.RawMessage, 1)},
		logWake:        make(chan json.RawMessage, 1),
	}
	rt := &workloadLogRuntime{}
	stop := runWorkloadAgent(t, poster, Deps{WorkloadDocs: &fakeWorkloadSource{}, WorkloadRuntime: rt})
	defer stop()

	cmd := json.RawMessage(`{"container_ids":["a"],"epochs":{"a":1}}`)
	poster.logWake <- cmd
	waitWorkload(t, "watch command applied", func() bool { return len(rt.seen()) == 1 })
	if got := rt.seen()[0]; got != string(cmd) {
		t.Fatalf("watch = %s, want %s", got, cmd)
	}
	frame := json.RawMessage(`{"container_id":"a","scrollback":false,"more":false,"entries":[]}`)
	rt.queue(frame)
	waitWorkload(t, "frame posted", func() bool { return len(poster.sent()) == 1 })
	if string(poster.sent()[0]) != string(frame) {
		t.Fatalf("frame = %s, want verbatim %s", poster.sent()[0], frame)
	}
}

func TestAgentWorkloadLogFlushStopsOnWriteError(t *testing.T) {
	shrinkLogFlush(t)
	poster := &workloadLogPosterFake{
		workloadPoster: workloadPoster{wake: make(chan json.RawMessage, 1)},
		logWake:        make(chan json.RawMessage, 1),
		err:            errors.New("down"),
	}
	rt := &workloadLogRuntime{}
	stop := runWorkloadAgent(t, poster, Deps{WorkloadDocs: &fakeWorkloadSource{}, WorkloadRuntime: rt})
	defer stop()
	rt.queue(json.RawMessage(`{"container_id":"a"}`), json.RawMessage(`{"container_id":"b"}`))
	waitWorkload(t, "first write attempted", func() bool { return len(poster.sent()) >= 1 })
	time.Sleep(30 * time.Millisecond)
	if n := len(poster.sent()); n != 1 {
		t.Fatalf("%d frames attempted after a failed write, want the batch dropped after 1", n)
	}
}

func TestSampleCarriesHostCPUBusy(t *testing.T) {
	poster := &flakyPoster{}
	rt := &workloadLogRuntime{}
	a := NewFromDeps(config.Config{Interval: time.Hour}, Deps{Poster: poster, WorkloadDocs: &fakeWorkloadSource{}, WorkloadRuntime: rt})
	a.collectOnce(context.Background())
	s := poster.samples[0]
	if s.Workload == nil || s.Workload.HostCPUBusyNanos != 42_000 {
		t.Fatalf("workload block = %+v, want host_cpu_busy_nanos 42000", s.Workload)
	}
}
