// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package areastore

import (
	"bytes"
	"encoding/json"
	"errors"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

type marksAnswer struct {
	Snapshots  []Snapshot `json:"snapshots"`
	Generation uint64     `json:"generation"`
}

func (e *env) marks() marksAnswer {
	e.t.Helper()
	var got marksAnswer
	if err := json.Unmarshal(wantStatus(e.t, e.do("GET", "/snapshots", roKey, nil), 200, ""), &got); err != nil {
		e.t.Fatal(err)
	}
	return got
}

// exclusiveWithHistory makes hArea exclusive, takes the lease and appends
// three versions of one file; it returns the epoch.
func (e *env) exclusiveWithHistory() uint64 {
	e.t.Helper()
	e.exclusive()
	ep := e.acquire("holder", 3600).Epoch
	for i, v := range []string{"1", "2", "3"} {
		base := ""
		if i > 0 {
			base = strings.Repeat([]string{"1", "2", "3"}[i-1], 32)
		}
		if a := e.appendWith(ep, hEntry("f", v, base)); a.status != 200 {
			e.t.Fatalf("append: %d %s", a.status, a.body)
		}
	}
	return ep
}

func TestSnapshotMarksRoundTrip(t *testing.T) {
	e := newEnv(t, 0)
	ep := e.exclusiveWithHistory()
	label := strings.Repeat("L", MaxSnapshotLabel)
	wantStatus(t, e.json("POST", "/snapshots", rwKey, snapshotRequest{Seq: 3, Kind: SnapshotAuto, State: SnapshotPaused, Epoch: ep}), 204, "")
	e.advance(time.Minute)
	wantStatus(t, e.json("POST", "/snapshots", rwKey, snapshotRequest{Seq: 1, Kind: SnapshotNamed, State: SnapshotClean, LabelSealed: label, Epoch: ep}), 204, "")

	got := e.marks()
	// A fresh area starts at generation 1; each new mark takes the next.
	if len(got.Snapshots) != 2 || got.Snapshots[0].Seq != 1 || got.Snapshots[1].Seq != 3 || got.Generation != 3 ||
		got.Snapshots[0].Gen != 3 || got.Snapshots[1].Gen != 2 {
		t.Fatalf("marks %+v", got)
	}
	first, second := got.Snapshots[0], got.Snapshots[1]
	if first.Kind != SnapshotNamed || first.State != SnapshotClean || first.LabelSealed != label || !first.Time.Equal(e.now) {
		t.Fatalf("named mark %+v", first)
	}
	if second.Kind != SnapshotAuto || second.State != SnapshotPaused || !second.Time.Equal(e.now.Add(-time.Minute)) {
		t.Fatalf("auto mark %+v", second)
	}

	// A mark at a marked seq replaces it (a promotion to named takes a new
	// generation).
	wantStatus(t, e.json("POST", "/snapshots", rwKey, snapshotRequest{Seq: 3, Kind: SnapshotNamed, State: SnapshotTorn, Epoch: ep}), 204, "")
	// The marks survive a restart; the generation continues one past the
	// file's.
	e.restart(true)
	got = e.marks()
	if len(got.Snapshots) != 2 || got.Snapshots[1].Kind != SnapshotNamed || got.Snapshots[1].State != SnapshotTorn ||
		got.Snapshots[1].Gen != 4 || got.Generation != 5 {
		t.Fatalf("marks after replace and restart %+v", got)
	}

	// Delete is admin only and idempotent.
	wantStatus(t, e.do("DELETE", "/snapshots/3", rwKey, nil), 403, codeForbidden)
	wantStatus(t, e.do("DELETE", "/snapshots/3", adminKey, nil), 204, "")
	wantStatus(t, e.do("DELETE", "/snapshots/3", adminKey, nil), 204, "")
	wantStatus(t, e.do("DELETE", "/snapshots/x", adminKey, nil), 400, codeInvalidRequest)
	wantStatus(t, e.do("DELETE", "/snapshots/1?kind=auto", adminKey, nil), 400, codeInvalidRequest)
	wantStatus(t, e.do("DELETE", "/snapshots/1?time=nope&kind=auto", adminKey, nil), 400, codeInvalidRequest)
	got = e.marks()
	if len(got.Snapshots) != 1 || got.Snapshots[0].Seq != 1 || got.Generation != 5 {
		t.Fatalf("marks after delete %+v (a delete keeps the generation)", got)
	}
}

// TestNamedMarkIsNeverLowered: the holder's interval tick posts an auto mark
// at an unchanged head the user named; the mark stays named with its label
// and time, so retention never ages it out. Only its state follows.
func TestNamedMarkIsNeverLowered(t *testing.T) {
	e := newEnv(t, 0)
	ep := e.exclusiveWithHistory()
	wantStatus(t, e.json("POST", "/snapshots", rwKey, snapshotRequest{Seq: 3, Kind: SnapshotNamed, State: SnapshotClean, LabelSealed: "before upgrade", Epoch: ep}), 204, "")
	before := e.marks()
	named := before.Snapshots[0]
	e.advance(time.Minute)
	wantStatus(t, e.json("POST", "/snapshots", rwKey, snapshotRequest{Seq: 3, Kind: SnapshotAuto, State: SnapshotPaused, Epoch: ep}), 204, "")
	after := e.marks()
	got := after.Snapshots
	if len(got) != 1 || got[0].Kind != SnapshotNamed || got[0].LabelSealed != "before upgrade" || !got[0].Time.Equal(named.Time) ||
		got[0].State != SnapshotPaused || got[0].Gen != named.Gen || after.Generation != before.Generation {
		t.Fatalf("named mark after an auto put %+v (generation %d, was %d)", got, after.Generation, before.Generation)
	}
}

func TestSnapshotMarkValidation(t *testing.T) {
	e := newEnv(t, 0)
	e.exclusive()
	ep := e.acquire("holder", 3600).Epoch
	if a := e.appendWith(ep, hEntry("f", "1", "")); a.status != 200 {
		t.Fatalf("append: %d %s", a.status, a.body)
	}
	for _, req := range []snapshotRequest{
		{Seq: 0, Kind: SnapshotAuto, State: SnapshotClean},
		{Seq: 2, Kind: SnapshotAuto, State: SnapshotClean}, // past the head
		{Seq: 1, Kind: "weekly", State: SnapshotClean},
		{Seq: 1, Kind: SnapshotAuto, State: "dirty"},
		{Seq: 1, Kind: SnapshotAuto, State: SnapshotClean, LabelSealed: strings.Repeat("L", MaxSnapshotLabel+1)},
	} {
		req.Epoch = ep
		wantStatus(t, e.json("POST", "/snapshots", rwKey, req), 400, codeInvalidRequest)
	}
	wantStatus(t, e.json("POST", "/snapshots", roKey, snapshotRequest{Seq: 1, Kind: SnapshotAuto, State: SnapshotClean, Epoch: ep}), 403, codeForbidden)
	wantStatus(t, e.do("GET", "/snapshots", "", nil), 401, codeUnauthorized)
	b := wantStatus(t, e.do("GET", "/snapshots", roKey, nil), 200, "")
	if string(b) != "{\"generation\":1,\"snapshots\":[]}\n" {
		t.Fatalf("no marks: %s", b)
	}
}

// TestSnapshotPutIsFencedOnExclusive: a fenced former holder can neither
// post a mark at the new holder's seq nor replace its marks.
func TestSnapshotPutIsFencedOnExclusive(t *testing.T) {
	e := newEnv(t, 0)
	old := e.exclusiveWithHistory()
	wantStatus(t, e.json("POST", "/snapshots", rwKey, snapshotRequest{Seq: 3, Kind: SnapshotAuto, State: SnapshotClean}), 409, codeFenced)
	wantStatus(t, e.do("POST", "/lease/break", adminKey, nil), 200, "")
	cur := e.acquire("new-holder", 3600).Epoch
	wantStatus(t, e.json("POST", "/snapshots", rwKey, snapshotRequest{Seq: 3, Kind: SnapshotAuto, State: SnapshotPaused, Epoch: cur}), 204, "")
	wantStatus(t, e.json("POST", "/snapshots", rwKey, snapshotRequest{Seq: 3, Kind: SnapshotNamed, State: SnapshotClean, Epoch: old}), 409, codeFenced)
	wantStatus(t, e.json("POST", "/snapshots", rwKey, snapshotRequest{Seq: 2, Kind: SnapshotAuto, State: SnapshotClean, Epoch: old}), 409, codeFenced)
	got := e.marks().Snapshots
	if len(got) != 1 || got[0].Kind != SnapshotAuto || got[0].State != SnapshotPaused {
		t.Fatalf("marks after the fenced puts %+v", got)
	}
}

// TestSnapshotPutRefusedOnSharedArea: one mark on a shared area would switch
// it to mark retention and drop its history at the next compaction.
func TestSnapshotPutRefusedOnSharedArea(t *testing.T) {
	e := newEnv(t, 0)
	wantStatus(t, e.json("POST", "/journal", rwKey, appendRequest{Entries: []Entry{hEntry("f", "1", "")}}), 200, "")
	wantStatus(t, e.json("POST", "/snapshots", rwKey, snapshotRequest{Seq: 1, Kind: SnapshotAuto, State: SnapshotClean}), 409, codeNotExclusive)
	wantStatus(t, e.json("POST", "/snapshots", adminKey, snapshotRequest{Seq: 1, Kind: SnapshotNamed, State: SnapshotClean, Epoch: 1}), 409, codeNotExclusive)
	if got := e.marks(); len(got.Snapshots) != 0 || got.Generation != 1 {
		t.Fatalf("marks on a shared area %+v", got)
	}
}

// compactAt posts a compaction planned at plan; checkpointAt stores the
// checkpoint of such a plan at seq. Both return the answer.
func (e *env) compactAt(plan MarksPlan, drop ...EntryRef) *httpAnswer {
	e.t.Helper()
	resp := e.json("POST", "/compact", adminKey, compactRequest{Drop: drop, MarksGeneration: &plan.Generation, PlannedHead: &plan.PlannedHead})
	return &httpAnswer{status: resp.StatusCode, body: readBody(e.t, resp)}
}

func (e *env) checkpointAt(plan MarksPlan, seq uint64) *httpAnswer {
	e.t.Helper()
	q := "?marks_generation=" + strconv.FormatUint(plan.Generation, 10) + "&planned_head=" + strconv.FormatUint(plan.PlannedHead, 10)
	resp := e.do("PUT", "/checkpoints/"+strconv.FormatUint(seq, 10)+q, adminKey, bytes.NewReader([]byte("tree")))
	return &httpAnswer{status: resp.StatusCode, body: readBody(e.t, resp)}
}

// TestIntervalMarksDoNotRefuseACompaction: the holder's interval ticks
// during a slow compaction (an auto mark re-put at the planned head, a new
// mark past it, a state-only update of a named mark below it, a delete)
// leave the plan's states alone and do not refuse it.
func TestIntervalMarksDoNotRefuseACompaction(t *testing.T) {
	e := newEnv(t, 0)
	ep := e.exclusiveWithHistory()
	wantStatus(t, e.json("POST", "/snapshots", rwKey, snapshotRequest{Seq: 1, Kind: SnapshotNamed, State: SnapshotClean, Epoch: ep}), 204, "")
	wantStatus(t, e.json("POST", "/snapshots", rwKey, snapshotRequest{Seq: 2, Kind: SnapshotAuto, State: SnapshotPaused, Epoch: ep}), 204, "")
	wantStatus(t, e.json("POST", "/snapshots", rwKey, snapshotRequest{Seq: 3, Kind: SnapshotAuto, State: SnapshotPaused, Epoch: ep}), 204, "")
	plan := MarksPlan{Generation: e.marks().Generation, PlannedHead: 3}

	e.advance(time.Minute)
	wantStatus(t, e.json("POST", "/snapshots", rwKey, snapshotRequest{Seq: 3, Kind: SnapshotAuto, State: SnapshotPaused, Epoch: ep}), 204, "")
	if a := e.appendWith(ep, hEntry("f", "4", strings.Repeat("3", 32))); a.status != 200 {
		t.Fatalf("append: %d %s", a.status, a.body)
	}
	wantStatus(t, e.json("POST", "/snapshots", rwKey, snapshotRequest{Seq: 4, Kind: SnapshotAuto, State: SnapshotPaused, Epoch: ep}), 204, "")
	wantStatus(t, e.json("POST", "/snapshots", rwKey, snapshotRequest{Seq: 1, Kind: SnapshotAuto, State: SnapshotTorn, Epoch: ep}), 204, "")
	wantStatus(t, e.do("DELETE", "/snapshots/2", adminKey, nil), 204, "")

	if a := e.checkpointAt(plan, 1); a.status != 204 {
		t.Fatalf("checkpoint of the plan after interval marks: %d %s", a.status, a.body)
	}
	drop := EntryRef{Seq: 2, FileID: hChunkID("f"), VersionID: strings.Repeat("2", 32)}
	if a := e.compactAt(plan, drop); a.status != 204 {
		t.Fatalf("compaction after interval marks: %d %s", a.status, a.body)
	}
}

// TestMarkBelowThePlannedHeadRefusesACompaction: a new mark or a promotion
// to named below the planned head may need a state the plan drops: the
// plan's checkpoint and compaction are refused and change nothing.
func TestMarkBelowThePlannedHeadRefusesACompaction(t *testing.T) {
	for name, change := range map[string]snapshotRequest{
		"new mark":  {Seq: 2, Kind: SnapshotAuto, State: SnapshotPaused},
		"promotion": {Seq: 1, Kind: SnapshotNamed, State: SnapshotClean},
		"re-put":    {Seq: 1, Kind: SnapshotAuto, State: SnapshotClean},
	} {
		t.Run(name, func(t *testing.T) {
			e := newEnv(t, 0)
			ep := e.exclusiveWithHistory()
			wantStatus(t, e.json("POST", "/snapshots", rwKey, snapshotRequest{Seq: 1, Kind: SnapshotAuto, State: SnapshotPaused, Epoch: ep}), 204, "")
			plan := MarksPlan{Generation: e.marks().Generation, PlannedHead: 3}
			e.advance(time.Minute)
			change.Epoch = ep
			wantStatus(t, e.json("POST", "/snapshots", rwKey, change), 204, "")

			if a := e.checkpointAt(plan, 3); a.status != 409 || a.code() != codeMarksChanged {
				t.Fatalf("checkpoint after a %s below the planned head: %d %s", name, a.status, a.body)
			}
			drop := EntryRef{Seq: 2, FileID: hChunkID("f"), VersionID: strings.Repeat("2", 32)}
			if a := e.compactAt(plan, drop); a.status != 409 || a.code() != codeMarksChanged {
				t.Fatalf("compaction after a %s below the planned head: %d %s", name, a.status, a.body)
			}
			if recs, _, _ := e.storeOf(t).Read(2, 1); len(recs) != 1 || len(recs[0].Entries) != 1 {
				t.Fatalf("a refused compaction dropped the entry: %+v", recs)
			}
			// Planned again, at the current generation, it runs.
			if a := e.compactAt(MarksPlan{Generation: e.marks().Generation, PlannedHead: 3}); a.status != 204 {
				t.Fatalf("compaction planned again: %d %s", a.status, a.body)
			}
		})
	}
}

func TestMarksPlanParametersComeTogether(t *testing.T) {
	e := newEnv(t, 0)
	e.exclusiveWithHistory()
	gen := uint64(1)
	wantStatus(t, e.json("POST", "/compact", adminKey, compactRequest{MarksGeneration: &gen}), 400, codeInvalidRequest)
	wantStatus(t, e.json("POST", "/compact", adminKey, compactRequest{PlannedHead: &gen}), 400, codeInvalidRequest)
	for _, q := range []string{"?marks_generation=1", "?planned_head=3", "?marks_generation=x&planned_head=3"} {
		resp := e.do("PUT", "/checkpoints/3"+q, adminKey, bytes.NewReader([]byte("tree")))
		if resp.StatusCode != 400 {
			t.Errorf("checkpoint %s: %d, want 400", q, resp.StatusCode)
		}
		_ = readBody(t, resp)
	}
	// Without either (a shared area's compaction) nothing is checked.
	wantStatus(t, e.json("POST", "/compact", adminKey, compactRequest{}), 204, "")
}

// TestConditionalMarkDelete: compaction deletes an auto mark only while it
// is the mark it planned with; a mark promoted to named or replaced by a
// newer one since is left alone.
func TestConditionalMarkDelete(t *testing.T) {
	e := newEnv(t, 0)
	ep := e.exclusiveWithHistory()
	for _, seq := range []uint64{1, 2, 3} {
		wantStatus(t, e.json("POST", "/snapshots", rwKey, snapshotRequest{Seq: seq, Kind: SnapshotAuto, State: SnapshotPaused, Epoch: ep}), 204, "")
	}
	planned := e.marks().Snapshots
	e.advance(time.Minute)
	wantStatus(t, e.json("POST", "/snapshots", rwKey, snapshotRequest{Seq: 1, Kind: SnapshotNamed, State: SnapshotClean, Epoch: ep}), 204, "")
	wantStatus(t, e.json("POST", "/snapshots", rwKey, snapshotRequest{Seq: 2, Kind: SnapshotAuto, State: SnapshotClean, Epoch: ep}), 204, "")
	del := func(m Snapshot) {
		q := url.Values{"kind": {m.Kind}, "time": {m.Time.Format(time.RFC3339Nano)}}
		wantStatus(t, e.do("DELETE", "/snapshots/"+strconv.FormatUint(m.Seq, 10)+"?"+q.Encode(), adminKey, nil), 204, "")
	}
	for _, m := range planned {
		del(m)
	}
	got := e.marks().Snapshots
	if len(got) != 2 || got[0].Seq != 1 || got[0].Kind != SnapshotNamed || got[1].Seq != 2 || got[1].State != SnapshotClean {
		t.Fatalf("marks after the conditional deletes %+v (the unchanged mark 3 goes, the promoted 1 and the replaced 2 stay)", got)
	}
}

func TestCheckpointPutIsFencedOnExclusive(t *testing.T) {
	e := newEnv(t, 0)
	ep := e.exclusiveWithHistory()
	put := func(key, query string) *httpAnswer {
		resp := e.do("PUT", "/checkpoints/2"+query, key, bytes.NewReader([]byte("tree at 2")))
		return &httpAnswer{status: resp.StatusCode, body: readBody(t, resp)}
	}
	if a := put(rwKey, ""); a.status != 409 || a.code() != codeFenced {
		t.Fatalf("rw checkpoint without an epoch: %d %s", a.status, a.body)
	}
	if a := put(rwKey, "?epoch="+strconv.FormatUint(ep+1, 10)); a.status != 409 || a.code() != codeFenced {
		t.Fatalf("rw checkpoint with a stale epoch: %d %s", a.status, a.body)
	}
	if a := put(rwKey, "?epoch=x"); a.status != 400 {
		t.Fatalf("rw checkpoint with a bad epoch: %d %s", a.status, a.body)
	}
	if a := put(rwKey, "?epoch="+strconv.FormatUint(ep, 10)); a.status != 204 {
		t.Fatalf("rw checkpoint with the epoch: %d %s", a.status, a.body)
	}
	// The gateway's compaction (admin key) is not fenced.
	if a := put(adminKey, ""); a.status != 204 {
		t.Fatalf("admin checkpoint: %d %s", a.status, a.body)
	}
	// A shared area is unchanged.
	e.svc.Apply(grantDoc(0, hArea))
	if a := put(rwKey, ""); a.status != 204 {
		t.Fatalf("rw checkpoint on a shared area: %d %s", a.status, a.body)
	}
}

func TestSnapshotMarkBelowTruncationAndLimit(t *testing.T) {
	s, _, _ := newStore(t)
	ep, _, err := s.Acquire("holder", time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	mustAppend(t, s, put("a", "", "a1"))
	mustAppend(t, s, put("a", "a1", "a2"))
	mustAppend(t, s, put("a", "a2", "a3"))
	if err := s.PutCheckpoint(2, strings.NewReader("tree at 2"), 9, 0); err != nil {
		t.Fatal(err)
	}
	if err := s.Compact(2, nil); err != nil {
		t.Fatal(err)
	}
	if err := s.PutSnapshot(Snapshot{Seq: 1, Kind: SnapshotAuto, State: SnapshotClean}, ep); !errors.Is(err, ErrTruncated) {
		t.Fatalf("mark below the truncation: %v", err)
	}
	// The truncation point itself is the checkpoint's state.
	if err := s.PutSnapshot(Snapshot{Seq: 2, Kind: SnapshotAuto, State: SnapshotClean}, ep); err != nil {
		t.Fatalf("mark at the checkpoint: %v", err)
	}
	defer func(n int) { snapshotLimit = n }(snapshotLimit)
	snapshotLimit = 1
	// At the limit a named mark is refused: nothing is pruned for it.
	if err := s.PutSnapshot(Snapshot{Seq: 3, Kind: SnapshotNamed, State: SnapshotClean}, ep); !errors.Is(err, ErrSnapshotLimit) {
		t.Fatalf("named mark over the limit: %v", err)
	}
	// An auto mark prunes the oldest auto one instead of being refused.
	if err := s.PutSnapshot(Snapshot{Seq: 3, Kind: SnapshotAuto, State: SnapshotClean}, ep); err != nil {
		t.Fatalf("auto mark at the limit: %v", err)
	}
	if marks, _, _ := s.Snapshots(); len(marks) != 1 || marks[0].Seq != 3 {
		t.Fatalf("marks after the prune = %+v, want the new one only", marks)
	}
	// Replacing an existing mark is no new mark.
	if err := s.PutSnapshot(Snapshot{Seq: 3, Kind: SnapshotNamed, State: SnapshotClean}, ep); err != nil {
		t.Fatalf("replace at the limit: %v", err)
	}
	// Named marks are never pruned: with no auto mark left, an auto one is refused.
	if err := s.PutSnapshot(Snapshot{Seq: 2, Kind: SnapshotAuto, State: SnapshotClean}, ep); !errors.Is(err, ErrSnapshotLimit) {
		t.Fatalf("auto mark over named ones only: %v", err)
	}
	snapshotLimit = MaxSnapshots
	// A newer checkpoint whose compaction never ran (refused, or not yet
	// sent) is the oldest state the area serves: a mark below it, though its
	// journal records are still there, could never be restored.
	if err := s.PutCheckpoint(3, strings.NewReader("tree at 3"), 9, 0); err != nil {
		t.Fatal(err)
	}
	if err := s.PutSnapshot(Snapshot{Seq: 2, Kind: SnapshotNamed, State: SnapshotClean}, ep); !errors.Is(err, ErrTruncated) {
		t.Fatalf("mark below the newest checkpoint: %v, want ErrTruncated", err)
	}
	if code := codeFor(ErrTruncated); statusByCode[code] != 410 {
		t.Fatalf("ErrTruncated maps to %s (%d)", code, statusByCode[code])
	}
	if code := codeFor(ErrSnapshotLimit); code != codeSnapshotLimit || statusByCode[code] != 409 {
		t.Fatalf("limit maps to %s", code)
	}
}

// TestPruneOldestAutoSparesNamedAndRestored: the room for a new auto mark
// comes from the oldest plain auto mark; named and restored marks stay, and
// a new named or restored mark gets no room.
func TestPruneOldestAutoSparesNamedAndRestored(t *testing.T) {
	t0 := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	marks := []Snapshot{
		{Seq: 1, Kind: SnapshotNamed, State: SnapshotClean, Time: t0},
		{Seq: 2, Kind: SnapshotAuto, State: SnapshotRestored, Time: t0.Add(time.Minute)},
		{Seq: 3, Kind: SnapshotAuto, State: SnapshotTorn, Time: t0.Add(2 * time.Minute)},
		{Seq: 4, Kind: SnapshotAuto, State: SnapshotClean, Time: t0.Add(3 * time.Minute)},
	}
	got, ok := pruneOldestAuto(slices.Clone(marks), Snapshot{Seq: 5, Kind: SnapshotAuto, State: SnapshotClean})
	if !ok || len(got) != 3 || got[0].Seq != 1 || got[1].Seq != 2 || got[2].Seq != 4 {
		t.Fatalf("pruned to %+v, %v; want the auto mark at 3 gone", got, ok)
	}
	for _, m := range []Snapshot{{Seq: 5, Kind: SnapshotNamed, State: SnapshotClean}, {Seq: 5, Kind: SnapshotAuto, State: SnapshotRestored}} {
		if _, ok := pruneOldestAuto(slices.Clone(marks), m); ok {
			t.Fatalf("room made for %+v", m)
		}
	}
	if _, ok := pruneOldestAuto(slices.Clone(marks[:2]), Snapshot{Seq: 5, Kind: SnapshotAuto, State: SnapshotClean}); ok {
		t.Fatal("a named or restored mark was pruned")
	}
}

// TestDirSyncFailureFailsTheWrite: a failed directory fsync fails the lease,
// mark and checkpoint writes it follows instead of being ignored, and the
// epoch a failed lease write may have made durable is never issued again.
func TestDirSyncFailureFailsTheWrite(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Windows cannot fsync a directory; it is skipped there")
	}
	s, _, _ := newStore(t)
	ep, _, err := s.Acquire("holder", time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	mustAppend(t, s, put("a", "", "a1"))
	boom := errors.New("injected directory fsync failure")
	defer func(f func(*os.File) error) { dirSync = f }(dirSync)
	dirSync = func(*os.File) error { return boom }

	if _, err := s.Break(); !errors.Is(err, boom) {
		t.Fatalf("break with a failing directory fsync: %v", err)
	}
	if err := s.PutSnapshot(Snapshot{Seq: 1, Kind: SnapshotAuto, State: SnapshotClean}, ep); !errors.Is(err, boom) {
		t.Fatalf("mark with a failing directory fsync: %v", err)
	}
	if err := s.PutCheckpoint(1, strings.NewReader("tree"), 4, 0); !errors.Is(err, boom) {
		t.Fatalf("checkpoint with a failing directory fsync: %v", err)
	}
	// EINVAL (a file system without directory fsync) is not a failure.
	dirSync = func(*os.File) error { return &os.PathError{Op: "sync", Path: "x", Err: syscall.EINVAL} }
	if err := s.Release(ep); err != nil {
		t.Fatalf("release where directory fsync is unsupported: %v", err)
	}
	dirSync = func(d *os.File) error { return d.Sync() }
	next, err := s.Break()
	if err != nil || next != ep+2 {
		t.Fatalf("break after the failure = %d %v, want %d (the failed break's epoch is never reissued)", next, err, ep+2)
	}
}

// storeOf returns the open store of hArea behind the env's service.
func (e *env) storeOf(t *testing.T) *Store {
	t.Helper()
	st, err := e.svc.store(hArea)
	if err != nil {
		t.Fatal(err)
	}
	return st
}

// TestMarksGenerationAfterAFailedFsyncAndRestart: a mark whose rename
// succeeded but whose directory fsync failed is current (readers of the file
// see it) though the put fails; after a restart the generation continues
// past every one handed out before and is stored, so a compaction planned at
// a pre-restart generation is refused by a mark put after it.
func TestMarksGenerationAfterAFailedFsyncAndRestart(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Windows cannot fsync a directory")
	}
	e := newEnv(t, 0)
	ep := e.exclusiveWithHistory()
	wantStatus(t, e.json("POST", "/snapshots", rwKey, snapshotRequest{Seq: 1, Kind: SnapshotAuto, State: SnapshotPaused, Epoch: ep}), 204, "")

	defer func(f func(*os.File) error) { dirSync = f }(dirSync)
	dirSync = func(*os.File) error { return errors.New("injected directory fsync failure") }
	resp := e.json("POST", "/snapshots", rwKey, snapshotRequest{Seq: 2, Kind: SnapshotAuto, State: SnapshotPaused, Epoch: ep})
	if resp.StatusCode < 500 {
		t.Fatalf("mark with a failing directory fsync: %d", resp.StatusCode)
	}
	_ = readBody(t, resp)
	dirSync = func(d *os.File) error { return d.Sync() }
	handedOut := e.marks()
	if len(handedOut.Snapshots) != 2 || handedOut.Generation != 3 {
		t.Fatalf("marks after the failed fsync %+v, want the renamed mark current at generation 3", handedOut)
	}

	e.restart(true)
	got := e.marks()
	if got.Generation != 4 {
		t.Fatalf("generation after the restart %d, want 4 (one past the file's)", got.Generation)
	}
	raw, err := os.ReadFile(filepath.Join(e.dir, hArea, snapshotsFile))
	if err != nil || !strings.Contains(string(raw), `"generation":4`) {
		t.Fatalf("the continued generation is not stored: %s %v", raw, err)
	}
	// Had the crash lost the renamed file, a mark put now still takes a
	// generation past the one the compaction planned at.
	wantStatus(t, e.json("POST", "/snapshots", rwKey, snapshotRequest{Seq: 2, Kind: SnapshotNamed, State: SnapshotClean, Epoch: e.acquire("holder", 3600).Epoch}), 204, "")
	if a := e.compactAt(MarksPlan{Generation: handedOut.Generation, PlannedHead: 3}); a.status != 409 || a.code() != codeMarksChanged {
		t.Fatalf("compaction planned before the restart: %d %s", a.status, a.body)
	}
}

// TestCompactFinishesItsBookkeepingWhenTheRewriteFails: a compaction whose
// journal directory fsync fails after the truncation took effect reports
// the error, but has removed the checkpoints below the truncation and
// recounted the entries since the newest checkpoint.
func TestCompactFinishesItsBookkeepingWhenTheRewriteFails(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Windows cannot fsync a directory")
	}
	s, _, _ := newStore(t)
	mustAppend(t, s, put("a", "", "a1"))
	mustAppend(t, s, put("a", "a1", "a2"))
	mustAppend(t, s, put("a", "a2", "a3"))
	for _, seq := range []uint64{1, 2} {
		if err := s.PutCheckpoint(seq, strings.NewReader("tree"), 4, 0); err != nil {
			t.Fatal(err)
		}
	}
	boom := errors.New("injected journal directory fsync failure")
	defer func(f func(*os.File) error) { dirSync = f }(dirSync)
	dirSync = func(d *os.File) error {
		if filepath.Base(d.Name()) == journalDir {
			return boom
		}
		return d.Sync()
	}
	if err := s.Compact(2, nil); !errors.Is(err, boom) {
		t.Fatalf("compact with a failing journal fsync: %v", err)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, old := s.ckpts[1]; old || s.ckptSeq != 2 || s.truncated != 2 || s.entriesSinceCkpt != 1 {
		t.Fatalf("after the failed fsync: checkpoints %v (newest %d), truncated %d, entries since %d", s.ckpts, s.ckptSeq, s.truncated, s.entriesSinceCkpt)
	}
}

// TestRestoredMarkIsKept: the mark an admin restore leaves at the new head is
// valid, and neither the holder's interval tick at an unchanged head nor a
// later clean mark lowers its state; only another restored put replaces it.
func TestRestoredMarkIsKept(t *testing.T) {
	e := newEnv(t, 0)
	ep := e.exclusiveWithHistory()
	wantStatus(t, e.json("POST", "/snapshots", rwKey, snapshotRequest{Seq: 3, Kind: SnapshotNamed, State: SnapshotRestored, Epoch: ep}), 204, "")
	before := e.marks()
	for _, req := range []snapshotRequest{
		{Seq: 3, Kind: SnapshotAuto, State: SnapshotPaused, Epoch: ep},
		{Seq: 3, Kind: SnapshotNamed, State: SnapshotClean, Epoch: ep},
	} {
		wantStatus(t, e.json("POST", "/snapshots", rwKey, req), 204, "")
		after := e.marks()
		if len(after.Snapshots) != 1 || after.Snapshots[0].State != SnapshotRestored || after.Generation != before.Generation {
			t.Fatalf("restored mark after %+v: %+v (generation %d, was %d)", req, after.Snapshots, after.Generation, before.Generation)
		}
	}
	wantStatus(t, e.json("POST", "/snapshots", rwKey, snapshotRequest{Seq: 3, Kind: SnapshotNamed, State: SnapshotRestored, Epoch: ep}), 204, "")
	if got := e.marks(); got.Generation == before.Generation {
		t.Fatalf("a restored put did not replace its mark: %+v", got)
	}
}

// Only the newest restore stays marked: a new restored mark removes the older
// ones (they would pile up to the mark limit), leaves every other mark alone,
// and carries a higher generation than the one it replaced.
func TestOnlyTheNewestRestoredMarkStays(t *testing.T) {
	e := newEnv(t, 0)
	ep := e.exclusiveWithHistory()
	put := func(seq uint64, kind, state string) {
		t.Helper()
		wantStatus(t, e.json("POST", "/snapshots", rwKey, snapshotRequest{Seq: seq, Kind: kind, State: state, Epoch: ep}), 204, "")
	}
	put(1, SnapshotNamed, SnapshotClean)
	put(2, SnapshotNamed, SnapshotRestored)
	first := e.marks()
	var firstGen uint64
	for _, m := range first.Snapshots {
		if m.Seq == 2 {
			firstGen = m.Gen
		}
	}
	put(3, SnapshotNamed, SnapshotRestored)
	got := e.marks()
	seqs := map[uint64]string{}
	for _, m := range got.Snapshots {
		seqs[m.Seq] = m.State
		if m.State == SnapshotRestored && m.Gen <= firstGen {
			t.Fatalf("the new restored mark has generation %d, not above the replaced one's %d", m.Gen, firstGen)
		}
	}
	if len(seqs) != 2 || seqs[1] != SnapshotClean || seqs[3] != SnapshotRestored {
		t.Fatalf("marks after a second restore: %v, want 1 clean and 3 restored only", seqs)
	}
	// A restore at the same seq again (a no-op restore) is a new generation.
	put(3, SnapshotNamed, SnapshotRestored)
	again := e.marks()
	if len(again.Snapshots) != 2 || again.Generation <= got.Generation {
		t.Fatalf("a re-put restored mark kept its generation: %+v (was %d)", again, got.Generation)
	}
}

// TestNoOpRestoreKeepsTheNamedMark: a restore that appended nothing marks
// the head a named mark already holds; the named mark keeps its label and
// time and takes the restored state with a new generation.
func TestNoOpRestoreKeepsTheNamedMark(t *testing.T) {
	s, _, _ := newStore(t)
	ep, _, err := s.Acquire("holder", time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	mustAppend(t, s, put("a", "", "a1"))
	label := strings.Repeat("l", 64)
	if err := s.PutSnapshot(Snapshot{Seq: 1, Kind: SnapshotNamed, State: SnapshotClean, LabelSealed: label}, ep); err != nil {
		t.Fatal(err)
	}
	before, gen, _ := s.Snapshots()
	if err := s.PutSnapshot(Snapshot{Seq: 1, Kind: SnapshotNamed, State: SnapshotRestored}, ep); err != nil {
		t.Fatal(err)
	}
	after, genAfter, _ := s.Snapshots()
	if len(after) != 1 || after[0].LabelSealed != label || !after[0].Time.Equal(before[0].Time) || after[0].Kind != SnapshotNamed ||
		after[0].State != SnapshotRestored || after[0].Gen != genAfter || genAfter != gen+1 {
		t.Fatalf("after a no-op restore: %+v gen %d (before %+v gen %d)", after, genAfter, before, gen)
	}
}
