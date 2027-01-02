// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package acphub

import (
	"context"
	"errors"
	"op-ai-gateway/internal/routing"
	"op-ai-gateway/internal/storeerr"
	"time"
)

// areaHold is an ended session whose area keys outlive its end: where its instance ran,
// since when the keys are held, and whether its stop is confirmed (then only the revoke
// is left to retry).
type areaHold struct {
	containerID, instanceKey string
	since                    time.Time
	stopped                  bool
}

func (h *Hub) setAreaHold(id string, hold areaHold) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.areaHolds[id] = hold
}

func (h *Hub) areaHoldOf(id string) (areaHold, bool) {
	h.mu.Lock()
	defer h.mu.Unlock()
	hold, ok := h.areaHolds[id]
	return hold, ok
}

func (h *Hub) isLive(id string) bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.sessions[id] != nil
}

// keepAreaHolds forgets the holds of sessions that hold no keys any more.
func (h *Hub) keepAreaHolds(ids []string) {
	keep := make(map[string]bool, len(ids))
	for _, id := range ids {
		keep[id] = true
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	for id := range h.areaHolds {
		if !keep[id] {
			delete(h.areaHolds, id)
		}
	}
}

// goSweepAreaKeys runs sweepAreaKeys in the background, unless the last one still runs.
func (h *Hub) goSweepAreaKeys(ctx context.Context) {
	if h.d.RevokeAreas == nil || h.d.AreaKeySessions == nil || !h.areaSweeping.CompareAndSwap(false, true) {
		return
	}
	go func() {
		defer h.areaSweeping.Store(false)
		h.sweepAreaKeys(ctx)
	}()
}

// sweepAreaKeys revokes the area keys that outlived their session: for every session that
// still holds keys and is not live here, it retries the instance stop and revokes the keys
// after a confirmed one, or without one once areaRevokeDeadline has passed since the
// session's end (the ServerAgent deletes the working copies after its grace period
// anyway). A session this process does not know (a gateway restart) is read from the
// store; one that is not terminal (ended or failed) is left alone (its recovery owns it).
func (h *Hub) sweepAreaKeys(ctx context.Context) {
	d := h.d
	if d.RevokeAreas == nil || d.AreaKeySessions == nil {
		return
	}
	ids, err := d.AreaKeySessions(ctx)
	if err != nil {
		h.log.Error("acphub: list the sessions holding area keys", "err", err)
		return
	}
	h.keepAreaHolds(ids)
	for _, id := range ids {
		if ctx.Err() != nil {
			return
		}
		if h.isLive(id) {
			continue
		}
		hold, ok := h.areaHoldOf(id)
		if !ok {
			if hold, ok = h.holdFromStore(ctx, id); !ok {
				continue
			}
		}
		h.settleAreaHold(ctx, id, hold)
	}
}

// settleAreaHold retries the stop of an unconfirmed hold and revokes the keys when the
// stop is confirmed or the deadline has passed; otherwise the hold is kept.
func (h *Hub) settleAreaHold(ctx context.Context, id string, hold areaHold) {
	d := h.d
	if !hold.stopped && hold.containerID != "" && hold.instanceKey != "" {
		sctx, cancel := context.WithTimeout(ctx, instanceStopTimeout)
		_, err := d.Relay.StopInstance(sctx, hold.containerID, hold.instanceKey)
		cancel()
		hold.stopped = err == nil
	}
	late := d.Now().Sub(hold.since) >= areaRevokeDeadline
	if !hold.stopped && !late {
		h.setAreaHold(id, hold)
		return
	}
	rctx, cancel := context.WithTimeout(ctx, teardownTimeout)
	defer cancel()
	if err := d.RevokeAreas(rctx, id); err != nil {
		h.log.Error("acphub: revoke area keys", "session", id, "err", err)
		h.setAreaHold(id, hold)
		return
	}
	if !hold.stopped {
		h.log.Warn("acphub: area keys revoked at the deadline without a confirmed instance stop", "session", id)
	}
	h.mu.Lock()
	delete(h.areaHolds, id)
	h.mu.Unlock()
}

// holdFromStore builds the hold of a session this process holds none for: an ended or
// failed session's instance and end time from its row, a session whose row is gone with no
// instance to stop (its deadline starts now). false: the session is still active, or the
// store could not be read.
func (h *Hub) holdFromStore(ctx context.Context, id string) (areaHold, bool) {
	d := h.d
	now := d.Now()
	row, err := d.Store.AgentSessionByID(ctx, id)
	switch {
	case errors.Is(err, storeerr.ErrNotFound):
		hold := areaHold{since: now}
		h.setAreaHold(id, hold)
		return hold, true
	case err != nil:
		h.log.Error("acphub: read a session holding area keys", "session", id, "err", err)
		return areaHold{}, false
	case row.State != routing.AgentStateEnded && row.State != routing.AgentStateFailed:
		// A failed start may have minted keys before it failed: both
		// terminal states are settled; anything else is still live.
		return areaHold{}, false
	}
	hold := areaHold{instanceKey: row.InstanceKey, since: now, stopped: row.InstanceKey == ""}
	if row.EndedAt != nil {
		hold.since = *row.EndedAt
	}
	if tpl, err := d.Store.AgentTemplateByID(ctx, row.TemplateID); err == nil {
		hold.containerID = tpl.ContainerID
	}
	return hold, true
}
