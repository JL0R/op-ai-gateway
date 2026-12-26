// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package gateway

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"log/slog"
	"net/http"
	"op-ai-gateway/internal/apierror"
	"op-ai-gateway/internal/areas"
	"op-ai-gateway/internal/auth"
	"op-ai-gateway/internal/portal"
	"sort"
	"sync"
	"time"
)

// The admin routes of workload volume areas (spec §6.6), below
// /api/admin/files/areas/{id}: snapshots, restore and break-lease. They act
// on workload volume areas only; every other area (a user's, a project's, an
// agent's state area) is files.not_found, so an admin never reaches content
// that is not a container's. They run as the system (the gateway's own key of
// the area) and never carry a mark's label: only an area's owner may read it.

// volumeAreaFS is what the volume routes and the lease break need of the area
// client.
type volumeAreaFS interface {
	Marks(ctx context.Context, areaID string) ([]areas.Mark, error)
	LeaseOf(ctx context.Context, areaID string) (areas.Lease, error)
	AcquireLease(ctx context.Context, areaID, holder string, ttl time.Duration) (areas.Lease, error)
	RenewLease(ctx context.Context, areaID string, epoch uint64) (time.Time, error)
	ReleaseLease(ctx context.Context, areaID string, epoch uint64) error
	BreakLease(ctx context.Context, areaID string) (uint64, error)
	BreakLeaseIf(ctx context.Context, areaID string, expected uint64) (epoch uint64, broken bool, err error)
	MarkHead(ctx context.Context, areaID, state string) (uint64, error)
	RestoreAt(ctx context.Context, areaID string, seq uint64, path, to, writer string) (areas.RestoreResult, error)
	CopyAt(ctx context.Context, srcID string, seq uint64, dstID, writer string) (areas.CopyResult, error)
}

var _ volumeAreaFS = (*areas.Client)(nil)

// volumeAreas returns the client of the volume areas, nil without one.
func (s *Server) volumeAreas() volumeAreaFS {
	switch {
	case s.volumeFS != nil:
		return s.volumeFS
	case s.Areas != nil:
		return s.Areas
	}
	return nil
}

// Restore's own lease: the holder prefix names the gateway and the job, so a
// lease listing shows who holds it. It is renewed while the restore runs. An
// agent refused by it reports the part before the slash, which the portal
// shows as an admin restore (portal.RestoreLeaseHolderServer).
const (
	restoreHolderPrefix = portal.RestoreLeaseHolderServer + "/"
	restoreWriter       = "admin restore"
	// restoreJobTimeout bounds a restore: it runs on its own context, which a
	// client that goes away does not cancel.
	restoreJobTimeout = time.Hour
	// warningMayBeTorn is the restore answer's warning for a state whose mark says
	// the container kept writing while it was copied.
	warningMayBeTorn = "may_be_torn"
)

// restoreLeaseTTL and restoreLeaseRenewEvery are variables so tests can shorten
// them; they equal the ServerAgent's lease timing.
var (
	restoreLeaseTTL        = 30 * time.Second
	restoreLeaseRenewEvery = 10 * time.Second
)

// markDTO is a snapshot mark as an admin sees it: no label.
type markDTO struct {
	Seq   uint64    `json:"seq"`
	Time  time.Time `json:"time"`
	Kind  string    `json:"kind"`
	State string    `json:"state"`
}

// volumeRestoreRequest is the body of POST .../restore. Into "" restores the
// area itself; a volume name restores into a new volume area of the same
// container. A state marked torn is restored only with AcceptTorn.
type volumeRestoreRequest struct {
	Seq        uint64 `json:"seq"`
	Into       string `json:"into"`
	AcceptTorn bool   `json:"accept_torn"`
}

