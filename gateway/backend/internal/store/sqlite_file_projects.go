// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package store

import (
	"context"
	"database/sql"
	"fmt"
	"time"
)

// FileProject is a named workspace owned by one user and shared with members.
// StorageServerID is the owner's placement choice (empty = none made yet); it
// is not a foreign key and is re-checked when the project's area is used.
type FileProject struct {
	ID              string
	Name            string
	OwnerUserID     string
	StorageServerID string
	CreatedAt       time.Time
	UpdatedAt       time.Time
	DeletedAt       *time.Time
}

// FileProjectMember is one user's membership of a project; Role is owner,
// writer or reader.
type FileProjectMember struct {
	ProjectID string
	UserID    string
	Role      string
	JoinedAt  time.Time
}

// FileProjectInvite is an open e-mail invitation. It holds the lower-cased
// address (EmailNorm, normalised by the caller) and the SHA-256 of the token
// mailed out, never a user id: the table does not record whether the address
// belongs to a user. At most one invite exists per project and address.
type FileProjectInvite struct {
	ID          string
	ProjectID   string
	EmailNorm   string
	Role        string
	TokenSHA256 string
	InvitedBy   string
	CreatedAt   time.Time
	ExpiresAt   time.Time
}

const fileProjectColumns = `id, name, owner_user_id, storage_server_id, created_at, updated_at, deleted_at`

// CreateFileProject inserts a project and its owner membership in one
// transaction (owner.ProjectID is set to p.ID). A reused id is ErrConflict; an
// unknown owner user is ErrNotFound.
func (s *SQLStore) CreateFileProject(ctx context.Context, p FileProject, owner FileProjectMember) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("create file project: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	_, err = s.execOn(ctx, tx, `insert into file_projects (`+fileProjectColumns+`) values (?, ?, ?, ?, ?, ?, ?)`,
		p.ID, p.Name, p.OwnerUserID, nullableString(p.StorageServerID), p.CreatedAt, p.UpdatedAt, p.DeletedAt)
	if err != nil {
		return s.mapFileProjectWriteError(err, "create file project")
	}
	_, err = s.execOn(ctx, tx, `insert into file_project_members (project_id, user_id, role, joined_at) values (?, ?, ?, ?)`,
		p.ID, owner.UserID, owner.Role, owner.JoinedAt)
	if err != nil {
		return s.mapFileProjectWriteError(err, "create file project owner")
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("create file project: %w", err)
	}
	return nil
}

// mapFileProjectWriteError classifies an insert error; the foreign-key check
// comes first because SQLite's FK text also matches the unique-violation one.
func (s *SQLStore) mapFileProjectWriteError(err error, what string) error {
	if s.dl.isForeignKeyViolation(err) {
		return ErrNotFound
	}
	if s.dl.isUniqueViolation(err) {
		return ErrConflict
	}
	return fmt.Errorf("%s: %w", what, err)
}

// FileProjectByID returns a project by id, soft-deleted or not.
func (s *SQLStore) FileProjectByID(ctx context.Context, id string) (FileProject, error) {
	return scanFileProject(s.queryRow(ctx, `select `+fileProjectColumns+` from file_projects where id = ?`, id))
}

// FileProjectsOfUser lists the live projects the user is a member of (any
// role), by name.
func (s *SQLStore) FileProjectsOfUser(ctx context.Context, userID string) ([]FileProject, error) {
	rows, err := s.query(ctx, `
		select p.id, p.name, p.owner_user_id, p.storage_server_id, p.created_at, p.updated_at, p.deleted_at
		from file_projects p join file_project_members m on m.project_id = p.id
		where m.user_id = ? and p.deleted_at is null order by p.name, p.id`, userID)
	if err != nil {
		return nil, fmt.Errorf("list file projects of user: %w", err)
	}
	defer rows.Close()
	out := []FileProject{}
	for rows.Next() {
		p, err := scanFileProject(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, p)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("list file projects of user: %w", err)
	}
	return out, nil
}

// FileProjectsDeletedBefore lists the projects soft-deleted before before,
// oldest deletion first: the files loop hard-deletes them.
func (s *SQLStore) FileProjectsDeletedBefore(ctx context.Context, before time.Time) ([]FileProject, error) {
	rows, err := s.query(ctx, `select `+fileProjectColumns+` from file_projects
		where deleted_at is not null and deleted_at < ? order by deleted_at, id`, before)
	if err != nil {
		return nil, fmt.Errorf("list deleted file projects: %w", err)
	}
	defer rows.Close()
	out := []FileProject{}
	for rows.Next() {
		p, err := scanFileProject(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, p)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("list deleted file projects: %w", err)
	}
	return out, nil
}

