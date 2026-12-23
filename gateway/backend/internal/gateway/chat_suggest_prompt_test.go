// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package gateway

import (
	"encoding/json"
	"fmt"
	"op-ai-gateway/internal/compat"
	"op-ai-gateway/internal/inference"
	"strings"
	"testing"
)

func suggestTurns(n int) []chatSuggestTurn {
	out := make([]chatSuggestTurn, n)
	for i := range out {
		role := "user"
		if i%2 == 1 {
			role = "assistant"
		}
		out[i] = chatSuggestTurn{Role: role, Text: fmt.Sprintf("turn %d", i)}
	}
	return out
}

func TestFitChatSuggestDraftKeepsLastSixTurns(t *testing.T) {
	d := fitChatSuggestDraft(chatSuggestInput{Prefix: strPtr("x"), History: suggestTurns(8)}, 0, 48)
	if len(d.History) != 6 || d.History[0].Text != "turn 2" || d.History[5].Text != "turn 7" {
		t.Fatalf("history = %+v", d.History)
	}
}

func TestFitChatSuggestDraftCutsEachTurnTo1000Chars(t *testing.T) {
	long := strings.Repeat("ä", 1500)
	d := fitChatSuggestDraft(chatSuggestInput{Prefix: strPtr("x"), History: []chatSuggestTurn{{Role: "user", Text: long}}}, 0, 48)
	if got := len([]rune(d.History[0].Text)); got != chatSuggestTurnMaxChars {
		t.Fatalf("turn runes = %d", got)
	}
}

func TestFitChatSuggestDraftCutsPrefixFromItsStart(t *testing.T) {
	p := strings.Repeat("a", 100) + strings.Repeat("ö", chatSuggestPrefixMaxChars)
	d := fitChatSuggestDraft(chatSuggestInput{Prefix: &p}, 0, 48)
	if len([]rune(d.Prefix)) != chatSuggestPrefixMaxChars || strings.Contains(d.Prefix, "a") {
		t.Fatalf("prefix runes = %d", len([]rune(d.Prefix)))
	}
}

func TestFitChatSuggestDraftCutsSuffixFromItsEnd(t *testing.T) {
	s := strings.Repeat("ü", 5) + strings.Repeat("z", 3000)
	d := fitChatSuggestDraft(chatSuggestInput{Prefix: strPtr("x"), Suffix: s}, 0, 48)
	if len([]rune(d.Suffix)) != chatSuggestSuffixMaxChars || !strings.HasPrefix(d.Suffix, "üüüüü") {
		t.Fatalf("suffix runes = %d", len([]rune(d.Suffix)))
	}
}

func TestFitChatSuggestDraftDropsHistoryBeforePrefix(t *testing.T) {
	prefix := strings.Repeat("p", 3000)
	in := chatSuggestInput{Prefix: &prefix, History: suggestTurns(6)}
	for i := range in.History {
		in.History[i].Text = strings.Repeat("h", 500)
	}
	// Budget (1100-48)*3-600 = 2556 chars: the 3000-char history goes first,
	// and the prefix alone (3000) is cut.
	d := fitChatSuggestDraft(in, 1100, 48)
	if len(d.History) != 0 || len([]rune(d.Prefix)) != 2556 {
		t.Fatalf("history=%d prefix=%d", len(d.History), len([]rune(d.Prefix)))
	}
	// A roomier window keeps the whole prefix once the history is dropped.
	d = fitChatSuggestDraft(in, 1300, 48)
	if len(d.History) != 0 || len([]rune(d.Prefix)) != 3000 {
		t.Fatalf("history=%d prefix=%d", len(d.History), len([]rune(d.Prefix)))
	}
	if !strings.HasSuffix(prefix, d.Prefix) {
		t.Fatal("prefix is not the tail of the draft")
	}
}

func TestFitChatSuggestDraftUnknownContextSize(t *testing.T) {
	p := strings.Repeat("a", 7000)
	d := fitChatSuggestDraft(chatSuggestInput{Prefix: &p, History: suggestTurns(3)}, 0, 48)
	if len(d.History) != 3 || len([]rune(d.Prefix)) != chatSuggestPrefixMaxChars {
		t.Fatalf("history=%d prefix=%d", len(d.History), len([]rune(d.Prefix)))
	}
}

func TestChatSuggestFIMBody(t *testing.T) {
	d := chatSuggestDraft{Prefix: "Ich möchte", Suffix: " gehen", History: []chatSuggestTurn{{"user", "hi"}, {"assistant", "hallo"}}}
	var got map[string]any
	if err := json.Unmarshal(chatSuggestFIMBody("m1", d), &got); err != nil {
		t.Fatal(err)
	}
	if got["model"] != "m1" || got["prompt"] != "User: hi\n\nAssistant: hallo\n\nUser: Ich möchte" || got["suffix"] != " gehen" {
		t.Fatalf("body = %v", got)
	}
	stop, _ := got["stop"].([]any)
	if got["max_tokens"] != float64(48) || got["temperature"] != 0.2 || got["stream"] != false || len(stop) != 1 || stop[0] != "\n" {
		t.Fatalf("body = %v", got)
	}
}

