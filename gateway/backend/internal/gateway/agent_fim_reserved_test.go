// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package gateway

import (
	"context"
	"op-ai-gateway/internal/routing"
	"testing"
)

// TestFIMIsAReservedAgentCapabilityName pins the list entry: fim is
// manual-only like realtime (ADR-149), while Ollama's own "insert", the name
// routing.SatisfiesFIM derives fim from, stays open so the agent's
// ollama_api_show probe can report it.
func TestFIMIsAReservedAgentCapabilityName(t *testing.T) {
	if !reservedAgentCapabilityNames[routing.CapabilityFIM] {
		t.Fatalf("%q must be a reserved agent capability name", routing.CapabilityFIM)
	}
	if reservedAgentCapabilityNames[routing.CapabilityOllamaInsert] {
		t.Fatalf("%q is a reserved agent capability name, want it open: the ollama_api_show probe reports it", routing.CapabilityOllamaInsert)
	}
}

// TestIngestDropsAnAgentReportedFIMVerdict: an agent-reported fim verdict, in
// either direction and from either open-list probe, never becomes a row (a
// yes would open /v1/completions to a model nobody vetted, a no would shut a
// derived insert off), while the rest of the pass lands -- the vision verdict
// and, from the Ollama probe, the insert verdict fim is derived from.
func TestIngestDropsAnAgentReportedFIMVerdict(t *testing.T) {
	ctx := context.Background()
	for _, tc := range []struct {
		name, spec, source, verdict string
	}{
		{"yes from llama.cpp props", "rspec_fim_props_yes", routing.CapabilitySourceLlamaCppProps, routing.CapabilityYes},
		{"no from llama.cpp props", "rspec_fim_props_no", routing.CapabilitySourceLlamaCppProps, routing.CapabilityNo},
		{"yes from the ollama probe", "rspec_fim_oll_yes", routing.CapabilitySourceOllamaAPIShow, routing.CapabilityYes},
		{"no from the ollama probe beside insert yes", "rspec_fim_oll_no", routing.CapabilitySourceOllamaAPIShow, routing.CapabilityNo},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv := NewTestServer()
			seedRuntimeIngestSpec(t, srv, tc.spec)
			mappingID := "map_" + tc.spec
			verdicts := `{"name":"` + routing.CapabilityFIM + `","verdict":"` + tc.verdict + `"},{"name":"vision","verdict":"yes"}`
			ollama := tc.source == routing.CapabilitySourceOllamaAPIShow
			if ollama {
				verdicts += `,{"name":"` + routing.CapabilityOllamaInsert + `","verdict":"yes"}`
			}
			req, raw := ingestReq(t, capabilitiesBody(tc.spec, `{"verdicts":[`+verdicts+`],"source":"`+tc.source+`"}`))
			if err := srv.ingestTelemetrySample(ctx, "mock-host-qwen", req, raw); err != nil {
				t.Fatalf("ingest: %v", err)
			}
			if row, ok := capabilityRow(t, srv, mappingID, routing.CapabilityFIM); ok {
				t.Fatalf("a fim row exists (%+v), want none -- only an operator states fim", row)
			}
			assertCapabilityRow(t, srv, mappingID, routing.CapabilityVision, routing.CapabilityYes, tc.source)
			if !ollama {
				return
			}
			assertCapabilityRow(t, srv, mappingID, routing.CapabilityOllamaInsert, routing.CapabilityYes, routing.CapabilitySourceOllamaAPIShow)
			rows, err := srv.Routes.MappingCapabilities(ctx, mappingID)
			if err != nil {
				t.Fatalf("MappingCapabilities: %v", err)
			}
			if !routing.SatisfiesFIM(rows) {
				t.Fatalf("SatisfiesFIM = false, want the insert derivation intact despite the dropped fim:%s (rows %+v)", tc.verdict, rows)
			}
		})
	}
}
