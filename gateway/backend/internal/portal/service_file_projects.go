// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package portal

import (
	"context"
	"errors"
	"op-ai-gateway/internal/routing"
	"op-ai-gateway/internal/store"
	"op-ai-gateway/internal/storeerr"
	"sort"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"
)

// File projects (phase 3): a named workspace owned by one user and shared with
// members under a role. Membership never reveals whether a user exists: a
// non-member answers exactly like an unknown id, names of users who are not
// members yet appear only for users who share an active user group or a live
// project with the caller (FileProjectCandidates), and everyone else is invited
// by e-mail (service_file_project_invites.go).
const (
	FileProjectRoleOwner  = "owner"
	FileProjectRoleWriter = "writer"
	FileProjectRoleReader = "reader"

	maxFileProjectNameRunes  = 80
	maxFileProjectCandidates = 20
)

var (
	ErrFileProjectNotFound     = errors.New("file_projects.not_found")
	ErrFileProjectForbidden    = errors.New("file_projects.forbidden")
	ErrFileProjectNameInvalid  = errors.New("file_projects.name_invalid")
	ErrFileProjectNameTaken    = errors.New("file_projects.name_taken")
	ErrFileProjectRoleInvalid  = errors.New("file_projects.role_invalid")
	ErrFileProjectUserNotFound = errors.New("file_projects.user_not_found")
	// ErrFileProjectMemberNotFound is a user id that is no member of a project the
	// caller owns (the owner already sees the member list, so nothing leaks).
	ErrFileProjectMemberNotFound = errors.New("file_projects.member_not_found")
	ErrFileProjectAlreadyMember  = errors.New("file_projects.already_member")
	ErrFileProjectLastOwner      = errors.New("file_projects.last_owner")
)

// FileProjectStore is the part of the file-project store the portal service needs.
type FileProjectStore interface {
	CreateFileProject(ctx context.Context, p store.FileProject, owner store.FileProjectMember) error
	FileProjectByID(ctx context.Context, id string) (store.FileProject, error)
	FileProjectsOfUser(ctx context.Context, userID string) ([]store.FileProject, error)
	RenameFileProject(ctx context.Context, id, name string, at time.Time) error
	SetFileProjectStorageServer(ctx context.Context, id, serverID string, at time.Time) error
	SoftDeleteFileProject(ctx context.Context, id string, at time.Time) error
	DeleteFileProject(ctx context.Context, id string) error
	FileProjectsDeletedBefore(ctx context.Context, before time.Time) ([]store.FileProject, error)
	SetFileProjectMember(ctx context.Context, m store.FileProjectMember) error
	RemoveFileProjectMember(ctx context.Context, projectID, userID string) error
	FileProjectMembers(ctx context.Context, projectID string) ([]store.FileProjectMember, error)
	FileProjectRole(ctx context.Context, projectID, userID string) (string, error)
	SetFileProjectOwner(ctx context.Context, projectID, userID string) error
	UpsertFileProjectInvite(ctx context.Context, inv store.FileProjectInvite) error
	FileProjectInvites(ctx context.Context, projectID string) ([]store.FileProjectInvite, error)
	FileProjectInviteByTokenHash(ctx context.Context, tokenSHA256 string) (store.FileProjectInvite, error)
	DeleteFileProjectInvite(ctx context.Context, id string) error
}

var _ FileProjectStore = (*store.SQLStore)(nil)

// FileProjectMemberDTO is one member as the other members see them.
type FileProjectMemberDTO struct {
	UserID   string    `json:"user_id"`
	Name     string    `json:"name"`
	Role     string    `json:"role"`
	JoinedAt time.Time `json:"joined_at"`
}

// FileProjectDTO is a project with its members. Role is the caller's own role;
// StorageServerID is the owner's placement choice and shown to the owner only.
type FileProjectDTO struct {
	ID              string                 `json:"id"`
	Name            string                 `json:"name"`
	Role            string                 `json:"role"`
	StorageServerID string                 `json:"storage_server_id,omitempty"`
	Members         []FileProjectMemberDTO `json:"members"`
}