// volumeRestoreResponse answers a restore. Restored is false when nothing
// was restored: the state is marked torn and the request did not accept it,
// SuggestedSeq then names the newest clean or paused mark at or before Seq.
type volumeRestoreResponse struct {
	Restored     bool    `json:"restored"`
	Warning      string  `json:"warning,omitempty"`
	SuggestedSeq *uint64 `json:"suggested_seq,omitempty"`
	AreaID       string  `json:"area_id,omitempty"`
	Into         string  `json:"into,omitempty"`
	Files        int     `json:"files"`
	Deleted      int     `json:"deleted"`
	// Seq is the journal seq the restore used: the newest mark at or before the
	// requested seq.
	Seq uint64 `json:"seq,omitempty"`
	// MarkFailed: the area was restored but the restored mark could not be
	// put, so a working copy kept from before the restore is not recognised.
	MarkFailed bool `json:"mark_failed,omitempty"`
}

// volumeAreaCall is one admin call on a volume area.
type volumeAreaCall struct {
	s     *Server
	w     http.ResponseWriter
	r     *http.Request
	token auth.Token
	fs    volumeAreaFS
	ctx   context.Context // runs as the system
	area  portal.AdminVolumeArea
}

// openVolumeAreaCall checks the admin scope and the method, finds the
// volume area id and returns the call; it has answered when ok is false.
func (s *Server) openVolumeAreaCall(w http.ResponseWriter, r *http.Request, token auth.Token, id, method string) (*volumeAreaCall, bool) {
	if r.Method != method {
		writeMethodNotAllowed(w, method)
		return nil, false
	}
	area, err := s.Portal.AdminWorkloadVolumeArea(r.Context(), token, id)
	if err != nil {
		writeFilesError(w, err)
		return nil, false
	}
	fs := s.volumeAreas()
	if fs == nil {
		writeFilesError(w, areas.ErrUnavailable)
		return nil, false
	}
	ctx := withAreaCaller(r.Context(), portal.AreaCaller{System: true})
	return &volumeAreaCall{s: s, w: w, r: r, token: token, fs: fs, ctx: ctx, area: area}, true
}

// handleAdminVolumeSnapshots backs GET .../{id}/snapshots: the area's snapshot
// marks, newest first ({"data":[{seq,time,kind,state}]}), never with a label.
func (s *Server) handleAdminVolumeSnapshots(w http.ResponseWriter, r *http.Request, token auth.Token, id string) {
	c, ok := s.openVolumeAreaCall(w, r, token, id, http.MethodGet)
	if !ok {
		return
	}
	marks, err := c.fs.Marks(c.ctx, id)
	if err != nil {
		writeFilesError(w, err)
		return
	}
	out := make([]markDTO, 0, len(marks))
	for _, m := range marks {
		out = append(out, markDTO{Seq: m.Seq, Time: m.Time.UTC(), Kind: m.Kind, State: m.State})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Seq > out[j].Seq })
	writeJSON(w, http.StatusOK, map[string]any{"data": out})
}

// handleAdminVolumeBreakLease backs POST .../{id}/break-lease: it ends any lease
// of the area (the old holder's late writes are refused from then on) and
// answers the new epoch. A volume that is not leased gets a new epoch too.
func (s *Server) handleAdminVolumeBreakLease(w http.ResponseWriter, r *http.Request, token auth.Token, id string) {
	c, ok := s.openVolumeAreaCall(w, r, token, id, http.MethodPost)
	if !ok {
		return
	}
	epoch, err := c.fs.BreakLease(c.ctx, id)
	if err != nil {
		writeFilesError(w, err)
		return
	}
	slog.Info("workload volume: an admin broke the lease", "area", id, "container", c.area.ContainerID, "admin", token.UserID, "epoch", epoch)
	writeJSON(w, http.StatusOK, map[string]any{"epoch": epoch})
}

