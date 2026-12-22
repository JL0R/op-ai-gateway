// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package acphub

import (
	"encoding/json"
	"op-ai-gateway/internal/acp"
	"strconv"
	"strings"
)

// The chat document of an agent session (spec §4). The document stays schema-free JSON
// like every chat: settings plus messages, each message a JSON object. The hub hands the
// sink the agent's updates verbatim; the functions here turn them into messages:
//
//   - agent_message_chunk → assistant content, agent_thought_chunk → reasoning;
//   - tool_call / tool_call_update → agent_tool_calls[{id,title,kind,status,content,locations}],
//     updated in place by id;
//   - plan → plan (replaced, on the turn's first assistant message);
//   - user_message_chunk → a user message with origin "acp";
//   - every other kind is session state, not a message.
//
// Every message of a turn carries the turn id: the id of the user message that started it.
// A checkpoint replaces everything after that message, so a turn is rewritten as a whole.

// CompactedMarker replaces the content of an agent tool call that compaction cut.
const CompactedMarker = "[compacted]"

// CompactKeep is how many of the newest agent tool calls keep their content.
const CompactKeep = 20

// Chat message statuses and origins the agent chat writes.
const (
	StatusPending     = "pending"
	StatusComplete    = "complete"
	StatusCanceled    = "canceled"
	StatusError       = "error"
	StatusInterrupted = "interrupted"
	// StopInterrupted is the stop reason of a turn a gateway restart cut off.
	StopInterrupted = "interrupted"
	OriginACP       = "acp"
)

// FrontendPrefixACP starts the id of every external ACP frontend; a user message such a
// frontend prompts is marked origin "acp" in the chat.
const FrontendPrefixACP = "acp:"

// AgentToolCall is one agent tool block of an assistant message.
type AgentToolCall struct {
	ID        string          `json:"id"`
	Title     string          `json:"title,omitempty"`
	Kind      string          `json:"kind,omitempty"`
	Status    string          `json:"status,omitempty"`
	Content   json.RawMessage `json:"content,omitempty"`
	Locations json.RawMessage `json:"locations,omitempty"`
}

// AgentMessage is one chat message an agent turn produced: an assistant message, or a
// user message another frontend sent (Origin "acp").
type AgentMessage struct {
	Role           string          `json:"role"`
	Origin         string          `json:"origin,omitempty"`
	Content        string          `json:"content"`
	Reasoning      string          `json:"reasoning,omitempty"`
	AgentToolCalls []AgentToolCall `json:"agent_tool_calls,omitempty"`
	Plan           json.RawMessage `json:"plan,omitempty"`
}

// AgentTurn is the messages of one agent turn, in order.
type AgentTurn struct {
	Messages []AgentMessage `json:"messages"`
}

// NewAgentTurn is an empty turn.
func NewAgentTurn() AgentTurn { return AgentTurn{Messages: []AgentMessage{}} }

// BuildTurn maps updates in order.
func BuildTurn(updates []json.RawMessage) AgentTurn {
	t := NewAgentTurn()
	for _, u := range updates {
		MapUpdate(&t, u)
	}
	return t
}

type sessionUpdate struct {
	SessionUpdate string          `json:"sessionUpdate"`
	Content       json.RawMessage `json:"content"`
	ToolCallID    string          `json:"toolCallId"`
	Title         *string         `json:"title"`
	Kind          *string         `json:"kind"`
	Status        *string         `json:"status"`
	Locations     json.RawMessage `json:"locations"`
	Entries       json.RawMessage `json:"entries"`
}

// MapUpdate applies one session update to the turn and reports whether it changed the
// messages (false for the session-state kinds and for updates it cannot read).
func MapUpdate(doc *AgentTurn, raw json.RawMessage) (changed bool) {
	var u sessionUpdate
	if json.Unmarshal(raw, &u) != nil {
		return false
	}
	switch u.SessionUpdate {
	case "agent_message_chunk":
		return doc.appendChunk(u.Content, "assistant", false)
	case "agent_thought_chunk":
		return doc.appendChunk(u.Content, "assistant", true)
	case "user_message_chunk":
		return doc.appendChunk(u.Content, "user", false)
	case "tool_call", "tool_call_update":
		return doc.toolCall(u)
	case "plan":
		return doc.setPlan(u.Entries)
	default:
		return false
	}
}

