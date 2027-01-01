package images

// Spike (Task 10 of the workload image deploy plan, spec §5.6 and §7): which
// identity does an image keep when the agent imports it with POST
// /images/load, in the classic and in the containerd image store? These
// live tests talk to a real Docker daemon and skip unless
// OP_TEST_DOCKER_ADDR names one (unix:///var/run/docker.sock or
// tcp://127.0.0.1:<port>). Each test runs only against the image store it
// is about and skips on the other.

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"op-ai-server-agent/internal/ociimage/ocitest"
	"os"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"
)

const (
	spikeTag              = "op-images.invalid/spike:t1"
	spikeMinAPI           = "1.41"
	containerdSnapshotter = "io.containerd.snapshotter.v1"

	mtIndex     = "application/vnd.oci.image.index.v1+json"
	mtManifest  = "application/vnd.oci.image.manifest.v1+json"
	mtConfig    = "application/vnd.oci.image.config.v1+json"
	mtLayerGzip = "application/vnd.oci.image.layer.v1.tar+gzip"
	mtLayerTar  = "application/vnd.oci.image.layer.v1.tar"
)

// spikeDaemon is a bare Engine API client for the daemon at
// OP_TEST_DOCKER_ADDR, speaking max(the engine's minimum, 1.41) as the
// agent's client does (ADR-197).
type spikeDaemon struct {
	http       *http.Client
	api        string
	arch       string
	containerd bool
}

func newSpikeDaemon(t *testing.T) *spikeDaemon {
	t.Helper()
	addr := os.Getenv("OP_TEST_DOCKER_ADDR")
	if addr == "" {
		t.Skip("OP_TEST_DOCKER_ADDR is not set")
	}
	u, err := url.Parse(addr)
	if err != nil {
		t.Fatalf("OP_TEST_DOCKER_ADDR: %v", err)
	}
	var network, target string
	switch u.Scheme {
	case "unix":
		network, target = "unix", u.Path
	case "tcp":
		network, target = "tcp", u.Host
	default:
		t.Fatalf("OP_TEST_DOCKER_ADDR: scheme %q is neither unix nor tcp", u.Scheme)
	}
	dialer := &net.Dialer{Timeout: 5 * time.Second}
	d := &spikeDaemon{http: &http.Client{
		Timeout: 2 * time.Minute,
		Transport: &http.Transport{
			DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
				return dialer.DialContext(ctx, network, target)
			},
		},
	}}

	var version struct {
		Version, APIVersion, MinAPIVersion, Os, Arch string
	}
	d.getJSON(t, "/version", &version) // unversioned: the engine's own answer
	// The JSON keys are ApiVersion/MinAPIVersion; decode is case-insensitive.
	d.api = spikeMinAPI
	if apiLess(spikeMinAPI, version.MinAPIVersion) {
		d.api = version.MinAPIVersion
	}
	if apiLess(version.APIVersion, d.api) {
		t.Fatalf("engine API %s ends below %s", version.APIVersion, d.api)
	}
	d.arch = version.Arch

	var info struct {
		Driver       string
		DriverStatus [][]string
	}
	d.getJSON(t, "/v"+d.api+"/info", &info)
	for _, pair := range info.DriverStatus {
		if slices.Contains(pair, containerdSnapshotter) {
			d.containerd = true
		}
	}
	t.Logf("RECORD daemon: engine %s (API %s..%s, spoken %s), %s/%s, driver %s, DriverStatus %v, containerd store %v",
		version.Version, version.MinAPIVersion, version.APIVersion, d.api, version.Os, version.Arch,
		info.Driver, info.DriverStatus, d.containerd)
	return d
}

// apiLess reports whether API version a is below b (major.minor).
func apiLess(a, b string) bool {
	am, an := splitAPI(a)
	bm, bn := splitAPI(b)
	return am < bm || (am == bm && an < bn)
}

func splitAPI(v string) (major, minor int) {
	ma, mi, _ := strings.Cut(v, ".")
	major, _ = strconv.Atoi(ma)
	minor, _ = strconv.Atoi(mi)
	return major, minor
}

func (d *spikeDaemon) do(t *testing.T, method, path string, body []byte) (status int, respBody []byte) {
	t.Helper()
	var r io.Reader
	if body != nil {
		r = bytes.NewReader(body)
	}
	req, err := http.NewRequest(method, "http://docker"+path, r)
	if err != nil {
		t.Fatal(err)
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/x-tar")
	}
	resp, err := d.http.Do(req)
	if err != nil {
		t.Fatalf("%s %s: %v", method, path, err)
	}
	defer resp.Body.Close()
	respBody, err = io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("%s %s: reading the body: %v", method, path, err)
	}
	return resp.StatusCode, respBody
}

