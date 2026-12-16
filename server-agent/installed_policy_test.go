// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"op-ai-server-agent/internal/config"
	"op-ai-server-agent/internal/install"
	runtimectl "op-ai-server-agent/internal/runtime"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
)

// These tests join the runtime's LocalPolicy to a real install ledger through
// main's own wiring (installedBinaryVerifier). They live in package main
// because runtime does not import install.

const installedRefusal = "runtime: installed binary failed verification (runtime_allow_installed_binaries): "

type installedEnv struct {
	root, bins string
	pkg        string // the installed package directory
	exe, lib   string // its binary and the shared library beside it
	ledger     *install.Ledger
}

func shaOf(b []byte) string {
	s := sha256.Sum256(b)
	return hex.EncodeToString(s[:])
}

// newInstalledEnv installs one binary package (llama-server.exe and
// libggml.so beside it) below a fresh install binaries dir and records it in
// a fresh ledger.
func newInstalledEnv(t *testing.T) installedEnv {
	t.Helper()
	root := t.TempDir()
	e := installedEnv{root: root, bins: filepath.Join(root, "bins")}
	e.pkg = filepath.Join(e.bins, "llama", "b1")
	e.exe, e.lib = filepath.Join(e.pkg, "llama-server.exe"), filepath.Join(e.pkg, "libggml.so")
	if err := os.MkdirAll(e.pkg, 0o755); err != nil {
		t.Fatal(err)
	}
	exe, lib := []byte("llama-server-bytes"), []byte("libggml-bytes")
	if err := os.WriteFile(e.exe, exe, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(e.lib, lib, 0o644); err != nil {
		t.Fatal(err)
	}
	e.ledger = install.OpenLedger(filepath.Join(root, "state", "ledger.json"), install.LedgerDirs{Binaries: e.bins}, t.Logf)
	err := e.ledger.Add(install.Record{
		JobID: "job-1", PackageID: "pkg-1", Kind: "binary", Category: "llama", Name: "llama", Version: "b1",
		Digest: "d", Path: e.pkg, InstalledAt: time.Now(),
		Files: []install.RecordFile{
			{RelPath: "llama-server.exe", Size: int64(len(exe)), SHA256: shaOf(exe), Executable: true},
			{RelPath: "libggml.so", Size: int64(len(lib)), SHA256: shaOf(lib)},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	return e
}

// policy builds the local policy the way main does, for the given opt-in.
func (e installedEnv) policy(optIn bool) runtimectl.LocalPolicy {
	cfg := config.Config{RuntimeAllowInstalledBinaries: optIn, InstallBinariesDir: e.bins}
	return runtimectl.LocalPolicy{InstalledBinaries: installedBinaryVerifier(cfg, e.ledger)}
}

// replaceFile swaps path for a NEW file holding data (unlink first, so the
// recorded inode is never written through).
func replaceFile(t *testing.T, path string, data []byte) {
	t.Helper()
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, data, 0o644); err != nil {
		t.Fatal(err)
	}
}

// permitAsManager is Permit as the runtime manager drives it: Permit makes
// only the ledger's entry-point check, and a cold answer is followed by the
// off-loop check and a second Permit (permitAfterWindow).
func permitAsManager(p runtimectl.LocalPolicy, spec runtimectl.Spec) error {
	err := p.Permit(spec)
	if !errors.Is(err, runtimectl.ErrVerificationCold) {
		return err
	}
	return permitAfterWindow(p, spec)
}

// permitAfterWindow is the start once the last result has aged past the
// runtime's freshness window (or the first one after a ledger change dropped
// it): the off-loop check runs first, its failure is the refusal, and only
// then does Permit decide.
func permitAfterWindow(p runtimectl.LocalPolicy, spec runtimectl.Spec) error {
	v := p.InstalledBinaries
	inst, verr := v.CheckInstalledBinaryWarm(spec.Binary)
	if inst && errors.Is(verr, install.ErrVerificationCold) {
		inst, verr = v.VerifyInstalledBinary(spec.Binary)
	}
	if inst && verr != nil {
		return runtimectl.InstalledVerifyRefusal(verr)
	}
	return p.Permit(spec)
}

// mustRefuseInstalled asserts the verification refusal for class and that it
// names no path.
func mustRefuseInstalled(t *testing.T, e installedEnv, err error, class string) {
	t.Helper()
	if err == nil || err.Error() != installedRefusal+class {
		t.Fatalf("got %v, want %q", err, installedRefusal+class)
	}
	for _, p := range []string{e.root, e.bins, e.pkg, e.exe, e.lib, filepath.Base(e.exe), filepath.Base(e.lib)} {
		if strings.Contains(err.Error(), p) {
			t.Fatalf("refusal names a path (%s): %v", p, err)
		}
	}
}

func TestPermitInstalledBinaryWithEmptyAllowlist(t *testing.T) {
	e := newInstalledEnv(t)
	p := e.policy(true)
	if p.InstalledBinaries == nil {
		t.Fatal("opt-in on with an install binaries dir and a ledger: no verifier wired")
	}
	// The first start has no result: Permit checks only the entry point and
	// asks for the off-loop check, after which it permits on the result.
	if err := p.Permit(runtimectl.Spec{Binary: e.exe}); !errors.Is(err, runtimectl.ErrVerificationCold) {
		t.Fatalf("cold cache: Permit = %v, want ErrVerificationCold", err)
	}
	if err := permitAsManager(p, runtimectl.Spec{Binary: e.exe}); err != nil {
		t.Fatalf("verified installed binary, empty allowlist: %v", err)
	}
	if err := p.Permit(runtimectl.Spec{Binary: e.exe}); err != nil {
		t.Fatalf("fresh result: %v", err)
	}
}

// TestPermitIgnoresLedgerWhenOptInOff pins ADR-024's default: with the opt-in
// off an installed binary with a perfect ledger entry is refused exactly as
// before the opt-in existed, and an empty allowlist still refuses everything
// with today's message, byte for byte.
func TestPermitIgnoresLedgerWhenOptInOff(t *testing.T) {
	e := newInstalledEnv(t)
	if inst, err := e.ledger.VerifyInstalledBinary(e.exe); !inst || err != nil {
		t.Fatalf("test setup: the package does not verify: %v %v", inst, err)
	}
	p := e.policy(false)
	if p.InstalledBinaries != nil {
		t.Fatalf("opt-in off: verifier wired (%T)", p.InstalledBinaries)
	}
	want := fmt.Sprintf("runtime: binary allowlist is empty, refusing to start %q (configure the agent's runtime_allowed_binaries / OP_AGENT_RUNTIME_ALLOWED_BINARIES)", e.exe)
	if err := p.Permit(runtimectl.Spec{Binary: e.exe}); err == nil || err.Error() != want {
		t.Fatalf("empty allowlist, opt-in off: got %v, want %q", err, want)
	}
	// Identical to a policy built without the field at all, also with an
	// allowlist that names something else.
	other := filepath.Join(e.root, "other-server.exe")
	for _, allow := range [][]string{nil, {other}} {
		p.AllowedBinaries = allow
		got, base := p.Permit(runtimectl.Spec{Binary: e.exe}), (runtimectl.LocalPolicy{AllowedBinaries: allow}).Permit(runtimectl.Spec{Binary: e.exe})
		if got == nil || base == nil || got.Error() != base.Error() {
			t.Fatalf("allowlist %v: got %v, want %v", allow, got, base)
		}
	}
	// The other two conditions of main's wiring: no binaries dir, no ledger.
	if v := installedBinaryVerifier(config.Config{RuntimeAllowInstalledBinaries: true}, e.ledger); v != nil {
		t.Fatalf("opt-in on without install_binaries_dir: verifier wired (%T)", v)
	}
	if v := installedBinaryVerifier(config.Config{RuntimeAllowInstalledBinaries: true, InstallBinariesDir: e.bins}, nil); v != nil {
		t.Fatalf("opt-in on without a ledger: a typed-nil verifier (%T)", v)
	}
}

// TestPermitRefusesInstalledPackageWithSwappedLibrary pins review focus 1: a
// library beside an untouched installed binary that is swapped, removed or
// joined by a planted one refuses the next start, naming the setting and the
// failure class, never a path.
func TestPermitRefusesInstalledPackageWithSwappedLibrary(t *testing.T) {
	t.Run("swapped", func(t *testing.T) {
		e := newInstalledEnv(t)
		p := e.policy(true)
		if err := permitAsManager(p, runtimectl.Spec{Binary: e.exe}); err != nil { // warms the cache
			t.Fatal(err)
		}
		replaceFile(t, e.lib, []byte("libggml-EVIL!")) // same size as the original
		// Inside the freshness window the loop checks the entry point only
		// (spec 5.5): the swap is the next off-loop check's to catch.
		if err := p.Permit(runtimectl.Spec{Binary: e.exe}); err != nil {
			t.Fatalf("swapped library inside the window: Permit = %v, want nil (entry point unchanged)", err)
		}
		mustRefuseInstalled(t, e, permitAfterWindow(p, runtimectl.Spec{Binary: e.exe}), "file changed")
		// The failed check dropped the result: the next start checks again.
		if err := p.Permit(runtimectl.Spec{Binary: e.exe}); !errors.Is(err, runtimectl.ErrVerificationCold) {
			t.Fatalf("after the failed check: Permit = %v, want ErrVerificationCold", err)
		}
	})
	t.Run("missing", func(t *testing.T) {
		e := newInstalledEnv(t)
		if err := os.Remove(e.lib); err != nil {
			t.Fatal(err)
		}
		mustRefuseInstalled(t, e, permitAsManager(e.policy(true), runtimectl.Spec{Binary: e.exe}), "file missing")
	})
	t.Run("planted", func(t *testing.T) {
		e := newInstalledEnv(t)
		if err := os.WriteFile(filepath.Join(e.pkg, "libggml-cuda.so"), []byte("planted"), 0o644); err != nil {
			t.Fatal(err)
		}
		mustRefuseInstalled(t, e, permitAsManager(e.policy(true), runtimectl.Spec{Binary: e.exe}), "unexpected file")
	})
}

// TestPermitNonLedgerBinaryUnderInstallDirRefused pins review focus 3: lying
// under the install dir permits nothing; only a ledger entry does.
func TestPermitNonLedgerBinaryUnderInstallDirRefused(t *testing.T) {
	e := newInstalledEnv(t)
	p := e.policy(true)
	data, err := os.ReadFile(e.exe)
	if err != nil {
		t.Fatal(err)
	}
	for _, rogue := range []string{
		filepath.Join(e.bins, "rogue", "b1", "llama-server.exe"), // a package nobody recorded
		filepath.Join(e.bins, "llama", "llama-server.exe"),       // the very bytes, outside the package
	} {
		if err := os.MkdirAll(filepath.Dir(rogue), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(rogue, data, 0o755); err != nil {
			t.Fatal(err)
		}
		want := fmt.Sprintf("runtime: binary %q is not in the allowed-binaries list", rogue)
		if err := p.Permit(runtimectl.Spec{Binary: rogue}); err == nil || err.Error() != want {
			t.Errorf("%s: got %v, want %q", rogue, err, want)
		}
	}
	// A non-canonical spelling of the recorded binary is not the recorded path.
	alias := e.pkg + string(filepath.Separator) + "." + string(filepath.Separator) + "llama-server.exe"
	if err := p.Permit(runtimectl.Spec{Binary: alias}); err == nil || !strings.Contains(err.Error(), "is not in the allowed-binaries list") {
		t.Errorf("non-canonical alias: %v", err)
	}
}

// TestPermitCacheMissesOnInodeChange pins the hash cache as the start path
// sees it on Unix: after a prewarm the off-loop warm check passes without
// hashing and the starts after it pass on the entry-point check alone; any
// change to a package file's inode -- here a chmod, which moves its change
// time but neither its size nor its mtime -- misses the cache, so the next
// off-loop check hashes the file again (and, unreadable, reports it
// changed). An in-place rewrite with the mtime set back is caught the same
// way. That the warm check hashes nothing is pinned by the ledger's own
// TestCheckInstalledBinaryWarm (it counts the hashes).
func TestPermitCacheMissesOnInodeChange(t *testing.T) {
	if runtime.GOOS == "windows" || os.Geteuid() == 0 {
		t.Skip("needs POSIX permissions enforced (non-root) and a change time in the cache key")
	}
	e := newInstalledEnv(t)
	e.ledger.Prewarm(context.Background())
	p := e.policy(true)
	if inst, err := e.ledger.CheckInstalledBinaryWarm(e.exe); !inst || err != nil {
		t.Fatalf("warm check after a prewarm: %v %v", inst, err)
	}
	for i := 0; i < 3; i++ {
		if err := p.Permit(runtimectl.Spec{Binary: e.exe}); err != nil {
			t.Fatalf("start %d with a warm cache: %v", i, err)
		}
	}
	before, err := os.Stat(e.lib)
	if err != nil {
		t.Fatal(err)
	}
	time.Sleep(20 * time.Millisecond) // a change time distinct from the cached one
	if err := os.Chmod(e.lib, 0); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(e.lib, 0o644) })
	if after, err := os.Lstat(e.lib); err != nil || after.Size() != before.Size() || !after.ModTime().Equal(before.ModTime()) {
		t.Fatalf("setup: chmod must keep size and mtime: %v", err)
	}
	if _, err := e.ledger.CheckInstalledBinaryWarm(e.exe); !errors.Is(err, install.ErrVerificationCold) {
		t.Fatalf("chmod: warm check = %v, want ErrVerificationCold", err)
	}
	mustRefuseInstalled(t, e, permitAfterWindow(p, runtimectl.Spec{Binary: e.exe}), "file changed")
	if err := os.Chmod(e.lib, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := permitAsManager(p, runtimectl.Spec{Binary: e.exe}); err != nil {
		t.Fatalf("readable again: %v", err)
	}
	time.Sleep(20 * time.Millisecond)
	f, err := os.OpenFile(e.lib, os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.WriteAt([]byte("L"), 0); err != nil { // same size
		t.Fatal(err)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(e.lib, before.ModTime(), before.ModTime()); err != nil {
		t.Fatal(err)
	}
	mustRefuseInstalled(t, e, permitAfterWindow(p, runtimectl.Spec{Binary: e.exe}), "file changed")
}

// TestPermitInstalledBinaryWorkDirRules pins R2/R3 for a verified installed
// binary: an empty work_dir runs beside it; runtime_allow_binary_dirs adds its
// directory to the allowed set, and nothing above it.
func TestPermitInstalledBinaryWorkDirRules(t *testing.T) {
	e := newInstalledEnv(t)
	p := e.policy(true)
	p.AllowedDirs = []string{filepath.Join(e.root, "work")}
	if err := permitAsManager(p, runtimectl.Spec{Binary: e.exe}); err != nil {
		t.Fatalf("empty work_dir: %v", err)
	}
	if err := p.Permit(runtimectl.Spec{Binary: e.exe, WorkDir: e.pkg}); err == nil {
		t.Fatal("the binary's directory as work_dir without runtime_allow_binary_dirs: permitted")
	}
	p.AllowBinaryDirs = true
	if err := p.Permit(runtimectl.Spec{Binary: e.exe, WorkDir: e.pkg}); err != nil {
		t.Fatalf("R3 adds the installed binary's directory: %v", err)
	}
	if err := p.Permit(runtimectl.Spec{Binary: e.exe, WorkDir: e.bins}); err == nil {
		t.Fatal("work_dir above the installed binary's directory: permitted")
	}
	// A failed verification refuses before any work_dir rule.
	replaceFile(t, e.lib, []byte("libggml-EVIL!"))
	mustRefuseInstalled(t, e, permitAfterWindow(p, runtimectl.Spec{Binary: e.exe, WorkDir: e.pkg}), "file changed")
}

// TestDependencyResolverWiring: main wires the ledger as the dependency
// resolver whenever it opened -- the installed-binary opt-in plays no part
// -- and an untyped nil without one; through the wiring, a file of a package
// with no dependencies resolves to nothing.
func TestDependencyResolverWiring(t *testing.T) {
	e := newInstalledEnv(t)
	r := dependencyResolver(e.ledger)
	if r == nil {
		t.Fatal("an opened ledger is not wired as the dependency resolver")
	}
	if dirs, err := r.LibraryDirs(e.exe); dirs != nil || err != nil {
		t.Fatalf("LibraryDirs of a package without dependencies = %v, %v; want nil, nil", dirs, err)
	}
	if r := dependencyResolver(nil); r != nil {
		t.Fatalf("no ledger: a typed-nil resolver (%T)", r)
	}
}

// TestDependencyResolverRefusesChangedOwnPackage (ruling R18): with the
// opt-in off, an exact allowlist entry into the install dir whose own
// package changed by one byte is refused by the resolver every start makes
// -- as the opt-in refusal (no dependency code), class "file changed".
func TestDependencyResolverRefusesChangedOwnPackage(t *testing.T) {
	e := newInstalledEnv(t)
	policy := runtimectl.LocalPolicy{AllowedBinaries: []string{e.exe}, Dependencies: dependencyResolver(e.ledger)}
	if policy.InstalledBinaries != nil {
		t.Fatal("fixture: the opt-in is on")
	}
	if _, err := policy.Dependencies.LibraryDirs(e.exe); err != nil {
		t.Fatalf("unchanged: %v", err)
	}
	b, err := os.ReadFile(e.lib)
	if err != nil {
		t.Fatal(err)
	}
	b[0] ^= 0x01
	if err := os.WriteFile(e.lib, b, 0o644); err != nil {
		t.Fatal(err)
	}
	_, err = policy.Dependencies.LibraryDirs(e.exe)
	if !errors.Is(err, install.ErrInstalledFileChanged) {
		t.Fatalf("after one changed byte: %v, want file changed", err)
	}
	var ie *install.Error
	if errors.As(err, &ie) {
		t.Fatalf("the own package's failure carries code %s", ie.Code)
	}
	if got, want := runtimectl.InstalledVerifyRefusal(err).Error(), installedRefusal+"file changed"; got != want {
		t.Fatalf("refusal = %q, want %q", got, want)
	}
}

// TestDependantStartsWithVerifiedSharedLibraries runs the whole chain on a
// real ledger: a real executable recorded as an installed package that
// depends on a shared package, permitted by an exact allowlist entry (the
// opt-in off), is started by a real runtime manager with the shared
// package's root on its library path variable -- and refused, without a
// start, once a byte of the shared package changed.
func TestDependantStartsWithVerifiedSharedLibraries(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the runtime's process tests are unix-only")
	}
	root := t.TempDir()
	bins := filepath.Join(root, "bins")
	ledger := install.OpenLedger(filepath.Join(root, "state", "ledger.json"), install.LedgerDirs{Binaries: bins}, t.Logf)

	shared := filepath.Join(bins, ".shared", "cudart", "12.4")
	lib := filepath.Join(shared, "libcudart.so.12")
	libBytes := []byte("cudart-bytes")
	writeTestFile(t, lib, libBytes, 0o644)
	sharedRec := install.Record{
		JobID: "job-cudart", PackageID: "pkg-cudart", Kind: "binary", Name: "cudart", Version: "12.4",
		Digest: shaOf([]byte("cudart-digest")), Path: shared, InstalledAt: time.Now(), Shared: true, AsDependency: true,
		Files: []install.RecordFile{{RelPath: "libcudart.so.12", Size: int64(len(libBytes)), SHA256: shaOf(libBytes)}},
	}
	if err := ledger.Add(sharedRec); err != nil {
		t.Fatal(err)
	}

	pkg := filepath.Join(bins, "llama", "b5000")
	exe := filepath.Join(pkg, "llama-server")
	if out, err := exec.Command("go", "build", "-o", exe, "./internal/runtime/testdata/stubchild").CombinedOutput(); err != nil {
		t.Fatalf("build the stub child: %v\n%s", err, out)
	}
	exeBytes, err := os.ReadFile(exe)
	if err != nil {
		t.Fatal(err)
	}
	err = ledger.Add(install.Record{
		JobID: "job-llama", PackageID: "pkg-llama", Kind: "binary", Name: "llama", Version: "b5000",
		Digest: shaOf([]byte("llama-digest")), Path: pkg, InstalledAt: time.Now(),
		Files: []install.RecordFile{{RelPath: "llama-server", Size: int64(len(exeBytes)), SHA256: shaOf(exeBytes), Executable: true}},
		Dependencies: []install.DependencyRef{{
			Kind: sharedRec.Kind, Category: sharedRec.Category, Name: sharedRec.Name, Version: sharedRec.Version,
			Variant: sharedRec.Variant, Digest: sharedRec.Digest,
		}},
	})
	if err != nil {
		t.Fatal(err)
	}

	policy := runtimectl.LocalPolicy{AllowedBinaries: []string{exe}, Dependencies: dependencyResolver(ledger)}
	m := runtimectl.NewManager(runtimectl.ManagerOptions{Policy: policy, Getenv: func(string) string { return "" }})
	t.Cleanup(m.Close)
	name := map[string]string{"darwin": "DYLD_LIBRARY_PATH"}[runtime.GOOS]
	if name == "" {
		name = "LD_LIBRARY_PATH"
	}
	envLog := filepath.Join(root, "env.log")
	spec := runtimectl.Spec{
		ID: "spec-llama", Model: "spec-llama", UpstreamModel: "llama", Binary: exe,
		Args: []string{"-port", "${PORT}", "-health-delay", "0s", "-env-log", envLog, "-env-name", name},
		Env:  map[string]string{}, HealthPath: "/health", HealthTimeoutSeconds: 2, StartupTimeoutSeconds: 10,
		AdmissionWaitTimeoutSeconds: 10, GPUs: []runtimectl.SpecGPU{},
	}
	m.Apply(runtimectl.Config{Specs: []runtimectl.Spec{spec}})
	ensure := func() error {
		ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()
		_, release, err := m.EnsureRunning(ctx, "llama")
		if err == nil {
			release()
		}
		return err
	}
	if err := ensure(); err != nil {
		t.Fatalf("EnsureRunning: %v", err)
	}
	got, err := os.ReadFile(envLog)
	if err != nil {
		t.Fatal(err)
	}
	if want := "set:" + shared; string(got) != want && !strings.HasPrefix(string(got), want+":") {
		t.Fatalf("child %s = %q, want the shared package's root first (%q)", name, got, want)
	}

	m.Apply(runtimectl.Config{})
	waitStatus(t, func() bool { return len(m.Status()) == 0 })
	writeTestFile(t, lib, []byte("Cudart-bytes"), 0o644)
	m.Apply(runtimectl.Config{Specs: []runtimectl.Spec{spec}})
	if err := ensure(); !errors.Is(err, runtimectl.ErrNotPermitted) {
		t.Fatalf("EnsureRunning after a changed shared byte = %v, want ErrNotPermitted", err)
	}
}

// writeTestFile writes data to path with mode, creating its directory.
func writeTestFile(t *testing.T, path string, data []byte, mode os.FileMode) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, data, mode); err != nil {
		t.Fatal(err)
	}
}

// waitStatus polls cond for up to five seconds.
func waitStatus(t *testing.T, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatal("condition not reached within 5s")
		}
		time.Sleep(10 * time.Millisecond)
	}
}