func TestChatSuggestChatBodyFramesDraftAsContinuation(t *testing.T) {
	d := chatSuggestDraft{Prefix: "Ich möchte", Suffix: " gehen", History: []chatSuggestTurn{{"user", "hi"}, {"assistant", "hallo"}}}
	var got map[string]any
	if err := json.Unmarshal(chatSuggestChatBody("m1", d, ""), &got); err != nil {
		t.Fatal(err)
	}
	msgs, _ := got["messages"].([]any)
	if len(msgs) != 2 {
		t.Fatalf("messages = %v", msgs)
	}
	sys, user := msgs[0].(map[string]any), msgs[1].(map[string]any)
	if sys["role"] != "system" || sys["content"] != chatSuggestSystemPrompt || user["role"] != "user" {
		t.Fatalf("messages = %v", msgs)
	}
	c, _ := user["content"].(string)
	hist := strings.Index(c, "User: hi")
	draft := strings.Index(c, "Ich möchte<|CURSOR|> gehen")
	instr := strings.LastIndex(c, "Return only")
	if hist < 0 || draft < hist || instr < draft {
		t.Fatalf("content = %q", c)
	}
	if got["max_tokens"] != float64(64) || got["temperature"] != 0.2 || got["stream"] != false {
		t.Fatalf("body = %v", got)
	}
	if _, ok := got["reasoning_effort"]; ok {
		t.Fatal("reasoning_effort set without effort")
	}
	got = nil
	if err := json.Unmarshal(chatSuggestChatBody("m1", d, "low"), &got); err != nil {
		t.Fatal(err)
	}
	if got["reasoning_effort"] != "low" {
		t.Fatalf("body = %v", got)
	}
}

func TestLowestSuggestEffort(t *testing.T) {
	for _, c := range []struct {
		in   []string
		want string
	}{
		{[]string{"high", "low", "medium"}, "low"},
		{[]string{"none", "low"}, "none"},
		{nil, ""},
		{[]string{"weird"}, ""},
	} {
		if got := lowestSuggestEffort(c.in); got != c.want {
			t.Errorf("lowestSuggestEffort(%v) = %q, want %q", c.in, got, c.want)
		}
	}
}

func TestChatSuggestBodiesParse(t *testing.T) {
	d := chatSuggestDraft{Prefix: "Ich möchte", Suffix: " gehen", History: []chatSuggestTurn{{"user", "hi"}, {"assistant", "hallo"}}}

	fim, ierr := compat.ParseCompletionsRequest(chatSuggestFIMBody("m1", d))
	if ierr != nil {
		t.Fatalf("fim: %v", ierr)
	}
	if fim.Model != "m1" || fim.Prompt != "User: hi\n\nAssistant: hallo\n\nUser: Ich möchte" || fim.Suffix != " gehen" ||
		fim.MaxTokens == nil || *fim.MaxTokens != chatSuggestFIMMaxTokens {
		t.Fatalf("fim = %+v", fim)
	}

	for _, effort := range []string{"", "low"} {
		req, err := compat.ParseOpenAIChatCompletions(chatSuggestChatBody("m1", d, effort))
		if err != nil {
			t.Fatalf("chat effort %q: %v", effort, err)
		}
		if req.Model != "m1" || len(req.Messages) != 2 || req.Messages[0].Role != inference.RoleSystem ||
			req.Messages[1].Role != inference.RoleUser ||
			req.MaxTokens != chatSuggestChatMaxTokens ||
			req.Messages[0].Content[0].Text != chatSuggestSystemPrompt || req.ReasoningEffort != effort {
			t.Fatalf("chat effort %q: %+v", effort, req)
		}
	}
}

func TestFitChatSuggestDraftSuffixKeepsAQuarterOfTheBudget(t *testing.T) {
	prefix := strings.Repeat("p", 3000)
	suffix := strings.Repeat("s", 2000)
	// Budget (1000-48)*3-600 = 2256: suffix cut to 564, prefix to the rest.
	d := fitChatSuggestDraft(chatSuggestInput{Prefix: &prefix, Suffix: suffix}, 1000, 48)
	if len([]rune(d.Suffix)) != 564 || len([]rune(d.Prefix)) != 1692 {
		t.Fatalf("suffix=%d prefix=%d", len([]rune(d.Suffix)), len([]rune(d.Prefix)))
	}
}

func TestFitChatSuggestDraftTinyWindowClampsToEmpty(t *testing.T) {
	prefix := strings.Repeat("p", 100)
	d := fitChatSuggestDraft(chatSuggestInput{Prefix: &prefix, Suffix: "tail", History: suggestTurns(3)}, 10, 48)
	if d.Prefix != "" || d.Suffix != "" || len(d.History) != 0 {
		t.Fatalf("draft = %+v", d)
	}
}

func TestChatSuggestFramingFitsTheReservedChars(t *testing.T) {
	var turns []chatSuggestTurn
	for i := 0; i < chatSuggestHistoryMax; i++ {
		turns = append(turns, chatSuggestTurn{Role: "assistant"})
	}
	var got map[string]any
	if err := json.Unmarshal(chatSuggestChatBody("m", chatSuggestDraft{History: turns}, ""), &got); err != nil {
		t.Fatal(err)
	}
	msgs, _ := got["messages"].([]any)
	overhead := 0
	for _, m := range msgs {
		overhead += len([]rune(m.(map[string]any)["content"].(string)))
	}
	if overhead*120 > chatSuggestFramingChars*100 {
		t.Fatalf("framing is %d chars; reserve %d leaves under 20%% slack", overhead, chatSuggestFramingChars)
	}
}
