// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package portal

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"log/slog"
	"net/mail"
	"op-ai-gateway/internal/store"
	"op-ai-gateway/internal/storeerr"
	"strings"
	"time"
)

// Invitations to a file project by e-mail. The answer to an invite is identical
// whether or not a user has that address: a row is stored for every valid
// address and the mail goes out afterwards, from a goroutine, only when an
// active user has it. Nothing the caller can see or time depends on that.
const (
	// FileProjectInviteTTL is how long an invite can be accepted.
	FileProjectInviteTTL = 7 * 24 * time.Hour
	// FileProjectInviteLimit is the number of invites one user may create per
	// FileProjectInviteWindow, across all projects.
	FileProjectInviteLimit  = 20
	FileProjectInviteWindow = time.Hour

	maxFileProjectEmailLen = 254
	// fileProjectInviteSendTimeout bounds one mail send.
	fileProjectInviteSendTimeout = 30 * time.Second
)

var (
	ErrFileProjectEmailInvalid      = errors.New("file_projects.email_invalid")
	ErrFileProjectMailUnavailable   = errors.New("file_projects.mail_unavailable")
	ErrFileProjectInviteRateLimited = errors.New("file_projects.invite_rate_limited")
	ErrFileProjectInviteNotFound    = errors.New("file_projects.invite_not_found")
)

// FileProjectInviteDTO is one pending invite.
type FileProjectInviteDTO struct {
	ID        string    `json:"id"`
	Email     string    `json:"email"`
	Role      string    `json:"role"`
	ExpiresAt time.Time `json:"expires_at"`
}

// FileProjectInviteMail is what a project-invite mail needs: the recipient, the
// recipient's language, the inviter's and project's names, and the one-time
// token the link carries.
type FileProjectInviteMail struct {
	To          string
	Language    string
	InviterName string
	ProjectName string
	Token       string
}

// FileProjectInviteSender sends one project-invite mail.
type FileProjectInviteSender func(ctx context.Context, msg FileProjectInviteMail) error

// SetFileProjectInviteSender sets the sender project invites are mailed with
// (the gateway builds the portal link and the message). nil: mail unavailable.
func (s *Service) SetFileProjectInviteSender(fn FileProjectInviteSender) {
	s.fileProjectInviteSender = fn
}

// WaitFileProjectInviteSends blocks until every invite mail started so far has
// been handed to the sender. Tests use it to observe the asynchronous send.
func (s *Service) WaitFileProjectInviteSends() { s.fileProjectInviteWG.Wait() }

func hashInviteToken(token string) string {
	sum := sha256.Sum256([]byte(token))
	return hex.EncodeToString(sum[:])
}

// parseInviteEmail accepts one bare, syntactically valid address and returns its
// lower-cased form.
func parseInviteEmail(raw string) (string, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" || len(raw) > maxFileProjectEmailLen {
		return "", ErrFileProjectEmailInvalid
	}
	addr, err := mail.ParseAddress(raw)
	if err != nil || addr.Address != raw || addr.Name != "" {
		return "", ErrFileProjectEmailInvalid
	}
	return strings.ToLower(raw), nil
}

// mailAvailable reports whether invites can be mailed: a sender is wired and the
// saved SMTP settings are enabled. It says nothing about any user.
func (s *Service) mailAvailable(ctx context.Context) bool {
	if s.fileProjectInviteSender == nil {
		return false
	}
	cfg, err := s.SMTPRuntimeConfig(ctx)
	return err == nil && cfg.Enabled
}