func scanFileProject(row rowScanner) (FileProject, error) {
	var p FileProject
	var server sql.NullString
	var deletedAt sql.NullTime
	err := row.Scan(&p.ID, &p.Name, &p.OwnerUserID, &server, &p.CreatedAt, &p.UpdatedAt, &deletedAt)
	if err == sql.ErrNoRows {
		return FileProject{}, ErrNotFound
	}
	if err != nil {
		return FileProject{}, fmt.Errorf("scan file project: %w", err)
	}
	p.StorageServerID = server.String
	p.CreatedAt, p.UpdatedAt = p.CreatedAt.UTC(), p.UpdatedAt.UTC()
	p.DeletedAt = nullTimeUTC(deletedAt)
	return p, nil
}

func (s *SQLStore) updateFileProject(ctx context.Context, what, q string, args ...any) error {
	res, err := s.exec(ctx, q, args...)
	if err != nil {
		return fmt.Errorf("%s: %w", what, err)
	}
	return requireAffected(res)
}

// RenameFileProject changes a project's name.
func (s *SQLStore) RenameFileProject(ctx context.Context, id, name string, at time.Time) error {
	return s.updateFileProject(ctx, "rename file project",
		`update file_projects set name = ?, updated_at = ? where id = ?`, name, at, id)
}

// SetFileProjectStorageServer records the owner's placement choice ("" clears
// it). The id is not a foreign key; it is re-checked when an area is created.
func (s *SQLStore) SetFileProjectStorageServer(ctx context.Context, id, serverID string, at time.Time) error {
	return s.updateFileProject(ctx, "set file project storage server",
		`update file_projects set storage_server_id = ?, updated_at = ? where id = ?`, nullableString(serverID), at, id)
}

// SoftDeleteFileProject hides a project from its members' live set. Repeating
// it keeps the first deletion time.
func (s *SQLStore) SoftDeleteFileProject(ctx context.Context, id string, at time.Time) error {
	return s.updateFileProject(ctx, "soft delete file project",
		`update file_projects set deleted_at = coalesce(deleted_at, ?), updated_at = ? where id = ?`, at, at, id)
}

// DeleteFileProject removes a project for good; its members, invites and
// project chats cascade.
func (s *SQLStore) DeleteFileProject(ctx context.Context, id string) error {
	return s.updateFileProject(ctx, "delete file project", `delete from file_projects where id = ?`, id)
}

// SetFileProjectMember adds a member or changes the role of an existing one
// (joined_at stays). An unknown project or user is ErrNotFound.
func (s *SQLStore) SetFileProjectMember(ctx context.Context, m FileProjectMember) error {
	_, err := s.exec(ctx, `
		insert into file_project_members (project_id, user_id, role, joined_at) values (?, ?, ?, ?)
		on conflict (project_id, user_id) do update set role = excluded.role`,
		m.ProjectID, m.UserID, m.Role, m.JoinedAt)
	if err != nil {
		return s.mapFileProjectWriteError(err, "set file project member")
	}
	return nil
}

// RemoveFileProjectMember deletes one membership; a non-member is ErrNotFound.
func (s *SQLStore) RemoveFileProjectMember(ctx context.Context, projectID, userID string) error {
	return s.updateFileProject(ctx, "remove file project member",
		`delete from file_project_members where project_id = ? and user_id = ?`, projectID, userID)
}

// FileProjectMembers lists a project's members by join time.
func (s *SQLStore) FileProjectMembers(ctx context.Context, projectID string) ([]FileProjectMember, error) {
	rows, err := s.query(ctx, `
		select project_id, user_id, role, joined_at from file_project_members
		where project_id = ? order by joined_at, user_id`, projectID)
	if err != nil {
		return nil, fmt.Errorf("list file project members: %w", err)
	}
	defer rows.Close()
	out := []FileProjectMember{}
	for rows.Next() {
		var m FileProjectMember
		if err := rows.Scan(&m.ProjectID, &m.UserID, &m.Role, &m.JoinedAt); err != nil {
			return nil, fmt.Errorf("scan file project member: %w", err)
		}
		m.JoinedAt = m.JoinedAt.UTC()
		out = append(out, m)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("list file project members: %w", err)
	}
	return out, nil
}

// FileProjectRole returns the user's role in the project, or "" when the user
// is not a member.
func (s *SQLStore) FileProjectRole(ctx context.Context, projectID, userID string) (string, error) {
	var role string
	err := s.queryRow(ctx, `select role from file_project_members where project_id = ? and user_id = ?`,
		projectID, userID).Scan(&role)
	if err == sql.ErrNoRows {
		return "", nil
	}
	if err != nil {
		return "", fmt.Errorf("file project role: %w", err)
	}
	return role, nil
}