// handleAdminVolumeRestore backs POST .../{id}/restore (volumeRestoreRequest).
func (s *Server) handleAdminVolumeRestore(w http.ResponseWriter, r *http.Request, token auth.Token, id string) {
	c, ok := s.openVolumeAreaCall(w, r, token, id, http.MethodPost)
	if !ok {
		return
	}
	var req volumeRestoreRequest
	raw, ok := readRawJSON(w, r)
	if !ok {
		return
	}
	if err := json.Unmarshal(raw, &req); err != nil || req.Seq == 0 {
		writeJSON(w, http.StatusBadRequest, apierror.Response(codeRequestInvalidJSON, `restore needs {"seq": <positive journal sequence>, "into": ""|"<new volume name>", "accept_torn": bool}`, ""))
		return
	}
	marks, err := c.fs.Marks(c.ctx, id)
	if err != nil {
		writeFilesError(w, err)
		return
	}
	chosen, suggested := chooseMark(marks, req.Seq)
	if chosen == nil {
		writeFilesError(w, areas.ErrNotFound)
		return
	}
	resp := volumeRestoreResponse{}
	if chosen.State == areas.MarkTorn {
		resp.Warning, resp.SuggestedSeq = warningMayBeTorn, suggested
		if !req.AcceptTorn {
			writeJSON(w, http.StatusOK, resp)
			return
		}
	}
	job, err := newRestoreJobID()
	if err != nil {
		writeFilesError(w, err)
		return
	}
	// The job outlives the request: a client that disconnects (or a write
	// deadline) must not cut an in-place restore in half. It keeps the area
	// caller and ends with its own timeout.
	jctx, stop := context.WithTimeout(context.WithoutCancel(c.ctx), restoreJobTimeout)
	defer stop()
	c.ctx = jctx
	if err := http.NewResponseController(w).SetWriteDeadline(time.Time{}); err != nil {
		slog.Debug("workload volume: the restore keeps the server's write deadline", "error", err)
	}
	resp.Seq = chosen.Seq
	if req.Into == "" {
		c.restoreInPlace(chosen.Seq, job, &resp)
	} else {
		c.restoreIntoNewVolume(chosen.Seq, req.Into, job, &resp)
	}
}

// chooseMark returns the newest mark at or before seq and, when it is torn,
// the newest clean or paused mark at or before seq (nil when none).
func chooseMark(marks []areas.Mark, seq uint64) (chosen *areas.Mark, suggested *uint64) {
	for i := range marks {
		m := &marks[i]
		if m.Seq > seq {
			continue
		}
		if chosen == nil || m.Seq > chosen.Seq {
			chosen = m
		}
		if m.State != areas.MarkTorn && (suggested == nil || m.Seq > *suggested) {
			s := m.Seq
			suggested = &s
		}
	}
	return chosen, suggested
}

func newRestoreJobID() (string, error) {
	b := make([]byte, 8)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return hex.EncodeToString(b), nil
}

// restoreInPlace restores the area itself at seq. It refuses while another
// holder holds the lease, and while the agents report the container running
// (a holder that lost its lease may still write, and its writes would race
// the restore). Otherwise the gateway takes the lease itself, so the restore's
// appends carry its epoch and a container that starts later gets a newer one.
func (c *volumeAreaCall) restoreInPlace(seq uint64, job string, resp *volumeRestoreResponse) {
	id := c.area.Area.ID
	if c.area.Running {
		writeFilesError(c.w, areas.ErrLeased)
		return
	}
	if l, err := c.fs.LeaseOf(c.ctx, id); err != nil {
		writeFilesError(c.w, err)
		return
	} else if l.Holder != "" {
		writeFilesError(c.w, areas.ErrLeased)
		return
	}
	ctx, release, err := holdRestoreLease(c.ctx, c.fs, id, job)
	if err != nil {
		writeFilesError(c.w, err) // a lease taken meanwhile is files.leased
		return
	}
	defer release()
	res, err := c.fs.RestoreAt(ctx, id, seq, "/", "", restoreWriter)
	if err != nil {
		writeFilesError(c.w, err)
		return
	}
	// The restored head is marked, so a working copy a ServerAgent kept from
	// before the restore (a run that lost its lease with unpushed changes) is
	// dropped, not merged on top of the restore. The restore itself succeeded,
	// so a failed mark is an answer with a warning (mark_failed), not an
	// error: the admin sees the state is restored and that a kept copy of an
	// older run could still be merged over it. A failed mark is tried once
	// more first, while the restore's lease is still held.
	_, err = c.fs.MarkHead(ctx, id, areas.MarkRestored)
	if err != nil {
		slog.Warn("workload volume: mark the restored state of a volume, trying once more", "area", id, "error", err)
		_, err = c.fs.MarkHead(ctx, id, areas.MarkRestored)
	}
	if err != nil {
		slog.Error("workload volume: mark the restored state of a volume", "area", id, "error", err)
		resp.MarkFailed = true
	}
	slog.Info("workload volume: an admin restored the volume in place", "area", id, "container", c.area.ContainerID, "admin", c.token.UserID, "seq", seq)
	resp.Restored, resp.Files, resp.Deleted = true, res.Restored, res.Deleted
	writeJSON(c.w, http.StatusOK, resp)
}

