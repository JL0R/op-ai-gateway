// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package portal

import (
	"context"
	"encoding/json"
	"errors"
	"op-ai-gateway/internal/acphub"
	"op-ai-gateway/internal/auth"
	"op-ai-gateway/internal/routing"
	"op-ai-gateway/internal/store"
	"strings"
	"unicode/utf8"
)

// Agent chats (spec §4): a chat whose settings carry agent_template_id. Its
// messages are written by the session hub through the chat sink below, in the
// acphub document format (acphub.RenderPrompt / RenderTurn); the chat stays a
// sealed blob capped at MaxChatContentBytes, kept within the cap by
// acphub.Compact.

// maxAgentChatTitleRunes is how much of a task prompt names its chat.
const maxAgentChatTitleRunes = 40

// AgentChatSettings returns the stored settings of a chat the caller may read; the agent
// fields tell an agent chat (AgentTemplateID) and its session. A chat without
// settings answers the zero value.
func (s *Service) AgentChatSettings(ctx context.Context, owner auth.Token, chatID string) (ChatRunSettings, error) {
	_, doc, err := s.readableAgentChatDoc(ctx, owner, chatID)
	if err != nil {
		return ChatRunSettings{}, err
	}
	var st ChatRunSettings
	if len(doc.Settings) > 0 {
		_ = json.Unmarshal(doc.Settings, &st) // tolerant: unreadable settings are no agent chat
	}
	return st, nil
}

// agentChatSettings keeps the agent fields of settings, the only settings an
// agent chat stores.
func agentChatSettings(in ChatRunSettings) ChatRunSettings {
	return ChatRunSettings{
		AgentTemplateID: in.AgentTemplateID, AgentSessionID: in.AgentSessionID, Repo: in.Repo,
		RunAsTokenID: in.RunAsTokenID, VaultEntryIDs: in.VaultEntryIDs, Model: in.Model,
	}
}

// BindAgentChat stores the settings of a session start in a chat its creator
// may write (another member is ErrChatAgentCreatorOnly). A
// chat that already held another session and has messages gets a divider
// message first: the new session does not know the old history.
func (s *Service) BindAgentChat(ctx context.Context, owner auth.Token, chatID string, settings ChatRunSettings) error {
	row, doc, err := s.readableAgentChatDoc(ctx, owner, chatID)
	if err != nil {
		return err
	}
	if err := s.requireChatAccess(ctx, owner.UserID, chatMetaOf(row), true); err != nil {
		return err
	}
	if chatCreator(chatMetaOf(row)) != owner.UserID {
		return ErrChatAgentCreatorOnly
	}
	var prev struct {
		AgentSessionID string `json:"agent_session_id"`
	}
	_ = json.Unmarshal(doc.Settings, &prev)
	if prev.AgentSessionID != "" && prev.AgentSessionID != settings.AgentSessionID && len(doc.Messages) > 0 {
		divider, err := json.Marshal(map[string]any{
			"id": "msg_" + compactRandomHex(8), "role": "assistant", "agent": true, "content": "", "status": acphub.StatusComplete,
			"agent_session_divider": settings.AgentSessionID,
		})
		if err != nil {
			return err
		}
		doc.Messages = append(doc.Messages, divider)
	}
	raw, err := json.Marshal(agentChatSettings(settings))
	if err != nil {
		return err
	}
	doc.Settings = raw
	return s.saveAgentChatDoc(ctx, row, doc)
}

// ErrAgentResumeModeInvalid: MarkAgentResume got a mode the divider does not
// show (only state, transcript and none are).
var ErrAgentResumeModeInvalid = errors.New("agents.resume_mode_invalid")

// MarkAgentResume records on the divider of session sessionID how that session
// resumed the chat (mode is routing.AgentResumeState, AgentResumeTranscript or
// AgentResumeNone; any other mode, load_failed included, is
// ErrAgentResumeModeInvalid), as "agent_resume"; every other field of the
// divider stays as written. A chat without that divider (the session was the
// chat's first) is left alone. The access rules are those of BindAgentChat.
func (s *Service) MarkAgentResume(ctx context.Context, owner auth.Token, chatID, sessionID, mode string) error {
	switch mode {
	case routing.AgentResumeState, routing.AgentResumeTranscript, routing.AgentResumeNone:
	default:
		return ErrAgentResumeModeInvalid
	}
	row, doc, err := s.readableAgentChatDoc(ctx, owner, chatID)
	if err != nil {
		return err
	}
	if err := s.requireChatAccess(ctx, owner.UserID, chatMetaOf(row), true); err != nil {
		return err
	}
	if chatCreator(chatMetaOf(row)) != owner.UserID {
		return ErrChatAgentCreatorOnly
	}
	changed := false
	for i, raw := range doc.Messages {
		var fields map[string]json.RawMessage
		if json.Unmarshal(raw, &fields) != nil {
			continue
		}
		var divider string
		if json.Unmarshal(fields["agent_session_divider"], &divider) != nil || divider != sessionID {
			continue
		}
		fields["agent_resume"], err = json.Marshal(mode)
		if err != nil {
			return err
		}
		if doc.Messages[i], err = json.Marshal(fields); err != nil {
			return err
		}
		changed = true
	}
	if !changed {
		return nil
	}
	return s.saveAgentChatDoc(ctx, row, doc)
}

