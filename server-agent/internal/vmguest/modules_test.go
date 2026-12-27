// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package vmguest

import (
	"bytes"
	"compress/gzip"
	"slices"
	"strings"
	"testing"

	"github.com/klauspost/compress/zstd"
)

const testDep = `kernel/fs/fuse/virtiofs.ko.gz: kernel/fs/fuse/fuse.ko.gz
kernel/fs/fuse/fuse.ko.gz:
kernel/net/vmw_vsock/vmw_vsock_virtio_transport.ko.gz: kernel/net/vmw_vsock/vmw_vsock_virtio_transport_common.ko.gz kernel/net/vmw_vsock/vsock.ko.gz
kernel/net/vmw_vsock/vmw_vsock_virtio_transport_common.ko.gz: kernel/net/vmw_vsock/vsock.ko.gz
kernel/net/vmw_vsock/vsock.ko.gz:
kernel/fs/ext4/ext4.ko.gz: kernel/lib/crc/crc16.ko.gz kernel/fs/mbcache.ko.gz kernel/fs/jbd2/jbd2.ko.gz
kernel/fs/jbd2/jbd2.ko.gz: kernel/lib/crc/crc16.ko.gz
kernel/fs/mbcache.ko.gz:
kernel/lib/crc/crc16.ko.gz:
kernel/crypto/crc32c-cryptoapi.ko.gz:
`

func TestResolveModulesOrder(t *testing.T) {
	got, err := ResolveModules([]byte(testDep), nil, [][]string{{"virtiofs"}, {"vmw_vsock_virtio_transport"}, {"vsock"}, {"ext4"}, {"jbd2"}})
	if err != nil {
		t.Fatal(err)
	}
	want := []string{
		"kernel/fs/fuse/fuse.ko.gz",
		"kernel/fs/fuse/virtiofs.ko.gz",
		"kernel/net/vmw_vsock/vsock.ko.gz",
		"kernel/net/vmw_vsock/vmw_vsock_virtio_transport_common.ko.gz",
		"kernel/net/vmw_vsock/vmw_vsock_virtio_transport.ko.gz",
		"kernel/lib/crc/crc16.ko.gz",
		"kernel/fs/mbcache.ko.gz",
		"kernel/fs/jbd2/jbd2.ko.gz",
		"kernel/fs/ext4/ext4.ko.gz",
	}
	if !slices.Equal(got, want) {
		t.Fatalf("order =\n%s\nwant\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
	// Every module comes after all of its dependencies, and only once.
	pos := map[string]int{}
	for i, p := range got {
		if _, dup := pos[p]; dup {
			t.Fatalf("%s listed twice", p)
		}
		pos[p] = i
	}
}

func TestResolveModulesBuiltinSatisfied(t *testing.T) {
	builtin := "kernel/drivers/virtio/virtio_pci.ko\nkernel/lib/crc/crc32.ko\n"
	got, err := ResolveModules([]byte(testDep), []byte(builtin), [][]string{{"virtio_pci"}, {"virtiofs"}})
	if err != nil {
		t.Fatal(err)
	}
	want := []string{"kernel/fs/fuse/fuse.ko.gz", "kernel/fs/fuse/virtiofs.ko.gz"}
	if !slices.Equal(got, want) {
		t.Fatalf("order = %v, want %v", got, want)
	}
}

func TestResolveModulesAlternatives(t *testing.T) {
	dep := testDep + "kernel/crypto/crc32c.ko.gz: kernel/crypto/crc32c_dep.ko.gz\nkernel/crypto/crc32c_dep.ko.gz:\n"
	group := [][]string{{"crc32c_generic", "crc32c"}}
	got, err := ResolveModules([]byte(dep), nil, group)
	if err != nil {
		t.Fatal(err)
	}
	if want := []string{"kernel/crypto/crc32c_dep.ko.gz", "kernel/crypto/crc32c.ko.gz"}; !slices.Equal(got, want) {
		t.Fatalf("order = %v, want %v", got, want)
	}

	// The first alternative that is built in satisfies the group: nothing to load.
	got, err = ResolveModules([]byte(dep), []byte("kernel/crypto/crc32c.ko\n"), group)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 0 {
		t.Fatalf("order = %v, want empty (crc32c built in)", got)
	}

	// kmod treats '-' and '_' in module names alike: crc32c_cryptoapi is
	// crc32c-cryptoapi.ko.
	got, err = ResolveModules([]byte(testDep), nil, [][]string{{"crc32c_generic", "crc32c", "crc32c_cryptoapi"}})
	if err != nil {
		t.Fatal(err)
	}
	if want := []string{"kernel/crypto/crc32c-cryptoapi.ko.gz"}; !slices.Equal(got, want) {
		t.Fatalf("order = %v, want %v", got, want)
	}
}

func TestResolveModulesMissingIsError(t *testing.T) {
	_, err := ResolveModules([]byte(testDep), []byte("kernel/drivers/virtio/virtio_pci.ko\n"), [][]string{{"virtiofs"}, {"no_such_mod", "nor_this"}})
	if err == nil {
		t.Fatal("missing module accepted")
	}
	if !strings.Contains(err.Error(), "no_such_mod") || !strings.Contains(err.Error(), "nor_this") {
		t.Fatalf("error %q does not name the group", err)
	}
}

func TestResolveModulesBrokenDep(t *testing.T) {
	// A dependency without a line of its own, and a cycle, are errors.
	for name, dep := range map[string]string{
		"dangling": "kernel/a.ko.gz: kernel/b.ko.gz\n",
		"cycle":    "kernel/a.ko.gz: kernel/b.ko.gz\nkernel/b.ko.gz: kernel/a.ko.gz\n",
		"no colon": "kernel/a.ko.gz kernel/b.ko.gz\n",
	} {
		if _, err := ResolveModules([]byte(dep), nil, [][]string{{"a"}}); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}

func TestGuestModulesIncludeCRC32C(t *testing.T) {
	for _, g := range GuestModules {
		if slices.Contains(g, "crc32c_generic") && slices.Contains(g, "crc32c") {
			return
		}
	}
	t.Fatalf("GuestModules %v has no group with crc32c_generic and crc32c", GuestModules)
}

func TestDecompressModule(t *testing.T) {
	ko := []byte("\x7fELF module")
	var gz bytes.Buffer
	zw := gzip.NewWriter(&gz)
	_, _ = zw.Write(ko)
	_ = zw.Close()
	enc, err := zstd.NewWriter(nil)
	if err != nil {
		t.Fatal(err)
	}
	zst := enc.EncodeAll(ko, nil)
	_ = enc.Close()

	for _, c := range []struct {
		path string
		data []byte
	}{
		{"kernel/fs/a.ko.gz", gz.Bytes()},
		{"kernel/fs/a.ko.zst", zst},
		{"kernel/fs/a.ko", ko},
	} {
		name, got, err := DecompressModule(c.path, c.data)
		if err != nil {
			t.Fatalf("%s: %v", c.path, err)
		}
		if name != "kernel/fs/a.ko" || !bytes.Equal(got, ko) {
			t.Errorf("%s: got %q %q", c.path, name, got)
		}
	}
	for _, path := range []string{"kernel/fs/a.ko.xz", "kernel/fs/a.txt"} {
		if _, _, err := DecompressModule(path, ko); err == nil {
			t.Errorf("%s accepted", path)
		}
	}
	if _, _, err := DecompressModule("kernel/fs/a.ko.gz", []byte("not gzip")); err == nil {
		t.Error("corrupt gzip accepted")
	}
}
