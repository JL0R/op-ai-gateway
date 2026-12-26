// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package areas

import (
	"bytes"
	"context"
	"errors"
	"maps"
	"slices"
	"testing"
	"time"
)

// exclusiveClient is the gateway's own (system) writable client of the test
// area as an exclusive area: the access its compaction of an exclusive area
// runs with.
func (e *testEnv) exclusiveClient() *Client {
	e.t.Helper()
	acc := e.access(true)
	acc.Exclusive, acc.System = true, true
	return e.clientFor(acc)
}

// TestCompactionKeepsNamedSnapshotsAndPrunesAutoMarks: an area with marks
// retains the marks and the head instead of every record. A named mark 40
// days old is kept with its state's chunks; an auto mark 40 days old is
// outside the retention and deleted once the compaction succeeded.
func TestCompactionKeepsNamedSnapshotsAndPrunesAutoMarks(t *testing.T) {
	env := newTestEnv(t)
	ctx := context.Background()
	now := env.clock.Now()
	env.clock.Advance(-40 * 24 * time.Hour)
	env.fake.setClock(env.clock.Now)
	c := env.exclusiveClient()

	named := mustWrite(t, c, "/db.bin", []byte("state the user named"), WriteOptions{})
	env.fake.putMark(1, MarkNamed, env.clock.Now())
	env.clock.Advance(time.Minute)
	auto := mustWrite(t, c, "/db.bin", []byte("an old interval state"), WriteOptions{BaseVersion: "*"})
	env.fake.putMark(2, MarkAuto, env.clock.Now())
	env.clock.Advance(now.Sub(env.clock.Now()) - time.Hour)
	head := mustWrite(t, c, "/db.bin", []byte("the current state"), WriteOptions{BaseVersion: "*"})
	env.fake.putMark(3, MarkAuto, env.clock.Now())
	env.clock.Advance(time.Hour)

	before, _, _, _ := env.fake.state()
	namedTree := treeAt(t, env.keys, before, 0, nil, 1)
	res, err := c.Compact(ctx, testAreaID, now, DefaultRetention)
	if err != nil {
		t.Fatalf("Compact: %v", err)
	}
	after, ckptSeq, ckpt, chunks := env.fake.state()
	if got := treeAt(t, env.keys, after, ckptSeq, ckpt, 1); !maps.Equal(got, namedTree) {
		t.Fatalf("tree at the named mark = %v, want %v", got, namedTree)
	}
	if !chunks[named.Node.Chunks[0]] {
		t.Fatal("the chunk of the named mark's state was deleted")
	}
	if !chunks[head.Node.Chunks[0]] {
		t.Fatal("the head's chunk was deleted")
	}
	if chunks[auto.Node.Chunks[0]] {
		t.Fatal("the chunk only the expired auto mark used was kept")
	}
	var seqs []uint64
	for _, m := range env.fake.markList() {
		seqs = append(seqs, m.Seq)
	}
	if !slices.Equal(seqs, []uint64{1, 3}) {
		t.Fatalf("marks after compaction %v, want the named one and the recent auto one", seqs)
	}
	if res.DeletedMarks != 1 || res.DroppedEntries != 1 || res.CheckpointSeq != 1 {
		t.Fatalf("result %+v, want 1 mark deleted, the auto state's entry dropped, checkpoint at the named mark", res)
	}
}

// Without marks the area keeps retaining every record (phase 1), and a
// compaction that fails deletes no mark.
func TestCompactionWithoutMarksIsUnchangedAndFailureKeepsMarks(t *testing.T) {
	env := newTestEnv(t)
	ctx := context.Background()
	c := env.exclusiveClient()
	mustWrite(t, c, "/a.txt", []byte("one"), WriteOptions{})
	mustWrite(t, c, "/a.txt", []byte("two"), WriteOptions{BaseVersion: "*"})
	res, err := c.Compact(ctx, testAreaID, env.clock.Now(), DefaultRetention)
	if err != nil || res.DroppedEntries != 0 || res.DeletedMarks != 0 {
		t.Fatalf("Compact without marks = %+v, %v", res, err)
	}

	env.fake.putMark(1, MarkAuto, env.clock.Now().Add(-40*24*time.Hour))
	env.fake.mu.Lock()
	env.fake.failCompact = true
	env.fake.mu.Unlock()
	if _, err := c.Compact(ctx, testAreaID, env.clock.Now(), DefaultRetention); err == nil {
		t.Fatal("a failing compact request must fail the compaction")
	}
	if len(env.fake.markList()) != 1 {
		t.Fatal("a failed compaction deleted a mark")
	}
}