// CreateAgentChat creates an agent chat owned by owner for a task session,
// titled after the prompt, and returns its id.
func (s *Service) CreateAgentChat(ctx context.Context, owner auth.Token, prompt string, settings ChatRunSettings) (string, error) {
	raw, err := json.Marshal(agentChatSettings(settings))
	if err != nil {
		return "", err
	}
	content, err := json.Marshal(acphub.ChatDoc{Settings: raw, Messages: []json.RawMessage{}})
	if err != nil {
		return "", err
	}
	dto, err := s.CreateChat(ctx, owner, CreateChatRequest{Title: agentChatTitle(prompt), Content: content})
	if err != nil {
		return "", err
	}
	return dto.ID, nil
}

func agentChatTitle(prompt string) string {
	text := strings.Join(strings.Fields(prompt), " ")
	if utf8.RuneCountInString(text) > maxAgentChatTitleRunes {
		text = strings.TrimRight(string([]rune(text)[:maxAgentChatTitleRunes]), " ")
	}
	return text
}

// readableAgentChatDoc loads and opens a chat the caller may read
// (chatAccess): every member of a shared project chat reads its settings.
func (s *Service) readableAgentChatDoc(ctx context.Context, owner auth.Token, chatID string) (store.ChatRow, acphub.ChatDoc, error) {
	row, err := s.chats.ChatByID(ctx, chatID)
	if err != nil {
		return store.ChatRow{}, acphub.ChatDoc{}, err
	}
	if err := s.requireChatAccess(ctx, owner.UserID, chatMetaOf(row), false); err != nil {
		return store.ChatRow{}, acphub.ChatDoc{}, err
	}
	doc, err := s.agentChatDoc(row)
	return row, doc, err
}

func (s *Service) agentChatDoc(row store.ChatRow) (acphub.ChatDoc, error) {
	content, err := s.openChat(row)
	if err != nil {
		return acphub.ChatDoc{}, err
	}
	var doc acphub.ChatDoc
	_ = json.Unmarshal(content, &doc) // tolerant: a null or empty document is the zero value
	if doc.Messages == nil {
		doc.Messages = []json.RawMessage{}
	}
	return doc, nil
}

// saveAgentChatDoc compacts doc to MaxChatContentBytes (acphub.ErrDocumentFull
// when it cannot fit), seals and stores it. An untitled chat is titled after
// its first user message.
func (s *Service) saveAgentChatDoc(ctx context.Context, row store.ChatRow, doc acphub.ChatDoc) error {
	if !acphub.Compact(&doc, acphub.CompactKeep, MaxChatContentBytes) {
		return acphub.ErrDocumentFull
	}
	content, err := json.Marshal(doc)
	if err != nil {
		return err
	}
	title := row.Title
	if title == "" {
		title = deriveChatTitle(doc.Messages)
	}
	updated, err := s.sealedChatUpdate(row, title, content)
	if err != nil {
		return err
	}
	return s.chats.UpdateChat(ctx, updated)
}

// updateAgentChat applies mutate to the session's chat document and stores it
// when mutate reports a change. The hub writes the chat of its own session. A
// personal chat needs no further check. A project chat is written only while
// the session's user -- its creator, the only member who binds a session to it
// (BindAgentChat) -- may still write it: a creator removed from the project, or
// made a reader, whose session is still live appends nothing more
// (ErrChatNotFound or ErrPrincipalForbidden).
func (s *Service) updateAgentChat(ctx context.Context, chatID string, mutate func(*acphub.ChatDoc) bool) error {
	row, err := s.chats.ChatByID(ctx, chatID)
	if err != nil {
		return err
	}
	if row.ProjectID != "" {
		if err := s.requireChatAccess(ctx, row.UserID, chatMetaOf(row), true); err != nil {
			return err
		}
	}
	doc, err := s.agentChatDoc(row)
	if err != nil {
		return err
	}
	if !mutate(&doc) {
		return nil
	}
	return s.saveAgentChatDoc(ctx, row, doc)
}

