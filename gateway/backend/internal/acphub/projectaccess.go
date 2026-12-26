// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package acphub

import (
	"context"
	"sort"
)

// goSweepProjectAccess runs sweepProjectAccess in the background, unless the last one
// still runs.
func (h *Hub) goSweepProjectAccess(ctx context.Context) {
	if h.d.ProjectAccessLost == nil || !h.accessSweeping.CompareAndSwap(false, true) {
		return
	}
	go func() {
		defer h.accessSweeping.Store(false)
		h.sweepProjectAccess(ctx)
	}()
}

// sweepProjectAccess ends, with the reason Deps.ProjectAccessLost names, every live
// session bound to a project chat whose user lost the access its area keys were minted
// with. The member hook normally ends such a session at the change; this sweep is the
// retry when it did not (a failed lookup, a gateway restart in between). Each end is
// queued on the session's goroutine; a session that is ending already keeps its own
// reason. A partial result (some rows could not be decided, the error says which) is
// acted on all the same; the undecided rows are retried by the next sweep.
func (h *Hub) sweepProjectAccess(ctx context.Context) {
	if h.d.ProjectAccessLost == nil {
		return
	}
	// A lookup that failed for some rows still returns the rows that were decided: end
	// those, and report the error.
	lost, err := h.d.ProjectAccessLost(ctx)
	if err != nil {
		h.log.Error("acphub: list the sessions that lost their project access", "err", err)
	}
	ids := make([]string, 0, len(lost))
	for id := range lost {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	for _, id := range ids {
		reason := lost[id]
		if !stoppableReasons[reason] {
			continue
		}
		h.mu.Lock()
		s := h.sessions[id]
		h.mu.Unlock()
		if s == nil {
			continue
		}
		s.post(func() {
			if !s.ending {
				h.log.Info("acphub: end a session whose user lost the project access", "session", id, "reason", reason)
				s.end(reason, "")
			}
		})
	}
}
