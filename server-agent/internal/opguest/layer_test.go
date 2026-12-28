// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package opguest

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"reflect"
	"sort"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/klauspost/compress/zstd"
)

// ent is one tar entry for a test layer.
type ent struct {
	hdr  tar.Header
	body string
}

func dirEnt(name string, mode int64) ent {
	return ent{hdr: tar.Header{Typeflag: tar.TypeDir, Name: name, Mode: mode}}
}

func fileEnt(name, body string, mode int64) ent {
	return ent{hdr: tar.Header{Typeflag: tar.TypeReg, Name: name, Mode: mode, Size: int64(len(body))}, body: body}
}

func symlinkEnt(name, target string) ent {
	return ent{hdr: tar.Header{Typeflag: tar.TypeSymlink, Name: name, Linkname: target, Mode: 0o777}}
}

func hardlinkEnt(name, target string) ent {
	return ent{hdr: tar.Header{Typeflag: tar.TypeLink, Name: name, Linkname: target}}
}

// tarOf writes the entries as one uncompressed tar stream.
func tarOf(t *testing.T, ents ...ent) []byte {
	t.Helper()
	var buf bytes.Buffer
	tw := tar.NewWriter(&buf)
	for i := range ents {
		h := ents[i].hdr
		if h.ModTime.IsZero() {
			h.ModTime = time.Unix(1700000000, 0)
		}
		if err := tw.WriteHeader(&h); err != nil {
			t.Fatalf("tar header %s: %v", h.Name, err)
		}
		if _, err := tw.Write([]byte(ents[i].body)); err != nil {
			t.Fatalf("tar body %s: %v", h.Name, err)
		}
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

type chownCall struct {
	path     string
	uid, gid int
}

type xattrCall struct {
	path, name string
	value      []byte
}

type mknodCall struct {
	path string
	mode uint32
	dev  int
}

// fakeFS records every call. Mknod leaves an empty regular file behind so the
// later metadata steps of the applier find a path, as they would on a real
// node.
type fakeFS struct {
	chowns []chownCall
	xattrs []xattrCall
	nodes  []mknodCall
}

func (f *fakeFS) Lchown(path string, uid, gid int) error {
	f.chowns = append(f.chowns, chownCall{path, uid, gid})
	return nil
}

func (f *fakeFS) Lsetxattr(path, name string, value []byte) error {
	f.xattrs = append(f.xattrs, xattrCall{path, name, append([]byte(nil), value...)})
	return nil
}

func (f *fakeFS) Mknod(path string, mode uint32, dev int) error {
	f.nodes = append(f.nodes, mknodCall{path, mode, dev})
	return os.WriteFile(path, nil, 0o600)
}

func applyPlain(t *testing.T, root string, ops FSOps, ents ...ent) {
	t.Helper()
	if err := ApplyLayer(root, bytes.NewReader(tarOf(t, ents...)), mediaTypeOCILayer, ops); err != nil {
		t.Fatalf("ApplyLayer: %v", err)
	}
}

func readFile(t *testing.T, path string) string {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read %s: %v", path, err)
	}
	return string(b)
}

func assertAbsent(t *testing.T, path string) {
	t.Helper()
	if _, err := os.Lstat(path); !os.IsNotExist(err) {
		t.Errorf("%s: want absent, got err=%v", path, err)
	}
}

func assertPresent(t *testing.T, path string) {
	t.Helper()
	if _, err := os.Lstat(path); err != nil {
		t.Errorf("%s: want present: %v", path, err)
	}
}

func assertMode(t *testing.T, path string, want fs.FileMode) {
	t.Helper()
	fi, err := os.Lstat(path)
	if err != nil {
		t.Fatalf("lstat %s: %v", path, err)
	}
	if got := fi.Mode() & (fs.ModeDir | fs.ModePerm | fs.ModeSetuid | fs.ModeSetgid | fs.ModeSticky); got != want {
		t.Errorf("%s mode = %v, want %v", path, got, want)
	}
}

// snapshot describes every path below root: type, permission bits, content
// or link target.
func snapshot(t *testing.T, root string) map[string]string {
	t.Helper()
	out := map[string]string{}
	err := filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, _ := filepath.Rel(root, p)
		fi, err := d.Info()
		if err != nil {
			return err
		}
		desc := fi.Mode().String()
		switch {
		case fi.Mode()&fs.ModeSymlink != 0:
			l, _ := os.Readlink(p)
			desc += " -> " + l
		case fi.Mode().IsRegular():
			desc += " " + readFile(t, p)
		}
		out[rel] = desc
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return out
}

func TestApplyLayerRegularFilesAndDirs(t *testing.T) {
	root := t.TempDir()
	dirTime := time.Unix(1600000000, 0)
	fileTime := time.Unix(1650000000, 0)
	share := dirEnt("usr/share/", 0o750)
	share.hdr.ModTime = dirTime
	hostname := fileEnt("etc/hostname", "box\n", 0o644)
	hostname.hdr.ModTime = fileTime
	applyPlain(t, root, &fakeFS{},
		dirEnt("./", 0o755),
		dirEnt("etc/", 0o755),
		hostname,
		share, // listed before its child: the child must not bump the mtime
		fileEnt("usr/share/doc", "readme", 0o600),
		fileEnt("/abs/name", "absolute names are rooted", 0o644),
	)

	if got := readFile(t, filepath.Join(root, "etc/hostname")); got != "box\n" {
		t.Errorf("etc/hostname = %q", got)
	}
	if got := readFile(t, filepath.Join(root, "abs/name")); got != "absolute names are rooted" {
		t.Errorf("abs/name = %q", got)
	}
	assertMode(t, filepath.Join(root, "etc/hostname"), 0o644)
	assertMode(t, filepath.Join(root, "usr/share/doc"), 0o600)
	assertMode(t, filepath.Join(root, "usr/share"), fs.ModeDir|0o750)
	assertMode(t, filepath.Join(root, "usr"), fs.ModeDir|0o755) // implicit parent
	if fi, err := os.Stat(filepath.Join(root, "usr/share")); err != nil || !fi.ModTime().Equal(dirTime) {
		t.Errorf("usr/share mtime = %v (err %v), want %v", fi.ModTime(), err, dirTime)
	}
	if fi, err := os.Stat(filepath.Join(root, "etc/hostname")); err != nil || !fi.ModTime().Equal(fileTime) {
		t.Errorf("etc/hostname mtime = %v (err %v), want %v", fi.ModTime(), err, fileTime)
	}

	// A later layer replaces a file's content, a file by a dir and a dir by
	// a file.
	applyPlain(t, root, &fakeFS{},
		fileEnt("etc/hostname", "new\n", 0o640),
		dirEnt("abs/name/", 0o755),
		fileEnt("abs/name/inner", "x", 0o644),
		fileEnt("usr/share", "now a file", 0o644),
	)
	if got := readFile(t, filepath.Join(root, "etc/hostname")); got != "new\n" {
		t.Errorf("etc/hostname after layer 2 = %q", got)
	}
	assertMode(t, filepath.Join(root, "etc/hostname"), 0o640)
	assertPresent(t, filepath.Join(root, "abs/name/inner"))
	if got := readFile(t, filepath.Join(root, "usr/share")); got != "now a file" {
		t.Errorf("usr/share after layer 2 = %q", got)
	}
}

func TestApplyLayerWhiteoutRemovesLower(t *testing.T) {
	root := t.TempDir()
	applyPlain(t, root, &fakeFS{},
		fileEnt("etc/a", "a", 0o644),
		fileEnt("etc/c", "c", 0o644),
		fileEnt("var/b", "b", 0o644),
		fileEnt("opt/x/y", "y", 0o644),
	)
	applyPlain(t, root, &fakeFS{},
		fileEnt("etc/.wh.a", "", 0o644),
		fileEnt("opt/.wh.x", "", 0o644),
	)
	assertAbsent(t, filepath.Join(root, "etc/a"))
	assertAbsent(t, filepath.Join(root, "etc/.wh.a"))
	assertAbsent(t, filepath.Join(root, "opt/x"))
	assertAbsent(t, filepath.Join(root, "opt/.wh.x"))
	assertPresent(t, filepath.Join(root, "etc/c"))
	assertPresent(t, filepath.Join(root, "var/b"))
}

func TestApplyLayerOpaqueDirKeepsSameLayerEntries(t *testing.T) {
	root := t.TempDir()
	applyPlain(t, root, &fakeFS{},
		fileEnt("d/old", "old", 0o644),
		fileEnt("d/sub/old2", "old2", 0o644),
		fileEnt("d/keep/lower", "lower", 0o644),
		fileEnt("other/stays", "s", 0o644),
	)
	applyPlain(t, root, &fakeFS{},
		fileEnt("d/new", "new", 0o644),
		fileEnt("d/keep/f", "f", 0o644), // implicit parent that also exists below
		fileEnt("d/.wh..wh..opq", "", 0o644),
		fileEnt("d/new2", "new2", 0o644),
	)
	assertAbsent(t, filepath.Join(root, "d/old"))
	assertAbsent(t, filepath.Join(root, "d/sub"))
	assertAbsent(t, filepath.Join(root, "d/keep/lower"))
	assertAbsent(t, filepath.Join(root, "d/.wh..wh..opq"))
	if got := readFile(t, filepath.Join(root, "d/new")); got != "new" {
		t.Errorf("d/new = %q", got)
	}
	if got := readFile(t, filepath.Join(root, "d/new2")); got != "new2" {
		t.Errorf("d/new2 = %q", got)
	}
	assertPresent(t, filepath.Join(root, "d/keep/f"))
	assertPresent(t, filepath.Join(root, "other/stays"))
}

func TestApplyLayerHardlink(t *testing.T) {
	root := t.TempDir()
	applyPlain(t, root, &fakeFS{},
		fileEnt("bin/busybox", "BB", 0o755),
		hardlinkEnt("bin/sh", "bin/busybox"),
		symlinkEnt("sbin", "/bin"),
		hardlinkEnt("usr/bin/ls", "/sbin/busybox"), // target resolved inside root
	)
	orig, err := os.Stat(filepath.Join(root, "bin/busybox"))
	if err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"bin/sh", "usr/bin/ls"} {
		fi, err := os.Lstat(filepath.Join(root, name))
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if !os.SameFile(orig, fi) {
			t.Errorf("%s is not a hard link of bin/busybox", name)
		}
	}
}

