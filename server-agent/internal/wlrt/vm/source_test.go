// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package vm

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"net/http"
	"op-ai-server-agent/internal/ocipull"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"syscall"
	"testing"
)

// roundTripFunc is an http.RoundTripper from a function.
type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

// noRegistry is a transport that fails the test on any request: the disk
// source must never reach a registry.
func noRegistry(t *testing.T) http.RoundTripper {
	return roundTripFunc(func(r *http.Request) (*http.Response, error) {
		t.Errorf("a registry request was made: %s %s", r.Method, r.URL.Host)
		return nil, errors.New("no registry in this test")
	})
}

// withTransport points the harness's puller (and its cache) at rt.
func (h *prepHarness) withTransport(rt http.RoundTripper) {
	h.puller = ocipull.New(ocipull.Options{Dir: h.dir, Client: &http.Client{Transport: rt}})
	h.c.puller = h.puller
}

// fakeLocalImages is the image store's side of the disk source.
type fakeLocalImages struct {
	mu     sync.Mutex
	images map[string]fakeLocal
	asked  []string
	// ctxs are the ctxKey values of the ctxs LocalImage was given.
	ctxs []string
}

type fakeLocal struct {
	img    ocipull.Image
	layers map[string]string
}

type ctxKey struct{}

func (f *fakeLocalImages) LocalImage(ctx context.Context, ref string) (ocipull.Image, map[string]string, bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.asked = append(f.asked, ref)
	if v, _ := ctx.Value(ctxKey{}).(string); v != "" {
		f.ctxs = append(f.ctxs, v)
	}
	if ctx.Err() != nil {
		return ocipull.Image{}, nil, false
	}
	l, ok := f.images[ref]
	return l.img, l.layers, ok
}

func (f *fakeLocalImages) askedRefs() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.asked)
}

const deliveredName = "op-images.invalid/agent-codex@"

// localImage writes one layer file below a fresh images root and returns
// the local image of ref (Digest the index digest) with its layer path.
func localImage(t *testing.T, n int) (ref string, l fakeLocal, layerData []byte) {
	t.Helper()
	root := filepath.Join(t.TempDir(), "images", "agent-codex", "1.0.0", "blobs", "sha256")
	if err := os.MkdirAll(root, 0o755); err != nil {
		t.Fatal(err)
	}
	layerData = []byte("layer of the delivered image " + strings.Repeat("x", n))
	sum := sha256.Sum256(layerData)
	layerHex := hex.EncodeToString(sum[:])
	path := filepath.Join(root, layerHex)
	if err := os.WriteFile(path, layerData, 0o444); err != nil {
		t.Fatal(err)
	}
	img := ocipull.Image{
		Digest:    testDigest(0xd000 + n),
		Layers:    []ocipull.Layer{{Digest: "sha256:" + layerHex, MediaType: ocipull.MediaTypeOCILayerGzip, Size: int64(len(layerData))}},
		Config:    ocipull.Config{Cmd: []string{"/op-fixture"}},
		RawConfig: []byte(`{"architecture":"amd64","os":"linux","config":{"Cmd":["/op-fixture"]}}`),
	}
	return deliveredName + img.Digest, fakeLocal{img: img, layers: map[string]string{img.Layers[0].Digest: path}}, layerData
}

func newTestDiskSource(h *prepHarness, local LocalImages) *diskSource {
	return newDiskSource(newOCISource(h.puller, h.c), local)
}

