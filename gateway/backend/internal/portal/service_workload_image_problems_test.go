// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package portal

import (
	"errors"
	"op-ai-gateway/internal/auth"
	"op-ai-gateway/internal/routing"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"
)

func (x *switchFixture) problems(t *testing.T, principal auth.Token) []WorkloadImageProblemDTO {
	t.Helper()
	out, err := x.e.svc.WorkloadImageProblems(x.e.ctx, principal)
	if err != nil {
		t.Fatal(err)
	}
	return out
}

// problemOf is the only problem of kind and code in list.
func problemOf(t *testing.T, list []WorkloadImageProblemDTO, kind, code string) WorkloadImageProblemDTO {
	t.Helper()
	var found []WorkloadImageProblemDTO
	for _, p := range list {
		if p.Kind == kind && p.Code == code {
			found = append(found, p)
		}
	}
	if len(found) != 1 {
		t.Fatalf("problems of %s %s = %+v, want one (list %+v)", kind, code, found, list)
	}
	return found[0]
}

// problemKinds are the kind and code of each problem of list, in order.
func problemKinds(list []WorkloadImageProblemDTO) []string {
	out := make([]string, 0, len(list))
	for _, p := range list {
		out = append(out, p.Kind+" "+p.Code+" "+p.ServerID)
	}
	return out
}

// autoRollback stores an auto switch of the definition containerID on
// serverID from 2.16.1 to 2.17.0 that was rolled back with cause at at.
func (x *switchFixture) autoRollback(t *testing.T, id, containerID, serverID, cause string, at time.Time) {
	t.Helper()
	applied := at.Add(-time.Minute)
	if err := x.e.routes.CreateWorkloadImageSwitch(x.e.ctx, routing.WorkloadImageSwitch{
		ID: id, ContainerID: containerID, ServerID: serverID, ImageName: testImageName,
		FromImage: testImageRef("1"), ToImage: testImageRef("9"), Mode: routing.WorkloadImageSwitchAuto,
		State: routing.WorkloadImageSwitchRolledBack, InitiatedBy: imageRolloutPrincipal.UserID, ErrorCode: cause,
		CreatedAt: at.Add(-2 * time.Minute), UpdatedAt: at, AppliedAt: &applied,
	}); err != nil {
		t.Fatal(err)
	}
}

// failedImport plans the build with a pack error for agent-other and
// agent-codex 3.0.0 (imageDigest("7")) and fails the stream of the latter's
// upload, onto the fixture's storage server marked as the image storage
// server. It returns the failed upload's job id.
func (x *switchFixture) failedImport(t *testing.T) string {
	t.Helper()
	if err := x.e.routes.SetServerStorageWorkloadImages(x.e.ctx, x.st.ID, true); err != nil {
		t.Fatal(err)
	}
	m := refManifest(refBuiltAt, "7")
	m.Images[0].VersionLabel = "3.0.0"
	m.Images = append(m.Images, ReferenceImage{Name: "agent-other", Error: "pack.failed"})
	imports, err := x.e.svc.PlanReferenceImageImports(x.e.ctx, m, x.e.now)
	if err != nil || len(imports) != 1 {
		t.Fatalf("plan = %+v, %v", imports, err)
	}
	x.e.svc.NoteReferenceImageImport(x.e.ctx, imports[0].JobID, errors.New("listener gone"), x.e.now)
	return imports[0].JobID
}

