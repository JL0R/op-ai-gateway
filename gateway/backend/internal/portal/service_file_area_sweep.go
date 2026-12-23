// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package portal

import (
	"context"
	"errors"
	"op-ai-gateway/internal/store"
	"op-ai-gateway/internal/storeerr"
	"time"
)

// fileAreaPurgeWindow is how long a soft-deleted area is kept before its data is
// purged from the storage server.
const fileAreaPurgeWindow = 7 * 24 * time.Hour

// SweepFileAreas soft-deletes the areas whose user, chat or group is gone and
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
			orphan, err := s.areaOrphaned(ctx, a.OwnerKind, a.OwnerID, a.Scope, a.ScopeRef)
			if err != nil {
				errs = append(errs, err)
				continue
			}
			if orphan {
				if err := s.fileAreas.SoftDeleteFileArea(ctx, a.ID, now); err != nil && !errors.Is(err, storeerr.ErrNotFound) {
					errs = append(errs, err)
				}
			}
			continue
		}
		if now.Sub(*a.DeletedAt) < fileAreaPurgeWindow || purge == nil {
			continue
		}
		access, err := s.AreaAccess(ctx, a.ID)
		if err == nil {
			err = purge(ctx, access)
		}
		if err != nil {
			errs = append(errs, err)
			continue
		}
		if err := s.fileAreas.DeleteFileArea(ctx, a.ID); err != nil && !errors.Is(err, storeerr.ErrNotFound) {
			errs = append(errs, err)
			continue
		}
		s.transferDocumentChanged(a.StorageServerID)
	}
	return errors.Join(errs...)
}

// areaOrphaned reports whether the user, chat or group an area belongs to is gone.
// A failed read is an error, never "gone".
func (s *Service) areaOrphaned(ctx context.Context, ownerKind, ownerID, scope, scopeRef string) (bool, error) {
	if ownerKind != AreaOwnerUser {
		return false, nil
	}
	if s.users != nil {
		if _, err := s.users.UserByID(ctx, ownerID); errors.Is(err, storeerr.ErrNotFound) {
			return true, nil
		} else if err != nil {
			return false, err
		}
	}
	switch scope {
	case AreaScopeChat:
		if s.chats == nil {
			return false, nil
		}
		if _, err := s.chats.ChatOwner(ctx, scopeRef); errors.Is(err, storeerr.ErrNotFound) {
			return true, nil
		} else if err != nil {
			return false, err
		}
	case AreaScopeGroup:
		if s.chatGroups == nil {
			return false, nil
		}
		if _, err := s.chatGroups.ChatGroupByID(ctx, scopeRef); errors.Is(err, storeerr.ErrNotFound) {
			return true, nil
		} else if err != nil {
			return false, err
		}
	}
	return false, nil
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
