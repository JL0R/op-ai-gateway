// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package usage

import (
	"context"
	"testing"
	"time"
)

func TestRecorderAccountSnapshots(t *testing.T) {
	r := NewRecorder()
	ctx := context.Background()
	now := time.Date(2027, 1, 1, 12, 0, 0, 0, time.UTC)
	for _, e := range []Event{
		{ID: "e2", AccountID: "va", CreatedAt: now},
		{ID: "e1", AccountID: "va", CreatedAt: now},
		{ID: "e3", AccountID: "va", CreatedAt: now.Add(time.Second)},
	} {
		_ = r.Record(e)
	}
	rows, err := r.VendorRowsForSnapshot(ctx, "va", true, time.Time{}, "", 10)
	if err != nil || len(rows) != 3 || rows[0].ID != "e1" || rows[1].ID != "e2" || rows[2].ID != "e3" {
		t.Fatalf("rows = %+v, %v; want e1 e2 e3", rows, err)
	}
	if err := r.WriteAccountSnapshots(ctx, []RowSnapshot{{EventID: "e1", Snapshot: AccountSnapshot{Name: "A"}}}); err != nil {
		t.Fatal(err)
	}
	rows, _ = r.VendorRowsForSnapshot(ctx, "va", true, time.Time{}, "", 10)
	if len(rows) != 2 {
		t.Fatalf("after write: %d rows, want 2", len(rows))
	}
	rows, _ = r.VendorRowsForSnapshot(ctx, "va", false, time.Time{}, "", 10)
	if len(rows) != 3 || rows[0].ID != "e1" || rows[0].AccountSnapshot == nil {
		t.Fatalf("all rows after write = %+v, want e1 (snapshotted) e2 e3", rows)
	}
}
