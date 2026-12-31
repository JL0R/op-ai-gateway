package ociimage

import (
	"archive/tar"
	"bytes"
	"context"
	"errors"
	"io/fs"
	"op-ai-server-agent/internal/ociimage/ocitest"
	"os"
	"reflect"
	"slices"
	"strings"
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