// AgentChatAppendTurn adds the user message that starts a turn (a turn a
// gateway restart cut off is closed first).
func (s *Service) AgentChatAppendTurn(ctx context.Context, chatID string, msg acphub.ChatMessage) error {
	return s.updateAgentChat(ctx, chatID, func(doc *acphub.ChatDoc) bool {
		acphub.MarkInterrupted(doc)
		doc.Messages = append(doc.Messages, acphub.RenderPrompt("msg_"+compactRandomHex(8), msg))
		return true
	})
}

// AgentChatCheckpoint rewrites the live turn.
func (s *Service) AgentChatCheckpoint(ctx context.Context, chatID string, live acphub.ChatMessage) error {
	return s.writeAgentTurn(ctx, chatID, live, true)
}

// AgentChatCommit writes the finished turn.
func (s *Service) AgentChatCommit(ctx context.Context, chatID string, final acphub.ChatMessage) error {
	return s.writeAgentTurn(ctx, chatID, final, false)
}

func (s *Service) writeAgentTurn(ctx context.Context, chatID string, m acphub.ChatMessage, live bool) error {
	return s.updateAgentChat(ctx, chatID, func(doc *acphub.ChatDoc) bool {
		turnID := acphub.LastTurnID(*doc)
		if turnID == "" {
			// The prompt message is missing (its write failed): anchor the turn.
			turnID = "msg_" + compactRandomHex(8)
			doc.Messages = append(doc.Messages, acphub.RenderPrompt(turnID, acphub.ChatMessage{Role: acphub.RoleUser}))
		}
		acphub.ReplaceTurn(doc, turnID, acphub.RenderTurn(turnID, m, live))
		return true
	})
}

// AgentChatMarkInterrupted closes the chat's newest turn when it is still
// live: a turn that was running when the gateway stopped is lost (the session
// comes back ready), and the chat marks it stop_reason "interrupted".
func (s *Service) AgentChatMarkInterrupted(ctx context.Context, chatID string) error {
	return s.updateAgentChat(ctx, chatID, acphub.MarkInterrupted)
}

// agentChatStopReason is the stop reason of the chat's last finished agent
// turn, "" when there is none or the chat cannot be read.
func (s *Service) agentChatStopReason(ctx context.Context, chatID string) string {
	row, err := s.chats.ChatByID(ctx, chatID)
	if err != nil {
		return ""
	}
	doc, err := s.agentChatDoc(row)
	if err != nil {
		return ""
	}
	for i := len(doc.Messages) - 1; i >= 0; i-- {
		var m struct {
			Role       string `json:"role"`
			StopReason string `json:"stop_reason"`
		}
		if json.Unmarshal(doc.Messages[i], &m) == nil && m.Role == "assistant" && m.StopReason != "" {
			return m.StopReason
		}
	}
	return ""
}

// agentChatWriter is what AgentChatSink writes through: the portal API (so the
// writes are traced like every portal call).
type agentChatWriter interface {
	AgentChatAppendTurn(ctx context.Context, chatID string, msg acphub.ChatMessage) error
	AgentChatCheckpoint(ctx context.Context, chatID string, live acphub.ChatMessage) error
	AgentChatCommit(ctx context.Context, chatID string, final acphub.ChatMessage) error
}

// AgentChatSink is the portal's acphub.ChatSink: the session's turns go into
// its sealed chat document (the hub checkpoints every 3 s and commits at turn
// end); a document that cannot fit returns acphub.ErrDocumentFull.
type AgentChatSink struct {
	W agentChatWriter
}

// AppendTurn implements acphub.ChatSink.
func (k AgentChatSink) AppendTurn(ctx context.Context, chatID string, msg acphub.ChatMessage) error {
	return k.W.AgentChatAppendTurn(ctx, chatID, msg)
}

// Checkpoint implements acphub.ChatSink.
func (k AgentChatSink) Checkpoint(ctx context.Context, chatID string, live acphub.ChatMessage) error {
	return k.W.AgentChatCheckpoint(ctx, chatID, live)
}

// Commit implements acphub.ChatSink.
func (k AgentChatSink) Commit(ctx context.Context, chatID string, final acphub.ChatMessage) error {
	return k.W.AgentChatCommit(ctx, chatID, final)
}

var _ acphub.ChatSink = AgentChatSink{}
