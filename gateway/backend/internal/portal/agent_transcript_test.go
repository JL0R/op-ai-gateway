package portal

import (
	"encoding/json"
	"strings"
	"testing"
	"unicode/utf8"
)

func transcriptMsgs(t *testing.T, ms ...map[string]any) []json.RawMessage {
	t.Helper()
	out := make([]json.RawMessage, 0, len(ms))
	for _, m := range ms {
		b, err := json.Marshal(m)
		if err != nil {
			t.Fatal(err)
		}
		out = append(out, b)
	}
	return out
}

func TestAgentTranscriptOrderAndRoles(t *testing.T) {
	msgs := transcriptMsgs(t,
		map[string]any{"role": "user", "content": "first question"},
		map[string]any{"role": "assistant", "content": "first answer", "agent_tool_calls": []any{map[string]any{"name": "TOOLCALL"}}},
		map[string]any{"role": "assistant", "content": "", "reasoning": "REASONING"},
		map[string]any{"role": "assistant", "content": "", "error": "ERRORONLY"},
		map[string]any{"role": "assistant", "content": "DIVIDER", "agent_session_divider": "ags_1"},
		map[string]any{"role": "user", "content": "second question"},
	)
	got := AgentTranscript(msgs, AgentTranscriptCapBytes)
	if !strings.HasPrefix(got, agentTranscriptFraming+"\n\n") || !strings.HasSuffix(got, "\n\n"+agentTranscriptEnd) {
		t.Fatalf("framing or end line missing:\n%s", got)
	}
	a, b, c := strings.Index(got, "User: first question"), strings.Index(got, "Agent: first answer"), strings.Index(got, "User: second question")
	if a < 0 || b < a || c < b {
		t.Fatalf("messages missing or out of order:\n%s", got)
	}
	for _, bad := range []string{"TOOLCALL", "REASONING", "ERRORONLY", "DIVIDER", "omitted"} {
		if strings.Contains(got, bad) {
			t.Fatalf("transcript contains %q:\n%s", bad, got)
		}
	}
}

func TestAgentTranscriptCap(t *testing.T) {
	var ms []map[string]any
	for i := 0; i < 40; i++ {
		role := "user"
		if i%2 == 1 {
			role = "assistant"
		}
		ms = append(ms, map[string]any{"role": role, "content": strings.Repeat("x", 2040) + string(rune('A'+i%26)) + string(rune('a'+i/26))})
	}
	ms[0]["content"] = "OLDEST" + strings.Repeat("x", 2040)
	ms[39]["content"] = "NEWEST" + strings.Repeat("x", 2040)
	got := AgentTranscript(transcriptMsgs(t, ms...), AgentTranscriptCapBytes)
	if len(got) > AgentTranscriptCapBytes {
		t.Fatalf("len %d exceeds cap", len(got))
	}
	if !strings.Contains(got, "\n\n"+agentTranscriptOmitted+"\n\n") {
		t.Fatal("omission line missing")
	}
	if !strings.Contains(got, "NEWEST") || strings.Contains(got, "OLDEST") {
		t.Fatal("must keep the newest and drop the oldest")
	}
}

func TestAgentTranscriptHugeSingleMessage(t *testing.T) {
	msgs := transcriptMsgs(t, map[string]any{"role": "user", "content": strings.Repeat("äöü€", 100*1024/9)})
	got := AgentTranscript(msgs, AgentTranscriptCapBytes)
	if len(got) > AgentTranscriptCapBytes {
		t.Fatalf("len %d exceeds cap", len(got))
	}
	if !utf8.ValidString(got) {
		t.Fatal("invalid UTF-8")
	}
	if !strings.Contains(got, agentTranscriptCut+"\n\n"+agentTranscriptEnd) {
		t.Fatal("cut marker missing before end line")
	}
	if strings.Contains(got, agentTranscriptOmitted) {
		t.Fatal("nothing older was dropped")
	}
}

