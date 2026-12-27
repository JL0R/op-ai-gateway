// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package vmguest

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"encoding/json"
	"io"
	"op-ai-server-agent/internal/vmproto"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

const testSources = `# <component> <version> <url> <checksum>
linux 1.0 https://cdn.kernel.org/pub/linux/kernel/v1.x/linux-1.0.tar.xz sha256:` + hex64a + `
linux-alpine-build 1.0-r0 https://gitlab.alpinelinux.org/alpine/aports/-/tree/0123456789abcdef0123456789abcdef01234567/main/linux-lts git:0123456789abcdef0123456789abcdef01234567
e2fsprogs 1.47.4 https://cdn.kernel.org/pub/linux/kernel/people/tytso/e2fsprogs/v1.47.4/e2fsprogs-1.47.4.tar.gz sha256:` + hex64b + `
`

const (
	hex64a = "8113b22d40f3b971283e134e5c666b3ad7f3874d9c1e9bbc0356ca3ff6cfc65e"
	hex64b = "da274408bebbfd13a5a2fc3cfc66e3ffff17c48534673aa67f88d49b99123b96"
)

func gz(t *testing.T, b []byte) []byte {
	t.Helper()
	var out bytes.Buffer
	zw := gzip.NewWriter(&out)
	if _, err := zw.Write(b); err != nil {
		t.Fatal(err)
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	return out.Bytes()
}

// writeInputs writes a fake inputs dir whose kernel satisfies GuestModules:
// virtio_pci is built in, everything else is a .ko.gz in modules.dep.
func writeInputs(t *testing.T, sources string) string {
	t.Helper()
	return writeInputsArch(t, sources, "x86_64")
}

func writeInputsArch(t *testing.T, sources, arch string) string {
	t.Helper()
	const mods = "lib/modules/1.0-virt/"
	dep := strings.Join([]string{
		"kernel/drivers/block/virtio_blk.ko.gz:",
		"kernel/drivers/net/virtio_net.ko.gz: kernel/drivers/net/net_failover.ko.gz kernel/net/core/failover.ko.gz",
		"kernel/drivers/net/net_failover.ko.gz: kernel/net/core/failover.ko.gz",
		"kernel/net/core/failover.ko.gz:",
		"kernel/net/vmw_vsock/vmw_vsock_virtio_transport.ko.gz: kernel/net/vmw_vsock/vmw_vsock_virtio_transport_common.ko.gz kernel/net/vmw_vsock/vsock.ko.gz",
		"kernel/net/vmw_vsock/vmw_vsock_virtio_transport_common.ko.gz: kernel/net/vmw_vsock/vsock.ko.gz",
		"kernel/net/vmw_vsock/vsock.ko.gz:",
		"kernel/fs/fuse/virtiofs.ko.gz: kernel/fs/fuse/fuse.ko.gz",
		"kernel/fs/fuse/fuse.ko.gz:",
		"kernel/fs/overlayfs/overlay.ko.gz:",
		"kernel/fs/ext4/ext4.ko.gz: kernel/fs/jbd2/jbd2.ko.gz",
		"kernel/fs/jbd2/jbd2.ko.gz:",
		"kernel/crypto/crc32c-cryptoapi.ko.gz:",
		"kernel/fs/unused.ko.gz:",
	}, "\n") + "\n"
	files := []tarFile{
		{name: "boot/vmlinuz-virt", data: "KERNEL-IMAGE"},
		{name: "boot/config-1.0-virt", data: "CONFIG"},
		{name: mods + "modules.dep", data: dep},
		{name: mods + "modules.builtin", data: "kernel/drivers/virtio/virtio_pci.ko\n"},
	}
	for _, line := range strings.Split(strings.TrimSpace(dep), "\n") {
		p := strings.SplitN(line, ":", 2)[0]
		files = append(files, tarFile{name: mods + p, data: string(gz(t, []byte("ko:"+p)))})
	}
	dir := t.TempDir()
	for name, b := range map[string][]byte{
		"linux-virt.apk": syntheticAPK(t, arch, files),
		"mke2fs":         []byte("MKE2FS"),
		"SOURCES":        []byte(sources),
	} {
		if err := os.WriteFile(filepath.Join(dir, name), b, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	return dir
}

func testOptions(t *testing.T) BundleOptions {
	t.Helper()
	opguest := filepath.Join(t.TempDir(), "op-guest")
	if err := os.WriteFile(opguest, []byte("OP-GUEST"), 0o755); err != nil {
		t.Fatal(err)
	}
	return BundleOptions{Arch: "amd64", Version: testVersion, InputsDir: writeInputs(t, testSources), OutDir: t.TempDir(), OpGuest: opguest}
}

// readTarGz reads a .tar.gz into name → (mode, bytes).
func readTarGz(t *testing.T, path string) map[string][]byte {
	t.Helper()
	f, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = f.Close() }()
	zr, err := gzip.NewReader(f)
	if err != nil {
		t.Fatal(err)
	}
	out := map[string][]byte{}
	tr := tar.NewReader(zr)
	for {
		h, err := tr.Next()
		if err == io.EOF {
			return out
		}
		if err != nil {
			t.Fatal(err)
		}
		// A real mtime, not 0: the agent's checker caches hashes by size
		// and mtime, so bundles must not all unpack with the same mtime.
		if h.Typeflag != tar.TypeReg || h.Mode != 0o644 || h.Uid != 0 || h.Gid != 0 || h.ModTime.Unix() <= 0 {
			t.Errorf("%s: type %c mode %o uid %d gid %d mtime %v", h.Name, h.Typeflag, h.Mode, h.Uid, h.Gid, h.ModTime)
		}
		b, err := io.ReadAll(tr)
		if err != nil {
			t.Fatal(err)
		}
		out[h.Name] = b
	}
}

func TestBuildBundleHashesMatchFiles(t *testing.T) {
	o := testOptions(t)
	h, err := BuildBundle(o)
	if err != nil {
		t.Fatal(err)
	}
	dir := filepath.Join(o.OutDir, o.Arch)
	files := map[string][]byte{}
	for _, name := range []string{kernelName, initramfsName, manifestName, sourcesName} {
		b, err := os.ReadFile(filepath.Join(dir, name))
		if err != nil {
			t.Fatal(err)
		}
		files[name] = b
	}
	if h.Kernel != hexSum(files[kernelName]) || h.Initramfs != hexSum(files[initramfsName]) || h.Manifest != hexSum(files[manifestName]) {
		t.Fatalf("hashes %+v do not match the files", h)
	}
	if want := h.Kernel + ":" + h.Initramfs + ":" + h.Manifest; h.LDFlag() != want {
		t.Fatalf("LDFlag = %q, want %q", h.LDFlag(), want)
	}
	if string(files[kernelName]) != "KERNEL-IMAGE" {
		t.Errorf("vmlinuz = %q", files[kernelName])
	}

	// The tarball holds exactly the four files, byte for byte.
	tarball := filepath.Join(o.OutDir, "op-guest-linux-amd64.tar.gz")
	members := readTarGz(t, tarball)
	if len(members) != 4 {
		t.Fatalf("tarball members = %v", keys(members))
	}
	for name, b := range files {
		if !bytes.Equal(members[name], b) {
			t.Errorf("tarball %s differs from %s", name, filepath.Join(dir, name))
		}
	}
	if st, err := os.Stat(tarball); err != nil || st.Mode().Perm() != 0o644 {
		t.Errorf("tarball mode: %v %v", st, err)
	}

	// The agent's checker accepts the bundle against LDFlag: the format the
	// build compiles in is the one Check parses.
	if _, reason := NewCheckerWithHashes(dir, testVersion, "amd64", h.LDFlag()).Check(); reason != "" {
		t.Fatalf("Check = %q, want a verified bundle", reason)
	}
	if _, reason := NewCheckerWithHashes(dir, testVersion, "amd64", h.Kernel+":"+h.Initramfs+":"+hexSum([]byte("x"))).Check(); reason != reasonMismatch {
		t.Fatalf("Check with a wrong manifest hash = %q, want %q", reason, reasonMismatch)
	}

	// A second build of the same inputs has the same files and hashes.
	o2 := o
	o2.OutDir = t.TempDir()
	h2, err := BuildBundle(o2)
	if err != nil {
		t.Fatal(err)
	}
	members2 := readTarGz(t, filepath.Join(o2.OutDir, "op-guest-linux-amd64.tar.gz"))
	for name, b := range members {
		if !bytes.Equal(members2[name], b) {
			t.Errorf("second build: %s differs", name)
		}
	}
	if h2 != h {
		t.Fatalf("second build: hashes %+v, want %+v", h2, h)
	}
}

func TestBuildBundleInitramfs(t *testing.T) {
	o := testOptions(t)
	if _, err := BuildBundle(o); err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(filepath.Join(o.OutDir, o.Arch, initramfsName))
	if err != nil {
		t.Fatal(err)
	}
	zr, err := gzip.NewReader(bytes.NewReader(raw))
	if err != nil {
		t.Fatal(err)
	}
	cpio, err := io.ReadAll(zr)
	if err != nil {
		t.Fatal(err)
	}
	byName := map[string]newcHeader{}
	for _, e := range parseNewc(t, cpio) {
		byName[e.name] = e
	}
	check := func(name string, mode uint64, data string) {
		t.Helper()
		e, ok := byName[name]
		if !ok {
			t.Errorf("initramfs has no %s", name)
			return
		}
		if e.mode != mode || string(e.data) != data {
			t.Errorf("%s = mode %o data %q, want %o %q", name, e.mode, e.data, mode, data)
		}
	}
	check("init", 0o100755, "OP-GUEST")
	check("sbin/mke2fs", 0o100755, "MKE2FS")
	check("dev/console", 0o020600, "")
	check("lib/modules/kernel/fs/fuse/fuse.ko", 0o100644, "ko:kernel/fs/fuse/fuse.ko.gz")
	for _, dir := range []string{"dev", "sbin", "lib", "lib/modules", "lib/modules/kernel", "lib/modules/kernel/fs", "lib/modules/kernel/fs/fuse"} {
		if e, ok := byName[dir]; !ok || e.mode != 0o040755 {
			t.Errorf("directory %s missing or mode %o", dir, e.mode)
		}
	}
	if _, ok := byName["lib/modules/kernel/fs/unused.ko"]; ok {
		t.Error("an unwanted module is in the initramfs")
	}
	order := strings.Split(strings.TrimSpace(string(byName["lib/modules/modules.order"].data)), "\n")
	want := []string{
		"kernel/drivers/block/virtio_blk.ko",
		"kernel/net/core/failover.ko",
		"kernel/drivers/net/net_failover.ko",
		"kernel/drivers/net/virtio_net.ko",
		"kernel/net/vmw_vsock/vsock.ko",
		"kernel/net/vmw_vsock/vmw_vsock_virtio_transport_common.ko",
		"kernel/net/vmw_vsock/vmw_vsock_virtio_transport.ko",
		"kernel/fs/fuse/fuse.ko",
		"kernel/fs/fuse/virtiofs.ko",
		"kernel/fs/overlayfs/overlay.ko",
		"kernel/fs/jbd2/jbd2.ko",
		"kernel/fs/ext4/ext4.ko",
		"kernel/crypto/crc32c-cryptoapi.ko",
	}
	if strings.Join(order, "\n") != strings.Join(want, "\n") {
		t.Fatalf("modules.order =\n%s\nwant\n%s", strings.Join(order, "\n"), strings.Join(want, "\n"))
	}
	// Every listed module is in the initramfs, where op-guest resolves it
	// (relative to /lib/modules).
	for _, p := range order {
		if _, ok := byName["lib/modules/"+p]; !ok {
			t.Errorf("modules.order lists %s, which the initramfs lacks", p)
		}
	}
}

func TestBundleManifestVersion(t *testing.T) {
	o := testOptions(t)
	if _, err := BuildBundle(o); err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(filepath.Join(o.OutDir, "amd64", manifestName))
	if err != nil {
		t.Fatal(err)
	}
	var m Manifest
	if err := json.Unmarshal(raw, &m); err != nil {
		t.Fatal(err)
	}
	if m != (Manifest{Version: testVersion, Proto: vmproto.Version, Arch: "amd64"}) {
		t.Fatalf("guest.json = %+v", m)
	}
}

func TestBundleWritesSources(t *testing.T) {
	o := testOptions(t)
	if _, err := BuildBundle(o); err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(filepath.Join(o.OutDir, "amd64", sourcesName))
	if err != nil {
		t.Fatal(err)
	}
	got := string(raw)
	for _, want := range []string{
		"linux 1.0 https://cdn.kernel.org/pub/linux/kernel/v1.x/linux-1.0.tar.xz sha256:" + hex64a,
		"e2fsprogs 1.47.4 https://cdn.kernel.org/pub/linux/kernel/people/tytso/e2fsprogs/v1.47.4/e2fsprogs-1.47.4.tar.gz sha256:" + hex64b,
	} {
		if !strings.Contains(got, want+"\n") {
			t.Errorf("SOURCES lacks %q:\n%s", want, got)
		}
	}
}

func TestBuildBundleRejectsBadSources(t *testing.T) {
	for name, src := range map[string]string{
		"no kernel":    strings.Join(strings.Split(testSources, "\n")[2:], "\n"),
		"no e2fsprogs": strings.Join(strings.Split(testSources, "\n")[:3], "\n") + "\n",
		"short hash":   strings.Replace(testSources, "sha256:"+hex64a, "sha256:abc", 1),
		"three fields": testSources + "extra 1.0 https://example.invalid/x\n",
		"empty":        "",
	} {
		o := testOptions(t)
		o.InputsDir = writeInputs(t, src)
		if _, err := BuildBundle(o); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}

func TestBuildBundleRejectsBadOptions(t *testing.T) {
	for name, edit := range map[string]func(*BundleOptions){
		"arch":    func(o *BundleOptions) { o.Arch = "x86_64" },
		"version": func(o *BundleOptions) { o.Version = "" },
		"opguest": func(o *BundleOptions) { o.OpGuest = filepath.Join(t.TempDir(), "absent") },
		"inputs":  func(o *BundleOptions) { o.InputsDir = t.TempDir() },
		"outdir":  func(o *BundleOptions) { o.OutDir = "" },
		"apk arch": func(o *BundleOptions) {
			o.InputsDir = writeInputsArch(t, testSources, "aarch64") // an arm64 apk for amd64
		},
	} {
		o := testOptions(t)
		edit(&o)
		if _, err := BuildBundle(o); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}