// restoreIntoNewVolume creates the empty volume area req.Into of the same owner
// and copies the state at req.Seq into it, file by file and streamed (see
// areas.Client.CopyAt). The area is not added to the container's spec; the
// admin does that. A failed copy discards the new area.
func (c *volumeAreaCall) restoreIntoNewVolume(seq uint64, into, job string, resp *volumeRestoreResponse) {
	area, err := c.s.Portal.AdminNewVolumeArea(context.WithoutCancel(c.r.Context()), c.token, c.area.Area.ID, into)
	if err != nil {
		writeVolumeAdminError(c.w, err)
		return
	}
	discard := func() {
		ctx := context.WithoutCancel(c.r.Context())
		if err := c.s.Portal.AdminDiscardVolumeArea(ctx, c.token, area.ID); err != nil {
			slog.Warn("workload volume: discard the new volume area after a failed restore", "area", area.ID, "error", err)
		}
	}
	ctx, release, err := holdRestoreLease(c.ctx, c.fs, area.ID, job)
	if err != nil {
		discard()
		writeFilesError(c.w, err)
		return
	}
	defer release()
	res, err := c.fs.CopyAt(ctx, c.area.Area.ID, seq, area.ID, restoreWriter)
	if err != nil {
		release() // the lease first: the area is discarded without a holder
		discard()
		writeFilesError(c.w, err)
		return
	}
	slog.Info("workload volume: an admin restored a snapshot into a new volume", "area", c.area.Area.ID, "new_area", area.ID, "container", c.area.ContainerID, "admin", c.token.UserID, "seq", seq)
	resp.Restored, resp.AreaID, resp.Into, resp.Files = true, area.ID, into, res.Files
	writeJSON(c.w, http.StatusOK, resp)
}

// writeVolumeAdminError maps a volume admin error: the files rows plus the
// workload rows of a bad volume name.
func writeVolumeAdminError(w http.ResponseWriter, err error) {
	writeMappedError(w, err, workloadContainerErrRows, http.StatusInternalServerError, codeFilesFailed, "files request failed")
}

// holdRestoreLease takes the lease of areaID for the gateway's own job and
// keeps it renewed until release is called. The returned context carries the
// lease's epoch, so the appends made under it are fenced by it, and ends when
// a renewal fails (the lease is lost). Another holder's lease is
// areas.ErrLeased.
func holdRestoreLease(ctx context.Context, fs volumeAreaFS, areaID, job string) (context.Context, func(), error) {
	lease, err := fs.AcquireLease(ctx, areaID, restoreHolderPrefix+job, restoreLeaseTTL)
	if err != nil {
		return nil, nil, err
	}
	runCtx, cancel := context.WithCancel(areas.WithLeaseEpoch(ctx, lease.Epoch))
	done := make(chan struct{})
	go func() {
		defer close(done)
		t := time.NewTicker(restoreLeaseRenewEvery)
		defer t.Stop()
		for {
			select {
			case <-runCtx.Done():
				return
			case <-t.C:
				if _, err := fs.RenewLease(runCtx, areaID, lease.Epoch); err != nil && runCtx.Err() == nil {
					slog.Warn("workload volume: the restore's lease could not be renewed", "area", areaID, "error", err)
					cancel()
					return
				}
			}
		}
	}()
	var once sync.Once // release runs twice: a failed copy releases first
	release := func() {
		once.Do(func() {
			cancel()
			<-done
			rctx, stop := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
			defer stop()
			if err := fs.ReleaseLease(rctx, areaID, lease.Epoch); err != nil {
				slog.Warn("workload volume: release the restore's lease", "area", areaID, "error", err)
			}
		})
	}
	return runCtx, release, nil
}