// TestProblemsListsEveryKind: every kind of problem appears once, with its
// server, image, version, code, remedy and actions; the info row last.
func TestProblemsListsEveryKind(t *testing.T) {
	x := newSwitchFixture(t)
	wl1, wl2 := x.wl1.ID, x.wl2.ID
	wl3 := x.addWorkloadServer(t, "srv_wl3", "linux-x86_64").ID
	wl4 := x.addWorkloadServer(t, "srv_wl4", "linux-x86_64").ID
	now := x.e.now

	// wl1: a definition on 2.16.1 with auto-update off whose agent refuses
	// the name (a predicted refusal and the info row), and a copy of
	// 2.17.0 whose stall retry stalled too.
	x.definition(t, "wlc_old", wl1, testImageRef("1"))
	x.verdicts[wl1] = map[string]bool{testImageName: false}
	x.noteCaps(wl1)
	x.stalledJobAt(t, "sjb_stall", wl1, "9", ImageCopyReasonPreCopy, routing.StorageJobFailed, "sjb_first", now.Add(-time.Hour))
	// wl2: an auto switch rolled back because the new version crashed, and
	// a switch waiting for idle for 25 hours.
	x.definition(t, "wlc_rb", wl2, testImageRef("1"))
	x.autoUpdate(t, "wlc_rb")
	x.autoRollback(t, "wis_rb", "wlc_rb", wl2, "crashed", now.Add(-10*time.Minute))
	x.definition(t, "wlc_wait", wl2, testImageRef("9"))
	if err := x.e.routes.CreateWorkloadImageSwitch(x.e.ctx, routing.WorkloadImageSwitch{
		ID: "wis_wait", ContainerID: "wlc_wait", ServerID: wl2, ImageName: testImageName, FromImage: testImageRef("1"),
		ToImage: testImageRef("9"), Mode: routing.WorkloadImageSwitchAuto, State: routing.WorkloadImageSwitchWaitingIdle,
		InitiatedBy: imageRolloutPrincipal.UserID, CreatedAt: now.Add(-26 * time.Hour), UpdatedAt: now.Add(-25 * time.Hour),
	}); err != nil {
		t.Fatal(err)
	}
	// wl3: 2.17.0 missing after three self-heal copies today.
	x.definition(t, "wlc_drift", wl3, testImageRef("9"))
	for i, h := range []int{3, 2, 1} {
		x.preCopyJobAt(t, "sjb_heal_"+string(rune('a'+i)), wl3, "9", ImageCopyReasonSelfHeal, routing.StorageJobDone, "", now.Add(-time.Duration(h)*time.Hour))
	}
	x.reportMissing(wl3, "9")
	// wl4: a failed copy of 2.17.0, which a definition there runs.
	x.definition(t, "wlc_fail", wl4, testImageRef("9"))
	x.imageCopyJob(t, "sjb_fail", wl4, imageDigest("9"), routing.StorageJobFailed, "copy.verify_failed", now.Add(-30*time.Minute))
	// The reference build: a pack error and a failed import.
	importJob := x.failedImport(t)

	list := x.problems(t, x.system)
	retry, dismiss, switchNow := []string{ProblemActionRetry}, []string{ProblemActionDismiss}, []string{ProblemActionSwitchNow}
	retryDismiss := []string{ProblemActionRetry, ProblemActionDismiss}
	importRetryAt := now.Add(referenceImportFirstWait)
	want := []WorkloadImageProblemDTO{
		{
			Kind: ProblemKindBuildError, Severity: ProblemSeverityProblem, Code: "pack.failed", Image: "agent-other",
			Actions: dismiss, Since: time.Date(2027, 1, 1, 10, 0, 0, 0, time.UTC),
		},
		{
			Kind: ProblemKindImportFailed, Severity: ProblemSeverityProblem, Code: ReferenceImportStreamFailed,
			ServerID: x.st.ID, ServerName: x.st.Name, Image: testImageName, Version: "3.0.0-" + hexOf("7")[:12], JobID: importJob,
			Actions: retry, Since: now, RetryAt: &importRetryAt,
		},
		{
			Kind: ProblemKindCopyFailed, Severity: ProblemSeverityProblem, Code: "copy.verify_failed", ServerID: wl4, ServerName: "name-" + wl4,
			Image: testImageName, Version: "2.17.0", JobID: "sjb_fail", Actions: retryDismiss, Since: now.Add(-29 * time.Minute),
		},
		{
			Kind: ProblemKindStalled, Severity: ProblemSeverityProblem, Code: CodeImageCopyStalled, ServerID: wl1, ServerName: x.wl1.Name,
			Image: testImageName, Version: "2.17.0", JobID: "sjb_stall", Actions: retryDismiss, Since: now.Add(-time.Hour),
		},
		{
			Kind: ProblemKindDriftExhausted, Severity: ProblemSeverityProblem, Code: CodeImageDriftExhausted, ServerID: wl3, ServerName: "name-" + wl3,
			Image: testImageName, Version: "2.17.0", JobID: "sjb_heal_c", Actions: retry, Since: now.Add(-time.Hour),
		},
		{
			Kind: ProblemKindAutoRollback, Severity: ProblemSeverityProblem, Code: "crashed", ServerID: wl2, ServerName: x.wl2.Name,
			Image: testImageName, Version: "2.17.0", DefinitionID: "wlc_rb", DefinitionName: "Name wlc_rb", SwitchID: "wis_rb", Actions: dismiss, Since: now.Add(-10 * time.Minute),
		},
		{
			Kind: ProblemKindWaitingIdle, Severity: ProblemSeverityProblem, Code: CodeImageSwitchWaitingIdle, ServerID: wl2, ServerName: x.wl2.Name,
			Image: testImageName, Version: "2.17.0", DefinitionID: "wlc_wait", DefinitionName: "Name wlc_wait", SwitchID: "wis_wait", Actions: switchNow, Since: now.Add(-25 * time.Hour),
		},
		{
			Kind: ProblemKindPredictedRefusal, Severity: ProblemSeverityProblem, Code: ImageReasonNotAllowed, ServerID: wl1, ServerName: x.wl1.Name,
			Image: testImageName, Version: "2.17.0", Actions: dismiss, Since: now.Add(time.Hour),
			Remedy: "add op-images.invalid/agent-codex to workload_docker_allowed_images",
		},
		{
			Kind: ProblemKindOldVersion, Severity: ProblemSeverityInfo, Code: CodeImageNewerVersionAvailable, ServerID: wl1, ServerName: x.wl1.Name,
			Image: testImageName, Version: "2.16.1", DefinitionID: "wlc_old", DefinitionName: "Name wlc_old", LatestVersion: "2.17.0",
			Actions: []string{ProblemActionSwitch, ProblemActionDismiss}, Since: now.Add(time.Hour),
		},
	}
	if len(list) != len(want) {
		t.Fatalf("problems = %v, want %d", problemKinds(list), len(want))
	}
	for i, w := range want {
		got := list[i]
		if got.Remedy == "" {
			t.Fatalf("%s has no remedy: %+v", got.Kind, got)
		}
		if w.Remedy == "" {
			w.Remedy = got.Remedy
		}
		w.Key = got.Key
		if !reflect.DeepEqual(got, w) {
			t.Fatalf("problem %d =\n %+v\nwant\n %+v", i, got, w)
		}
		if parts := strings.Split(got.Key, "|"); len(parts) != 5 || parts[0] != got.Kind || parts[1] != got.ServerID || parts[3] != got.Code {
			t.Fatalf("key of %s = %q", got.Kind, got.Key)
		}
	}
	if key := problemOf(t, list, ProblemKindCopyFailed, "copy.verify_failed").Key; key != "copy_failed|"+wl4+"|"+imageDigest("9")+"|copy.verify_failed|sjb_fail" {
		t.Fatalf("copy_failed key = %q", key)
	}

	// An unreadable build manifest is a build error of its own; the last
	// good build's rows stay.
	x.e.svc.NoteReferenceManifestInvalid(now)
	list = x.problems(t, x.system)
	invalid := problemOf(t, list, ProblemKindBuildError, ErrReferenceManifestInvalid.Error())
	if !reflect.DeepEqual(invalid.Actions, dismiss) || invalid.Remedy == "" || !invalid.Since.Equal(now) {
		t.Fatalf("manifest invalid = %+v", invalid)
	}
	problemOf(t, list, ProblemKindBuildError, "pack.failed")

	// No image storage server (two unmarked storage servers): the build
	// and its imports are not shown, the reason is.
	if err := x.e.routes.SetServerStorageWorkloadImages(x.e.ctx, x.st.ID, false); err != nil {
		t.Fatal(err)
	}
	list = x.problems(t, x.system)
	none := problemOf(t, list, ProblemKindNoImageStorage, ImageReasonNoStorageServer)
	if len(none.Actions) != 0 || none.Actions == nil || none.Remedy != noImageStorageRemedy(2) || none.ServerID != "" {
		t.Fatalf("no image storage = %+v", none)
	}
	for _, p := range list {
		if p.Kind == ProblemKindBuildError || p.Kind == ProblemKindImportFailed {
			t.Fatalf("build rows without an image storage server: %+v", p)
		}
	}
	if noImageStorageRemedy(0) == noImageStorageRemedy(2) || noImageStorageRemedy(0) == "" {
		t.Fatal("the two causes of image.no_storage_server share a remedy")
	}
	// A marked server whose agent cannot store images has its own code.
	if err := x.e.routes.SetServerStorageWorkloadImages(x.e.ctx, x.st.ID, true); err != nil {
		t.Fatal(err)
	}
	x.undeclare(x.st.ID, AgentFeatureStorageImages)
	problemOf(t, x.problems(t, x.system), ProblemKindNoImageStorage, ImageReasonStorageImagesUnsupported)
}