func TestDiskSourceResolvesLocalImage(t *testing.T) {
	h := newPrepHarness(t)
	h.withTransport(noRegistry(t))
	ref, l, data := localImage(t, 1)
	local := &fakeLocalImages{images: map[string]fakeLocal{ref: l}}
	src := newTestDiskSource(h, local)

	got, err := src.Resolve(context.Background(), ref, "")
	if err != nil {
		t.Fatal(err)
	}
	if got.Digest != l.img.Digest {
		t.Fatalf("Rootfs.Digest = %s, want the index digest %s", got.Digest, l.img.Digest)
	}
	if !slices.Equal(got.Config.Cmd, l.img.Config.Cmd) || !exists(got.Path) {
		t.Fatalf("Rootfs = %+v", got)
	}
	layer := l.img.Layers[0].Digest
	blob := h.puller.BlobPath(layer)
	b, err := os.ReadFile(blob)
	if err != nil || !bytes.Equal(b, data) {
		t.Fatalf("the layer at the puller's BlobPath: %q, %v", b, err)
	}
	fa, errA := os.Stat(blob)
	fb, errB := os.Stat(l.layers[layer])
	if errA != nil || errB != nil || !os.SameFile(fa, fb) {
		t.Fatalf("the blob is no hard link of the layout's layer (%v, %v)", errA, errB)
	}
	ev := h.g.waitPrepare(t)
	if !bytes.Equal(ev.cfg.Config, l.img.RawConfig) || len(ev.cfg.Layers) != 1 || ev.cfg.Layers[0].Digest != layer {
		t.Fatalf("prepare message %+v", ev.cfg)
	}
	if h.c.resolving != 0 {
		t.Fatalf("resolving = %d after the resolve", h.c.resolving)
	}
	// Lookup is the OCI source's: the rootfs under the index digest.
	if r, ok := src.Lookup(ref); !ok || r.Path != got.Path || r.Digest != l.img.Digest {
		t.Fatalf("Lookup = %+v, %v", r, ok)
	}
	// A second resolve finds the rootfs prepared and the blob in place.
	if _, err := src.Resolve(context.Background(), ref, ""); err != nil {
		t.Fatal(err)
	}
	if n := len(h.l.started("qemu")); n != 1 {
		t.Fatalf("%d preparations, want 1", n)
	}
}

// TestDiskSourceCopiesAcrossFilesystems: the layout on another filesystem
// than the blob store is copied (read-only), and a truncated blob an
// interrupted copy left behind is replaced.
func TestDiskSourceCopiesAcrossFilesystems(t *testing.T) {
	h := newPrepHarness(t)
	h.withTransport(noRegistry(t))
	h.c.link = func(_, _ string) error { return &os.LinkError{Op: "link", Err: syscall.EXDEV} }
	ref, l, data := localImage(t, 2)
	layer := l.img.Layers[0].Digest
	blob := h.puller.BlobPath(layer)
	if err := os.MkdirAll(filepath.Dir(blob), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(blob, data[:3], 0o400); err != nil {
		t.Fatal(err)
	}
	src := newTestDiskSource(h, &fakeLocalImages{images: map[string]fakeLocal{ref: l}})
	if _, err := src.Resolve(context.Background(), ref, ""); err != nil {
		t.Fatal(err)
	}
	b, err := os.ReadFile(blob)
	if err != nil || !bytes.Equal(b, data) {
		t.Fatalf("the copied layer %q, %v", b, err)
	}
	fa, errA := os.Stat(blob)
	fb, errB := os.Stat(l.layers[layer])
	if errA != nil || errB != nil || os.SameFile(fa, fb) || fa.Mode().Perm() != 0o400 {
		t.Fatalf("want a read-only copy, got mode %v (%v, %v)", fa.Mode(), errA, errB)
	}
}

func TestDiskSourceMissingIsNotDelivered(t *testing.T) {
	cases := map[string]struct {
		ref   string
		local func(t *testing.T) LocalImages
	}{
		"not in the store": {
			ref:   deliveredName + testDigest(0xd0),
			local: func(*testing.T) LocalImages { return &fakeLocalImages{} },
		},
		"no image store": {
			ref:   deliveredName + testDigest(0xd0),
			local: func(*testing.T) LocalImages { return nil },
		},
		"unpinned": {
			ref:   "op-images.invalid/agent-codex:1.0.0",
			local: func(*testing.T) LocalImages { return &fakeLocalImages{} },
		},
		"a layer without its path": {
			ref: deliveredName + testDigest(0xd000+3),
			local: func(t *testing.T) LocalImages {
				ref, l, _ := localImage(t, 3)
				l.layers = map[string]string{}
				return &fakeLocalImages{images: map[string]fakeLocal{ref: l}}
			},
		},
		"a layer file gone": {
			ref: deliveredName + testDigest(0xd000+4),
			local: func(t *testing.T) LocalImages {
				ref, l, _ := localImage(t, 4)
				for _, p := range l.layers {
					if err := os.Remove(p); err != nil {
						t.Fatal(err)
					}
				}
				return &fakeLocalImages{images: map[string]fakeLocal{ref: l}}
			},
		},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			h := newPrepHarness(t)
			h.withTransport(noRegistry(t))
			src := newTestDiskSource(h, tc.local(t))
			_, err := src.Resolve(context.Background(), tc.ref, "")
			assertReason(t, err, ReasonImageNotDelivered)
			if err.Error() != "vm: image_not_delivered" {
				t.Fatalf("error text %q", err.Error())
			}
			if n := len(h.l.started("qemu")); n != 0 {
				t.Fatalf("%d preparations started", n)
			}
			if h.c.resolving != 0 {
				t.Fatalf("resolving = %d after a refused resolve", h.c.resolving)
			}
			if _, ok := src.Lookup(tc.ref); ok {
				t.Fatal("Lookup found a rootfs")
			}
		})
	}
}

