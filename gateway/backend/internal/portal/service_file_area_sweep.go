// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package portal

import (
	"context"
	"errors"
	"op-ai-gateway/internal/store"
	"op-ai-gateway/internal/storeerr"
	"strings"
	"time"
)

// fileAreaPurgeWindow is how long a soft-deleted area is kept before its data is
// purged from the storage server.
const fileAreaPurgeWindow = 7 * 24 * time.Hour

// SweepFileAreas soft-deletes the areas whose user, project, chat or group is gone (for an
// agent session's state area: whose session or its chat is gone) and
// purges those soft-deleted at least seven days ago: purge removes the data on the
// storage server, then the row goes and the server's document is pushed. A failing
// purge keeps the row for the next run; the sweep carries on and returns the
// errors joined. The window counts from detection, so it is at most one sweep
// interval late.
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
	areas, err := s.fileAreas.AllFileAreas(ctx)
	if err != nil {
		return err
	}
	var errs []error
	for _, a := range areas {
		if a.DeletedAt == nil {
			if err := s.softDeleteIfOrphaned(ctx, &a, now); err != nil {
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

// softDeleteIfOrphaned soft-deletes a live area at now when its user, project, chat
// or group is gone. An area deleted meanwhile is not an error.
func (s *Service) softDeleteIfOrphaned(ctx context.Context, a *store.FileArea, now time.Time) error {
	orphan, err := s.areaOrphaned(ctx, a.OwnerKind, a.OwnerID, a.Scope, a.ScopeRef)
	if err != nil || !orphan {
		return err
	}
	if err := s.fileAreas.SoftDeleteFileArea(ctx, a.ID, now); err != nil && !errors.Is(err, storeerr.ErrNotFound) {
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
// deletes its sessions), a workload volume once its instance is no more
// (workloadVolumeOrphaned). A failed read is an error, never "gone".
func (s *Service) areaOrphaned(ctx context.Context, ownerKind, ownerID, scope, scopeRef string) (bool, error) {
	switch ownerKind {
	case AreaOwnerSession:
		return s.agentSessionGone(ctx, ownerID)
	case AreaOwnerWorkload:
		return s.workloadVolumeOrphaned(ctx, ownerID)
	case AreaOwnerUser:
		if s.users != nil {
			_, err := s.users.UserByID(ctx, ownerID)
			if gone, err := lookupGone(err); gone || err != nil {
				return gone, err
			}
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
// to, is gone. Without a routes or chats store nothing is gone.
func (s *Service) agentSessionGone(ctx context.Context, id string) (bool, error) {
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
	_, err = s.chats.ChatOwner(ctx, sess.ChatID)
	return lookupGone(err)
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
