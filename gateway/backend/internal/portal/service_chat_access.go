// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package portal

import (
	"context"
	"encoding/json"
	"errors"
	"hash/fnv"
	"op-ai-gateway/internal/auth"
	"op-ai-gateway/internal/store"
	"strings"
	"sync"
	"time"
)

// Project chats (phase 3). A chat of a file project is either private -- only
// its creator sees it -- or shared, and then every member of the project reads
// along while writers (and the owner) take turns. Every project chat needs a
// current membership: a creator who left loses their private project chat, and
// a shared chat stays with the project. ChatRow.UserID stays the creator. No
// admin bypass exists: an admin reads a chat only as one of its members.

var (
	// ErrChatStale is a save of a shared chat whose base_updated_at is missing or
	// not the chat's current updated_at: another member saved or a run committed
	// since the caller loaded it. Mapped to 409.
	ErrChatStale = errors.New("chat.stale")
	// ErrChatBaseInvalid is a base_updated_at that is not an RFC 3339 time.
	// Mapped to 400.
	ErrChatBaseInvalid = errors.New("chat.base_updated_at_invalid")
	// ErrChatAgentCreatorOnly is a prompt to a shared agent chat by a member who
	// did not create it: the agent session is the creator's. Mapped to 403.
	ErrChatAgentCreatorOnly = errors.New("chat.agent_creator_only")
)

// ChatAccessDTO is what a caller may do with one chat. OwnerUserID is the
// chat's user (the creator of a project chat), whose agent sessions and run-as
// token the chat uses.
type ChatAccessDTO struct {
	Read        bool
	Write       bool
	Creator     bool
	OwnerUserID string
	ProjectID   string
	Shared      bool
}

// chatCreator is the user who created row: CreatorUserID for a project chat,
// UserID (which equals it there) otherwise.
func chatCreator(row store.ChatMeta) string {
	if row.CreatorUserID != "" {
		return row.CreatorUserID
	}
	return row.UserID
}

// chatMetaOf is row without its sealed document.
func chatMetaOf(row store.ChatRow) store.ChatMeta {
	return store.ChatMeta{
		ID: row.ID, UserID: row.UserID, Title: row.Title, CreatedAt: row.CreatedAt, UpdatedAt: row.UpdatedAt,
		PendingApproval: row.PendingApproval, ProjectID: row.ProjectID, Shared: row.Shared, CreatorUserID: row.CreatorUserID,
	}
}

// chatAccess reports whether userID may read and write the chat row. A personal
// chat is its owner's alone. A project chat needs a current membership of its
// live project; a private one is in addition its creator's only. Reading is
// every such member's, writing a writer's or the owner's. Nobody else -- an
// admin included -- gets either.
func (s *Service) chatAccess(ctx context.Context, userID string, row store.ChatMeta) (read, write bool, err error) {
	if userID == "" {
		return false, false, nil
	}
	if row.ProjectID == "" {
		own := row.UserID == userID
		return own, own, nil
	}
	if s.fileProjects == nil {
		return false, false, nil
	}
	if !row.Shared && chatCreator(row) != userID {
		return false, false, nil
	}
	_, role, err := s.memberProject(ctx, userID, row.ProjectID)
	if errors.Is(err, ErrFileProjectNotFound) {
		return false, false, nil
	}
	if err != nil {
		return false, false, err
	}
	return true, canWriteProject(role), nil
}

// requireChatAccess is nil when userID may read row (and write it, with
// write set); ErrChatNotFound when they may not even read it, so the answer does
// not tell whether the chat exists; ErrPrincipalForbidden for a reader asked to
// write.
func (s *Service) requireChatAccess(ctx context.Context, userID string, row store.ChatMeta, write bool) error {
	canRead, canWrite, err := s.chatAccess(ctx, userID, row)
	switch {
	case err != nil:
		return err
	case !canRead:
		return ErrChatNotFound
	case write && !canWrite:
		return ErrPrincipalForbidden
	}
	return nil
}

// readableChatMeta loads chatID's metadata for a caller who may read it
// (store.ErrNotFound for an unknown chat, ErrChatNotFound for a foreign one).
func (s *Service) readableChatMeta(ctx context.Context, userID, chatID string) (store.ChatMeta, error) {
	row, err := s.chats.ChatMetaByID(ctx, chatID)
	if err != nil {
		return store.ChatMeta{}, err
	}
	if err := s.requireChatAccess(ctx, userID, row, false); err != nil {
		return store.ChatMeta{}, err
	}
	return row, nil
}

