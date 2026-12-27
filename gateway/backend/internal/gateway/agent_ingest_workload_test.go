// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package gateway

import (
	"context"
	"op-ai-gateway/internal/portal"
	"sync"
	"testing"
)

// workloadCapsSpy wraps a portal.API and records NoteWorkloadCaps.
type workloadCapsSpy struct {
	portal.API
	mu    sync.Mutex
	calls []*portal.WorkloadCaps
}

func (p *workloadCapsSpy) NoteWorkloadCaps(serverID string, caps *portal.WorkloadCaps) {
	p.mu.Lock()
	p.calls = append(p.calls, caps)
	p.mu.Unlock()
	if p.API != nil {
		p.API.NoteWorkloadCaps(serverID, caps)
	}
}

// TestIngestNotesWorkloadCapsOnEverySample: unlike the persisted capability
// blocks, an absent or invalid workload block clears what the gateway holds.
func TestIngestNotesWorkloadCapsOnEverySample(t *testing.T) {
	srv := NewTestServer()
	spy := &workloadCapsSpy{API: srv.Portal}
	srv.Portal = spy
	ingest := func(body string) {
		t.Helper()
		req, raw := ingestReq(t, body)
		if err := srv.ingestTelemetrySample(context.Background(), "mock-host-qwen", req, raw); err != nil {
			t.Fatalf("ingest: %v", err)
		}
	}
	ingest(`{"host":{"cpu_util_pct":1},"workload":{"docker":{"allowed":true,"available":true,"version":"27.3.1"}}}`)
	ingest(`{"host":{"cpu_util_pct":1}}`)
	ingest(`{"host":{"cpu_util_pct":1},"workload":{"docker":{"allowed":true,"reason":"/var/run/docker.sock"}}}`)
	if len(spy.calls) != 3 {
		t.Fatalf("NoteWorkloadCaps calls = %d, want 3", len(spy.calls))
	}
	if c := spy.calls[0]; c == nil || c.Docker == nil || !c.Docker.Available || c.Docker.Version != "27.3.1" {
		t.Fatalf("first = %+v", c)
	}
	if spy.calls[1] != nil || spy.calls[2] != nil {
		t.Fatalf("absent/invalid block must note nil: %+v %+v", spy.calls[1], spy.calls[2])
	}
}

// TestAgentIngestRepushesOnWorkloadVMDeclaration: vm entries go only to an
// agent that declares workload_vm, so a sample that adds or withdraws it pushes
// the workload document; an unchanged declaration pushes nothing.
func TestAgentIngestRepushesOnWorkloadVMDeclaration(t *testing.T) {
	ctx := context.Background()
	srv := NewTestServer()
	conn := &agentStreamConn{out: make(chan []byte, agentStreamQueueCapacity)}
	srv.AgentStreams.add(workloadServerID, conn)
	ingest := func(features string) {
		t.Helper()
		req, raw := ingestReq(t, `{"host":{"cpu_util_pct":1},"capabilities":{"features":[`+features+`]}}`)
		if err := srv.ingestTelemetrySample(ctx, workloadServerID, req, raw); err != nil {
			t.Fatal(err)
		}
	}
	const docker = `"workload_docker"`
	const withVM = `"workload_docker","workload_vm"`

	ingest(docker) // first known declaration
	if _, ok := waitForFrame(conn); !ok {
		t.Fatal("the first declaring sample pushed no workload_config frame")
	}
	ingest(withVM)
	if _, ok := waitForFrame(conn); !ok {
		t.Fatal("declaring workload_vm pushed no workload_config frame")
	}
	ingest(withVM)
	if raw, ok := confirmNoFrameArrives(conn); ok {
		t.Fatalf("an unchanged declaration pushed: %s", raw)
	}
	ingest(docker)
	if _, ok := waitForFrame(conn); !ok {
		t.Fatal("withdrawing workload_vm pushed no workload_config frame")
	}
}
