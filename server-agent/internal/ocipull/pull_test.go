// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package ocipull

import (
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
)

var testConfig = []byte(`{"architecture":"amd64","os":"linux","config":{"Cmd":["/app"]}}`)

func pullErr(t *testing.T, err error) *PullError {
	t.Helper()
	var pe *PullError
	if !errors.As(err, &pe) {
		t.Fatalf("err = %v (%T); want *PullError", err, err)
	}
	if pe.Reason != ReasonImagePullFailed {
		t.Fatalf("Reason = %q; want %q", pe.Reason, ReasonImagePullFailed)
	}
	if pe.Code == "" {
		t.Fatal("PullError without a Code")
	}
	return pe
}

// checkBlobOnDisk asserts the blob of l is at BlobPath with l's sha256.
func checkBlobOnDisk(t *testing.T, p *Puller, l Layer) {
	t.Helper()
	b, err := os.ReadFile(p.BlobPath(l.Digest))
	if err != nil {
		t.Fatalf("blob %s: %v", l.Digest, err)
	}
	sum := sha256.Sum256(b)
	if got := "sha256:" + hex.EncodeToString(sum[:]); got != l.Digest || int64(len(b)) != l.Size {
		t.Fatalf("blob on disk: digest %s size %d; want %s size %d", got, len(b), l.Digest, l.Size)
	}
}

// blobDirNames lists the entries of the blob directory ("" entries when it
// does not exist).
func blobDirNames(t *testing.T, p *Puller) []string {
	t.Helper()
	es, err := os.ReadDir(filepath.Join(p.dir, "blobs", "sha256"))
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		t.Fatal(err)
	}
	names := make([]string, 0, len(es))
	for _, e := range es {
		names = append(names, e.Name())
	}
	return names
}

func TestPullAnonymous(t *testing.T) {
	r := newTestRegistry(t, regOpts{})
	img := r.addOCIImage(testConfig, []byte("layer one"), []byte("layer two"))
	p := r.puller(Options{})

	got, err := p.Pull(context.Background(), r.ref(img.digest), "")
	if err != nil {
		t.Fatal(err)
	}
	if got.Digest != img.digest {
		t.Errorf("Digest = %s; want %s", got.Digest, img.digest)
	}
	if !reflect.DeepEqual(got.Layers, img.layers) {
		t.Fatalf("Layers = %+v; want %+v", got.Layers, img.layers)
	}
	for _, l := range got.Layers {
		checkBlobOnDisk(t, p, l)
	}
	if want := filepath.Join(p.dir, "blobs", "sha256", strings.TrimPrefix(img.layers[0].Digest, "sha256:")); p.BlobPath(img.layers[0].Digest) != want {
		t.Errorf("BlobPath = %s; want %s", p.BlobPath(img.layers[0].Digest), want)
	}
	regAuth, _, _ := r.snapshot()
	for _, a := range regAuth {
		if a != "" {
			t.Errorf("anonymous pull sent Authorization %q", a)
		}
	}

	// A second pull finds the blobs on disk and fetches none again.
	before := r.totalBlobGets()
	if _, err := p.Pull(context.Background(), r.ref(img.digest), ""); err != nil {
		t.Fatal(err)
	}
	if after := r.totalBlobGets(); after != before+1 {
		t.Errorf("second pull fetched %d blobs; want only the config", after-before)
	}
}

func TestPullBearerTokenWithCredentials(t *testing.T) {
	r := newTestRegistry(t, regOpts{auth: "bearer", user: "alice", pass: "s3cret"})
	img := r.addOCIImage(testConfig, []byte("layer"))
	p := r.puller(Options{})

	if _, err := p.Pull(context.Background(), r.ref(img.digest), `{"username":"alice","password":"s3cret","serveraddress":"elsewhere.example"}`); err != nil {
		t.Fatal(err)
	}
	regAuth, tokenAuth, _ := r.snapshot()
	basic := "Basic " + base64.StdEncoding.EncodeToString([]byte("alice:s3cret"))
	if len(tokenAuth) == 0 {
		t.Fatal("token realm never asked")
	}
	for _, a := range tokenAuth {
		if a != basic {
			t.Errorf("token realm saw Authorization %q; want the Basic credential", a)
		}
	}
	sawBearer := false
	for _, a := range regAuth {
		switch a {
		case "":
		case "Bearer " + testToken:
			sawBearer = true
		default:
			t.Errorf("registry saw Authorization %q; want none or the Bearer token", a)
		}
	}
	if !sawBearer {
		t.Error("registry never saw the Bearer token")
	}
	r.mu.Lock()
	scopes := append([]string(nil), r.tokenScopes...)
	r.mu.Unlock()
	for _, s := range scopes {
		if s != "repository:"+testRepo+":pull" {
			t.Errorf("token scope = %q", s)
		}
	}

	// Without the credential the realm refuses: auth_failed.
	_, err := r.puller(Options{}).Pull(context.Background(), r.ref(img.digest), "")
	if pe := pullErr(t, err); pe.Code != "auth_failed" {
		t.Errorf("Code = %q; want auth_failed", pe.Code)
	}
}