func TestApplyLayerSymlinkScopedToRoot(t *testing.T) {
	root := t.TempDir()
	applyPlain(t, root, &fakeFS{},
		dirEnt("usr/lib/", 0o755),
		symlinkEnt("lib", "/usr/lib"),
		symlinkEnt("lib64", "lib"),
		fileEnt("lib/x.so", "x", 0o644),
		fileEnt("lib64/y.so", "y", 0o644),
	)
	if got := readFile(t, filepath.Join(root, "usr/lib/x.so")); got != "x" {
		t.Errorf("usr/lib/x.so = %q", got)
	}
	if got := readFile(t, filepath.Join(root, "usr/lib/y.so")); got != "y" {
		t.Errorf("usr/lib/y.so = %q", got)
	}
	if l, err := os.Readlink(filepath.Join(root, "lib")); err != nil || l != "/usr/lib" {
		t.Errorf("lib -> %q (err %v), want /usr/lib", l, err)
	}

	got, err := ScopedJoin(root, "/lib64/../lib/./z")
	if err != nil {
		t.Fatal(err)
	}
	if want := filepath.Join(root, "usr/lib/z"); got != want {
		t.Errorf("ScopedJoin = %q, want %q", got, want)
	}
	// The last component is not followed: a tar entry replaces a symlink.
	if got, _ := ScopedJoin(root, "lib"); got != filepath.Join(root, "lib") {
		t.Errorf("ScopedJoin(lib) = %q, want the link itself", got)
	}
}

