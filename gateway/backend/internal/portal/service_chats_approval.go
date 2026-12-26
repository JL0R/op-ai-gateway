// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package portal

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"op-ai-gateway/internal/auth"
	"op-ai-gateway/internal/routing"
	"op-ai-gateway/internal/store"
	"slices"
	"strings"
)

// Tool approval in the portal chat (docs/architecture/cross-cutting/mcp-gateway.md,
// "Tool calling in the portal chat: the loop and approval"). A run whose round
// holds calls needing approval stores them as pending_approval on the round's
// assistant message and ends; the user answers with an approval request, which
// claims the pending ids and starts a continuation run, or with a new message,
// which answers every pending call denied_by_user.

// ErrChatNoPendingApproval is returned when an approval answer names calls the
// chat's last answer is not waiting for (none waits, a call id that does not
// wait, or the ids were already answered). Mapped to 409.
var ErrChatNoPendingApproval = errors.New("chat.no_pending_approval")

const (
	// ToolDeniedByUser is the tool error text of a call the user denied.
	ToolDeniedByUser = "denied_by_user"
	// toolOutcomeToolError is the outcome word of a tool error (mcpgw.OutcomeToolError).
	toolOutcomeToolError = "tool_error"
	// pendingApprovalKey is the assistant message key that lists the waiting calls.
	pendingApprovalKey = "pending_approval"
	// chatStatusAwaitingApproval is the message status of an answer that waits.
	chatStatusAwaitingApproval = "awaiting_approval"
)

// ChatApprovalDecision is the user's answer for one waiting call.
type ChatApprovalDecision struct {
	CallID string `json:"call_id"`
	Allow  bool   `json:"allow"`
}

// ChatApprovalRequest is the body of POST /api/portal/chats/{id}/approvals.
// Every decision must name a call the last answer waits for; a waiting call
// without a decision is denied. AlwaysAllowChat, when set, stores the chat's
// tools_always_allow setting before the continuation runs.
type ChatApprovalRequest struct {
	Decisions       []ChatApprovalDecision `json:"decisions"`
	AlwaysAllowChat *bool                  `json:"always_allow_chat,omitempty"`
}

// ChatApprovalRun is what a continuation run starts from: the history before
// the waiting answer (images resolved), the answer's rounds as stored (the last
// round carries the waiting ids in PendingApproval), the user's decision per
// waiting id, the chat's settings and whether the run's model takes images.
type ChatApprovalRun struct {
	History        []ChatAPIMessage
	Rounds         []ToolRound
	Allowed        map[string]bool
	Settings       ChatRunSettings
	ModelHasVision bool
}

// contentAwaitsApproval reports whether a chat document's last answer has
// pending approvals: the chats.pending_approval flag.
// A document without the key anywhere is not parsed.
func contentAwaitsApproval(content json.RawMessage) bool {
	if !bytes.Contains(content, []byte(`"`+pendingApprovalKey+`"`)) {
		return false
	}
	return len(lastPendingApproval(parseChatDoc(content).Messages)) > 0
}

// lastAssistantIndex is the index of the last assistant message when only tool
// messages follow it (the last round of a trailing answer), -1 otherwise.
func lastAssistantIndex(messages []json.RawMessage) int {
	i := len(messages) - 1
	for i >= 0 && messageRole(messages[i]) == "tool" {
		i--
	}
	if i < 0 || messageRole(messages[i]) != "assistant" {
		return -1
	}
	return i
}

// lastPendingApproval is the pending_approval ids of the chat's last answer:
// the last assistant message, followed by nothing but its tool messages. nil
// when there is none.
func lastPendingApproval(messages []json.RawMessage) []string {
	i := lastAssistantIndex(messages)
	if i < 0 {
		return nil
	}
	var m struct {
		Pending []string `json:"pending_approval"`
	}
	if json.Unmarshal(messages[i], &m) != nil {
		return nil
	}
	return m.Pending
}

// deniedToolMessage is the stored result of a call the user denied.
func deniedToolMessage(callID string) (json.RawMessage, error) {
	return json.Marshal(map[string]any{
		"id":           "msg_tool_" + callID,
		"role":         "tool",
		"tool_call_id": callID,
		"content":      []json.RawMessage{textPartJSON(ToolDeniedByUser)},
		"outcome":      toolOutcomeToolError,
	})
}