func (d *spikeDaemon) getJSON(t *testing.T, path string, v any) {
	t.Helper()
	status, body := d.do(t, http.MethodGet, path, nil)
	if status != http.StatusOK {
		t.Fatalf("GET %s: HTTP %d: %s", path, status, body)
	}
	if err := json.Unmarshal(body, v); err != nil {
		t.Fatalf("GET %s: %v", path, err)
	}
}

// load posts an archive to /images/load. A load can fail after the 200
// header, so the JSON message stream is read for an error as well.
func (d *spikeDaemon) load(t *testing.T, archive []byte) (status int, stream, loadErr string) {
	t.Helper()
	status, body := d.do(t, http.MethodPost, "/v"+d.api+"/images/load?quiet=1", archive)
	if status != http.StatusOK {
		return status, "", string(body)
	}
	dec := json.NewDecoder(bytes.NewReader(body))
	var out strings.Builder
	for {
		var msg struct {
			Stream      string
			Error       string
			ErrorDetail struct{ Message string }
		}
		if err := dec.Decode(&msg); errors.Is(err, io.EOF) {
			break
		} else if err != nil {
			return status, out.String(), "undecodable load stream: " + string(body)
		}
		out.WriteString(msg.Stream)
		if msg.Error != "" {
			loadErr = msg.Error
		}
	}
	return status, strings.TrimSpace(out.String()), loadErr
}

type spikeInspect struct {
	ID          string `json:"Id"`
	RepoTags    []string
	RepoDigests []string
}

func (d *spikeDaemon) inspect(t *testing.T, ref string) (status int, img spikeInspect, raw []byte) {
	t.Helper()
	status, raw = d.do(t, http.MethodGet, "/v"+d.api+"/images/"+ref+"/json", nil)
	if status == http.StatusOK {
		if err := json.Unmarshal(raw, &img); err != nil {
			t.Fatalf("inspect %s: %v", ref, err)
		}
	}
	return status, img, raw
}

// remove force-removes ref; a missing image is fine.
func (d *spikeDaemon) remove(t *testing.T, ref string) {
	t.Helper()
	status, body := d.do(t, http.MethodDelete, "/v"+d.api+"/images/"+ref+"?force=1", nil)
	if status != http.StatusOK && status != http.StatusNotFound {
		t.Errorf("DELETE %s: HTTP %d: %s", ref, status, body)
	}
}

// spikeImage is a loadable one-layer linux image. ocitest.Image cannot be
// loaded into Docker as it is: its layer is a plain string (no tar, no
// gzip) and its config has no rootfs.diff_ids, which both image stores
// check against the unpacked layer. So the blobs are built here in the same
// shape, with the ocitest tar and digest helpers.
type spikeImage struct {
	layerTar, layerGzip       []byte
	layerTarHex, layerGzipHex string
	config                    []byte
	configHex                 string
	// manifest and index per layer form (gzip as stored, or uncompressed).
	manifest    map[bool][]byte
	manifestHex map[bool]string
	index       map[bool][]byte
	indexHex    map[bool]string
}

