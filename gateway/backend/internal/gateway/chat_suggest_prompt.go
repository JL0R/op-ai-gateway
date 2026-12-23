// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package gateway

import (
	"encoding/json"
	"strings"
	"unicode/utf8"
)

// Limits of the portal chat suggestion prompt. The character caps bound the
// draft and the history regardless of the model; chatSuggestCharsPerToken is
// the pessimistic prose estimate that turns a context window in tokens into a
// character budget.
const (
	chatSuggestHistoryMax     = 6
	chatSuggestTurnMaxChars   = 1000
	chatSuggestPrefixMaxChars = 6000
	chatSuggestSuffixMaxChars = 2000
	chatSuggestCharsPerToken  = 3
	chatSuggestFIMMaxTokens   = 48
	chatSuggestChatMaxTokens  = 64

	// chatSuggestFramingChars is reserved for the system prompt, the labels and
	// the instruction around the draft when the window is known.
	chatSuggestFramingChars = 600
)

// chatSuggestSystemPrompt frames a chat model as a draft continuer.
const chatSuggestSystemPrompt = "You complete the user's draft of their next chat message. " +
	"Return only the text that continues the draft at <|CURSOR|>: no quotes, no explanation, " +
	"no text that already follows the cursor. Never answer or reply to the message."

// chatSuggestEffortOrder lists reasoning levels from the cheapest up, as
// vscode-extension/src/completions/requests.ts does.
var chatSuggestEffortOrder = []string{"off", "none", "minimal", "low", "medium", "high", "xhigh", "max"}

// chatSuggestTurn is one earlier chat message; Role is "user" or "assistant".
type chatSuggestTurn struct {
	Role string `json:"role"`
	Text string `json:"text"`
}

// chatSuggestInput is the body of POST /api/portal/chat-suggest. Prefix is a
// pointer so an absent field can be told from an empty draft.
type chatSuggestInput struct {
	Model   string            `json:"model"`
	Prefix  *string           `json:"prefix"`
	Suffix  string            `json:"suffix"`
	History []chatSuggestTurn `json:"history"`
}

// chatSuggestDraft is the draft and history trimmed to the model's window.
type chatSuggestDraft struct {
	Prefix, Suffix string
	History        []chatSuggestTurn
}

// tailRunes keeps the last n runes of s; headRunes keeps the first n. Both
// count code points so a cut never lands inside a UTF-8 sequence.
func tailRunes(s string, n int) string {
	r := []rune(s)
	if len(r) <= n {
		return s
	}
	return string(r[len(r)-n:])
}

func headRunes(s string, n int) string {
	r := []rune(s)
	if len(r) <= n {
		return s
	}
	return string(r[:n])
}

func runeLen(s string) int { return utf8.RuneCountInString(s) }

// fitChatSuggestDraft trims the input to the fixed caps and, when the model's
// context window is known (contextSize > 0 tokens), to what is left of it
// after maxTokens of answer. The budget in characters is
//
//	(contextSize - maxTokens) * chatSuggestCharsPerToken - chatSuggestFramingChars
//
// (never below 0) and covers history, prefix and suffix together. History goes
// first (oldest turn first); if the rest still exceeds the budget, the suffix
// is cut to a quarter of it and the prefix is cut from its start to what is
// left.
func fitChatSuggestDraft(in chatSuggestInput, contextSize, maxTokens int) chatSuggestDraft {
	d := chatSuggestDraft{Suffix: headRunes(in.Suffix, chatSuggestSuffixMaxChars)}
	if in.Prefix != nil {
		d.Prefix = tailRunes(*in.Prefix, chatSuggestPrefixMaxChars)
	}
	hist := in.History
	if len(hist) > chatSuggestHistoryMax {
		hist = hist[len(hist)-chatSuggestHistoryMax:]
	}
	for _, t := range hist {
		d.History = append(d.History, chatSuggestTurn{Role: t.Role, Text: headRunes(t.Text, chatSuggestTurnMaxChars)})
	}
	if contextSize <= 0 {
		return d
	}
	budget := (contextSize-maxTokens)*chatSuggestCharsPerToken - chatSuggestFramingChars
	if budget < 0 {
		budget = 0
	}
	used := func() int {
		n := runeLen(d.Prefix) + runeLen(d.Suffix)
		for _, t := range d.History {
			n += runeLen(t.Text)
		}
		return n
	}
	for len(d.History) > 0 && used() > budget {
		d.History = d.History[1:]
	}
	if len(d.History) == 0 {
		d.History = nil
	}
	if used() > budget {
		d.Suffix = headRunes(d.Suffix, budget/4)
		d.Prefix = tailRunes(d.Prefix, max(budget-runeLen(d.Suffix), 0))
	}
	return d
}

// chatSuggestRoleLabel is the label a turn carries in the rendered history.
func chatSuggestRoleLabel(role string) string {
	if role == "assistant" {
		return "Assistant"
	}
	return "User"
}

// renderChatSuggestHistory renders the turns as
//
//	User: ...\n\nAssistant: ...\n\n
func renderChatSuggestHistory(h []chatSuggestTurn) string {
	var b strings.Builder
	for _, t := range h {
		b.WriteString(chatSuggestRoleLabel(t.Role) + ": " + t.Text + "\n\n")
	}
	return b.String()
}

// chatSuggestFIMBody is the /v1/completions body: the history plus a "User: "
// label ahead of the draft as the prompt, the text after the cursor as suffix.
func chatSuggestFIMBody(model string, d chatSuggestDraft) []byte {
	b, _ := json.Marshal(map[string]any{
		"model":       model,
		"prompt":      renderChatSuggestHistory(d.History) + "User: " + d.Prefix,
		"suffix":      d.Suffix,
		"max_tokens":  chatSuggestFIMMaxTokens,
		"temperature": 0.2,
		"stop":        []string{"\n"},
		"stream":      false,
	})
	return b
}

// chatSuggestChatBody is the /v1/chat/completions body: the draft is marked
// with <|CURSOR|> inside one user message. effort "" sends no reasoning_effort.
func chatSuggestChatBody(model string, d chatSuggestDraft, effort string) []byte {
	var u strings.Builder
	if len(d.History) > 0 {
		u.WriteString("Conversation so far:\n\n" + renderChatSuggestHistory(d.History))
	}
	u.WriteString("Draft of the next user message:\n" + d.Prefix + "<|CURSOR|>" + d.Suffix +
		"\n\nReturn only the continuation at <|CURSOR|>.")
	body := map[string]any{
		"model": model,
		"messages": []map[string]string{
			{"role": "system", "content": chatSuggestSystemPrompt},
			{"role": "user", "content": u.String()},
		},
		"max_tokens":  chatSuggestChatMaxTokens,
		"temperature": 0.2,
		"stream":      false,
	}
	if effort != "" {
		body["reasoning_effort"] = effort
	}
	b, _ := json.Marshal(body)
	return b
}

// lowestSuggestEffort is the cheapest reasoning level among levels, "" when
// the model offers none of the known ones.
func lowestSuggestEffort(levels []string) string {
	for _, want := range chatSuggestEffortOrder {
		for _, l := range levels {
			if l == want {
				return want
			}
		}
	}
	return ""
}
