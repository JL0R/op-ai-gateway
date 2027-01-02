// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package portal

import (
	"context"
	"encoding/json"
	"op-ai-gateway/internal/routing"
	"slices"
	"testing"
	"time"
)

// selfHealJobs are the image copies onto serverID whose reason is
// self_heal, newest first.
func (x *switchFixture) selfHealJobs(t *testing.T, serverID string) []routing.StorageJob {
	t.Helper()
	jobs, err := x.e.routes.StorageJobsByTargetKind(x.e.ctx, serverID, routing.StorageJobCopy, false, 0)
	if err != nil {
		t.Fatal(err)
	}
	return slices.DeleteFunc(jobs, func(j routing.StorageJob) bool { return imageCopyReason(j) != ImageCopyReasonSelfHeal })
}

// wantSelfHeals checks that serverID has n self-heal copies, the newest of
// the version imageDigest(d), queued by the image-rollout system and on
// its way.
func (x *switchFixture) wantSelfHeals(t *testing.T, label, serverID, d string, n int) {
	t.Helper()
	jobs := x.selfHealJobs(t, serverID)
	if len(jobs) != n {
		t.Fatalf("%s: self-heal copies onto %s = %d (%+v), want %d", label, serverID, len(jobs), jobs, n)
	}
	if n == 0 {
		return
	}
	j := jobs[0]
	if _, digest, _ := imageCopyVersion(j); digest != imageDigest(d) || j.InitiatedBy != imageRolloutPrincipal.UserID ||
		routing.IsTerminalStorageJobState(j.State) {
		t.Fatalf("%s: newest self-heal onto %s = %+v (digest %s)", label, serverID, j, digest)
	}
}

func (x *switchFixture) healPass(t *testing.T, now time.Time) {
	t.Helper()
	if err := x.e.svc.HealWorkloadImageDrift(x.e.ctx, now); err != nil {
		t.Fatal(err)
	}
}

func (x *switchFixture) stallPass(t *testing.T, now time.Time) {
	t.Helper()
	if err := x.e.svc.DetectWorkloadImageStalls(x.e.ctx, now); err != nil {
		t.Fatal(err)
	}
}

// imageStateOn is the state of the version imageDigest(d) on serverID at
// the service clock; ok is false for none.
func (x *switchFixture) imageStateOn(t *testing.T, serverID, d string) (WorkloadImageServerState, bool) {
	t.Helper()
	states, err := x.e.svc.imageServerStatesFor(x.e.ctx, []routing.AIServer{{ID: serverID}})
	if err != nil {
		t.Fatal(err)
	}
	st, ok := states[imageServerKey{IndexDigest: imageDigest(d), ServerID: serverID}]
	return st, ok
}

// wantImageState checks the state and code of imageDigest(d) on serverID.
func (x *switchFixture) wantImageState(t *testing.T, label, serverID, d, state, code string) {
	t.Helper()
	st, ok := x.imageStateOn(t, serverID, d)
	if state == "" {
		if ok {
			t.Fatalf("%s: state on %s = %+v, want none", label, serverID, st)
		}
		return
	}
	if !ok || st.State != state || st.Code != code {
		t.Fatalf("%s: state on %s = %+v (%v), want %s %q", label, serverID, st, ok, state, code)
	}
}

// reportMissing makes serverID's agent report the version imageDigest(d)
// missing.
func (x *switchFixture) reportMissing(serverID, d string) {
	x.entries[serverID] = []WorkloadImageEntry{{Image: testImageRef(d), State: "missing"}}
	x.noteCaps(serverID)
}

