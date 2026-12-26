// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package areaclient

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"net/http"
	"net/http/httptest"
	"op-ai-server-agent/internal/areastore"
	"op-ai-server-agent/internal/transfer"
	"strings"
	"testing"
	"time"
)

// exclusiveStore serves one exclusive area from the real storage server
// code and returns a read-write and an admin client for it.
func exclusiveStore(t *testing.T) (rw, admin *Client) {
	t.Helper()
	svc := areastore.New(t.TempDir(), time.Now)
	t.Cleanup(func() { _ = svc.Close() })
	grant := transfer.AreaGrant{AreaID: testArea, Exclusive: true}
	for _, k := range []struct{ secret, access string }{{testAdmin, "admin"}, {testRW, "rw"}} {
		sum := sha256.Sum256([]byte(k.secret))
		grant.Keys = append(grant.Keys, transfer.AreaKey{SecretSHA256: hex.EncodeToString(sum[:]), Access: k.access})
	}
	svc.Apply(transfer.Document{Storage: &transfer.StorageSection{Areas: []transfer.AreaGrant{grant}}})
	srv := httptest.NewServer(svc.Handler())
	t.Cleanup(srv.Close)
	keys := testKeys(t)
	return New(Target{BaseURL: srv.URL, Secret: testRW}, keys, nil), New(Target{BaseURL: srv.URL, Secret: testAdmin}, keys, nil)
}

func mustPutEntry(t *testing.T, c *Client, path string) Entry {
	t.Helper()
	e, err := c.PutEntry(path, Node{Type: TypeFile, MTime: time.Now()}, "", "agent 01234567")
	if err != nil {
		t.Fatal(err)
	}
	return e
}

func TestLeaseCallsAgainstRealStore(t *testing.T) {
	ctx := context.Background()
	rw, admin := exclusiveStore(t)
	e1 := mustPutEntry(t, rw, "/a.txt")

	if _, _, err := rw.Append(ctx, []Entry{e1}, 0); !errors.Is(err, ErrFenced) {
		t.Fatalf("append without a lease: %v", err)
	}
	l, err := rw.Acquire(ctx, "server-1/instance-1", 30*time.Second)
	if err != nil || l.Epoch == 0 || l.Holder != "server-1/instance-1" || time.Until(l.ExpiresAt) < 25*time.Second {
		t.Fatalf("acquire %+v %v", l, err)
	}
	var leased *LeasedError
	if _, err := rw.Acquire(ctx, "server-2/instance-1", 30*time.Second); !errors.As(err, &leased) || !errors.Is(err, ErrLeased) ||
		leased.Holder != "server-1/instance-1" || leased.ExpiresIn <= 0 {
		t.Fatalf("acquire by another holder: %v", err)
	}
	if _, _, err := rw.Append(ctx, []Entry{e1}, l.Epoch); err != nil {
		t.Fatalf("append with the epoch: %v", err)
	}
	exp, err := rw.Renew(ctx, l.Epoch)
	if err != nil || exp.Before(l.ExpiresAt) {
		t.Fatalf("renew %v %v", exp, err)
	}
	got, err := rw.Lease(ctx)
	if err != nil || got.Holder != l.Holder || got.Epoch != l.Epoch {
		t.Fatalf("lease %+v %v", got, err)
	}

	if _, err := rw.Break(ctx); !errors.Is(err, ErrReadOnly) {
		t.Fatalf("break with a rw key: %v", err)
	}
	broken, err := admin.Break(ctx)
	if err != nil || broken <= l.Epoch {
		t.Fatalf("break %d %v", broken, err)
	}
	if _, err := rw.Renew(ctx, l.Epoch); !errors.Is(err, ErrFenced) {
		t.Fatalf("renew after the break: %v", err)
	}
	e2 := mustPutEntry(t, rw, "/b.txt")
	var se *StorageError
	if _, _, err := rw.Append(ctx, []Entry{e2}, l.Epoch); !errors.Is(err, ErrFenced) || !errors.As(err, &se) || se.Code != "area.fenced" {
		t.Fatalf("append after the break: %v", err)
	}

	l2, err := rw.Acquire(ctx, "server-2/instance-1", 30*time.Second)
	if err != nil || l2.Epoch <= broken {
		t.Fatalf("acquire after the break %+v %v", l2, err)
	}
	if err := rw.Release(ctx, l.Epoch); err != nil { // stale: no-op
		t.Fatalf("stale release: %v", err)
	}
	if err := rw.Release(ctx, l2.Epoch); err != nil {
		t.Fatalf("release: %v", err)
	}
	if got, err := rw.Lease(ctx); err != nil || got.Holder != "" || got.Epoch != l2.Epoch || !got.ExpiresAt.IsZero() {
		t.Fatalf("lease after release %+v %v", got, err)
	}
	if _, err := rw.Acquire(ctx, "", 30*time.Second); err == nil {
		t.Fatal("an empty holder must be refused")
	}
}