// FileProjectUserRefDTO names a user without any contact detail (UserRefDTO
// already exists for the group views and carries the e-mail).
type FileProjectUserRefDTO struct {
	ID   string `json:"id"`
	Name string `json:"name"`
}

// FileProjectServerDTO is one storage server a project may be placed on.
type FileProjectServerDTO struct {
	ID   string `json:"id"`
	Name string `json:"name"`
}

// SetFileProjectMemberHook sets the callback run when a member's access to a
// project changed, with the agent end reason that names the change:
// routing.AgentEndMemberRemoved after a member left or was removed, and for
// every member of a project that was deleted; routing.AgentEndRoleChanged
// after a member got another role (an owner's heir included). The agent
// layer uses it to end that member's sessions in the project, so their area
// keys -- minted with the old access -- are revoked by the normal stop.
func (s *Service) SetFileProjectMemberHook(fn func(ctx context.Context, projectID, userID, reason string)) {
	s.fileProjectMemberChanged = fn
}

func (s *Service) memberChanged(ctx context.Context, projectID, reason string, userIDs ...string) {
	if s.fileProjectMemberChanged == nil {
		return
	}
	for _, id := range userIDs {
		s.fileProjectMemberChanged(ctx, projectID, id, reason)
	}
}

func (s *Service) memberRemoved(ctx context.Context, projectID string, userIDs ...string) {
	s.memberChanged(ctx, projectID, routing.AgentEndMemberRemoved, userIDs...)
}

// projectsReady is the shared precondition of every project call.
func (s *Service) projectsReady(ctx context.Context) error {
	if err := s.RequireFilesModule(ctx); err != nil {
		return err
	}
	if s.fileProjects == nil {
		return ErrFilesModuleDisabled
	}
	return nil
}

func validFileProjectRole(role string) bool {
	return role == FileProjectRoleWriter || role == FileProjectRoleReader
}

// cleanFileProjectName trims name and checks 1-80 runes without control characters.
func cleanFileProjectName(name string) (string, error) {
	name = strings.TrimSpace(name)
	n := utf8.RuneCountInString(name)
	if n < 1 || n > maxFileProjectNameRunes || strings.IndexFunc(name, unicode.IsControl) >= 0 {
		return "", ErrFileProjectNameInvalid
	}
	return name, nil
}

// memberProject loads a live project the user belongs to and the user's role in
// it. An unknown id, a soft-deleted project and a non-member all answer the same.
func (s *Service) memberProject(ctx context.Context, userID, id string) (store.FileProject, string, error) {
	p, err := s.fileProjects.FileProjectByID(ctx, id)
	if errors.Is(err, storeerr.ErrNotFound) || (err == nil && p.DeletedAt != nil) {
		return store.FileProject{}, "", ErrFileProjectNotFound
	}
	if err != nil {
		return store.FileProject{}, "", err
	}
	role, err := s.fileProjects.FileProjectRole(ctx, id, userID)
	if err != nil {
		return store.FileProject{}, "", err
	}
	if role == "" {
		return store.FileProject{}, "", ErrFileProjectNotFound
	}
	return p, role, nil
}

// ownedProject is memberProject for an owner-only call: a member who is not the
// owner is forbidden, a stranger still sees not found.
func (s *Service) ownedProject(ctx context.Context, userID, id string) (store.FileProject, error) {
	p, role, err := s.memberProject(ctx, userID, id)
	if err != nil {
		return store.FileProject{}, err
	}
	if role != FileProjectRoleOwner {
		return store.FileProject{}, ErrFileProjectForbidden
	}
	return p, nil
}

// userName is the display name of a user, "" when the user is gone. Never the e-mail.
func (s *Service) userName(ctx context.Context, userID string) string {
	if s.users == nil {
		return ""
	}
	u, err := s.users.UserByID(ctx, userID)
	if err != nil {
		return ""
	}
	return u.DisplayName
}

