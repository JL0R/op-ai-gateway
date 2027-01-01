package ociimage

import (
	"archive/tar"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"math"
	"op-ai-server-agent/internal/ociimage/ocitest"
	"os"
	"reflect"
	"slices"
	"strings"
	"syscall"
	"testing"
)

func newRoot(t *testing.T) *os.Root {
	t.Helper()
	r, err := os.OpenRoot(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = r.Close() })
	return r
}

// files lists the regular files below dir, relative to dir.
func files(t *testing.T, r *os.Root, dir string) []string {
	t.Helper()
	var out []string
	err := fs.WalkDir(r.FS(), dir, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			if errors.Is(err, fs.ErrNotExist) {
				return nil
			}
			return err
		}
		if !d.IsDir() {
			out = append(out, strings.TrimPrefix(p, dir+"/"))
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	slices.Sort(out)
	return out
}

func read(t *testing.T, tarBytes []byte, lim Limits) (Image, *os.Root, error) {
	t.Helper()
	r := newRoot(t)
	img, err := ReadArchive(context.Background(), bytes.NewReader(tarBytes), r, "layout", lim)
	return img, r, err
}

func wantCode(t *testing.T, err error, code string) {
	t.Helper()
	var ie *ImageError
	if !errors.As(err, &ie) || ie.Code != code {
		t.Fatalf("err = %v, want code %s", err, code)
	}
}

func platformNames(img Image) []string {
	var out []string
	for _, p := range img.Platforms {
		out = append(out, p.Platform.String())
	}
	return out
}

func TestReadArchiveSinglePlatformBuildxShape(t *testing.T) {
	f := ocitest.Image(t, "linux/amd64")
	img, r, err := read(t, f.BuildxTar(), DefaultLimits)
	if err != nil {
		t.Fatal(err)
	}
	if got := platformNames(img); !reflect.DeepEqual(got, []string{"linux/amd64"}) {
		t.Fatalf("platforms = %v", got)
	}
	raw, digest := CanonicalIndex(img.Platforms)
	if img.IndexDigest != digest || img.IndexSize != int64(len(raw)) {
		t.Fatalf("index = %s/%d, want %s/%d", img.IndexDigest, img.IndexSize, digest, len(raw))
	}
	p := f.Platforms[0]
	want := []string{
		"blobs/sha256/" + strings.TrimPrefix(digest, "sha256:"),
		"blobs/sha256/" + p.ManifestHex, "blobs/sha256/" + p.ConfigHex, "blobs/sha256/" + p.LayerHex,
		"index.json", "oci-layout",
	}
	slices.Sort(want)
	if got := files(t, r, "layout"); !reflect.DeepEqual(got, want) {
		t.Fatalf("files = %v, want %v", got, want)
	}
	idx, err := r.ReadFile("layout/index.json")
	if err != nil || string(idx) != string(LayoutIndexJSON(digest, int64(len(raw)))) {
		t.Fatalf("index.json = %s, %v", idx, err)
	}
	if got := img.Platforms[0]; got.Labels["org.opencontainers.image.title"] != "fixture" || got.Created != "2026-01-01T00:00:00Z" {
		t.Fatalf("labels/created = %v %q", got.Labels, got.Created)
	}
}

func TestReadArchiveMultiPlatform(t *testing.T) {
	f := ocitest.Image(t, "linux/arm64/v8", "linux/amd64")
	img, _, err := read(t, f.BuildxTar(), DefaultLimits)
	if err != nil {
		t.Fatal(err)
	}
	if got := platformNames(img); !reflect.DeepEqual(got, []string{"linux/amd64", "linux/arm64"}) {
		t.Fatalf("platforms = %v", got)
	}
	if img.Platforms[1].Platform.Variant != "" {
		t.Fatalf("variant = %q", img.Platforms[1].Platform.Variant)
	}
}

func TestReadArchiveContainerdSaveSkipsIncomplete(t *testing.T) {
	f := ocitest.Image(t, "linux/amd64", "linux/arm64")
	img, r, err := read(t, f.ContainerdSaveTar("linux/arm64"), DefaultLimits)
	if err != nil {
		t.Fatal(err)
	}
	if got := platformNames(img); !reflect.DeepEqual(got, []string{"linux/amd64"}) {
		t.Fatalf("platforms = %v", got)
	}
	arm := f.Platforms[1]
	for _, h := range []string{arm.ConfigHex, arm.ManifestHex} {
		if _, err := r.Stat("layout/blobs/sha256/" + h); err == nil {
			t.Fatalf("blob %s of the skipped platform was kept", h)
		}
	}
	// index.json, oci-layout, the canonical index and the amd64 manifest, config and layer.
	if got := files(t, r, "layout"); len(got) != 6 {
		t.Fatalf("files = %v", got)
	}
}

func TestReadArchiveDockerSaveClassic(t *testing.T) {
	f := ocitest.Image(t, "linux/amd64")
	img, _, err := read(t, f.DockerSaveClassicTar(), DefaultLimits)
	if err != nil {
		t.Fatal(err)
	}
	if got := platformNames(img); !reflect.DeepEqual(got, []string{"linux/amd64"}) {
		t.Fatalf("platforms = %v", got)
	}
}

func TestReadArchiveRefusals(t *testing.T) {
	amd := ocitest.Image(t, "linux/amd64")
	entries := func() []ocitest.Entry { return amd.BuildxEntries() }
	with := func(extra ...ocitest.Entry) []byte { return ocitest.Tar(t, append(entries(), extra...)...) }
	small := Limits{MaxBlobs: 512, MaxTotalBytes: 10, MaxDocBytes: 4 << 20}
	manyBlobs := Limits{MaxBlobs: 2, MaxTotalBytes: 1 << 30, MaxDocBytes: 4 << 20}

	badBlob := entries()
	badBlob[len(badBlob)-1].Body = []byte("tampered")

	noIndex := slices.DeleteFunc(entries(), func(e ocitest.Entry) bool { return e.Name == "index.json" })

	whole := ocitest.Tar(t, entries()...)

	cases := []struct {
		name string
		tar  []byte
		lim  Limits
		code string
	}{
		{"dotdot", with(ocitest.Entry{Name: "../x", Body: []byte("x")}), DefaultLimits, CodeUnexpectedEntry},
		{"absolute", with(ocitest.Entry{Name: "/abs", Body: []byte("x")}), DefaultLimits, CodeUnexpectedEntry},
		{"unknown name", with(ocitest.Entry{Name: "extra.txt", Body: []byte("x")}), DefaultLimits, CodeUnexpectedEntry},
		{"symlink", with(ocitest.Entry{Name: "blobs/sha256/link", Type: tar.TypeSymlink, Linkname: "/etc/passwd"}), DefaultLimits, CodeUnexpectedEntry},
		{"hard link", with(ocitest.Entry{Name: "blobs/sha256/hard", Type: tar.TypeLink, Linkname: "index.json"}), DefaultLimits, CodeUnexpectedEntry},
		{"duplicate index.json", with(ocitest.Entry{Name: "index.json", Body: []byte("{}")}), DefaultLimits, CodeUnexpectedEntry},
		{"blob not named by digest", ocitest.Tar(t, badBlob...), DefaultLimits, CodeDigestMismatch},
		{"missing index.json", ocitest.Tar(t, noIndex...), DefaultLimits, CodeManifestInvalid},
		{"foreign layer", ocitest.Tar(t, amd.WithManifest(0, func(m map[string]any) {
			m["layers"].([]any)[0].(map[string]any)["urls"] = []any{"http://example.invalid/x"}
		}).BuildxEntries()...), DefaultLimits, CodeForeignLayer},
		{"unknown layer media type", ocitest.Tar(t, amd.WithManifest(0, func(m map[string]any) {
			m["layers"].([]any)[0].(map[string]any)["mediaType"] = "application/x-evil"
		}).BuildxEntries()...), DefaultLimits, CodeMediaType},
		{"zstd layer", ocitest.Tar(t, amd.WithManifest(0, func(m map[string]any) {
			m["layers"].([]any)[0].(map[string]any)["mediaType"] = "application/vnd.oci.image.layer.v1.tar+zstd"
		}).BuildxEntries()...), DefaultLimits, CodeMediaType},
		{"only windows", ocitest.Image(t, "windows/amd64").BuildxTar(), DefaultLimits, CodeNoPlatform},
		{"duplicate platform", ocitest.Image(t, "linux/amd64", "linux/amd64").BuildxTar(), DefaultLimits, CodePlatformDuplicate},
		{"too many blobs", whole, manyBlobs, CodeTooManyBlobs},
		{"too large", whole, small, CodeTooLarge},
		{"truncated", whole[:len(whole)/2+100], DefaultLimits, CodeArchiveCorrupt},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			_, r, err := read(t, c.tar, c.lim)
			wantCode(t, err, c.code)
			if got := files(t, r, "."); len(got) != 0 {
				t.Fatalf("left behind: %v", got)
			}
			if _, err := r.Stat("layout"); err == nil {
				t.Fatal("layout dir left behind")
			}
		})
	}
}

