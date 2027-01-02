package images

// Live tests of the Docker import (spec §5.6): Store.Import through the real
// docker.Client against the daemon at OP_TEST_DOCKER_ADDR
// (unix:///var/run/docker.sock or tcp://127.0.0.1:<port>). They skip when
// the variable is unset, and each runs only against the image store it is
// about. The identities they pin are the Task 10 spike's: the classic store
// keeps the config digest as the image ID, the containerd store the
// platform manifest digest (not the narrowed index's).

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/url"
	"op-ai-server-agent/internal/ociimage/ocitest"
	"op-ai-server-agent/internal/wlrt/docker"
	"os"
	"slices"
	"strings"
	"testing"
	"time"
)

// liveDaemon connects the client to OP_TEST_DOCKER_ADDR and reads the
// daemon's architecture and image store.
func liveDaemon(t *testing.T) (c *docker.Client, arch string, containerd bool) {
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
	dial := func(ctx context.Context, _, _ string) (net.Conn, error) {
		d := net.Dialer{Timeout: 5 * time.Second}
		return d.DialContext(ctx, network, target)
	}
	c = docker.New(target, dial)
	info, err := c.Info(t.Context())
	if err != nil {
		t.Fatalf("GET /info: %v", err)
	}

	// The architecture only the unversioned GET /version reports.
	hc := &http.Client{Timeout: 10 * time.Second, Transport: &http.Transport{DialContext: dial}}
	req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, "http://docker/version", http.NoBody)
	if err != nil {
		t.Fatal(err)
	}
	resp, err := hc.Do(req)
	if err != nil {
		t.Fatalf("GET /version: %v", err)
	}
	defer resp.Body.Close()
	var version struct{ Version, APIVersion, Arch string }
	if err := json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&version); err != nil {
		t.Fatalf("GET /version: %v", err)
	}
	t.Logf("RECORD daemon: engine %s, API %s, arch %s, containerd store %v, root dir set %v",
		version.Version, version.APIVersion, version.Arch, info.ContainerdStore, info.DockerRootDir != "")
	if version.Arch != "amd64" && version.Arch != "arm64" {
		t.Skipf("the daemon's architecture %q is not an image platform", version.Arch)
	}
	return c, version.Arch, info.ContainerdStore
}

// countingDocker is the real client with each load logged to calls.
type countingDocker struct {
	*docker.Client
	calls *calls
}

func (d countingDocker) LoadImage(ctx context.Context, tar io.Reader) error {
	d.calls.add("docker.load")
	return d.Client.LoadImage(ctx, tar)
}

func TestLiveImportClassic(t *testing.T) { liveImport(t, false) }

func TestLiveImportContainerd(t *testing.T) { liveImport(t, true) }