// TestProblemsDismissHidesUntilRecurrence: a dismissed problem stays hidden
// for everyone; a new occurrence (another switch) shows again. Only a kind
// that offers dismiss can be dismissed, and only a problem the caller sees.
func TestProblemsDismissHidesUntilRecurrence(t *testing.T) {
	x := newSwitchFixture(t)
	wl1 := x.wl1.ID
	x.definition(t, "wlc_rb", wl1, testImageRef("1"))
	x.autoUpdate(t, "wlc_rb")
	x.autoRollback(t, "wis_rb1", "wlc_rb", wl1, "crashed", x.e.now.Add(-time.Hour))
	x.definition(t, "wlc_pin", x.wl2.ID, testImageRef("9"))
	x.imageCopyJob(t, "sjb_fail", x.wl2.ID, imageDigest("9"), routing.StorageJobFailed, "copy.verify_failed", x.e.now.Add(-time.Hour))

	first := problemOf(t, x.problems(t, x.owner), ProblemKindAutoRollback, "crashed")
	if err := x.e.svc.DismissWorkloadImageProblem(x.e.ctx, x.stranger, first.Key); !errors.Is(err, ErrWorkloadImageProblemNotFound) {
		t.Fatalf("stranger dismiss = %v", err)
	}
	if err := x.e.svc.DismissWorkloadImageProblem(x.e.ctx, x.owner, first.Key); err != nil {
		t.Fatal(err)
	}
	for _, p := range x.problems(t, x.system) {
		if p.Kind == ProblemKindAutoRollback {
			t.Fatalf("dismissed problem still listed: %+v", p)
		}
	}
	dismissals, err := x.e.routes.WorkloadImageProblemDismissals(x.e.ctx)
	if err != nil || !dismissals[first.Key].Equal(x.e.now) {
		t.Fatalf("dismissals = %v, %v", dismissals, err)
	}
	// Dismissing again is harmless.
	if err := x.e.svc.DismissWorkloadImageProblem(x.e.ctx, x.owner, first.Key); err != nil {
		t.Fatal(err)
	}

	// The next auto switch crashes too: a new problem.
	x.autoRollback(t, "wis_rb2", "wlc_rb", wl1, "start_failed", x.e.now)
	again := problemOf(t, x.problems(t, x.owner), ProblemKindAutoRollback, "start_failed")
	if again.Key == first.Key || again.SwitchID != "wis_rb2" {
		t.Fatalf("recurrence = %+v, first %+v", again, first)
	}

	// A failed copy can be dismissed too; a problem without dismiss cannot.
	failed := problemOf(t, x.problems(t, x.system), ProblemKindCopyFailed, "copy.verify_failed")
	if err := x.e.svc.DismissWorkloadImageProblem(x.e.ctx, x.system, failed.Key); err != nil {
		t.Fatalf("dismiss of a failed copy = %v", err)
	}
	for _, p := range x.problems(t, x.system) {
		if p.Kind == ProblemKindCopyFailed {
			t.Fatalf("dismissed failed copy still listed: %+v", p)
		}
	}
	none := problemOf(t, x.problems(t, x.system), ProblemKindNoImageStorage, ImageReasonNoStorageServer)
	if err := x.e.svc.DismissWorkloadImageProblem(x.e.ctx, x.system, none.Key); !errors.Is(err, ErrWorkloadImageProblemNoAction) {
		t.Fatalf("dismiss of a problem without actions = %v", err)
	}
	for _, key := range []string{"", "auto_rollback|x|y|z|w", "nonsense"} {
		if err := x.e.svc.DismissWorkloadImageProblem(x.e.ctx, x.system, key); !errors.Is(err, ErrWorkloadImageProblemNotFound) {
			t.Fatalf("dismiss %q = %v", key, err)
		}
	}
	if err := x.e.svc.RetryWorkloadImageProblem(x.e.ctx, x.owner, again.Key); !errors.Is(err, ErrWorkloadImageProblemNoAction) {
		t.Fatalf("retry of a dismiss-only problem = %v", err)
	}
}

