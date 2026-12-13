// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package portal

import (
	"cmp"
	"op-ai-gateway/internal/routing"
	"regexp"
	"slices"
	"strings"
	"time"
)

// Sync results: what a storage server reports about its sync passes (source
// against peer). They live in memory only, like the cache listings: a gateway
// restart forgets them and the agent's next report brings the current ones.
// The records of a deleted reporting server stay until a restart (at most 64
// of them; they are never shown, as no server reads them).

// MaxMirrorSyncPeerIDLen bounds a sync result's peer server id in bytes;
// the gateway package bounds the report with it, too.
const MaxMirrorSyncPeerIDLen = 64

// MaxMirrorSyncCodeLen bounds a sync result's code in bytes (the length
// mirrorSyncCodeRE allows); the gateway package bounds the report with it.
const MaxMirrorSyncCodeLen = 64

const (
	// maxMirrorSyncRecords bounds the records kept per server.
	maxMirrorSyncRecords = 64
	// mirrorSyncStaleAfter is how long a running row may go without a
	// report before it is dropped from the view: twice the agent's report
	// linger (60 s), so a pass whose agent stopped reporting does not stay
	// "running" for good.
	mirrorSyncStaleAfter = 120 * time.Second
)

// mirrorSyncCodeRE is the code form of a sync result (at most
// MaxMirrorSyncCodeLen bytes).
var mirrorSyncCodeRE = regexp.MustCompile(`^[a-z0-9_.]{0,64}$`)

// mirrorSyncRecord is the latest result of one (source, peer) with the
// gateway's receive time.
type mirrorSyncRecord struct {
	res        AgentMirrorSyncResult
	receivedAt time.Time
}

func mirrorSyncKey(source, peer string) string { return source + "\x00" + peer }

// validMirrorSyncResult applies the field rules of a sync result: a valid
// source name, a non-empty peer id of at most MaxMirrorSyncPeerIDLen bytes in printable ASCII without space (0x21..0x7e), a
// known state, non-negative counts, a code of the wire form and a start time.
func validMirrorSyncResult(r AgentMirrorSyncResult) bool {
	switch r.State {
	case "running", "done", "partial", "failed":
	default:
		return false
	}
	if !validMirrorSourceName(r.Source) || !mirrorSyncCodeRE.MatchString(r.Code) || r.StartedAt.IsZero() {
		return false
	}
	if r.Listed < 0 || r.Pulled < 0 || r.Skipped < 0 || r.Failed < 0 || r.PulledBytes < 0 {
		return false
	}
	if r.PeerServerID == "" || len(r.PeerServerID) > MaxMirrorSyncPeerIDLen {
		return false
	}
	return !strings.ContainsFunc(r.PeerServerID, func(c rune) bool { return c < 0x21 || c > 0x7e })
}

// recordMirrorSyncResults stores the valid results of serverID's report: a
// result replaces the stored one of its (source, peer) and takes the
// gateway's clock as its receive time; a result absent from a report removes
// nothing; the server keeps at most maxMirrorSyncRecords, the oldest receive
// time leaving first. An invalid result is skipped alone.
func (s *Service) recordMirrorSyncResults(serverID string, results []AgentMirrorSyncResult) {
	if len(results) == 0 {
		return
	}
	now := s.clock().UTC()
	s.mirror.mu.Lock()
	defer s.mirror.mu.Unlock()
	for _, r := range results {
		if !validMirrorSyncResult(r) {
			continue
		}
		if s.mirror.sync == nil {
			s.mirror.sync = map[string]map[string]mirrorSyncRecord{}
		}
		recs := s.mirror.sync[serverID]
		if recs == nil {
			recs = map[string]mirrorSyncRecord{}
			s.mirror.sync[serverID] = recs
		}
		recs[mirrorSyncKey(r.Source, r.PeerServerID)] = mirrorSyncRecord{res: r, receivedAt: now}
	}
	trimMirrorSyncRecords(s.mirror.sync[serverID])
}

// trimMirrorSyncRecords drops the oldest records over the cap (ties: the
// smaller key first, so the outcome is deterministic).
func trimMirrorSyncRecords(recs map[string]mirrorSyncRecord) {
	if len(recs) <= maxMirrorSyncRecords {
		return
	}
	keys := make([]string, 0, len(recs))
	for k := range recs {
		keys = append(keys, k)
	}
	slices.SortFunc(keys, func(a, b string) int {
		if c := recs[a].receivedAt.Compare(recs[b].receivedAt); c != 0 {
			return c
		}
		return strings.Compare(a, b)
	})
	for _, k := range keys[:len(keys)-maxMirrorSyncRecords] {
		delete(recs, k)
	}
}