func TestDiskSourceRegistryRefsUnchanged(t *testing.T) {
	h := newPrepHarness(t)
	var mu sync.Mutex
	var hosts []string
	h.withTransport(roundTripFunc(func(r *http.Request) (*http.Response, error) {
		mu.Lock()
		hosts = append(hosts, r.URL.Host)
		mu.Unlock()
		return &http.Response{StatusCode: http.StatusNotFound, Body: io.NopCloser(strings.NewReader("")), Request: r}, nil
	}))
	local := &fakeLocalImages{}
	src := newTestDiskSource(h, local)

	_, err := src.Resolve(context.Background(), "registry.example/app@"+testDigest(1), "")
	assertReason(t, err, ReasonImagePullFailed)
	mu.Lock()
	got := slices.Clone(hosts)
	mu.Unlock()
	if len(got) == 0 || got[0] != "registry.example" {
		t.Fatalf("registry requests %v, want the pull to reach registry.example", got)
	}
	_, err = src.Resolve(context.Background(), "nginx:1", "")
	assertReason(t, err, ReasonImageDigestRequired)
	if asked := local.askedRefs(); len(asked) != 0 {
		t.Fatalf("the image store was asked for %v", asked)
	}
	// Lookup of a registry ref is the OCI source's.
	img := testImage(1)
	if _, err := h.c.Ensure(context.Background(), img); err != nil {
		t.Fatal(err)
	}
	if _, ok := src.Lookup("registry.example/app@" + img.Digest); !ok {
		t.Fatal("Lookup of a prepared registry image failed")
	}
}

// TestBackendPreparesDeliveredImagesThroughTheDiskSource: the backend built
// on a Puller resolves through the disk source, so Prepare (the image
// store's "prepared ahead") never pulls op-images.invalid.
func TestBackendPreparesDeliveredImagesThroughTheDiskSource(t *testing.T) {
	dir := t.TempDir()
	p := ocipull.New(ocipull.Options{Dir: dir, Client: &http.Client{Transport: noRegistry(t)}})
	local := &fakeLocalImages{}
	b, err := New(Options{
		Dir: dir, Host: func(context.Context) (Tools, string) { return fakeTools(), "" },
		Puller: p, RootfsMaxMB: 64, LocalImages: local,
	})
	if err != nil {
		t.Fatal(err)
	}
	ref := deliveredName + testDigest(0xd0)
	assertReason(t, b.Prepare(context.Background(), ref, ""), ReasonImageNotDelivered)
	if asked := local.askedRefs(); !slices.Equal(asked, []string{ref}) {
		t.Fatalf("the image store was asked for %v", asked)
	}
}

// TestDiskSourcePassesCtxAndStopsOnCancel: LocalImage gets the resolve's
// ctx, and a ctx that ends reads rootfs_prepare_failed, not
// image_not_delivered (the image may well be delivered).
func TestDiskSourcePassesCtxAndStopsOnCancel(t *testing.T) {
	h := newPrepHarness(t)
	h.withTransport(noRegistry(t))
	ref, l, _ := localImage(t, 5)
	local := &fakeLocalImages{images: map[string]fakeLocal{ref: l}}
	src := newTestDiskSource(h, local)
	ctx, cancel := context.WithCancel(context.WithValue(context.Background(), ctxKey{}, "resolve"))
	cancel()
	_, err := src.Resolve(ctx, ref, "")
	assertReason(t, err, ReasonRootfsPrepareFailed)
	if got := local.ctxs; !slices.Equal(got, []string{"resolve"}) {
		t.Fatalf("LocalImage got ctxs %v, want the resolve's", got)
	}
	if n := len(h.l.started("qemu")); n != 0 {
		t.Fatalf("%d preparations started", n)
	}
}