// withoutPendingApproval returns an assistant message with its pending_approval
// key dropped and an awaiting_approval status set to status, every other member
// as it was. pending are the ids the key held (nil when it had none).
func withoutPendingApproval(raw json.RawMessage, status string) (out json.RawMessage, pending []string, err error) {
	msg, ok := parseJSONObject(raw)
	if !ok {
		return raw, nil, nil
	}
	kept := make(jsonObject, 0, len(msg))
	for _, f := range msg {
		switch f.key {
		case pendingApprovalKey:
			_ = json.Unmarshal(f.val, &pending)
			continue
		case "status":
			var st string
			if json.Unmarshal(f.val, &st) == nil && st == chatStatusAwaitingApproval {
				f.val = json.RawMessage(mustJSONString(status))
			}
		}
		kept = append(kept, f)
	}
	if len(pending) == 0 {
		return raw, nil, nil
	}
	out, err = kept.marshal()
	return out, pending, err
}

// answerPendingAsDenied answers every waiting call of messages denied_by_user:
// each assistant message with pending_approval loses the key, its status turns
// complete, and one denied tool message per waiting id (not already answered)
// follows the round's existing tool messages. Messages without pending ids
// come back as they were.
func answerPendingAsDenied(messages []json.RawMessage) ([]json.RawMessage, error) {
	if !slices.ContainsFunc(messages, hasPendingApprovalKey) {
		return messages, nil
	}
	answered := answeredToolCalls(messages)
	out := make([]json.RawMessage, 0, len(messages)+1)
	for i := 0; i < len(messages); i++ {
		if messageRole(messages[i]) != "assistant" {
			out = append(out, messages[i])
			continue
		}
		msg, pending, err := withoutPendingApproval(messages[i], "complete")
		if err != nil {
			return nil, err
		}
		out = append(out, msg)
		if len(pending) == 0 {
			continue
		}
		end := toolMessagesEnd(messages, i+1)
		out = append(out, messages[i+1:end]...)
		i = end - 1
		denied, err := deniedToolMessages(pending, answered)
		if err != nil {
			return nil, err
		}
		out = append(out, denied...)
	}
	return out, nil
}

// hasPendingApprovalKey reports whether a stored message mentions the
// pending_approval key at all (a cheap pre-check before any decoding).
func hasPendingApprovalKey(m json.RawMessage) bool {
	return bytes.Contains(m, []byte(`"`+pendingApprovalKey+`"`))
}

// toolMessagesEnd is the index after the run of tool messages that starts at
// from (from itself when messages[from] is not a tool message).
func toolMessagesEnd(messages []json.RawMessage, from int) int {
	end := from
	for end < len(messages) && messageRole(messages[end]) == "tool" {
		end++
	}
	return end
}

// deniedToolMessages is one denied_by_user tool message per pending id that
// has no answer yet, in order.
func deniedToolMessages(pending []string, answered map[string]bool) ([]json.RawMessage, error) {
	var out []json.RawMessage
	for _, id := range pending {
		if answered[id] {
			continue
		}
		denied, err := deniedToolMessage(id)
		if err != nil {
			return nil, err
		}
		out = append(out, denied)
	}
	return out, nil
}

// trailingRounds reads the rounds of a trailing answer block (an assistant
// message with tool calls, its tool messages, the next one, ...) back into
// ToolRounds, contents and results as stored. A trailing assistant message
// without tool calls (a final answer) is not a round and is left out.
func trailingRounds(block []json.RawMessage) []ToolRound {
	var rounds []ToolRound
	for _, raw := range block {
		var m struct {
			Role       string           `json:"role"`
			Content    json.RawMessage  `json:"content"`
			Reasoning  string           `json:"reasoning"`
			ToolCalls  []StoredToolCall `json:"tool_calls"`
			Pending    []string         `json:"pending_approval"`
			ToolCallID string           `json:"tool_call_id"`
			Outcome    string           `json:"outcome"`
		}
		if json.Unmarshal(raw, &m) != nil {
			continue
		}
		switch {
		case m.Role == "assistant" && len(m.ToolCalls) > 0:
			rounds = append(rounds, ToolRound{
				Content: MessageText(m.Content), Reasoning: m.Reasoning,
				ToolCalls: m.ToolCalls, PendingApproval: m.Pending,
			})
		case m.Role == "tool" && len(rounds) > 0:
			r := &rounds[len(rounds)-1]
			r.ToolResults = append(r.ToolResults, StoredToolResult{ToolCallID: m.ToolCallID, Content: m.Content, Outcome: m.Outcome})
		}
	}
	return rounds
}

