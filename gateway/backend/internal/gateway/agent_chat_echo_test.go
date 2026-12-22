// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package gateway

import (
	"encoding/json"
	"op-ai-gateway/internal/acphub"
	"testing"
)

// TestPortalStreamDropsThePromptEcho pins I3: the hub echoes a prompt to every
// other frontend, but a portal stream never forwards it. Every portal tab
// reloads the stored prompt (origin included) when the live turn starts, so the
// echo would show the prompt twice, the copy wrongly badged "via ACP".
func TestPortalStreamDropsThePromptEcho(t *testing.T) {
	f := newSSEFrontend()
	echo := acphub.Event{
		Kind: acphub.EventAgentUpdate, Echo: true, From: acphub.FrontendID(agentRunFrontendPrefix + "run_1"),
		Raw: json.RawMessage(`{"sessionUpdate":"user_message_chunk","content":{"type":"text","text":"hi"}}`),
	}
	update := acphub.Event{Kind: acphub.EventAgentUpdate, Raw: json.RawMessage(`{"sessionUpdate":"agent_message_chunk","content":{"type":"text","text":"ok"}}`)}
	f.Deliver(echo)
	f.Deliver(update)
	select {
	case got := <-f.ch:
		if got.Echo || string(got.Raw) != string(update.Raw) {
			t.Fatalf("first event = %+v, want the agent update", got)
		}
	default:
		t.Fatal("nothing delivered")
	}
	select {
	case got := <-f.ch:
		t.Fatalf("unexpected second event %+v", got)
	default:
	}
}
