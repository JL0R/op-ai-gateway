// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

//go:build unix

package install

import (
	"encoding/json"
	"op-ai-server-agent/internal/transfer"
	"os"
	"path/filepath"
	"testing"
)

// TestVerifySnapshotPackage: a scripted package verifies against its
// snapshot: untouched it is done, a changed file the script wrote is a
// mismatch named relative to the package root, and the package's stored
// verification state turns failed.
func TestVerifySnapshotPackage(t *testing.T) {
	s := installSnapshotPackage(t, createsVenv)
	keep := []transfer.CopyJob{s.job}
	apply := func(id string) transfer.JobReport {
		t.Helper()
		s.in.Apply(transfer.Document{ETag: id, Target: &transfer.TargetSection{
			Copies:   keep,
			Verifies: []transfer.InstalledVerify{{JobID: id, InstallJobID: "job-s"}},
		}})
		var r transfer.JobReport
		waitFor(t, id+" outcome", func() bool {
			var ok bool
			r, ok = jobReport(s.in, id)
			return ok && (r.Phase == transfer.PhaseDone || r.Phase == transfer.PhaseFailed)
		})
		return r
	}
	if r := apply("ver-1"); r.Phase != transfer.PhaseDone {
		t.Fatalf("verify = %+v", r)
	}
	if v := s.led.Verifications()["job-s"]; v.State != VerificationOK {
		t.Fatalf("verification after a clean verify = %+v", v)
	}
	flipByte(t, filepath.Join(s.final, "venv", "bin", "vllm"))
	requireMismatch(t, apply("ver-2"), "venv/bin/vllm", s.final)
	if v := s.led.Verifications()["job-s"]; v.State != VerificationFailed || v.Class != "file changed" {
		t.Fatalf("verification after a mismatch = %+v", v)
	}
	// A recorded link that is gone (the directory's mode restored, so the
	// link is the first difference in path order).
	bin := filepath.Join(s.final, "venv", "bin")
	fi, err := os.Stat(bin)
	must(t, err)
	must(t, os.Chmod(bin, 0o755))
	must(t, os.Remove(filepath.Join(bin, "python")))
	must(t, os.Chmod(bin, fi.Mode().Perm()))
	requireMismatch(t, apply("ver-3"), "venv/bin/python", s.final)
}

// TestVerifyWSLPackage: a package in a WSL distro is verified by its helper
// with no hash cache handed in (every file hashed there); a changed file is
// a mismatch whose message names no path (the helper's verdict carries a
// class only).
func TestVerifyWSLPackage(t *testing.T) {
	w := newWSLEnv(t, nil)
	p := installWSLScriptless(t, w, "job-a")
	apply := func(id string) transfer.JobReport {
		t.Helper()
		w.in.Apply(transfer.Document{ETag: id, Target: &transfer.TargetSection{
			Copies:   []transfer.CopyJob{p.job},
			Verifies: []transfer.InstalledVerify{{JobID: id, InstallJobID: "job-a"}},
		}})
		var r transfer.JobReport
		waitFor(t, id+" outcome", func() bool {
			var ok bool
			r, ok = jobReport(w.in, id)
			return ok && (r.Phase == transfer.PhaseDone || r.Phase == transfer.PhaseFailed)
		})
		return r
	}
	// A start's check first, so the ledger holds the helper's hash cache.
	if inst, err := w.led.VerifyInstalledWSL(testDistro, p.ep); !inst || err != nil {
		t.Fatalf("start check = %v %v", inst, err)
	}
	if r := apply("ver-1"); r.Phase != transfer.PhaseDone {
		t.Fatalf("verify = %+v", r)
	}
	hdrs := w.stub.headersOf("verify")
	var h struct {
		Mode  string            `json:"mode"`
		Cache []json.RawMessage `json:"cache"`
	}
	must(t, json.Unmarshal([]byte(hdrs[len(hdrs)-1]), &h))
	if h.Mode != "archive" || len(h.Cache) != 0 {
		t.Fatalf("verify header = %s, want archive mode without a cache", hdrs[len(hdrs)-1])
	}
	flipByte(t, filepath.Join(p.final, "lib", "libggml.so"))
	requireMismatch(t, apply("ver-2"), "", p.final)
}
