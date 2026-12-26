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
	"reflect"
	"slices"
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

// chatSaver is who saves a chat's content: whether they created it, their
// user id, and whether the chat is a project chat.
type chatSaver struct {
	creator bool
	userID  string
	project bool
}

// pinServerSettings keeps the settings keys a client save (POST and PUT
// /chats) must not change at their stored values: turn_user_id always (it
// names whose turn an approval belongs to); the agent binding -- only the
// session start (BindAgentChat) sets agent_session_id, and once one is stored
// agent_template_id stays with it; run_as_token_id too when the saver is not
// the creator (the token is the creator's and applies to the creator's turns
// only). In a project chat the "always allow" is each member's own
// (tools_always_allow_users, the members who allowed it): the saver's
// tools_always_allow says only whether the saver is in that set, every other
// member stays as stored, and tools_always_allow itself is never stored. A
// personal chat has no such set.
//
// What it guarantees is what the readers see: they decode with encoding/json
// struct tags (parseChatDoc, then the settings struct), which match keys
// case-insensitively and let the last matching key win. So the settings the
// readers would pick -- the last top-level key that folds to "settings" -- are
// normalised: every case variant of a pinned key is dropped and the canonical
// key carries the stored value (or is absent when none is stored), and the
// document keeps exactly one "settings" member. A non-object settings value is
// replaced by an object when a value has to be pinned. Content the readers
// already see correctly comes back unchanged, byte for byte; content that is
// not a JSON object is left alone (the readers see no settings in it, so no
// pinned value either).
func pinServerSettings(content, stored json.RawMessage, saver chatSaver) json.RawMessage {
	pins := serverSettingPins(content, stored, saver)
	top, ok := parseJSONObject(content)
	if !ok {
		return content
	}
	first, variants, canonical, settingsRaw := findSettingsMembers(top)
	settings, isObject := parseJSONObject(settingsRaw)
	rewrite := variants > 1 || !canonical || pinsChangeSettings(pins, settings, isObject)
	if !rewrite {
		return content
	}
	settingsOut, err := pinnedSettings(settings, pins).marshal()
	if err != nil {
		return content
	}
	out := make(jsonObject, 0, len(top)+1)
	for i, f := range top {
		switch {
		case i == first:
			out = append(out, jsonField{key: "settings", val: settingsOut})
		case !strings.EqualFold(f.key, "settings"):
			out = append(out, f)
		}
	}
	if first < 0 {
		out = append(out, jsonField{key: "settings", val: settingsOut})
	}
	raw, err := out.marshal()
	if err != nil {
		return content
	}
	return raw
}

// serverSettingPins lists the server-owned settings keys of a save by
// saver and the values the stored settings pin them to.
func serverSettingPins(content, stored json.RawMessage, saver chatSaver) []pinnedSetting {
	var storedVals struct {
		TurnUserID            string   `json:"turn_user_id"`
		RunAsTokenID          string   `json:"run_as_token_id"`
		AgentSessionID        string   `json:"agent_session_id"`
		AgentTemplateID       string   `json:"agent_template_id"`
		ToolsAlwaysAllowUsers []string `json:"tools_always_allow_users"`
	}
	if len(stored) > 0 {
		if st := parseChatDoc(stored).Settings; len(st) > 0 {
			_ = json.Unmarshal(st, &storedVals) // tolerant: unreadable stored settings pin nothing
		}
	}
	pins := []pinnedSetting{
		stringPin("turn_user_id", storedVals.TurnUserID),
		stringPin("agent_session_id", storedVals.AgentSessionID),
	}
	if storedVals.AgentSessionID != "" {
		pins = append(pins, stringPin("agent_template_id", storedVals.AgentTemplateID))
	}
	if !saver.creator {
		pins = append(pins, stringPin("run_as_token_id", storedVals.RunAsTokenID))
	}
	if !saver.project {
		return append(pins, pinnedSetting{key: "tools_always_allow_users"})
	}
	var submitted struct {
		ToolsAlwaysAllow bool `json:"tools_always_allow"`
	}
	if st := parseChatDoc(content).Settings; len(st) > 0 {
		_ = json.Unmarshal(st, &submitted) // tolerant: unreadable settings say off
	}
	users := memberAlwaysAllow(storedVals.ToolsAlwaysAllowUsers, saver.userID, &submitted.ToolsAlwaysAllow)
	return append(pins, pinnedSetting{key: "tools_always_allow"}, listPin("tools_always_allow_users", users))
}