// TestProblemsRetry: a copy_failed retry queues a copy for the caller; a
// stalled copy still running is ended and copied again; drift_exhausted
// resets the self-heal bound (persisted, so a new process respects it) and
// starts a self-heal copy; an import failure imports now. Retry is offered
// only to a caller who may run it, and a retry whose copy is refused
// changes nothing.
func TestProblemsRetry(t *testing.T) {
	x := newSwitchFixture(t)
	wl1, wl2 := x.wl1.ID, x.wl2.ID
	wl3 := x.addWorkloadServer(t, "srv_wl3", "linux-x86_64").ID
	now := x.e.now

	// copy_failed on wl1 (the owner's): the retry is the owner's copy. A
	// reader of the copy's storage server sees it but may not retry it.
	x.definition(t, "wlc_pin", wl1, testImageRef("1"))
	x.imageCopyJob(t, "sjb_fail", wl1, imageDigest("1"), routing.StorageJobFailed, "copy.verify_failed", now.Add(-time.Hour))
	failed := problemOf(t, x.problems(t, x.owner), ProblemKindCopyFailed, "copy.verify_failed")
	if want := []string{ProblemActionRetry, ProblemActionDismiss}; !reflect.DeepEqual(failed.Actions, want) {
		t.Fatalf("owner's actions = %v, want %v", failed.Actions, want)
	}
	if got := problemOf(t, x.problems(t, x.member), ProblemKindCopyFailed, "copy.verify_failed").Actions; !reflect.DeepEqual(got, []string{ProblemActionDismiss}) {
		t.Fatalf("storage reader's actions = %v, want dismiss only", got)
	}
	if err := x.e.svc.RetryWorkloadImageProblem(x.e.ctx, x.member, failed.Key); !errors.Is(err, ErrWorkloadImageProblemNoAction) {
		t.Fatalf("retry by a storage reader = %v", err)
	}
	if err := x.e.svc.RetryWorkloadImageProblem(x.e.ctx, x.owner, failed.Key); err != nil {
		t.Fatal(err)
	}
	jobs, err := x.e.routes.StorageJobsByTargetKind(x.e.ctx, wl1, routing.StorageJobCopy, false, 0)
	if err != nil || len(jobs) != 2 || routing.IsTerminalStorageJobState(jobs[0].State) || jobs[0].InitiatedBy != "usr_owner" ||
		imageCopyReason(jobs[0]) != ImageCopyReasonRollout {
		t.Fatalf("copies after the retry = %+v, %v", jobs, err)
	}
	if err := x.e.svc.RetryWorkloadImageProblem(x.e.ctx, x.owner, failed.Key); !errors.Is(err, ErrWorkloadImageProblemNotFound) {
		t.Fatalf("retry of a problem gone = %v", err)
	}

	// A running copy onto wl2 frozen for eleven minutes: the retry ends it
	// as stalled and copies again.
	x.runningImageCopy(t, "sjb_run", wl2, "9", ImageCopyReasonRollout, now.Add(-20*time.Minute))
	x.e.svc.imageHealth.marks = map[string]imageProgressMark{"sjb_run": {serverID: wl2, since: now.Add(-11 * time.Minute)}}
	stalled := problemOf(t, x.problems(t, x.system), ProblemKindStalled, CodeImageCopyStalled)
	if stalled.JobID != "sjb_run" || stalled.ServerID != wl2 {
		t.Fatalf("stalled = %+v", stalled)
	}
	// While the new copy would be refused, the retry leaves the stalled copy
	// running.
	x.verdicts[wl2] = map[string]bool{testImageName: false}
	x.noteCaps(wl2)
	if err := x.e.svc.RetryWorkloadImageProblem(x.e.ctx, x.system, stalled.Key); !errors.Is(err, ErrWorkloadImageProblemRetryRefused) ||
		!strings.HasSuffix(err.Error(), ImageReasonNotAllowed) {
		t.Fatalf("stall retry refused = %v", err)
	}
	if j := x.job(t, "sjb_run"); j.State != routing.StorageJobRunning {
		t.Fatalf("stalled copy after a refused retry = %+v", j)
	}
	delete(x.verdicts, wl2)
	x.noteCaps(wl2)
	if err := x.e.svc.RetryWorkloadImageProblem(x.e.ctx, x.system, stalled.Key); err != nil {
		t.Fatal(err)
	}
	if j := x.job(t, "sjb_run"); j.State != routing.StorageJobCancelled || j.ErrorCode != CodeImageCopyStalled {
		t.Fatalf("stalled copy after the retry = %+v", j)
	}
	x.wantImageState(t, "after the stall retry", wl2, "9", WorkloadImageStateCopying, "")

	// drift_exhausted on wl3: the retry resets the count and copies again.
	x.definition(t, "wlc_drift", wl3, testImageRef("9"))
	for i, h := range []int{3, 2, 1} {
		x.preCopyJobAt(t, "sjb_heal_"+string(rune('a'+i)), wl3, "9", ImageCopyReasonSelfHeal, routing.StorageJobDone, "", now.Add(-time.Duration(h)*time.Hour))
	}
	x.reportMissing(wl3, "9")
	exhausted := problemOf(t, x.problems(t, x.system), ProblemKindDriftExhausted, CodeImageDriftExhausted)
	if err := x.e.svc.RetryWorkloadImageProblem(x.e.ctx, x.stranger, exhausted.Key); !errors.Is(err, ErrWorkloadImageProblemNotFound) {
		t.Fatalf("retry by someone who does not see it = %v", err)
	}
	if err := x.e.svc.RetryWorkloadImageProblem(x.e.ctx, x.owner, exhausted.Key); !errors.Is(err, ErrWorkloadImageProblemNoAction) {
		t.Fatalf("retry by a reader of the copy's storage server = %v", err)
	}
	// A refused copy keeps the bound: no reset is stored, and the version
	// stays exhausted.
	x.verdicts[wl3] = map[string]bool{testImageName: false}
	x.noteCaps(wl3)
	if err := x.e.svc.RetryWorkloadImageProblem(x.e.ctx, x.system, exhausted.Key); !errors.Is(err, ErrWorkloadImageProblemRetryRefused) ||
		!strings.HasSuffix(err.Error(), ImageReasonNotAllowed) {
		t.Fatalf("drift retry refused = %v", err)
	}
	if dismissals, err := x.e.routes.WorkloadImageProblemDismissals(x.e.ctx); err != nil || len(dismissals) != 0 {
		t.Fatalf("dismissals after a refused drift retry = %v, %v", dismissals, err)
	}
	if n := len(x.selfHealJobs(t, wl3)); n != 3 {
		t.Fatalf("self-heal copies after a refused retry = %d, want 3", n)
	}
	problemOf(t, x.problems(t, x.system), ProblemKindDriftExhausted, CodeImageDriftExhausted)
	delete(x.verdicts, wl3)
	x.reportMissing(wl3, "9")
	if err := x.e.svc.RetryWorkloadImageProblem(x.e.ctx, x.system, exhausted.Key); err != nil {
		t.Fatal(err)
	}
	x.wantSelfHeals(t, "after the reset", wl3, "9", 4)
	// The new copy fails at once: the bound counts from the reset, so the
	// version is missing, not exhausted, and the self-heal (past its
	// backoff) copies it again, also after a restart.
	heal := x.selfHealJobs(t, wl3)[0]
	if err := x.e.svc.endStorageJob(x.e.ctx, heal, routing.StorageJobFailed, "copy.verify_failed", "failed"); err != nil {
		t.Fatal(err)
	}
	x.e.svc.imageHealth = imageHealthRuntime{}
	later := now.Add(15 * time.Minute)
	x.e.svc.clock = func() time.Time { return later }
	x.noteCaps(wl3)
	x.wantImageState(t, "after the reset", wl3, "9", WorkloadImageStateMissing, "")
	x.healPass(t, later)
	x.wantSelfHeals(t, "a pass after the reset", wl3, "9", 5)
	x.e.svc.clock = func() time.Time { return now }

	// An import failure: retry imports now onto the caller's servers.
	x.failedImport(t)
	imp := problemOf(t, x.problems(t, x.owner), ProblemKindImportFailed, ReferenceImportStreamFailed)
	if got := problemOf(t, x.problems(t, x.member), ProblemKindImportFailed, ReferenceImportStreamFailed).Actions; len(got) != 0 {
		t.Fatalf("reader's import actions = %v, want none", got)
	}
	if err := x.e.svc.RetryWorkloadImageProblem(x.e.ctx, x.member, imp.Key); !errors.Is(err, ErrWorkloadImageProblemNoAction) {
		t.Fatalf("import retry by a reader = %v", err)
	}
	if err := x.e.svc.RetryWorkloadImageProblem(x.e.ctx, x.owner, imp.Key); err != nil {
		t.Fatal(err)
	}
	uploads, err := x.e.routes.StorageJobsByServer(x.e.ctx, x.st.ID, false, 0)
	if err != nil {
		t.Fatal(err)
	}
	if n := len(slices.DeleteFunc(uploads, func(j routing.StorageJob) bool { return j.Kind != routing.StorageJobUpload })); n != 2 {
		t.Fatalf("uploads after the import retry = %d, want 2", n)
	}
}

