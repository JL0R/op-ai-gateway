// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package vm

import (
	"context"
	"fmt"
	"op-ai-server-agent/internal/vmproto"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
)

// leftover writes the state of a VM that outlived its agent, with fake live
// pids whose cmdlines name its sock dir, and returns its run dir.
func (h *vmHarness) leftover(t *testing.T, kind, rid string, cid uint32, pids PIDs) string {
	t.Helper()
	rd := runDir(h.dir, rid)
	if kind == KindInstance {
		rd = runDir(h.dir, fmt.Sprintf("vm-%016x", cid))
	}
	st := InstanceState{
		Kind: kind, RuntimeID: rid, CID: cid, PIDs: pids, QMPSocket: qmpSocket(h.dir, cid),
		Proto: vmproto.Version, AgentVersion: "0.41.0",
	}
	if err := writeState(rd, st); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(sockDir(h.dir, cid), 0o700); err != nil {
		t.Fatal(err)
	}
	sd := sockDir(h.dir, cid)
	if pids.QEMU != 0 {
		h.pids.set(pids.QEMU, "qemu\x00-qmp\x00unix:"+qmpSocket(h.dir, cid)+",server=on,wait=off\x00")
	}
	for i, p := range pids.Virtiofsd {
		h.pids.set(p, "virtiofsd\x00--socket-path="+shareSocket(h.dir, cid, i)+"\x00")
	}
	if pids.Passt != 0 {
		h.pids.set(pids.Passt, "passt\x00--socket\x00"+filepath.Join(sd, "net.sock")+"\x00")
	}
	return rd
}

func assertGone(t *testing.T, paths ...string) {
	t.Helper()
	for _, p := range paths {
		if exists(p) {
			t.Errorf("%s left behind", p)
		}
	}
}

func neverGraceful(t *testing.T) func(string) bool {
	return func(rid string) bool {
		t.Errorf("graceful(%q) called", rid)
		return false
	}
}

func TestSweepKillsLeftoversVerifiesCmdline(t *testing.T) {
	h := newVMHarness(t)
	cid := cidBase + 7
	rd := h.leftover(t, KindInstance, "ctr_a", cid, PIDs{QEMU: 501, Virtiofsd: []int{502, 503}, Passt: 504})
	var asked []string
	err := h.b.Sweep(context.Background(), func(rid string) bool { asked = append(asked, rid); return false })
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(asked, []string{"ctr_a"}) {
		t.Fatalf("graceful asked for %v", asked)
	}
	want := []string{"501:killed", "504:killed", "502:killed", "503:killed"}
	if got := h.pids.signals(); !sameSet(got, want) || got[0] != "501:killed" {
		t.Fatalf("signals %v, want qemu first, then %v", got, want[1:])
	}
	assertGone(t, rd, sockDir(h.dir, cid))
	if got, err := h.b.cids.Reserve(func() map[uint32]bool { return stateCIDs(h.dir) }); err != nil || got != cidBase {
		t.Fatalf("Reserve = %d, %v", got, err)
	}
}

func sameSet(a, b []string) bool {
	a, b = slices.Clone(a), slices.Clone(b)
	slices.Sort(a)
	slices.Sort(b)
	return slices.Equal(a, b)
}

func TestSweepSkipsReusedPid(t *testing.T) {
	h := newVMHarness(t)
	cid := cidBase + 3
	rd := h.leftover(t, KindInstance, "ctr_a", cid, PIDs{QEMU: 601, Virtiofsd: []int{602}, Passt: 603})
	// The pids are alive but now belong to unrelated processes.
	for _, p := range []int{601, 602, 603} {
		h.pids.set(p, "bash\x00-l\x00")
	}
	if err := h.b.Sweep(context.Background(), func(string) bool { return true }); err != nil {
		t.Fatal(err)
	}
	if got := h.pids.signals(); len(got) != 0 {
		t.Fatalf("signalled reused pids: %v", got)
	}
	select {
	case cid := <-h.g.hellos:
		t.Fatalf("hello sent to CID %d without a live qemu", cid)
	default:
	}
	assertGone(t, rd, sockDir(h.dir, cid))
}

