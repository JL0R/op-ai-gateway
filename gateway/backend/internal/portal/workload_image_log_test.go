// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package portal

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"op-ai-gateway/internal/routing"
	"strings"
	"sync"
	"testing"
	"time"
)

// imageLogRecords is a slog handler that keeps the records of the
// "workload image" lines.
type imageLogRecords struct {
	mu   sync.Mutex
	recs []slog.Record
}

func (h *imageLogRecords) Enabled(context.Context, slog.Level) bool { return true }
func (h *imageLogRecords) WithAttrs([]slog.Attr) slog.Handler       { return h }
func (h *imageLogRecords) WithGroup(string) slog.Handler            { return h }
func (h *imageLogRecords) Handle(_ context.Context, r slog.Record) error {
	if strings.HasPrefix(r.Message, "workload image") {
		h.mu.Lock()
		h.recs = append(h.recs, r.Clone())
		h.mu.Unlock()
	}
	return nil
}

// captureImageLogs routes slog's default logger to a recorder until the test
// ends.
func captureImageLogs(t *testing.T) *imageLogRecords {
	t.Helper()
	h := &imageLogRecords{}
	prev := slog.Default()
	slog.SetDefault(slog.New(h))
	t.Cleanup(func() { slog.SetDefault(prev) })
	return h
}

// take returns the records since the last take, as message -> attributes,
// and fails on a repeated message.
func (h *imageLogRecords) take(t *testing.T) map[string]map[string]string {
	t.Helper()
	h.mu.Lock()
	defer h.mu.Unlock()
	out := map[string]map[string]string{}
	for _, r := range h.recs {
		if _, dup := out[r.Message]; dup {
			t.Fatalf("line %q logged twice", r.Message)
		}
		attrs := map[string]string{}
		r.Attrs(func(a slog.Attr) bool {
			attrs[a.Key] = a.Value.String()
			return true
		})
		out[r.Message] = attrs
	}
	h.recs = nil
	return out
}

// stableImageLogKeys are the only attribute names an image line may carry.
var stableImageLogKeys = map[string]bool{
	"image": true, "version": true, "server": true, "job": true, "switch": true,
	"definition": true, "state": true, "code": true, "digest": true, "package": true, "outcome": true,
	"actor": true, "build": true, "reason": true,
}

// wantImageLine fails unless lines holds msg with exactly the attributes
// want, and every value of every line is free of a path or a registry URL.
func wantImageLine(t *testing.T, lines map[string]map[string]string, msg string, want map[string]string) {
	t.Helper()
	got, ok := lines[msg]
	if !ok {
		t.Fatalf("no line %q in %v", msg, lines)
	}
	if len(got) != len(want) {
		t.Fatalf("line %q attributes = %v, want %v", msg, got, want)
	}
	for k, v := range want {
		if got[k] != v {
			t.Fatalf("line %q attributes = %v, want %v", msg, got, want)
		}
	}
	noImageLogLeak(t, lines)
}

// imageLogLeakText is the text of the errors the tests inject: a path, a
// registry URL and daemon wording. It must reach no attribute.
const imageLogLeakText = "open /var/lib/leakroot/images/x: permission denied; pull https://registry.example/v2/ failed"

// noImageLogLeak fails when a line has an attribute outside the stable set,
// or a value holding a path, a URL, the images root or the injected error
// text; the image reference host op-images.invalid may appear.
func noImageLogLeak(t *testing.T, lines map[string]map[string]string) {
	t.Helper()
	for line, attrs := range lines {
		for k, v := range attrs {
			if !stableImageLogKeys[k] {
				t.Fatalf("line %q has attribute %q", line, k)
			}
			plain := strings.ReplaceAll(v, "op-images.invalid", "")
			for _, bad := range []string{"/", "://", "leakroot", "permission denied", "registry.example"} {
				if strings.Contains(plain, bad) {
					t.Fatalf("line %q attribute %s = %q holds %q", line, k, v, bad)
				}
			}
		}
	}
}