func TestPullBasicAuth(t *testing.T) {
	r := newTestRegistry(t, regOpts{auth: "basic", user: "bob", pass: "pw"})
	img := r.addOCIImage(testConfig, []byte("layer"))
	raw := `{"username":"bob","password":"pw"}`
	for name, auth := range map[string]string{
		"plain JSON":   raw,
		"base64url":    base64.URLEncoding.EncodeToString([]byte(raw)),
		"base64 std":   base64.StdEncoding.EncodeToString([]byte(raw)),
		"base64 unpad": base64.RawURLEncoding.EncodeToString([]byte(raw)),
	} {
		t.Run(name, func(t *testing.T) {
			p := r.puller(Options{})
			got, err := p.Pull(context.Background(), r.ref(img.digest), auth)
			if err != nil {
				t.Fatal(err)
			}
			checkBlobOnDisk(t, p, got.Layers[0])
		})
	}

	t.Run("no credential", func(t *testing.T) {
		_, err := r.puller(Options{}).Pull(context.Background(), r.ref(img.digest), "")
		if pe := pullErr(t, err); pe.Code != "auth_failed" {
			t.Errorf("Code = %q; want auth_failed", pe.Code)
		}
	})
	t.Run("malformed credential", func(t *testing.T) {
		for _, auth := range []string{"not base64 !!", `{"password":"pw"}`, base64.StdEncoding.EncodeToString([]byte("[1]"))} {
			_, err := r.puller(Options{}).Pull(context.Background(), r.ref(img.digest), auth)
			if pe := pullErr(t, err); pe.Code != "registry_auth_invalid" {
				t.Errorf("auth %q: Code = %q; want registry_auth_invalid", auth, pe.Code)
			}
		}
	})
	_, tokenAuth, _ := r.snapshot()
	if len(tokenAuth) != 0 {
		t.Errorf("a Basic registry made the puller ask a token realm: %q", tokenAuth)
	}
}

func TestPullIndexPicksHostPlatform(t *testing.T) {
	r := newTestRegistry(t, regOpts{})
	amd := r.addOCIImage(testConfig, []byte("amd64 layer"))
	arm := r.addOCIImage(testConfig, []byte("arm64 layer"))
	armV7 := r.addOCIImage(testConfig, []byte("arm v7 layer"))
	att := r.addOCIImage(testConfig, []byte("attestation"))
	idx := r.addIndex(MediaTypeOCIIndex,
		indexEntry{img: att, os: "unknown", arch: "unknown", attestation: true},
		indexEntry{img: armV7, os: "linux", arch: "arm", variant: "v7"},
		indexEntry{img: amd, os: "linux", arch: "amd64"},
		indexEntry{img: arm, os: "linux", arch: "arm64", variant: "v8"},
	)
	for _, c := range []struct {
		name          string
		arch, variant string
		want          testImage
	}{
		{"amd64", "amd64", "", amd},
		{"arm64 any variant", "arm64", "", arm},
		{"arm64 v8", "arm64", "v8", arm},
		{"arm v7", "arm", "v7", armV7},
	} {
		t.Run(c.name, func(t *testing.T) {
			p := r.puller(Options{Arch: c.arch, Variant: c.variant})
			got, err := p.Pull(context.Background(), r.ref(idx), "")
			if err != nil {
				t.Fatal(err)
			}
			if got.Digest != idx {
				t.Errorf("Digest = %s; want the pinned index digest %s", got.Digest, idx)
			}
			if !reflect.DeepEqual(got.Layers, c.want.layers) {
				t.Errorf("Layers = %+v; want %+v", got.Layers, c.want.layers)
			}
		})
	}

	// arm64 with an unvariant entry is also the host platform.
	plain := r.addIndex(MediaTypeOCIIndex, indexEntry{img: arm, os: "linux", arch: "arm64"})
	got, err := r.puller(Options{Arch: "arm64"}).Pull(context.Background(), r.ref(plain), "")
	if err != nil || !reflect.DeepEqual(got.Layers, arm.layers) {
		t.Errorf("arm64 without variant: %+v, %v", got.Layers, err)
	}
}