func TestApplyLayerRejectsEscape(t *testing.T) {
	cases := map[string][]ent{
		"dotdot":        {fileEnt("../x", "x", 0o644)},
		"nested dotdot": {fileEnt("a/../../x", "x", 0o644)},
		"absolute":      {fileEnt("/../x", "x", 0o644)},
		"symlink chain": {
			symlinkEnt("up", "/../../x"),
			symlinkEnt("hop", "up"),
			fileEnt("hop/f", "f", 0o644),
		},
		"relative symlink": {
			symlinkEnt("rel", "../.."),
			fileEnt("rel/x", "x", 0o644),
		},
		"hardlink target": {hardlinkEnt("h", "../x")},
	}
	for name, ents := range cases {
		t.Run(name, func(t *testing.T) {
			outer := t.TempDir()
			root := filepath.Join(outer, "root")
			if err := os.Mkdir(root, 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(outer, "x-sentinel"), nil, 0o644); err != nil {
				t.Fatal(err)
			}
			err := ApplyLayer(root, bytes.NewReader(tarOf(t, ents...)), mediaTypeOCILayer, &fakeFS{})
			if err == nil {
				t.Fatal("ApplyLayer accepted an escaping entry")
			}
			entries, _ := os.ReadDir(outer)
			var names []string
			for _, e := range entries {
				names = append(names, e.Name())
			}
			if !reflect.DeepEqual(names, []string{"root", "x-sentinel"}) {
				t.Errorf("outside root: %v", names)
			}
			assertAbsent(t, filepath.Join(filepath.Dir(outer), "x"))
		})
	}
}