func (s *Service) fileProjectDTO(ctx context.Context, p store.FileProject, callerRole string) (FileProjectDTO, error) {
	members, err := s.fileProjects.FileProjectMembers(ctx, p.ID)
	if err != nil {
		return FileProjectDTO{}, err
	}
	dto := FileProjectDTO{ID: p.ID, Name: p.Name, Role: callerRole, Members: make([]FileProjectMemberDTO, 0, len(members))}
	if callerRole == FileProjectRoleOwner {
		dto.StorageServerID = p.StorageServerID
	}
	for _, m := range members {
		dto.Members = append(dto.Members, FileProjectMemberDTO{UserID: m.UserID, Name: s.userName(ctx, m.UserID), Role: m.Role, JoinedAt: m.JoinedAt})
	}
	return dto, nil
}

// nameTaken reports whether userID already owns another live project called name.
func (s *Service) nameTaken(ctx context.Context, userID, name, exceptID string) (bool, error) {
	mine, err := s.fileProjects.FileProjectsOfUser(ctx, userID)
	if err != nil {
		return false, err
	}
	for _, p := range mine {
		if p.OwnerUserID == userID && p.ID != exceptID && p.Name == name {
			return true, nil
		}
	}
	return false, nil
}

// CreateFileProject creates a project owned by the user; names are unique per owner.
func (s *Service) CreateFileProject(ctx context.Context, userID, name string) (FileProjectDTO, error) {
	if err := s.projectsReady(ctx); err != nil {
		return FileProjectDTO{}, err
	}
	name, err := cleanFileProjectName(name)
	if err != nil {
		return FileProjectDTO{}, err
	}
	idHex, err := compactRandomHexWithError(16)
	if err != nil {
		return FileProjectDTO{}, err
	}
	s.fileProjectMu.Lock()
	defer s.fileProjectMu.Unlock()
	if taken, err := s.nameTaken(ctx, userID, name, ""); err != nil {
		return FileProjectDTO{}, err
	} else if taken {
		return FileProjectDTO{}, ErrFileProjectNameTaken
	}
	now := s.clock().UTC()
	p := store.FileProject{ID: "fpr_" + idHex, Name: name, OwnerUserID: userID, CreatedAt: now, UpdatedAt: now}
	owner := store.FileProjectMember{ProjectID: p.ID, UserID: userID, Role: FileProjectRoleOwner, JoinedAt: now}
	if err := s.fileProjects.CreateFileProject(ctx, p, owner); err != nil {
		return FileProjectDTO{}, err
	}
	return s.fileProjectDTO(ctx, p, FileProjectRoleOwner)
}

// ListFileProjects lists the live projects the user is a member of, by name.
func (s *Service) ListFileProjects(ctx context.Context, userID string) ([]FileProjectDTO, error) {
	if err := s.projectsReady(ctx); err != nil {
		return nil, err
	}
	projects, err := s.fileProjects.FileProjectsOfUser(ctx, userID)
	if err != nil {
		return nil, err
	}
	out := make([]FileProjectDTO, 0, len(projects))
	for _, p := range projects {
		role, err := s.fileProjects.FileProjectRole(ctx, p.ID, userID)
		if err != nil {
			return nil, err
		}
		dto, err := s.fileProjectDTO(ctx, p, role)
		if err != nil {
			return nil, err
		}
		out = append(out, dto)
	}
	return out, nil
}

// GetFileProject returns one project to a member.
func (s *Service) GetFileProject(ctx context.Context, userID, id string) (FileProjectDTO, error) {
	if err := s.projectsReady(ctx); err != nil {
		return FileProjectDTO{}, err
	}
	p, role, err := s.memberProject(ctx, userID, id)
	if err != nil {
		return FileProjectDTO{}, err
	}
	return s.fileProjectDTO(ctx, p, role)
}

