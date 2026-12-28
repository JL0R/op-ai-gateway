// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package vm

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestTailBufferKeepsLast4KiB(t *testing.T) {
	var tb tailBuffer
	data := make([]byte, 10<<10)
	for i := range data {
		data[i] = byte('a' + i%26)
	}
	for off := 0; off < len(data); off += 1000 {
		end := min(off+1000, len(data))
		if _, err := tb.Write(data[off:end]); err != nil {
			t.Fatal(err)
		}
	}
	if got := tb.String(); got != string(data[len(data)-tailBytes:]) || len(got) != 4096 {
		t.Fatalf("tail len %d mismatch", len(got))
	}
}

func TestIsCIDInUse(t *testing.T) {
	msg := "qemu-system-x86_64: -device vhost-vsock-pci,guest-cid=100002: vhost-vsock: unable to set guest cid: Address already in use"
	if !isCIDInUse(msg) || !isCIDInUse(strings.ToUpper(msg)) {
		t.Fatal("expected true")
	}
	if isCIDInUse("kvm: permission denied") {
		t.Fatal("expected false")
	}
	if err := fmt.Errorf("qemu exited: %w", errCIDInUse); !errors.Is(err, errCIDInUse) {
		t.Fatal("errCIDInUse must be wrappable")
	}
}

func TestReasonOf(t *testing.T) {
	if reasonOf(errors.Join(errors.New("x"), &Error{Reason: ReasonExited})) != ReasonExited || reasonOf(errors.New("x")) != "" {
		t.Fatal("reasonOf mismatch")
	}
}

func TestInstanceStateRoundTrip(t *testing.T) {
	dir := runDir(t.TempDir(), "rt-1")
	in := InstanceState{
		Kind: KindPrep, RuntimeID: "prep-0123456789abcdef", SpecHash: "h", CID: 100007,
		PIDs:      PIDs{QEMU: 10, Virtiofsd: []int{11, 12}, Passt: 13},
		QMPSocket: "/s/qmp.sock", Proto: 1, Shares: []string{"a"}, Areas: []string{"b"},
		StartedAt: time.Date(2026, 12, 27, 1, 2, 3, 0, time.UTC), AgentVersion: "0.42.0",
	}
	if err := writeState(dir, in); err != nil {
		t.Fatal(err)
	}
	got, err := readState(dir)
	if err != nil {
		t.Fatal(err)
	}
	in.Format = 1
	if got.Format != in.Format || got.Kind != in.Kind || got.RuntimeID != in.RuntimeID || got.SpecHash != in.SpecHash ||
		got.CID != in.CID || got.QMPSocket != in.QMPSocket || got.Proto != in.Proto || got.AgentVersion != in.AgentVersion ||
		!got.StartedAt.Equal(in.StartedAt) || got.PIDs.QEMU != 10 || len(got.PIDs.Virtiofsd) != 2 || got.PIDs.Passt != 13 ||
		len(got.Shares) != 1 || len(got.Areas) != 1 {
		t.Fatalf("round trip: %+v", got)
	}
	if entries, _ := os.ReadDir(dir); len(entries) != 1 {
		t.Fatalf("temp file left behind: %v", entries)
	}

	// Kind "" reads as instance.
	in.Kind = ""
	_ = writeState(dir, in)
	if got, _ = readState(dir); got.Kind != KindInstance {
		t.Fatalf("kind = %q", got.Kind)
	}

	// Format 2: errStateFormat, PIDs still readable.
	raw := `{"format":2,"pids":{"qemu":42}}`
	if err := os.WriteFile(filepath.Join(dir, "instance.json"), []byte(raw), 0o600); err != nil {
		t.Fatal(err)
	}
	got, err = readState(dir)
	if !errors.Is(err, errStateFormat) || got.PIDs.QEMU != 42 {
		t.Fatalf("err=%v pids=%+v", err, got.PIDs)
	}
}

func TestSyncDir(t *testing.T) {
	if err := syncDir(t.TempDir()); err != nil {
		t.Fatal(err)
	}
	if err := syncDir(filepath.Join(t.TempDir(), "missing")); err == nil {
		t.Fatal("missing dir must error")
	}
}