func TestApplyLayerOwnersModesXattrs(t *testing.T) {
	root := t.TempDir()
	capability := []byte{1, 0, 0, 2, 0, 0x20, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0}
	ping := fileEnt("usr/bin/ping", "PING", 0o4755)
	ping.hdr.Uid, ping.hdr.Gid = 1000, 1000
	ping.hdr.PAXRecords = map[string]string{
		"SCHILY.xattr.security.capability": string(capability),
		"SCHILY.xattr.user.note":           "hi",
	}
	link := symlinkEnt("usr/bin/p", "ping")
	link.hdr.Uid, link.hdr.Gid = 1001, 1002
	tmp := dirEnt("tmp/", 0o1777)
	srv := dirEnt("srv/", 0o2755)
	srv.hdr.Uid, srv.hdr.Gid = 33, 33
	ops := &fakeFS{}
	applyPlain(t, root, ops, ping, link, tmp, srv)

	pingPath := filepath.Join(root, "usr/bin/ping")
	for _, want := range []chownCall{
		{pingPath, 1000, 1000},
		{filepath.Join(root, "usr/bin/p"), 1001, 1002},
		{filepath.Join(root, "srv"), 33, 33},
	} {
		found := false
		for _, c := range ops.chowns {
			found = found || c == want
		}
		if !found {
			t.Errorf("no Lchown%v in %v", want, ops.chowns)
		}
	}
	assertMode(t, pingPath, fs.ModeSetuid|0o755)
	assertMode(t, filepath.Join(root, "tmp"), fs.ModeDir|fs.ModeSticky|0o777)
	assertMode(t, filepath.Join(root, "srv"), fs.ModeDir|fs.ModeSetgid|0o755)

	sort.Slice(ops.xattrs, func(i, j int) bool { return ops.xattrs[i].name < ops.xattrs[j].name })
	want := []xattrCall{
		{pingPath, "security.capability", capability},
		{pingPath, "user.note", []byte("hi")},
	}
	if !reflect.DeepEqual(ops.xattrs, want) {
		t.Errorf("xattrs = %v, want %v", ops.xattrs, want)
	}
}

func TestApplyLayerCompressions(t *testing.T) {
	raw := tarOf(t,
		dirEnt("etc/", 0o755),
		fileEnt("etc/os-release", "ID=test\n", 0o644),
		symlinkEnt("etc/link", "os-release"),
		fileEnt("bin/tool", strings.Repeat("tool", 4096), 0o755),
	)
	var gz bytes.Buffer
	gw := gzip.NewWriter(&gz)
	_, _ = gw.Write(raw)
	_ = gw.Close()
	var zs bytes.Buffer
	zw, err := zstd.NewWriter(&zs)
	if err != nil {
		t.Fatal(err)
	}
	_, _ = zw.Write(raw)
	_ = zw.Close()

	inputs := []struct {
		mediaType string
		data      []byte
	}{
		{mediaTypeOCILayer, raw},
		{mediaTypeOCILayerGzip, gz.Bytes()},
		{mediaTypeDockerLayerGzip, gz.Bytes()},
		{mediaTypeOCILayerZstd, zs.Bytes()},
	}
	var first map[string]string
	for _, in := range inputs {
		root := t.TempDir()
		if err := ApplyLayer(root, bytes.NewReader(in.data), in.mediaType, &fakeFS{}); err != nil {
			t.Fatalf("%s: %v", in.mediaType, err)
		}
		got := snapshot(t, root)
		delete(got, ".") // the temp root's own mode is not part of the layer
		if first == nil {
			first = got
			if len(first) != 5 {
				t.Fatalf("plain tree = %v", first)
			}
			continue
		}
		if !reflect.DeepEqual(got, first) {
			t.Errorf("%s tree = %v, want %v", in.mediaType, got, first)
		}
	}

	if err := ApplyLayer(t.TempDir(), bytes.NewReader(raw), "application/vnd.oci.image.layer.v1.tar+bzip2", &fakeFS{}); err == nil {
		t.Error("unknown media type accepted")
	}
	if err := ApplyLayer(t.TempDir(), bytes.NewReader(raw), mediaTypeOCILayerGzip, &fakeFS{}); err == nil {
		t.Error("plain tar accepted as gzip")
	}
}