// SetFileProjectOwner hands the project to an existing member in one
// transaction: the project row names the new owner, the new owner's role
// becomes owner, and the previous owner, if still a member, becomes a writer.
// An unknown project or a new owner who is not a member is ErrNotFound.
func (s *SQLStore) SetFileProjectOwner(ctx context.Context, projectID, userID string) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("set file project owner: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	var previous string
	if err := tx.QueryRowContext(ctx, s.dl.rebind(`select owner_user_id from file_projects where id = ?`), projectID).Scan(&previous); err != nil {
		if err == sql.ErrNoRows {
			return ErrNotFound
		}
		return fmt.Errorf("set file project owner: %w", err)
	}
	res, err := s.execOn(ctx, tx, `update file_project_members set role = 'owner' where project_id = ? and user_id = ?`, projectID, userID)
	if err != nil {
		return fmt.Errorf("set file project owner: %w", err)
	}
	if err := requireAffected(res); err != nil {
		return err
	}
	if previous != userID {
		if _, err := s.execOn(ctx, tx, `update file_project_members set role = 'writer' where project_id = ? and user_id = ?`, projectID, previous); err != nil {
			return fmt.Errorf("set file project owner: %w", err)
		}
	}
	if _, err := s.execOn(ctx, tx, `update file_projects set owner_user_id = ?, updated_at = ? where id = ?`, userID, time.Now().UTC(), projectID); err != nil {
		return fmt.Errorf("set file project owner: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("set file project owner: %w", err)
	}
	return nil
}

const fileProjectInviteColumns = `id, project_id, email_norm, role, token_sha256, invited_by, created_at, expires_at`

// UpsertFileProjectInvite stores an invite; one for the same project and
// address is replaced (token, role, inviter and times; its id stays). A token
// hash already used by another invite is ErrConflict, an unknown project
// ErrNotFound.
func (s *SQLStore) UpsertFileProjectInvite(ctx context.Context, inv FileProjectInvite) error {
	_, err := s.exec(ctx, `
		insert into file_project_invites (`+fileProjectInviteColumns+`) values (?, ?, ?, ?, ?, ?, ?, ?)
		on conflict (project_id, email_norm) do update set
			token_sha256 = excluded.token_sha256, role = excluded.role, invited_by = excluded.invited_by,
			created_at = excluded.created_at, expires_at = excluded.expires_at`,
		inv.ID, inv.ProjectID, inv.EmailNorm, inv.Role, inv.TokenSHA256, inv.InvitedBy, inv.CreatedAt, inv.ExpiresAt)
	if err != nil {
		return s.mapFileProjectWriteError(err, "upsert file project invite")
	}
	return nil
}

// FileProjectInvites lists a project's open invites by creation time.
func (s *SQLStore) FileProjectInvites(ctx context.Context, projectID string) ([]FileProjectInvite, error) {
	rows, err := s.query(ctx, `select `+fileProjectInviteColumns+` from file_project_invites
		where project_id = ? order by created_at, id`, projectID)
	if err != nil {
		return nil, fmt.Errorf("list file project invites: %w", err)
	}
	defer rows.Close()
	out := []FileProjectInvite{}
	for rows.Next() {
		inv, err := scanFileProjectInvite(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, inv)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("list file project invites: %w", err)
	}
	return out, nil
}

// FileProjectInviteByTokenHash returns the invite holding the token hash.
func (s *SQLStore) FileProjectInviteByTokenHash(ctx context.Context, tokenSHA256 string) (FileProjectInvite, error) {
	return scanFileProjectInvite(s.queryRow(ctx, `select `+fileProjectInviteColumns+` from file_project_invites
		where token_sha256 = ?`, tokenSHA256))
}

func scanFileProjectInvite(row rowScanner) (FileProjectInvite, error) {
	var inv FileProjectInvite
	err := row.Scan(&inv.ID, &inv.ProjectID, &inv.EmailNorm, &inv.Role, &inv.TokenSHA256, &inv.InvitedBy, &inv.CreatedAt, &inv.ExpiresAt)
	if err == sql.ErrNoRows {
		return FileProjectInvite{}, ErrNotFound
	}
	if err != nil {
		return FileProjectInvite{}, fmt.Errorf("scan file project invite: %w", err)
	}
	inv.CreatedAt, inv.ExpiresAt = inv.CreatedAt.UTC(), inv.ExpiresAt.UTC()
	return inv, nil
}

// DeleteFileProjectInvite removes one invite; a missing one is ErrNotFound.
func (s *SQLStore) DeleteFileProjectInvite(ctx context.Context, id string) error {
	return s.updateFileProject(ctx, "delete file project invite", `delete from file_project_invites where id = ?`, id)
}
