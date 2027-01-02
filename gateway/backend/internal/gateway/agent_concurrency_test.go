// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package gateway

import (
	"bytes"
	"context"
	"log/slog"
	"op-ai-gateway/internal/portal"
	"strings"
	"testing"
	"time"
)

const (
	bootA = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	bootB = "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
)

// newConcurrencyRegistry returns a registry on a settable clock.
func newConcurrencyRegistry(now *time.Time) *AgentPresenceRegistry {
	r := NewAgentPresenceRegistry(180 * time.Second)
	r.now = func() time.Time { return *now }
	return r
}

// Two processes on one token interleave their samples, so the identity keeps
// coming back to one the other had replaced. After agentConcurrencyReturns such
// returns the episode starts, once; the reader names both processes.
func TestAgentConcurrencyDetectsAlternatingBootIDs(t *testing.T) {
	now := time.Unix(10_000, 0).UTC()
	r := newConcurrencyRegistry(&now)
	var started []portal.ConcurrentAgents
	for i := range 10 {
		boot := bootA
		if i%2 == 1 {
			boot = bootB
		}
		ev := r.ObserveAgentIdentity("srv", boot, "0.43.1")
		if ev.Started != nil {
			started = append(started, *ev.Started)
		}
		now = now.Add(500 * time.Millisecond)
	}
	if len(started) != 1 {
		t.Fatalf("episode starts = %d, want exactly 1", len(started))
	}
	got, ok := r.ConcurrentAgents("srv")
	if !ok {
		t.Fatal("ConcurrentAgents ok=false during an episode")
	}
	if got.Since.IsZero() || len(got.Processes) != 2 {
		t.Fatalf("ConcurrentAgents = %+v, want a start time and two processes", got)
	}
	if got.Processes[0].BootID != bootA || got.Processes[1].BootID != bootB {
		t.Errorf("processes = %+v, want sorted A, B", got.Processes)
	}
}

// The stray process of #603 ran an older binary without a boot id: its
// version is its identity then, and the alternation is caught the same way.
func TestAgentConcurrencyFallsBackToVersionWithoutBootID(t *testing.T) {
	now := time.Unix(10_000, 0).UTC()
	r := newConcurrencyRegistry(&now)
	for i := range 10 {
		if i%2 == 0 {
			r.ObserveAgentIdentity("srv", bootA, "0.43.1")
		} else {
			r.ObserveAgentIdentity("srv", "", "0.42.3")
		}
		now = now.Add(time.Second)
	}
	got, ok := r.ConcurrentAgents("srv")
	if !ok || len(got.Processes) != 2 {
		t.Fatalf("ConcurrentAgents = %+v ok=%v, want two processes", got, ok)
	}
	if got.Processes[0].AgentVersion != "0.42.3" || got.Processes[0].BootID != "" {
		t.Errorf("first process = %+v, want the boot-id-less 0.42.3", got.Processes[0])
	}
}

// A restart changes the boot id once and never goes back; even a late sample
// of the old process arriving after the new one's first does not make an
// episode. Neither does an upgrade from a boot-id-less version.
func TestAgentConcurrencyIgnoresRestarts(t *testing.T) {
	now := time.Unix(10_000, 0).UTC()
	r := newConcurrencyRegistry(&now)
	seq := []struct{ boot, version string }{
		{"", "0.42.3"}, {"", "0.42.3"}, // old agent
		{bootA, "0.43.1"}, {bootA, "0.43.1"}, // upgraded
		{bootB, "0.43.1"}, {bootA, "0.43.1"}, {bootB, "0.43.1"}, {bootB, "0.43.1"}, // restart, one late sample
	}
	for _, s := range seq {
		if ev := r.ObserveAgentIdentity("srv", s.boot, s.version); ev.Started != nil {
			t.Fatalf("episode started on %+v", s)
		}
		now = now.Add(time.Second)
	}
	if _, ok := r.ConcurrentAgents("srv"); ok {
		t.Fatal("ConcurrentAgents ok=true after restarts")
	}
}

// An episode lapses once no sample came back to another identity for a whole
// window: the reader clears at once, and the next sample reports the end.
func TestAgentConcurrencyEpisodeEnds(t *testing.T) {
	now := time.Unix(10_000, 0).UTC()
	r := newConcurrencyRegistry(&now)
	for i := range 10 {
		boot := bootA
		if i%2 == 1 {
			boot = bootB
		}
		r.ObserveAgentIdentity("srv", boot, "0.43.1")
		now = now.Add(time.Second)
	}
	if _, ok := r.ConcurrentAgents("srv"); !ok {
		t.Fatal("no episode")
	}
	// Only A reports from now on.
	for range 5 {
		if ev := r.ObserveAgentIdentity("srv", bootA, "0.43.1"); ev.Ended {
			t.Fatal("ended inside the window")
		}
		now = now.Add(time.Second)
	}
	now = now.Add(agentConcurrencyWindow)
	if _, ok := r.ConcurrentAgents("srv"); ok {
		t.Fatal("reader still reports the episode after a quiet window")
	}
	if ev := r.ObserveAgentIdentity("srv", bootA, "0.43.1"); !ev.Ended {
		t.Fatal("the first sample after the window does not report the end")
	}
	if ev := r.ObserveAgentIdentity("srv", bootA, "0.43.1"); ev.Ended || ev.Started != nil {
		t.Fatalf("a second event after the end: %+v", ev)
	}
}