// appendChunk appends a text chunk to the current message of role: to its reasoning when
// thought is set, to its content otherwise. A chunk without text changes nothing (and opens
// no message).
func (doc *AgentTurn) appendChunk(content json.RawMessage, role string, thought bool) bool {
	text, ok := blockText(content)
	if !ok {
		return false
	}
	m := doc.current(role)
	if thought {
		m.Reasoning += text
	} else {
		m.Content += text
	}
	return true
}

// setPlan stores the plan entries on the turn's first assistant message, or on a new one.
// An empty or null plan changes nothing.
func (doc *AgentTurn) setPlan(entries json.RawMessage) bool {
	if len(entries) == 0 || string(entries) == "null" {
		return false
	}
	for i := range doc.Messages {
		if doc.Messages[i].Role == "assistant" {
			doc.Messages[i].Plan = append(json.RawMessage(nil), entries...)
			return true
		}
	}
	m := doc.current("assistant")
	m.Plan = append(json.RawMessage(nil), entries...)
	return true
}

// current is the turn's last message when it has role (a user message: one from another
// frontend), or a new one.
func (doc *AgentTurn) current(role string) *AgentMessage {
	if n := len(doc.Messages); n > 0 && doc.Messages[n-1].Role == role {
		return &doc.Messages[n-1]
	}
	m := AgentMessage{Role: role}
	if role == "user" {
		m.Origin = OriginACP
	}
	doc.Messages = append(doc.Messages, m)
	return &doc.Messages[len(doc.Messages)-1]
}

// toolCall adds the call or, when its id is known in the turn, updates it in place: the
// fields the update carries replace the stored ones.
func (doc *AgentTurn) toolCall(u sessionUpdate) bool {
	if u.ToolCallID == "" {
		return false
	}
	var call *AgentToolCall
	for i := range doc.Messages {
		for j := range doc.Messages[i].AgentToolCalls {
			if doc.Messages[i].AgentToolCalls[j].ID == u.ToolCallID {
				call = &doc.Messages[i].AgentToolCalls[j]
			}
		}
	}
	if call == nil {
		m := doc.current("assistant")
		m.AgentToolCalls = append(m.AgentToolCalls, AgentToolCall{ID: u.ToolCallID})
		call = &m.AgentToolCalls[len(m.AgentToolCalls)-1]
	}
	if u.Title != nil {
		call.Title = *u.Title
	}
	if u.Kind != nil {
		call.Kind = *u.Kind
	}
	if u.Status != nil {
		call.Status = *u.Status
	}
	if present(u.Content) {
		call.Content = append(json.RawMessage(nil), u.Content...)
	}
	if present(u.Locations) {
		call.Locations = append(json.RawMessage(nil), u.Locations...)
	}
	return true
}

func present(raw json.RawMessage) bool { return len(raw) > 0 && string(raw) != "null" }

// blockText is the text of a content block; a block that is not text is shown as a short
// marker so the reader sees that something was there.
func blockText(raw json.RawMessage) (string, bool) {
	var b acp.ContentBlock
	if json.Unmarshal(raw, &b) != nil || b.Type == "" {
		return "", false
	}
	return contentText(b), true
}

func contentText(b acp.ContentBlock) string {
	if b.Type == "text" {
		return b.Text
	}
	label := b.Name
	if label == "" {
		label = b.URI
	}
	if label == "" {
		return "[" + b.Type + "]"
	}
	return "[" + b.Type + ": " + label + "]"
}

// ---- the chat document ----

// ChatDoc is a chat document: settings and messages, kept as raw JSON so fields this
// package does not know round-trip untouched.
type ChatDoc struct {
	Settings json.RawMessage   `json:"settings,omitempty"`
	Messages []json.RawMessage `json:"messages"`
}