func TestRetainedMarks(t *testing.T) {
	now := time.Date(2026, 12, 22, 10, 15, 0, 0, time.UTC)
	marks := []Mark{
		{Seq: 2, Time: now.Add(-40 * 24 * time.Hour), Kind: MarkNamed},
		{Seq: 3, Time: now.Add(-40*24*time.Hour + time.Minute), Kind: MarkAuto}, // outside: no base state
		{Seq: 5, Time: now.Add(-10 * 24 * time.Hour), Kind: MarkAuto},           // daily band
		{Seq: 6, Time: now.Add(-10*24*time.Hour + time.Hour), Kind: MarkAuto},   // same day: wins
		{Seq: 8, Time: now.Add(-2 * time.Hour), Kind: MarkAuto},                 // all band
	}
	got := RetainedMarks(marks, 9, now, DefaultRetention)
	if want := []uint64{2, 6, 8, 9}; !slices.Equal(got, want) {
		t.Fatalf("RetainedMarks = %v, want %v", got, want)
	}
	// A shorter per-area retention lets the daily mark go too.
	short := Retention{All: time.Hour, Hourly: 24 * time.Hour, Daily: 48 * time.Hour}
	if got := RetainedMarks(marks, 9, now, short); !slices.Equal(got, []uint64{2, 8, 9}) {
		t.Fatalf("RetainedMarks with a short retention = %v", got)
	}
}

// TestRetainedMarksKeepADemotedRestore: the storage server demotes a
// superseded restore to an auto mark that stays in the restored state.
// Retention treats it as any auto mark: kept while inside the all band (a
// restore point the admin can still go back to), dropped once it is outside
// every band; the newest restore, named, stays.
func TestRetainedMarksKeepADemotedRestore(t *testing.T) {
	now := time.Date(2026, 12, 22, 10, 15, 0, 0, time.UTC)
	marks := []Mark{
		{Seq: 5, Time: now.Add(-2 * time.Hour), Kind: MarkAuto, State: MarkRestored}, // demoted
		{Seq: 7, Time: now.Add(-time.Hour), Kind: MarkNamed, State: MarkRestored},    // the newest restore
	}
	if got, want := RetainedMarks(marks, 9, now, DefaultRetention), []uint64{5, 7, 9}; !slices.Equal(got, want) {
		t.Fatalf("RetainedMarks inside the all band = %v, want %v", got, want)
	}
	later := now.Add(DefaultRetention.Daily + 48*time.Hour)
	if got, want := RetainedMarks(marks, 9, later, DefaultRetention), []uint64{7, 9}; !slices.Equal(got, want) {
		t.Fatalf("RetainedMarks outside every band = %v, want %v", got, want)
	}
	_, stale := markRetention(marks, 0, 9, later, DefaultRetention)
	if len(stale) != 1 || stale[0].Seq != 5 {
		t.Fatalf("stale marks = %+v, want the demoted restore at 5", stale)
	}
}

