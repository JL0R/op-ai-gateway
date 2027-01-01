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

// dockerTagRE is Docker's tag grammar. A storage segment (the version) may
// start with "-", which it refuses.
var dockerTagRE = regexp.MustCompile(`^[A-Za-z0-9_][A-Za-z0-9_.-]{0,127}$`)

// errLoadEnded ends the archive writer once the load returned.
var errLoadEnded = errors.New("images: the load ended")

// dockerTag is the tag a load gives the image:
// op-images.invalid/<name>:<version>, or, for a version Docker's tag grammar
// refuses, op-images.invalid/<name>:idx-<index digest hex>: deterministic,
// valid, and unique per reference. The tag only names the image for
// collection; starts and identity checks go by digest.
func dockerTag(name, version, indexDigest string) string {
	if dockerTagRE.MatchString(version) {
		return ociimage.RegistryHost + "/" + name + ":" + version
	}
	return ociimage.RegistryHost + "/" + name + ":idx-" + strings.TrimPrefix(indexDigest, ocipull.DigestPrefix)
}

// dockerImport is the outcome of importDocker: the verified image, or
// loaded, whatever the load produced when the identity check failed (nil
// when unknown).
type dockerImport struct {
	entry  DockerEntry
	loaded *DockerEntry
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
// check is image.import_mismatch with the loaded image for the caller to
// remove. After a failed load, a tag that landed anyway is removed
// (cleanupTag).
func (s *Store) importDocker(ctx context.Context, src *os.Root, dir string, r Request, pi ociimage.PlatformImage) (dockerImport, error) {
	info, err := s.opts.Docker.Info(ctx)
	if err != nil {
		return dockerImport{}, s.dockerErr(ctx, ctx, err, "info")
	}
	out := dockerImport{entry: DockerEntry{Store: storeClassic, Tag: dockerTag(r.Name, r.Version, r.Image.IndexDigest)}}
	if info.ContainerdStore {
		out.entry.Store = storeContainerd
	}
	s.setInfo(out.entry.Store, info.DockerRootDir)

	tag := out.entry.Tag
	lctx, cancel := context.WithTimeout(ctx, s.opts.LoadTimeout)
	defer cancel()
	pr, pw := io.Pipe()
	written := make(chan error, 1)
	go func() {
		var err error
		if out.entry.Store == storeContainerd {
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
		s.cleanupTag(ctx, out.entry)
		return dockerImport{}, s.dockerErr(ctx, lctx, lerr, "load")
	}

	want, checkRef := r.Image.ConfigDigest, r.Image.ConfigDigest
	if out.entry.Store == storeContainerd {
		want, checkRef = r.Image.ManifestDigest, tag
	}
	got, err := s.opts.Docker.InspectImage(lctx, checkRef)
	switch {
	case err == nil && got.ID == want:
		out.entry.ImageID = want
		return out, nil
	case err == nil:
		out.loaded = &DockerEntry{Store: out.entry.Store, ImageID: got.ID, Tag: tag}
	case docker.ReasonOf(err) == docker.ReasonNotFound:
		// Whatever the load produced carries the tag.
		if g, terr := s.opts.Docker.InspectImage(lctx, tag); terr == nil {
			out.loaded = &DockerEntry{Store: out.entry.Store, ImageID: g.ID, Tag: tag}
		}
	default:
		s.cleanupTag(ctx, out.entry)
		return dockerImport{}, s.dockerErr(ctx, lctx, err, "inspect")
	}
	return dockerImport{loaded: out.loaded}, &Error{Code: CodeImportMismatch}
}

// cleanupTag removes the tag of d when a failed load or check left it on an
// image (the daemon may finish a load the agent stopped waiting for), under
// dropDocker's rules: never an image another entry holds. Best effort,
// bounded by cleanupTimeout past the job's cancel. A load that lands after
// this check stays tagged and untracked until a later import of the same
// reference loads over it.
func (s *Store) cleanupTag(ctx context.Context, d DockerEntry) {
	cctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), cleanupTimeout)
	defer cancel()
	got, err := s.opts.Docker.InspectImage(cctx, d.Tag)
	if err != nil {
		return
	}
	d.ImageID = got.ID
	if err := s.dropDocker(cctx, "", d); err != nil {
		slog.Warn("images: a tag a failed load left could not be removed", "reason", docker.ReasonOf(err))
	}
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