// TestImageLogLinesCarryStableFields: a switch, a copy queue, a self-heal and
// an import plan each log their step once, with the stable attributes and no
// path, registry URL or error text.
func TestImageLogLinesCarryStableFields(t *testing.T) {
	logs := captureImageLogs(t)

	t.Run("switch and copy queue", func(t *testing.T) {
		x := newSwitchFixture(t)
		x.definition(t, "wlc_gen", x.wl1.ID, testImageRef("1"))
		logs.take(t)
		out := x.apply(t, x.owner, "2.17.0", "wlc_gen")
		if len(out) != 1 {
			t.Fatalf("switch = %+v", out)
		}
		lines := logs.take(t)
		wantImageLine(t, lines, "workload image: switch recorded", map[string]string{
			"image": testImageName, "digest": imageDigest("9"), "server": x.wl1.ID, "definition": "wlc_gen",
			"switch": out[0].ID, "state": routing.WorkloadImageSwitchQueued, "actor": out[0].InitiatedBy,
		})
		jobs := x.switchJobs(t, x.wl1.ID)
		if len(jobs) != 1 {
			t.Fatalf("copies = %+v", jobs)
		}
		wantImageLine(t, lines, "workload image: copy queued", map[string]string{
			"image": testImageName, "version": "2.17.0", "server": x.wl1.ID, "job": jobs[0].ID, "reason": ImageCopyReasonSwitch, "actor": imageActorSystem,
		})
	})

	t.Run("self-heal", func(t *testing.T) {
		x := newSwitchFixture(t)
		x.definition(t, "wlc_a", x.wl1.ID, testImageRef("9"))
		x.preCopyJobAt(t, "sjb_done_wl1", x.wl1.ID, "9", ImageCopyReasonRollout, routing.StorageJobDone, "", x.e.now.Add(-10*time.Minute))
		x.reportMissing(x.wl1.ID, "9")
		logs.take(t)
		x.healPass(t, x.e.now)
		lines := logs.take(t)
		wantImageLine(t, lines, "workload image: missing on the server, copying it again", map[string]string{
			"image": testImageName, "version": "2.17.0", "digest": imageDigest("9"), "server": x.wl1.ID, "state": WorkloadImageStateMissing, "actor": imageActorSystem,
			"job": lines["workload image: missing on the server, copying it again"]["job"],
		})
	})

	t.Run("import plan", func(t *testing.T) {
		f := newRefImportFixture(t)
		logs.take(t)
		imports := f.plan(t, refManifest(refBuiltAt, "1"), f.e.now, false)
		if len(imports) != 1 {
			t.Fatalf("imports = %+v", imports)
		}
		lines := logs.take(t)
		wantImageLine(t, lines, "workload image: import: upload started", map[string]string{
			"image": "agent-codex", "version": "2.16.1-" + hexOf("1")[:12], "server": f.st.ID, "job": imports[0].JobID, "actor": imageActorSystem,
		})
	})

	t.Run("stall", func(t *testing.T) {
		x := newSwitchFixture(t)
		at := func(m int) time.Time { return x.e.now.Add(time.Duration(m) * time.Minute) }
		x.runningImageCopy(t, "sjb_run", x.wl1.ID, "9", ImageCopyReasonPreCopy, at(-1))
		x.e.svc.SetStorageJobProgressLookup(func(id string) (StorageJobProgressDTO, bool) {
			return StorageJobProgressDTO{Phase: "transferring", BytesDone: 40, BytesTotal: 100}, id == "sjb_run"
		})
		x.stallPass(t, at(0))
		logs.take(t)
		x.e.svc.clock = func() time.Time { return at(10) }
		x.stallPass(t, at(10))
		lines := logs.take(t)
		retry := lines["workload image: copy stalled"]["job"]
		if retry == "" || retry == "sjb_run" {
			t.Fatalf("the retried line carries job %q, want the retry job", retry)
		}
		wantImageLine(t, lines, "workload image: copy stalled", map[string]string{
			"image": testImageName, "version": "2.17.0", "digest": imageDigest("9"), "server": x.wl1.ID, "job": retry,
			"state": routing.StorageJobCancelled, "code": CodeImageCopyStalled, "outcome": "retried", "actor": imageActorSystem,
		})
		x.stallPass(t, at(11))
		x.e.svc.clock = func() time.Time { return at(21) }
		logs.take(t)
		x.stallPass(t, at(21))
		wantImageLine(t, logs.take(t), "workload image: copy stalled", map[string]string{
			"image": testImageName, "version": "2.17.0", "digest": imageDigest("9"), "server": x.wl1.ID, "job": retry,
			"state": routing.StorageJobFailed, "code": CodeImageCopyStalled, "outcome": "failed", "actor": imageActorSystem,
		})
	})

	t.Run("problem action", func(t *testing.T) {
		x := newSwitchFixture(t)
		x.definition(t, "wlc_rb", x.wl1.ID, testImageRef("1"))
		x.autoUpdate(t, "wlc_rb")
		x.autoRollback(t, "wis_rb1", "wlc_rb", x.wl1.ID, "crashed", x.e.now.Add(-time.Hour))
		first := problemOf(t, x.problems(t, x.owner), ProblemKindAutoRollback, "crashed")
		logs.take(t)
		if err := x.e.svc.DismissWorkloadImageProblem(x.e.ctx, x.owner, first.Key); err != nil {
			t.Fatal(err)
		}
		lines := logs.take(t)
		got := lines["workload image: problem dismissed"]
		if got["actor"] != "usr_owner" || got["state"] != ProblemKindAutoRollback || got["code"] != "crashed" {
			t.Fatalf("dismissed line = %v", got)
		}
		noImageLogLeak(t, lines)
	})

	t.Run("retention", func(t *testing.T) {
		f := newWorkloadImagesFixture(t)
		for v := 0; v <= 3; v++ {
			f.ready(t, "spk_v"+string(rune('0'+v)), string(rune('0'+v)), string(rune('0'+v)), f.hours(v-10))
		}
		logs.take(t)
		f.e.svc.retainWorkloadImages(f.e.ctx, f.st.ID, testImageName)
		lines := logs.take(t)
		got := lines["workload image: retention: package deleted"]
		if got["package"] != "spk_v0" || got["server"] != f.st.ID || got["outcome"] != "deleted" || got["image"] != testImageName {
			t.Fatalf("retention line = %v", got)
		}
		noImageLogLeak(t, lines)
	})

	// A skipped package's line carries a fixed code, never the sentinel
	// error's sentence (final review B-M2).
	for _, tc := range []struct{ name, code string }{
		{"referenced", RetentionCodeReferenced},
		{"busy", RetentionCodeBusy},
		{"excluded", RetentionCodeSkipped},
	} {
		t.Run("retention skip "+tc.name, func(t *testing.T) {
			f := newWorkloadImagesFixture(t)
			for v := 0; v <= 3; v++ {
				f.ready(t, "spk_v"+string(rune('0'+v)), string(rune('0'+v)), string(rune('0'+v)), f.hours(v-10))
			}
			switch tc.name {
			case "referenced":
				f.definition(t, "wlc_pin", f.wl2.ID, testImageRef("0"))
			case "busy":
				f.runningCopy(t, "sjb_busy", "spk_v0")
			case "excluded":
				if err := f.e.routes.SetStoragePackageExcluded(f.e.ctx, "spk_v0", true); err != nil {
					t.Fatal(err)
				}
			}
			logs.take(t)
			f.e.svc.retainWorkloadImages(f.e.ctx, f.st.ID, testImageName)
			lines := logs.take(t)
			got := lines["workload image: retention: package skipped"]
			if got["package"] != "spk_v0" || got["outcome"] != "skipped" || got["code"] != tc.code {
				t.Fatalf("skipped line = %v, want code %q", got, tc.code)
			}
			noImageLogLeak(t, lines)
		})
	}

	t.Run("import failure keeps the error out", func(t *testing.T) {
		f := newRefImportFixture(t)
		imports := f.plan(t, refManifest(refBuiltAt, "1"), f.e.now, false)
		logs.take(t)
		f.e.svc.NoteReferenceImageImport(f.e.ctx, imports[0].JobID, errors.New(imageLogLeakText), f.e.now)
		lines := logs.take(t)
		wantImageLine(t, lines, "workload image: import: the stream failed", map[string]string{
			"image": "agent-codex", "version": "2.16.1-" + hexOf("1")[:12], "server": f.st.ID, "job": imports[0].JobID,
			"code": ReferenceImportStreamFailed, "actor": imageActorSystem,
		})
	})

	t.Run("failure codes", func(t *testing.T) {
		wrapped := fmt.Errorf("%s: %w", imageLogLeakText, context.Canceled)
		if got := imageErrCode(wrapped); got != "canceled" {
			t.Fatalf("code = %q", got)
		}
		if got := imageErrCode(errors.New(imageLogLeakText)); got != "failed" {
			t.Fatalf("code = %q", got)
		}
	})
}

// TestEditorCopyQueueFailureNamesTheActor: the line of an editor save whose
// image copy could not be queued names the saving user (final review A-M6).
func TestEditorCopyQueueFailureNamesTheActor(t *testing.T) {
	x := newSwitchFixture(t)
	x.definition(t, "wlc_gen", x.wl1.ID, testImageRef("1"))
	x.e.svc.routes = &lockProbeStore{Store: x.e.svc.routes, svc: x.e.svc, fail: errTestStore}
	logs := captureImageLogs(t)
	req := WorkloadContainerRequest{Name: "n", ServerID: x.wl1.ID, Image: testImageRef("9"), MemoryMB: 256, Mode: routing.WorkloadModeManual}
	if _, err := x.e.svc.UpdateWorkloadContainer(x.e.ctx, x.owner, "wlc_gen", req); err != nil {
		t.Fatal(err)
	}
	const msg = "workload image: queueing the copy of an editor image change failed"
	lines := logs.take(t)
	if attrs, ok := lines[msg]; !ok || attrs["actor"] != x.owner.UserID {
		t.Fatalf("line %q = %v (logged: %v)", msg, attrs, lines)
	}
}