// RenameFileProject renames a project (owner only).
func (s *Service) RenameFileProject(ctx context.Context, userID, id, name string) (FileProjectDTO, error) {
	if err := s.projectsReady(ctx); err != nil {
		return FileProjectDTO{}, err
	}
	p, err := s.ownedProject(ctx, userID, id)
	if err != nil {
		return FileProjectDTO{}, err
	}
	name, err = cleanFileProjectName(name)
	if err != nil {
		return FileProjectDTO{}, err
	}
	s.fileProjectMu.Lock()
	defer s.fileProjectMu.Unlock()
	if taken, err := s.nameTaken(ctx, userID, name, p.ID); err != nil {
		return FileProjectDTO{}, err
	} else if taken {
		return FileProjectDTO{}, ErrFileProjectNameTaken
	}
	if err := s.fileProjects.RenameFileProject(ctx, p.ID, name, s.clock().UTC()); err != nil {
		if errors.Is(err, storeerr.ErrNotFound) {
			return FileProjectDTO{}, ErrFileProjectNotFound
		}
		return FileProjectDTO{}, err
	}
	p.Name = name
	return s.fileProjectDTO(ctx, p, FileProjectRoleOwner)
}

// SetFileProjectStorageServer records the storage server new areas of the
// project are placed on (owner only; "" clears the choice). The server must pass
// the same checks as the default placement server, else
// ErrFilesDefaultServerNotAllowed. Areas that exist keep their server.
func (s *Service) SetFileProjectStorageServer(ctx context.Context, userID, id, serverID string) (FileProjectDTO, error) {
	if err := s.projectsReady(ctx); err != nil {
		return FileProjectDTO{}, err
	}
	p, err := s.ownedProject(ctx, userID, id)
	if err != nil {
		return FileProjectDTO{}, err
	}
	if serverID != "" {
		if _, err := s.placementServer(ctx, FilesSettings{DefaultServerID: serverID}); err != nil {
			if errors.Is(err, ErrFilesNoStorageServer) {
				return FileProjectDTO{}, ErrFilesDefaultServerNotAllowed
			}
			return FileProjectDTO{}, err
		}
	}
	if err := s.fileProjects.SetFileProjectStorageServer(ctx, p.ID, serverID, s.clock().UTC()); err != nil {
		if errors.Is(err, storeerr.ErrNotFound) {
			return FileProjectDTO{}, ErrFileProjectNotFound
		}
		return FileProjectDTO{}, err
	}
	p.StorageServerID = serverID
	return s.fileProjectDTO(ctx, p, FileProjectRoleOwner)
}

// FileProjectStorageServers lists the servers project id may be placed on: the
// ones that pass the placement checks, by name, with no further detail. Only
// the project's owner -- the one who may choose -- gets the list; a member is
// ErrFileProjectForbidden, anyone else ErrFileProjectNotFound.
func (s *Service) FileProjectStorageServers(ctx context.Context, userID, id string) ([]FileProjectServerDTO, error) {
	if err := s.projectsReady(ctx); err != nil {
		return nil, err
	}
	if _, err := s.ownedProject(ctx, userID, id); err != nil {
		return nil, err
	}
	out := []FileProjectServerDTO{}
	if s.routes == nil {
		return out, nil
	}
	servers, err := s.routes.AIServers(ctx)
	if err != nil {
		return nil, err
	}
	for _, srv := range servers {
		if srv.HasRole(routing.ServerRoleStorage) && srv.FilesAllowed && s.agentHas(srv.ID, AgentFeatureAreaStore) {
			out = append(out, FileProjectServerDTO{ID: srv.ID, Name: srv.Name})
		}
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Name == out[j].Name {
			return out[i].ID < out[j].ID
		}
		return out[i].Name < out[j].Name
	})
	return out, nil
}

// DeleteFileProject soft-deletes a project (owner only). Its areas become orphans
// the files sweep removes; every member's sessions in it are ended.
func (s *Service) DeleteFileProject(ctx context.Context, userID, id string) error {
	if err := s.projectsReady(ctx); err != nil {
		return err
	}
	p, err := s.ownedProject(ctx, userID, id)
	if err != nil {
		return err
	}
	return s.softDeleteProject(ctx, p.ID)
}

// softDeleteProject hides the project and tells the hook about every member.
func (s *Service) softDeleteProject(ctx context.Context, id string) error {
	members, err := s.fileProjects.FileProjectMembers(ctx, id)
	if err != nil {
		return err
	}
	if err := s.fileProjects.SoftDeleteFileProject(ctx, id, s.clock().UTC()); err != nil {
		if errors.Is(err, storeerr.ErrNotFound) {
			return ErrFileProjectNotFound
		}
		return err
	}
	ids := make([]string, 0, len(members))
	for _, m := range members {
		ids = append(ids, m.UserID)
	}
	s.memberRemoved(ctx, id, ids...)
	return nil
}