// TestProblemsVisibility: a server's problem shows with the workload right
// on the server or the read right on its copy's storage server; a build or
// import problem with the read right on an image storage server.
func TestProblemsVisibility(t *testing.T) {
	x := newSwitchFixture(t)
	wl2 := x.wl2.ID
	x.e.createUser("usr_wl", "admin")
	wlOnly := token("usr_wl", "admin")
	wl3 := x.addWorkloadServer(t, "srv_wl3", "linux-x86_64").ID
	for _, id := range []string{wl2, wl3} {
		if err := x.e.routes.SetServerOwners(x.e.ctx, id, []string{"usr_wl"}); err != nil {
			t.Fatal(err)
		}
	}
	// wl2: a definition on 2.16.1 with auto-update on (2.17.0 is its
	// pre-copy target), a failed copy of 2.16.1 from the fixture's storage
	// server and one of 2.17.0 from the outsider, which only system scope
	// reads.
	x.definition(t, "wlc_pin", wl2, testImageRef("1"))
	x.autoUpdate(t, "wlc_pin")
	x.imageCopyJob(t, "sjb_st", wl2, imageDigest("1"), routing.StorageJobFailed, "copy.verify_failed", x.e.now.Add(-time.Hour))
	x.imageCopyJobFrom(t, "sjb_out", x.outsider.ID, wl2, imageDigest("9"), routing.StorageJobFailed, "copy.transfer_failed", x.e.now.Add(-time.Hour))
	// wl3: a predicted refusal and its info row.
	x.definition(t, "wlc_old", wl3, testImageRef("1"))
	x.verdicts[wl3] = map[string]bool{testImageName: false}
	x.noteCaps(wl3)
	// A build error (the fixture's storage server is the image storage
	// server).
	x.failedImport(t)

	for _, c := range []struct {
		who  string
		tok  auth.Token
		want []string
	}{
		{"owner", x.owner, []string{
			"build_error pack.failed ", "import_failed import.stream_failed " + x.st.ID, "copy_failed copy.verify_failed " + wl2,
		}},
		{"member", x.member, []string{
			"build_error pack.failed ", "import_failed import.stream_failed " + x.st.ID, "copy_failed copy.verify_failed " + wl2,
		}},
		{"workload only", wlOnly, []string{
			"copy_failed copy.verify_failed " + wl2, "copy_failed copy.transfer_failed " + wl2,
			"predicted_refusal image.not_allowed " + wl3, "old_version image.newer_version_available " + wl3,
		}},
		{"stranger", x.stranger, []string{}},
	} {
		got := problemKinds(x.problems(t, c.tok))
		slices.Sort(got)
		want := slices.Clone(c.want)
		slices.Sort(want)
		if !reflect.DeepEqual(got, want) {
			t.Fatalf("%s sees %v, want %v", c.who, got, want)
		}
	}

	// The catalog's count uses the same filter.
	images, err := x.e.svc.WorkloadImages(x.e.ctx, x.owner)
	if err != nil || len(images) != 1 || images[0].Problems != 2 {
		t.Fatalf("owner's catalog = %+v, %v; want 2 problems", images, err)
	}
	images, err = x.e.svc.WorkloadImages(x.e.ctx, x.system)
	if err != nil || len(images) != 1 || images[0].Problems != 4 {
		t.Fatalf("system's catalog = %+v, %v; want 4 problems", images, err)
	}
}

// TestProblemsInfoNotCounted: the info row of a definition on an older
// version is listed, but the catalog does not count it; a dismissed
// problem does not count either.
func TestProblemsInfoNotCounted(t *testing.T) {
	x := newSwitchFixture(t)
	if err := x.e.routes.SetServerStorageWorkloadImages(x.e.ctx, x.st.ID, true); err != nil {
		t.Fatal(err)
	}
	x.definition(t, "wlc_old", x.wl1.ID, testImageRef("1"))
	list := x.problems(t, x.owner)
	if len(list) != 1 || list[0].Severity != ProblemSeverityInfo || list[0].Kind != ProblemKindOldVersion {
		t.Fatalf("problems = %+v", list)
	}
	count := func(label string, want int) {
		t.Helper()
		images, err := x.e.svc.WorkloadImages(x.e.ctx, x.owner)
		if err != nil || len(images) != 1 || images[0].Problems != want {
			t.Fatalf("%s: catalog = %+v, %v; want %d problems", label, images, err, want)
		}
	}
	count("info only", 0)
	x.definition(t, "wlc_pin", x.wl2.ID, testImageRef("9"))
	x.imageCopyJob(t, "sjb_fail", x.wl2.ID, imageDigest("9"), routing.StorageJobFailed, "copy.verify_failed", x.e.now.Add(-time.Hour))
	x.verdicts[x.wl1.ID] = map[string]bool{testImageName: false}
	x.noteCaps(x.wl1.ID)
	count("a failed copy and a refusal", 2)
	refusal := problemOf(t, x.problems(t, x.owner), ProblemKindPredictedRefusal, ImageReasonNotAllowed)
	if err := x.e.svc.DismissWorkloadImageProblem(x.e.ctx, x.owner, refusal.Key); err != nil {
		t.Fatal(err)
	}
	count("the refusal dismissed", 1)
}

// TestProblemsNeedBothModules: with the storage module off the list is
// refused like the catalog.
func TestProblemsNeedBothModules(t *testing.T) {
	x := newSwitchFixture(t)
	setStorageModules(t, x.e.svc, false, false)
	if _, err := x.e.svc.WorkloadImageProblems(x.e.ctx, x.owner); !errors.Is(err, ErrStorageModuleDisabled) {
		t.Fatalf("storage off = %v", err)
	}
}