func TestReadArchiveKeepsAnExistingDirAndEmptiesIt(t *testing.T) {
	r := newRoot(t)
	if err := r.Mkdir("layout", 0o755); err != nil {
		t.Fatal(err)
	}
	bad := ocitest.Tar(t, ocitest.Entry{Name: "nope", Body: []byte("x")})
	_, err := ReadArchive(context.Background(), bytes.NewReader(bad), r, "layout", DefaultLimits)
	wantCode(t, err, CodeUnexpectedEntry)
	if _, err := r.Stat("layout"); err != nil {
		t.Fatalf("existing dir removed: %v", err)
	}
	if got := files(t, r, "layout"); len(got) != 0 {
		t.Fatalf("left behind: %v", got)
	}
}

func TestReadArchiveCancelled(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	r := newRoot(t)
	_, err := ReadArchive(ctx, bytes.NewReader(ocitest.Image(t, "linux/amd64").BuildxTar()), r, "layout", DefaultLimits)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("err = %v", err)
	}
	if got := files(t, r, "."); len(got) != 0 {
		t.Fatalf("left behind: %v", got)
	}
}

func TestReadArchiveCanonicalIndexIndependentOfInput(t *testing.T) {
	f := ocitest.Image(t, "linux/amd64", "linux/arm64")
	a, _, err := read(t, f.BuildxTar(), DefaultLimits)
	if err != nil {
		t.Fatal(err)
	}
	b, _, err := read(t, f.ContainerdSaveTar(), DefaultLimits)
	if err != nil {
		t.Fatal(err)
	}
	if a.IndexDigest != b.IndexDigest {
		t.Fatalf("%s != %s", a.IndexDigest, b.IndexDigest)
	}
}