// accessibleChatDoc loads, access-checks (chatAccess; write as given) and
// opens a chat.
func (s *Service) accessibleChatDoc(ctx context.Context, owner auth.Token, chatID string, write bool) (rowDoc, error) {
	row, err := s.chats.ChatByID(ctx, chatID)
	if err != nil {
		return rowDoc{}, err
	}
	if err := s.requireChatAccess(ctx, owner.UserID, chatMetaOf(row), write); err != nil {
		return rowDoc{}, err
	}
	content, err := s.openChat(row)
	if err != nil {
		return rowDoc{}, err
	}
	return rowDoc{row: row, doc: parseChatDoc(content)}, nil
}

// approvalChatDoc is accessibleChatDoc for an approval answer: the caller must
// be able to write the chat, and in a project chat be the member whose turn
// waits (requireApprovalTurn) -- the approvals of a turn are its writer's.
func (s *Service) approvalChatDoc(ctx context.Context, owner auth.Token, chatID string) (rowDoc, error) {
	rd, err := s.accessibleChatDoc(ctx, owner, chatID, true)
	if err != nil {
		return rowDoc{}, err
	}
	if err := requireApprovalTurn(chatMetaOf(rd.row), rd.doc.Settings, owner.UserID); err != nil {
		return rowDoc{}, err
	}
	return rd, nil
}

// ChatPendingApproval is the call ids the chat's last answer waits for, empty
// when none waits. Only the caller who may answer them asks (approvalChatDoc).
func (s *Service) ChatPendingApproval(ctx context.Context, owner auth.Token, chatID string) ([]string, error) {
	rd, err := s.approvalChatDoc(ctx, owner, chatID)
	if err != nil {
		return nil, err
	}
	return lastPendingApproval(rd.doc.Messages), nil
}

// PrepareChatApprovalRun checks an approval answer against the chat's waiting
// calls, claims them and returns what the continuation run starts from. The
// claim is one document write: the waiting answer loses its pending_approval
// (its status turns pending, as for a run in progress) and, with
// AlwaysAllowChat set, settings.tools_always_allow is stored. A second answer
// for the same calls then finds nothing waiting (ErrChatNoPendingApproval).
// The caller holds the chat's run slot, so no run writes the document
// meanwhile. Only the member whose turn waits answers (approvalChatDoc).
func (s *Service) PrepareChatApprovalRun(ctx context.Context, owner auth.Token, chatID string, req ChatApprovalRequest) (ChatApprovalRun, error) {
	rd, err := s.approvalChatDoc(ctx, owner, chatID)
	if err != nil {
		return ChatApprovalRun{}, err
	}
	doc := rd.doc
	pending := lastPendingApproval(doc.Messages)
	if len(pending) == 0 {
		return ChatApprovalRun{}, ErrChatNoPendingApproval
	}
	allowed := make(map[string]bool, len(pending))
	for _, id := range pending {
		allowed[id] = false
	}
	for _, d := range req.Decisions {
		if _, waits := allowed[d.CallID]; !waits {
			return ChatApprovalRun{}, ErrChatNoPendingApproval
		}
		allowed[d.CallID] = d.Allow
	}
	start := trailingTurnStart(doc.Messages)
	rounds := trailingRounds(doc.Messages[start:])

	var settings ChatRunSettings
	if len(doc.Settings) > 0 {
		_ = json.Unmarshal(doc.Settings, &settings) // tolerant, like PrepareChatRun's stored kind
	}
	// The chat's run-as token is its creator's and applies to the creator's
	// turns only; another member's continuation runs as that member.
	if chatCreator(chatMetaOf(rd.row)) != owner.UserID {
		settings.RunAsTokenID = ""
	}
	switch {
	case req.AlwaysAllowChat == nil:
	case rd.row.ProjectID != "":
		// A project chat's always-allow is the answering member's own.
		settings.ToolsAlwaysAllowUsers = memberAlwaysAllow(settings.ToolsAlwaysAllowUsers, owner.UserID, req.AlwaysAllowChat)
		if doc.Settings, err = withSettingsValue(doc.Settings, "tools_always_allow_users", settings.ToolsAlwaysAllowUsers); err != nil {
			return ChatApprovalRun{}, err
		}
	default:
		settings.ToolsAlwaysAllow = storedToolsAlwaysAllow(req.AlwaysAllowChat, nil)
		if doc.Settings, err = withSettingsKey(doc.Settings, "tools_always_allow", *req.AlwaysAllowChat); err != nil {
			return ChatApprovalRun{}, err
		}
	}
	last := lastAssistantIndex(doc.Messages)
	claimed, _, err := withoutPendingApproval(doc.Messages[last], "pending")
	if err != nil {
		return ChatApprovalRun{}, err
	}
	messages := slices.Clone(doc.Messages)
	messages[last] = claimed
	doc.Messages = messages

	vision, _ := s.ChatModelSupport(ctx, owner, settings)
	history, err := s.resolveChatBlobRefs(ctx, chatID, buildAPIHistory(settings.SystemPrompt, doc.Messages[:start], vision))
	if err != nil {
		return ChatApprovalRun{}, err
	}
	if err := s.commitChatRun(ctx, rd.row, rd.row.Title, doc, nil, nil); err != nil {
		return ChatApprovalRun{}, err
	}
	return ChatApprovalRun{History: history, Rounds: rounds, Allowed: allowed, Settings: settings, ModelHasVision: vision}, nil
}