func TestOptionsDefaultPlatform(t *testing.T) {
	r := newTestRegistry(t, regOpts{})
	host := r.addOCIImage(testConfig, []byte("host layer"))
	other := r.addOCIImage(testConfig, []byte("s390x layer"))
	variant := ""
	if runtime.GOARCH == "arm64" {
		variant = "v8"
	}
	idx := r.addIndex(MediaTypeOCIIndex,
		indexEntry{img: other, os: "linux", arch: "s390x"},
		indexEntry{img: host, os: "windows", arch: runtime.GOARCH},
		indexEntry{img: host, os: "linux", arch: runtime.GOARCH, variant: variant},
	)
	p := New(Options{Dir: t.TempDir(), Client: r.client()})
	got, err := p.Pull(context.Background(), r.ref(idx), "")
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(got.Layers, host.layers) {
		t.Errorf("Layers = %+v; want the linux/%s manifest's %+v", got.Layers, runtime.GOARCH, host.layers)
	}
}

func TestPullIndexWithoutHostPlatform(t *testing.T) {
	r := newTestRegistry(t, regOpts{})
	other := r.addOCIImage(testConfig, []byte("s390x layer"))
	idx := r.addIndex(MediaTypeOCIIndex, indexEntry{img: other, os: "linux", arch: "s390x"})
	p := r.puller(Options{})

	_, err := p.Pull(context.Background(), r.ref(idx), "")
	if !errors.Is(err, ErrPlatformMissing) {
		t.Fatalf("err = %v; want ErrPlatformMissing", err)
	}
	if pe := pullErr(t, err); pe.Code != "platform_missing" {
		t.Errorf("Code = %q", pe.Code)
	}
	if n := r.totalBlobGets(); n != 0 {
		t.Errorf("%d blobs fetched; want none", n)
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.manifestGets != 1 {
		t.Errorf("%d manifest GETs; want only the index", r.manifestGets)
	}
}

func TestPullRejectsDigestMismatch(t *testing.T) {
	t.Run("manifest", func(t *testing.T) {
		r := newTestRegistry(t, regOpts{})
		img := r.addOCIImage(testConfig, []byte("layer"))
		r.tamperManifest(img.digest, []byte(`{"schemaVersion":2,"mediaType":"`+MediaTypeOCIManifest+`","config":{},"layers":[]}`))
		p := r.puller(Options{})
		_, err := p.Pull(context.Background(), r.ref(img.digest), "")
		if !errors.Is(err, ErrDigestMismatch) {
			t.Fatalf("err = %v; want ErrDigestMismatch", err)
		}
		if pe := pullErr(t, err); pe.Code != "digest_mismatch" {
			t.Errorf("Code = %q", pe.Code)
		}
		if n := r.totalBlobGets(); n != 0 {
			t.Errorf("%d blobs fetched after a tampered manifest", n)
		}
	})
	for _, c := range []struct{ name, body string }{
		{"blob content", "LAYER"},
		{"blob truncated", "lay"},
		{"blob longer", "layer and more"},
	} {
		t.Run(c.name, func(t *testing.T) {
			r := newTestRegistry(t, regOpts{})
			img := r.addOCIImage(testConfig, []byte("layer"))
			r.tamperBlob(img.layers[0].Digest, []byte(c.body))
			p := r.puller(Options{})
			_, err := p.Pull(context.Background(), r.ref(img.digest), "")
			if !errors.Is(err, ErrDigestMismatch) {
				t.Fatalf("err = %v; want ErrDigestMismatch", err)
			}
			pullErr(t, err)
			if _, err := os.Stat(p.BlobPath(img.layers[0].Digest)); !errors.Is(err, os.ErrNotExist) {
				t.Errorf("tampered blob left on disk: %v", err)
			}
			for _, n := range blobDirNames(t, p) {
				if strings.HasPrefix(n, ".tmp-") {
					t.Errorf("temporary file %s left behind", n)
				}
			}
		})
	}
	t.Run("config", func(t *testing.T) {
		r := newTestRegistry(t, regOpts{})
		img := r.addOCIImage(testConfig, []byte("layer"))
		r.tamperBlob(img.configDigest, []byte(`{"config":{"Cmd":["/evil"]}}`))
		_, err := r.puller(Options{}).Pull(context.Background(), r.ref(img.digest), "")
		if !errors.Is(err, ErrDigestMismatch) {
			t.Fatalf("err = %v; want ErrDigestMismatch", err)
		}
	})
}

func TestPullDockerV2Schema2(t *testing.T) {
	r := newTestRegistry(t, regOpts{})
	img := r.addImage(MediaTypeDockerManifest, MediaTypeDockerConfig, MediaTypeDockerLayerGzip, testConfig, []byte("docker layer"))
	p := r.puller(Options{})

	got, err := p.Pull(context.Background(), r.ref(img.digest), "")
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(got.Layers, img.layers) {
		t.Fatalf("Layers = %+v; want %+v", got.Layers, img.layers)
	}
	checkBlobOnDisk(t, p, got.Layers[0])

	// The same image behind a Docker manifest list.
	list := r.addIndex(MediaTypeDockerManifestList, indexEntry{img: img, mediaType: MediaTypeDockerManifest, os: "linux", arch: "amd64"})
	got, err = p.Pull(context.Background(), r.ref(list), "")
	if err != nil || !reflect.DeepEqual(got.Layers, img.layers) {
		t.Fatalf("manifest list: %+v, %v", got.Layers, err)
	}
}

func TestPullRejectsForeignLayer(t *testing.T) {
	for _, mt := range []string{
		"application/vnd.docker.image.rootfs.foreign.diff.tar.gzip",
		"application/vnd.oci.image.layer.nondistributable.v1.tar+gzip",
		"application/vnd.example.unknown",
	} {
		t.Run(mt, func(t *testing.T) {
			r := newTestRegistry(t, regOpts{})
			img := r.addImage(MediaTypeOCIManifest, MediaTypeOCIConfig, mt, testConfig, []byte("windows base layer"))
			_, err := r.puller(Options{}).Pull(context.Background(), r.ref(img.digest), "")
			if !errors.Is(err, ErrMediaType) {
				t.Fatalf("err = %v; want ErrMediaType", err)
			}
			if pe := pullErr(t, err); pe.Code != "media_type" {
				t.Errorf("Code = %q", pe.Code)
			}
			if n := r.totalBlobGets(); n != 0 {
				t.Errorf("%d blobs fetched for a refused image", n)
			}
		})
	}
	t.Run("layer with urls", func(t *testing.T) {
		r := newTestRegistry(t, regOpts{})
		layer := []byte("layer")
		r.addBlob(layer)
		cfgD := r.addBlob(testConfig)
		l := desc(MediaTypeOCILayerGzip, layer)
		l["urls"] = []string{"https://cdn.example/layer"}
		d := r.addManifest(MediaTypeOCIManifest, map[string]any{
			"schemaVersion": 2, "mediaType": MediaTypeOCIManifest,
			"config": map[string]any{"mediaType": MediaTypeOCIConfig, "digest": cfgD, "size": len(testConfig)},
			"layers": []any{l},
		})
		if _, err := r.puller(Options{}).Pull(context.Background(), r.ref(d), ""); !errors.Is(err, ErrMediaType) {
			t.Fatalf("err = %v; want ErrMediaType", err)
		}
	})
	t.Run("unknown manifest", func(t *testing.T) {
		r := newTestRegistry(t, regOpts{})
		d := r.addManifest("application/vnd.docker.distribution.manifest.v1+prettyjws", map[string]any{"schemaVersion": 1, "name": testRepo})
		if _, err := r.puller(Options{}).Pull(context.Background(), r.ref(d), ""); !errors.Is(err, ErrMediaType) {
			t.Fatalf("err = %v; want ErrMediaType", err)
		}
	})
}

func TestPullBlobRedirectDropsAuth(t *testing.T) {
	for _, c := range []struct {
		name string
		opts regOpts
		auth string
	}{
		{"basic", regOpts{auth: "basic", user: "bob", pass: "pw", redirect: true}, `{"username":"bob","password":"pw"}`},
		{"bearer", regOpts{auth: "bearer", user: "bob", pass: "pw", redirect: true}, `{"username":"bob","password":"pw"}`},
		{"basic, CDN on another port of the registry host", regOpts{auth: "basic", user: "bob", pass: "pw", redirect: true, cdnSameHost: true}, `{"username":"bob","password":"pw"}`},
		{"bearer realm redirect", regOpts{auth: "bearer", user: "bob", pass: "pw", redirect: true, realmRedirect: true}, `{"username":"bob","password":"pw"}`},
	} {
		t.Run(c.name, func(t *testing.T) {
			r := newTestRegistry(t, c.opts)
			img := r.addOCIImage(testConfig, []byte("layer one"), []byte("layer two"))
			p := r.puller(Options{})
			got, err := p.Pull(context.Background(), r.ref(img.digest), c.auth)
			if err != nil {
				t.Fatal(err)
			}
			for _, l := range got.Layers {
				checkBlobOnDisk(t, p, l)
			}
			_, _, cdnAuth := r.snapshot()
			want := 3 // config and two layers
			if c.opts.realmRedirect {
				want++ // and the redirected token request
			}
			if len(cdnAuth) != want {
				t.Fatalf("CDN saw %d requests; want %d", len(cdnAuth), want)
			}
			for _, a := range cdnAuth {
				if a != "" {
					t.Errorf("redirect host saw Authorization %q", a)
				}
			}
		})
	}
}

func TestPullConcurrentSameBlobOnce(t *testing.T) {
	r := newTestRegistry(t, regOpts{})
	img := r.addOCIImage(testConfig, []byte("layer one"), []byte("layer two"))
	gate := make(chan struct{})
	r.blobGate = gate
	p := r.puller(Options{})
	var once sync.Once
	// The first pull holds the config GET at the gate; the gate opens once
	// the second pull has joined that flight.
	p.onJoin = func() { once.Do(func() { close(gate) }) }
	// Without a join (no single flight) the gate opens after 5 s, and the
	// count below fails instead of the test hanging.
	timer := time.AfterFunc(5*time.Second, func() { once.Do(func() { close(gate) }) })
	defer timer.Stop()

	var wg sync.WaitGroup
	errs := make([]error, 2)
	for i := range errs {
		wg.Go(func() { _, errs[i] = p.Pull(context.Background(), r.ref(img.digest), "") })
	}
	wg.Wait()
	for _, err := range errs {
		if err != nil {
			t.Fatal(err)
		}
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, d := range []string{img.configDigest, img.layers[0].Digest, img.layers[1].Digest} {
		if n := r.blobGets[d]; n != 1 {
			t.Errorf("blob %s served %d times; want once", d, n)
		}
	}
}

func TestConfigExtraction(t *testing.T) {
	r := newTestRegistry(t, regOpts{})
	cfg := []byte(`{"architecture":"amd64","os":"linux","config":{` +
		`"Entrypoint":["/bin/sh","-c"],"Cmd":["exec app"],"Env":["PATH=/usr/bin","A=1"],` +
		`"WorkingDir":"/srv","User":"1000:1000","ExposedPorts":{"8080/tcp":{},"53/udp":{}}},` +
		`"rootfs":{"type":"layers","diff_ids":[]}}`)
	img := r.addOCIImage(cfg, []byte("layer"))

	got, err := r.puller(Options{}).Pull(context.Background(), r.ref(img.digest), "")
	if err != nil {
		t.Fatal(err)
	}
	want := Config{
		Entrypoint:   []string{"/bin/sh", "-c"},
		Cmd:          []string{"exec app"},
		Env:          []string{"PATH=/usr/bin", "A=1"},
		WorkingDir:   "/srv",
		User:         "1000:1000",
		ExposedPorts: []string{"53/udp", "8080/tcp"},
	}
	if !reflect.DeepEqual(got.Config, want) {
		t.Errorf("Config = %+v; want %+v", got.Config, want)
	}
	if string(got.RawConfig) != string(cfg) {
		t.Errorf("RawConfig = %s; want the config blob", got.RawConfig)
	}
}

func TestPullRejectsOversizedManifest(t *testing.T) {
	r := newTestRegistry(t, regOpts{})
	big := map[string]any{"schemaVersion": 2, "mediaType": MediaTypeOCIManifest, "pad": strings.Repeat("x", maxManifestBytes)}
	d := r.addManifest(MediaTypeOCIManifest, big)
	_, err := r.puller(Options{}).Pull(context.Background(), r.ref(d), "")
	if pe := pullErr(t, err); pe.Code != "too_large" {
		t.Errorf("Code = %q; want too_large", pe.Code)
	}
}

func TestPullUnpinnedAndMissing(t *testing.T) {
	r := newTestRegistry(t, regOpts{})
	p := r.puller(Options{})
	_, err := p.Pull(context.Background(), r.host()+"/"+testRepo+":1", "")
	if !errors.Is(err, ErrUnpinned) {
		t.Fatalf("err = %v; want ErrUnpinned", err)
	}
	if pe := pullErr(t, err); pe.Code != "unpinned" {
		t.Errorf("Code = %q", pe.Code)
	}
	_, err = p.Pull(context.Background(), r.ref(digestOf([]byte("absent"))), "")
	if pe := pullErr(t, err); pe.Code != "not_found" {
		t.Errorf("Code = %q; want not_found", pe.Code)
	}
}

func TestPullRefreshesExpiredBearerToken(t *testing.T) {
	r := newTestRegistry(t, regOpts{auth: "bearer", tokenTTL: 60})
	img := r.addOCIImage(testConfig, []byte("layer one"), []byte("layer two"))
	var mu sync.Mutex
	now := time.Unix(1_800_000_000, 0)
	// Every reading of the clock is two minutes later: each token has
	// expired by the next request.
	clock := func() time.Time {
		mu.Lock()
		defer mu.Unlock()
		now = now.Add(2 * time.Minute)
		return now
	}
	if _, err := r.puller(Options{Now: clock}).Pull(context.Background(), r.ref(img.digest), ""); err != nil {
		t.Fatal(err)
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.tokenGets < 4 {
		t.Errorf("token realm asked %d times; want a fresh token per request (>= 4)", r.tokenGets)
	}
}

func TestRemoveKeepsReferenced(t *testing.T) {
	r := newTestRegistry(t, regOpts{})
	img := r.addOCIImage(testConfig, []byte("layer one"), []byte("layer two"))
	p := r.puller(Options{})
	if _, err := p.Pull(context.Background(), r.ref(img.digest), ""); err != nil {
		t.Fatal(err)
	}
	dir := filepath.Join(p.dir, "blobs", "sha256")
	stale := filepath.Join(dir, ".tmp-stale")
	other := filepath.Join(dir, "README")
	for _, f := range []string{stale, other} {
		if err := os.WriteFile(f, []byte("x"), 0o600); err != nil {
			t.Fatal(err)
		}
	}

	if err := p.Remove(map[string]bool{img.layers[0].Digest: true}); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(p.BlobPath(img.layers[0].Digest)); err != nil {
		t.Errorf("kept blob removed: %v", err)
	}
	if _, err := os.Stat(p.BlobPath(img.layers[1].Digest)); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("unreferenced blob still there: %v", err)
	}
	if _, err := os.Stat(stale); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("stale temporary file still there: %v", err)
	}
	if _, err := os.Stat(other); err != nil {
		t.Errorf("a file that is no blob was removed: %v", err)
	}
	if p.BlobPath("sha256:../../etc") != "" || p.BlobPath("md5:abc") != "" {
		t.Error("BlobPath accepted a digest that is not sha256:<64 hex>")
	}

	// Remove on a puller that never pulled anything is a no-op.
	if err := New(Options{Dir: t.TempDir()}).Remove(nil); err != nil {
		t.Errorf("Remove without a blob dir: %v", err)
	}
}

func TestRemoveSparesBlobsOfRunningPull(t *testing.T) {
	r := newTestRegistry(t, regOpts{})
	img := r.addOCIImage(testConfig, []byte("layer one"), []byte("layer two"))
	hold := make(chan struct{})
	var once sync.Once
	release := func() { once.Do(func() { close(hold) }) }
	defer release()
	r.mu.Lock()
	r.holdDigest, r.holdBody = img.layers[1].Digest, hold
	r.mu.Unlock()
	p := r.puller(Options{})

	// The pull has layer one on disk and stops halfway through layer two,
	// whose temporary file exists; Remove runs with an empty keep set.
	done := make(chan error, 1)
	go func() {
		_, err := p.Pull(context.Background(), r.ref(img.digest), "")
		done <- err
	}()
	deadline := time.Now().Add(10 * time.Second)
	isTmp := func(n string) bool { return strings.HasPrefix(n, tmpPrefix) }
	for !hasBlob(p.BlobPath(img.layers[0].Digest), img.layers[0].Size) || !slices.ContainsFunc(blobDirNames(t, p), isTmp) {
		if time.Now().After(deadline) {
			t.Fatal("the pull never started writing layer two")
		}
		time.Sleep(5 * time.Millisecond)
	}
	if err := p.Remove(nil); err != nil {
		t.Fatal(err)
	}
	checkBlobOnDisk(t, p, img.layers[0])
	if !slices.ContainsFunc(blobDirNames(t, p), isTmp) {
		t.Error("Remove deleted the temporary file of the running download")
	}
	release()
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	for _, l := range img.layers {
		checkBlobOnDisk(t, p, l)
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, l := range img.layers {
		if n := r.blobGets[l.Digest]; n != 1 {
			t.Errorf("layer %s fetched %d times; want once", l.Digest, n)
		}
	}

	// Once the pull is over its blobs are no longer protected.
	if err := p.Remove(nil); err != nil {
		t.Fatal(err)
	}
	if names := blobDirNames(t, p); len(names) != 0 {
		t.Errorf("blob dir after Remove(nil): %v", names)
	}
}

func TestPullPlainHTTPLoopback(t *testing.T) {
	for _, c := range []struct {
		name string
		opts regOpts
		auth string
	}{
		{"anonymous", regOpts{plain: true}, ""},
		{"basic", regOpts{plain: true, auth: "basic", user: "bob", pass: "pw"}, `{"username":"bob","password":"pw"}`},
		{"bearer with an http realm", regOpts{plain: true, auth: "bearer", user: "bob", pass: "pw"}, `{"username":"bob","password":"pw"}`},
		{"redirect to a loopback http host", regOpts{plain: true, redirect: true}, ""},
	} {
		t.Run(c.name, func(t *testing.T) {
			r := newTestRegistry(t, c.opts)
			img := r.addOCIImage(testConfig, []byte("layer one"), []byte("layer two"))
			p := r.puller(Options{})
			got, err := p.Pull(context.Background(), r.ref(img.digest), c.auth)
			if err != nil {
				t.Fatal(err)
			}
			for _, l := range got.Layers {
				checkBlobOnDisk(t, p, l)
			}
		})
	}
	t.Run("localhost", func(t *testing.T) {
		r := newTestRegistry(t, regOpts{plain: true})
		img := r.addOCIImage(testConfig, []byte("layer"))
		_, port, _ := net.SplitHostPort(r.host())
		ref := "localhost:" + port + "/" + testRepo + "@" + img.digest
		if _, err := r.puller(Options{}).Pull(context.Background(), ref, ""); err != nil {
			t.Fatal(err)
		}
	})
}

func TestPullRefusesHTTPDowngradeRedirect(t *testing.T) {
	// An https registry whose blobs redirect to a plain http host: the
	// layer would travel in cleartext, so the hop is refused.
	r := newTestRegistry(t, regOpts{redirect: true, plainCDN: true})
	img := r.addOCIImage(testConfig, []byte("private layer"))
	_, err := r.puller(Options{}).Pull(context.Background(), r.ref(img.digest), "")
	if pe := pullErr(t, err); pe.Code != "redirect_insecure" {
		t.Fatalf("Code = %q (%v); want redirect_insecure", pe.Code, err)
	}
	if _, _, cdnAuth := r.snapshot(); len(cdnAuth) != 0 {
		t.Errorf("the http host was asked %d times", len(cdnAuth))
	}
}

func TestPullRefusesHTTPRealmOffLoopback(t *testing.T) {
	r := newTestRegistry(t, regOpts{auth: "bearer", user: "bob", pass: "pw", realm: "http://auth.example.invalid/token"})
	img := r.addOCIImage(testConfig, []byte("layer"))
	_, err := r.puller(Options{}).Pull(context.Background(), r.ref(img.digest), `{"username":"bob","password":"pw"}`)
	if pe := pullErr(t, err); pe.Code != "auth_failed" {
		t.Fatalf("Code = %q (%v); want auth_failed", pe.Code, err)
	}
}

func TestRegistrySchemeIsHTTPSOffLoopback(t *testing.T) {
	for host, want := range map[string]string{
		"registry-1.docker.io":  "https",
		"ghcr.io":               "https",
		"10.0.0.5:5000":         "https",
		"localhost.example.com": "https",
		"127.0.0.1.nip.io:5000": "https",
		"localhost":             "http",
		"localhost:5000":        "http",
		"127.0.0.1:5000":        "http",
		"127.1.2.3":             "http",
		"[::1]:5000":            "http",
		"[::1]":                 "http",
	} {
		s := &session{ref: Ref{Registry: host, Repository: "a", Digest: digestOf(nil)}}
		if got := s.url("blobs", digestOf(nil)); !strings.HasPrefix(got, want+"://"+host+"/v2/a/blobs/") {
			t.Errorf("url for %s = %s; want scheme %s", host, got, want)
		}
	}
	d := digestOf(nil)
	if got, err := ParseRef("[::1]:5000/a@" + d); err != nil || got.Registry != "[::1]:5000" {
		t.Errorf("ParseRef([::1]:5000/a) = %+v, %v", got, err)
	}
	for _, in := range []string{"[zz]:5000/a@" + d, "[::1/a@" + d} {
		if _, err := ParseRef(in); err == nil {
			t.Errorf("ParseRef(%q) accepted a malformed IPv6 host", in)
		}
	}
}

func TestRedirectPolicy(t *testing.T) {
	policy := redirectPolicy(nil)
	for _, c := range []struct {
		from, to string
		refused  bool
		keepAuth bool
	}{
		{"https://registry.example.com/v2/", "https://registry.example.com/b", false, true},
		{"https://registry.example.com/v2/", "https://cdn.example.net/b", false, false},
		{"https://registry.example.com:443/v2/", "https://registry.example.com:8443/b", false, false},
		{"http://127.0.0.1:5000/v2/", "http://127.0.0.1:5000/b", false, true},
		{"http://127.0.0.1:5000/v2/", "http://localhost:6000/b", false, false},
		{"http://[::1]:5000/v2/", "http://127.0.0.2:6000/b", false, false},
		{"https://127.0.0.1:5000/v2/", "http://127.0.0.1:6000/b", true, false},
		{"https://registry.example.com/v2/", "http://127.0.0.1:6000/b", true, false},
		{"https://registry.example.com/v2/", "http://cdn.example.net/b", true, false},
		{"http://127.0.0.1:5000/v2/", "http://cdn.example.net/b", true, false},
		{"https://registry.example.com/v2/", "ftp://cdn.example.net/b", true, false},
	} {
		prev, err := http.NewRequest(http.MethodGet, c.from, http.NoBody)
		if err != nil {
			t.Fatal(err)
		}
		req, err := http.NewRequest(http.MethodGet, c.to, http.NoBody)
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Authorization", "Basic x")
		err = policy(req, []*http.Request{prev})
		if refused := errors.Is(err, errInsecureRedirect); refused != c.refused || (err != nil && !refused) {
			t.Errorf("%s -> %s: err = %v; want refused %v", c.from, c.to, err, c.refused)
			continue
		}
		if !c.refused && (req.Header.Get("Authorization") != "") != c.keepAuth {
			t.Errorf("%s -> %s: Authorization kept = %v; want %v", c.from, c.to, !c.keepAuth, c.keepAuth)
		}
	}
}

// TestPullRefusesHTTPRealmForNonLoopbackRegistry pins that a plain-http token
// realm is accepted only when the registry is loopback too: an https
// registry naming an http realm on loopback must not get the credential sent
// in cleartext to whatever listens there.
func TestPullRefusesHTTPRealmForNonLoopbackRegistry(t *testing.T) {
	var asked int
	var mu sync.Mutex
	local := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		mu.Lock()
		asked++
		mu.Unlock()
		_, _ = w.Write([]byte(`{"token":"local"}`))
	}))
	defer local.Close()
	r := newTestRegistry(t, regOpts{auth: "bearer", user: "bob", pass: "pw", realm: local.URL + "/token"})
	img := r.addOCIImage(testConfig, []byte("layer"))
	_, err := r.puller(Options{}).Pull(context.Background(), r.ref(img.digest), `{"username":"bob","password":"pw"}`)
	if pe := pullErr(t, err); pe.Code != "auth_failed" {
		t.Fatalf("Code = %q (%v); want auth_failed", pe.Code, err)
	}
	mu.Lock()
	defer mu.Unlock()
	if asked != 0 {
		t.Fatalf("the loopback http realm was asked %d times", asked)
	}
}

