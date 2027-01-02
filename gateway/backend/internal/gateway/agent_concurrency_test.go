// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package gateway

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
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

// alternate feeds n interleaved samples of two processes a second apart.
func alternate(r *AgentPresenceRegistry, now *time.Time, n int, a, b [2]string) {
	for i := range n {
		p := a
		if i%2 == 1 {
			p = b
		}
		r.ObserveAgentIdentity("srv", p[0], p[1])
		*now = now.Add(time.Second)
	}
}

// The kept process is the highest agent version: a stray is most often an
// old binary left running after an update (#603).
func TestAgentConcurrencyKeepsHighestVersion(t *testing.T) {
	now := time.Unix(10_000, 0).UTC()
	r := newConcurrencyRegistry(&now)
	// The old one reported first and longest; the version still wins.
	alternate(r, &now, 10, [2]string{"", "0.42.3"}, [2]string{bootA, "0.43.1"})
	got, ok := r.ConcurrentAgents("srv")
	if !ok || len(got.Processes) != 2 || got.Processes[0].Kept || !got.Processes[1].Kept {
		t.Fatalf("processes = %+v, want 0.43.1 kept", got.Processes)
	}
	if ev := r.ObserveAgentIdentity("srv", "", "0.42.3"); !ev.NotKept {
		t.Error("a 0.42.3 sample is not flagged NotKept")
	}
	if ev := r.ObserveAgentIdentity("srv", bootA, "0.43.1"); ev.NotKept {
		t.Error("the kept process is flagged NotKept")
	}
	if r.RefusesBootID("srv", bootA) {
		t.Error("the kept boot id is refused")
	}
}

// Of equal versions the process reporting longest is kept: the service, not
// one started later by hand.
func TestAgentConcurrencyKeepsLongestReportingOfEqualVersions(t *testing.T) {
	now := time.Unix(10_000, 0).UTC()
	r := newConcurrencyRegistry(&now)
	for range 5 {
		r.ObserveAgentIdentity("srv", bootB, "0.43.1")
		now = now.Add(time.Second)
	}
	alternate(r, &now, 10, [2]string{bootA, "0.43.1"}, [2]string{bootB, "0.43.1"})
	if !r.RefusesBootID("srv", bootA) {
		t.Error("the later process A is not refused")
	}
	if r.RefusesBootID("srv", bootB) {
		t.Error("the longest reporting process B is refused")
	}
	if r.RefusesBootID("srv", "dddddddddddddddddddddddddddddddd") {
		t.Error("a boot id outside the episode is refused")
	}
	if r.RefusesBootID("other", bootA) {
		t.Error("a boot id is refused on a server without an episode")
	}
}

func TestCompareAgentVersions(t *testing.T) {
	cases := []struct {
		a, b string
		want int
	}{
		{"0.43.1", "0.43.0", 1},
		{"0.43.0", "0.43.1", -1},
		{"0.10.0", "0.9.9", 1},
		{"1.0.0", "1.0.0", 0},
		{"1.0.0-rc1", "1.0.0", -1},
		{"v1.2.3", "1.2.3", 0},
		{"1.2.3+build", "1.2.3", 0},
		{"garbage", "0.0.1", -1},
		{"", "", 0},
	}
	for _, c := range cases {
		if got := compareAgentVersions(c.a, c.b); got != c.want {
			t.Errorf("compareAgentVersions(%q, %q) = %d, want %d", c.a, c.b, got, c.want)
		}
	}
}

// modePortal overrides the portal's agent_concurrency_mode.
type modePortal struct {
	portal.API
	mode string
}

func (m modePortal) ActiveAgentConcurrencyMode(context.Context) string { return m.mode }

// setAgentConcurrencyMode makes srv read mode as agent_concurrency_mode and
// drops the memoized value.
func setAgentConcurrencyMode(t *testing.T, srv *Server, mode string) {
	t.Helper()
	if mp, ok := srv.Portal.(modePortal); ok {
		srv.Portal = mp.API
	}
	srv.Portal = modePortal{API: srv.Portal, mode: mode}
	srv.agentConcurrencyMode = settingCache[string]{}
}

// In refuse mode the ingest refuses every sample of the process that is not
// kept, before any write, and keeps taking the kept one's; in show mode it
// takes both.
func TestIngestRefusesTheProcessNotKept(t *testing.T) {
	old := `{"agent_version":"0.42.3","os":"linux","arch":"amd64","capabilities":{"features":[]}}`
	cur := `{"agent_version":"0.43.1","agent_boot_id":"` + bootA + `","os":"linux","arch":"amd64","capabilities":{"features":["workload_images"]}}`
	for _, mode := range []string{portal.AgentConcurrencyShow, portal.AgentConcurrencyRefuse} {
		t.Run(mode, func(t *testing.T) {
			srv := NewTestServer()
			setAgentConcurrencyMode(t, srv, mode)
			var refused int
			for i := range 12 {
				body := cur
				if i%2 == 1 {
					body = old
				}
				req, raw := ingestReq(t, body)
				err := srv.ingestTelemetrySample(context.Background(), "mock-host-qwen", req, raw)
				switch {
				case errors.Is(err, errAgentConcurrentProcess):
					refused++
					if body != old {
						t.Fatalf("sample %d of the kept process refused", i)
					}
				case err != nil:
					t.Fatalf("ingest %d: %v", i, err)
				}
			}
			if mode == portal.AgentConcurrencyShow && refused != 0 {
				t.Fatalf("show mode refused %d samples", refused)
			}
			if mode == portal.AgentConcurrencyRefuse {
				if refused == 0 {
					t.Fatal("refuse mode refused nothing")
				}
				// Once refusing, the old process never replaces the features.
				if !srv.AgentFeatures.Has("mock-host-qwen", "workload_images") {
					t.Fatal("the refused sample replaced the kept process's feature set")
				}
			}
		})
	}
}

