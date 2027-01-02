// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package portal

import (
	"context"
	"encoding/json"
	"errors"
	"op-ai-gateway/internal/routing"
	"op-ai-gateway/internal/store"
	"op-ai-gateway/internal/storeerr"
	"strings"
	"time"
)

// fileAreaPurgeWindow is how long a soft-deleted area is kept before its data is
// purged from the storage server.
const fileAreaPurgeWindow = 7 * 24 * time.Hour

// SweepFileAreas hard-deletes the projects soft-deleted at least seven days ago
// (purgeDeletedProjects), soft-deletes the areas whose user, project, chat or
// group is gone (for an agent session's state area: whose session or its chat
// is gone, or whose session ended and holds no area keys any more) and purges
// those soft-deleted at least seven days ago: purge removes the data on the
// storage server, then the row goes and the server's document is pushed. A
// failing purge keeps the row for the next run; the sweep carries on and
// returns the errors joined. The window counts from detection, so it is at most
// one sweep interval late.
//
// The sweep runs only when files are ready (areasReady): the module on, the
// capture key present and the store not volatile. Without the key the chats
// fall back to an empty in-memory store while the area rows stay on SQL, so
// every chat would look gone; and purging needs the key anyway. In that state
// the sweep does nothing.
func (s *Service) SweepFileAreas(ctx context.Context, now time.Time, purge func(ctx context.Context, access AreaAccess) error) error {
	if s.areasReady(ctx) != nil {
		return nil
	}
	var errs []error
	if err := s.purgeDeletedProjects(ctx, now); err != nil {
		errs = append(errs, err)
	}
	areas, err := s.fileAreas.AllFileAreas(ctx)
	if err != nil {
		return errors.Join(append(errs, err)...)
	}
	sw := &areaSweep{}
	for _, a := range areas {
		if a.DeletedAt == nil {
			if err := s.softDeleteIfOrphaned(ctx, &a, now, sw); err != nil {
				errs = append(errs, err)
			}
			continue
		}
		if now.Sub(*a.DeletedAt) < fileAreaPurgeWindow || purge == nil {
			continue
		}
		if err := s.purgeFileArea(ctx, &a, purge); err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

// purgeDeletedProjects hard-deletes every project soft-deleted at least
// fileAreaPurgeWindow before now, with its chat groups (they name no foreign
// key). The store's cascades drop its members, invites and chats, and with
// the chats their agent sessions; the sweep then finds their areas orphaned
// (state areas included). The project's own areas went the soft-delete way
// when the project was soft-deleted.
func (s *Service) purgeDeletedProjects(ctx context.Context, now time.Time) error {
	if s.fileProjects == nil {
		return nil
	}
	gone, err := s.fileProjects.FileProjectsDeletedBefore(ctx, now.Add(-fileAreaPurgeWindow))
	if err != nil {
		return err
	}
	var errs []error
	for _, p := range gone {
		if err := s.deleteProjectGroups(ctx, p.ID); err != nil {
			errs = append(errs, err)
			continue // the next sweep tries again
		}
		if err := s.fileProjects.DeleteFileProject(ctx, p.ID); err != nil && !errors.Is(err, storeerr.ErrNotFound) {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

// deleteProjectGroups deletes the chat groups of project id.
func (s *Service) deleteProjectGroups(ctx context.Context, id string) error {
	if s.chatGroups == nil {
		return nil
	}
	groups, err := s.chatGroups.ChatGroupsByOwner(ctx, AreaOwnerProject, id)
	if err != nil {
		return err
	}
	for _, g := range groups {
		if err := s.chatGroups.DeleteChatGroup(ctx, g.ID); err != nil && !errors.Is(err, storeerr.ErrNotFound) {
			return err
		}
	}
	return nil
}

// areaSweep is what one sweep reads once: the agent sessions that still hold
// area keys (nil until first needed).
type areaSweep struct {
	keyHolders map[string]bool
}

// holdsAreaKeys reports whether agent session id still holds area keys.
func (s *Service) holdsAreaKeys(ctx context.Context, sw *areaSweep, id string) (bool, error) {
	if sw.keyHolders == nil {
		ids, err := s.AgentSessionsWithAreaKeys(ctx)
		if err != nil {
			return false, err
		}
		sw.keyHolders = make(map[string]bool, len(ids))
		for _, sid := range ids {
			sw.keyHolders[sid] = true
		}
	}
	return sw.keyHolders[id], nil
}

// softDeleteIfOrphaned soft-deletes a live area at now when its user, project, chat
// or group is gone. The delete holds only while the area is still live and
// owned by the owner the decision read from the sweep's listing: a state area
// handed over to a resuming session meanwhile (ReassignLiveFileAreaOwner)
// stays, and so does nothing for an area deleted meanwhile; neither is an
// error.
func (s *Service) softDeleteIfOrphaned(ctx context.Context, a *store.FileArea, now time.Time, sw *areaSweep) error {
	orphan, err := s.areaOrphaned(ctx, a.OwnerKind, a.OwnerID, a.Scope, a.ScopeRef, sw)
	if err != nil || !orphan {
		return err
	}
	deleted, err := s.fileAreas.SoftDeleteFileAreaOwnedBy(ctx, a.ID, a.OwnerKind, a.OwnerID, now)
	if err != nil || !deleted {
		return err
	}
	s.workloadVolumeGone(ctx, a)
	return nil
}

// workloadVolumeGone pushes the workload document of the server whose
// container owned a swept volume area: its VolumeAreaIDs no longer list the
// area, and the agent deletes the kept working copy. A container already
// gone left the document anyway.
func (s *Service) workloadVolumeGone(ctx context.Context, a *store.FileArea) {
	if a.OwnerKind != AreaOwnerWorkload || s.routes == nil {
		return
	}
	containerID, _, _ := strings.Cut(a.OwnerID, "/")
	if c, err := s.routes.WorkloadContainer(ctx, containerID); err == nil {
		s.workloadDocumentChanged(c.ServerID)
	}
}

// purgeFileArea purges a soft-deleted area's data from its storage server,
// then deletes its row and pushes the server's document. A failing purge
// keeps the row; a row deleted meanwhile is not an error.
func (s *Service) purgeFileArea(ctx context.Context, a *store.FileArea, purge func(ctx context.Context, access AreaAccess) error) error {
	access, err := s.AreaAccess(ctx, a.ID)
	if err == nil {
		err = purge(ctx, access)
	}
	if err != nil {
		return err
	}
	if err := s.fileAreas.DeleteFileArea(ctx, a.ID); err != nil && !errors.Is(err, storeerr.ErrNotFound) {
		return err
	}
	s.transferDocumentChanged(a.StorageServerID)
	return nil
}

// areaOrphaned reports whether the user or project, chat or group an area
// belongs to is gone; a soft-deleted project is gone. A session's state area
// is orphaned once the session row or its chat is gone (deleting a chat
// deletes its sessions), or the session ended and its area-key hold settled
// (agentSessionGone); a workload volume once its instance is no more
// (workloadVolumeOrphaned). A failed read is an error, never "gone".
func (s *Service) areaOrphaned(ctx context.Context, ownerKind, ownerID, scope, scopeRef string, sw *areaSweep) (bool, error) {
	switch ownerKind {
	case AreaOwnerSession:
		return s.agentSessionGone(ctx, ownerID, sw)
	case AreaOwnerWorkload:
		return s.workloadVolumeOrphaned(ctx, ownerID)
	case AreaOwnerUser:
		if gone, err := s.areaUserGone(ctx, ownerID); gone || err != nil {
			return gone, err
		}
	case AreaOwnerProject:
		if s.fileProjects == nil {
			return false, nil
		}
		p, err := s.fileProjects.FileProjectByID(ctx, ownerID)
		if gone, err := lookupGone(err); gone || err != nil {
			return gone, err
		}
		if p.DeletedAt != nil {
			return true, nil
		}
	default:
		return false, nil
	}
	return s.areaScopeGone(ctx, scope, scopeRef)
}

// areaUserGone reports whether the owning user is gone; without a users
// store nobody is.
func (s *Service) areaUserGone(ctx context.Context, userID string) (bool, error) {
	if s.users == nil {
		return false, nil
	}
	_, err := s.users.UserByID(ctx, userID)
	return lookupGone(err)
}

// areaScopeGone reports whether the chat or group an area is scoped to is
// gone; any other scope is not.
func (s *Service) areaScopeGone(ctx context.Context, scope, scopeRef string) (bool, error) {
	switch scope {
	case AreaScopeChat:
		if s.chats == nil {
			return false, nil
		}
		_, err := s.chats.ChatOwner(ctx, scopeRef)
		return lookupGone(err)
	case AreaScopeGroup:
		if s.chatGroups == nil {
			return false, nil
		}
		_, err := s.chatGroups.ChatGroupByID(ctx, scopeRef)
		return lookupGone(err)
	}
	return false, nil
}

// agentSessionGone reports whether agent session id, or the chat it is bound
// to, is gone -- or whether the session is over for good: terminal (ended or
// failed) with its area-key hold settled, so no instance of it writes its
// state area any more (the keys are revoked only after a confirmed stop, or
// at the deadline). A live or recovering session, and an ended one whose keys
// are still held, keep it. Without a routes or chats store nothing is gone.
func (s *Service) agentSessionGone(ctx context.Context, id string, sw *areaSweep) (bool, error) {
	if s.routes == nil || s.chats == nil {
		return false, nil
	}
	sess, err := s.routes.AgentSessionByID(ctx, id)
	if gone, err := lookupGone(err); gone || err != nil {
		return gone, err
	}
	if sess.ChatID == "" {
		return true, nil
	}
	if sess.State == routing.AgentStateEnded || sess.State == routing.AgentStateFailed {
		if keep, err := s.agentResumeKeepsState(ctx, sess); err != nil || keep {
			return false, err
		}
		held, err := s.holdsAreaKeys(ctx, sw, id)
		if err != nil || !held {
			return !held && err == nil, err
		}
	}
	_, err = s.chats.ChatOwner(ctx, sess.ChatID)
	return lookupGone(err)
}

// agentResumeKeepsState reports whether the chat of the terminal session sess
// still needs its state area for a resume (agent-workloads.md §4.9): the chat binds sess
// itself and sess is a resume source with an agent session to load, or the
// chat already binds the session that resumes sess from its state (the gap
// before the hand-over). A session that is no resume source, or has no agent
// session to load, keeps nothing and its chat is not read; neither does a chat
// that is gone.
func (s *Service) agentResumeKeepsState(ctx context.Context, sess routing.AgentSession) (bool, error) {
	if !agentResumeSource(sess) || sess.ACPSessionID == "" {
		return false, nil
	}
	row, err := s.chats.ChatByID(ctx, sess.ChatID)
	if gone, err := lookupGone(err); gone || err != nil {
		return false, err
	}
	if len(row.Blob) == 0 {
		return false, nil // a chat row without a document binds nothing
	}
	doc, err := s.agentChatDoc(row)
	if err != nil {
		return false, err
	}
	var st ChatRunSettings
	if len(doc.Settings) > 0 {
		_ = json.Unmarshal(doc.Settings, &st) // tolerant: unreadable settings bind nothing
	}
	switch st.AgentSessionID {
	case "":
		return false, nil
	case sess.ID:
		return true, nil
	}
	next, err := s.routes.AgentSessionByID(ctx, st.AgentSessionID)
	if gone, err := lookupGone(err); gone || err != nil {
		return false, err
	}
	return next.ResumedFrom == sess.ID && next.ResumeMode == routing.AgentResumeState, nil
}

// lookupGone maps the error of an owner lookup: not found is gone, any other
// error stays an error.
func lookupGone(err error) (bool, error) {
	if errors.Is(err, storeerr.ErrNotFound) {
		return true, nil
	}
	return false, err
}

// LiveFileAreas lists the areas that are not soft-deleted: the candidates of
// the compaction loop.
func (s *Service) LiveFileAreas(ctx context.Context) ([]store.FileArea, error) {
	if s.fileAreas == nil {
		return nil, nil
	}
	all, err := s.fileAreas.AllFileAreas(ctx)
	if err != nil {
		return nil, err
	}
	live := make([]store.FileArea, 0, len(all))
	for _, a := range all {
		if a.DeletedAt == nil {
			live = append(live, a)
		}
	}
	return live, nil
}

// MarkFileAreaCompacted records when the area's last compaction finished.
func (s *Service) MarkFileAreaCompacted(ctx context.Context, id string, at time.Time) error {
	if s.fileAreas == nil {
		return ErrFilesModuleDisabled
	}
	return s.fileAreas.MarkFileAreaCompacted(ctx, id, at.UTC())
}
