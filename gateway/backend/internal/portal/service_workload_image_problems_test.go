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
	// wl4: a failed copy of 2.16.1.
	x.imageCopyJob(t, "sjb_fail", wl4, imageDigest("1"), routing.StorageJobFailed, "copy.verify_failed", now.Add(-30*time.Minute))
	// The reference build: a pack error and a failed import.
	importJob := x.failedImport(t)

	list := x.problems(t, x.system)
	retry, dismiss, switchNow := []string{ProblemActionRetry}, []string{ProblemActionDismiss}, []string{ProblemActionSwitchNow}
	want := []WorkloadImageProblemDTO{
		{
			Kind: ProblemKindBuildError, Severity: ProblemSeverityProblem, Code: "pack.failed", Image: "agent-other",
			Actions: dismiss, Since: time.Date(2027, 1, 1, 10, 0, 0, 0, time.UTC),
		},
		{
			Kind: ProblemKindImportFailed, Severity: ProblemSeverityProblem, Code: ReferenceImportStreamFailed,
			ServerID: x.st.ID, ServerName: x.st.Name, Image: testImageName, Version: "3.0.0-" + hexOf("7")[:12], JobID: importJob,
			Actions: retry, Since: now,
		},
		{
			Kind: ProblemKindCopyFailed, Severity: ProblemSeverityProblem, Code: "copy.verify_failed", ServerID: wl4, ServerName: "name-" + wl4,
			Image: testImageName, Version: "2.16.1", JobID: "sjb_fail", Actions: retry, Since: now.Add(-29 * time.Minute),
		},
		{
			Kind: ProblemKindStalled, Severity: ProblemSeverityProblem, Code: CodeImageCopyStalled, ServerID: wl1, ServerName: x.wl1.Name,
			Image: testImageName, Version: "2.17.0", JobID: "sjb_stall", Actions: retry, Since: now.Add(-time.Hour),
		},
		{
			Kind: ProblemKindDriftExhausted, Severity: ProblemSeverityProblem, Code: CodeImageDriftExhausted, ServerID: wl3, ServerName: "name-" + wl3,
			Image: testImageName, Version: "2.17.0", JobID: "sjb_heal_c", Actions: retry, Since: now.Add(-time.Hour),
		},
		{
			Kind: ProblemKindAutoRollback, Severity: ProblemSeverityProblem, Code: "crashed", ServerID: wl2, ServerName: x.wl2.Name,
			Image: testImageName, Version: "2.17.0", DefinitionID: "wlc_rb", SwitchID: "wis_rb", Actions: dismiss, Since: now.Add(-10 * time.Minute),
		},
		{
			Kind: ProblemKindWaitingIdle, Severity: ProblemSeverityProblem, Code: CodeImageSwitchWaitingIdle, ServerID: wl2, ServerName: x.wl2.Name,
			Image: testImageName, Version: "2.17.0", DefinitionID: "wlc_wait", SwitchID: "wis_wait", Actions: switchNow, Since: now.Add(-25 * time.Hour),
		},
		{
			Kind: ProblemKindPredictedRefusal, Severity: ProblemSeverityProblem, Code: ImageReasonNotAllowed, ServerID: wl1, ServerName: x.wl1.Name,
			Image: testImageName, Version: "2.17.0", Actions: dismiss, Since: now.Add(time.Hour),
			Remedy: "add op-images.invalid/agent-codex to workload_docker_allowed_images",
		},
		{
			Kind: ProblemKindOldVersion, Severity: ProblemSeverityInfo, Code: CodeImageNewerVersionAvailable, ServerID: wl1, ServerName: x.wl1.Name,
			Image: testImageName, Version: "2.16.1", DefinitionID: "wlc_old", Actions: dismiss, Since: now.Add(time.Hour),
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
	if key := problemOf(t, list, ProblemKindCopyFailed, "copy.verify_failed").Key; key != "copy_failed|"+wl4+"|"+imageDigest("1")+"|copy.verify_failed|sjb_fail" {
		t.Fatalf("copy_failed key = %q", key)
	}

	// An unreadable build manifest is a build error of its own; the last
	// good build's rows stay.
	x.e.svc.NoteReferenceManifestInvalid()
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
	x.imageCopyJob(t, "sjb_fail", x.wl2.ID, imageDigest("1"), routing.StorageJobFailed, "copy.verify_failed", x.e.now.Add(-time.Hour))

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

	failed := problemOf(t, x.problems(t, x.system), ProblemKindCopyFailed, "copy.verify_failed")
	if err := x.e.svc.DismissWorkloadImageProblem(x.e.ctx, x.system, failed.Key); !errors.Is(err, ErrWorkloadImageProblemNoAction) {
		t.Fatalf("dismiss of a retry-only problem = %v", err)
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
// starts a self-heal copy; an import failure imports now.
func TestProblemsRetry(t *testing.T) {
	x := newSwitchFixture(t)
	wl1, wl2 := x.wl1.ID, x.wl2.ID
	wl3 := x.addWorkloadServer(t, "srv_wl3", "linux-x86_64").ID
	now := x.e.now

	// copy_failed on wl1 (the owner's): the retry is the owner's copy.
	x.imageCopyJob(t, "sjb_fail", wl1, imageDigest("1"), routing.StorageJobFailed, "copy.verify_failed", now.Add(-time.Hour))
	failed := problemOf(t, x.problems(t, x.owner), ProblemKindCopyFailed, "copy.verify_failed")
	if err := x.e.svc.RetryWorkloadImageProblem(x.e.ctx, x.member, failed.Key); !errors.Is(err, ErrWorkloadImageProblemRetryRefused) ||
		!strings.HasSuffix(err.Error(), copyResultServerNotFound) {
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
	if err := x.e.svc.RetryWorkloadImageProblem(x.e.ctx, x.owner, exhausted.Key); !errors.Is(err, ErrWorkloadImageProblemRetryRefused) {
		t.Fatalf("retry by a reader of the copy's storage server = %v", err)
	}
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
	if err := x.e.svc.RetryWorkloadImageProblem(x.e.ctx, x.member, imp.Key); !errors.Is(err, ErrStorageManageForbidden) {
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
	// wl2: a failed copy from the fixture's storage server and one from the
	// outsider, which only system scope reads.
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
