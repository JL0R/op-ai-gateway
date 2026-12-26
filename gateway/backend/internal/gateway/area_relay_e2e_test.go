// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

//go:build e2e_area

package gateway

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"op-ai-gateway/internal/areacrypt"
	"op-ai-gateway/internal/areas"
	"op-ai-gateway/internal/portal"
	"op-ai-gateway/internal/store"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"
)

// The relay contract test puts an agent's sync engine (a real process,
// server-agent/internal/areasync/areasynctest) behind the gateway's real area
// relay handler, in front of the real storage listener
// (internal/areastore/areastoretest). It pins the URL shape the agent's
// relay target produces against handleAreaRelay, which no unit test of either
// side covers. The gateway's own client writes to the listener directly, the
// way the production gateway does.

const (
	relayE2EArea    = "far_0123456789abcdef0123456789abcdef"
	relayE2EAdmin   = "admin-secret-for-the-relay-test"
	relayE2EAgent   = "agent-session-secret-for-the-relay-test"
	relayE2EPrinc   = portal.AreaPrincipalAgentSessionPrefix + "ses_e2e"
	relayE2EBound   = 2 * time.Second
	relayE2EPollGap = 20 * time.Millisecond
)

// relayE2EPortal answers the relay's authorization from file_area_secrets
// rows. The secret decision is the production code itself
// (portal.MatchAreaRelaySecret, which Service.AreaRelayTarget calls too); only
// the routing tail (area lookup, soft-delete refusal, storage-server
// resolution) is replaced by a fixed listener, because portal.Service needs
// storage-server routing this test does not have.
type relayE2EPortal struct {
	portal.API
	rows    *store.MemoryFileAreaStore
	baseURL string
}

func (p *relayE2EPortal) AreaRelayTarget(ctx context.Context, areaID, bearer string) (portal.StorageListenerTarget, error) {
	secrets, err := p.rows.FileAreaSecrets(ctx, areaID)
	if err != nil {
		return portal.StorageListenerTarget{}, err
	}
	if !portal.MatchAreaRelaySecret(secrets, bearer) {
		return portal.StorageListenerTarget{}, portal.ErrAreaRelayUnauthorized
	}
	return portal.StorageListenerTarget{BaseURL: p.baseURL}, nil
}

func relayE2ERoot(t *testing.T) string {
	t.Helper()
	_, file, _, ok := runtime.Caller(0)
	if !ok {
		t.Fatal("cannot locate the test file")
	}
	for dir := filepath.Dir(file); ; dir = filepath.Dir(dir) {
		if _, err := os.Stat(filepath.Join(dir, "server-agent", "go.mod")); err == nil {
			return dir
		}
		if dir == filepath.Dir(dir) {
			t.Fatal("server-agent/go.mod not found above " + file)
		}
	}
}

func relayE2EBuild(t *testing.T, pkg string) string {
	t.Helper()
	bin := filepath.Join(t.TempDir(), filepath.Base(pkg))
	out, err := exec.Command("go", "build", "-C", filepath.Join(relayE2ERoot(t), "server-agent"), "-o", bin, pkg).CombinedOutput()
	if err != nil {
		t.Fatalf("building %s: %v\n%s", pkg, err, out)
	}
	return bin
}

// relayE2EStderr is a stderr sink read while the process still writes to it.
type relayE2EStderr struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (l *relayE2EStderr) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.Write(p)
}

func (l *relayE2EStderr) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.String()
}

// relayE2EProc is a started binary and the stdout lines it printed.
type relayE2EProc struct {
	cmd   *exec.Cmd
	lines chan string
	done  chan struct{}
	err   *relayE2EStderr
}

func relayE2EStart(t *testing.T, bin string, args ...string) *relayE2EProc {
	t.Helper()
	p := &relayE2EProc{lines: make(chan string, 64), done: make(chan struct{}), err: &relayE2EStderr{}}
	p.cmd = exec.Command(bin, args...)
	p.cmd.Stderr = p.err
	out, err := p.cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := p.cmd.Start(); err != nil {
		t.Fatal(err)
	}
	go func() {
		sc := bufio.NewScanner(out)
		for sc.Scan() {
			p.lines <- sc.Text()
		}
		_ = p.cmd.Wait()
		close(p.lines)
		close(p.done)
	}()
	t.Cleanup(func() { _ = p.cmd.Process.Kill(); <-p.done })
	return p
}