// withSettingsKey sets (true) or removes (false, the omitted default) a boolean
// key of the stored settings object, keeping every other member as it was.
func withSettingsKey(settings json.RawMessage, key string, on bool) (json.RawMessage, error) {
	if !on {
		return withSettingsValue(settings, key, nil)
	}
	return withSettingsValue(settings, key, true)
}

// withSettingsValue sets key of the stored settings object to v, or removes it
// for nil and for an empty string list (the omitted default), keeping every
// other member as it was.
func withSettingsValue(settings json.RawMessage, key string, v any) (json.RawMessage, error) {
	obj, ok := parseJSONObject(settings)
	if !ok {
		obj = jsonObject{}
	}
	out := make(jsonObject, 0, len(obj)+1)
	for _, f := range obj {
		if f.key != key {
			out = append(out, f)
		}
	}
	if list, isList := v.([]string); v != nil && (!isList || len(list) > 0) {
		raw, err := json.Marshal(v)
		if err != nil {
			return nil, err
		}
		out = append(out, jsonField{key: key, val: raw})
	}
	return out.marshal()
}

// ToolRoundsHistory renders tool rounds as the messages a run sends the model,
// the way a stored answer is replayed: per round the assistant message with
// its answered calls (named "<slug>_<tool>"), one text-only tool message per
// result, and for a model with image input one user message carrying the
// round's images (otherwise each image is a text note). Calls without a result
// are left out, and a round left with no call and no text is skipped. Every
// image the chat blob store would refuse becomes its text note first
// (vetToolImages, the rule the stored document follows), so the live rounds
// read exactly as their replay will: an image the store refuses never reaches
// the model. Stored image references are resolved to their bytes for chatID.
func (s *Service) ToolRoundsHistory(ctx context.Context, chatID string, rounds []ToolRound, modelHasVision bool) ([]ChatAPIMessage, error) {
	var out []ChatAPIMessage
	for _, r := range rounds {
		r.ToolResults = s.vettedToolResults(ctx, chatID, r.ToolResults)
		out = append(out, toolRoundMessages(r, modelHasVision)...)
	}
	return s.resolveChatBlobRefs(ctx, chatID, out)
}

// toolRoundMessages is one round of ToolRoundsHistory: the assistant message
// with its answered calls, a tool message per result of a replayed call, and
// the round's images in one user message for a model with image input. A
// round left with no call and no text gives nothing.
func toolRoundMessages(r ToolRound, modelHasVision bool) []ChatAPIMessage {
	answered := map[string]bool{}
	for _, res := range r.ToolResults {
		answered[res.ToolCallID] = true
	}
	calls := replayToolCalls(r.ToolCalls, answered)
	if len(calls) == 0 && strings.TrimSpace(r.Content) == "" {
		return nil
	}
	out := []ChatAPIMessage{{Role: "assistant", Content: json.RawMessage(mustJSONString(r.Content)), ToolCalls: calls}}
	names := map[string]string{}
	for _, c := range calls {
		names[c.ID] = c.Function.Name
	}
	var images []json.RawMessage
	for _, res := range r.ToolResults {
		name, ok := names[res.ToolCallID]
		if !ok {
			continue
		}
		out = append(out, ChatAPIMessage{Role: "tool", Content: ToolResultForModel(res, modelHasVision), ToolCallID: res.ToolCallID})
		if modelHasVision {
			images = append(images, ToolImageParts(name, res)...)
		}
	}
	if len(images) > 0 {
		out = append(out, ToolImagesMessage(images))
	}
	return out
}