// TestRetainedMarksPreferTheCleanest: an hourly or daily slot keeps its
// cleanest mark (clean > restored > paused > torn), the newest among equals,
// not just its newest one.
func TestRetainedMarksPreferTheCleanest(t *testing.T) {
	now := time.Date(2026, 12, 22, 10, 15, 0, 0, time.UTC)
	hour := now.Add(-3 * 24 * time.Hour).Truncate(time.Hour)      // the hourly band
	day := now.Add(-10 * 24 * time.Hour).Truncate(24 * time.Hour) // the daily band
	marks := []Mark{
		{Seq: 10, Time: hour.Add(10 * time.Minute), Kind: MarkAuto, State: MarkPaused},
		{Seq: 11, Time: hour.Add(20 * time.Minute), Kind: MarkAuto, State: MarkClean},
		{Seq: 12, Time: hour.Add(30 * time.Minute), Kind: MarkAuto, State: MarkClean}, // newest clean: kept
		{Seq: 13, Time: hour.Add(40 * time.Minute), Kind: MarkAuto, State: MarkTorn},
		{Seq: 14, Time: hour.Add(50 * time.Minute), Kind: MarkAuto, State: MarkPaused},
		{Seq: 3, Time: day.Add(time.Hour), Kind: MarkAuto, State: MarkRestored}, // kept over paused and torn
		{Seq: 4, Time: day.Add(2 * time.Hour), Kind: MarkAuto, State: MarkPaused},
		{Seq: 5, Time: day.Add(3 * time.Hour), Kind: MarkAuto, State: MarkTorn},
	}
	slices.SortFunc(marks, func(a, b Mark) int { return int(a.Seq) - int(b.Seq) })
	if got, want := RetainedMarks(marks, 20, now, DefaultRetention), []uint64{3, 12, 20}; !slices.Equal(got, want) {
		t.Fatalf("RetainedMarks = %v, want %v", got, want)
	}
}

// TestGatewayWriteToLeasedAreaIsLeased: a gateway write without the lease's
// epoch to an exclusive area another holder leases is files.leased, and so
// is one with a stale epoch; with its own lease the gateway writes.
func TestGatewayWriteToLeasedAreaIsLeased(t *testing.T) {
	env := newTestEnv(t)
	env.fake.setClock(env.clock.Now)
	ctx := context.Background()
	c := env.client(true)
	env.fake.setLease("server-1/instance-1", 5, env.clock.Now().Add(30*time.Second))

	_, err := c.Write(ctx, testAreaID, "/x.txt", bytes.NewReader([]byte("x")), WriteOptions{})
	if !errors.Is(err, ErrLeased) || Code(err) != "files.leased" {
		t.Fatalf("write to a leased area = %v, want files.leased", err)
	}
	if _, err := c.Write(WithLeaseEpoch(ctx, 4), testAreaID, "/x.txt", bytes.NewReader([]byte("x")), WriteOptions{}); !errors.Is(err, ErrLeased) {
		t.Fatalf("write with a stale epoch = %v, want files.leased", err)
	}
	if _, err := c.AcquireLease(ctx, testAreaID, "gateway-restore", 30*time.Second); !errors.Is(err, ErrLeased) {
		t.Fatalf("acquire while another holder leases = %v, want files.leased", err)
	}
	if env.fake.headSeq() != 0 {
		t.Fatal("a refused write was stored")
	}
	l, err := c.LeaseOf(ctx, testAreaID)
	if err != nil || l.Holder != "server-1/instance-1" || l.Epoch != 5 {
		t.Fatalf("lease = %+v, %v", l, err)
	}

	// The holder's lease lapses; the gateway takes it and writes with it.
	env.clock.Advance(31 * time.Second)
	got, err := c.AcquireLease(ctx, testAreaID, "gateway-restore", 30*time.Second)
	if err != nil || got.Epoch != 6 || got.Holder != "gateway-restore" {
		t.Fatalf("acquire = %+v, %v", got, err)
	}
	if _, err := c.Write(WithLeaseEpoch(ctx, got.Epoch), testAreaID, "/x.txt", bytes.NewReader([]byte("x")), WriteOptions{}); err != nil {
		t.Fatalf("write with the gateway's lease: %v", err)
	}
	if _, err := c.RenewLease(ctx, testAreaID, got.Epoch); err != nil {
		t.Fatalf("renew: %v", err)
	}
	if err := c.ReleaseLease(ctx, testAreaID, got.Epoch); err != nil {
		t.Fatalf("release: %v", err)
	}
	if _, err := c.RenewLease(ctx, testAreaID, got.Epoch); !errors.Is(err, ErrLeased) {
		t.Fatalf("renew after release = %v, want files.leased", err)
	}
	// Only the gateway itself breaks a lease: a user's writable access is
	// not enough.
	if _, err := c.BreakLease(ctx, testAreaID); !errors.Is(err, ErrReadOnly) {
		t.Fatalf("break by a user caller = %v, want ErrReadOnly", err)
	}
	if e, err := env.exclusiveClient().BreakLease(ctx, testAreaID); err != nil || e != 7 {
		t.Fatalf("break by the system caller = %d, %v", e, err)
	}
	// A read-only caller cannot take or break the lease.
	ro := env.client(false)
	if _, err := ro.AcquireLease(ctx, testAreaID, "x", 30*time.Second); !errors.Is(err, ErrReadOnly) {
		t.Fatalf("read-only acquire = %v", err)
	}
	if _, err := ro.BreakLease(ctx, testAreaID); !errors.Is(err, ErrReadOnly) {
		t.Fatalf("read-only break = %v", err)
	}
}