func (p *relayE2EProc) waitLine(t *testing.T, prefix string) {
	t.Helper()
	timeout := time.After(30 * time.Second)
	for {
		select {
		case l, ok := <-p.lines:
			if !ok {
				t.Fatalf("the process ended before %q: %s", prefix, p.err.String())
			}
			if strings.HasPrefix(l, prefix) {
				return
			}
		case <-timeout:
			t.Fatalf("no %q line: %s", prefix, p.err.String())
		}
	}
}

func relayE2EUntil(t *testing.T, what string, ok func() bool) {
	t.Helper()
	start := time.Now()
	for !ok() {
		if time.Since(start) > relayE2EBound {
			t.Fatalf("%s did not happen within %v", what, relayE2EBound)
		}
		time.Sleep(relayE2EPollGap)
	}
}

func TestE2ELiveSyncThroughTheRelay(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the sync process reads POSIX paths")
	}
	if testing.Short() {
		t.Skip("builds and runs the ServerAgent test binaries")
	}
	storeBin := relayE2EBuild(t, "./internal/areastore/areastoretest")
	syncBin := relayE2EBuild(t, "./internal/areasync/areasynctest")
	ctx := context.Background()

	dek, err := areacrypt.NewDEK()
	if err != nil {
		t.Fatal(err)
	}
	keys, err := areacrypt.Derive(relayE2EArea, dek)
	if err != nil {
		t.Fatal(err)
	}
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := l.Addr().String()
	_ = l.Close()
	srv := relayE2EStart(t, storeBin, "-addr", addr, "-dir", t.TempDir(), "-area", relayE2EArea,
		"-admin-key", relayE2EAdmin, "-rw-key", relayE2EAgent, "-heartbeat", "300ms")
	srv.waitLine(t, "listening on")

	// The relay: the real handler on the agent route, authorizing from a
	// file_area_secrets row of an agent-session principal.
	rows := store.NewMemoryFileAreaStore()
	secretRow := func(principal, secret string) store.FileAreaSecret {
		sum := sha256.Sum256([]byte(secret))
		return store.FileAreaSecret{AreaID: relayE2EArea, Principal: principal, Access: "rw", SecretSHA256: hex.EncodeToString(sum[:])}
	}
	// The area is created with the gateway's own secret (as in production);
	// the agent session's grant is a second row.
	err = rows.CreateFileArea(ctx, store.FileArea{ID: relayE2EArea, OwnerKind: "user", OwnerID: "usr_e2e", Scope: "all"},
		secretRow("gateway", relayE2EAdmin))
	if err != nil {
		t.Fatal(err)
	}
	if err := rows.PutFileAreaSecret(ctx, secretRow(relayE2EPrinc, relayE2EAgent)); err != nil {
		t.Fatal(err)
	}
	s := &Server{Portal: &relayE2EPortal{rows: rows, baseURL: "http://" + addr}}
	s.storageListener = newStorageListenerClient(func(context.Context) (string, error) { return "", nil })
	mux := http.NewServeMux()
	mux.HandleFunc(areaRelayRoot, s.handleAreaRelay)
	gwSrv := httptest.NewServer(mux)
	t.Cleanup(gwSrv.Close)

	// The gateway's own client of the area, straight to the listener.
	gw := areas.New(areas.Options{
		Resolve: func(context.Context, string) (areas.Access, error) {
			return areas.Access{
				AreaID: relayE2EArea, Keys: keys, Writable: true,
				Target: areas.Target{BaseURL: "http://" + addr, ServerName: "storage", Secret: relayE2EAdmin},
			}, nil
		},
		HTTP: func(areas.Target) *http.Client { return &http.Client{} },
	})
	t.Cleanup(gw.Close)

	relayRoot := gwSrv.URL + portal.AgentAreaRelayPath
	syncArgs := func(dir string, extra ...string) []string {
		args := []string{
			"-dir", dir, "-area", relayE2EArea, "-target", relayRoot, "-relay",
			"-secret", relayE2EAgent, "-dek", hex.EncodeToString(dek),
		}
		if runtime.GOOS != "linux" {
			// No change watcher outside Linux (areasync/watch_other.go): the
			// binary stands in for it.
			t.Log("no change watcher on " + runtime.GOOS + ": local edits are pushed by -push-poll, not by the engine's watcher")
			args = append(args, "-push-poll", "100ms")
		}
		return append(args, extra...)
	}
	dir := t.TempDir()
	work := func(rel string) string { return filepath.Join(dir, "work", rel) }

	put := func(path, body string) {
		t.Helper()
		if _, err := gw.Write(ctx, relayE2EArea, path, strings.NewReader(body), areas.WriteOptions{BaseVersion: "*", Writer: "gateway"}); err != nil {
			t.Fatalf("gateway write %s: %v", path, err)
		}
	}
	put("/seed.txt", "seeded")
	agent := relayE2EStart(t, syncBin, syncArgs(dir, "-mode", "live")...)
	agent.waitLine(t, "ready")
	if got, err := os.ReadFile(work("seed.txt")); err != nil || string(got) != "seeded" {
		t.Fatalf("seed.txt pulled through the relay: %q, %v", got, err)
	}

	// Gateway write -> working copy, through the relay's journal stream.
	put("/via-relay/from-gateway.txt", "hello agent")
	relayE2EUntil(t, "the gateway write in the working copy", func() bool {
		got, err := os.ReadFile(work("via-relay/from-gateway.txt"))
		return err == nil && string(got) == "hello agent"
	})
	// Local edit -> the gateway's Stat, through the relay's chunk and journal appends.
	if err := os.WriteFile(work("from-agent.txt"), []byte("hello gateway"), 0o644); err != nil {
		t.Fatal(err)
	}
	relayE2EUntil(t, "the agent edit in Stat", func() bool {
		n, err := gw.Stat(ctx, relayE2EArea, "/from-agent.txt")
		return err == nil && n.Size == int64(len("hello gateway"))
	})
	rc, _, err := gw.Open(ctx, relayE2EArea, "/from-agent.txt")
	if err != nil {
		t.Fatal(err)
	}
	if b, _ := io.ReadAll(rc); string(b) != "hello gateway" {
		t.Fatalf("the gateway reads %q", b)
	}
	_ = rc.Close()

	// Revocation is per request: the relay reads the grants on every call, so
	// the next request is refused; a journal stream already open is not cut.
	// A revoked grant stops the relay within one request: the next call with
	// the agent's bearer is refused as the storage listener would, while the
	// listener itself still accepts the key.
	probe := func(bearer string) int {
		req, _ := http.NewRequest(http.MethodGet, relayRoot+"/"+relayE2EArea+"/journal?from=1", nil)
		req.Header.Set("Authorization", "Bearer "+bearer)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		_, _ = io.Copy(io.Discard, resp.Body)
		return resp.StatusCode
	}
	if code := probe(relayE2EAgent); code != http.StatusOK {
		t.Fatalf("relayed journal read before the revocation: %d", code)
	}
	// The gateway's own secret is a valid key of the listener but not an
	// agent principal's: the relay refuses it (the principal-kind filter).
	if code := probe(relayE2EAdmin); code != http.StatusUnauthorized {
		t.Fatalf("the gateway's own secret on the relay: %d, want 401", code)
	}
	if _, err := rows.DeleteFileAreaSecretsByPrincipal(ctx, relayE2EPrinc); err != nil {
		t.Fatal(err)
	}
	if code := probe(relayE2EAgent); code != http.StatusUnauthorized {
		t.Fatalf("relayed journal read after the revocation: %d, want 401", code)
	}
	// A working copy that opens now cannot reach the area through the relay.
	late := relayE2EStart(t, syncBin, syncArgs(t.TempDir(), "-mode", "start_end")...)
	select {
	case <-late.done:
	case <-time.After(30 * time.Second):
		t.Fatal("a copy with a revoked grant kept running")
	}
	if late.cmd.ProcessState.ExitCode() == 0 || !strings.Contains(late.err.String(), "pull") {
		t.Fatalf("a copy with a revoked grant: exit %d, stderr %q", late.cmd.ProcessState.ExitCode(), late.err.String())
	}
}
