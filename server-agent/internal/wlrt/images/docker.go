package images

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"op-ai-server-agent/internal/ociimage"
	"op-ai-server-agent/internal/ocipull"
	"op-ai-server-agent/internal/wlrt/docker"
	"os"
	"regexp"
	"strings"
)

// Docker image stores (DockerEntry.Store, StoreKind).
const (
	storeClassic    = "classic"
	storeContainerd = "containerd"
)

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
	f := imageLogFields{Image: r.Name, Version: r.Version, Job: r.JobID}
	info, err := s.opts.Docker.Info(ctx)
	if err != nil {
		return dockerImport{}, s.dockerErr(ctx, ctx, err, "info", f)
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
			err = ociimage.WriteOCIArchive(pw, src, dir, pi, tag)
		} else {
			err = ociimage.WriteDockerArchive(pw, src, dir, pi, tag)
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
		s.cleanupTag(ctx, out.entry, f)
		return dockerImport{}, s.dockerErr(ctx, lctx, lerr, "load", f)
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
		s.cleanupTag(ctx, out.entry, f)
		return dockerImport{}, s.dockerErr(ctx, lctx, err, "inspect", f)
	}
	return dockerImport{loaded: out.loaded}, &Error{Code: CodeImportMismatch}
}

// cleanupTag removes the tag of d when a failed load or check left it on an
// image (the daemon may finish a load the agent stopped waiting for), under
// dropDocker's rules: never an image another entry holds. Best effort,
// bounded by cleanupTimeout past the job's cancel. A load that lands after
// this check stays tagged and untracked until a later import of the same
// reference loads over it.
func (s *Store) cleanupTag(ctx context.Context, d DockerEntry, f imageLogFields) {
	cctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), cleanupTimeout)
	defer cancel()
	got, err := s.opts.Docker.InspectImage(cctx, d.Tag)
	if err != nil {
		return
	}
	d.ImageID = got.ID
	if err := s.dropDocker(cctx, "", d); err != nil {
		f.Code = "docker:" + reasonOf(err)
		logImageStep(slog.LevelWarn, "stale tag not removed", f)
	}
}

// dockerErr maps a Docker failure of step to the import's error: the job's
// own ctx error as it is, image.import_timeout once lctx (the load's
// deadline) ended, image.import_failed otherwise. The reason class is
// logged, never the daemon's text.
func (s *Store) dockerErr(ctx, lctx context.Context, err error, step string, f imageLogFields) error {
	if ctx.Err() != nil {
		return ctx.Err()
	}
	if lctx.Err() != nil {
		return &Error{Code: CodeImportTimeout}
	}
	reason := reasonOf(err)
	if reason == "other" {
		reason = "archive"
	}
	f.Code = "docker:" + reason
	logImageStep(slog.LevelWarn, "docker "+step+" failed", f)
	return &Error{Code: CodeImportFailed}
}

// reasonOf is the Docker failure's reason class, "other" when err carries
// none.
func reasonOf(err error) string {
	if r := docker.ReasonOf(err); r != "" {
		return r
	}
	return "other"
}