// A storage server that predates snapshot marks answers their route with 404
// area.not_found; compaction treats it as an area without marks.
func TestCompactionOnAStorageServerWithoutMarks(t *testing.T) {
	env := newTestEnv(t)
	ctx := context.Background()
	c := env.exclusiveClient()
	mustWrite(t, c, "/a.txt", []byte("one"), WriteOptions{})
	env.fake.mu.Lock()
	env.fake.noMarks = true
	env.fake.mu.Unlock()
	if res, err := c.Compact(ctx, testAreaID, env.clock.Now(), DefaultRetention); err != nil || res.DeletedMarks != 0 {
		t.Fatalf("Compact against an older storage server = %+v, %v", res, err)
	}
	// Such a server does not know the marks generation: no request carries it.
	for _, req := range env.fake.compactRequests() {
		if req.MarksGeneration != nil {
			t.Fatalf("compact request to an older server carries a marks generation: %+v", req)
		}
	}
}

// writeThreeStates writes three versions of one file, the first two 40 days
// before now, and marks the first and the second auto at their write times
// (both outside the default retention), the head auto now.
func writeThreeStates(t *testing.T, env *testEnv, c *Client) (now time.Time) {
	t.Helper()
	now = env.clock.Now()
	env.clock.Advance(-40 * 24 * time.Hour)
	env.fake.setClock(env.clock.Now)
	mustWrite(t, c, "/db.bin", []byte("first"), WriteOptions{})
	env.fake.putMark(1, MarkAuto, env.clock.Now())
	env.clock.Advance(time.Minute)
	mustWrite(t, c, "/db.bin", []byte("second"), WriteOptions{BaseVersion: "*"})
	env.fake.putMark(2, MarkAuto, env.clock.Now())
	env.clock.Advance(now.Sub(env.clock.Now()))
	mustWrite(t, c, "/db.bin", []byte("head"), WriteOptions{BaseVersion: "*"})
	env.fake.putMark(3, MarkAuto, env.clock.Now())
	return now
}

// TestCompactionIgnoresMarksOfASharedArea: a shared area never switches to
// mark retention, even when its storage server holds marks for it (which it
// refuses to take): its journal retention applies and no mark is deleted.
func TestCompactionIgnoresMarksOfASharedArea(t *testing.T) {
	env := newTestEnv(t)
	c := env.client(true)
	now := writeThreeStates(t, env, c)
	res, err := c.Compact(context.Background(), testAreaID, now, DefaultRetention)
	if err != nil {
		t.Fatalf("Compact: %v", err)
	}
	// Journal retention keeps the newest record older than the window as
	// its base (seq 2); mark retention would have kept only the head (3).
	if res.CheckpointSeq != 2 || res.DeletedMarks != 0 || len(env.fake.markList()) != 3 {
		t.Fatalf("compaction of a shared area with marks = %+v, marks %v", res, env.fake.markList())
	}
	for _, req := range env.fake.compactRequests() {
		if req.MarksGeneration != nil {
			t.Fatalf("a shared area's compact request carries a marks generation: %+v", req)
		}
	}
}

