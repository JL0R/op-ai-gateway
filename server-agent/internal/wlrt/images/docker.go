package images

import (
	"archive/tar"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"op-ai-server-agent/internal/ociimage"
	"op-ai-server-agent/internal/ocipull"
	"op-ai-server-agent/internal/wlrt/docker"
	"os"
	"path/filepath"
	"regexp"
	"strings"
)

// Docker image stores (DockerEntry.Store, StoreKind).
const (
	storeClassic    = "classic"
	storeContainerd = "containerd"
)

// annotationImageName is the OCI index annotation the containerd image
// store tags a loaded image with.
const annotationImageName = "io.containerd.image.name"

// dockerTagRE is Docker's tag grammar: a version that does not match cannot
// name the loaded image.
var dockerTagRE = regexp.MustCompile(`^[A-Za-z0-9_][A-Za-z0-9_.-]{0,127}$`)

// errLoadEnded ends the archive writer once the load returned.
var errLoadEnded = errors.New("images: the load ended")

// tagOf is the tag a load gives the image:
// op-images.invalid/<name>:<version>.
func tagOf(name, version string) string {
	return ociimage.RegistryHost + "/" + name + ":" + version
}

// dockerImport is the outcome of importDocker: the verified image ID, or
// loaded, the ID of whatever the load produced when the identity check
// failed ("" when unknown).
type dockerImport struct {
	store   string
	imageID string
	loaded  string
}

// importDocker streams the platform image pi of the layout dir below src to
// the daemon and checks the identity of what it loaded:
//
//   - classic store: a docker-archive (manifest.json with Config, RepoTags
//     and Layers); the image inspected as sha256:<config hex> must have the
//     config digest as its ID;
//   - containerd store: the OCI layout narrowed to the platform's manifest,
//     annotated with io.containerd.image.name; the image inspected by its
//     tag must have the platform manifest digest as its ID (Task 10 spike:
//     the narrowed index's digest is not the ID). That store has no config
//     digest to inspect; OpenPlatform verified the staged config instead.
//
// LoadTimeout bounds the load and the check (image.import_timeout). A failed
// check is image.import_mismatch with the loaded ID for the caller to remove.
func (s *Store) importDocker(ctx context.Context, src *os.Root, dir string, r Request, pi ociimage.PlatformImage) (dockerImport, error) {
	info, err := s.opts.Docker.Info(ctx)
	if err != nil {
		return dockerImport{}, s.dockerErr(ctx, ctx, err, "info")
	}
	out := dockerImport{store: storeClassic}
	if info.ContainerdStore {
		out.store = storeContainerd
	}
	s.setKind(out.store)

	tag := tagOf(r.Name, r.Version)
	lctx, cancel := context.WithTimeout(ctx, s.opts.LoadTimeout)
	defer cancel()
	pr, pw := io.Pipe()
	written := make(chan error, 1)
	go func() {
		var err error
		if out.store == storeContainerd {
			err = writeOCILayout(pw, src, dir, pi, tag)
		} else {
			err = writeDockerArchive(pw, src, dir, pi, tag)
		}
		_ = pw.CloseWithError(err)
		written <- err
	}()
	lerr := s.opts.Docker.LoadImage(lctx, pr)
	_ = pr.CloseWithError(errLoadEnded)
	if werr := <-written; lerr == nil && werr != nil {
		// The daemon answered before it had the whole archive.
		lerr = werr
	}
	if lerr != nil {
		return dockerImport{}, s.dockerErr(ctx, lctx, lerr, "load")
	}

	want, checkRef := r.Image.ConfigDigest, r.Image.ConfigDigest
	if out.store == storeContainerd {
		want, checkRef = r.Image.ManifestDigest, tag
	}
	got, err := s.opts.Docker.InspectImage(lctx, checkRef)
	switch {
	case err == nil && got.ID == want:
		out.imageID = want
		return out, nil
	case err == nil:
		out.loaded = got.ID
	case docker.ReasonOf(err) == docker.ReasonNotFound:
		// Whatever the load produced carries the tag.
		if g, terr := s.opts.Docker.InspectImage(lctx, tag); terr == nil {
			out.loaded = g.ID
		}
	default:
		return dockerImport{}, s.dockerErr(ctx, lctx, err, "inspect")
	}
	return out, &Error{Code: CodeImportMismatch}
}

// dockerErr maps a Docker failure of step to the import's error: the job's
// own ctx error as it is, image.import_timeout once lctx (the load's
// deadline) ended, image.import_failed otherwise. The reason class is
// logged, never the daemon's text.
func (s *Store) dockerErr(ctx, lctx context.Context, err error, step string) error {
	if ctx.Err() != nil {
		return ctx.Err()
	}
	if lctx.Err() != nil {
		return &Error{Code: CodeImportTimeout}
	}
	reason := docker.ReasonOf(err)
	if reason == "" {
		reason = "archive"
	}
	slog.Warn("images: the Docker import failed", "step", step, "reason", reason)
	return &Error{Code: CodeImportFailed}
}