func TestOpenLayoutVerifies(t *testing.T) {
	f := ocitest.Image(t, "linux/amd64", "linux/arm64/v8")
	img, r, err := read(t, f.BuildxTar(), DefaultLimits)
	if err != nil {
		t.Fatal(err)
	}
	got, err := OpenLayout(context.Background(), r, "layout", DefaultLimits)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(got, img) {
		t.Fatalf("OpenLayout = %+v\nReadArchive = %+v", got, img)
	}
	layer := "layout/blobs/sha256/" + f.Platforms[0].LayerHex
	b, err := r.ReadFile(layer)
	if err != nil {
		t.Fatal(err)
	}
	b[0] ^= 0xff
	if err := r.WriteFile(layer, b, 0o644); err != nil {
		t.Fatal(err)
	}
	_, err = OpenLayout(context.Background(), r, "layout", DefaultLimits)
	wantCode(t, err, CodeDigestMismatch)
}

func TestOpenLayoutRefusals(t *testing.T) {
	f := ocitest.Image(t, "linux/amd64")
	setup := func(t *testing.T) *os.Root {
		_, r, err := read(t, f.BuildxTar(), DefaultLimits)
		if err != nil {
			t.Fatal(err)
		}
		return r
	}
	t.Run("missing blob", func(t *testing.T) {
		r := setup(t)
		if err := r.Remove("layout/blobs/sha256/" + f.Platforms[0].LayerHex); err != nil {
			t.Fatal(err)
		}
		_, err := OpenLayout(context.Background(), r, "layout", DefaultLimits)
		wantCode(t, err, CodeBlobMissing)
	})
	t.Run("extra blob", func(t *testing.T) {
		r := setup(t)
		if err := r.WriteFile("layout/blobs/sha256/"+ocitest.Hex([]byte("x")), []byte("x"), 0o644); err != nil {
			t.Fatal(err)
		}
		_, err := OpenLayout(context.Background(), r, "layout", DefaultLimits)
		wantCode(t, err, CodeUnexpectedEntry)
	})
	t.Run("no layout", func(t *testing.T) {
		_, err := OpenLayout(context.Background(), newRoot(t), "layout", DefaultLimits)
		wantCode(t, err, CodeManifestInvalid)
	})
}

// withIndex returns the buildx entries of f with index.json replaced.
func withIndex(t *testing.T, f ocitest.Fixture, index any) []ocitest.Entry {
	t.Helper()
	b, err := json.Marshal(index)
	if err != nil {
		t.Fatal(err)
	}
	es := f.BuildxEntries()
	for i := range es {
		if es[i].Name == "index.json" {
			es[i].Body = b
		}
	}
	return es
}

func idxDoc(manifests ...any) map[string]any {
	return map[string]any{"schemaVersion": 2, "mediaType": "application/vnd.oci.image.index.v1+json", "manifests": manifests}
}

