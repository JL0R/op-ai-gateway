// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package install

import (
	"context"
	"encoding/json"
	"op-ai-server-agent/internal/sample"
	"reflect"
	"strings"
	"testing"
	"time"
)

// inventoryEntry returns the job's entry of the pending installed-package
// inventory (resent, so it is always there).
func inventoryEntry(t *testing.T, in *Installer, jobID string) sample.InstalledPackage {
	t.Helper()
	in.ResendInstalledPackages()
	p, _ := in.PendingInstalledPackages()
	if p == nil {
		t.Fatal("no inventory offered")
	}
	for _, e := range *p {
		if e.JobID == jobID {
			return e
		}
	}
	t.Fatalf("job %s not in the inventory %+v", jobID, *p)
	return sample.InstalledPackage{}
}

// TestInventoryV2Fields: every native entry carries target "native"; a plain
// record carries no snapshot digest and no verification, a snapshot record
// both once it was re-verified.
func TestInventoryV2Fields(t *testing.T) {
	e := newLedgerEnv(t)
	led := e.open(t)
	plain := writePackage(t, e.bins, "j-plain", time.Unix(1000, 0).UTC())
	must(t, led.Add(plain))
	in := ledgerInstaller(t, e, led, nil)
	led.Reverify(context.Background())

	got := inventoryEntry(t, in, "j-plain")
	if got.Target != "native" || got.SnapshotDigest != "" || got.Verification != nil {
		t.Fatalf("plain entry = %+v", got)
	}
	raw, err := json.Marshal(got)
	must(t, err)
	for _, k := range []string{`"snapshot_digest"`, `"verification"`} {
		if strings.Contains(string(raw), k) {
			t.Fatalf("plain entry carries %s: %s", k, raw)
		}
	}
	if !strings.Contains(string(raw), `"target":"native"`) {
		t.Fatalf("plain entry without its target: %s", raw)
	}

	t.Run("snapshot", func(t *testing.T) {
		rec := writeScriptedPackage(t, e.bins, "j-snap")
		installScripted(t, led, rec)
		// Before the first re-verification nothing is claimed about the disk.
		if got := inventoryEntry(t, in, "j-snap"); got.SnapshotDigest != "" || got.Verification != nil {
			t.Fatalf("snapshot entry before Reverify = %+v", got)
		}
		led.Reverify(context.Background())
		committed, _ := led.Committed("j-snap")
		got := inventoryEntry(t, in, "j-snap")
		if got.Target != "native" || got.SnapshotDigest != committed.SnapshotDigest || got.Verification == nil ||
			got.Verification.State != VerificationOK || got.Verification.Class != "" || got.Verification.At.IsZero() {
			t.Fatalf("snapshot entry = %+v (verification %+v)", got, got.Verification)
		}
		raw, err := json.Marshal(got.Verification)
		must(t, err)
		if !strings.HasPrefix(string(raw), `{"state":"ok","at":`) {
			t.Fatalf("verification wire form = %s", raw)
		}
		if p := inventoryEntry(t, in, "j-plain"); p.Verification != nil || p.SnapshotDigest != "" {
			t.Fatalf("plain entry beside a snapshot record = %+v", p)
		}
	})
}

func TestInventoryReportsVariant(t *testing.T) {
	e := newLedgerEnv(t)
	led := e.open(t)
	rec := versionedModelRecord(t, e, "j-var", "chat", "qwen", "v2", "q4")
	rec.Version, rec.Variant = "v2", "q4"
	must(t, led.Add(rec))
	in := ledgerInstaller(t, e, led, nil)
	if got := inventoryEntry(t, in, "j-var"); got.Variant != "q4" || got.Version != "v2" {
		t.Fatalf("entry = %+v", got)
	}
}

// TestInventoryReportsSharedAndDeps: a shared package's entry carries
// shared (and as_dependency when installed only for a dependant), a
// dependant's its dependencies by key and digest; a plain entry carries
// none of them.
func TestInventoryReportsSharedAndDeps(t *testing.T) {
	e := newLedgerEnv(t)
	led := e.open(t)
	sh := binaryRecordAt(t, e, "j-sh", ".shared", "cudart", "b1", "cuda-12.4")
	sh.AsDependency = true
	dep := binaryRecordAt(t, e, "j-dep", "llama", "b1")
	dep.Dependencies = []DependencyRef{refOf(sh)}
	plain := binaryRecordAt(t, e, "j-plain", "llama", "b2")
	for _, r := range []Record{sh, dep, plain} {
		must(t, led.Add(r))
	}
	in := ledgerInstaller(t, e, led, nil)

	if got := inventoryEntry(t, in, "j-sh"); !got.Shared || !got.AsDependency || len(got.Dependencies) != 0 {
		t.Fatalf("shared entry = %+v", got)
	}
	want := []sample.InstalledDependency{{Kind: "binary", Name: "cudart", Version: "b1", Variant: "cuda-12.4", Digest: sh.Digest}}
	if got := inventoryEntry(t, in, "j-dep"); got.Shared || got.AsDependency || !reflect.DeepEqual(got.Dependencies, want) {
		t.Fatalf("dependant entry = %+v", got)
	}
	raw, err := json.Marshal(inventoryEntry(t, in, "j-plain"))
	must(t, err)
	if strings.Contains(string(raw), `"shared"`) || strings.Contains(string(raw), `"dependencies"`) || strings.Contains(string(raw), `"as_dependency"`) {
		t.Fatalf("plain entry carries shared fields: %s", raw)
	}
}
