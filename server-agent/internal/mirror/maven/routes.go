// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package maven

import (
	"bytes"
	"context"
	"crypto/sha1" //nolint:gosec // maven-metadata.xml is checked against its published .sha1
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/http"
	"op-ai-server-agent/internal/mirror"
	"op-ai-server-agent/internal/mirror/store"
	"strings"
	"time"
)

const (
	// maxPath bounds a decoded request path.
	maxPath = 1024
	// maxAsc bounds a stored signature.
	maxAsc = 64 << 10

	metadataName   = "maven-metadata.xml"
	catalogName    = "archetype-catalog.xml"
	ascSuffix      = ".asc"
	ascBegin       = "-----BEGIN PGP SIGNATURE-----"
	codeBadRequest = "mirror.bad_request"

	ctypeXML  = "text/xml"
	ctypeText = "text/plain"

	// minArtifactSegments is the least segments of an artifact path:
	// group (one or more), artifact, version, file.
	minArtifactSegments = 4
)

var (
	errBadSidecar   = fmt.Errorf("%w: the sidecar holds no digest", mirror.ErrUpstream)
	errBadSignature = fmt.Errorf("%w: the signature is not an armored PGP signature", mirror.ErrUpstream)
	errMetadataSum  = fmt.Errorf("maven: maven-metadata.xml does not match its published SHA-1: %w", store.ErrIntegrity)
)

type metaTransform = func(body []byte, resp *http.Response) ([]byte, map[string]string, error)

type handler struct {
	env  mirror.Env
	base string
	// baseOnly is the source without redirect hosts, for the uncached
	// request of a metadata check.
	baseOnly mirror.Source
}

func (h *handler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		w.Header().Set("Allow", "GET, HEAD")
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	p := strings.TrimPrefix(r.URL.Path, "/")
	trimmed := strings.TrimSuffix(p, "/")
	if r.URL.RawQuery != "" || r.URL.ForceQuery || len(p) > maxPath || (trimmed != "" && !validPath(trimmed)) {
		mirror.WriteCode(w, http.StatusBadRequest, codeBadRequest)
		return
	}
	if trimmed != p || p == "" {
		notFound(w) // the root, a directory listing
		return
	}
	segs := strings.Split(p, "/")
	if notServed(segs) {
		notFound(w)
		return
	}
	h.route(w, r, p, segs)
}

// route answers a path that may be served by its last segment: the
// metadata, its computed sidecars, a sidecar or signature, an artifact.
func (h *handler) route(w http.ResponseWriter, r *http.Request, p string, segs []string) {
	last := segs[len(segs)-1]
	base, alg, isSidecar := sidecarAlg(last)
	switch {
	case last == metadataName && len(segs) > 1:
		h.serveMetadata(w, r, p)
	case isSidecar && base == metadataName && len(segs) > 1:
		h.serveMetadataDigest(w, r, strings.TrimSuffix(p, "."+alg), alg)
	case last == metadataName || (isSidecar && base == metadataName):
		notFound(w) // a repository-root metadata document
	case len(segs) < minArtifactSegments:
		notFound(w) // no artifact, so no sidecar or signature of one
	case isSidecar:
		h.serveSidecar(w, r, p, alg)
	case strings.HasSuffix(last, ascSuffix):
		h.serveAsc(w, r, p)
	default:
		h.serveArtifact(w, r, p)
	}
}

// notServed reports whether a path is never served: a snapshot (its
// version position -- the segment before the file, for an artifact, a
// sidecar and a version-level maven-metadata.xml alike -- ends in SNAPSHOT,
// any case, as Maven tells snapshots; group and artifact segments are never
// matched), the archetype catalog (and its sidecars), a first segment
// starting with "." (repository index directories).
func notServed(segs []string) bool {
	if strings.HasPrefix(segs[0], ".") {
		return true
	}
	last := segs[len(segs)-1]
	if last == catalogName || strings.HasPrefix(last, catalogName+".") {
		return true
	}
	return len(segs) >= 2 && isSnapshot(segs[len(segs)-2])
}