func TestApplyLayerDevicesViaMknod(t *testing.T) {
	root := t.TempDir()
	null := ent{hdr: tar.Header{Typeflag: tar.TypeChar, Name: "dev/null", Mode: 0o666, Devmajor: 1, Devminor: 3}}
	sda := ent{hdr: tar.Header{Typeflag: tar.TypeBlock, Name: "dev/sda", Mode: 0o660, Devmajor: 8, Devminor: 0}}
	big := ent{hdr: tar.Header{Typeflag: tar.TypeBlock, Name: "dev/big", Mode: 0o600, Devmajor: 259, Devminor: 300}}
	fifo := ent{hdr: tar.Header{Typeflag: tar.TypeFifo, Name: "run/fifo", Mode: 0o600}}
	ops := &fakeFS{}
	applyPlain(t, root, ops, null, sda, big, fifo)

	want := []mknodCall{
		{filepath.Join(root, "dev/null"), 0o020666, 1<<8 | 3},
		{filepath.Join(root, "dev/sda"), 0o060660, 8 << 8},
		// Linux encoding: minor low byte, major, then the minor's high bits.
		{filepath.Join(root, "dev/big"), 0o060600, (300 & 0xff) | 259<<8 | (300&^0xff)<<12},
		{filepath.Join(root, "run/fifo"), 0o010600, 0},
	}
	if !reflect.DeepEqual(ops.nodes, want) {
		t.Errorf("Mknod calls = %v\nwant %v", ops.nodes, want)
	}
	if len(ops.chowns) != 4 {
		t.Errorf("Lchown calls = %v, want one per node", ops.chowns)
	}
}