// vettedToolResults returns results with every image the chat blob store would
// refuse replaced by its note; a result without images is passed through, and
// the input is never modified.
func (s *Service) vettedToolResults(ctx context.Context, chatID string, results []StoredToolResult) []StoredToolResult {
	out, copied := results, false
	for i, res := range results {
		parts := normalizedToolParts(res.Content)
		if !slices.ContainsFunc(parts, func(p toolContentPart) bool { return p.ImageURL != "" }) {
			continue
		}
		if !copied {
			out, copied = slices.Clone(results), true
		}
		out[i].Content = toolPartsJSON(s.vetToolImages(ctx, chatID, parts))
	}
	return out
}

// ChatModelSupport reports whether the model a chat run is for accepts image
// input and tool calls, by the listing the owner (or the run-as token) sees
// (ModelDTO.Vision and ModelDTO.Tools). A model the listing does not carry
// takes no images, and counts as tool-capable (unknown counts as capable, as
// for ModelDTO.Tools itself); an unusable run-as token gives neither.
func (s *Service) ChatModelSupport(ctx context.Context, owner auth.Token, settings ChatRunSettings) (vision, tools bool) {
	principal, model := owner, settings.Model
	if id := strings.TrimSpace(settings.RunAsTokenID); id != "" {
		runAs, err := s.AuthorizeRunAsToken(ctx, owner, id)
		if err != nil {
			return false, false
		}
		principal, model = runAs, runAsEffectiveModel(runAs, settings.Model)
	}
	for _, m := range s.Models(ctx, principal).Data {
		if m.ID == model {
			return m.Vision, m.Tools
		}
	}
	return false, true
}

// ChatMcpServers is the set of MCP servers a chat may offer tools from (the
// chat's server picker), for the caller asking. An interactive session caller
// (no token id) gets the effective set of the chat's run-as token when the
// stored settings name one, otherwise the owner's full grant. A bearer-token
// caller is bound by its own token's effective set (its mcp_access, as on
// /mcp), intersected with the run-as token's set when one is set; a token with
// mcp_access none gets nothing. It is empty, not an error, while the MCP module
// is off or the run-as token is no longer usable, since a run would then offer
// no tools either. Every member who may read the chat asks; the run-as token
// counts only for its creator.
func (s *Service) ChatMcpServers(ctx context.Context, owner auth.Token, chatID string) ([]McpServerRefDTO, error) {
	rd, err := s.accessibleChatDoc(ctx, owner, chatID, false)
	if err != nil {
		return nil, err
	}
	out := []McpServerRefDTO{}
	enabled, err := s.McpModuleEnabled(ctx)
	if err != nil {
		return nil, err
	}
	if !enabled {
		return out, nil
	}
	var settings struct {
		RunAsTokenID string `json:"run_as_token_id"`
	}
	_ = json.Unmarshal(rd.doc.Settings, &settings)
	if chatCreator(chatMetaOf(rd.row)) != owner.UserID {
		settings.RunAsTokenID = "" // the creator's token; another member's turns run as that member
	}
	session := owner.ID == ""
	servers, err := s.McpEffectiveServers(ctx, owner, session)
	if err != nil {
		return nil, err
	}
	if id := strings.TrimSpace(settings.RunAsTokenID); id != "" {
		runAs, err := s.AuthorizeRunAsToken(ctx, owner, id)
		if err != nil {
			return out, nil
		}
		runAsServers, err := s.McpEffectiveServers(ctx, runAs, false)
		if err != nil {
			return nil, err
		}
		if !session {
			runAsServers = slices.DeleteFunc(runAsServers, func(srv routing.McpServer) bool {
				return !slices.ContainsFunc(servers, func(own routing.McpServer) bool { return own.ID == srv.ID })
			})
		}
		servers = runAsServers
	}
	for _, srv := range servers {
		out = append(out, mcpServerRef(srv))
	}
	return out, nil
}

// rowDoc is an opened chat: its row and its parsed document.
type rowDoc struct {
	row store.ChatRow
	doc chatDoc
}