func TestSweepGracefulForVolumes(t *testing.T) {
	h := newVMHarness(t)
	cid := cidBase + 4
	rd := h.leftover(t, KindInstance, "ctr_a", cid, PIDs{QEMU: 701, Virtiofsd: []int{702}, Passt: 703})
	h.g.boot(cid, &fakeProc{pid: 701, done: make(chan struct{})})
	var mu sync.Mutex
	var stopsAtKill []int
	h.pids.onSignal = func(pid int, _ os.Signal) {
		if pid == 701 {
			mu.Lock()
			stopsAtKill = append(stopsAtKill, len(h.g.stops))
			mu.Unlock()
		}
	}
	if err := h.b.Sweep(context.Background(), func(rid string) bool { return rid == "ctr_a" }); err != nil {
		t.Fatal(err)
	}
	select {
	case got := <-h.g.hellos:
		if got != cid {
			t.Fatalf("hello to CID %d, want %d", got, cid)
		}
	default:
		t.Fatal("no hello: the sweep did not reconnect")
	}
	mu.Lock()
	defer mu.Unlock()
	if len(stopsAtKill) != 1 || stopsAtKill[0] != 1 {
		t.Fatalf("stop frames received when qemu was killed: %v, want [1]", stopsAtKill)
	}
	if ev := <-h.g.stops; ev.graceMS != int(agentStopGrace/time.Millisecond) {
		t.Fatalf("stop grace %d ms", ev.graceMS)
	}
	if got := h.pids.signals(); got[0] != "701:killed" || !slices.Contains(got, "702:terminated") || !slices.Contains(got, "703:terminated") {
		t.Fatalf("signals %v", got)
	}
	assertGone(t, rd, sockDir(h.dir, cid))
}

func TestSweepKillsLeftoverPrepVM(t *testing.T) {
	h := newVMHarness(t)
	cid := cidBase + 5
	rd := h.leftover(t, KindPrep, "prep-00000000000000ab", cid, PIDs{QEMU: 801, Virtiofsd: []int{802}})
	h.g.boot(cid, &fakeProc{pid: 801, done: make(chan struct{})})
	if err := h.b.Sweep(context.Background(), neverGraceful(t)); err != nil {
		t.Fatal(err)
	}
	if got, want := h.pids.signals(), []string{"801:killed", "802:killed"}; !slices.Equal(got, want) {
		t.Fatalf("signals %v, want %v", got, want)
	}
	select {
	case <-h.g.hellos:
		t.Fatal("a prep VM got a hello")
	default:
	}
	assertGone(t, rd, sockDir(h.dir, cid))
}

func TestSweepRemovesStaleRootfsTmp(t *testing.T) {
	h := newVMHarness(t)
	tmp := filepath.Join(h.dir, "rootfs", strings.Repeat("c", 64)+".img.tmp")
	if err := os.MkdirAll(filepath.Dir(tmp), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(tmp, []byte("half"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := h.b.Sweep(context.Background(), neverGraceful(t)); err != nil {
		t.Fatal(err)
	}
	assertGone(t, tmp)
}

func TestSweepLeavesLiveInstances(t *testing.T) {
	h := newVMHarness(t)
	id := h.createStart(t, testSpec("ctr_a"))
	if err := h.b.Sweep(context.Background(), neverGraceful(t)); err != nil {
		t.Fatal(err)
	}
	if !exists(runDir(h.dir, id)) {
		t.Fatal("Sweep removed a live instance's run dir")
	}
	if info, err := h.b.Inspect(context.Background(), id); err != nil || !info.Running {
		t.Fatalf("Inspect = %+v, %v", info, err)
	}
}

func TestSweepRemovesUnreadableState(t *testing.T) {
	h := newVMHarness(t)
	rd := runDir(h.dir, "vm-00000000000000ff")
	if err := os.MkdirAll(rd, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(rd, stateFile), []byte("{"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := h.b.Sweep(context.Background(), neverGraceful(t)); err != nil {
		t.Fatal(err)
	}
	assertGone(t, rd)
}