// mirrorSyncRecordsOf copies the records of serverID.
func (s *Service) mirrorSyncRecordsOf(serverID string) map[string]mirrorSyncRecord {
	s.mirror.mu.Lock()
	defer s.mirror.mu.Unlock()
	out := make(map[string]mirrorSyncRecord, len(s.mirror.sync[serverID]))
	for k, v := range s.mirror.sync[serverID] {
		out[k] = v
	}
	return out
}

// currentSyncPeers is the set of servers that are sync peers of a source now:
// serving it (settings) and declaring mirror_sync, other than serverID, and
// still servers (view.names). Reachability is not judged here: the agent's
// own pass reports it.
func (s *Service) currentSyncPeers(serverID, sourceID string, st mirrorState, view mirrorServerView) map[string]bool {
	peers := map[string]bool{}
	for _, set := range st.settings {
		if set.ServerID == serverID || !s.agentHas(set.ServerID, AgentFeatureMirrorSync) {
			continue
		}
		if _, ok := view.names[set.ServerID]; !ok {
			continue
		}
		if slices.ContainsFunc(set.Sources, func(ss routing.StorageMirrorSource) bool { return ss.SourceID == sourceID }) {
			peers[set.ServerID] = true
		}
	}
	return peers
}

// storageMirrorSyncRows are the sync rows of serverID: for each source it
// serves with sync on (in the settings' order), the records of its current
// sync peers (currentSyncPeers), by compareMirrorSyncRows. A running row not
// refreshed within mirrorSyncStaleAfter is left out. A peer the view does not
// show gets a blank id and name. Never nil.
func (s *Service) storageMirrorSyncRows(serverID string, st mirrorState, set routing.StorageMirrorSettings, view mirrorServerView) []StorageMirrorSyncDTO {
	rows := []StorageMirrorSyncDTO{}
	recs := s.mirrorSyncRecordsOf(serverID)
	if len(recs) == 0 {
		return rows
	}
	now := s.clock().UTC()
	for _, ss := range set.Sources {
		if src, ok := st.byID[ss.SourceID]; ok && src.Sync {
			rows = append(rows, s.syncRowsOfSource(serverID, src, st, recs, now, view)...)
		}
	}
	return rows
}

// syncRowsOfSource is the rows of one source with sync on: its current peers
// that have a fresh record, by peer name then id.
func (s *Service) syncRowsOfSource(serverID string, src routing.MirrorSource, st mirrorState, recs map[string]mirrorSyncRecord, now time.Time, view mirrorServerView) []StorageMirrorSyncDTO {
	var rows []StorageMirrorSyncDTO
	for id := range s.currentSyncPeers(serverID, src.ID, st, view) {
		if rec, ok := recs[mirrorSyncKey(src.Name, id)]; ok && !mirrorSyncStale(rec, now) {
			rows = append(rows, mirrorSyncRow(rec, view))
		}
	}
	slices.SortFunc(rows, compareMirrorSyncRows)
	return rows
}

// compareMirrorSyncRows orders the rows of one source: the peers the caller
// sees first, by name then id; the hidden ones after them, by values that do
// not derive from the hidden identity (a hidden peer's name or id must not
// leak through the order).
func compareMirrorSyncRows(a, b StorageMirrorSyncDTO) int {
	av, bv := a.PeerServerID != "", b.PeerServerID != ""
	if av != bv {
		if av {
			return -1
		}
		return 1
	}
	if av {
		if c := cmp.Compare(a.PeerName, b.PeerName); c != 0 {
			return c
		}
		return strings.Compare(a.PeerServerID, b.PeerServerID)
	}
	return cmp.Or(a.StartedAt.Compare(b.StartedAt), strings.Compare(a.State, b.State), a.ReceivedAt.Compare(b.ReceivedAt),
		cmp.Compare(a.Listed, b.Listed), cmp.Compare(a.Pulled, b.Pulled), cmp.Compare(a.Failed, b.Failed), strings.Compare(a.Code, b.Code))
}

// mirrorSyncStale reports a running record that has not been refreshed for
// mirrorSyncStaleAfter.
func mirrorSyncStale(rec mirrorSyncRecord, now time.Time) bool {
	return rec.res.State == "running" && now.Sub(rec.receivedAt) > mirrorSyncStaleAfter
}

func mirrorSyncRow(rec mirrorSyncRecord, view mirrorServerView) StorageMirrorSyncDTO {
	r := rec.res
	id, name := view.ref(r.PeerServerID)
	row := StorageMirrorSyncDTO{
		Source: r.Source, PeerServerID: id, PeerName: name, State: r.State, Code: r.Code, StartedAt: r.StartedAt,
		Listed: r.Listed, Pulled: r.Pulled, PulledBytes: r.PulledBytes, Skipped: r.Skipped, Failed: r.Failed, ReceivedAt: rec.receivedAt,
	}
	if !r.FinishedAt.IsZero() {
		at := r.FinishedAt
		row.FinishedAt = &at
	}
	return row
}