// activeUsers maps the ids of the active users to their display names.
func (s *Service) activeUsers(ctx context.Context) (map[string]string, error) {
	if s.users == nil {
		return map[string]string{}, nil
	}
	all, err := s.users.ListUsers(ctx)
	if err != nil {
		return nil, err
	}
	out := make(map[string]string, len(all))
	for _, u := range all {
		if u.Status == store.UserStatusActive {
			name := u.DisplayName
			if name == "" {
				name = u.ID
			}
			out[u.ID] = name
		}
	}
	return out, nil
}

// candidateIDs is the set of users who share an active user-group membership or
// a live project with userID, without userID. A user who was only invited to a
// group does not count.
func (s *Service) candidateIDs(ctx context.Context, userID string) (map[string]struct{}, error) {
	out := map[string]struct{}{}
	if s.groups != nil {
		if err := s.addGroupPeers(ctx, userID, out); err != nil {
			return nil, err
		}
	}
	projects, err := s.fileProjects.FileProjectsOfUser(ctx, userID)
	if err != nil {
		return nil, err
	}
	for _, p := range projects {
		members, err := s.fileProjects.FileProjectMembers(ctx, p.ID)
		if err != nil {
			return nil, err
		}
		for _, m := range members {
			out[m.UserID] = struct{}{}
		}
	}
	delete(out, userID)
	return out, nil
}

// addGroupPeers adds to out the active members of every user group userID
// is an active member of.
func (s *Service) addGroupPeers(ctx context.Context, userID string, out map[string]struct{}) error {
	mine, err := s.groups.UserGroupsForUser(ctx, userID, store.GroupTierUser, store.GroupStateMember)
	if err != nil {
		return err
	}
	for _, g := range mine {
		members, err := s.groups.UserGroupMembers(ctx, g.ID)
		if err != nil {
			return err
		}
		for _, m := range members {
			if m.State == store.GroupStateMember {
				out[m.UserID] = struct{}{}
			}
		}
	}
	return nil
}

// memberAddCandidates is candidateIDs minus the project's members, as id -> name
// for the active users among them.
func (s *Service) memberAddCandidates(ctx context.Context, userID, projectID string) (map[string]string, error) {
	ids, err := s.candidateIDs(ctx, userID)
	if err != nil {
		return nil, err
	}
	members, err := s.fileProjects.FileProjectMembers(ctx, projectID)
	if err != nil {
		return nil, err
	}
	for _, m := range members {
		delete(ids, m.UserID)
	}
	active, err := s.activeUsers(ctx)
	if err != nil {
		return nil, err
	}
	out := map[string]string{}
	for id := range ids {
		if name, ok := active[id]; ok {
			out[id] = name
		}
	}
	return out, nil
}

// FileProjectCandidates lists, for the owner, the users that can be added to the
// project at once: those who share an active user group or a live project with
// the caller and are no member yet. query is a case-insensitive part of the
// display name. At most 20 are returned, by name; the answer carries names only.
func (s *Service) FileProjectCandidates(ctx context.Context, userID, id, query string) ([]FileProjectUserRefDTO, error) {
	if err := s.projectsReady(ctx); err != nil {
		return nil, err
	}
	if _, err := s.ownedProject(ctx, userID, id); err != nil {
		return nil, err
	}
	names, err := s.memberAddCandidates(ctx, userID, id)
	if err != nil {
		return nil, err
	}
	needle := strings.ToLower(strings.TrimSpace(query))
	out := []FileProjectUserRefDTO{}
	for uid, name := range names {
		if needle == "" || strings.Contains(strings.ToLower(name), needle) {
			out = append(out, FileProjectUserRefDTO{ID: uid, Name: name})
		}
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Name == out[j].Name {
			return out[i].ID < out[j].ID
		}
		return out[i].Name < out[j].Name
	})
	if len(out) > maxFileProjectCandidates {
		out = out[:maxFileProjectCandidates]
	}
	return out, nil
}