// A boot id that is not 1..64 lowercase hex characters is ignored (the
// version is the identity then), so an agent cannot grow the registry or the
// portal's text with arbitrary strings.
func TestAgentConcurrencyIgnoresMalformedBootID(t *testing.T) {
	now := time.Unix(10_000, 0).UTC()
	r := newConcurrencyRegistry(&now)
	for i := range 10 {
		r.ObserveAgentIdentity("srv", strings.Repeat("Z", i+1), "0.43.1")
		now = now.Add(time.Second)
	}
	if _, ok := r.ConcurrentAgents("srv"); ok {
		t.Fatal("malformed boot ids counted as distinct processes")
	}
}

func TestAgentConcurrencyRetainAndNilSafe(t *testing.T) {
	var nilReg *AgentPresenceRegistry
	if ev := nilReg.ObserveAgentIdentity("srv", bootA, "1"); ev.Started != nil || ev.Ended {
		t.Fatal("nil registry reported an event")
	}
	if _, ok := nilReg.ConcurrentAgents("srv"); ok {
		t.Fatal("nil registry reported an episode")
	}
	now := time.Unix(10_000, 0).UTC()
	r := newConcurrencyRegistry(&now)
	for i := range 10 {
		boot := bootA
		if i%2 == 1 {
			boot = bootB
		}
		r.ObserveAgentIdentity("srv", boot, "0.43.1")
	}
	r.Retain(map[string]struct{}{})
	if _, ok := r.ConcurrentAgents("srv"); ok {
		t.Fatal("Retain kept a removed server's episode")
	}
}

// TestIngestWarnsOnConcurrentAgents drives the telemetry ingest with two
// processes' samples interleaved: the episode is logged once as a warning
// naming both processes, and the registry the portal reads reports it.
func TestIngestWarnsOnConcurrentAgents(t *testing.T) {
	var buf bytes.Buffer
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&buf, &slog.HandlerOptions{Level: slog.LevelWarn})))
	t.Cleanup(func() { slog.SetDefault(prev) })

	srv := NewTestServer()
	for i := range 10 {
		body := `{"agent_version":"0.43.1","agent_boot_id":"` + bootA + `","os":"linux","arch":"amd64"}`
		if i%2 == 1 {
			body = `{"agent_version":"0.42.3","os":"linux","arch":"amd64"}`
		}
		req, raw := ingestReq(t, body)
		if err := srv.ingestTelemetrySample(context.Background(), "mock-host-qwen", req, raw); err != nil {
			t.Fatalf("ingest: %v", err)
		}
	}
	if n := strings.Count(buf.String(), "two or more agent processes"); n != 1 {
		t.Fatalf("warning lines = %d, want 1:\n%s", n, buf.String())
	}
	if !strings.Contains(buf.String(), "0.42.3") || !strings.Contains(buf.String(), bootA) {
		t.Errorf("warning does not name both processes:\n%s", buf.String())
	}
	if _, ok := srv.AgentPresence.ConcurrentAgents("mock-host-qwen"); !ok {
		t.Fatal("registry does not report the episode")
	}
}

// A process that restarted earlier in the window is not named: only the
// identities taking part in the alternation are.
func TestAgentConcurrencyNamesOnlyAlternatingProcesses(t *testing.T) {
	now := time.Unix(10_000, 0).UTC()
	r := newConcurrencyRegistry(&now)
	const bootOld = "cccccccccccccccccccccccccccccccc"
	for range 3 {
		r.ObserveAgentIdentity("srv", bootOld, "0.43.1")
		now = now.Add(time.Second)
	}
	var started *portal.ConcurrentAgents
	for i := range 10 {
		boot := bootA
		if i%2 == 1 {
			boot = bootB
		}
		if ev := r.ObserveAgentIdentity("srv", boot, "0.43.1"); ev.Started != nil {
			started = ev.Started
		}
		now = now.Add(time.Second)
	}
	if started == nil || len(started.Processes) != 2 {
		t.Fatalf("started = %+v, want the two alternating processes", started)
	}
	got, _ := r.ConcurrentAgents("srv")
	if len(got.Processes) != 2 || got.Processes[0].BootID != bootA || got.Processes[1].BootID != bootB {
		t.Fatalf("ConcurrentAgents processes = %+v, want A and B only", got.Processes)
	}
}