func TestAgentTranscriptEmpty(t *testing.T) {
	msgs := transcriptMsgs(t,
		map[string]any{"role": "system", "content": "divider", "agent_session_divider": "ags_1"},
		map[string]any{"role": "assistant", "content": "", "reasoning": "r"},
	)
	if got := AgentTranscript(msgs, AgentTranscriptCapBytes); got != "" {
		t.Fatalf("want empty, got %q", got)
	}
}

func transcriptOverhead() int {
	return len(agentTranscriptFraming) + len(agentTranscriptSep) + len(agentTranscriptEnd)
}

func TestAgentTranscriptExactBoundary(t *testing.T) {
	older := strings.Repeat("o", 50)
	newest := strings.Repeat("n", 80)
	msgs := transcriptMsgs(t,
		map[string]any{"role": "user", "content": older},
		map[string]any{"role": "assistant", "content": newest},
	)
	paraOlder, paraNewest := "User: "+older, "Agent: "+newest
	sep := len(agentTranscriptSep)

	// Both messages fit exactly: no omission line.
	both := transcriptOverhead() + len(paraOlder) + sep + len(paraNewest) + sep
	got := AgentTranscript(msgs, both)
	if len(got) != both || strings.Contains(got, agentTranscriptOmitted) || !strings.Contains(got, paraOlder) {
		t.Fatalf("exact fit: len %d want %d, omitted=%v", len(got), both, strings.Contains(got, agentTranscriptOmitted))
	}
	// One byte less: the older message is dropped and the omission line counted.
	got = AgentTranscript(msgs, both-1)
	if len(got) > both-1 || !strings.Contains(got, agentTranscriptOmitted) || strings.Contains(got, paraOlder) {
		t.Fatalf("one byte short: len %d cap %d\n%s", len(got), both-1, got)
	}

	// Newest plus the omission line fit exactly.
	withOmit := transcriptOverhead() + len(agentTranscriptOmitted) + sep + len(paraNewest) + sep
	got = AgentTranscript(msgs, withOmit)
	if len(got) != withOmit || !strings.Contains(got, paraNewest+"\n\n") || !strings.Contains(got, agentTranscriptOmitted) {
		t.Fatalf("omission exact fit: len %d want %d\n%s", len(got), withOmit, got)
	}
	// One byte less: the newest message no longer fits whole and is cut.
	got = AgentTranscript(msgs, withOmit-1)
	if len(got) > withOmit-1 || strings.Contains(got, paraNewest) || !strings.Contains(got, agentTranscriptCut) {
		t.Fatalf("omission one byte short: len %d cap %d\n%s", len(got), withOmit-1, got)
	}
}

func TestAgentTranscriptHugeNewestWithOlder(t *testing.T) {
	msgs := transcriptMsgs(t,
		map[string]any{"role": "user", "content": "earlier question"},
		map[string]any{"role": "assistant", "content": "earlier answer"},
		map[string]any{"role": "user", "content": strings.Repeat("äöü€", 100*1024/9)},
	)
	got := AgentTranscript(msgs, AgentTranscriptCapBytes)
	if len(got) > AgentTranscriptCapBytes {
		t.Fatalf("len %d exceeds cap", len(got))
	}
	if !utf8.ValidString(got) {
		t.Fatal("invalid UTF-8")
	}
	if !strings.Contains(got, agentTranscriptOmitted) || strings.Contains(got, "earlier question") {
		t.Fatal("older messages must be dropped and marked")
	}
	if !strings.Contains(got, agentTranscriptCut+"\n\n"+agentTranscriptEnd) {
		t.Fatal("cut marker missing before end line")
	}
	// The cut message fills the cap exactly up to rune granularity.
	if AgentTranscriptCapBytes-len(got) > 3 {
		t.Fatalf("slack %d too large", AgentTranscriptCapBytes-len(got))
	}
}