// TestApplyLayerPostPassStaysInRoot pins that the dir post-pass never follows
// a parent that a later entry of the same layer replaced with a symlink: the
// image-chosen mode and mtime of a/victim must not land on a dir outside root.
func TestApplyLayerPostPassStaysInRoot(t *testing.T) {
	root := t.TempDir()
	outside := t.TempDir()
	victim := filepath.Join(outside, "victim")
	if err := os.Mkdir(victim, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(victim, 0o700); err != nil {
		t.Fatal(err)
	}
	before, err := os.Stat(victim)
	if err != nil {
		t.Fatal(err)
	}
	applyPlain(t, root, &fakeFS{},
		dirEnt("a/", 0o755),
		dirEnt("a/victim/", 0o777),
		symlinkEnt("a", outside),
	)
	assertMode(t, victim, fs.ModeDir|0o700)
	after, err := os.Stat(victim)
	if err != nil {
		t.Fatal(err)
	}
	if !after.ModTime().Equal(before.ModTime()) {
		t.Errorf("outside dir mtime changed: %v -> %v", before.ModTime(), after.ModTime())
	}
	if l, err := os.Readlink(filepath.Join(root, "a")); err != nil || l != outside {
		t.Errorf("a -> %q (err %v), want the layer's symlink", l, err)
	}
}

// TestApplyLayerWhiteoutAfterSameLayerChildren pins the OCI rule that a
// whiteout hides only lower-layer content, wherever it stands in the layer:
// .wh.x listed after x/new removes the lower x/old and keeps x/new.
func TestApplyLayerWhiteoutAfterSameLayerChildren(t *testing.T) {
	root := t.TempDir()
	applyPlain(t, root, &fakeFS{},
		fileEnt("x/old", "old", 0o644),
		fileEnt("x/sub/old2", "old2", 0o644),
		fileEnt("f", "lower", 0o644),
	)
	applyPlain(t, root, &fakeFS{},
		fileEnt("x/new", "new", 0o644),
		fileEnt(".wh.x", "", 0o644),
		fileEnt("f", "upper", 0o644),
		fileEnt(".wh.f", "", 0o644),
	)
	assertAbsent(t, filepath.Join(root, "x/old"))
	assertAbsent(t, filepath.Join(root, "x/sub"))
	assertAbsent(t, filepath.Join(root, ".wh.x"))
	if got := readFile(t, filepath.Join(root, "x/new")); got != "new" {
		t.Errorf("x/new = %q", got)
	}
	if got := readFile(t, filepath.Join(root, "f")); got != "upper" {
		t.Errorf("f = %q, want this layer's file", got)
	}
}

// TestApplyLayerTrailingSlashRoot pins that a root passed with a trailing
// slash still refuses a non-dir entry standing for the root.
func TestApplyLayerTrailingSlashRoot(t *testing.T) {
	root := t.TempDir()
	if err := os.WriteFile(filepath.Join(root, "keep"), []byte("k"), 0o644); err != nil {
		t.Fatal(err)
	}
	err := ApplyLayer(root+"/", bytes.NewReader(tarOf(t, fileEnt(".", "file", 0o644))), mediaTypeOCILayer, &fakeFS{})
	if err == nil {
		t.Fatal("ApplyLayer let a regular file stand for the root")
	}
	fi, err := os.Lstat(root)
	if err != nil || !fi.IsDir() {
		t.Fatalf("root is no longer a dir (err %v)", err)
	}
	assertPresent(t, filepath.Join(root, "keep"))
}

// xattrFS refuses the xattr names in refuse with err and records the rest.
type xattrFS struct {
	fakeFS
	refuse map[string]error
}

func (f *xattrFS) Lsetxattr(path, name string, value []byte) error {
	if err, ok := f.refuse[name]; ok {
		return err
	}
	return f.fakeFS.Lsetxattr(path, name, value)
}

// TestApplyLayerXattrFiltering pins that image-supplied overlayfs xattrs are
// dropped (the rootfs is later an overlay lower), that an xattr the guest
// filesystem does not support is skipped like Docker does, and that any other
// xattr error still fails the layer.
func TestApplyLayerXattrFiltering(t *testing.T) {
	root := t.TempDir()
	f := fileEnt("etc/f", "f", 0o644)
	f.hdr.PAXRecords = map[string]string{
		"SCHILY.xattr.trusted.overlay.opaque":   "y",
		"SCHILY.xattr.trusted.overlay.redirect": "/etc/shadow",
		"SCHILY.xattr.trusted.other":            "t",
		"SCHILY.xattr.user.unsupported":         "u",
		"SCHILY.xattr.user.note":                "n",
	}
	d := dirEnt("d/", 0o755)
	d.hdr.PAXRecords = map[string]string{"SCHILY.xattr.trusted.overlay.opaque": "y"}
	ops := &xattrFS{refuse: map[string]error{
		"user.unsupported": syscall.ENOTSUP,
		"trusted.other":    syscall.EOPNOTSUPP,
	}}
	applyPlain(t, root, ops, f, d)
	want := []xattrCall{{filepath.Join(root, "etc/f"), "user.note", []byte("n")}}
	if !reflect.DeepEqual(ops.xattrs, want) {
		t.Errorf("xattrs = %v, want %v", ops.xattrs, want)
	}

	bad := fileEnt("g", "g", 0o644)
	bad.hdr.PAXRecords = map[string]string{"SCHILY.xattr.user.big": "b"}
	failing := &xattrFS{refuse: map[string]error{"user.big": syscall.E2BIG}}
	if err := ApplyLayer(t.TempDir(), bytes.NewReader(tarOf(t, bad)), mediaTypeOCILayer, failing); err == nil {
		t.Error("an xattr error other than not-supported was ignored")
	}
}

// TestApplyLayerInvalidIsTyped pins that a malformed or escaping layer is
// ErrLayerInvalid (the guest's layer_invalid code), so it is told apart from
// a full rootfs or another I/O failure.
func TestApplyLayerInvalidIsTyped(t *testing.T) {
	raw := tarOf(t, fileEnt("a", "a", 0o644))
	cases := map[string]struct {
		data      []byte
		mediaType string
	}{
		"media type":    {raw, "application/x-unknown"},
		"bad gzip":      {raw, mediaTypeOCILayerGzip},
		"truncated tar": {raw[:300], mediaTypeOCILayer},
		"escape":        {tarOf(t, fileEnt("../x", "x", 0o644)), mediaTypeOCILayer},
		"bad whiteout":  {tarOf(t, fileEnt(".wh.", "", 0o644)), mediaTypeOCILayer},
		"entry type":    {tarOf(t, ent{hdr: tar.Header{Typeflag: 'Z', Name: "z"}}), mediaTypeOCILayer},
		"root as file":  {tarOf(t, fileEnt(".", "x", 0o644)), mediaTypeOCILayer},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			outer := t.TempDir()
			root := filepath.Join(outer, "root")
			if err := os.Mkdir(root, 0o755); err != nil {
				t.Fatal(err)
			}
			err := ApplyLayer(root, bytes.NewReader(tc.data), tc.mediaType, &fakeFS{})
			if !errors.Is(err, ErrLayerInvalid) {
				t.Fatalf("err = %v, want ErrLayerInvalid", err)
			}
		})
	}
}
