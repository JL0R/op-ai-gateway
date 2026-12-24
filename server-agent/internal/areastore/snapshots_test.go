// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package areastore

import (
	"bytes"
	"encoding/json"
	"errors"
	"net/url"
	"os"
	"runtime"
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
	if len(got.Snapshots) != 2 || got.Snapshots[0].Seq != 1 || got.Snapshots[1].Seq != 3 || got.Generation != 2 {
		t.Fatalf("marks %+v", got)
	}
	first, second := got.Snapshots[0], got.Snapshots[1]
	if first.Kind != SnapshotNamed || first.State != SnapshotClean || first.LabelSealed != label || !first.Time.Equal(e.now) {
		t.Fatalf("named mark %+v", first)
	}
	if second.Kind != SnapshotAuto || second.State != SnapshotPaused || !second.Time.Equal(e.now.Add(-time.Minute)) {
		t.Fatalf("auto mark %+v", second)
	}

	// An auto mark at a marked seq replaces it (promotion to named too).
	wantStatus(t, e.json("POST", "/snapshots", rwKey, snapshotRequest{Seq: 3, Kind: SnapshotNamed, State: SnapshotTorn, Epoch: ep}), 204, "")
	// The marks and their generation survive a restart.
	e.restart(true)
	got = e.marks()
	if len(got.Snapshots) != 2 || got.Snapshots[1].Kind != SnapshotNamed || got.Snapshots[1].State != SnapshotTorn || got.Generation != 3 {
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
	if len(got.Snapshots) != 1 || got.Snapshots[0].Seq != 1 || got.Generation != 4 {
		t.Fatalf("marks after delete %+v", got)
	}
}

// TestNamedMarkIsNeverLowered: the holder's interval tick posts an auto mark
// at an unchanged head the user named; the mark stays named with its label
// and time, so retention never ages it out. Only its state follows.
func TestNamedMarkIsNeverLowered(t *testing.T) {
	e := newEnv(t, 0)
	ep := e.exclusiveWithHistory()
	wantStatus(t, e.json("POST", "/snapshots", rwKey, snapshotRequest{Seq: 3, Kind: SnapshotNamed, State: SnapshotClean, LabelSealed: "before upgrade", Epoch: ep}), 204, "")
	named := e.marks().Snapshots[0]
	e.advance(time.Minute)
	wantStatus(t, e.json("POST", "/snapshots", rwKey, snapshotRequest{Seq: 3, Kind: SnapshotAuto, State: SnapshotPaused, Epoch: ep}), 204, "")
	got := e.marks().Snapshots
	if len(got) != 1 || got[0].Kind != SnapshotNamed || got[0].LabelSealed != "before upgrade" || !got[0].Time.Equal(named.Time) || got[0].State != SnapshotPaused {
		t.Fatalf("named mark after an auto put %+v", got)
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
	if string(b) != "{\"generation\":0,\"snapshots\":[]}\n" {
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
	if got := e.marks(); len(got.Snapshots) != 0 || got.Generation != 0 {
		t.Fatalf("marks on a shared area %+v", got)
	}
}

// TestCompactAtMarksRefusedAfterMarksChanged: a compaction (its checkpoint
// and its journal compaction) planned at one marks generation is refused
// and changes nothing once a mark was put, promoted or deleted since.
func TestCompactAtMarksRefusedAfterMarksChanged(t *testing.T) {
	e := newEnv(t, 0)
	ep := e.exclusiveWithHistory()
	planned := e.marks().Generation
	// A mark arrives after the planning, at a seq the plan would drop.
	wantStatus(t, e.json("POST", "/snapshots", rwKey, snapshotRequest{Seq: 2, Kind: SnapshotAuto, State: SnapshotPaused, Epoch: ep}), 204, "")
	drop := []EntryRef{{Seq: 2, FileID: hChunkID("f"), VersionID: strings.Repeat("2", 32)}}
	wantStatus(t, e.json("POST", "/compact", adminKey, compactRequest{Drop: drop, MarksGeneration: &planned}), 409, codeMarksChanged)
	if recs, _, _ := e.storeOf(t).Read(2, 1); len(recs) != 1 || len(recs[0].Entries) != 1 {
		t.Fatalf("a refused compaction dropped the marked entry: %+v", recs)
	}
	// The checkpoint of such a plan is refused the same way.
	q := "?marks_generation=" + strconv.FormatUint(planned, 10)
	resp := e.do("PUT", "/checkpoints/3"+q, adminKey, bytes.NewReader([]byte("tree at 3")))
	if a := (&httpAnswer{status: resp.StatusCode, body: readBody(t, resp)}); a.status != 409 || a.code() != codeMarksChanged {
		t.Fatalf("checkpoint planned at an old marks generation: %d %s", a.status, a.body)
	}
	resp = e.do("PUT", "/checkpoints/3?marks_generation=x", adminKey, bytes.NewReader([]byte("tree at 3")))
	if resp.StatusCode != 400 {
		t.Fatalf("checkpoint with a bad marks generation: %d", resp.StatusCode)
	}
	_ = readBody(t, resp)
	// Planned at the current generation, both run.
	now := e.marks().Generation
	resp = e.do("PUT", "/checkpoints/3?marks_generation="+strconv.FormatUint(now, 10), adminKey, bytes.NewReader([]byte("tree at 3")))
	if a := (&httpAnswer{status: resp.StatusCode, body: readBody(t, resp)}); a.status != 204 {
		t.Fatalf("checkpoint at the current marks generation: %d %s", a.status, a.body)
	}
	wantStatus(t, e.json("POST", "/compact", adminKey, compactRequest{MarksGeneration: &now}), 204, "")
	// Without a generation (a shared area's compaction) nothing is checked.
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
	if err := s.PutSnapshot(Snapshot{Seq: 3, Kind: SnapshotAuto, State: SnapshotClean}, ep); !errors.Is(err, ErrSnapshotLimit) {
		t.Fatalf("mark over the limit: %v", err)
	}
	// Replacing an existing mark is no new mark.
	if err := s.PutSnapshot(Snapshot{Seq: 2, Kind: SnapshotNamed, State: SnapshotClean}, ep); err != nil {
		t.Fatalf("replace at the limit: %v", err)
	}
	if code := codeFor(ErrSnapshotLimit); code != codeSnapshotLimit || statusByCode[code] != 409 {
		t.Fatalf("limit maps to %s", code)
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