// docMessage is the stored form of an agent chat message.
type docMessage struct {
	ID              string          `json:"id"`
	Role            string          `json:"role"`
	TurnID          string          `json:"turn_id"`
	Agent           bool            `json:"agent"`
	Origin          string          `json:"origin,omitempty"`
	Content         string          `json:"content"`
	Reasoning       string          `json:"reasoning,omitempty"`
	AgentToolCalls  []AgentToolCall `json:"agent_tool_calls,omitempty"`
	Plan            json.RawMessage `json:"plan,omitempty"`
	Status          string          `json:"status,omitempty"`
	StopReason      string          `json:"stop_reason,omitempty"`
	Error           string          `json:"error,omitempty"`
	PendingApproval []string        `json:"pending_approval,omitempty"`
}

func mustMarshal(v any) json.RawMessage {
	raw, err := json.Marshal(v)
	if err != nil {
		// Only plain strings, slices and raw JSON that was valid when read are marshalled.
		panic("acphub: marshal chat message: " + err.Error())
	}
	return raw
}

// RenderPrompt is the user message that starts turn turnID: the prompt's text (other
// content blocks as a marker), origin "acp" when an external ACP frontend sent it.
func RenderPrompt(turnID string, m ChatMessage) json.RawMessage {
	parts := make([]string, 0, len(m.Prompt))
	for _, b := range m.Prompt {
		parts = append(parts, contentText(b))
	}
	msg := docMessage{ID: turnID, Role: RoleUser, TurnID: turnID, Agent: true, Content: strings.Join(parts, "\n\n")}
	if strings.HasPrefix(string(m.From), FrontendPrefixACP) {
		msg.Origin = OriginACP
	}
	return mustMarshal(msg)
}

// RenderTurn is the messages of the assistant side of turn turnID. The last message is an
// assistant message carrying the turn's status, stop reason, error and, while live, the
// permission requests it waits for (pending_approval).
func RenderTurn(turnID string, m ChatMessage, live bool) []json.RawMessage {
	turn := BuildTurn(m.Updates)
	if n := len(turn.Messages); n == 0 || turn.Messages[n-1].Role != "assistant" {
		turn.Messages = append(turn.Messages, AgentMessage{Role: "assistant"})
	}
	out := make([]json.RawMessage, 0, len(turn.Messages))
	for i, am := range turn.Messages {
		msg := docMessage{
			ID: turnID + "_" + strconv.Itoa(i), Role: am.Role, TurnID: turnID, Agent: true, Origin: am.Origin, Content: am.Content,
			Reasoning: am.Reasoning, AgentToolCalls: am.AgentToolCalls, Plan: am.Plan,
		}
		if i == len(turn.Messages)-1 {
			msg.Status, msg.StopReason, msg.Error = turnStatus(m, live), m.StopReason, m.Error
			if live {
				msg.PendingApproval = m.Pending
			}
		}
		out = append(out, mustMarshal(msg))
	}
	return out
}

func turnStatus(m ChatMessage, live bool) string {
	switch {
	case live:
		return StatusPending
	case m.Error != "":
		return StatusError
	case m.StopReason == acp.StopCancelled:
		return StatusCanceled
	case m.StopReason == StopInterrupted:
		return StatusInterrupted
	default:
		return StatusComplete
	}
}

type msgHead struct {
	ID     string `json:"id"`
	Role   string `json:"role"`
	TurnID string `json:"turn_id"`
	Status string `json:"status"`
}

func head(raw json.RawMessage) msgHead {
	var h msgHead
	_ = json.Unmarshal(raw, &h)
	return h
}

// LastTurnID is the id of the newest turn's prompt message, "" when there is none.
func LastTurnID(doc ChatDoc) string {
	for i := len(doc.Messages) - 1; i >= 0; i-- {
		if h := head(doc.Messages[i]); h.Role == RoleUser && h.TurnID != "" && h.ID == h.TurnID {
			return h.ID
		}
	}
	return ""
}