func descOf(mt string, b []byte, extra map[string]any) map[string]any {
	d := map[string]any{"mediaType": mt, "digest": "sha256:" + ocitest.Hex(b), "size": len(b)}
	for k, v := range extra {
		d[k] = v
	}
	return d
}

const (
	mtIdx = "application/vnd.oci.image.index.v1+json"
	mtMan = "application/vnd.oci.image.manifest.v1+json"
)

func platformJSON(os, arch string) map[string]any {
	return map[string]any{"platform": map[string]any{"os": os, "architecture": arch}}
}

// rawHeader hand-crafts a ustar header block.
func rawHeader(name string, typ byte, size int64) []byte {
	b := make([]byte, 512)
	copy(b, name)
	copy(b[100:], "0000644\x00")
	copy(b[108:], "0000000\x00")
	copy(b[116:], "0000000\x00")
	copy(b[124:], fmt.Sprintf("%011o\x00", size))
	copy(b[136:], "00000000000\x00")
	copy(b[148:], "        ")
	b[156] = typ
	copy(b[257:], "ustar\x0000")
	sum := 0
	for _, c := range b {
		sum += int(c)
	}
	copy(b[148:], fmt.Sprintf("%06o\x00 ", sum))
	return b
}

func pad512(b []byte) []byte {
	if r := len(b) % 512; r != 0 {
		b = append(b, make([]byte, 512-r)...)
	}
	return b
}

func TestReadArchiveHugePAXSizeIsRefused(t *testing.T) {
	var buf bytes.Buffer
	tw := tar.NewWriter(&buf)
	small := []byte("x")
	if err := tw.WriteHeader(&tar.Header{Name: "blobs/sha256/" + ocitest.Hex(small), Typeflag: tar.TypeReg, Mode: 0o644, Size: 1}); err != nil {
		t.Fatal(err)
	}
	_, _ = tw.Write(small)
	if err := tw.Flush(); err != nil {
		t.Fatal(err)
	}
	rec := fmt.Sprintf("28 size=%d\n", int64(math.MaxInt64))
	buf.Write(rawHeader("pax", tar.TypeXHeader, int64(len(rec))))
	buf.Write(pad512([]byte(rec)))
	buf.Write(rawHeader("blobs/sha256/"+ocitest.Hex([]byte("y")), tar.TypeReg, 0))
	buf.Write(bytes.Repeat([]byte("z"), 4096))
	_, r, err := read(t, buf.Bytes(), DefaultLimits)
	wantCode(t, err, CodeTooLarge)
	if got := files(t, r, "."); len(got) != 0 {
		t.Fatalf("left behind: %v", got)
	}
}

func TestReadArchiveIgnoresGlobalHeaderAndRootDir(t *testing.T) {
	f := ocitest.Image(t, "linux/amd64")
	es := append([]ocitest.Entry{
		{Name: "pax_global_header", Type: tar.TypeXGlobalHeader},
		{Name: "./", Type: tar.TypeDir},
		{Name: ".", Type: tar.TypeDir},
	}, f.BuildxEntries()...)
	img, _, err := read(t, ocitest.Tar(t, es...), DefaultLimits)
	if err != nil {
		t.Fatal(err)
	}
	if got := platformNames(img); !reflect.DeepEqual(got, []string{"linux/amd64"}) {
		t.Fatalf("platforms = %v", got)
	}
}

func TestReadArchiveIndexStructureRefusals(t *testing.T) {
	f := ocitest.Image(t, "linux/amd64")
	p := f.Platforms[0]
	man := f.Blobs[p.ManifestHex]
	t.Run("nested index in nested index", func(t *testing.T) {
		inner := mustJSON(t, idxDoc(descOf(mtIdx, []byte("whatever"), nil)))
		g := f
		g.Blobs = map[string][]byte{}
		for k, v := range f.Blobs {
			g.Blobs[k] = v
		}
		g.Blobs[ocitest.Hex(inner)] = inner
		es := withIndex(t, g, idxDoc(descOf(mtIdx, inner, nil)))
		_, _, err := read(t, ocitest.Tar(t, es...), DefaultLimits)
		wantCode(t, err, CodeManifestInvalid)
	})
	t.Run("nested index blob absent", func(t *testing.T) {
		es := withIndex(t, f, idxDoc(descOf(mtIdx, []byte("not in the archive"), nil)))
		_, _, err := read(t, ocitest.Tar(t, es...), DefaultLimits)
		wantCode(t, err, CodeBlobMissing)
	})
	t.Run("index.json over MaxDocBytes", func(t *testing.T) {
		lim := DefaultLimits
		lim.MaxDocBytes = 20
		_, _, err := read(t, f.BuildxTar(), lim)
		wantCode(t, err, CodeTooLarge)
	})
	t.Run("unknown platform is skipped", func(t *testing.T) {
		es := withIndex(t, f, idxDoc(
			descOf(mtMan, man, platformJSON("linux", "amd64")),
			descOf(mtMan, man, platformJSON("unknown", "unknown")),
		))
		img, _, err := read(t, ocitest.Tar(t, es...), DefaultLimits)
		if err != nil {
			t.Fatal(err)
		}
		if got := platformNames(img); !reflect.DeepEqual(got, []string{"linux/amd64"}) {
			t.Fatalf("platforms = %v", got)
		}
	})
	t.Run("descriptor platform differs from config", func(t *testing.T) {
		es := withIndex(t, f, idxDoc(descOf(mtMan, man, platformJSON("linux", "arm64"))))
		_, _, err := read(t, ocitest.Tar(t, es...), DefaultLimits)
		wantCode(t, err, CodeManifestInvalid)
	})
}

