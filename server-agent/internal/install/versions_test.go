// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package install

import (
	"op-ai-server-agent/internal/pkgfmt"
	"op-ai-server-agent/internal/transfer"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestFinalPathVariants(t *testing.T) {
	in, d := newLifecycle(t, Options{})
	bin, mod := pkgfmt.KindBinary, pkgfmt.KindModel
	tests := []struct {
		name    string
		spec    placeSpec
		root    string
		rel     string
		wantErr string
	}{
		{"binary legacy", placeSpec{Kind: bin, Name: "llama", Version: "b1"}, d.bin, "llama/b1", ""},
		{"binary variant", placeSpec{Kind: bin, Name: "llama", Version: "b1", Variant: "vulkan"}, d.bin, "llama/b1/vulkan", ""},
		{"model legacy", placeSpec{Kind: mod, Category: "chat", Name: "qwen"}, d.mod, "chat/qwen", ""},
		{"model version", placeSpec{Kind: mod, Category: "chat", Name: "qwen", Version: "v2"}, d.mod, "chat/qwen/v2", ""},
		{"model variant", placeSpec{Kind: mod, Category: "chat", Name: "qwen", Version: "v2", Variant: "q4"}, d.mod, "chat/qwen/v2/q4", ""},
		{"model variant without version", placeSpec{Kind: mod, Category: "chat", Name: "qwen", Variant: "q4"}, "", "", CodeInvalidJob},
		{"binary without version", placeSpec{Kind: bin, Name: "llama"}, "", "", CodeInvalidJob},
		{"reserved variant", placeSpec{Kind: bin, Name: "llama", Version: "b1", Variant: pkgfmt.EmptySegment}, "", "", CodeInvalidJob},
		{"traversal variant", placeSpec{Kind: mod, Category: "chat", Name: "qwen", Version: "v2", Variant: ".."}, "", "", CodeInvalidJob},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			root, rel, err := in.finalPath(nil, tc.spec)
			if tc.wantErr != "" {
				if e, ok := err.(*Error); !ok || e.Code != tc.wantErr {
					t.Fatalf("err = %v, want %s", err, tc.wantErr)
				}
				return
			}
			if err != nil || root != tc.root || rel != tc.rel {
				t.Fatalf("got (%q, %q, %v), want (%q, %q)", root, rel, err, tc.root, tc.rel)
			}
		})
	}
}

// versionedModelRecord is a committed model record at <models>/<segs...>.
func versionedModelRecord(t *testing.T, e ledgerEnv, job string, segs ...string) Record {
	t.Helper()
	dir := filepath.Join(append([]string{e.models}, segs...)...)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	data := []byte("w-" + job)
	if err := os.WriteFile(filepath.Join(dir, "m.gguf"), data, 0o600); err != nil {
		t.Fatal(err)
	}
	return Record{
		JobID: job, PackageID: "p-" + job, Kind: pkgfmt.KindModel, Category: segs[0], Name: segs[1],
		Digest: "d", Path: dir, InstalledAt: time.Unix(1000, 0).UTC(),
		Files: []RecordFile{{RelPath: "m.gguf", Size: int64(len(data)), SHA256: shaHex(data)}},
	}
}