// AddFileProjectMember adds a user at once (owner only). The user must be in the
// caller's candidate set now; anyone else, an unknown id included, is
// ErrFileProjectUserNotFound.
func (s *Service) AddFileProjectMember(ctx context.Context, userID, id, memberUserID, role string) (FileProjectDTO, error) {
	if err := s.projectsReady(ctx); err != nil {
		return FileProjectDTO{}, err
	}
	// The owner check runs under the lock, so an owner who leaves (or is
	// handed over) at the same time cannot act on the project afterwards.
	s.fileProjectMu.Lock()
	defer s.fileProjectMu.Unlock()
	p, err := s.ownedProject(ctx, userID, id)
	if err != nil {
		return FileProjectDTO{}, err
	}
	if !validFileProjectRole(role) {
		return FileProjectDTO{}, ErrFileProjectRoleInvalid
	}
	if existing, err := s.fileProjects.FileProjectRole(ctx, p.ID, memberUserID); err != nil {
		return FileProjectDTO{}, err
	} else if existing != "" {
		return FileProjectDTO{}, ErrFileProjectAlreadyMember
	}
	names, err := s.memberAddCandidates(ctx, userID, p.ID)
	if err != nil {
		return FileProjectDTO{}, err
	}
	if _, ok := names[memberUserID]; !ok {
		return FileProjectDTO{}, ErrFileProjectUserNotFound
	}
	m := store.FileProjectMember{ProjectID: p.ID, UserID: memberUserID, Role: role, JoinedAt: s.clock().UTC()}
	if err := s.fileProjects.SetFileProjectMember(ctx, m); err != nil {
		if errors.Is(err, storeerr.ErrNotFound) {
			return FileProjectDTO{}, ErrFileProjectUserNotFound
		}
		return FileProjectDTO{}, err
	}
	return s.fileProjectDTO(ctx, p, FileProjectRoleOwner)
}

// SetFileProjectMemberRole changes a member's role to writer or reader (owner
// only). The owner cannot demote themself: a project always has its owner.
func (s *Service) SetFileProjectMemberRole(ctx context.Context, userID, id, memberID, role string) (FileProjectDTO, error) {
	if err := s.projectsReady(ctx); err != nil {
		return FileProjectDTO{}, err
	}
	// The owner check runs under the lock, so an owner who leaves (or is
	// handed over) at the same time cannot act on the project afterwards.
	s.fileProjectMu.Lock()
	defer s.fileProjectMu.Unlock()
	p, err := s.ownedProject(ctx, userID, id)
	if err != nil {
		return FileProjectDTO{}, err
	}
	if !validFileProjectRole(role) {
		return FileProjectDTO{}, ErrFileProjectRoleInvalid
	}
	current, err := s.fileProjects.FileProjectRole(ctx, p.ID, memberID)
	if err != nil {
		return FileProjectDTO{}, err
	}
	switch current {
	case "":
		return FileProjectDTO{}, ErrFileProjectMemberNotFound
	case FileProjectRoleOwner:
		return FileProjectDTO{}, ErrFileProjectLastOwner
	}
	m := store.FileProjectMember{ProjectID: p.ID, UserID: memberID, Role: role, JoinedAt: s.clock().UTC()}
	if err := s.fileProjects.SetFileProjectMember(ctx, m); err != nil {
		return FileProjectDTO{}, err
	}
	if current != role {
		s.memberChanged(ctx, p.ID, routing.AgentEndRoleChanged, memberID)
	}
	return s.fileProjectDTO(ctx, p, FileProjectRoleOwner)
}

// RemoveFileProjectMember removes a member (owner only) or lets a member leave.
// When the owner leaves, the longest-standing writer (earliest join, then user
// id) becomes owner; with no writer the project is soft-deleted.
func (s *Service) RemoveFileProjectMember(ctx context.Context, userID, id, memberID string) error {
	if err := s.projectsReady(ctx); err != nil {
		return err
	}
	s.fileProjectMu.Lock()
	removed, heir, err := s.removeMemberChecked(ctx, userID, id, memberID)
	s.fileProjectMu.Unlock()
	if err != nil {
		return err
	}
	s.memberRemoved(ctx, id, removed...)
	if heir != "" {
		s.memberChanged(ctx, id, routing.AgentEndRoleChanged, heir)
	}
	return nil
}