// TestProblemsCopyRowsNeedAWantedVersion: a failed copy is listed only
// while its version is catalogued and the gateway still wants it on the
// server; a definition that moves off the version, or the version's
// deletion from storage, ends the problem.
func TestProblemsCopyRowsNeedAWantedVersion(t *testing.T) {
	x := newSwitchFixture(t)
	wl1, wl2 := x.wl1.ID, x.wl2.ID
	x.definition(t, "wlc_moves", wl2, testImageRef("1"))
	x.autoUpdate(t, "wlc_moves")
	x.imageCopyJob(t, "sjb_moves", wl2, imageDigest("1"), routing.StorageJobFailed, "copy.verify_failed", x.e.now.Add(-time.Hour))
	x.definition(t, "wlc_deleted", wl1, testImageRef("1"))
	x.autoUpdate(t, "wlc_deleted")
	x.imageCopyJob(t, "sjb_deleted", wl1, imageDigest("1"), routing.StorageJobFailed, "copy.transfer_failed", x.e.now.Add(-time.Hour))
	// A failed copy onto a server with no definition that wants it is none.
	wl3 := x.addWorkloadServer(t, "srv_wl3", "linux-x86_64").ID
	x.imageCopyJob(t, "sjb_unwanted", wl3, imageDigest("9"), routing.StorageJobFailed, "copy.verify_failed", x.e.now.Add(-time.Hour))
	copies := func() []string {
		var out []string
		for _, p := range x.problems(t, x.system) {
			if p.Kind == ProblemKindCopyFailed {
				out = append(out, p.JobID)
			}
		}
		slices.Sort(out)
		return out
	}
	if got := copies(); !reflect.DeepEqual(got, []string{"sjb_deleted", "sjb_moves"}) {
		t.Fatalf("failed copies listed = %v", got)
	}
	c, err := x.e.routes.WorkloadContainer(x.e.ctx, "wlc_moves")
	if err != nil {
		t.Fatal(err)
	}
	c.Image = testImageRef("9")
	if err := x.e.routes.UpdateWorkloadContainer(x.e.ctx, c); err != nil {
		t.Fatal(err)
	}
	if got := copies(); !reflect.DeepEqual(got, []string{"sjb_deleted"}) {
		t.Fatalf("after the definition moved off 2.16.1 = %v", got)
	}
	if err := x.e.routes.DeleteStoragePackage(x.e.ctx, "spk_img"); err != nil {
		t.Fatal(err)
	}
	if got := copies(); len(got) != 0 {
		t.Fatalf("after 2.16.1 was deleted from storage = %v", got)
	}
}

// TestProblemsPredictedRefusalSkipsReadyVersions: the latest version ready
// (or on its way) on a server is no predicted refusal, whatever the verdict
// would say of a new copy, as the pre-copy itself skips it.
func TestProblemsPredictedRefusalSkipsReadyVersions(t *testing.T) {
	x := newSwitchFixture(t)
	wl3 := x.addWorkloadServer(t, "srv_wl3", "linux-x86_64").ID
	wl4 := x.addWorkloadServer(t, "srv_wl4", "linux-x86_64").ID
	for _, id := range []string{wl3, wl4} {
		x.definition(t, "wlc_"+id, id, testImageRef("1"))
		x.autoUpdate(t, "wlc_"+id)
	}
	x.readyOn(t, wl4, "9")
	presence := x.e.svc.agentPresence.(fakeAgentPresenceReader)
	presence.reporting[wl3], presence.reporting[wl4] = false, false
	var refusals []string
	for _, p := range x.problems(t, x.system) {
		if p.Kind == ProblemKindPredictedRefusal {
			refusals = append(refusals, p.Code+" "+p.ServerID)
		}
	}
	if want := []string{ImageReasonServerOffline + " " + wl3}; !reflect.DeepEqual(refusals, want) {
		t.Fatalf("predicted refusals = %v, want %v", refusals, want)
	}
}

// TestProblemsWaitingIdleSwitchNowNeedsTheRight: switch_now is offered
// only to a caller who may switch the definition's image: the workload
// right on the server shows another user's personal agent's switch, but
// does not switch it.
func TestProblemsWaitingIdleSwitchNowNeedsTheRight(t *testing.T) {
	x := newSwitchFixture(t)
	wl1 := x.wl1.ID
	x.definition(t, "wlc_wait", wl1, testImageRef("9"))
	other := "usr_other"
	x.agentDefinition(t, "wlc_personal", wl1, testImageRef("9"), &other)
	for _, c := range []string{"wlc_wait", "wlc_personal"} {
		if err := x.e.routes.CreateWorkloadImageSwitch(x.e.ctx, routing.WorkloadImageSwitch{
			ID: "wis_" + c, ContainerID: c, ServerID: wl1, ImageName: testImageName, FromImage: testImageRef("1"),
			ToImage: testImageRef("9"), Mode: routing.WorkloadImageSwitchAuto, State: routing.WorkloadImageSwitchWaitingIdle,
			InitiatedBy: imageRolloutPrincipal.UserID, CreatedAt: x.e.now.Add(-26 * time.Hour), UpdatedAt: x.e.now.Add(-25 * time.Hour),
		}); err != nil {
			t.Fatal(err)
		}
	}
	actions := map[string][]string{}
	for _, p := range x.problems(t, x.owner) {
		if p.Kind == ProblemKindWaitingIdle {
			actions[p.DefinitionID] = p.Actions
		}
	}
	if want := map[string][]string{"wlc_wait": {ProblemActionSwitchNow}, "wlc_personal": {}}; !reflect.DeepEqual(actions, want) {
		t.Fatalf("owner's waiting switches = %v, want %v", actions, want)
	}
}

// importProblems are the import_failed and build_error rows owner sees.
func (f refImportFixture) importProblems(t *testing.T) []WorkloadImageProblemDTO {
	t.Helper()
	list, err := f.e.svc.WorkloadImageProblems(f.e.ctx, f.owner)
	if err != nil {
		t.Fatal(err)
	}
	return slices.DeleteFunc(list, func(p WorkloadImageProblemDTO) bool {
		return p.Kind != ProblemKindImportFailed && p.Kind != ProblemKindBuildError
	})
}