// serveMetadata answers the maven-metadata.xml at p: refreshed after 10
// minutes, checked against its published .sha1.
func (h *handler) serveMetadata(w http.ResponseWriter, r *http.Request, p string) {
	_, body, err := h.metadata(r.Context(), p, metadataTTL)
	if err != nil {
		writeError(w, err)
		return
	}
	serveBytes(w, r, ctypeXML, body)
}

// serveMetadataDigest answers the alg sidecar of the maven-metadata.xml at
// key: the digest of the stored copy (fetched only when none is held), with
// X-OP-Mirror-Key naming that copy's key.
func (h *handler) serveMetadataDigest(w http.ResponseWriter, r *http.Request, key, alg string) {
	_, body, err := h.metadata(r.Context(), key, heldTTL)
	if err != nil {
		writeError(w, err)
		return
	}
	w.Header().Set(mirror.HeaderKey, key)
	serveBytes(w, r, ctypeText, []byte(digestHex(alg, body)))
}

// metadata is Env.Meta of the maven-metadata.xml at key with its check.
func (h *handler) metadata(ctx context.Context, key string, ttl time.Duration) (store.Entry, []byte, error) {
	u := h.base + key
	return h.env.Meta(ctx, key, u, nil, ttl, h.checkMetadataSHA1(u))
}

// checkMetadataSHA1 is the transform of the maven-metadata.xml at u: its
// published .sha1 (publishedSHA1) must equal the body's SHA-1, else
// store.ErrIntegrity, so Meta keeps serving the last good copy; a body
// without a published .sha1 is accepted.
func (h *handler) checkMetadataSHA1(u string) metaTransform {
	return func(body []byte, resp *http.Response) ([]byte, map[string]string, error) {
		ctx := context.Background()
		if resp != nil && resp.Request != nil {
			ctx = resp.Request.Context()
		}
		want, published, err := h.publishedSHA1(ctx, u+".sha1")
		if err != nil {
			return nil, nil, err
		}
		sum := sha1.Sum(body) //nolint:gosec // see the import
		if published && want != hex.EncodeToString(sum[:]) {
			return nil, nil, errMetadataSum
		}
		return body, nil, nil
	}
}

// publishedSHA1 requests the sidecar at u uncached from the base host only:
// a 200 is its digest (one ParseSidecar refuses is errMetadataSum), a 404 or
// 410 is no published hash, any other answer or failure an upstream failure.
func (h *handler) publishedSHA1(ctx context.Context, u string) (want string, published bool, err error) {
	sr, err := h.env.Cache.Get(ctx, h.baseOnly, u, nil)
	if err != nil {
		if errors.Is(err, mirror.ErrUpstream) {
			return "", false, err
		}
		return "", false, fmt.Errorf("%w: %w", mirror.ErrUpstream, err)
	}
	defer sr.Body.Close()
	switch sr.StatusCode {
	case http.StatusOK:
	case http.StatusNotFound, http.StatusGone:
		return "", false, nil
	default:
		return "", false, mirror.ResponseError(h.baseOnly, sr)
	}
	raw, err := io.ReadAll(io.LimitReader(sr.Body, maxSidecar+1))
	if err != nil {
		return "", false, fmt.Errorf("%w: %w", mirror.ErrUpstream, err)
	}
	want, ok := ParseSidecar("sha1", raw)
	if !ok {
		return "", false, errMetadataSum
	}
	return want, true, nil
}

// serveSidecar answers the alg sidecar at p, stored as fetched.
func (h *handler) serveSidecar(w http.ResponseWriter, r *http.Request, p, alg string) {
	_, body, err := h.sidecar(r.Context(), p, alg)
	if err != nil {
		writeError(w, err)
		return
	}
	serveBytes(w, r, ctypeText, body)
}

// sidecar is Env.Meta of the alg sidecar at key, kept whatever its age; a
// body ParseSidecar refuses is an upstream failure and is not stored.
func (h *handler) sidecar(ctx context.Context, key, alg string) (store.Entry, []byte, error) {
	transform := func(body []byte, _ *http.Response) ([]byte, map[string]string, error) {
		if _, ok := ParseSidecar(alg, body); !ok {
			return nil, nil, errBadSidecar
		}
		return body, nil, nil
	}
	return h.env.Meta(ctx, key, h.base+key, nil, heldTTL, transform)
}

