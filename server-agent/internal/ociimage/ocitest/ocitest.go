// Package ocitest builds OCI image archives from in-memory blobs for tests.
// It imports nothing from ociimage so that package's own tests can use it.
package ocitest

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"testing"
)

const (
	mtManifest = "application/vnd.oci.image.manifest.v1+json"
	mtIndex    = "application/vnd.oci.image.index.v1+json"
	mtConfig   = "application/vnd.oci.image.config.v1+json"
	mtLayer    = "application/vnd.oci.image.layer.v1.tar+gzip"
)

// Entry is one tar entry. Type 0 is a regular file.
type Entry struct {
	Name     string
	Body     []byte
	Type     byte
	Linkname string
}

// Tar builds a tar archive of entries as given, without any validation.
func Tar(t testing.TB, entries ...Entry) []byte {
	t.Helper()
	var buf bytes.Buffer
	tw := tar.NewWriter(&buf)
	for _, e := range entries {
		typ := e.Type
		if typ == 0 {
			typ = tar.TypeReg
		}
		h := &tar.Header{Name: e.Name, Typeflag: typ, Mode: 0o644, Linkname: e.Linkname}
		if typ == tar.TypeReg {
			h.Size = int64(len(e.Body))
		}
		if typ == tar.TypeXGlobalHeader { // the writer takes nothing but records
			h = &tar.Header{Typeflag: typ, PAXRecords: map[string]string{"comment": "fixture"}}
		}
		if err := tw.WriteHeader(h); err != nil {
			t.Fatal(err)
		}
		if typ == tar.TypeReg {
			if _, err := tw.Write(e.Body); err != nil {
				t.Fatal(err)
			}
		}
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

// Hex is the sha256 of b as 64 lowercase hex characters.
func Hex(b []byte) string {
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

// Platform is one platform's manifest, config and layers of a Fixture.
type Platform struct {
	Name         string // os/arch or os/arch/variant
	ManifestHex  string
	ConfigHex    string
	LayerHex     string   // the first layer
	LayerHexes   []string // every layer, in manifest order
	ManifestData []byte
}

// Fixture is a set of blobs and the platform manifests among them.
type Fixture struct {
	t         testing.TB
	Blobs     map[string][]byte // sha256 hex -> content
	Platforms []Platform
}

func jsonOf(t testing.TB, v any) []byte {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func desc(mt string, b []byte) map[string]any {
	return map[string]any{"mediaType": mt, "digest": "sha256:" + Hex(b), "size": len(b)}
}

func split(name string) (os, arch, variant string) {
	p := strings.Split(name, "/")
	os, arch = p[0], p[1]
	if len(p) > 2 {
		variant = p[2]
	}
	return
}

// Image builds a fixture with one manifest, config and layer per platform
// name (os/arch[/variant]).
func Image(t testing.TB, platforms ...string) Fixture {
	t.Helper()
	f := Fixture{t: t, Blobs: map[string][]byte{}}
	for i, name := range platforms {
		os, arch, variant := split(name)
		cfg := map[string]any{
			"architecture": arch, "os": os, "created": "2026-01-01T00:00:00Z",
			"config": map[string]any{"Labels": map[string]string{"org.opencontainers.image.title": "fixture"}},
		}
		if variant != "" {
			cfg["variant"] = variant
		}
		configData := jsonOf(t, cfg)
		layerData := []byte(fmt.Sprintf("layer %d of %s", i, name))
		manifestData := jsonOf(t, map[string]any{
			"schemaVersion": 2, "mediaType": mtManifest,
			"config": desc(mtConfig, configData), "layers": []any{desc(mtLayer, layerData)},
		})
		p := Platform{
			Name: name, ManifestHex: Hex(manifestData), ConfigHex: Hex(configData), LayerHex: Hex(layerData),
			LayerHexes: []string{Hex(layerData)}, ManifestData: manifestData,
		}
		f.Blobs[p.ManifestHex], f.Blobs[p.ConfigHex], f.Blobs[p.LayerHex] = manifestData, configData, layerData
		f.Platforms = append(f.Platforms, p)
	}
	return f
}

// LoadableImage builds a fixture a Docker daemon can load (Image's cannot:
// its layer is no tar and its config has no rootfs.diff_ids). Per platform
// name (os/arch[/variant]) it holds two layers, each a real tar of one file
// stored gzip-compressed, and a config whose rootfs.diff_ids name the
// uncompressed tars in manifest order.
func LoadableImage(t testing.TB, platforms ...string) Fixture {
	t.Helper()
	return LoadableImageTitled(t, "fixture", platforms...)
}

// LoadableImageTitled is LoadableImage whose config label
// org.opencontainers.image.title and layer contents carry title, so fixtures
// of different titles share no blob.
func LoadableImageTitled(t testing.TB, title string, platforms ...string) Fixture {
	t.Helper()
	f := Fixture{t: t, Blobs: map[string][]byte{}}
	for _, name := range platforms {
		os, arch, variant := split(name)
		var layers []any
		var diffIDs, hexes []string
		for i := range 2 {
			raw := Tar(t, Entry{Name: fmt.Sprintf("op-fixture-%d.txt", i), Body: []byte(fmt.Sprintf("%s: layer %d of %s\n", title, i, name))})
			gz := gzipOf(t, raw)
			f.Blobs[Hex(gz)] = gz
			layers = append(layers, desc(mtLayer, gz))
			diffIDs = append(diffIDs, "sha256:"+Hex(raw))
			hexes = append(hexes, Hex(gz))
		}
		cfg := map[string]any{
			"architecture": arch, "os": os, "created": "2026-01-01T00:00:00Z",
			"config": map[string]any{"Cmd": []string{"/op-fixture"}, "Labels": map[string]string{"org.opencontainers.image.title": title}},
			"rootfs": map[string]any{"type": "layers", "diff_ids": diffIDs},
		}
		if variant != "" {
			cfg["variant"] = variant
		}
		configData := jsonOf(t, cfg)
		manifestData := jsonOf(t, map[string]any{
			"schemaVersion": 2, "mediaType": mtManifest,
			"config": desc(mtConfig, configData), "layers": layers,
		})
		p := Platform{
			Name: name, ManifestHex: Hex(manifestData), ConfigHex: Hex(configData), LayerHex: hexes[0],
			LayerHexes: hexes, ManifestData: manifestData,
		}
		f.Blobs[p.ManifestHex], f.Blobs[p.ConfigHex] = manifestData, configData
		f.Platforms = append(f.Platforms, p)
	}
	return f
}

// gzipOf compresses b deterministically (no name, no modification time).
func gzipOf(t testing.TB, b []byte) []byte {
	t.Helper()
	var buf bytes.Buffer
	zw := gzip.NewWriter(&buf)
	if _, err := zw.Write(b); err != nil {
		t.Fatal(err)
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

// WithManifest replaces the manifest of platform i by the result of mutate
// applied to the decoded manifest.
func (f Fixture) WithManifest(i int, mutate func(m map[string]any)) Fixture {
	f.t.Helper()
	out := Fixture{t: f.t, Blobs: map[string][]byte{}, Platforms: slices.Clone(f.Platforms)}
	for k, v := range f.Blobs {
		out.Blobs[k] = v
	}
	p := out.Platforms[i]
	var m map[string]any
	if err := json.Unmarshal(p.ManifestData, &m); err != nil {
		f.t.Fatal(err)
	}
	mutate(m)
	delete(out.Blobs, p.ManifestHex)
	p.ManifestData = jsonOf(f.t, m)
	p.ManifestHex = Hex(p.ManifestData)
	out.Blobs[p.ManifestHex] = p.ManifestData
	out.Platforms[i] = p
	return out
}

func (f Fixture) manifestDesc(p Platform, withPlatform bool) map[string]any {
	d := desc(mtManifest, p.ManifestData)
	if withPlatform {
		os, arch, variant := split(p.Name)
		pl := map[string]any{"os": os, "architecture": arch}
		if variant != "" {
			pl["variant"] = variant
		}
		d["platform"] = pl
	}
	return d
}

func indexDoc(t testing.TB, mt string, manifests []any) []byte {
	return jsonOf(t, map[string]any{"schemaVersion": 2, "mediaType": mt, "manifests": manifests})
}

func (f Fixture) blobEntries(skip ...string) []Entry {
	hexes := make([]string, 0, len(f.Blobs))
	for h := range f.Blobs {
		if !slices.Contains(skip, h) {
			hexes = append(hexes, h)
		}
	}
	slices.Sort(hexes)
	es := []Entry{{Name: "blobs/", Type: tar.TypeDir}, {Name: "blobs/sha256/", Type: tar.TypeDir}}
	for _, h := range hexes {
		es = append(es, Entry{Name: "blobs/sha256/" + h, Body: f.Blobs[h]})
	}
	return es
}

func layoutEntries(index []byte) []Entry {
	return []Entry{
		{Name: "oci-layout", Body: []byte(`{"imageLayoutVersion":"1.0.0"}`)},
		{Name: "index.json", Body: index},
	}
}

// BuildxEntries are the entries of a buildx type=oci archive: index.json
// lists the platform manifests directly.
func (f Fixture) BuildxEntries() []Entry {
	var ms []any
	for _, p := range f.Platforms {
		ms = append(ms, f.manifestDesc(p, true))
	}
	return append(layoutEntries(indexDoc(f.t, mtIndex, ms)), f.blobEntries()...)
}

// BuildxTar is BuildxEntries as a tar.
func (f Fixture) BuildxTar() []byte { return Tar(f.t, f.BuildxEntries()...) }

// ContainerdSaveTar is a docker save of the containerd image store:
// index.json points at an image index that lists the platform manifests and
// one attestation manifest. The layer blobs of the platforms named in
// missing are left out of the archive.
func (f Fixture) ContainerdSaveTar(missing ...string) []byte {
	blobs := map[string][]byte{}
	for k, v := range f.Blobs {
		blobs[k] = v
	}
	attLayer := []byte("attestation")
	attCfg := []byte(`{"architecture":"unknown","os":"unknown"}`)
	attManifest := jsonOf(f.t, map[string]any{
		"schemaVersion": 2, "mediaType": mtManifest,
		"config": desc(mtConfig, attCfg), "layers": []any{desc("application/vnd.in-toto+json", attLayer)},
	})
	blobs[Hex(attLayer)], blobs[Hex(attCfg)], blobs[Hex(attManifest)] = attLayer, attCfg, attManifest

	var ms []any
	var skip []string
	for _, p := range f.Platforms {
		ms = append(ms, f.manifestDesc(p, true))
		if slices.Contains(missing, p.Name) {
			skip = append(skip, p.LayerHex)
		}
	}
	ad := desc(mtManifest, attManifest)
	ad["platform"] = map[string]any{"os": "unknown", "architecture": "unknown"}
	ad["annotations"] = map[string]string{"vnd.docker.reference.type": "attestation-manifest"}
	ms = append(ms, ad)
	inner := indexDoc(f.t, mtIndex, ms)
	blobs[Hex(inner)] = inner

	full := Fixture{t: f.t, Blobs: blobs}
	es := layoutEntries(indexDoc(f.t, mtIndex, []any{desc(mtIndex, inner)}))
	es = append(es, Entry{Name: "manifest.json", Body: []byte("[]")}, Entry{Name: "repositories", Body: []byte("{}")})
	return Tar(f.t, append(es, full.blobEntries(skip...)...)...)
}

// DockerSaveClassicTar is a docker save of Docker 25+ with the classic image
// store: index.json holds one manifest without a platform, next to
// manifest.json and repositories.
func (f Fixture) DockerSaveClassicTar() []byte {
	p := f.Platforms[0]
	es := layoutEntries(indexDoc(f.t, mtIndex, []any{f.manifestDesc(p, false)}))
	es = append(es, Entry{Name: "manifest.json", Body: []byte(`[{"Config":"x"}]`)}, Entry{Name: "repositories", Body: []byte("{}")})
	return Tar(f.t, append(es, f.blobEntries()...)...)
}
