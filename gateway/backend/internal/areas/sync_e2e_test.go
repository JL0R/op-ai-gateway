// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

//go:build e2e_area

package areas

import (
	"bufio"
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"
)

// The sync contract test runs the gateway's area client, the ServerAgent's
// sync engine (a second process: internal/areasync/areasynctest, driving one
// working copy) and the storage listener (internal/areastore/areastoretest)
// against each other. A failure here is a mismatch between the gateway's and
// the agent's view of the same area: names, versions, conflicts, fencing.

// syncBound is how long a change may take to cross from one side to the other
// in live mode; polled every syncPoll, never slept.
const (
	syncBound = 2 * time.Second
	syncPoll  = 20 * time.Millisecond
)

func skipUnlessUnix(t *testing.T) {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("the sync processes are signalled and read POSIX paths")
	}
	if testing.Short() {
		t.Skip("builds and runs the ServerAgent test binaries")
	}
}

func buildSyncBinary(t *testing.T) string {
	t.Helper()
	bin := filepath.Join(t.TempDir(), "areasynctest")
	out, err := exec.Command("go", "build", "-C", filepath.Join(repoRoot(t), "server-agent"),
		"-o", bin, "./internal/areasync/areasynctest").CombinedOutput()
	if err != nil {
		t.Fatalf("building the sync binary: %v\n%s", err, out)
	}
	return bin
}

// syncStderr is a stderr sink read while the process still writes to it.
type syncStderr struct {
	mu sync.Mutex
	b  strings.Builder
}

func (l *syncStderr) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.Write(p)
}

func (l *syncStderr) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.String()
}

// syncProc is one running areasynctest process and the lines it printed.
type syncProc struct {
	cmd   *exec.Cmd
	dir   string
	lines chan string
	done  chan struct{}
	err   *syncStderr
}

// startSync starts the binary on dir against srv and returns it once it has
// printed its ready line (a -once run is waited for instead). extra flags
// follow the standard ones.
func startSync(t *testing.T, bin, dir string, srv *storeServer, extra ...string) *syncProc {
	t.Helper()
	args := []string{
		"-dir", dir, "-area", contractAreaID, "-target", "http://" + srv.addr,
		"-secret", contractRW, "-dek", hex.EncodeToString(srv.dek),
	}
	return startSyncArgs(t, bin, dir, append(args, extra...))
}

func startSyncArgs(t *testing.T, bin, dir string, args []string) *syncProc {
	t.Helper()
	// Live mode has no change watcher outside Linux (areasync/watch_other.go):
	// there the binary stands in for it.
	if runtime.GOOS != "linux" {
		t.Log("no change watcher on " + runtime.GOOS + ": local edits are pushed by -push-poll, not by the engine's watcher")
		args = append(args, "-push-poll", "100ms")
	}
	cmd := exec.Command(bin, args...)
	p := &syncProc{cmd: cmd, dir: dir, lines: make(chan string, 64), done: make(chan struct{}), err: &syncStderr{}}
	cmd.Stderr = p.err
	out, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	go func() {
		sc := bufio.NewScanner(out)
		for sc.Scan() {
			p.lines <- sc.Text()
		}
		_ = cmd.Wait()
		close(p.lines)
		close(p.done)
	}()
	t.Cleanup(func() {
		_ = cmd.Process.Kill()
		<-p.done
	})
	return p
}

// line waits for the next stdout line starting with prefix.
func (p *syncProc) line(t *testing.T, prefix string) string {
	t.Helper()
	timeout := time.After(30 * time.Second)
	for {
		select {
		case l, ok := <-p.lines:
			if !ok {
				t.Fatalf("the sync process ended before %q: %s", prefix, p.err.String())
			}
			if strings.HasPrefix(l, prefix) {
				return l
			}
		case <-timeout:
			t.Fatalf("no %q line from the sync process: %s", prefix, p.err.String())
		}
	}
}

// field returns the value of key in a "word key=value ..." line; quoted
// values are returned unquoted.
func field(t *testing.T, line, key string) string {
	t.Helper()
	m := regexp.MustCompile(`\b` + key + `=("(?:[^"\\]|\\.)*"|\S*)`).FindStringSubmatch(line)
	if m == nil {
		t.Fatalf("no %s in %q", key, line)
	}
	if v, err := strconv.Unquote(m[1]); err == nil {
		return v
	}
	return m[1]
}

