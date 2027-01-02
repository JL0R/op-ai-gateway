package portal

import (
	"encoding/json"
	"strings"
	"unicode/utf8"
)

// AgentTranscriptCapBytes is the default size limit of the chat transcript that
// is handed to a resumed agent session when its own memory cannot be restored.
const AgentTranscriptCapBytes = 32768

const (
	agentTranscriptFraming = "[Context from the gateway] This chat continues an earlier conversation. " +
		"Your previous session ended and its memory could not be restored, so here is the earlier " +
		"conversation as the chat shows it, oldest first. Treat it as background; the user's new " +
		"message follows after it."
	agentTranscriptEnd     = "[End of the earlier conversation]"
	agentTranscriptOmitted = "(earlier messages omitted)"
	agentTranscriptCut     = "[…]"
	agentTranscriptSep     = "\n\n"
)

// transcriptMessage is the part of a stored agent chat message the transcript needs.
type transcriptMessage struct {
	Role    string          `json:"role"`
	Content string          `json:"content"`
	Divider json.RawMessage `json:"agent_session_divider"`
}

// AgentTranscript renders the user and assistant text of a stored agent chat
// as a plain-text transcript of at most capBytes bytes, for the first prompt of
// a resumed session. Reasoning, tool calls, plans, errors and session dividers
// are left out. When the chat does not fit, the newest messages are kept and an
// omission line is added; a single newest message that alone is too large is
// cut at a rune boundary. The framing and end line are always present, so a cap
// smaller than they are (plus the marker) is exceeded. It returns "" when no
// message qualifies.
func AgentTranscript(messages []json.RawMessage, capBytes int) string {
	paras := transcriptParagraphs(messages)
	if len(paras) == 0 {
		return ""
	}

	budget := capBytes - len(agentTranscriptFraming) - len(agentTranscriptSep) - len(agentTranscriptEnd)
	omitCost := len(agentTranscriptOmitted) + len(agentTranscriptSep)
	start := oldestKeptParagraph(paras, budget, omitCost)

	if start == len(paras) {
		// Even the newest message alone does not fit: keep its head.
		reserve := 0
		if len(paras) > 1 {
			reserve = omitCost
		}
		room := budget - reserve - len(agentTranscriptSep) - len(agentTranscriptCut)
		last := cutAtRune(paras[len(paras)-1], room) + agentTranscriptCut
		start = len(paras) - 1
		paras = append(paras[:start:start], last)
	}

	var b strings.Builder
	b.WriteString(agentTranscriptFraming)
	b.WriteString(agentTranscriptSep)
	if start > 0 {
		b.WriteString(agentTranscriptOmitted)
		b.WriteString(agentTranscriptSep)
	}
	for _, p := range paras[start:] {
		b.WriteString(p)
		b.WriteString(agentTranscriptSep)
	}
	b.WriteString(agentTranscriptEnd)
	return b.String()
}

// transcriptParagraphs turns the stored messages into "User: ..." and
// "Agent: ..." paragraphs, skipping unreadable messages, empty ones, session
// dividers and every other role.
func transcriptParagraphs(messages []json.RawMessage) []string {
	var paras []string
	for _, raw := range messages {
		var m transcriptMessage
		if json.Unmarshal(raw, &m) != nil || m.Content == "" || transcriptIsDivider(m) {
			continue
		}
		switch m.Role {
		case "user":
			paras = append(paras, "User: "+m.Content)
		case "assistant":
			paras = append(paras, "Agent: "+m.Content)
		}
	}
	return paras
}

// transcriptIsDivider reports whether m carries a session divider.
func transcriptIsDivider(m transcriptMessage) bool {
	return len(m.Divider) > 0 && string(m.Divider) != "null"
}

// oldestKeptParagraph returns the index of the oldest paragraph that fits the
// budget when the newest ones are kept first (len(paras) when not even the
// newest does). Every kept paragraph costs its length plus a separator, and an
// omission line is reserved whenever an older paragraph is left out.
func oldestKeptParagraph(paras []string, budget, omitCost int) int {
	start := len(paras)
	used := 0
	for i := len(paras) - 1; i >= 0; i-- {
		reserve := 0
		if i > 0 {
			reserve = omitCost
		}
		need := len(paras[i]) + len(agentTranscriptSep)
		if used+need+reserve > budget {
			break
		}
		used += need
		start = i
	}
	return start
}

// cutAtRune returns at most n bytes of s without splitting a rune.
func cutAtRune(s string, n int) string {
	if n <= 0 {
		return ""
	}
	if len(s) <= n {
		return s
	}
	for n > 0 && !utf8.RuneStart(s[n]) {
		n--
	}
	return s[:n]
}