// removeDocker removes the Docker image id after a failed import; an absent
// image is removed. It runs past the job's cancel, bounded by
// cleanupTimeout.
func (s *Store) removeDocker(ctx context.Context, id string) error {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), cleanupTimeout)
	defer cancel()
	err := s.opts.Docker.RemoveImage(ctx, id)
	if docker.ReasonOf(err) == docker.ReasonNotFound {
		return nil
	}
	return err
}

// blobsOf is the config and layer blobs of pi, each once, config first and
// layers in manifest order.
func blobsOf(pi ociimage.PlatformImage) []ociimage.Descriptor {
	out := []ociimage.Descriptor{pi.Config}
	seen := map[string]bool{pi.Config.Digest: true}
	for _, l := range pi.Layers {
		if !seen[l.Digest] {
			seen[l.Digest] = true
			out = append(out, l)
		}
	}
	return out
}

// blobPath is a digest's path in an archive and below a layout dir.
func blobPath(digest string) string {
	return "blobs/sha256/" + strings.TrimPrefix(digest, ocipull.DigestPrefix)
}

// writeDockerArchive writes the docker-archive of pi for the classic image
// store: manifest.json naming the config and the layers (manifest order) by
// their blob paths and the tag, then those blobs from the layout as staged.
func writeDockerArchive(w io.Writer, src *os.Root, dir string, pi ociimage.PlatformImage, tag string) error {
	layers := make([]string, len(pi.Layers))
	for i, l := range pi.Layers {
		layers[i] = blobPath(l.Digest)
	}
	manifest, err := json.Marshal([]struct {
		Config   string
		RepoTags []string
		Layers   []string
	}{{Config: blobPath(pi.Config.Digest), RepoTags: []string{tag}, Layers: layers}})
	if err != nil {
		return err
	}
	tw := tar.NewWriter(w)
	if err := writeFile(tw, "manifest.json", manifest); err != nil {
		return err
	}
	if err := writeBlobs(tw, src, dir, blobsOf(pi)); err != nil {
		return err
	}
	return tw.Close()
}

// writeOCILayout writes the OCI layout of pi for the containerd image store:
// oci-layout, an index.json that lists only the platform's manifest,
// annotated with the tag, and the manifest, config and layer blobs.
func writeOCILayout(w io.Writer, src *os.Root, dir string, pi ociimage.PlatformImage, tag string) error {
	platform := pi.Platform
	index, err := json.Marshal(struct {
		SchemaVersion int                   `json:"schemaVersion"`
		MediaType     string                `json:"mediaType"`
		Manifests     []ociimage.Descriptor `json:"manifests"`
	}{SchemaVersion: 2, MediaType: ocipull.MediaTypeOCIIndex, Manifests: []ociimage.Descriptor{{
		MediaType: pi.Manifest.MediaType, Digest: pi.Manifest.Digest, Size: pi.Manifest.Size,
		Platform: &platform, Annotations: map[string]string{annotationImageName: tag},
	}}})
	if err != nil {
		return err
	}
	tw := tar.NewWriter(w)
	if err := writeFile(tw, "oci-layout", []byte(ociimage.OCILayoutJSON)); err != nil {
		return err
	}
	if err := writeFile(tw, "index.json", index); err != nil {
		return err
	}
	if err := writeBlobs(tw, src, dir, append([]ociimage.Descriptor{pi.Manifest}, blobsOf(pi)...)); err != nil {
		return err
	}
	return tw.Close()
}

func writeFile(tw *tar.Writer, name string, data []byte) error {
	if err := tw.WriteHeader(&tar.Header{Name: name, Typeflag: tar.TypeReg, Mode: 0o644, Size: int64(len(data))}); err != nil {
		return err
	}
	_, err := tw.Write(data)
	return err
}

// writeBlobs writes the blobs/ and blobs/sha256/ directories and each blob
// of ds from the layout dir below src, exactly the size its descriptor
// names (OpenPlatform verified content and size before).
func writeBlobs(tw *tar.Writer, src *os.Root, dir string, ds []ociimage.Descriptor) error {
	for _, d := range []string{"blobs/", "blobs/sha256/"} {
		if err := tw.WriteHeader(&tar.Header{Name: d, Typeflag: tar.TypeDir, Mode: 0o755}); err != nil {
			return err
		}
	}
	for _, d := range ds {
		if err := writeBlob(tw, src, dir, d); err != nil {
			return err
		}
	}
	return nil
}

func writeBlob(tw *tar.Writer, src *os.Root, dir string, d ociimage.Descriptor) error {
	name := blobPath(d.Digest)
	f, err := src.Open(filepath.Join(dir, filepath.FromSlash(name)))
	if err != nil {
		return err
	}
	defer f.Close()
	if err := tw.WriteHeader(&tar.Header{Name: name, Typeflag: tar.TypeReg, Mode: 0o644, Size: d.Size}); err != nil {
		return err
	}
	_, err = io.CopyN(tw, f, d.Size)
	return err
}