// findSettingsMembers finds the top-level members that fold to "settings":
// the index of the first (-1 for none), how many there are, whether all are
// spelled "settings" exactly, and the value of the last, which the readers
// pick.
func findSettingsMembers(top jsonObject) (first, variants int, canonical bool, last json.RawMessage) {
	first, canonical = -1, true
	for i, f := range top {
		if !strings.EqualFold(f.key, "settings") {
			continue
		}
		if first < 0 {
			first = i
		}
		variants++
		canonical = canonical && f.key == "settings"
		last = f.val
	}
	return first, variants, canonical, last
}

// pinsChangeSettings reports whether a pin does not hold in settings: for a
// non-object settings value, any pin that wants a value.
func pinsChangeSettings(pins []pinnedSetting, settings jsonObject, isObject bool) bool {
	for _, p := range pins {
		if !isObject {
			if p.want != nil {
				return true
			}
			continue
		}
		if !p.holds(settings) {
			return true
		}
	}
	return false
}

// pinnedSettings is settings without any case variant of a pinned key, then
// every pinned key that wants a value, with it.
func pinnedSettings(settings jsonObject, pins []pinnedSetting) jsonObject {
	normalized := make(jsonObject, 0, len(settings)+len(pins))
	for _, f := range settings {
		if !slices.ContainsFunc(pins, func(p pinnedSetting) bool { return strings.EqualFold(f.key, p.key) }) {
			normalized = append(normalized, f)
		}
	}
	for _, p := range pins {
		if p.want != nil {
			normalized = append(normalized, jsonField{key: p.key, val: p.want})
		}
	}
	return normalized
}

// pinnedSetting is one server-owned settings key and the JSON value it must
// carry (nil for absent).
type pinnedSetting struct {
	key  string
	want json.RawMessage
}

// stringPin pins key to the string v ("" for absent).
func stringPin(key, v string) pinnedSetting {
	if v == "" {
		return pinnedSetting{key: key}
	}
	raw, _ := json.Marshal(v) // a string always marshals
	return pinnedSetting{key: key, want: raw}
}

// listPin pins key to the string list v (empty for absent).
func listPin(key string, v []string) pinnedSetting {
	if len(v) == 0 {
		return pinnedSetting{key: key}
	}
	raw, _ := json.Marshal(v) // a string list always marshals
	return pinnedSetting{key: key, want: raw}
}

// holds reports whether settings already show exactly want for the key: one
// member with the canonical key and that value, or no member at all (in any
// case variant) when want is nil.
func (p pinnedSetting) holds(settings jsonObject) bool {
	var found []jsonField
	for _, f := range settings {
		if strings.EqualFold(f.key, p.key) {
			found = append(found, f)
		}
	}
	if p.want == nil {
		return len(found) == 0
	}
	if len(found) != 1 || found[0].key != p.key {
		return false
	}
	var got, want any
	return json.Unmarshal(found[0].val, &got) == nil && json.Unmarshal(p.want, &want) == nil && reflect.DeepEqual(got, want)
}

// memberAlwaysAllow is a project chat's always-allow set after member userID
// asked for allow (nil: no change): userID joins or leaves, every other
// member stays. Sorted, without duplicates; nil when empty.
func memberAlwaysAllow(stored []string, userID string, allow *bool) []string {
	out := make([]string, 0, len(stored)+1)
	for _, id := range stored {
		if id != "" && (allow == nil || id != userID) {
			out = append(out, id)
		}
	}
	if allow != nil && *allow && userID != "" {
		out = append(out, userID)
	}
	slices.Sort(out)
	out = slices.Compact(out)
	if len(out) == 0 {
		return nil
	}
	return out
}