// serveAsc answers the signature at p: at most 64 KiB starting (after
// whitespace) with an armored PGP signature, kept whatever its age.
func (h *handler) serveAsc(w http.ResponseWriter, r *http.Request, p string) {
	transform := func(body []byte, _ *http.Response) ([]byte, map[string]string, error) {
		if len(body) > maxAsc || !bytes.HasPrefix(bytes.TrimLeft(body, " \t\r\n"), []byte(ascBegin)) {
			return nil, nil, errBadSignature
		}
		return body, nil, nil
	}
	_, body, err := h.env.Meta(r.Context(), p, h.base+p, nil, heldTTL, transform)
	if err != nil {
		writeError(w, err)
		return
	}
	serveBytes(w, r, ctypeText, body)
}

// serveArtifact answers the artifact at p: held verified, as stored; else
// fetched and verified against its .sha1 sidecar, else its .sha256. With
// neither published it is mirror.integrity_unknown and never requested.
func (h *handler) serveArtifact(w http.ResponseWriter, r *http.Request, p string) {
	if s, ok := h.env.HeldArtifact(p); ok {
		mirror.ServeStream(w, r, s)
		return
	}
	chk, err := h.artifactCheck(r.Context(), p)
	if err != nil {
		writeError(w, err)
		return
	}
	s, err := h.env.Cache.ArtifactChecked(r.Context(), h.env.Source, p, h.base+p, chk, h.env.Origin)
	if err != nil {
		writeError(w, err)
		return
	}
	mirror.ServeStream(w, r, s)
}

// artifactCheck returns the check of the artifact at p from its .sha1
// sidecar, else (on the .sha1's plain 404 or 410) its .sha256;
// mirror.ErrIntegrityUnknown when neither is published.
func (h *handler) artifactCheck(ctx context.Context, p string) (mirror.Check, error) {
	for _, alg := range [2]string{"sha1", "sha256"} {
		_, body, err := h.sidecar(ctx, p+"."+alg, alg)
		if isNotFound(err) {
			continue
		}
		if err != nil {
			return mirror.Check{}, err
		}
		// A copy a peer stored is not passed through the transform here.
		sum, ok := ParseSidecar(alg, body)
		if !ok {
			return mirror.Check{}, errBadSidecar
		}
		if alg == "sha1" {
			return mirror.Check{SHA1: sum}, nil
		}
		return mirror.Check{SHA256: sum}, nil
	}
	return mirror.Check{}, mirror.ErrIntegrityUnknown
}

// serveBytes answers body with ctype.
func serveBytes(w http.ResponseWriter, r *http.Request, ctype string, body []byte) {
	w.Header().Set("Content-Type", ctype)
	http.ServeContent(w, r, "", time.Time{}, bytes.NewReader(body))
}

// notFound is the plain native 404.
func notFound(w http.ResponseWriter) {
	http.Error(w, "not found", http.StatusNotFound)
}

// writeError answers err: an upstream 404 or 410 is a plain 404 (no
// miss-offline header, so a forwarder does not fail over), anything else
// the mirror's answer (a miss offline is a 404 with X-OP-Mirror:
// miss-offline).
func writeError(w http.ResponseWriter, err error) {
	if isNotFound(err) {
		notFound(w)
		return
	}
	mirror.WriteError(w, err)
}

// isNotFound reports whether err is an upstream 404 or 410.
func isNotFound(err error) bool {
	var se *mirror.StatusError
	return errors.As(err, &se) && (se.Status == http.StatusNotFound || se.Status == http.StatusGone)
}

// validPath reports whether p (decoded, without its leading slash) is made
// of segments of [A-Za-z0-9._+~-], none empty, "." or "..".
func validPath(p string) bool {
	for seg := range strings.SplitSeq(p, "/") {
		if seg == "." || seg == ".." || !allBytes(seg, pathByte) {
			return false
		}
	}
	return true
}

func pathByte(c byte) bool { return alnum(c) || strings.IndexByte("._+~-", c) >= 0 }