// TestDiskSourceCopyStopsOnCancel: a cross-filesystem copy ends with ctx,
// leaving neither the blob nor a temporary file in the blob store.
func TestDiskSourceCopyStopsOnCancel(t *testing.T) {
	h := newPrepHarness(t)
	h.withTransport(noRegistry(t))
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	// The link fails across filesystems; the ctx ends just before the copy.
	h.c.link = func(_, _ string) error {
		cancel()
		return &os.LinkError{Op: "link", Err: syscall.EXDEV}
	}
	ref, l, _ := localImage(t, 6)
	src := newTestDiskSource(h, &fakeLocalImages{images: map[string]fakeLocal{ref: l}})
	_, err := src.Resolve(ctx, ref, "")
	assertReason(t, err, ReasonRootfsPrepareFailed)
	blob := h.puller.BlobPath(l.img.Layers[0].Digest)
	if exists(blob) {
		t.Fatal("a cancelled copy left the blob")
	}
	if m, _ := filepath.Glob(filepath.Join(filepath.Dir(blob), ".tmp-*")); len(m) != 0 {
		t.Fatalf("temporary files left: %v", m)
	}
	if h.c.resolving != 0 {
		t.Fatalf("resolving = %d after a cancelled resolve", h.c.resolving)
	}
	if n := len(h.l.started("qemu")); n != 0 {
		t.Fatalf("%d preparations started", n)
	}
}

// TestDiskSourceLinksWithoutAGlobalLock: while one delivered image's layer
// is still being linked (or copied), another delivered image resolves.
func TestDiskSourceLinksWithoutAGlobalLock(t *testing.T) {
	h := newPrepHarness(t)
	h.withTransport(noRegistry(t))
	refA, a, _ := localImage(t, 7)
	refB, b, _ := localImage(t, 8)
	slowSrc := a.layers[a.img.Layers[0].Digest]
	entered, release := make(chan struct{}), make(chan struct{})
	h.c.link = func(oldname, newname string) error {
		if oldname == slowSrc {
			close(entered)
			<-release
		}
		return os.Link(oldname, newname)
	}
	src := newTestDiskSource(h, &fakeLocalImages{images: map[string]fakeLocal{refA: a, refB: b}})
	slow := goAsync(func() error { _, err := src.Resolve(context.Background(), refA, ""); return err })
	<-entered
	if err := waitErr(t, goAsync(func() error { _, err := src.Resolve(context.Background(), refB, ""); return err })); err != nil {
		t.Fatalf("the second image: %v", err)
	}
	close(release)
	if err := waitErr(t, slow); err != nil {
		t.Fatalf("the first image: %v", err)
	}
}

// TestDiskSourceSkipsLinkingWhenPrepared: a rootfs already prepared is
// returned without linking the layers again.
func TestDiskSourceSkipsLinkingWhenPrepared(t *testing.T) {
	h := newPrepHarness(t)
	h.withTransport(noRegistry(t))
	ref, l, _ := localImage(t, 9)
	src := newTestDiskSource(h, &fakeLocalImages{images: map[string]fakeLocal{ref: l}})
	first, err := src.Resolve(context.Background(), ref, "")
	if err != nil {
		t.Fatal(err)
	}
	blob := h.puller.BlobPath(l.img.Layers[0].Digest)
	if err := os.Remove(blob); err != nil {
		t.Fatal(err)
	}
	h.c.link = func(_, _ string) error {
		t.Error("a layer was linked for a prepared rootfs")
		return errors.New("no link")
	}
	again, err := src.Resolve(context.Background(), ref, "")
	if err != nil || again.Path != first.Path || again.Digest != l.img.Digest || !slices.Equal(again.Config.Cmd, l.img.Config.Cmd) {
		t.Fatalf("second Resolve = %+v, %v", again, err)
	}
	if exists(blob) {
		t.Fatal("the layer was put back for a prepared rootfs")
	}
	if n := len(h.l.started("qemu")); n != 1 {
		t.Fatalf("%d preparations, want 1", n)
	}
}