// In refuse mode every agent request naming a refused boot id is answered
// 409 agent.concurrent_process with the refusal header, on any endpoint; the
// kept process and requests without a boot id pass.
func TestAgentAuthRefusesNotKeptBootID(t *testing.T) {
	srv := NewTestServer()
	seedTestAgentToken(t, srv, "agt-conc", "mock-host-qwen", "conc-secret")
	setAgentConcurrencyMode(t, srv, portal.AgentConcurrencyRefuse)
	now := time.Now().UTC()
	srv.AgentPresence.now = func() time.Time { return now }
	for range 5 {
		srv.AgentPresence.ObserveAgentIdentity("mock-host-qwen", bootB, "0.43.1")
		now = now.Add(time.Second)
	}
	for i := range 10 {
		boot := bootA
		if i%2 == 1 {
			boot = bootB
		}
		srv.AgentPresence.ObserveAgentIdentity("mock-host-qwen", boot, "0.43.1")
		now = now.Add(time.Second)
	}
	try := func(boot string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodGet, "/api/agent/v1/ca", nil)
		req.Header.Set("Authorization", "Bearer conc-secret")
		if boot != "" {
			req.Header.Set(agentBootIDHeader, boot)
		}
		rec := httptest.NewRecorder()
		if _, ok := srv.authenticateAgent(rec, req); ok {
			rec.Code = http.StatusOK
		}
		return rec
	}
	rec := try(bootA)
	if rec.Code != http.StatusConflict || rec.Header().Get(agentRefusedHeader) != agentRefusedConcurrentProcess {
		t.Fatalf("refused boot id: status %d header %q body %s", rec.Code, rec.Header().Get(agentRefusedHeader), rec.Body.String())
	}
	requireErrorCode(t, rec.Body.String(), "agent.concurrent_process")
	if rec := try(bootB); rec.Code != http.StatusOK {
		t.Fatalf("kept boot id: status %d", rec.Code)
	}
	if rec := try(""); rec.Code != http.StatusOK {
		t.Fatalf("no boot id: status %d", rec.Code)
	}
	setAgentConcurrencyMode(t, srv, portal.AgentConcurrencyShow)
	if rec := try(bootA); rec.Code != http.StatusOK {
		t.Fatalf("show mode refused a request: status %d", rec.Code)
	}
}

// A kept process that stops no longer holds the episode: the service
// restarted at the same version (a new boot id) is kept as soon as the old
// kept process has gone quiet, not refused for the rest of the window.
func TestAgentConcurrencyRestartedKeptProcessIsKept(t *testing.T) {
	now := time.Unix(10_000, 0).UTC()
	r := newConcurrencyRegistry(&now)
	for range 5 {
		r.ObserveAgentIdentity("srv", bootB, "0.43.1")
		now = now.Add(time.Second)
	}
	alternate(r, &now, 10, [2]string{bootA, "0.43.1"}, [2]string{bootB, "0.43.1"})
	if !r.RefusesBootID("srv", bootA) {
		t.Fatal("setup: A is not refused")
	}
	// A (refused) exits; B restarts as C after ten seconds of silence, more
	// than three of B's own gaps (2 s here).
	now = now.Add(10 * time.Second)
	const bootC = "cccccccccccccccccccccccccccccccc"
	ev := r.ObserveAgentIdentity("srv", bootC, "0.43.1")
	if ev.NotKept {
		t.Fatal("the restarted service is not kept although B went quiet")
	}
	if r.RefusesBootID("srv", bootC) {
		t.Fatal("the restarted service's requests are refused")
	}
	// While B still reports, a newcomer of the same version is refused.
	now = time.Unix(20_000, 0).UTC()
	r2 := newConcurrencyRegistry(&now)
	for range 5 {
		r2.ObserveAgentIdentity("srv", bootB, "0.43.1")
		now = now.Add(time.Second)
	}
	alternate(r2, &now, 10, [2]string{bootA, "0.43.1"}, [2]string{bootB, "0.43.1"})
	if ev := r2.ObserveAgentIdentity("srv", bootC, "0.43.1"); !ev.NotKept {
		t.Fatal("a newcomer is kept while the longest reporting process still reports")
	}
}