// TestProblemsImportFailedFromTheJobHistory: an import failure comes from
// the persisted upload history, so it stays after a restart with the
// automatic import off; the backoff's next attempt is shown while the
// process knows it, and a newer upload ends the problem.
func TestProblemsImportFailedFromTheJobHistory(t *testing.T) {
	f := newRefImportFixture(t)
	m := refManifest(refBuiltAt, "1")
	imports := f.plan(t, m, f.e.now, false)
	if len(imports) != 1 {
		t.Fatalf("imports = %+v", imports)
	}
	f.e.svc.NoteReferenceImageImport(f.e.ctx, imports[0].JobID, errors.New("listener gone"), f.e.now)
	list := f.importProblems(t)
	if len(list) != 1 || list[0].Code != ReferenceImportStreamFailed || list[0].JobID != imports[0].JobID || list[0].RetryAt == nil ||
		!list[0].RetryAt.Equal(f.e.now.Add(referenceImportFirstWait)) || !reflect.DeepEqual(list[0].Actions, []string{ProblemActionRetry}) {
		t.Fatalf("before the restart = %+v", list)
	}

	f.restart()
	if err := f.e.svc.settings.SetSystemSetting(f.e.ctx, workloadImagesAutoImportKey, "false", f.e.now); err != nil {
		t.Fatal(err)
	}
	if got := f.plan(t, m, f.e.now.Add(time.Hour), false); len(got) != 0 {
		t.Fatalf("plan with the automatic import off = %+v", got)
	}
	job, err := f.e.routes.StorageJob(f.e.ctx, imports[0].JobID)
	if err != nil {
		t.Fatal(err)
	}
	list = f.importProblems(t)
	if len(list) != 1 || list[0].Kind != ProblemKindImportFailed || list[0].JobID != job.ID || list[0].Code != uploadFailureCode(job) ||
		list[0].Code == "" || list[0].RetryAt != nil || job.FinishedAt == nil || !list[0].Since.Equal(*job.FinishedAt) {
		t.Fatalf("after the restart = %+v (job %+v)", list, job)
	}

	// The retry imports now: the new upload runs, then is done.
	if err := f.e.svc.RetryWorkloadImageProblem(f.e.ctx, f.owner, list[0].Key); err != nil {
		t.Fatal(err)
	}
	retried := f.plan(t, m, f.e.now.Add(time.Hour), false)
	if len(retried) != 1 {
		t.Fatalf("handed over = %+v", retried)
	}
	if list = f.importProblems(t); len(list) != 0 {
		t.Fatalf("while the new upload runs = %+v", list)
	}
	f.reportDone(retried[0].JobID, imageResult())
	if list = f.importProblems(t); len(list) != 0 {
		t.Fatalf("after the new upload = %+v", list)
	}
}

// TestProblemsInvalidManifestKeyIsStable: the problem of a build manifest
// that cannot be read is keyed by the manifest (its mtime, or its content
// when it is read but invalid), so its dismissal holds across a restart
// until the manifest changes.
func TestProblemsInvalidManifestKeyIsStable(t *testing.T) {
	f := newRefImportFixture(t)
	mtime := f.e.now.Add(-time.Hour)
	f.e.svc.NoteReferenceManifestInvalid(mtime)
	list := f.importProblems(t)
	if len(list) != 1 || list[0].Code != ErrReferenceManifestInvalid.Error() {
		t.Fatalf("problems = %+v", list)
	}
	if err := f.e.svc.DismissWorkloadImageProblem(f.e.ctx, f.owner, list[0].Key); err != nil {
		t.Fatal(err)
	}
	// A restart an hour later notes the same manifest again.
	f.restart()
	later := f.e.now.Add(time.Hour)
	f.e.svc.clock = func() time.Time { return later }
	f.e.svc.NoteReferenceManifestInvalid(mtime)
	if got := f.importProblems(t); len(got) != 0 {
		t.Fatalf("the same manifest after a restart = %+v", got)
	}
	f.e.svc.NoteReferenceManifestInvalid(mtime.Add(time.Minute))
	if got := f.importProblems(t); len(got) != 1 || got[0].Key == list[0].Key {
		t.Fatalf("a changed manifest = %+v", got)
	}

	// A manifest read but invalid is keyed by its content.
	bad := refManifest(refBuiltAt, "1")
	bad.Schema = 2
	keyOf := func(now time.Time) string {
		t.Helper()
		if _, err := f.e.svc.PlanReferenceImageImports(f.e.ctx, bad, now); !errors.Is(err, ErrReferenceManifestInvalid) {
			t.Fatalf("plan of another schema = %v", err)
		}
		got := f.importProblems(t)
		if len(got) != 1 {
			t.Fatalf("problems of an invalid manifest = %+v", got)
		}
		return got[0].Key
	}
	first := keyOf(later)
	f.restart()
	if again := keyOf(later.Add(time.Hour)); again != first {
		t.Fatalf("key after a restart = %q, want %q", again, first)
	}
	bad.GitRevision = "fedcba98"
	if changed := keyOf(later.Add(time.Hour)); changed == first {
		t.Fatalf("a changed manifest kept the key %q", changed)
	}
}

// TestProblemsListBlockedSwitches: a queued switch whose target cannot reach
// its server is a problem naming the definition: its copy failed there, or
// the copy was refused and nothing of the version is on the server. One
// whose copy runs, or whose stale refusal was overtaken by a queued copy, is
// none (final review A-I3).
func TestProblemsListBlockedSwitches(t *testing.T) {
	x := newSwitchFixture(t)
	wl1, wl2 := x.wl1.ID, x.wl2.ID
	x.definition(t, "wlc_failed", wl1, testImageRef("1"))
	x.queuedSwitch(t, "wis_failed", "wlc_failed", wl1, testImageRef("1"), "9")
	x.imageCopyJob(t, "sjb_fail", wl1, imageDigest("9"), routing.StorageJobFailed, "image.load_failed", x.e.now)
	x.definition(t, "wlc_refused", wl2, testImageRef("1"))
	x.queuedSwitch(t, "wis_refused", "wlc_refused", wl2, testImageRef("1"), "9")
	sw := x.switchRecord(t, "wis_refused")
	sw.ErrorCode = ImageReasonNoPlatform
	if err := x.e.routes.UpdateWorkloadImageSwitch(x.e.ctx, sw); err != nil {
		t.Fatal(err)
	}
	wl3 := x.addWorkloadServer(t, "srv_wl3", "linux-x86_64").ID
	x.definition(t, "wlc_copying", wl3, testImageRef("1"))
	x.queuedSwitch(t, "wis_copying", "wlc_copying", wl3, testImageRef("1"), "9")
	sw = x.switchRecord(t, "wis_copying")
	sw.ErrorCode = ImageReasonServerOffline
	if err := x.e.routes.UpdateWorkloadImageSwitch(x.e.ctx, sw); err != nil {
		t.Fatal(err)
	}
	x.imageCopyJob(t, "sjb_run", wl3, imageDigest("9"), routing.StorageJobRunning, "", x.e.now)

	list := x.problems(t, x.system)
	failed := problemOf(t, list, ProblemKindSwitchBlocked, "image.load_failed")
	if failed.ServerID != wl1 || failed.DefinitionID != "wlc_failed" || failed.SwitchID != "wis_failed" || failed.Version != "2.17.0" ||
		!slices.Equal(failed.Actions, []string{ProblemActionDismiss}) || failed.Remedy == "" {
		t.Fatalf("failed copy row = %+v", failed)
	}
	refused := problemOf(t, list, ProblemKindSwitchBlocked, ImageReasonNoPlatform)
	if refused.ServerID != wl2 || refused.DefinitionID != "wlc_refused" || refused.Remedy != imageProblemRemedies[ImageReasonNoPlatform] {
		t.Fatalf("refused row = %+v", refused)
	}
	for _, p := range list {
		if p.Kind == ProblemKindSwitchBlocked && p.ServerID == wl3 {
			t.Fatalf("a switch whose copy runs is listed: %+v", p)
		}
	}
}