// ChatAccess reports what the caller may do with chatID. A chat the caller may
// not read is ErrChatNotFound and an unknown one store.ErrNotFound (both 404).
func (s *Service) ChatAccess(ctx context.Context, caller auth.Token, chatID string) (ChatAccessDTO, error) {
	row, err := s.chats.ChatMetaByID(ctx, chatID)
	if err != nil {
		return ChatAccessDTO{}, err
	}
	read, write, err := s.chatAccess(ctx, caller.UserID, row)
	if err != nil {
		return ChatAccessDTO{}, err
	}
	if !read {
		return ChatAccessDTO{}, ErrChatNotFound
	}
	return ChatAccessDTO{
		Read: true, Write: write, Creator: chatCreator(row) == caller.UserID,
		OwnerUserID: row.UserID, ProjectID: row.ProjectID, Shared: row.Shared,
	}, nil
}

// chatSaveLocks serialise the saves of a project chat (striped by chat id), so
// the base check of a shared chat and the write that follows it are one step:
// of two members saving on the same base, the second gets ErrChatStale instead
// of silently overwriting the first. The lock is held for two reads and one
// write.
var chatSaveLocks [32]sync.Mutex

func chatSaveLock(chatID string) *sync.Mutex {
	h := fnv.New32a()
	_, _ = h.Write([]byte(chatID))
	return &chatSaveLocks[h.Sum32()%uint32(len(chatSaveLocks))]
}

// checkChatBase is nil when base (RFC 3339, nanoseconds allowed) names the
// stored updated_at. The comparison is at microseconds, the precision of the
// coarsest store (PostgreSQL); SQLite and the memory store keep nanoseconds,
// and a client may hold either the stored value or a save's echo. A missing
// base is stale, an unreadable one ErrChatBaseInvalid.
func checkChatBase(base *string, stored time.Time) error {
	if base == nil || strings.TrimSpace(*base) == "" {
		return ErrChatStale
	}
	at, err := time.Parse(time.RFC3339Nano, strings.TrimSpace(*base))
	if err != nil {
		return ErrChatBaseInvalid
	}
	if !at.Truncate(time.Microsecond).Equal(stored.Truncate(time.Microsecond)) {
		return ErrChatStale
	}
	return nil
}

// approvalTurnOwner is the member whose turn waits for an approval in a project
// chat: the turn_user_id PrepareChatRun stored, the creator for a chat that has
// none yet.
func approvalTurnOwner(row store.ChatMeta, settings json.RawMessage) string {
	var st struct {
		TurnUserID string `json:"turn_user_id"`
	}
	if len(settings) > 0 {
		_ = json.Unmarshal(settings, &st) // tolerant: unreadable settings fall back to the creator
	}
	if st.TurnUserID != "" {
		return st.TurnUserID
	}
	return chatCreator(row)
}

// requireApprovalTurn is nil when userID may answer the approvals of row: the
// owner of a personal chat, and in a project chat only the member whose turn
// waits (ErrPrincipalForbidden for every other member).
func requireApprovalTurn(row store.ChatMeta, settings json.RawMessage, userID string) error {
	if row.ProjectID == "" || approvalTurnOwner(row, settings) == userID {
		return nil
	}
	return ErrPrincipalForbidden
}

// pinServerSettings keeps the settings keys a client save must not change at
// their stored values: turn_user_id always (it names whose turn an approval
// belongs to), run_as_token_id too when the saver is not the creator (the token
// is the creator's and applies to the creator's turns only). Content without a
// difference comes back unchanged, byte for byte.
func pinServerSettings(content, stored json.RawMessage, creator bool) json.RawMessage {
	keys := []string{"turn_user_id"}
	if !creator {
		keys = append(keys, "run_as_token_id")
	}
	storedSettings := map[string]json.RawMessage{}
	var storedDoc struct {
		Settings json.RawMessage `json:"settings"`
	}
	if json.Unmarshal(stored, &storedDoc) == nil && len(storedDoc.Settings) > 0 {
		_ = json.Unmarshal(storedDoc.Settings, &storedSettings) // tolerant: unreadable is empty
	}
	var doc map[string]json.RawMessage
	if err := json.Unmarshal(content, &doc); err != nil || doc == nil {
		return content
	}
	settings := map[string]json.RawMessage{}
	if raw, ok := doc["settings"]; ok {
		if err := json.Unmarshal(raw, &settings); err != nil || settings == nil {
			settings = map[string]json.RawMessage{}
		}
	}
	changed := false
	for _, k := range keys {
		want, has := storedSettings[k]
		got, sent := settings[k]
		switch {
		case has && (!sent || string(got) != string(want)):
			settings[k], changed = want, true
		case !has && sent:
			delete(settings, k)
			changed = true
		}
	}
	if !changed {
		return content
	}
	raw, err := json.Marshal(settings)
	if err != nil {
		return content
	}
	doc["settings"] = raw
	out, err := json.Marshal(doc)
	if err != nil {
		return content
	}
	return out
}