// liveImport imports a two-platform, two-layer image's daemon platform,
// checks its identity in the daemon, imports it again (no load), and
// collects it; then an image Docker cannot load (HTTP 200 with the error in
// the message stream) fails image.import_failed.
func liveImport(t *testing.T, containerd bool) {
	client, arch, isContainerd := liveDaemon(t)
	if isContainerd != containerd {
		t.Skipf("the daemon's image store is not the one under test (containerd %v)", isContainerd)
	}
	store := map[bool]string{false: storeClassic, true: storeContainerd}[containerd]
	c := &calls{}
	ts := newTestStore(t, countingDocker{Client: client, calls: c}, nil, c)
	platform := "linux/" + arch
	f := ocitest.LoadableImageTitled(t, "op591-live-"+store, "linux/amd64", "linux/arm64")
	r := ts.stage(t, f, "job-live", "op591-live", "t13", platform)
	tag := tagOf(r)
	want := r.Image.ConfigDigest
	if containerd {
		want = r.Image.ManifestDigest
	}
	cleanup := func() {
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		_ = client.RemoveImage(ctx, tag)
		_ = client.RemoveImage(ctx, want)
	}
	cleanup()
	t.Cleanup(cleanup)
	t.Logf("RECORD fixture %s: index %s, manifest %s, config %s", platform, r.Image.IndexDigest, r.Image.ManifestDigest, r.Image.ConfigDigest)

	var phases []string
	if err := ts.Import(t.Context(), r, func(p string) { phases = append(phases, p) }); err != nil {
		t.Fatalf("Import: %v", err)
	}
	if !slices.Equal(phases, []string{StateImporting}) {
		t.Errorf("phases %v", phases)
	}
	if ts.StoreKind() != store {
		t.Errorf("StoreKind = %q, want %q", ts.StoreKind(), store)
	}
	id, ok := ts.DockerImage(refOf(r))
	t.Logf("RECORD %s: DockerImage %s %v", store, id, ok)
	if !ok || id != want {
		t.Fatalf("DockerImage = %q %v, want %s", id, ok, want)
	}
	if e := ts.entry(refOf(r)); e == nil || e.Docker.Store != store {
		t.Errorf("entry %+v", e)
	}

	byTag, err := client.InspectImage(t.Context(), tag)
	t.Logf("RECORD %s: inspect %s: Id %s, config digest %q, err %v", store, tag, byTag.ID, byTag.ConfigDigest, err)
	if err != nil || byTag.ID != want {
		t.Errorf("inspect by tag: %+v %v, want Id %s", byTag, err, want)
	}
	byConfig, err := client.InspectImage(t.Context(), r.Image.ConfigDigest)
	t.Logf("RECORD %s: inspect %s: Id %s, reason %q", store, r.Image.ConfigDigest, byConfig.ID, docker.ReasonOf(err))
	if containerd {
		// The containerd store cannot look an image up by its config digest
		// and reports none.
		if docker.ReasonOf(err) != docker.ReasonNotFound || byTag.ConfigDigest != "" {
			t.Errorf("containerd: inspect by config digest %+v %v; config digest by tag %q", byConfig, err, byTag.ConfigDigest)
		}
	} else if err != nil || byConfig.ID != want || byConfig.ConfigDigest != want {
		t.Errorf("classic: inspect by config digest %+v %v", byConfig, err)
	}

	if err := ts.reopen(t).Import(t.Context(), r, nil); err != nil {
		t.Fatalf("second Import: %v", err)
	}
	if n := c.count("docker.load"); n != 1 {
		t.Errorf("%d loads, want 1 (the second Import finds the image)", n)
	}
	ts.Reverify(t.Context())
	if st := ts.Status([]string{refOf(r)}); st[0].State != StatePresent {
		t.Errorf("Status = %+v", st)
	}

	ts.Collect(t.Context(), nil)
	if !slices.Contains(c.all(), "remove job-live") || ts.entry(refOf(r)) != nil {
		t.Errorf("calls %v: not collected", c.all())
	}
	if _, err := client.InspectImage(t.Context(), want); docker.ReasonOf(err) != docker.ReasonNotFound {
		t.Errorf("the collected image still inspects: %v", err)
	}

	t.Run("shared image", func(t *testing.T) {
		// Two references, one image ID: the first collection only untags,
		// the second deletes the image. Nothing is forced.
		sf := ocitest.LoadableImageTitled(t, "op591-live-shared-"+store, "linux/amd64", "linux/arm64")
		a := ts.stage(t, sf, "job-sa", "op591-live-sa", "t13", platform)
		b := ts.stage(t, sf, "job-sb", "op591-live-sb", "t13", platform)
		id := a.Image.ConfigDigest
		if containerd {
			id = a.Image.ManifestDigest
		}
		rm := func() {
			ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
			defer cancel()
			_ = client.RemoveImage(ctx, tagOf(a))
			_ = client.RemoveImage(ctx, tagOf(b))
		}
		rm()
		t.Cleanup(rm)
		ts.mustImport(t, a)
		ts.mustImport(t, b)
		ts.Collect(t.Context(), []string{refOf(b)})
		if _, err := client.InspectImage(t.Context(), tagOf(a)); docker.ReasonOf(err) != docker.ReasonNotFound {
			t.Errorf("the first reference's tag is still there: %v", err)
		}
		if got, err := client.InspectImage(t.Context(), id); err != nil || got.ID != id {
			t.Fatalf("the shared image went with the first reference: %+v %v", got, err)
		}
		ts.Collect(t.Context(), nil)
		_, err := client.InspectImage(t.Context(), id)
		t.Logf("RECORD %s: shared image %s after both collections: reason %q", store, id, docker.ReasonOf(err))
		if docker.ReasonOf(err) != docker.ReasonNotFound {
			t.Errorf("the shared image outlived both references: %v", err)
		}
	})

	t.Run("unloadable image", func(t *testing.T) {
		// ocitest.Image's layer is no tar and its config has no
		// rootfs.diff_ids.
		bad := ts.stage(t, ocitest.Image(t, platform), "job-bad", "op591-live-bad", "t13", platform)
		badTag := tagOf(bad)
		rm := func() {
			ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
			defer cancel()
			_ = client.RemoveImage(ctx, badTag)
		}
		rm()
		t.Cleanup(rm)
		err := ts.Import(t.Context(), bad, nil)
		t.Logf("RECORD %s: unloadable image: %v", store, err)
		if !containerd {
			// The classic store answers HTTP 200 with the error in the
			// message stream (Task 10).
			if code := codeOf(t, err); code != CodeImportFailed {
				t.Errorf("code = %q, want %s", code, CodeImportFailed)
			}
			if _, ok := ts.DockerImage(refOf(bad)); ok {
				t.Error("DockerImage answers for an image that did not load")
			}
			return
		}
		// Observed on Docker 29.10.2: the containerd store takes this image
		// at load without an error; it does not check the layers there.
		if err != nil {
			t.Fatalf("containerd: Import = %v", err)
		}
		if id, ok := ts.DockerImage(refOf(bad)); !ok || id != bad.Image.ManifestDigest {
			t.Errorf("containerd: DockerImage = %q %v", id, ok)
		}
		ts.Collect(t.Context(), nil)
		if _, err := client.InspectImage(t.Context(), badTag); docker.ReasonOf(err) != docker.ReasonNotFound {
			t.Errorf("containerd: the collected image still inspects: %v", err)
		}
	})

	t.Run("load error", func(t *testing.T) {
		brokenTag := "op-images.invalid/op591-live-broken:t13"
		t.Cleanup(func() {
			ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
			defer cancel()
			_ = client.RemoveImage(ctx, brokenTag)
		})
		var entries []ocitest.Entry
		if containerd {
			// An OCI layout without its index.json. (Observed on Docker
			// 29.10.2: that store loads, and tags, an index whose manifest
			// blob is absent or does not match its digest, or whose
			// manifest names an absent config, without any error.)
			entries = []ocitest.Entry{{Name: "oci-layout", Body: []byte(`{"imageLayoutVersion":"1.0.0"}`)}}
		} else {
			// An archive that names a config blob it does not carry.
			manifest := `[{"Config":"blobs/sha256/` + strings.Repeat("0", 64) + `","RepoTags":["` + brokenTag + `"],"Layers":[]}]`
			entries = []ocitest.Entry{{Name: "manifest.json", Body: []byte(manifest)}}
		}
		err := client.LoadImage(t.Context(), bytes.NewReader(ocitest.Tar(t, entries...)))
		t.Logf("RECORD %s: broken archive: reason %q", store, docker.ReasonOf(err))
		// Both stores answer HTTP 200 with the error in the message stream.
		if docker.ReasonOf(err) != docker.ReasonImageLoadFailed {
			t.Errorf("LoadImage of a broken archive = %v, want %s", err, docker.ReasonImageLoadFailed)
		}
	})
}