// TestCompactionPlansAgainWhenAMarkBelowTheHeadChanges: a mark named after
// the compaction listed the marks, at a state the plan would drop, makes the
// storage server refuse the planned checkpoint; the compaction plans again
// right away and keeps the new mark's state.
func TestCompactionPlansAgainWhenAMarkBelowTheHeadChanges(t *testing.T) {
	env := newTestEnv(t)
	ctx := context.Background()
	c := env.exclusiveClient()
	now := writeThreeStates(t, env, c)
	before, _, _, _ := env.fake.state()
	secondTree := treeAt(t, env.keys, before, 0, nil, 2)
	var once bool
	env.fake.mu.Lock()
	env.fake.afterMarksListed = func() {
		if !once {
			once = true
			env.fake.putMark(2, MarkNamed, now)
		}
	}
	env.fake.mu.Unlock()

	res, err := c.Compact(ctx, testAreaID, now, DefaultRetention)
	if err != nil {
		t.Fatalf("Compact: %v", err)
	}
	after, ckptSeq, ckpt, _ := env.fake.state()
	if got := treeAt(t, env.keys, after, ckptSeq, ckpt, 2); !maps.Equal(got, secondTree) {
		t.Fatalf("tree at the newly named mark = %v, want %v", got, secondTree)
	}
	if res.DeletedMarks != 1 || res.CheckpointSeq != 2 {
		t.Fatalf("result %+v, want the stale auto mark 1 deleted and the checkpoint at the named mark", res)
	}
	env.fake.mu.Lock()
	lists, puts := env.fake.marksLists, env.fake.ckptPuts
	env.fake.mu.Unlock()
	if lists != 2 || puts != 1 {
		t.Fatalf("%d marks listings and %d checkpoints stored, want 2 plans and only the second plan's checkpoint", lists, puts)
	}
}

// TestCompactionGivesUpAfterThreePlans: when every plan is overtaken by a
// mark below the head, the run ends after maxMarksAttempts plans with
// ErrUnavailable, having changed nothing.
func TestCompactionGivesUpAfterThreePlans(t *testing.T) {
	env := newTestEnv(t)
	ctx := context.Background()
	c := env.exclusiveClient()
	now := writeThreeStates(t, env, c)
	before, _, _, _ := env.fake.state()
	env.fake.mu.Lock()
	env.fake.afterMarksListed = func() { env.fake.putMark(2, MarkNamed, now) }
	env.fake.mu.Unlock()

	if _, err := c.Compact(ctx, testAreaID, now, DefaultRetention); !errors.Is(err, ErrUnavailable) || !errors.Is(err, errMarksChanged) {
		t.Fatalf("Compact overtaken by every plan = %v, want ErrUnavailable", err)
	}
	if after, ckptSeq, _, _ := env.fake.state(); ckptSeq != 0 || len(after) != len(before) {
		t.Fatalf("a refused compaction stored checkpoint %d or changed the journal", ckptSeq)
	}
	env.fake.mu.Lock()
	lists := env.fake.marksLists
	env.fake.mu.Unlock()
	if lists != maxMarksAttempts || len(env.fake.markDeletesList()) != 0 {
		t.Fatalf("%d plans, %v mark deletes; want %d plans and none", lists, env.fake.markDeletesList(), maxMarksAttempts)
	}
}

// TestIntervalMarksDuringACompactionDoNotRefuseIt: the holder's interval
// ticks (an auto mark re-put at the head) while a compaction runs, after
// its listing and between its steps, do not refuse it: one plan suffices.
func TestIntervalMarksDuringACompactionDoNotRefuseIt(t *testing.T) {
	env := newTestEnv(t)
	ctx := context.Background()
	c := env.exclusiveClient()
	now := writeThreeStates(t, env, c)
	tick := func() { env.fake.putMark(3, MarkAuto, env.clock.Now()) }
	env.fake.mu.Lock()
	env.fake.afterMarksListed, env.fake.afterCompact = tick, tick
	env.fake.mu.Unlock()

	res, err := c.Compact(ctx, testAreaID, now, DefaultRetention)
	if err != nil {
		t.Fatalf("Compact with interval marks: %v", err)
	}
	env.fake.mu.Lock()
	lists := env.fake.marksLists
	env.fake.mu.Unlock()
	if lists != 1 || res.CheckpointSeq != 3 || res.DeletedMarks != 2 {
		t.Fatalf("%d plans, result %+v; want one plan, the checkpoint at the head and both stale auto marks deleted", lists, res)
	}
}