// removeMemberChecked is RemoveFileProjectMember's check and removal; the
// caller holds fileProjectMu, so the caller's role cannot change in between.
func (s *Service) removeMemberChecked(ctx context.Context, userID, id, memberID string) ([]string, string, error) {
	p, role, err := s.memberProject(ctx, userID, id)
	if err != nil {
		return nil, "", err
	}
	if memberID != userID && role != FileProjectRoleOwner {
		return nil, "", ErrFileProjectForbidden
	}
	return s.removeMemberLocked(ctx, p, memberID)
}

// HandOverFileProjectsOf runs the owner-leaves succession of
// RemoveFileProjectMember for every live project userID owns (spec §6.7): an
// admin disabled the user, so the longest-standing writer takes each project
// over, or a project without a writer is soft-deleted. The user leaves those
// projects for good: enabling the user again restores no ownership. A failure
// on one project does not stop the others; the errors come back joined.
func (s *Service) HandOverFileProjectsOf(ctx context.Context, userID string) error {
	if s.fileProjects == nil || userID == "" {
		return nil
	}
	projects, err := s.fileProjects.FileProjectsOfUser(ctx, userID)
	if err != nil {
		return err
	}
	var errs []error
	for _, p := range projects {
		if p.OwnerUserID != userID {
			continue
		}
		s.fileProjectMu.Lock()
		removed, heir, err := s.removeMemberLocked(ctx, p, userID)
		s.fileProjectMu.Unlock()
		if err != nil {
			errs = append(errs, err)
			continue
		}
		s.memberRemoved(ctx, p.ID, removed...)
		if heir != "" {
			s.memberChanged(ctx, p.ID, routing.AgentEndRoleChanged, heir)
		}
	}
	return errors.Join(errs...)
}

// removeMemberLocked does the removal and returns the users whose access ended
// and the writer who became owner ("" when none did).
func (s *Service) removeMemberLocked(ctx context.Context, p store.FileProject, memberID string) ([]string, string, error) {
	members, err := s.fileProjects.FileProjectMembers(ctx, p.ID)
	if err != nil {
		return nil, "", err
	}
	target, heir := memberAndHeir(members, memberID)
	if target == nil {
		return nil, "", ErrFileProjectMemberNotFound
	}
	if target.Role != FileProjectRoleOwner {
		return []string{memberID}, "", s.dropMember(ctx, p.ID, memberID)
	}
	if heir == nil {
		// Nobody can take the project over: it goes, and with it every member's access.
		ids := make([]string, 0, len(members))
		for _, m := range members {
			ids = append(ids, m.UserID)
		}
		if err := s.fileProjects.SoftDeleteFileProject(ctx, p.ID, s.clock().UTC()); err != nil {
			if errors.Is(err, storeerr.ErrNotFound) {
				return nil, "", ErrFileProjectNotFound
			}
			return nil, "", err
		}
		return ids, "", nil
	}
	if err := s.fileProjects.SetFileProjectOwner(ctx, p.ID, heir.UserID); err != nil {
		return nil, "", err
	}
	return []string{memberID}, heir.UserID, s.dropMember(ctx, p.ID, memberID)
}

// memberAndHeir finds memberID among members and the heir of an owner: the
// longest-standing writer (members are ordered by join time then id).
func memberAndHeir(members []store.FileProjectMember, memberID string) (target, heir *store.FileProjectMember) {
	for i := range members {
		switch {
		case members[i].UserID == memberID:
			target = &members[i]
		case members[i].Role == FileProjectRoleWriter && heir == nil:
			heir = &members[i]
		}
	}
	return target, heir
}

func (s *Service) dropMember(ctx context.Context, projectID, userID string) error {
	if err := s.fileProjects.RemoveFileProjectMember(ctx, projectID, userID); err != nil && !errors.Is(err, storeerr.ErrNotFound) {
		return err
	}
	return nil
}