func TestSnapshotCallsAgainstRealStore(t *testing.T) {
	ctx := context.Background()
	rw, admin := exclusiveStore(t)
	l, err := rw.Acquire(ctx, "holder", time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	seq, _, err := rw.Append(ctx, []Entry{mustPutEntry(t, rw, "/a.txt")}, l.Epoch)
	if err != nil {
		t.Fatal(err)
	}
	label := strings.Repeat("s", 64)
	if err := rw.PutSnapshot(ctx, Snapshot{Seq: seq, Kind: SnapshotAuto, State: SnapshotPaused, LabelSealed: label}, l.Epoch+1); !errors.Is(err, ErrFenced) {
		t.Fatalf("a mark with a stale epoch: %v", err)
	}
	if err := rw.PutSnapshot(ctx, Snapshot{Seq: seq, Kind: SnapshotAuto, State: SnapshotPaused, LabelSealed: label}, l.Epoch); err != nil {
		t.Fatal(err)
	}
	if err := rw.PutSnapshot(ctx, Snapshot{Seq: seq + 1, Kind: SnapshotAuto, State: SnapshotPaused}, l.Epoch); err == nil {
		t.Fatal("a mark past the head must be refused")
	}
	marks, gen, err := rw.Snapshots(ctx)
	if err != nil || len(marks) != 1 || marks[0].Seq != seq || marks[0].Kind != SnapshotAuto ||
		marks[0].State != SnapshotPaused || marks[0].LabelSealed != label || marks[0].Time.IsZero() || gen != 2 {
		t.Fatalf("marks %+v gen %d %v", marks, gen, err)
	}
	if err := rw.DeleteSnapshot(ctx, seq, nil); !errors.Is(err, ErrReadOnly) {
		t.Fatalf("delete with a rw key: %v", err)
	}
	// A conditional delete of a mark changed since it was read keeps it.
	stale := marks[0]
	stale.Time = stale.Time.Add(-time.Second)
	if err := admin.DeleteSnapshot(ctx, seq, &stale); err != nil {
		t.Fatal(err)
	}
	if marks, _, err := rw.Snapshots(ctx); err != nil || len(marks) != 1 {
		t.Fatalf("marks after a stale conditional delete %+v %v", marks, err)
	}
	if err := admin.DeleteSnapshot(ctx, seq, &marks[0]); err != nil {
		t.Fatal(err)
	}
	if marks, _, err := rw.Snapshots(ctx); err != nil || len(marks) != 0 {
		t.Fatalf("marks after delete %+v %v", marks, err)
	}
}

func TestSnapshotOnSharedAreaIsNotExclusive(t *testing.T) {
	ctx := context.Background()
	rw, _ := realStore(t)
	seq, _, err := rw.Append(ctx, []Entry{mustPutEntry(t, rw, "/a.txt")}, 0)
	if err != nil {
		t.Fatal(err)
	}
	if err := rw.PutSnapshot(ctx, Snapshot{Seq: seq, Kind: SnapshotNamed, State: SnapshotClean}, 1); !errors.Is(err, ErrNotExclusive) {
		t.Fatalf("a mark on a shared area: %v", err)
	}
}

// TestSnapshotRefusalsAreTheirOwnErrors: the mark limit, a stale marks
// generation and a purged area each come back as their own error, never as
// ErrUnavailable -- which a copy reads as an unreachable server and pauses on.
func TestSnapshotRefusalsAreTheirOwnErrors(t *testing.T) {
	for _, tc := range []struct {
		status int
		code   string
		want   error
	}{
		{http.StatusConflict, "area.snapshot_limit", ErrSnapshotLimit},
		{http.StatusConflict, "area.marks_changed", ErrMarksChanged},
		{http.StatusGone, "area.purged", ErrGone},
		{http.StatusGone, "area.journal_truncated", ErrTruncated},
	} {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(tc.status)
			_, _ = w.Write([]byte(`{"code":"` + tc.code + `"}`))
		}))
		cl := New(Target{BaseURL: srv.URL, Secret: testRW}, testKeys(t), nil)
		err := cl.PutSnapshot(context.Background(), Snapshot{Seq: 1, Kind: SnapshotAuto, State: SnapshotClean}, 1)
		srv.Close()
		if !errors.Is(err, tc.want) || errors.Is(err, ErrUnavailable) {
			t.Errorf("%d %s = %v, want %v and not ErrUnavailable", tc.status, tc.code, err, tc.want)
		}
	}
}
