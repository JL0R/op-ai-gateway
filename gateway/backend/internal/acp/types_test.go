package acp

import (
	"encoding/json"
	"strings"
	"testing"
)

func TestUpdateKind(t *testing.T) {
	if got := UpdateKind(json.RawMessage(`{"sessionUpdate":"agent_message_chunk","content":{}}`)); got != "agent_message_chunk" {
		t.Fatalf("got %q", got)
	}
	if got := UpdateKind(json.RawMessage(`garbage`)); got != "" {
		t.Fatalf("got %q", got)
	}
}

func TestPermissionOutcomeWire(t *testing.T) {
	b, _ := json.Marshal(RequestPermissionResponse{Outcome: PermissionOutcome{Outcome: OutcomeSelected, OptionID: "a"}})
	if string(b) != `{"outcome":{"outcome":"selected","optionId":"a"}}` {
		t.Fatalf("selected: %s", b)
	}
	b, _ = json.Marshal(RequestPermissionResponse{Outcome: PermissionOutcome{Outcome: OutcomeCancelled}})
	if string(b) != `{"outcome":{"outcome":"cancelled"}}` {
		t.Fatalf("cancelled: %s", b)
	}
}

func TestContentBlockKeepsUnknownKindsRaw(t *testing.T) {
	in := `[{"type":"text","text":"hi"},{"type":"image","data":"QQ==","mimeType":"image/png","x":1}]`
	var blocks []ContentBlock
	if err := json.Unmarshal([]byte(in), &blocks); err != nil {
		t.Fatal(err)
	}
	if blocks[0].Text != "hi" {
		t.Fatalf("text block: %+v", blocks[0])
	}
	out, _ := json.Marshal(blocks)
	if !strings.Contains(string(out), `"x":1`) || !strings.Contains(string(out), `"type":"image"`) {
		t.Fatalf("image block lost fields: %s", out)
	}
}

func TestInitializeResponseEncodesEmptyAuthMethods(t *testing.T) {
	b, _ := json.Marshal(InitializeResponse{ProtocolVersion: ProtocolVersion})
	if !strings.Contains(string(b), `"authMethods":[]`) {
		t.Fatalf("nil AuthMethods must encode as []: %s", b)
	}
	b, _ = json.Marshal(NewSessionRequest{CWD: "/w"})
	if !strings.Contains(string(b), `"mcpServers":[]`) {
		t.Fatalf("nil mcpServers must encode as []: %s", b)
	}
}

func TestClientCapabilitiesAuthMeta(t *testing.T) {
	req := InitializeRequest{ProtocolVersion: 1, ClientCapabilities: ClientCapabilities{
		Auth: &AuthCaps{Meta: json.RawMessage(`{"gateway":true}`)},
	}}
	b, _ := json.Marshal(req)
	want := `"clientCapabilities":{"auth":{"_meta":{"gateway":true}}}`
	if !strings.Contains(string(b), want) {
		t.Fatalf("got %s", b)
	}
}