func TestAdmitRefusesNestedInstall(t *testing.T) {
	src, srv := newFakeSource(t)
	data := []byte("weights")
	src.set("job-in", data)
	src.set("job-around", data)
	src.set("job-eq", data)

	t.Run("record above the new path", func(t *testing.T) {
		e := newLedgerEnv(t)
		led := e.open(t)
		must(t, led.Add(versionedModelRecord(t, e, "j-old", "chat", "qwen")))
		in := ledgerInstaller(t, e, led, nil)
		job := modelCopy(t, srv, "job-in", "qwen", tfile{"m.gguf", data})
		job.Package.Version = "v2"
		in.Apply(docOf(job))
		if r := waitPhase(t, in, "job-in", transfer.PhaseFailed); r.ErrorCode != CodeTargetNested {
			t.Fatalf("report = %+v", r)
		}
		if exists(filepath.Join(e.models, ".staging", "job-in")) || len(src.seenRanges()) != 0 {
			t.Fatal("a refused job wrote or dialled")
		}
	})
	t.Run("record below the new path", func(t *testing.T) {
		e := newLedgerEnv(t)
		led := e.open(t)
		must(t, led.Add(versionedModelRecord(t, e, "j-old", "chat", "qwen", "v2")))
		in := ledgerInstaller(t, e, led, nil)
		in.Apply(docOf(modelCopy(t, srv, "job-around", "qwen", tfile{"m.gguf", data})))
		if r := waitPhase(t, in, "job-around", transfer.PhaseFailed); r.ErrorCode != CodeTargetNested {
			t.Fatalf("report = %+v", r)
		}
	})
	t.Run("siblings and equal paths keep their handling", func(t *testing.T) {
		e := newLedgerEnv(t)
		led := e.open(t)
		must(t, led.Add(versionedModelRecord(t, e, "j-old", "chat", "qwen", "v2")))
		in := ledgerInstaller(t, e, led, nil)
		same := modelCopy(t, srv, "job-eq", "qwen", tfile{"m.gguf", data})
		same.Package.Version = "v2"
		in.Apply(docOf(same))
		if r := waitPhase(t, in, "job-eq", transfer.PhaseFailed); r.ErrorCode != CodeTargetExists {
			t.Fatalf("equal path report = %+v", r)
		}
		sib := modelCopy(t, srv, "job-in", "qwen", tfile{"m.gguf", data})
		sib.Package.Version = "v3"
		in.Apply(docOf(sib))
		waitPhase(t, in, "job-in", transfer.PhaseDone)
		if !exists(filepath.Join(e.models, "chat", "qwen", "v3", "m.gguf")) {
			t.Fatal("sibling version not installed")
		}
	})
}

func TestLedgerAcceptsVariantRecord(t *testing.T) {
	e := newLedgerEnv(t)
	l := e.open(t)
	rec := writePackage(t, e.bins, "j1", time.Unix(1000, 0).UTC())
	pkg := filepath.Join(e.bins, "llama", "b1", "vulkan")
	must(t, os.MkdirAll(filepath.Dir(pkg), 0o755))
	must(t, os.Rename(rec.Path, pkg))
	rec.Path, rec.Version, rec.Variant = pkg, "b1", "vulkan"
	must(t, l.Add(rec))
	got := e.open(t).Records()
	if len(got) != 1 || got[0].Path != pkg || got[0].Variant != "vulkan" {
		t.Fatalf("reloaded = %+v", got)
	}
	bad := rec
	bad.JobID, bad.Path = "j2", filepath.Join(e.bins, "llama", "b1", "vulkan", "extra")
	if err := l.Add(bad); err == nil {
		t.Fatal("a path one level too deep was accepted")
	}
}

func TestLegacyRecordStillVerifies(t *testing.T) {
	e := newLedgerEnv(t)
	l := e.open(t)
	rec := writePackage(t, e.bins, "j1", time.Unix(1000, 0).UTC())
	must(t, l.Add(rec))
	reopened := e.open(t)
	if got := reopened.Records(); len(got) != 1 || got[0].Variant != "" || got[0].Path != rec.Path {
		t.Fatalf("legacy record = %+v", got)
	}
	if err := l.verifyTree(rec, nil); err != nil {
		t.Fatalf("legacy tree: %v", err)
	}
}

// TestLedgerBeginRefusesNestedRecord is the final rename's re-check: a record
// that appeared after admission is seen by Begin under the ledger lock.
func TestLedgerBeginRefusesNestedRecord(t *testing.T) {
	e := newLedgerEnv(t)
	l := e.open(t)
	must(t, l.Add(versionedModelRecord(t, e, "j-old", "chat", "qwen")))
	nested := versionedModelRecord(t, e, "j-new", "chat", "qwen", "v2")
	nested.Version = "v2"
	if err := l.Begin(nested); err != ErrLedgerNested {
		t.Fatalf("Begin = %v, want ErrLedgerNested", err)
	}
	sibling := versionedModelRecord(t, e, "j-sib", "chat", "qwen3")
	if err := l.Begin(sibling); err != nil {
		t.Fatalf("sibling Begin = %v", err)
	}
}