// InviteToFileProject stores an invite for the address and answers with it; the
// answer is the same for an address of a user and for any other (owner only).
func (s *Service) InviteToFileProject(ctx context.Context, userID, id, email, role string) (FileProjectInviteDTO, error) {
	if err := s.projectsReady(ctx); err != nil {
		return FileProjectInviteDTO{}, err
	}
	// The owner check runs under the lock, so an owner who leaves at the same
	// time cannot invite afterwards.
	s.fileProjectMu.Lock()
	defer s.fileProjectMu.Unlock()
	p, err := s.ownedProject(ctx, userID, id)
	if err != nil {
		return FileProjectInviteDTO{}, err
	}
	norm, err := parseInviteEmail(email)
	if err != nil {
		return FileProjectInviteDTO{}, err
	}
	if !validFileProjectRole(role) {
		return FileProjectInviteDTO{}, ErrFileProjectRoleInvalid
	}
	if !s.mailAvailable(ctx) {
		return FileProjectInviteDTO{}, ErrFileProjectMailUnavailable
	}
	now := s.clock().UTC()
	if !s.takeInviteSlot(userID, now) {
		return FileProjectInviteDTO{}, ErrFileProjectInviteRateLimited
	}
	idHex, err := compactRandomHexWithError(16)
	if err != nil {
		return FileProjectInviteDTO{}, err
	}
	raw := make([]byte, 32)
	if _, err := rand.Read(raw); err != nil {
		return FileProjectInviteDTO{}, err
	}
	token := hex.EncodeToString(raw)
	hash := hashInviteToken(token)
	inv := store.FileProjectInvite{
		ID: "fpi_" + idHex, ProjectID: p.ID, EmailNorm: norm, Role: role, TokenSHA256: hash,
		InvitedBy: userID, CreatedAt: now, ExpiresAt: now.Add(FileProjectInviteTTL),
	}
	if err := s.fileProjects.UpsertFileProjectInvite(ctx, inv); err != nil {
		if errors.Is(err, storeerr.ErrNotFound) {
			return FileProjectInviteDTO{}, ErrFileProjectNotFound
		}
		return FileProjectInviteDTO{}, err
	}
	// A replaced invite keeps its id, so the stored row is the answer.
	stored, err := s.fileProjects.FileProjectInviteByTokenHash(ctx, hash)
	if err != nil {
		return FileProjectInviteDTO{}, err
	}
	s.mailInviteLater(ctx, userID, p.Name, norm, token)
	return inviteDTO(stored), nil
}

// takeInviteSlot counts one invite attempt of userID in a sliding hour and
// reports false when the limit is used up. Every accepted invite request counts
// once, whatever happens to its row (a re-invite of one address, an invite that
// is revoked afterwards) and whether or not a mail goes out, so the limit bounds
// the mails and says nothing about which addresses belong to users. The window
// lives in memory (the gateway runs as one replica): a restart resets it. The
// caller holds fileProjectMu.
func (s *Service) takeInviteSlot(userID string, now time.Time) bool {
	if s.fileProjectInviteAttempts == nil {
		s.fileProjectInviteAttempts = map[string][]time.Time{}
	}
	cutoff := now.Add(-FileProjectInviteWindow)
	kept := s.fileProjectInviteAttempts[userID][:0]
	for _, at := range s.fileProjectInviteAttempts[userID] {
		if at.After(cutoff) {
			kept = append(kept, at)
		}
	}
	if len(kept) >= FileProjectInviteLimit {
		s.fileProjectInviteAttempts[userID] = kept
		return false
	}
	s.fileProjectInviteAttempts[userID] = append(kept, now)
	return true
}

// mailInviteLater looks the address up and mails the invite from a goroutine, so
// the caller's answer is already out before anything depends on the address.
func (s *Service) mailInviteLater(ctx context.Context, inviterID, projectName, norm, token string) {
	sender := s.fileProjectInviteSender
	bg := context.WithoutCancel(ctx)
	inviter := s.userName(ctx, inviterID)
	s.fileProjectInviteWG.Add(1)
	go func() {
		defer s.fileProjectInviteWG.Done()
		ctx, cancel := context.WithTimeout(bg, fileProjectInviteSendTimeout)
		defer cancel()
		user, ok := s.activeUserByEmail(ctx, norm)
		if !ok {
			return
		}
		msg := FileProjectInviteMail{To: user.Email, Language: user.PreferredLanguage, InviterName: inviter, ProjectName: projectName, Token: token}
		if err := sender(ctx, msg); err != nil {
			// The error text may carry the address, so it is not logged.
			slog.Warn("file project invite mail failed")
		}
	}()
}

// activeUserByEmail finds the active user with the address, case-insensitively.
func (s *Service) activeUserByEmail(ctx context.Context, norm string) (store.User, bool) {
	if s.users == nil {
		return store.User{}, false
	}
	all, err := s.users.ListUsers(ctx)
	if err != nil {
		return store.User{}, false
	}
	for _, u := range all {
		if u.Status == store.UserStatusActive && strings.ToLower(strings.TrimSpace(u.Email)) == norm {
			return u, true
		}
	}
	return store.User{}, false
}

func inviteDTO(inv store.FileProjectInvite) FileProjectInviteDTO {
	return FileProjectInviteDTO{ID: inv.ID, Email: inv.EmailNorm, Role: inv.Role, ExpiresAt: inv.ExpiresAt}
}