// runningImageCopy stores a running copy of the version imageDigest(d) onto
// target for reason, created (and started) at created.
func (x *switchFixture) runningImageCopy(t *testing.T, id, target, d, reason string, created time.Time) {
	t.Helper()
	pkg, version := "spk_img2", "2.17.0"
	if d == "1" {
		pkg, version = "spk_img", "2.16.1"
	}
	snap, err := json.Marshal(StorageJobSnapshot{
		ID: pkg, Kind: routing.StorageKindImage, Name: testImageName, Version: version, Reason: reason,
		Image: &AgentImageCopyDTO{IndexDigest: imageDigest(d), Platform: "linux/amd64"},
	})
	if err != nil {
		t.Fatal(err)
	}
	j := routing.StorageJob{
		ID: id, Kind: routing.StorageJobCopy, State: routing.StorageJobRunning, SourceServerID: x.st.ID, TargetServerID: target,
		PackageID: pkg, PackageSnapshot: string(snap), BytesTotal: 100, CreatedAt: created, StartedAt: &created,
	}
	if err := x.e.routes.CreateStorageJob(x.e.ctx, j); err != nil {
		t.Fatal(err)
	}
}

func (x *switchFixture) job(t *testing.T, id string) routing.StorageJob {
	t.Helper()
	j, err := x.e.routes.StorageJob(x.e.ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	return j
}

// TestDriftMissingStartsSelfHeal (Review Focus 6): a definition's image the
// agent reports missing gets one self-heal copy, as the image-rollout
// system, whether a copy delivered it before (wl1) or none ever did (wl2,
// image_not_delivered); a second pass, with the copies on their way,
// starts nothing.
func TestDriftMissingStartsSelfHeal(t *testing.T) {
	x := newSwitchFixture(t)
	wl1, wl2 := x.wl1.ID, x.wl2.ID
	x.definition(t, "wlc_a", wl1, testImageRef("9"))
	x.definition(t, "wlc_b", wl2, testImageRef("9"))
	x.preCopyJobAt(t, "sjb_done_wl1", wl1, "9", ImageCopyReasonRollout, routing.StorageJobDone, "", x.e.now.Add(-10*time.Minute))
	x.reportMissing(wl1, "9")
	x.reportMissing(wl2, "9")
	x.wantImageState(t, "before the pass", wl1, "9", WorkloadImageStateMissing, "")
	x.healPass(t, x.e.now)
	x.wantSelfHeals(t, "first pass", wl1, "9", 1)
	x.wantSelfHeals(t, "first pass", wl2, "9", 1)
	x.healPass(t, x.e.now.Add(time.Minute))
	x.wantSelfHeals(t, "second pass", wl1, "9", 1)
	x.wantSelfHeals(t, "second pass", wl2, "9", 1)
}

// TestDriftUnreportedEntryCountsAsMissing: a delivered version the agent's
// images block leaves out is missing and healed, once a sample arrived more
// than the grace after the copy finished; before that it is importing. A
// delivered version the gateway no longer wants is not drift.
func TestDriftUnreportedEntryCountsAsMissing(t *testing.T) {
	x := newSwitchFixture(t)
	wl1, wl2 := x.wl1.ID, x.wl2.ID
	x.definition(t, "wlc_a", wl1, testImageRef("9"))
	x.definition(t, "wlc_b", wl2, testImageRef("9"))
	// wl1: 2.17.0 was delivered ten minutes ago, and 2.16.1, which nothing
	// runs or holds, twenty minutes ago; the images block names neither.
	x.preCopyJobAt(t, "sjb_done_wl1", wl1, "9", ImageCopyReasonRollout, routing.StorageJobDone, "", x.e.now.Add(-10*time.Minute))
	x.preCopyJobAt(t, "sjb_old_wl1", wl1, "1", ImageCopyReasonRollout, routing.StorageJobDone, "", x.e.now.Add(-20*time.Minute))
	x.noteCaps(wl1)
	// wl2: 2.17.0 was delivered a minute ago, within the grace.
	x.preCopyJobAt(t, "sjb_done_wl2", wl2, "9", ImageCopyReasonRollout, routing.StorageJobDone, "", x.e.now.Add(-time.Minute))
	x.noteCaps(wl2)
	x.wantImageState(t, "unreported", wl1, "9", WorkloadImageStateMissing, "")
	x.wantImageState(t, "not wanted", wl1, "1", "", "")
	x.wantImageState(t, "within the grace", wl2, "9", WorkloadImageStateImporting, "")
	x.healPass(t, x.e.now)
	x.wantSelfHeals(t, "unreported", wl1, "9", 1)
	if n := len(x.selfHealJobs(t, wl1)); n != 1 {
		t.Fatalf("self-heal copies onto wl1 = %d, want only the wanted version's", n)
	}
	x.wantSelfHeals(t, "within the grace", wl2, "9", 0)
}

// TestDriftBoundedPerDay: three self-heal copies of a version onto a server
// in 24 h admit no fourth, and its state is failed with
// image.drift_retries_exhausted; once the oldest leaves the window, one
// more is queued.
func TestDriftBoundedPerDay(t *testing.T) {
	x := newSwitchFixture(t)
	wl1 := x.wl1.ID
	x.definition(t, "wlc_a", wl1, testImageRef("9"))
	for i, h := range []int{3, 2, 1} {
		x.preCopyJobAt(t, "sjb_heal_"+string(rune('a'+i)), wl1, "9", ImageCopyReasonSelfHeal, routing.StorageJobDone, "",
			x.e.now.Add(-time.Duration(h)*time.Hour))
	}
	x.reportMissing(wl1, "9")
	x.healPass(t, x.e.now)
	if n := len(x.selfHealJobs(t, wl1)); n != 3 {
		t.Fatalf("self-heal copies after the bound = %d, want 3", n)
	}
	x.wantImageState(t, "bound reached", wl1, "9", WorkloadImageStateFailed, CodeImageDriftExhausted)
	// 21 h later the oldest (created 3 h and a minute before now) is out of
	// the window.
	later := x.e.now.Add(21 * time.Hour)
	x.e.svc.clock = func() time.Time { return later }
	x.noteCaps(wl1)
	x.wantImageState(t, "after the window", wl1, "9", WorkloadImageStateMissing, "")
	x.healPass(t, later)
	x.wantSelfHeals(t, "after the window", wl1, "9", 4)
}

// TestDriftHealsFailedCopiesNotFailedImports: an image the agent reports
// failed keeps its code and is not copied again; a failed copy of any
// reason, a rollout's or a self-heal's, whose image the agent reports
// missing is missing and healed (the bound counts only self-heal copies).
func TestDriftHealsFailedCopiesNotFailedImports(t *testing.T) {
	x := newSwitchFixture(t)
	wl1, wl2 := x.wl1.ID, x.wl2.ID
	wl3 := x.addWorkloadServer(t, "srv_wl3", "linux-x86_64").ID
	for i, srv := range []string{wl1, wl2, wl3} {
		x.definition(t, "wlc_"+string(rune('a'+i)), srv, testImageRef("9"))
	}
	ago := x.e.now.Add(-10 * time.Minute)
	// wl1: delivered, the import failed.
	x.preCopyJobAt(t, "sjb_done_wl1", wl1, "9", ImageCopyReasonRollout, routing.StorageJobDone, "", ago)
	x.entries[wl1] = []WorkloadImageEntry{{Image: testImageRef("9"), State: "failed", Code: "image.import_mismatch"}}
	x.noteCaps(wl1)
	// wl2: the rollout copy failed; the agent reports the image missing.
	x.preCopyJobAt(t, "sjb_fail_wl2", wl2, "9", ImageCopyReasonRollout, routing.StorageJobFailed, "copy.io_failed", ago)
	x.reportMissing(wl2, "9")
	// wl3: a self-heal copy failed; the agent reports the image missing.
	x.preCopyJobAt(t, "sjb_heal_wl3", wl3, "9", ImageCopyReasonSelfHeal, routing.StorageJobFailed, "copy.io_failed", ago)
	x.reportMissing(wl3, "9")
	x.wantImageState(t, "import failed", wl1, "9", WorkloadImageStateFailed, "image.import_mismatch")
	x.wantImageState(t, "rollout failed", wl2, "9", WorkloadImageStateMissing, "")
	x.wantImageState(t, "self-heal failed", wl3, "9", WorkloadImageStateMissing, "")
	x.healPass(t, x.e.now)
	x.wantSelfHeals(t, "import failed", wl1, "9", 0)
	x.wantSelfHeals(t, "rollout failed", wl2, "9", 1)
	x.wantSelfHeals(t, "self-heal failed", wl3, "9", 2)
}

// TestDriftIgnoresUnreportedOldAgent: a sample without an images block (an
// agent older than the feature) judges nothing, however long ago the copy
// finished.
func TestDriftIgnoresUnreportedOldAgent(t *testing.T) {
	x := newSwitchFixture(t)
	wl1 := x.wl1.ID
	x.definition(t, "wlc_a", wl1, testImageRef("9"))
	x.preCopyJobAt(t, "sjb_done_wl1", wl1, "9", ImageCopyReasonRollout, routing.StorageJobDone, "", x.e.now.Add(-time.Hour))
	x.e.svc.NoteWorkloadCaps(wl1, &WorkloadCaps{})
	x.healPass(t, x.e.now)
	x.wantSelfHeals(t, "old agent", wl1, "9", 0)
	x.wantImageState(t, "old agent", wl1, "9", "", "")
}

// TestStallCancelsAndRetriesOnce: a running copy whose progress stands still
// for ten minutes is stalled, then cancelled with image.copy_stalled and
// retried once for the same reason; when the retry stands still as well it
// fails with image.copy_stalled and nothing retries it.
func TestStallCancelsAndRetriesOnce(t *testing.T) {
	x := newSwitchFixture(t)
	wl1 := x.wl1.ID
	t0 := x.e.now
	at := func(m int) time.Time { return t0.Add(time.Duration(m) * time.Minute) }
	x.runningImageCopy(t, "sjb_run", wl1, "9", ImageCopyReasonPreCopy, at(-1))
	x.e.svc.SetStorageJobProgressLookup(func(id string) (StorageJobProgressDTO, bool) {
		if id == "sjb_run" {
			return StorageJobProgressDTO{Phase: "transferring", BytesDone: 40, BytesTotal: 100}, true
		}
		return StorageJobProgressDTO{}, false
	})
	x.stallPass(t, at(0))
	x.stallPass(t, at(9))
	if j := x.job(t, "sjb_run"); j.State != routing.StorageJobRunning {
		t.Fatalf("after nine minutes: %s %s", j.State, j.ErrorCode)
	}
	x.e.svc.clock = func() time.Time { return at(10) }
	x.wantImageState(t, "frozen for ten minutes", wl1, "9", WorkloadImageStateStalled, "")
	x.stallPass(t, at(10))
	if j := x.job(t, "sjb_run"); j.State != routing.StorageJobCancelled || j.ErrorCode != CodeImageCopyStalled {
		t.Fatalf("stalled copy: %s %s", j.State, j.ErrorCode)
	}
	jobs := x.preCopyJobs(t, wl1)
	if len(jobs) != 2 || jobs[0].ID == "sjb_run" || routing.IsTerminalStorageJobState(jobs[0].State) ||
		jobs[0].InitiatedBy != imageRolloutPrincipal.UserID {
		t.Fatalf("pre-copies after the stall = %+v, want sjb_run and one retry", jobs)
	}
	retry := jobs[0].ID
	if _, digest, _ := imageCopyVersion(jobs[0]); digest != imageDigest("9") {
		t.Fatalf("retry sends %s", digest)
	}
	if snap, _ := parseStorageSnapshot(jobs[0]); snap.RetryOf != "sjb_run" || snap.Reason != ImageCopyReasonPreCopy {
		t.Fatalf("retry snapshot: retry_of %q, reason %q", snap.RetryOf, snap.Reason)
	}
	// The retry reports no progress at all.
	x.stallPass(t, at(11))
	x.e.svc.clock = func() time.Time { return at(21) }
	x.stallPass(t, at(21))
	if j := x.job(t, retry); j.State != routing.StorageJobFailed || j.ErrorCode != CodeImageCopyStalled {
		t.Fatalf("stalled retry: %s %s", j.State, j.ErrorCode)
	}
	if jobs := x.preCopyJobs(t, wl1); len(jobs) != 2 {
		t.Fatalf("copies after the retry stalled = %+v, want no third", jobs)
	}
	x.wantImageState(t, "retry stalled", wl1, "9", WorkloadImageStateFailed, CodeImageCopyStalled)
}

// TestStallResetByProgress: progress restarts the ten minutes, and a copy
// importing or preparing (bounded by the agent) never stalls.
func TestStallResetByProgress(t *testing.T) {
	x := newSwitchFixture(t)
	wl1 := x.wl1.ID
	t0 := x.e.now
	at := func(m int) time.Time { return t0.Add(time.Duration(m) * time.Minute) }
	x.runningImageCopy(t, "sjb_run", wl1, "9", ImageCopyReasonPreCopy, at(-1))
	x.runningImageCopy(t, "sjb_imp", wl1, "1", ImageCopyReasonPreCopy, at(-1))
	progress := map[string]StorageJobProgressDTO{
		"sjb_run": {Phase: "transferring", BytesDone: 40, BytesTotal: 100},
		"sjb_imp": {Phase: transferPhaseImporting, BytesDone: 100, BytesTotal: 100},
	}
	x.e.svc.SetStorageJobProgressLookup(func(id string) (StorageJobProgressDTO, bool) {
		p, ok := progress[id]
		return p, ok
	})
	x.stallPass(t, at(0))
	progress["sjb_run"] = StorageJobProgressDTO{Phase: "transferring", BytesDone: 60, BytesTotal: 100}
	x.stallPass(t, at(8))
	for _, m := range []int{10, 17} {
		x.stallPass(t, at(m))
		for _, id := range []string{"sjb_run", "sjb_imp"} {
			if j := x.job(t, id); j.State != routing.StorageJobRunning {
				t.Fatalf("minute %d: %s is %s %s", m, id, j.State, j.ErrorCode)
			}
		}
	}
	x.e.svc.clock = func() time.Time { return at(17) }
	x.wantImageState(t, "progressed nine minutes ago", wl1, "9", WorkloadImageStateCopying, "")
	x.stallPass(t, at(18))
	if j := x.job(t, "sjb_run"); j.State != routing.StorageJobCancelled || j.ErrorCode != CodeImageCopyStalled {
		t.Fatalf("ten minutes after its progress: %s %s", j.State, j.ErrorCode)
	}
	x.stallPass(t, at(40))
	if j := x.job(t, "sjb_imp"); j.State != routing.StorageJobRunning {
		t.Fatalf("importing copy: %s %s", j.State, j.ErrorCode)
	}
}

// stalledJobAt stores a copy of the version imageDigest(d) onto target for
// reason that ended in state with image.copy_stalled at finished; retryOf
// names the copy it retried ("" for none).
func (x *switchFixture) stalledJobAt(t *testing.T, id, target, d, reason, state, retryOf string, finished time.Time) {
	t.Helper()
	snap, err := json.Marshal(StorageJobSnapshot{
		ID: "spk_img2", Kind: routing.StorageKindImage, Name: testImageName, Version: "2.17.0", Reason: reason, RetryOf: retryOf,
		Image: &AgentImageCopyDTO{IndexDigest: imageDigest(d), Platform: "linux/amd64"},
	})
	if err != nil {
		t.Fatal(err)
	}
	created := finished.Add(-20 * time.Minute)
	j := routing.StorageJob{
		ID: id, Kind: routing.StorageJobCopy, State: state, SourceServerID: x.st.ID, TargetServerID: target,
		PackageID: "spk_img2", PackageSnapshot: string(snap), BytesTotal: 100, CreatedAt: created, StartedAt: &created,
		FinishedAt: &finished, ErrorCode: CodeImageCopyStalled,
	}
	if err := x.e.routes.CreateStorageJob(x.e.ctx, j); err != nil {
		t.Fatal(err)
	}
}

// TestPreCopySkipsStalledRetry: on a hung path the stall detection's retry
// of a pre-copy failed with image.copy_stalled two hours ago; neither the
// pre-copy (past its hour) nor the self-heal queues the version again.
func TestPreCopySkipsStalledRetry(t *testing.T) {
	x := newSwitchFixture(t)
	wl1 := x.wl1.ID
	x.definition(t, "wlc_a", wl1, testImageRef("1"))
	x.stalledJobAt(t, "sjb_first", wl1, "9", ImageCopyReasonPreCopy, routing.StorageJobCancelled, "", x.e.now.Add(-150*time.Minute))
	x.stalledJobAt(t, "sjb_retry", wl1, "9", ImageCopyReasonPreCopy, routing.StorageJobFailed, "sjb_first", x.e.now.Add(-2*time.Hour))
	x.reportMissing(wl1, "9")
	x.preCopyPass(t, x.e.now)
	x.healPass(t, x.e.now)
	if jobs := x.preCopyJobs(t, wl1); len(jobs) != 2 {
		t.Fatalf("pre-copies after a stalled retry = %+v, want only the two stalled", jobs)
	}
	x.wantSelfHeals(t, "stalled retry", wl1, "9", 0)
	x.wantImageState(t, "stalled retry", wl1, "9", WorkloadImageStateFailed, CodeImageCopyStalled)
}

// TestDriftBacksOffBetweenAttempts: after a self-heal copy the next waits
// ten minutes from its end, after the second an hour.
func TestDriftBacksOffBetweenAttempts(t *testing.T) {
	x := newSwitchFixture(t)
	wl1, wl2 := x.wl1.ID, x.wl2.ID
	x.definition(t, "wlc_a", wl1, testImageRef("9"))
	x.definition(t, "wlc_b", wl2, testImageRef("9"))
	// wl1: one self-heal copy failed five minutes ago.
	x.preCopyJobAt(t, "sjb_heal_wl1", wl1, "9", ImageCopyReasonSelfHeal, routing.StorageJobFailed, "copy.io_failed", x.e.now.Add(-5*time.Minute))
	x.reportMissing(wl1, "9")
	// wl2: two failed, the newer thirty minutes ago.
	x.preCopyJobAt(t, "sjb_heal_wl2a", wl2, "9", ImageCopyReasonSelfHeal, routing.StorageJobFailed, "copy.io_failed", x.e.now.Add(-2*time.Hour))
	x.preCopyJobAt(t, "sjb_heal_wl2b", wl2, "9", ImageCopyReasonSelfHeal, routing.StorageJobFailed, "copy.io_failed", x.e.now.Add(-30*time.Minute))
	x.reportMissing(wl2, "9")
	x.wantImageState(t, "backing off", wl1, "9", WorkloadImageStateMissing, "")
	count := func(label, serverID string, want int) {
		t.Helper()
		if n := len(x.selfHealJobs(t, serverID)); n != want {
			t.Fatalf("%s: self-heal copies onto %s = %d, want %d", label, serverID, n, want)
		}
	}
	x.healPass(t, x.e.now)
	count("backing off", wl1, 1)
	count("backing off", wl2, 2)
	x.healPass(t, x.e.now.Add(5*time.Minute))
	x.wantSelfHeals(t, "ten minutes after the first", wl1, "9", 2)
	count("35 minutes after the second", wl2, 2)
	x.healPass(t, x.e.now.Add(30*time.Minute))
	x.wantSelfHeals(t, "an hour after the second", wl2, "9", 3)
}

// TestDriftHealRacesManualCopy: a manual rollout queued between the
// self-heal's judgement and its insert wins; the self-heal's copy is
// refused as already running, so only one copy is on its way.
func TestDriftHealRacesManualCopy(t *testing.T) {
	x := newSwitchFixture(t)
	wl1 := x.wl1.ID
	x.definition(t, "wlc_a", wl1, testImageRef("9"))
	x.preCopyJobAt(t, "sjb_done_wl1", wl1, "9", ImageCopyReasonRollout, routing.StorageJobDone, "", x.e.now.Add(-10*time.Minute))
	x.reportMissing(wl1, "9")
	targets, err := x.e.svc.driftTargets(x.e.ctx, wl1, x.e.svc.newImageDesire(), x.e.now, map[imageServerKey]string{})
	if err != nil || len(targets) != 1 {
		t.Fatalf("targets = %+v, %v", targets, err)
	}
	if rows := x.rollout(t, "2.17.0", true, wl1); len(rows) != 1 || rows[0].JobID == "" {
		t.Fatalf("manual rollout = %+v", rows)
	}
	job, code, err := x.e.svc.autoImageCopy(x.e.ctx, targets[0].imageCopyTarget, targets[0].st, map[[2]string]imagePlanInput{}, ImageCopyReasonSelfHeal)
	if err != nil || job != nil || code != CopyReasonAlreadyRunning {
		t.Fatalf("self-heal after the manual copy: job %+v, code %q, err %v", job, code, err)
	}
	x.wantSelfHeals(t, "raced", wl1, "9", 0)
}

// TestStallOfSelfHealCopy: a stalled self-heal copy is retried as a
// self-heal copy (naming it) while the bound admits one more (wl1); with
// the stalled copy the third in 24 h it is cancelled without a retry, and
// the version is exhausted (wl2).
func TestStallOfSelfHealCopy(t *testing.T) {
	x := newSwitchFixture(t)
	wl1, wl2 := x.wl1.ID, x.wl2.ID
	t0 := x.e.now
	x.definition(t, "wlc_b", wl2, testImageRef("9"))
	x.runningImageCopy(t, "sjb_heal_wl1", wl1, "9", ImageCopyReasonSelfHeal, t0.Add(-time.Minute))
	x.preCopyJobAt(t, "sjb_heal_wl2a", wl2, "9", ImageCopyReasonSelfHeal, routing.StorageJobDone, "", t0.Add(-3*time.Hour))
	x.preCopyJobAt(t, "sjb_heal_wl2b", wl2, "9", ImageCopyReasonSelfHeal, routing.StorageJobDone, "", t0.Add(-2*time.Hour))
	x.runningImageCopy(t, "sjb_heal_wl2c", wl2, "9", ImageCopyReasonSelfHeal, t0.Add(-time.Minute))
	x.stallPass(t, t0)
	x.e.svc.clock = func() time.Time { return t0.Add(10 * time.Minute) }
	x.stallPass(t, t0.Add(10*time.Minute))
	for _, id := range []string{"sjb_heal_wl1", "sjb_heal_wl2c"} {
		if j := x.job(t, id); j.State != routing.StorageJobCancelled || j.ErrorCode != CodeImageCopyStalled {
			t.Fatalf("%s: %s %s", id, j.State, j.ErrorCode)
		}
	}
	x.wantSelfHeals(t, "wl1 retried", wl1, "9", 2)
	if snap, _ := parseStorageSnapshot(x.selfHealJobs(t, wl1)[0]); snap.RetryOf != "sjb_heal_wl1" {
		t.Fatalf("retry_of = %q", snap.RetryOf)
	}
	if n := len(x.selfHealJobs(t, wl2)); n != 3 {
		t.Fatalf("wl2 self-heal copies = %d, want 3 (no retry beyond the bound)", n)
	}
	x.reportMissing(wl2, "9")
	x.wantImageState(t, "wl2 exhausted", wl2, "9", WorkloadImageStateFailed, CodeImageDriftExhausted)
}

// TestStallMeasuredFromFirstSight: a copy that has stood still for hours
// is not cancelled on the first pass of a fresh Service, nor on the first
// pass after the in-memory marks were lost (a gateway restart); ten minutes
// after that pass it is.
func TestStallMeasuredFromFirstSight(t *testing.T) {
	x := newSwitchFixture(t)
	wl1 := x.wl1.ID
	t0 := x.e.now
	x.runningImageCopy(t, "sjb_old", wl1, "9", ImageCopyReasonPreCopy, t0.Add(-2*time.Hour))
	x.e.svc.SetStorageJobProgressLookup(func(string) (StorageJobProgressDTO, bool) {
		return StorageJobProgressDTO{Phase: "transferring", BytesDone: 40, BytesTotal: 100}, true
	})
	x.stallPass(t, t0)
	x.e.svc.imageHealth = imageHealthRuntime{} // the gateway restarts
	x.stallPass(t, t0.Add(15*time.Minute))
	if j := x.job(t, "sjb_old"); j.State != routing.StorageJobRunning {
		t.Fatalf("first sight after a restart: %s %s", j.State, j.ErrorCode)
	}
	x.stallPass(t, t0.Add(25*time.Minute))
	if j := x.job(t, "sjb_old"); j.State != routing.StorageJobCancelled || j.ErrorCode != CodeImageCopyStalled {
		t.Fatalf("ten minutes after first sight: %s %s", j.State, j.ErrorCode)
	}
}

// TestDriftExhaustedWithOnlyCancelledCopies: a version the agent reports
// missing whose only copies are cancelled self-heal copies has no state
// below the bound (a switch still queues its copy), and is failed with
// image.drift_retries_exhausted once they reach it.
func TestDriftExhaustedWithOnlyCancelledCopies(t *testing.T) {
	x := newSwitchFixture(t)
	wl1 := x.wl1.ID
	x.definition(t, "wlc_a", wl1, testImageRef("9"))
	x.stalledJobAt(t, "sjb_c1", wl1, "9", ImageCopyReasonSelfHeal, routing.StorageJobCancelled, "", x.e.now.Add(-3*time.Hour))
	x.stalledJobAt(t, "sjb_c2", wl1, "9", ImageCopyReasonSelfHeal, routing.StorageJobCancelled, "", x.e.now.Add(-2*time.Hour))
	x.reportMissing(wl1, "9")
	x.wantImageState(t, "two cancelled", wl1, "9", "", "")
	x.stalledJobAt(t, "sjb_c3", wl1, "9", ImageCopyReasonSelfHeal, routing.StorageJobCancelled, "", x.e.now.Add(-time.Hour))
	x.wantImageState(t, "three cancelled", wl1, "9", WorkloadImageStateFailed, CodeImageDriftExhausted)
	if st, _ := x.imageStateOn(t, wl1, "9"); st.JobID != "sjb_c3" {
		t.Fatalf("exhausted state's job = %q, want the newest cancelled copy", st.JobID)
	}
	x.healPass(t, x.e.now)
	if n := len(x.selfHealJobs(t, wl1)); n != 3 {
		t.Fatalf("self-heal copies = %d, want no fourth", n)
	}
}

// TestDriftExhaustedLogForgetsServers: a logged exhausted pair is forgotten
// once its server is no longer judged, unless its judgement failed.
func TestDriftExhaustedLogForgetsServers(t *testing.T) {
	x := newSwitchFixture(t)
	a := imageServerKey{IndexDigest: imageDigest("9"), ServerID: x.wl1.ID}
	b := imageServerKey{IndexDigest: imageDigest("9"), ServerID: x.wl2.ID}
	x.e.svc.noteDriftExhausted(context.Background(), map[imageServerKey]string{a: testImageName, b: testImageName}, nil)
	x.e.svc.noteDriftExhausted(context.Background(), map[imageServerKey]string{}, map[string]bool{x.wl2.ID: true})
	if got := x.e.svc.imageHealth.exhausted; got[a] || !got[b] || len(got) != 1 {
		t.Fatalf("logged pairs = %+v, want only wl2's (its judgement failed)", got)
	}
}