func (p *syncProc) work(rel string) string { return filepath.Join(p.dir, "work", rel) }

func (p *syncProc) readyEpoch(t *testing.T) uint64 {
	t.Helper()
	n, err := strconv.ParseUint(field(t, p.line(t, "ready"), "epoch"), 10, 64)
	if err != nil {
		t.Fatal(err)
	}
	return n
}

// until polls ok every syncPoll for d.
func until(t *testing.T, what string, d time.Duration, ok func() bool) time.Duration {
	t.Helper()
	start := time.Now()
	for !ok() {
		if time.Since(start) > d {
			t.Fatalf("%s did not happen within %v", what, d)
		}
		time.Sleep(syncPoll)
	}
	return time.Since(start)
}

// A gateway write reaches the agent's working copy, and a local edit reaches
// the gateway's view, each within the live bound.
func TestE2ELiveSyncBothWays(t *testing.T) {
	skipUnlessUnix(t)
	bin, sbin := buildStoreServer(t), buildSyncBinary(t)
	ctx := context.Background()
	srv := newContractServer(t, bin)
	gw := srv.client(t, contractRW)
	putFile(t, gw, "/seed.txt", []byte("seeded before the copy opened"), "", "gateway")

	p := startSync(t, sbin, t.TempDir(), srv, "-mode", "live")
	p.line(t, "ready")
	// The initial pull materialized what the area held.
	if got, err := os.ReadFile(p.work("seed.txt")); err != nil || string(got) != "seeded before the copy opened" {
		t.Fatalf("seed.txt in the working copy: %q, %v", got, err)
	}

	putFile(t, gw, "/docs/from-gateway.txt", []byte("hello agent"), "", "gateway")
	took := until(t, "the gateway write in the working copy", syncBound, func() bool {
		got, err := os.ReadFile(p.work("docs/from-gateway.txt"))
		return err == nil && string(got) == "hello agent"
	})
	t.Logf("gateway write reached the working copy in %v", took)

	if err := os.MkdirAll(p.work("out"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p.work("out/from-agent.txt"), []byte("hello gateway"), 0o644); err != nil {
		t.Fatal(err)
	}
	took = until(t, "the agent edit in Stat", syncBound, func() bool {
		n, err := gw.Stat(ctx, contractAreaID, "/out/from-agent.txt")
		return err == nil && n.Size == int64(len("hello gateway"))
	})
	t.Logf("agent edit reached Stat in %v", took)
	if got := readFileC(t, gw, "/out/from-agent.txt"); string(got) != "hello gateway" {
		t.Fatalf("the gateway reads %q", got)
	}

	// An agent edit of a file the gateway wrote is a new version of it.
	if err := os.WriteFile(p.work("docs/from-gateway.txt"), []byte("agent rewrote this"), 0o644); err != nil {
		t.Fatal(err)
	}
	until(t, "the agent rewrite in the gateway's read", syncBound, func() bool {
		rc, _, err := gw.Open(ctx, contractAreaID, "/docs/from-gateway.txt")
		if err != nil {
			return false
		}
		defer rc.Close()
		b := make([]byte, 64)
		n, _ := rc.Read(b)
		return string(b[:n]) == "agent rewrote this"
	})
}

var agentConflictName = regexp.MustCompile(`^/doc \(conflict agent e2etest \d{4}-\d{2}-\d{2} \d{6} UTC\)\.txt$`)

// Both sides change the same file from the same base: the gateway's write
// holds the name, the agent's becomes exactly one conflict copy, and both
// contents exist on both sides.
func TestE2EConflictCopyAcrossProcesses(t *testing.T) {
	skipUnlessUnix(t)
	bin, sbin := buildStoreServer(t), buildSyncBinary(t)
	ctx := context.Background()
	srv := newContractServer(t, bin)
	gw := srv.client(t, contractRW)
	putFile(t, gw, "/doc.txt", []byte("base"), "", "gateway")
	base, err := gw.Stat(ctx, contractAreaID, "/doc.txt")
	if err != nil {
		t.Fatal(err)
	}

	// start_end pulls once and pushes when the process is told to stop, so
	// the two edits are made in a known order from the same base. Whether the
	// conflict is settled by Run's start_end pull or by the Close push is
	// not fixed (the signal races Run's first pull); both settle it the same
	// way, which is what the assertions below pin.
	p := startSync(t, sbin, t.TempDir(), srv, "-mode", "start_end")
	p.line(t, "ready")
	if got, err := os.ReadFile(p.work("doc.txt")); err != nil || string(got) != "base" {
		t.Fatalf("doc.txt after the pull: %q, %v", got, err)
	}
	if err := os.WriteFile(p.work("doc.txt"), []byte("the agent's edit"), 0o644); err != nil {
		t.Fatal(err)
	}
	putFile(t, gw, "/doc.txt", []byte("the gateway's edit"), base.VersionID, "gateway")

	if err := p.cmd.Process.Signal(syscall.SIGTERM); err != nil {
		t.Fatal(err)
	}
	closed := p.line(t, "closed")
	if field(t, closed, "conflicts") != "1" || field(t, closed, "err") != "" {
		t.Fatalf("the agent's close: %s", closed)
	}

	fresh := srv.client(t, contractRW)
	var copies []string
	for _, path := range listPathsC(t, fresh, "/") {
		if path != "/doc.txt" {
			copies = append(copies, path)
		}
	}
	if len(copies) != 1 || !agentConflictName.MatchString(copies[0]) {
		t.Fatalf("the area holds %v, want doc.txt and exactly one agent conflict copy", copies)
	}
	if got := readFileC(t, fresh, "/doc.txt"); string(got) != "the gateway's edit" {
		t.Fatalf("doc.txt holds %q", got)
	}
	if got := readFileC(t, fresh, copies[0]); string(got) != "the agent's edit" {
		t.Fatalf("the conflict copy holds %q", got)
	}
	// The working copy agrees: the winner under the name, the loser beside it.
	if got, err := os.ReadFile(p.work("doc.txt")); err != nil || string(got) != "the gateway's edit" {
		t.Fatalf("local doc.txt: %q, %v", got, err)
	}
	if got, err := os.ReadFile(p.work(strings.TrimPrefix(copies[0], "/"))); err != nil || string(got) != "the agent's edit" {
		t.Fatalf("local conflict copy: %q, %v", got, err)
	}
}

// The engine holds an exclusive area's lease and appends under its epoch; the
// process is killed, the gateway breaks the lease, and a restarted process
// that still appends under the old epoch is refused by the storage listener
// without changing the area.
func TestE2EFencedAfterBreak(t *testing.T) {
	skipUnlessUnix(t)
	bin, sbin := buildStoreServer(t), buildSyncBinary(t)
	ctx := context.Background()
	srv := newContractServer(t, bin, "-exclusive")
	reader := srv.client(t, contractRW)
	gateway := srv.systemClient(t, contractAdmin)
	dir := t.TempDir()

	a := startSync(t, sbin, dir, srv, "-mode", "live", "-lease-holder", "srv_e2e/ctr_e2e")
	epoch := a.readyEpoch(t)
	if epoch == 0 {
		t.Fatal("the engine reported no lease epoch")
	}
	if l, err := gateway.LeaseOf(ctx, contractAreaID); err != nil || l.Epoch != epoch || l.Holder != "srv_e2e/ctr_e2e" {
		t.Fatalf("lease %+v %v, want the engine's at epoch %d", l, err, epoch)
	}
	// The engine's appends carry its epoch: the listener accepts them.
	if err := os.WriteFile(a.work("held.txt"), []byte("written under the lease"), 0o644); err != nil {
		t.Fatal(err)
	}
	until(t, "the fenced-in append in Stat", syncBound, func() bool {
		_, err := reader.Stat(ctx, contractAreaID, "/held.txt")
		return err == nil
	})

	// The process dies without releasing; the gateway breaks the lease.
	if err := a.cmd.Process.Kill(); err != nil {
		t.Fatal(err)
	}
	<-a.done
	broken, err := gateway.BreakLease(ctx, contractAreaID)
	if err != nil || broken <= epoch {
		t.Fatalf("break = %d, %v; want an epoch above %d", broken, err, epoch)
	}

	// A restarted engine that still holds the old epoch: its append is fenced.
	if err := os.WriteFile(a.work("stale.txt"), []byte("written after the break"), 0o644); err != nil {
		t.Fatal(err)
	}
	b := startSync(t, sbin, dir, srv, "-stale-epoch", strconv.FormatUint(epoch, 10), "-once")
	res := b.line(t, "pushed")
	if field(t, res, "fenced") != "true" || field(t, res, "n") != "0" {
		t.Fatalf("the stale append was not fenced: %s", res)
	}
	<-b.done

	fresh := srv.client(t, contractRW)
	if _, err := fresh.Stat(ctx, contractAreaID, "/stale.txt"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("the fenced file is in the area: %v", err)
	}
	if paths := listPathsC(t, fresh, "/"); fmt.Sprint(paths) != "[/held.txt]" {
		t.Fatalf("the area holds %v, want only held.txt", paths)
	}
	if got := readFileC(t, fresh, "/held.txt"); string(got) != "written under the lease" {
		t.Fatalf("held.txt holds %q", got)
	}
	if l, err := gateway.LeaseOf(ctx, contractAreaID); err != nil || l.Epoch != broken || l.Holder != "" {
		t.Fatalf("lease after the fenced append: %+v %v, want the broken epoch %d with no holder", l, err, broken)
	}
}

// A volume's copy (-keep-modes) materializes the modes the gateway wrote,
// pushes a chmod the gateway then reads, and an admin restore of the older
// mode reaches a fresh copy: both sides read and write the same fields.
func TestE2EVolumeModesCrossBothWays(t *testing.T) {
	skipUnlessUnix(t)
	bin, sbin := buildStoreServer(t), buildSyncBinary(t)
	ctx := context.Background()
	srv := newContractServer(t, bin)
	gw := srv.client(t, contractRW)
	if _, err := gw.mkdir(ctx, contractAreaID, "/pg", "gateway", Node{Mode: modePtr(0o700)}); err != nil {
		t.Fatal(err)
	}
	if _, err := gw.Write(ctx, contractAreaID, "/pg/key", strings.NewReader("secret"), WriteOptions{Mode: modePtr(0o600), Writer: "gateway"}); err != nil {
		t.Fatal(err)
	}
	before, err := gw.Stat(ctx, contractAreaID, "/pg/key")
	if err != nil {
		t.Fatal(err)
	}
	vs, err := gw.Versions(ctx, contractAreaID, "/pg/key")
	if err != nil || len(vs) == 0 {
		t.Fatalf("versions %+v, %v", vs, err)
	}
	seq := vs[0].Seq

	modeAt := func(p *syncProc, rel string) os.FileMode {
		t.Helper()
		fi, err := os.Lstat(p.work(rel))
		if err != nil {
			t.Fatal(err)
		}
		return fi.Mode().Perm()
	}
	p := startSync(t, sbin, t.TempDir(), srv, "-mode", "start_end", "-keep-modes")
	p.line(t, "ready")
	if modeAt(p, "pg") != 0o700 || modeAt(p, "pg/key") != 0o600 {
		t.Fatalf("materialized %v and %v, want 0700 and 0600", modeAt(p, "pg"), modeAt(p, "pg/key"))
	}
	if err := os.Chmod(p.work("pg/key"), 0o640); err != nil {
		t.Fatal(err)
	}
	if err := p.cmd.Process.Signal(syscall.SIGTERM); err != nil {
		t.Fatal(err)
	}
	if closed := p.line(t, "closed"); field(t, closed, "err") != "" {
		t.Fatalf("the agent's close: %s", closed)
	}
	fresh := srv.client(t, contractRW)
	n, err := fresh.Stat(ctx, contractAreaID, "/pg/key")
	if err != nil || !modeIs(n.Mode, 0o640) || n.VersionID == before.VersionID {
		t.Fatalf("the agent's chmod reads as %+v, %v", n, err)
	}

	if _, err := fresh.RestoreAt(ctx, contractAreaID, seq, "/pg/key", "", "restore"); err != nil {
		t.Fatalf("RestoreAt: %v", err)
	}
	q := startSync(t, sbin, t.TempDir(), srv, "-mode", "start_end", "-keep-modes")
	q.line(t, "ready")
	if modeAt(q, "pg/key") != 0o600 {
		t.Fatalf("the restored mode materialized as %v, want 0600", modeAt(q, "pg/key"))
	}
}