func mustJSON(t *testing.T, v any) []byte {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func newSpikeImage(t *testing.T, arch string) spikeImage {
	t.Helper()
	img := spikeImage{manifest: map[bool][]byte{}, manifestHex: map[bool]string{}, index: map[bool][]byte{}, indexHex: map[bool]string{}}
	img.layerTar = ocitest.Tar(t, ocitest.Entry{Name: "op-spike.txt", Body: []byte("workload image deploy spike\n")})
	var gz bytes.Buffer
	zw := gzip.NewWriter(&gz)
	if _, err := zw.Write(img.layerTar); err != nil {
		t.Fatal(err)
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	img.layerGzip = gz.Bytes()
	img.layerTarHex, img.layerGzipHex = ocitest.Hex(img.layerTar), ocitest.Hex(img.layerGzip)

	img.config = mustJSON(t, map[string]any{
		"architecture": arch, "os": "linux", "created": "2026-01-01T00:00:00Z",
		"config": map[string]any{"Cmd": []string{"/op-spike"}, "Labels": map[string]string{"org.opencontainers.image.title": "spike"}},
		"rootfs": map[string]any{"type": "layers", "diff_ids": []string{"sha256:" + img.layerTarHex}},
	})
	img.configHex = ocitest.Hex(img.config)

	for _, gzipped := range []bool{true, false} {
		layerMT, layer := mtLayerTar, img.layerTar
		if gzipped {
			layerMT, layer = mtLayerGzip, img.layerGzip
		}
		m := mustJSON(t, map[string]any{
			"schemaVersion": 2, "mediaType": mtManifest,
			"config": map[string]any{"mediaType": mtConfig, "digest": "sha256:" + img.configHex, "size": len(img.config)},
			"layers": []any{map[string]any{"mediaType": layerMT, "digest": "sha256:" + ocitest.Hex(layer), "size": len(layer)}},
		})
		img.manifest[gzipped], img.manifestHex[gzipped] = m, ocitest.Hex(m)
		// The index narrowed to the host platform's manifest descriptor.
		idx := mustJSON(t, map[string]any{
			"schemaVersion": 2, "mediaType": mtIndex,
			"manifests": []any{map[string]any{
				"mediaType": mtManifest, "digest": "sha256:" + img.manifestHex[gzipped], "size": len(m),
				"platform":    map[string]any{"os": "linux", "architecture": arch},
				"annotations": map[string]string{"io.containerd.image.name": spikeTag},
			}},
		})
		img.index[gzipped], img.indexHex[gzipped] = idx, ocitest.Hex(idx)
	}
	return img
}

func (img spikeImage) layer(gzipped bool) (hex string, data []byte) {
	if gzipped {
		return img.layerGzipHex, img.layerGzip
	}
	return img.layerTarHex, img.layerTar
}

func blobEntries(blobs map[string][]byte) []ocitest.Entry {
	hexes := make([]string, 0, len(blobs))
	for h := range blobs {
		hexes = append(hexes, h)
	}
	slices.Sort(hexes)
	es := []ocitest.Entry{{Name: "blobs/", Type: tar.TypeDir}, {Name: "blobs/sha256/", Type: tar.TypeDir}}
	for _, h := range hexes {
		es = append(es, ocitest.Entry{Name: "blobs/sha256/" + h, Body: blobs[h]})
	}
	return es
}

// dockerArchive is the classic store's docker-archive form: manifest.json
// names the config and the layer by their blob paths.
func (img spikeImage) dockerArchive(t *testing.T, gzipped bool) []byte {
	t.Helper()
	layerHex, layer := img.layer(gzipped)
	manifest := fmt.Sprintf(`[{"Config":"blobs/sha256/%s","RepoTags":[%q],"Layers":["blobs/sha256/%s"]}]`,
		img.configHex, spikeTag, layerHex)
	es := []ocitest.Entry{{Name: "manifest.json", Body: []byte(manifest)}}
	es = append(es, blobEntries(map[string][]byte{img.configHex: img.config, layerHex: layer})...)
	return ocitest.Tar(t, es...)
}

// ociLayout is the containerd store's form: an OCI layout whose index.json
// is narrowed to the host platform's manifest and names the image.
func (img spikeImage) ociLayout(t *testing.T, gzipped bool) []byte {
	t.Helper()
	layerHex, layer := img.layer(gzipped)
	es := []ocitest.Entry{
		{Name: "oci-layout", Body: []byte(`{"imageLayoutVersion":"1.0.0"}`)},
		{Name: "index.json", Body: img.index[gzipped]},
	}
	es = append(es, blobEntries(map[string][]byte{
		img.manifestHex[gzipped]: img.manifest[gzipped], img.configHex: img.config, layerHex: layer,
	})...)
	return ocitest.Tar(t, es...)
}

func layerForm(gzipped bool) string {
	if gzipped {
		return "gzip"
	}
	return "uncompressed"
}

// TestSpikeClassicStoreKeepsConfigDigest: a docker-archive load into the
// classic store yields an image whose ID is the config digest and which
// carries the tag from manifest.json.
func TestSpikeClassicStoreKeepsConfigDigest(t *testing.T) {
	d := newSpikeDaemon(t)
	if d.containerd {
		t.Skip("the daemon uses the containerd image store")
	}
	img := newSpikeImage(t, d.arch)
	id := "sha256:" + img.configHex
	t.Logf("RECORD fixture: config %s, layer gzip sha256:%s, layer tar sha256:%s", id, img.layerGzipHex, img.layerTarHex)

	for _, gzipped := range []bool{true, false} {
		t.Run(layerForm(gzipped), func(t *testing.T) {
			d.remove(t, id)
			t.Cleanup(func() { d.remove(t, id) })

			status, stream, loadErr := d.load(t, img.dockerArchive(t, gzipped))
			t.Logf("RECORD classic %s: POST /images/load HTTP %d, stream %q, error %q", layerForm(gzipped), status, stream, loadErr)
			if status != http.StatusOK || loadErr != "" {
				t.Fatalf("load failed: HTTP %d, %s", status, loadErr)
			}
			status, got, _ := d.inspect(t, id)
			t.Logf("RECORD classic %s: GET /images/%s/json HTTP %d, Id %s, RepoTags %v, RepoDigests %v",
				layerForm(gzipped), id, status, got.ID, got.RepoTags, got.RepoDigests)
			if status != http.StatusOK {
				t.Fatalf("inspect by config digest: HTTP %d", status)
			}
			if got.ID != id {
				t.Errorf("Id = %s, want the config digest %s", got.ID, id)
			}
			if !slices.Contains(got.RepoTags, spikeTag) {
				t.Errorf("RepoTags = %v, want %s", got.RepoTags, spikeTag)
			}
		})
	}
}

// TestSpikeContainerdStoreKeepsManifestDigest: an OCI layout load into the
// containerd store keeps the tag from the io.containerd.image.name
// annotation. It records whether the image ID is the manifest or the
// narrowed index digest, and checks that the config digest survives.
func TestSpikeContainerdStoreKeepsManifestDigest(t *testing.T) {
	d := newSpikeDaemon(t)
	if !d.containerd {
		t.Skip("the daemon uses the classic image store")
	}
	img := newSpikeImage(t, d.arch)
	config := "sha256:" + img.configHex

	for _, gzipped := range []bool{true, false} {
		t.Run(layerForm(gzipped), func(t *testing.T) {
			manifest, index := "sha256:"+img.manifestHex[gzipped], "sha256:"+img.indexHex[gzipped]
			t.Logf("RECORD fixture %s: manifest %s, narrowed index %s, config %s", layerForm(gzipped), manifest, index, config)
			d.remove(t, spikeTag)
			t.Cleanup(func() { d.remove(t, spikeTag) })

			status, stream, loadErr := d.load(t, img.ociLayout(t, gzipped))
			t.Logf("RECORD containerd %s: POST /images/load HTTP %d, stream %q, error %q", layerForm(gzipped), status, stream, loadErr)
			if status != http.StatusOK || loadErr != "" {
				t.Fatalf("load failed: HTTP %d, %s", status, loadErr)
			}
			status, got, raw := d.inspect(t, spikeTag)
			t.Logf("RECORD containerd %s: GET /images/%s/json HTTP %d, Id %s, RepoTags %v, RepoDigests %v",
				layerForm(gzipped), spikeTag, status, got.ID, got.RepoTags, got.RepoDigests)
			if status != http.StatusOK {
				t.Fatalf("inspect by tag: HTTP %d: %s", status, raw)
			}
			switch got.ID {
			case manifest:
				t.Logf("RECORD containerd %s: Id is the manifest digest", layerForm(gzipped))
			case index:
				t.Logf("RECORD containerd %s: Id is the narrowed index digest", layerForm(gzipped))
			default:
				t.Errorf("Id = %s, neither the manifest digest %s nor the narrowed index digest %s", got.ID, manifest, index)
			}
			if gotConfig := d.configDigest(t, got.ID); gotConfig != config {
				t.Errorf("inspected config digest = %s, want %s", gotConfig, config)
			}
		})
	}
}

// configDigest reads the config digest of the image with the given ID from
// the engine: it exports the image (GET /images/{id}/get) and reads the
// Config path of the export's manifest.json.
func (d *spikeDaemon) configDigest(t *testing.T, id string) string {
	t.Helper()
	status, body := d.do(t, http.MethodGet, "/v"+d.api+"/images/"+id+"/get", nil)
	if status != http.StatusOK {
		t.Fatalf("GET /images/%s/get: HTTP %d: %s", id, status, body)
	}
	tr := tar.NewReader(bytes.NewReader(body))
	for {
		h, err := tr.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			t.Fatalf("export of %s: %v", id, err)
		}
		if h.Name != "manifest.json" {
			continue
		}
		var m []struct{ Config string }
		if err := json.NewDecoder(tr).Decode(&m); err != nil || len(m) != 1 {
			t.Fatalf("export of %s: manifest.json: %v (%d entries)", id, err, len(m))
		}
		cfg := "sha256:" + strings.TrimPrefix(m[0].Config, "blobs/sha256/")
		t.Logf("RECORD export of %s: manifest.json Config %s", id, m[0].Config)
		return cfg
	}
	t.Fatalf("export of %s has no manifest.json", id)
	return ""
}