// TestCompactionKeepsAMarkPromotedAfterTheJournalCompaction: a stale auto
// mark promoted to named between the journal compaction and its deletion
// stays: the delete names the mark it planned with.
func TestCompactionKeepsAMarkPromotedAfterTheJournalCompaction(t *testing.T) {
	env := newTestEnv(t)
	ctx := context.Background()
	c := env.exclusiveClient()
	now := writeThreeStates(t, env, c)
	env.fake.mu.Lock()
	env.fake.afterCompact = func() { env.fake.putMark(1, MarkNamed, now) }
	env.fake.mu.Unlock()

	res, err := c.Compact(ctx, testAreaID, now, DefaultRetention)
	if err != nil {
		t.Fatalf("Compact: %v", err)
	}
	got := env.fake.markList()
	if len(got) != 2 || got[0].Seq != 1 || got[0].Kind != MarkNamed || got[1].Seq != 3 {
		t.Fatalf("marks %v, want the promoted mark 1 and the head mark 3 (only the stale auto mark 2 deleted)", got)
	}
	if !slices.Equal(env.fake.markDeletesList(), []uint64{1, 2}) || res.DeletedMarks != 2 {
		t.Fatalf("delete requests %v, result %+v", env.fake.markDeletesList(), res)
	}
}

// A compare-and-break ends the lease only while its epoch is the expected one;
// an unconditional break and an old caller's (no epoch) keep ending it.
func TestBreakLeaseIfComparesTheEpoch(t *testing.T) {
	env := newTestEnv(t)
	ctx := context.Background()
	c := env.exclusiveClient()
	held, err := c.AcquireLease(ctx, testAreaID, "srv/ctr", 30*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	// The run the caller saw ended and a new one took the lease.
	if err := c.ReleaseLease(ctx, testAreaID, held.Epoch); err != nil {
		t.Fatal(err)
	}
	next, err := c.AcquireLease(ctx, testAreaID, "srv/ctr", 30*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	epoch, broken, err := c.BreakLeaseIf(ctx, testAreaID, held.Epoch)
	if err != nil || broken || epoch != next.Epoch {
		t.Fatalf("break of a stale epoch = %d, %v, %v; want the live epoch %d and no break", epoch, broken, err, next.Epoch)
	}
	if l, err := c.LeaseOf(ctx, testAreaID); err != nil || l.Holder != "srv/ctr" || l.Epoch != next.Epoch {
		t.Fatalf("the live lease was touched: %+v, %v", l, err)
	}
	epoch, broken, err = c.BreakLeaseIf(ctx, testAreaID, next.Epoch)
	if err != nil || !broken || epoch != next.Epoch+1 {
		t.Fatalf("break of the observed epoch = %d, %v, %v", epoch, broken, err)
	}
	if l, _ := c.LeaseOf(ctx, testAreaID); l.Holder != "" {
		t.Fatalf("the lease survived the break: %+v", l)
	}
}

// MarkHead puts a named mark of the given state at the head under the epoch.
func TestMarkHeadPutsARestoredMark(t *testing.T) {
	env := newTestEnv(t)
	ctx := context.Background()
	c := env.exclusiveClient()
	l, err := c.AcquireLease(ctx, testAreaID, "gateway-restore/x", 30*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	ctx = WithLeaseEpoch(ctx, l.Epoch)
	if seq, err := c.MarkHead(ctx, testAreaID, MarkRestored); err != nil || seq != 0 {
		t.Fatalf("an empty area got a mark: %d, %v", seq, err)
	}
	mustWrite(t, c, "/a.txt", []byte("a"), WriteOptions{})
	seq, err := c.MarkHead(ctx, testAreaID, MarkRestored)
	if err != nil || seq == 0 || seq != env.fake.headSeq() {
		t.Fatalf("MarkHead = %d, %v; want the head %d", seq, err, env.fake.headSeq())
	}
	marks, err := c.Marks(ctx, testAreaID)
	if err != nil || len(marks) != 1 || marks[0].Seq != seq || marks[0].State != MarkRestored || marks[0].Kind != MarkNamed {
		t.Fatalf("marks = %+v, %v", marks, err)
	}
	if env.fake.lastMarkEpoch != l.Epoch {
		t.Fatalf("the mark carried epoch %d, want the lease's %d", env.fake.lastMarkEpoch, l.Epoch)
	}
}
