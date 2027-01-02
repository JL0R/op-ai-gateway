// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package imagepack

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"encoding/json"
	"errors"
	"io"
	"io/fs"
	"maps"
	"op-ai-server-agent/internal/ociimage"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"
)

func testDescriptor() Descriptor {
	return Descriptor{
		Name: "agent-test",
		Config: ImageConfig{
			User: "node", WorkingDir: "/workspace",
			Entrypoint: []string{"/usr/local/bin/entrypoint.sh"},
			Env:        []string{"PATH=/usr/bin:/bin", "NODE_VERSION=24.24.0"},
		},
		Labels: map[string]string{VersionLabel: "1.2.3", "org.example.other": "x"},
	}
}

func writeFile(t *testing.T, root, name, body string, mode fs.FileMode) {
	t.Helper()
	p := filepath.Join(root, filepath.FromSlash(name))
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte(body), mode); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(p, mode); err != nil { // the umask must not decide the mode
		t.Fatal(err)
	}
}

// makeRootfs builds a small root filesystem: a file, directories, a
// symlink, a hard link, a log file and a Python cache.
func makeRootfs(t *testing.T) string {
	t.Helper()
	root := t.TempDir()
	for _, d := range []string{"a", "bin", "etc", "tmp", "var/log"} {
		if err := os.MkdirAll(filepath.Join(root, filepath.FromSlash(d)), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	writeFile(t, root, "a/keep.py", "print(1)\n", 0o644)
	writeFile(t, root, "a/__pycache__/b.pyc", "bytecode", 0o644)
	writeFile(t, root, "bin/tool", "#!/bin/sh\necho tool\n", 0o755)
	writeFile(t, root, "etc/hello", "hello\n", 0o644)
	writeFile(t, root, "var/log/x", "log line\n", 0o644)
	if err := os.Symlink("/bin/tool", filepath.Join(root, "bin", "link")); err != nil {
		t.Fatal(err)
	}
	if err := os.Link(filepath.Join(root, "bin", "tool"), filepath.Join(root, "bin", "tool-hard")); err != nil {
		t.Fatal(err)
	}
	return root
}

func packDir(t *testing.T, d Descriptor, in ...Input) (ociimage.Image, string) {
	t.Helper()
	out := filepath.Join(t.TempDir(), "out")
	img, err := Pack(t.Context(), d, in, out)
	if err != nil {
		t.Fatalf("Pack: %v", err)
	}
	return img, out
}

func blobPath(out, digest string) string {
	return filepath.Join(out, "blobs", "sha256", strings.TrimPrefix(digest, "sha256:"))
}

// readLayer returns the gzip header and the tar headers of a platform's
// layer, with the content of every regular file.
func readLayer(t *testing.T, out string, p ociimage.PlatformImage) (gzip.Header, []*tar.Header, map[string]string) {
	t.Helper()
	if len(p.Layers) != 1 {
		t.Fatalf("layers = %d, want 1", len(p.Layers))
	}
	f, err := os.Open(blobPath(out, p.Layers[0].Digest))
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	zr, err := gzip.NewReader(f)
	if err != nil {
		t.Fatal(err)
	}
	tr := tar.NewReader(zr)
	var hdrs []*tar.Header
	bodies := map[string]string{}
	for {
		h, err := tr.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			t.Fatal(err)
		}
		hdrs = append(hdrs, h)
		if h.Typeflag == tar.TypeReg {
			b, err := io.ReadAll(tr)
			if err != nil {
				t.Fatal(err)
			}
			bodies[h.Name] = string(b)
		}
	}
	return zr.Header, hdrs, bodies
}

func TestPackIsDeterministic(t *testing.T) {
	root := makeRootfs(t)
	d := testDescriptor()
	in := Input{Platform: "linux/amd64", RootfsDir: root}
	first, _ := packDir(t, d, in)
	second, _ := packDir(t, d, in)
	if first.IndexDigest != second.IndexDigest {
		t.Fatalf("two packs differ: %s vs %s", first.IndexDigest, second.IndexDigest)
	}

	// Touching every mtime changes nothing.
	later := time.Now().Add(time.Hour)
	err := filepath.WalkDir(root, func(p string, de fs.DirEntry, err error) error {
		if err != nil || de.Type()&fs.ModeSymlink != 0 {
			return err
		}
		return os.Chtimes(p, later, later)
	})
	if err != nil {
		t.Fatal(err)
	}
	if touched, _ := packDir(t, d, in); touched.IndexDigest != first.IndexDigest {
		t.Fatal("touching the mtimes changed the digest")
	}

	// Volatile paths do not count.
	writeFile(t, root, "var/log/y", "more log\n", 0o644)
	writeFile(t, root, "tmp/z", "scratch\n", 0o644)
	if volatileAdded, _ := packDir(t, d, in); volatileAdded.IndexDigest != first.IndexDigest {
		t.Fatal("files below volatile paths changed the digest")
	}

	// Content does.
	writeFile(t, root, "etc/hello", "hello, changed\n", 0o644)
	if changed, _ := packDir(t, d, in); changed.IndexDigest == first.IndexDigest {
		t.Fatal("a changed file kept the digest")
	}
}

func TestPackLayerEntries(t *testing.T) {
	root := makeRootfs(t)
	img, out := packDir(t, testDescriptor(), Input{Platform: "linux/amd64", RootfsDir: root})
	gz, hdrs, bodies := readLayer(t, out, img.Platforms[0])

	if gz.Name != "" || !gz.ModTime.IsZero() || gz.OS != 255 || gz.Comment != "" || gz.Extra != nil {
		t.Fatalf("gzip header = %+v, want empty name, zero mtime, OS 255", gz)
	}
	var names []string
	for _, h := range hdrs {
		names = append(names, h.Name)
	}
	want := []string{
		"a/", "a/keep.py", "bin/", "bin/link", "bin/tool", "bin/tool-hard",
		"etc/", "etc/hello", "tmp/", "var/", "var/log/",
	}
	if !slices.Equal(names, want) {
		t.Fatalf("layer entries =\n%q\nwant\n%q", names, want)
	}
	byName := map[string]*tar.Header{}
	for _, h := range hdrs {
		byName[h.Name] = h
		if h.ModTime.Unix() != Epoch || h.ModTime.Nanosecond() != 0 {
			t.Errorf("%s: mtime %v, want the epoch", h.Name, h.ModTime)
		}
		if !h.AccessTime.IsZero() || !h.ChangeTime.IsZero() {
			t.Errorf("%s: atime %v ctime %v, want none", h.Name, h.AccessTime, h.ChangeTime)
		}
		if h.Uname != "" || h.Gname != "" {
			t.Errorf("%s: uname %q gname %q, want empty", h.Name, h.Uname, h.Gname)
		}
		if len(h.PAXRecords) != 0 {
			t.Errorf("%s: PAX records %v, want none", h.Name, h.PAXRecords)
		}
	}
	if l := byName["bin/link"]; l.Typeflag != tar.TypeSymlink || l.Linkname != "/bin/tool" {
		t.Errorf("bin/link = type %q target %q, want a symlink to the raw /bin/tool", l.Typeflag, l.Linkname)
	}
	if h := byName["bin/tool"]; h.Typeflag != tar.TypeReg || h.Mode&0o777 != 0o755 || bodies["bin/tool"] != "#!/bin/sh\necho tool\n" {
		t.Errorf("bin/tool = type %q mode %o body %q", h.Typeflag, h.Mode, bodies["bin/tool"])
	}
	if h := byName["bin/tool-hard"]; h.Typeflag != tar.TypeLink || h.Linkname != "bin/tool" || h.Size != 0 {
		t.Errorf("bin/tool-hard = type %q link %q size %d, want a hard link to bin/tool", h.Typeflag, h.Linkname, h.Size)
	}
	if h := byName["etc/hello"]; h.Typeflag != tar.TypeReg || h.Mode&0o777 != 0o644 {
		t.Errorf("etc/hello = type %q mode %o", h.Typeflag, h.Mode)
	}
	if h := byName["a/"]; h.Typeflag != tar.TypeDir {
		t.Errorf("a/ = type %q, want a directory", h.Typeflag)
	}
}

func TestVolatilePaths(t *testing.T) {
	for name, want := range map[string]bool{
		"var/log":                          false,
		"var/log/x":                        true,
		"var/log/apt/history.log":          true,
		"var/cache/apt":                    true,
		"var/cache/apt/archives/x.deb":     true,
		"var/cache/aptitude":               false,
		"var/lib/apt/lists/lock":           true,
		"var/lib/apt/extended_states":      false,
		"var/cache/debconf/config.dat-old": true,
		"var/cache/debconf/config.dat":     false,
		"var/cache/ldconfig/aux-cache":     true,
		"var/cache/ldconfig":               false,
		"root/.npm":                        true,
		"root/.npm/_logs/x.log":            true,
		"root/.npmrc":                      false,
		"tmp":                              false,
		"tmp/z":                            true,
		"tmp/dir/z":                        true,
		"usr/lib/python3/__pycache__":      true,
		"usr/lib/python3/__pycache__/m.py": true,
		"__pycache__":                      true,
		"usr/lib/x.pyc":                    true,
		"usr/lib/x.py":                     false,
		"usr/lib/x.pyc.txt":                false,
	} {
		if got := volatile(name); got != want {
			t.Errorf("volatile(%q) = %v, want %v", name, got, want)
		}
	}
}

// rootfsTar is a tar as docker export writes it, with entries owned by
// uid 1000, out of order, with an xattr and a hard link whose target sorts
// after it.
func rootfsTar(t *testing.T) string {
	t.Helper()
	var buf bytes.Buffer
	tw := tar.NewWriter(&buf)
	add := func(h *tar.Header, body string) {
		h.Size = int64(len(body))
		if h.Typeflag != tar.TypeReg {
			h.Size = 0
		}
		h.ModTime = time.Now()
		h.Uname, h.Gname = "node", "node"
		if err := tw.WriteHeader(h); err != nil {
			t.Fatal(err)
		}
		if h.Typeflag == tar.TypeReg {
			if _, err := tw.Write([]byte(body)); err != nil {
				t.Fatal(err)
			}
		}
	}
	add(&tar.Header{Name: "./", Typeflag: tar.TypeDir, Mode: 0o755}, "")
	add(&tar.Header{Name: "./workspace/", Typeflag: tar.TypeDir, Mode: 0o755, Uid: 1000, Gid: 1000}, "")
	add(&tar.Header{
		Name: "./workspace/z", Typeflag: tar.TypeReg, Mode: 0o640, Uid: 1000, Gid: 1000,
		PAXRecords: map[string]string{"SCHILY.xattr.user.note": "x"},
	}, "zzz")
	add(&tar.Header{Name: "./workspace/a", Typeflag: tar.TypeLink, Linkname: "./workspace/z", Uid: 1000, Gid: 1000}, "")
	add(&tar.Header{Name: "./dev/null", Typeflag: tar.TypeChar, Mode: 0o666, Devmajor: 1, Devminor: 3}, "")
	add(&tar.Header{Name: "./tmp/", Typeflag: tar.TypeDir, Mode: 0o1777}, "")
	add(&tar.Header{Name: "./tmp/scratch", Typeflag: tar.TypeReg, Mode: 0o644}, "s")
	add(&tar.Header{Name: "./usr/bin/setuid", Typeflag: tar.TypeReg, Mode: 0o4755}, "bin")
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	p := filepath.Join(t.TempDir(), "rootfs.tar")
	if err := os.WriteFile(p, buf.Bytes(), 0o644); err != nil {
		t.Fatal(err)
	}
	return p
}

func TestPackOwnershipFromTar(t *testing.T) {
	img, out := packDir(t, testDescriptor(), Input{Platform: "linux/amd64", RootfsTar: rootfsTar(t)})
	_, hdrs, bodies := readLayer(t, out, img.Platforms[0])
	byName := map[string]*tar.Header{}
	var names []string
	for _, h := range hdrs {
		byName[h.Name] = h
		names = append(names, h.Name)
	}
	if want := []string{"tmp/", "usr/bin/setuid", "workspace/", "workspace/a", "workspace/z"}; !slices.Equal(names, want) {
		t.Fatalf("layer entries = %q, want %q (root, device and volatile entries dropped)", names, want)
	}
	for _, n := range []string{"workspace/", "workspace/a", "workspace/z"} {
		if h := byName[n]; h.Uid != 1000 || h.Gid != 1000 || h.Uname != "" || h.Gname != "" {
			t.Errorf("%s: uid %d gid %d uname %q gname %q, want 1000/1000 and no names", n, h.Uid, h.Gid, h.Uname, h.Gname)
		}
	}
	// The first path of the inode in sorted order carries the content.
	if h := byName["workspace/a"]; h.Typeflag != tar.TypeReg || bodies["workspace/a"] != "zzz" || h.Mode != 0o640 {
		t.Errorf("workspace/a = type %q mode %o body %q, want the file", h.Typeflag, h.Mode, bodies["workspace/a"])
	}
	if h := byName["workspace/z"]; h.Typeflag != tar.TypeLink || h.Linkname != "workspace/a" {
		t.Errorf("workspace/z = type %q link %q, want a hard link to workspace/a", h.Typeflag, h.Linkname)
	}
	for _, h := range hdrs {
		if len(h.PAXRecords) != 0 {
			t.Errorf("%s kept PAX records %v", h.Name, h.PAXRecords)
		}
	}
	if h := byName["usr/bin/setuid"]; h.Mode != 0o4755 {
		t.Errorf("usr/bin/setuid mode %o, want 4755", h.Mode)
	}
	if h := byName["tmp/"]; h.Mode != 0o1777 {
		t.Errorf("tmp/ mode %o, want 1777", h.Mode)
	}
}

func TestPackConfigHasNoVolatileMetadata(t *testing.T) {
	d := testDescriptor()
	img, out := packDir(t, d, Input{Platform: "linux/amd64", RootfsDir: makeRootfs(t)})
	p := img.Platforms[0]
	raw, err := os.ReadFile(blobPath(out, p.Config.Digest))
	if err != nil {
		t.Fatal(err)
	}
	var cfg map[string]json.RawMessage
	if err := json.Unmarshal(raw, &cfg); err != nil {
		t.Fatal(err)
	}
	for _, k := range []string{"created", "history", "author", "comment"} {
		if _, ok := cfg[k]; ok {
			t.Errorf("config has %q: %s", k, raw)
		}
	}
	var doc struct {
		OS           string `json:"os"`
		Architecture string `json:"architecture"`
		Config       struct {
			ImageConfig
			Labels map[string]string `json:"Labels"`
		} `json:"config"`
		RootFS struct {
			Type    string   `json:"type"`
			DiffIDs []string `json:"diff_ids"`
		} `json:"rootfs"`
	}
	if err := json.Unmarshal(raw, &doc); err != nil {
		t.Fatal(err)
	}
	if !maps.Equal(doc.Config.Labels, d.Labels) || !maps.Equal(p.Labels, d.Labels) {
		t.Errorf("labels = %v (parsed %v), want %v", doc.Config.Labels, p.Labels, d.Labels)
	}
	if doc.OS != "linux" || doc.Architecture != "amd64" {
		t.Errorf("platform = %s/%s", doc.OS, doc.Architecture)
	}
	c := doc.Config.ImageConfig
	if c.User != d.Config.User || c.WorkingDir != d.Config.WorkingDir ||
		!slices.Equal(c.Entrypoint, d.Config.Entrypoint) || !slices.Equal(c.Env, d.Config.Env) || c.Cmd != nil {
		t.Errorf("config = %+v, want %+v", c, d.Config)
	}
	if doc.RootFS.Type != "layers" || len(doc.RootFS.DiffIDs) != 1 || !strings.HasPrefix(doc.RootFS.DiffIDs[0], "sha256:") {
		t.Errorf("rootfs = %+v", doc.RootFS)
	}
	if p.Created != "" {
		t.Errorf("created = %q", p.Created)
	}
	// Nothing in the layout carries a time.
	err = filepath.WalkDir(out, func(path string, de fs.DirEntry, err error) error {
		if err != nil || de.IsDir() || path == blobPath(out, p.Layers[0].Digest) {
			return err
		}
		b, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		if regexp.MustCompile(`20[0-9]{2}-[0-9]{2}-[0-9]{2}`).Match(b) {
			t.Errorf("%s holds a date: %s", filepath.Base(path), b)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
}

// tarDir writes dir as a tar, sorted, the way an operator would archive a
// layout.
func tarDir(t *testing.T, dir string) []byte {
	t.Helper()
	var buf bytes.Buffer
	tw := tar.NewWriter(&buf)
	err := filepath.WalkDir(dir, func(p string, de fs.DirEntry, err error) error {
		if err != nil || p == dir {
			return err
		}
		rel, _ := filepath.Rel(dir, p)
		rel = filepath.ToSlash(rel)
		if de.IsDir() {
			return tw.WriteHeader(&tar.Header{Name: rel + "/", Typeflag: tar.TypeDir, Mode: 0o755})
		}
		b, err := os.ReadFile(p)
		if err != nil {
			return err
		}
		if err := tw.WriteHeader(&tar.Header{Name: rel, Typeflag: tar.TypeReg, Mode: 0o644, Size: int64(len(b))}); err != nil {
			return err
		}
		_, err = tw.Write(b)
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func TestPackOutputReadsBackCanonical(t *testing.T) {
	img, out := packDir(t, testDescriptor(),
		Input{Platform: "linux/amd64", RootfsDir: makeRootfs(t)},
		Input{Platform: "linux/arm64", RootfsTar: rootfsTar(t)})
	dst, err := os.OpenRoot(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer dst.Close()
	back, err := ociimage.ReadArchive(t.Context(), bytes.NewReader(tarDir(t, out)), dst, "img", ociimage.DefaultLimits)
	if err != nil {
		t.Fatalf("ReadArchive: %v", err)
	}
	if back.IndexDigest != img.IndexDigest || back.IndexSize != img.IndexSize {
		t.Fatalf("read back %s (%d), packed %s (%d)", back.IndexDigest, back.IndexSize, img.IndexDigest, img.IndexSize)
	}
	// The layout itself holds exactly the canonical files.
	entries, err := os.ReadDir(out)
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, e := range entries {
		names = append(names, e.Name())
	}
	if !slices.Equal(names, []string{"blobs", "index.json", "oci-layout"}) {
		t.Fatalf("layout holds %q", names)
	}
}

func TestPackTwoPlatforms(t *testing.T) {
	root := makeRootfs(t)
	img, out := packDir(t, testDescriptor(),
		Input{Platform: "linux/arm64/v8", RootfsDir: root},
		Input{Platform: "linux/amd64", RootfsDir: root})
	if len(img.Platforms) != 2 {
		t.Fatalf("platforms = %d, want 2", len(img.Platforms))
	}
	got := []ociimage.Platform{img.Platforms[0].Platform, img.Platforms[1].Platform}
	want := []ociimage.Platform{{OS: "linux", Architecture: "amd64"}, {OS: "linux", Architecture: "arm64"}}
	if !slices.Equal(got, want) {
		t.Fatalf("platforms = %+v, want %+v", got, want)
	}
	raw, err := os.ReadFile(blobPath(out, img.Platforms[1].Config.Digest))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(raw), `"architecture":"arm64"`) || strings.Contains(string(raw), "variant") {
		t.Errorf("arm64 config = %s", raw)
	}
	// The same rootfs gives the same layer on both platforms.
	if img.Platforms[0].Layers[0].Digest != img.Platforms[1].Layers[0].Digest {
		t.Error("one rootfs gave two layers")
	}
	// Input order does not matter.
	again, _ := packDir(t, testDescriptor(),
		Input{Platform: "linux/amd64", RootfsDir: root},
		Input{Platform: "linux/arm64", RootfsDir: root})
	if again.IndexDigest != img.IndexDigest {
		t.Error("the input order changed the digest")
	}
}

func TestPackRefusesBadInput(t *testing.T) {
	root := makeRootfs(t)
	d := testDescriptor()
	for name, tc := range map[string]struct {
		d       Descriptor
		in      []Input
		missing bool
	}{
		"no input":           {d: d},
		"bad platform":       {d: d, in: []Input{{Platform: "linux/386", RootfsDir: root}}},
		"duplicate platform": {d: d, in: []Input{{Platform: "linux/arm64", RootfsDir: root}, {Platform: "linux/arm64/v8", RootfsDir: root}}},
		"both sources":       {d: d, in: []Input{{Platform: "linux/amd64", RootfsDir: root, RootfsTar: root}}},
		"no source":          {d: d, in: []Input{{Platform: "linux/amd64"}}},
		"bad name":           {d: Descriptor{Name: "Agent/Codex"}, in: []Input{{Platform: "linux/amd64", RootfsDir: root}}},
		"missing dir":        {d: d, in: []Input{{Platform: "linux/amd64", RootfsDir: filepath.Join(root, "nope")}}, missing: true},
		"missing tar":        {d: d, in: []Input{{Platform: "linux/amd64", RootfsTar: filepath.Join(root, "nope.tar")}}, missing: true},
		"not a tar":          {d: d, in: []Input{{Platform: "linux/amd64", RootfsTar: filepath.Join(root, "etc", "hello")}}},
	} {
		t.Run(name, func(t *testing.T) {
			out := filepath.Join(t.TempDir(), "out")
			_, err := Pack(t.Context(), tc.d, tc.in, out)
			if err == nil {
				t.Fatal("Pack accepted it")
			}
			if errors.Is(err, ErrRootfsMissing) != tc.missing {
				t.Errorf("err = %v, rootfs missing want %v", err, tc.missing)
			}
			if _, serr := os.Stat(out); !errors.Is(serr, fs.ErrNotExist) {
				t.Errorf("a failed pack left the out dir behind: %v", serr)
			}
		})
	}
}

func TestPackRefusesNonEmptyOut(t *testing.T) {
	out := t.TempDir()
	writeFile(t, out, "stale", "x", 0o644)
	if _, err := Pack(t.Context(), testDescriptor(), []Input{{Platform: "linux/amd64", RootfsDir: makeRootfs(t)}}, out); err == nil {
		t.Fatal("Pack wrote into a non-empty dir")
	}
	if _, err := os.Stat(filepath.Join(out, "stale")); err != nil {
		t.Fatalf("a refused pack touched the dir: %v", err)
	}
}

func TestEntryOf(t *testing.T) {
	d := testDescriptor()
	img, out := packDir(t, d, Input{Platform: "linux/amd64", RootfsDir: makeRootfs(t)})
	e := EntryOf(d, img, out)
	if e.Name != d.Name || e.VersionLabel != "1.2.3" || e.IndexDigest != img.IndexDigest || e.IndexSize != img.IndexSize ||
		e.Dir != "out" || e.Error != "" {
		t.Fatalf("entry = %+v", e)
	}
	p := img.Platforms[0]
	if want := []ManifestPlatform{{
		Platform: "linux/amd64", ManifestDigest: p.Manifest.Digest, ConfigDigest: p.Config.Digest, Bytes: p.Bytes(),
	}}; !slices.Equal(e.Platforms, want) {
		t.Fatalf("platforms = %+v, want %+v", e.Platforms, want)
	}
	raw, err := json.Marshal(e.Platforms[0])
	if err != nil {
		t.Fatal(err)
	}
	for _, k := range []string{`"platform":`, `"manifest_digest":`, `"config_digest":`, `"bytes":`} {
		if !strings.Contains(string(raw), k) {
			t.Errorf("platform JSON %s lacks %s", raw, k)
		}
	}
	if got := ErrorEntry("x", ErrRootfsMissing); !reflect.DeepEqual(got, ManifestEntry{Name: "x", Error: CodeRootfsMissing}) {
		t.Errorf("ErrorEntry(missing) = %+v", got)
	}
	if got := ErrorEntry("x", errors.New("boom")); !reflect.DeepEqual(got, ManifestEntry{Name: "x", Error: CodePackFailed}) {
		t.Errorf("ErrorEntry(other) = %+v", got)
	}
}

// dockerfileValue returns the first group of the last match of re in the
// Dockerfile.
func dockerfileValue(t *testing.T, dockerfile []byte, re string) string {
	t.Helper()
	m := regexp.MustCompile(re).FindAllSubmatch(dockerfile, -1)
	if len(m) == 0 {
		t.Fatalf("the Dockerfile has no match for %s", re)
	}
	return string(m[len(m)-1][1])
}

func TestDescriptorMatchesDockerfile(t *testing.T) {
	dir := filepath.Join("..", "..", "..", "images", "agent-codex")
	dockerfile, err := os.ReadFile(filepath.Join(dir, "Dockerfile"))
	if err != nil {
		t.Fatal(err)
	}
	d, err := ReadDescriptor(filepath.Join(dir, "image.json"))
	if err != nil {
		t.Fatal(err)
	}
	if d.Name != "agent-codex" {
		t.Errorf("name = %q", d.Name)
	}
	if want := dockerfileValue(t, dockerfile, `(?m)^ARG CODEX_ACP_VERSION=(\S+)$`); d.Labels[VersionLabel] != want {
		t.Errorf("label %s = %q, want the Dockerfile's CODEX_ACP_VERSION %q", VersionLabel, d.Labels[VersionLabel], want)
	}
	env := map[string]string{}
	for _, kv := range d.Config.Env {
		k, v, _ := strings.Cut(kv, "=")
		env[k] = v
	}
	wantEnv := map[string]string{
		"PATH":         "/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin",
		"NODE_VERSION": dockerfileValue(t, dockerfile, `(?m)^FROM node:([0-9.]+)-slim@`),
		"CODEX_PATH":   dockerfileValue(t, dockerfile, `(?m)^ENV CODEX_PATH=(\S+)$`),
	}
	for k, v := range wantEnv {
		if env[k] != v {
			t.Errorf("Env %s = %q, want %q", k, env[k], v)
		}
	}
	user := dockerfileValue(t, dockerfile, `(?m)^USER (\S+)$`)
	workdir := dockerfileValue(t, dockerfile, `(?m)^WORKDIR (\S+)$`)
	var entrypoint []string
	if err := json.Unmarshal([]byte(dockerfileValue(t, dockerfile, `(?m)^ENTRYPOINT (\[.*\])$`)), &entrypoint); err != nil {
		t.Fatal(err)
	}
	if d.Config.User != user || d.Config.User != "node" {
		t.Errorf("User = %q, Dockerfile %q", d.Config.User, user)
	}
	if d.Config.WorkingDir != workdir || d.Config.WorkingDir != "/workspace" {
		t.Errorf("WorkingDir = %q, Dockerfile %q", d.Config.WorkingDir, workdir)
	}
	if !slices.Equal(d.Config.Entrypoint, entrypoint) || !slices.Equal(d.Config.Entrypoint, []string{"/usr/local/bin/entrypoint.sh"}) {
		t.Errorf("Entrypoint = %q, Dockerfile %q", d.Config.Entrypoint, entrypoint)
	}
	if d.Config.Cmd != nil {
		t.Errorf("Cmd = %q; an ENTRYPOINT in the last stage clears the base image's CMD", d.Config.Cmd)
	}
}