// ReplaceTurn replaces everything after turn turnID's prompt message with msgs; without
// that message msgs are appended.
func ReplaceTurn(doc *ChatDoc, turnID string, msgs []json.RawMessage) {
	for i := len(doc.Messages) - 1; i >= 0 && turnID != ""; i-- {
		if h := head(doc.Messages[i]); h.Role == RoleUser && h.ID == turnID && h.TurnID == turnID {
			doc.Messages = append(doc.Messages[:i+1:i+1], msgs...)
			return
		}
	}
	doc.Messages = append(doc.Messages, msgs...)
}

// MarkInterrupted closes the newest turn when it is still live (a gateway restart cut it
// off): its last assistant message gets status and stop reason "interrupted" and loses its
// pending approvals; a prompt without an answer gets an empty interrupted answer. It
// reports whether it changed the document.
func MarkInterrupted(doc *ChatDoc) bool {
	turnID := LastTurnID(*doc)
	if turnID == "" {
		return false
	}
	last := -1
	for i := len(doc.Messages) - 1; i >= 0; i-- {
		h := head(doc.Messages[i])
		if h.TurnID != turnID {
			continue
		}
		if h.ID == turnID {
			break
		}
		if h.Role == "assistant" {
			last = i
			break
		}
	}
	if last < 0 {
		doc.Messages = append(doc.Messages, mustMarshal(docMessage{
			ID: turnID + "_x", Role: "assistant", TurnID: turnID, Agent: true, Status: StatusInterrupted, StopReason: StopInterrupted,
		}))
		return true
	}
	if head(doc.Messages[last]).Status != StatusPending {
		return false
	}
	var m map[string]json.RawMessage
	if json.Unmarshal(doc.Messages[last], &m) != nil {
		return false
	}
	m["status"] = mustMarshal(StatusInterrupted)
	m["stop_reason"] = mustMarshal(StopInterrupted)
	delete(m, "pending_approval")
	doc.Messages[last] = mustMarshal(m)
	return true
}

// Compact makes the document fit maxBytes: when it does not, the content of every agent
// tool call older than the newest keep calls is cut to CompactedMarker (messages and the
// other tool call fields stay). It reports whether the document fits afterwards; a document
// that already fits is left as it is.
func Compact(doc *ChatDoc, keep, maxBytes int) (fits bool) {
	if docSize(doc) <= maxBytes {
		return true
	}
	marker := mustMarshal(CompactedMarker)
	seen := 0
	for i := len(doc.Messages) - 1; i >= 0; i-- {
		if out, changed := compactMessageCalls(doc.Messages[i], marker, keep, &seen); changed {
			doc.Messages[i] = out
		}
	}
	return docSize(doc) <= maxBytes
}

// compactMessageCalls cuts the content of the message's agent tool calls to marker once more
// than keep calls have been seen (seen counts them newest first across the document). It
// returns the rewritten message and whether anything changed; a message without readable
// tool calls leaves seen as it is.
func compactMessageCalls(raw, marker json.RawMessage, keep int, seen *int) (json.RawMessage, bool) {
	if !strings.Contains(string(raw), `"agent_tool_calls"`) {
		return raw, false
	}
	var m map[string]json.RawMessage
	if json.Unmarshal(raw, &m) != nil {
		return raw, false
	}
	var calls []map[string]json.RawMessage
	if json.Unmarshal(m["agent_tool_calls"], &calls) != nil {
		return raw, false
	}
	changed := false
	for j := len(calls) - 1; j >= 0; j-- {
		*seen++
		if *seen <= keep {
			continue
		}
		if c, ok := calls[j]["content"]; ok && string(c) != string(marker) {
			calls[j]["content"] = marker
			changed = true
		}
	}
	if !changed {
		return raw, false
	}
	m["agent_tool_calls"] = mustMarshal(calls)
	return mustMarshal(m), true
}

func docSize(doc *ChatDoc) int {
	raw, err := json.Marshal(doc)
	if err != nil {
		return int(^uint(0) >> 1)
	}
	return len(raw)
}
