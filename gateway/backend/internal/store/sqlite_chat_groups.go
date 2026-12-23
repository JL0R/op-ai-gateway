// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package store

import (
	"context"
	"database/sql"
	"fmt"
	"time"
)

// ChatGroup is a named set of chats owned by one owner. Names are unique per
// owner.
type ChatGroup struct {
	ID        string
	OwnerKind string
	OwnerID   string
	Name      string
	CreatedAt time.Time
	UpdatedAt time.Time
}

const chatGroupColumns = `id, owner_kind, owner_id, name, created_at, updated_at`

// CreateChatGroup inserts a group; a name already used by the owner is ErrConflict.
func (s *SQLStore) CreateChatGroup(ctx context.Context, g ChatGroup) error {
	_, err := s.exec(ctx, `insert into chat_groups (`+chatGroupColumns+`) values (?, ?, ?, ?, ?, ?)`,
		g.ID, g.OwnerKind, g.OwnerID, g.Name, g.CreatedAt, g.UpdatedAt)
	if err != nil {
		if s.dl.isUniqueViolation(err) {
			return ErrConflict
		}
		return fmt.Errorf("create chat group: %w", err)
	}
	return nil
}

// RenameChatGroup changes a group's name; a name the owner already uses is
// ErrConflict, a missing group ErrNotFound.
func (s *SQLStore) RenameChatGroup(ctx context.Context, id, name string, at time.Time) error {
	res, err := s.exec(ctx, `update chat_groups set name = ?, updated_at = ? where id = ?`, name, at, id)
	if err != nil {
		if s.dl.isUniqueViolation(err) {
			return ErrConflict
		}
		return fmt.Errorf("rename chat group: %w", err)
	}
	return requireAffected(res)
}

// DeleteChatGroup removes a group; its memberships cascade.
func (s *SQLStore) DeleteChatGroup(ctx context.Context, id string) error {
	res, err := s.exec(ctx, `delete from chat_groups where id = ?`, id)
	if err != nil {
		return fmt.Errorf("delete chat group: %w", err)
	}
	return requireAffected(res)
}

// ChatGroupByID returns one group.
func (s *SQLStore) ChatGroupByID(ctx context.Context, id string) (ChatGroup, error) {
	var g ChatGroup
	err := s.queryRow(ctx, `select `+chatGroupColumns+` from chat_groups where id = ?`, id).
		Scan(&g.ID, &g.OwnerKind, &g.OwnerID, &g.Name, &g.CreatedAt, &g.UpdatedAt)
	if err == sql.ErrNoRows {
		return ChatGroup{}, ErrNotFound
	}
	if err != nil {
		return ChatGroup{}, fmt.Errorf("chat group by id: %w", err)
	}
	g.CreatedAt, g.UpdatedAt = g.CreatedAt.UTC(), g.UpdatedAt.UTC()
	return g, nil
}

// ChatGroupsByOwner lists an owner's groups by name.
func (s *SQLStore) ChatGroupsByOwner(ctx context.Context, ownerKind, ownerID string) ([]ChatGroup, error) {
	rows, err := s.query(ctx, `select `+chatGroupColumns+` from chat_groups
		where owner_kind = ? and owner_id = ? order by name, id`, ownerKind, ownerID)
	if err != nil {
		return nil, fmt.Errorf("list chat groups: %w", err)
	}
	defer rows.Close()
	out := []ChatGroup{}
	for rows.Next() {
		var g ChatGroup
		if err := rows.Scan(&g.ID, &g.OwnerKind, &g.OwnerID, &g.Name, &g.CreatedAt, &g.UpdatedAt); err != nil {
			return nil, fmt.Errorf("scan chat group: %w", err)
		}
		g.CreatedAt, g.UpdatedAt = g.CreatedAt.UTC(), g.UpdatedAt.UTC()
		out = append(out, g)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("list chat groups: %w", err)
	}
	return out, nil
}

// SetChatGroupMembers replaces a group's member set atomically. An unknown
// group or chat is ErrNotFound and leaves the previous set untouched; repeated
// ids collapse. Whether the chats belong to the group's owner is the caller's
// check.
func (s *SQLStore) SetChatGroupMembers(ctx context.Context, groupID string, chatIDs []string) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("set chat group members: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	var one string
	if err := tx.QueryRowContext(ctx, s.dl.rebind(`select id from chat_groups where id = ?`), groupID).Scan(&one); err != nil {
		if err == sql.ErrNoRows {
			return ErrNotFound
		}
		return fmt.Errorf("set chat group members: %w", err)
	}
	if _, err := s.execOn(ctx, tx, `delete from chat_group_members where group_id = ?`, groupID); err != nil {
		return fmt.Errorf("set chat group members: %w", err)
	}
	seen := make(map[string]struct{}, len(chatIDs))
	for _, id := range chatIDs {
		if _, dup := seen[id]; dup {
			continue
		}
		seen[id] = struct{}{}
		if _, err := s.execOn(ctx, tx, `insert into chat_group_members (group_id, chat_id) values (?, ?)`, groupID, id); err != nil {
			if s.dl.isForeignKeyViolation(err) {
				return ErrNotFound
			}
			return fmt.Errorf("set chat group members: %w", err)
		}
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("set chat group members: %w", err)
	}
	return nil
}

// ChatGroupMembers lists a group's chat ids; a missing group is ErrNotFound.
func (s *SQLStore) ChatGroupMembers(ctx context.Context, groupID string) ([]string, error) {
	if _, err := s.ChatGroupByID(ctx, groupID); err != nil {
		return nil, err
	}
	return s.queryStrings(ctx, `select chat_id from chat_group_members where group_id = ? order by chat_id`, "list chat group members", groupID)
}

// ChatGroupsOfChat lists the ids of the groups a chat is in.
func (s *SQLStore) ChatGroupsOfChat(ctx context.Context, chatID string) ([]string, error) {
	return s.queryStrings(ctx, `select group_id from chat_group_members where chat_id = ? order by group_id`, "list groups of chat", chatID)
}