func mustJSON(t *testing.T, v any) []byte {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

// cancelAfter cancels once n bytes have been read.
type cancelAfter struct {
	r      io.Reader
	n      int
	cancel context.CancelFunc
}

func (c *cancelAfter) Read(p []byte) (int, error) {
	n, err := c.r.Read(p)
	c.n -= n
	if c.n <= 0 {
		c.cancel()
	}
	return n, err
}

func TestReadArchiveCancelledMidStream(t *testing.T) {
	data := ocitest.Image(t, "linux/amd64", "linux/arm64").BuildxTar()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	r := newRoot(t)
	_, err := ReadArchive(ctx, &cancelAfter{r: bytes.NewReader(data), n: len(data) / 2, cancel: cancel}, r, "layout", DefaultLimits)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("err = %v", err)
	}
	if got := files(t, r, "."); len(got) != 0 {
		t.Fatalf("left behind: %v", got)
	}
}

func TestReadArchiveRefusesANonEmptyDir(t *testing.T) {
	r := newRoot(t)
	if err := r.MkdirAll("layout", 0o755); err != nil {
		t.Fatal(err)
	}
	if err := r.WriteFile("layout/keep", []byte("mine"), 0o644); err != nil {
		t.Fatal(err)
	}
	_, err := ReadArchive(context.Background(), bytes.NewReader(ocitest.Image(t, "linux/amd64").BuildxTar()), r, "layout", DefaultLimits)
	var ie *ImageError
	if err == nil || errors.As(err, &ie) {
		t.Fatalf("err = %v, want a plain error", err)
	}
	if b, err := r.ReadFile("layout/keep"); err != nil || string(b) != "mine" {
		t.Fatalf("existing content touched: %q %v", b, err)
	}
}

func TestOpenLayoutRefusesOtherBlobDirs(t *testing.T) {
	f := ocitest.Image(t, "linux/amd64")
	for _, name := range []string{"blobs/sha512", "blobs/junk"} {
		t.Run(name, func(t *testing.T) {
			_, r, err := read(t, f.BuildxTar(), DefaultLimits)
			if err != nil {
				t.Fatal(err)
			}
			if name == "blobs/sha512" {
				err = r.Mkdir("layout/"+name, 0o755)
			} else {
				err = r.WriteFile("layout/"+name, []byte("x"), 0o644)
			}
			if err != nil {
				t.Fatal(err)
			}
			_, err = OpenLayout(context.Background(), r, "layout", DefaultLimits)
			wantCode(t, err, CodeUnexpectedEntry)
		})
	}
}

// TestLayoutWriteErrorKeepsErrnoNotPath: a failed layout write unwraps to
// the OS error number (a full volume is told apart) but its text and its
// chain carry no path.
func TestLayoutWriteErrorKeepsErrnoNotPath(t *testing.T) {
	err := layoutWrite(&os.PathError{Op: "write", Path: "/secret/dir/blob", Err: syscall.ENOSPC})
	if !errors.Is(err, syscall.ENOSPC) || !errors.Is(err, errLayoutWrite) {
		t.Fatalf("err = %v: not ENOSPC and a layout write", err)
	}
	var pe *os.PathError
	if errors.As(err, &pe) || strings.Contains(err.Error(), "secret") || err.Error() != errLayoutWrite.Error() {
		t.Fatalf("err = %q carries the path", err)
	}
	if plain := layoutWrite(errors.New("other /secret")); errors.Is(plain, syscall.ENOSPC) || plain.Error() != errLayoutWrite.Error() {
		t.Fatalf("plain = %v", plain)
	}
}
