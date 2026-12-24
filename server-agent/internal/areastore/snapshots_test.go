// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package areastore

import (
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"
)

func TestSnapshotMarksRoundTrip(t *testing.T) {
	e := newEnv(t, 0)
	for i, v := range []string{"1", "2", "3"} {
		base := ""
		if i > 0 {
			base = strings.Repeat([]string{"1", "2", "3"}[i-1], 32)
		}
		wantStatus(t, e.json("POST", "/journal", rwKey, appendRequest{Entries: []Entry{hEntry("f", v, base)}}), 200, "")
	}
	label := strings.Repeat("L", MaxSnapshotLabel)
	wantStatus(t, e.json("POST", "/snapshots", rwKey, snapshotRequest{Seq: 3, Kind: SnapshotAuto, State: SnapshotPaused}), 204, "")
	e.advance(time.Minute)
	wantStatus(t, e.json("POST", "/snapshots", rwKey, snapshotRequest{Seq: 1, Kind: SnapshotNamed, State: SnapshotClean, LabelSealed: label}), 204, "")

	var got struct {
		Snapshots []Snapshot `json:"snapshots"`
	}
	_ = json.Unmarshal(wantStatus(t, e.do("GET", "/snapshots", roKey, nil), 200, ""), &got)
	if len(got.Snapshots) != 2 || got.Snapshots[0].Seq != 1 || got.Snapshots[1].Seq != 3 {
		t.Fatalf("marks %+v", got.Snapshots)
	}
	first, second := got.Snapshots[0], got.Snapshots[1]
	if first.Kind != SnapshotNamed || first.State != SnapshotClean || first.LabelSealed != label || !first.Time.Equal(e.now) {
		t.Fatalf("named mark %+v", first)
	}
	if second.Kind != SnapshotAuto || second.State != SnapshotPaused || !second.Time.Equal(e.now.Add(-time.Minute)) {
		t.Fatalf("auto mark %+v", second)
	}

	// A mark at a marked seq replaces it.
	wantStatus(t, e.json("POST", "/snapshots", rwKey, snapshotRequest{Seq: 3, Kind: SnapshotNamed, State: SnapshotTorn}), 204, "")
	// The marks survive a restart.
	e.restart(false)
	got.Snapshots = nil
	_ = json.Unmarshal(wantStatus(t, e.do("GET", "/snapshots", roKey, nil), 200, ""), &got)
	if len(got.Snapshots) != 2 || got.Snapshots[1].Kind != SnapshotNamed || got.Snapshots[1].State != SnapshotTorn {
		t.Fatalf("marks after replace and restart %+v", got.Snapshots)
	}

	// Delete is admin only and idempotent.
	wantStatus(t, e.do("DELETE", "/snapshots/3", rwKey, nil), 403, codeForbidden)
	wantStatus(t, e.do("DELETE", "/snapshots/3", adminKey, nil), 204, "")
	wantStatus(t, e.do("DELETE", "/snapshots/3", adminKey, nil), 204, "")
	wantStatus(t, e.do("DELETE", "/snapshots/x", adminKey, nil), 400, codeInvalidRequest)
	got.Snapshots = nil
	_ = json.Unmarshal(wantStatus(t, e.do("GET", "/snapshots", roKey, nil), 200, ""), &got)
	if len(got.Snapshots) != 1 || got.Snapshots[0].Seq != 1 {
		t.Fatalf("marks after delete %+v", got.Snapshots)
	}
}

func TestSnapshotMarkValidation(t *testing.T) {
	e := newEnv(t, 0)
	wantStatus(t, e.json("POST", "/journal", rwKey, appendRequest{Entries: []Entry{hEntry("f", "1", "")}}), 200, "")
	for _, req := range []snapshotRequest{
		{Seq: 0, Kind: SnapshotAuto, State: SnapshotClean},
		{Seq: 2, Kind: SnapshotAuto, State: SnapshotClean}, // past the head
		{Seq: 1, Kind: "weekly", State: SnapshotClean},
		{Seq: 1, Kind: SnapshotAuto, State: "dirty"},
		{Seq: 1, Kind: SnapshotAuto, State: SnapshotClean, LabelSealed: strings.Repeat("L", MaxSnapshotLabel+1)},
	} {
		wantStatus(t, e.json("POST", "/snapshots", rwKey, req), 400, codeInvalidRequest)
	}
	wantStatus(t, e.json("POST", "/snapshots", roKey, snapshotRequest{Seq: 1, Kind: SnapshotAuto, State: SnapshotClean}), 403, codeForbidden)
	wantStatus(t, e.do("GET", "/snapshots", "", nil), 401, codeUnauthorized)
	b := wantStatus(t, e.do("GET", "/snapshots", roKey, nil), 200, "")
	if string(b) != "{\"snapshots\":[]}\n" {
		t.Fatalf("no marks: %s", b)
	}
}

func TestSnapshotMarkBelowTruncationAndLimit(t *testing.T) {
	s, _, _ := newStore(t)
	mustAppend(t, s, put("a", "", "a1"))
	mustAppend(t, s, put("a", "a1", "a2"))
	mustAppend(t, s, put("a", "a2", "a3"))
	if err := s.PutCheckpoint(2, strings.NewReader("tree at 2"), 9, 0); err != nil {
		t.Fatal(err)
	}
	if err := s.Compact(2, nil); err != nil {
		t.Fatal(err)
	}
	if err := s.PutSnapshot(Snapshot{Seq: 1, Kind: SnapshotAuto, State: SnapshotClean}); !errors.Is(err, ErrTruncated) {
		t.Fatalf("mark below the truncation: %v", err)
	}
	// The truncation point itself is the checkpoint's state.
	if err := s.PutSnapshot(Snapshot{Seq: 2, Kind: SnapshotAuto, State: SnapshotClean}); err != nil {
		t.Fatalf("mark at the checkpoint: %v", err)
	}

	defer func(n int) { snapshotLimit = n }(snapshotLimit)
	snapshotLimit = 1
	if err := s.PutSnapshot(Snapshot{Seq: 3, Kind: SnapshotAuto, State: SnapshotClean}); !errors.Is(err, ErrSnapshotLimit) {
		t.Fatalf("mark over the limit: %v", err)
	}
	// Replacing an existing mark is no new mark.
	if err := s.PutSnapshot(Snapshot{Seq: 2, Kind: SnapshotNamed, State: SnapshotClean}); err != nil {
		t.Fatalf("replace at the limit: %v", err)
	}
	if code := codeFor(ErrSnapshotLimit); code != codeSnapshotLimit || statusByCode[code] != 409 {
		t.Fatalf("limit maps to %s", code)
	}
}