// TestPullIgnoresBlobContentEncoding pins that a blob answer labelled
// Content-Encoding: gzip is stored as sent: the client asks for identity,
// so the transport never decodes a gzip layer into a false digest mismatch.
func TestPullIgnoresBlobContentEncoding(t *testing.T) {
	var gz bytes.Buffer
	zw := gzip.NewWriter(&gz)
	_, _ = zw.Write([]byte("layer contents"))
	_ = zw.Close()
	r := newTestRegistry(t, regOpts{gzipEncoded: true})
	img := r.addOCIImage(testConfig, gz.Bytes())
	p := r.puller(Options{})
	got, err := p.Pull(context.Background(), r.ref(img.digest), "")
	if err != nil {
		t.Fatalf("Pull: %v", err)
	}
	b, err := os.ReadFile(p.BlobPath(got.Layers[0].Digest))
	if err != nil || !bytes.Equal(b, gz.Bytes()) {
		t.Fatalf("stored layer differs from the sent bytes (%v)", err)
	}
}

// TestPullRefusesOversizeLayerBeforeDownload pins that a layer whose manifest
// size exceeds MaxLayerBytes is refused (too_large) before any blob is
// fetched.
func TestPullRefusesOversizeLayerBeforeDownload(t *testing.T) {
	r := newTestRegistry(t, regOpts{})
	img := r.addOCIImage(testConfig, []byte("ok"), []byte("too big"))
	_, err := r.puller(Options{MaxLayerBytes: 4}).Pull(context.Background(), r.ref(img.digest), "")
	if pe := pullErr(t, err); pe.Code != "too_large" {
		t.Fatalf("Code = %q (%v); want too_large", pe.Code, err)
	}
	if n := r.totalBlobGets(); n != 0 {
		t.Fatalf("%d blob GETs before the refusal, want none", n)
	}
	if _, err := r.puller(Options{MaxLayerBytes: 7}).Pull(context.Background(), r.ref(img.digest), ""); err != nil {
		t.Fatalf("Pull within the cap: %v", err)
	}
}

func TestReadTokenClampsExpiresIn(t *testing.T) {
	for in, want := range map[string]time.Duration{
		`{"token":"t","expires_in":1e300}`: maxTokenTTL,
		`{"token":"t","expires_in":9.3e9}`: maxTokenTTL,
		`{"token":"t","expires_in":300}`:   300 * time.Second,
		`{"token":"t","expires_in":-5}`:    defaultTokenTTL,
		`{"token":"t"}`:                    defaultTokenTTL,
	} {
		if _, ttl, err := readToken(strings.NewReader(in)); err != nil || ttl != want {
			t.Errorf("readToken(%s) ttl = %v, %v; want %v", in, ttl, err, want)
		}
	}
}