// TestProblemsOldVersionOffersSwitch: an old_version row names its
// definition and the latest version, and offers the switch action only to a
// caller who may switch the definition's image (final review D-I5).
func TestProblemsOldVersionOffersSwitch(t *testing.T) {
	x := newSwitchFixture(t)
	wl1 := x.wl1.ID
	x.definition(t, "wlc_old", wl1, testImageRef("1"))
	other := "usr_other"
	x.agentDefinition(t, "wlc_personal", wl1, testImageRef("1"), &other)
	rows := map[string]WorkloadImageProblemDTO{}
	for _, p := range x.problems(t, x.owner) {
		if p.Kind == ProblemKindOldVersion {
			rows[p.DefinitionID] = p
		}
	}
	old, personal := rows["wlc_old"], rows["wlc_personal"]
	if old.DefinitionName != "Name wlc_old" || old.LatestVersion != "2.17.0" ||
		!slices.Equal(old.Actions, []string{ProblemActionSwitch, ProblemActionDismiss}) {
		t.Fatalf("owner's old_version row = %+v", old)
	}
	if personal.DefinitionName != "Agent wlc_personal" || !slices.Equal(personal.Actions, []string{ProblemActionDismiss}) {
		t.Fatalf("someone else's template = %+v", personal)
	}
}

// TestProblemsListAMissingVersionWhoseCopyIsRefused: a version a definition
// runs that the server lost, whose self-heal copy is refused every pass (so
// no copy is created and the drift bound is never reached), is a
// predicted_refusal row with the refusal and its remedy, whether or not a
// copy ever delivered it (final review B-I2).
func TestProblemsListAMissingVersionWhoseCopyIsRefused(t *testing.T) {
	for _, delivered := range []bool{false, true} {
		t.Run(map[bool]string{false: "never delivered", true: "delivered, then lost"}[delivered], func(t *testing.T) {
			x := newSwitchFixture(t)
			wl1 := x.wl1.ID
			x.definition(t, "wlc_gen", wl1, testImageRef("9"))
			if delivered {
				x.imageCopyJob(t, "sjb_done", wl1, imageDigest("9"), routing.StorageJobDone, "", x.e.now.Add(-time.Hour))
			}
			x.verdicts[wl1] = map[string]bool{testImageName: false}
			x.reportMissing(wl1, "9")
			if err := x.e.svc.HealWorkloadImageDrift(x.e.ctx, x.e.now); err != nil {
				t.Fatal(err)
			}
			jobs, err := x.e.routes.StorageJobsByTargetKind(x.e.ctx, wl1, routing.StorageJobCopy, false, 0)
			if err != nil || len(jobs) != map[bool]int{false: 0, true: 1}[delivered] {
				t.Fatalf("copies after the refused self-heal = %+v, %v", jobs, err)
			}
			p := problemOf(t, x.problems(t, x.owner), ProblemKindPredictedRefusal, ImageReasonNotAllowed)
			if p.ServerID != wl1 || p.Version != "2.17.0" || !strings.Contains(p.Remedy, "workload_docker_allowed_images") ||
				!slices.Equal(p.Actions, []string{ProblemActionDismiss}) {
				t.Fatalf("row = %+v", p)
			}
		})
	}
}

// TestImportRetryImportsOntoTheRowsServer: the retry of one server's
// import_failed row imports onto that server only, not onto every image
// storage server the caller manages (final review B-M4).
func TestImportRetryImportsOntoTheRowsServer(t *testing.T) {
	x := newSwitchFixture(t)
	x.failedImport(t)
	imp := problemOf(t, x.problems(t, x.owner), ProblemKindImportFailed, ReferenceImportStreamFailed)
	if imp.ServerID != x.st.ID {
		t.Fatalf("row = %+v", imp)
	}
	// A second image storage server the owner manages, marked after the
	// failed import.
	x.declare(x.both.ID, AgentFeatureStorageRole, AgentFeatureStorageVersions, AgentFeatureStorageImages)
	if err := x.e.routes.SetServerStorageWorkloadImages(x.e.ctx, x.both.ID, true); err != nil {
		t.Fatal(err)
	}
	if _, err := x.e.svc.authorizeStorageManage(x.e.ctx, x.owner, x.both.ID); err != nil {
		t.Fatalf("the owner must manage %s: %v", x.both.ID, err)
	}
	if err := x.e.svc.RetryWorkloadImageProblem(x.e.ctx, x.owner, imp.Key); err != nil {
		t.Fatal(err)
	}
	uploads := func(serverID string) int {
		jobs, err := x.e.routes.StorageJobsByServer(x.e.ctx, serverID, false, 0)
		if err != nil {
			t.Fatal(err)
		}
		return len(slices.DeleteFunc(jobs, func(j routing.StorageJob) bool { return j.Kind != routing.StorageJobUpload }))
	}
	if n := uploads(x.st.ID); n != 2 {
		t.Fatalf("uploads onto the row's server = %d, want 2 (the failed one and the retry)", n)
	}
	if n := uploads(x.both.ID); n != 0 {
		t.Fatalf("uploads onto the other image storage server = %d, want 0", n)
	}
	x.e.svc.refImports.mu.Lock()
	defer x.e.svc.refImports.mu.Unlock()
	for key := range x.e.svc.refImports.states {
		if key.serverID == x.both.ID {
			t.Fatalf("the retry planned onto the other image storage server: %+v", key)
		}
	}
}