// ListFileProjectInvites lists the project's pending invites, the ones for
// addresses without a user included (owner only).
func (s *Service) ListFileProjectInvites(ctx context.Context, userID, id string) ([]FileProjectInviteDTO, error) {
	if err := s.projectsReady(ctx); err != nil {
		return nil, err
	}
	p, err := s.ownedProject(ctx, userID, id)
	if err != nil {
		return nil, err
	}
	invites, err := s.fileProjects.FileProjectInvites(ctx, p.ID)
	if err != nil {
		return nil, err
	}
	now := s.clock().UTC()
	out := []FileProjectInviteDTO{}
	for _, inv := range invites {
		if !now.After(inv.ExpiresAt) {
			out = append(out, inviteDTO(inv))
		}
	}
	return out, nil
}

// RevokeFileProjectInvite deletes a pending invite of the project (owner only).
func (s *Service) RevokeFileProjectInvite(ctx context.Context, userID, id, inviteID string) error {
	if err := s.projectsReady(ctx); err != nil {
		return err
	}
	p, err := s.ownedProject(ctx, userID, id)
	if err != nil {
		return err
	}
	invites, err := s.fileProjects.FileProjectInvites(ctx, p.ID)
	if err != nil {
		return err
	}
	for _, inv := range invites {
		if inv.ID == inviteID {
			if err := s.fileProjects.DeleteFileProjectInvite(ctx, inv.ID); err != nil && !errors.Is(err, storeerr.ErrNotFound) {
				return err
			}
			return nil
		}
	}
	return ErrFileProjectInviteNotFound
}

// acceptableInvite reads the invite of token for userID, with fileProjectMu
// held: an unexpired one (now is the time checked against) for the active
// user's own address. Every other case is ErrFileProjectInviteNotFound.
func (s *Service) acceptableInvite(ctx context.Context, userID, token string) (store.FileProjectInvite, time.Time, error) {
	inv, err := s.fileProjects.FileProjectInviteByTokenHash(ctx, hashInviteToken(strings.TrimSpace(token)))
	if err != nil {
		if errors.Is(err, storeerr.ErrNotFound) {
			return store.FileProjectInvite{}, time.Time{}, ErrFileProjectInviteNotFound
		}
		return store.FileProjectInvite{}, time.Time{}, err
	}
	now := s.clock().UTC()
	if now.After(inv.ExpiresAt) {
		return store.FileProjectInvite{}, time.Time{}, ErrFileProjectInviteNotFound
	}
	user, err := s.users.UserByID(ctx, userID)
	if err != nil {
		if errors.Is(err, storeerr.ErrNotFound) {
			return store.FileProjectInvite{}, time.Time{}, ErrFileProjectInviteNotFound
		}
		return store.FileProjectInvite{}, time.Time{}, err
	}
	if user.Status != store.UserStatusActive || strings.ToLower(strings.TrimSpace(user.Email)) != inv.EmailNorm {
		return store.FileProjectInvite{}, time.Time{}, ErrFileProjectInviteNotFound
	}
	return inv, now, nil
}

// AcceptFileProjectInvite makes the caller a member under the invited role and
// deletes the invite. The token must be unexpired and unused and the caller's
// own address must be the invited one; every other case is the same
// ErrFileProjectInviteNotFound. A caller who is a member already keeps their role.
func (s *Service) AcceptFileProjectInvite(ctx context.Context, userID, token string) (FileProjectDTO, error) {
	if err := s.projectsReady(ctx); err != nil {
		return FileProjectDTO{}, err
	}
	s.fileProjectMu.Lock()
	defer s.fileProjectMu.Unlock()
	inv, now, err := s.acceptableInvite(ctx, userID, token)
	if err != nil {
		return FileProjectDTO{}, err
	}
	p, err := s.fileProjects.FileProjectByID(ctx, inv.ProjectID)
	if errors.Is(err, storeerr.ErrNotFound) || (err == nil && p.DeletedAt != nil) {
		return FileProjectDTO{}, ErrFileProjectInviteNotFound
	}
	if err != nil {
		return FileProjectDTO{}, err
	}
	role, err := s.fileProjects.FileProjectRole(ctx, p.ID, userID)
	if err != nil {
		return FileProjectDTO{}, err
	}
	if role == "" {
		role = inv.Role
		if err := s.fileProjects.SetFileProjectMember(ctx, store.FileProjectMember{ProjectID: p.ID, UserID: userID, Role: role, JoinedAt: now}); err != nil {
			return FileProjectDTO{}, err
		}
	}
	if err := s.fileProjects.DeleteFileProjectInvite(ctx, inv.ID); err != nil && !errors.Is(err, storeerr.ErrNotFound) {
		return FileProjectDTO{}, err
	}
	return s.fileProjectDTO(ctx, p, role)
}
