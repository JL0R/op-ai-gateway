// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package ocipull

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime"
	"net/http"
	"runtime"
	"slices"
	"sync"
	"time"
)

// Media types the puller accepts.
const (
	MediaTypeOCIIndex           = "application/vnd.oci.image.index.v1+json"
	MediaTypeDockerManifestList = "application/vnd.docker.distribution.manifest.list.v2+json"
	MediaTypeOCIManifest        = "application/vnd.oci.image.manifest.v1+json"
	MediaTypeDockerManifest     = "application/vnd.docker.distribution.manifest.v2+json"
	MediaTypeOCIConfig          = "application/vnd.oci.image.config.v1+json"
	MediaTypeDockerConfig       = "application/vnd.docker.container.image.v1+json"
	MediaTypeOCILayer           = "application/vnd.oci.image.layer.v1.tar"
	MediaTypeOCILayerGzip       = "application/vnd.oci.image.layer.v1.tar+gzip"
	MediaTypeOCILayerZstd       = "application/vnd.oci.image.layer.v1.tar+zstd"
	MediaTypeDockerLayerGzip    = "application/vnd.docker.image.rootfs.diff.tar.gzip"
)

// ReasonImagePullFailed is the Reason of every PullError.
const ReasonImagePullFailed = "image_pull_failed"

// PullError codes: stable, never a path, a host or a credential.
const (
	codeRefInvalid        = "ref_invalid"
	codeUnpinned          = "unpinned"
	codeRegistryAuthBad   = "registry_auth_invalid"
	codeAuthFailed        = "auth_failed"
	codeNotFound          = "not_found"
	codeRegistryError     = "registry_error"
	codeRegistryUnreach   = "registry_unreachable"
	codeCanceled          = "canceled"
	codePlatformMissing   = "platform_missing"
	codeDigestMismatch    = "digest_mismatch"
	codeMediaType         = "media_type"
	codeTooLarge          = "too_large"
	codeStorage           = "storage"
	codeManifestInvalid   = "manifest_invalid"
	codeDigestUnsupported = "digest_unsupported"
	codeConfigInvalid     = "config_invalid"
	codeRedirectInsecure  = "redirect_insecure"
)

const (
	maxManifestBytes    = 4 << 20
	maxConfigBytes      = 4 << 20
	defaultOS           = "linux"
	arm64               = "arm64"
	arm64DefaultVariant = "v8"
)

var (
	// ErrPlatformMissing: the index lists no manifest for the host platform.
	ErrPlatformMissing = errors.New("ocipull: image has no manifest for the host platform")
	// ErrDigestMismatch: a manifest or blob is not what its digest (or size)
	// says.
	ErrDigestMismatch = errors.New("ocipull: content does not match its digest")
	// ErrUnpinned: the reference is not pinned to a sha256 digest.
	ErrUnpinned = errors.New("ocipull: image reference is not pinned to a sha256 digest")
	// ErrMediaType: a manifest, config or layer has a media type the puller
	// does not take (foreign and non-distributable layers included).
	ErrMediaType = errors.New("ocipull: unsupported media type")
)

// PullError is every error of Pull. Reason is always image_pull_failed;
// Code says why (e.g. "auth_failed", "digest_mismatch"); Err is the cause,
// one of the Err* sentinels where one applies.
type PullError struct {
	Reason, Code string
	Err          error
}

func (e *PullError) Error() string {
	if e.Err == nil {
		return "ocipull: " + e.Reason + " (" + e.Code + ")"
	}
	return "ocipull: " + e.Reason + " (" + e.Code + "): " + e.Err.Error()
}

func (e *PullError) Unwrap() error { return e.Err }

func fail(code string, err error) *PullError {
	return &PullError{Reason: ReasonImagePullFailed, Code: code, Err: err}
}

// transportError is the PullError of a failed round trip: the context's
// own error when it is done, else registry_unreachable.
func transportError(ctx context.Context, err error) *PullError {
	if ctx.Err() != nil {
		return fail(codeCanceled, ctx.Err())
	}
	if errors.Is(err, errInsecureRedirect) {
		return fail(codeRedirectInsecure, err)
	}
	return fail(codeRegistryUnreach, err)
}

// statusError is the PullError of an unexpected HTTP status.
func statusError(what string, status int) *PullError {
	err := fmt.Errorf("registry answered %d for the %s", status, what)
	switch status {
	case http.StatusUnauthorized, http.StatusForbidden:
		return fail(codeAuthFailed, err)
	case http.StatusNotFound:
		return fail(codeNotFound, err)
	default:
		return fail(codeRegistryError, err)
	}
}

// Options configures a Puller. Dir is workload_vm_dir (blobs go to
// <Dir>/blobs/sha256). Client nil is http.DefaultClient. OS "" is linux,
// Arch "" is runtime.GOARCH; Variant "" takes "v8" or no variant on arm64
// and no variant elsewhere. Now nil is time.Now. MaxLayerBytes > 0 refuses
// (too_large) an image with a layer larger than that, by its manifest size,
// before any layer is fetched.
type Options struct {
	Dir               string
	Client            *http.Client
	OS, Arch, Variant string
	Now               func() time.Time
	MaxLayerBytes     int64
}

// Layer is one layer of an image, as its manifest lists it.
type Layer struct {
	Digest, MediaType string
	Size              int64
}

// Config is the run configuration of an image's config blob. ExposedPorts
// are the "<port>/<proto>" keys, sorted.
type Config struct {
	Entrypoint, Cmd, Env []string
	WorkingDir, User     string
	ExposedPorts         []string
}

// Image is a pulled image: Digest is the pinned digest of the reference (an
// index's when the reference names one), Layers are on disk at BlobPath,
// RawConfig is the verified config blob.
type Image struct {
	Digest    string
	Layers    []Layer
	Config    Config
	RawConfig json.RawMessage
}

// Puller pulls digest-pinned images into its blob directory. It is safe for
// concurrent use: concurrent pulls fetch each blob once.
type Puller struct {
	dir               string
	client            *http.Client
	os, arch, variant string
	now               func() time.Time
	maxLayerBytes     int64

	mu sync.Mutex
	// flights are the blob fetches in progress, by flight key.
	flights map[string]*flight
	// pins counts, per digest, the pulls in progress that need the blob.
	pins map[string]int
	// tmps are the temporary files of the downloads in progress.
	tmps map[string]bool
	// onJoin, when set (tests), is called when a caller joins a flight.
	onJoin func()
}

// New returns a Puller for o. The client is a copy of o.Client whose
// redirects drop the Authorization header on a hop to another host and
// refuse a hop to plain http (except loopback to loopback).
func New(o Options) *Puller {
	base := o.Client
	if base == nil {
		base = http.DefaultClient
	}
	c := *base
	c.CheckRedirect = redirectPolicy(base.CheckRedirect)
	p := &Puller{
		dir: o.Dir, client: &c,
		os: o.OS, arch: o.Arch, variant: o.Variant, now: o.Now, maxLayerBytes: o.MaxLayerBytes,
		flights: map[string]*flight{},
		pins:    map[string]int{},
		tmps:    map[string]bool{},
	}
	if p.os == "" {
		p.os = defaultOS
	}
	if p.arch == "" {
		p.arch = runtime.GOARCH
	}
	if p.now == nil {
		p.now = time.Now
	}
	return p
}

// descriptor is a content descriptor of a manifest or an index.
type descriptor struct {
	MediaType string    `json:"mediaType"`
	Digest    string    `json:"digest"`
	Size      int64     `json:"size"`
	URLs      []string  `json:"urls"`
	Platform  *platform `json:"platform"`
}

type platform struct {
	OS           string `json:"os"`
	Architecture string `json:"architecture"`
	Variant      string `json:"variant"`
}

// manifestDoc is the union of an index and a manifest.
type manifestDoc struct {
	SchemaVersion int          `json:"schemaVersion"`
	MediaType     string       `json:"mediaType"`
	Manifests     []descriptor `json:"manifests"`
	Config        descriptor   `json:"config"`
	Layers        []descriptor `json:"layers"`
}

// Pull fetches the image ref (which must be digest-pinned) for the host
// platform with the registry_auth credential (""= anonymous): the manifest
// (through an index if the digest names one), the config and every layer,
// each checked against its digest and size. Layers already on disk are not
// fetched again. Every error is a *PullError.
func (p *Puller) Pull(ctx context.Context, ref, registryAuth string) (Image, error) {
	r, err := ParseRef(ref)
	if err != nil {
		if errors.Is(err, ErrUnpinned) {
			return Image{}, fail(codeUnpinned, err)
		}
		return Image{}, fail(codeRefInvalid, err)
	}
	creds, err := parseRegistryAuth(registryAuth)
	if err != nil {
		return Image{}, fail(codeRegistryAuthBad, err)
	}
	s := &session{p: p, ref: r, creds: creds}
	m, err := p.resolveManifest(ctx, s, r.Digest)
	if err != nil {
		return Image{}, err
	}
	layers, err := checkManifest(m)
	if err != nil {
		return Image{}, err
	}
	if err := p.checkLayerSizes(layers); err != nil {
		return Image{}, err
	}
	digests := []string{m.Config.Digest}
	for _, l := range layers {
		digests = append(digests, l.Digest)
	}
	p.pin(digests)
	defer p.unpin(digests)

	raw, err := p.fetchConfig(ctx, s, m.Config)
	if err != nil {
		return Image{}, err
	}
	cfg, err := ParseConfig(raw)
	if err != nil {
		return Image{}, err
	}
	for _, l := range layers {
		if err := p.fetchLayer(ctx, s, l); err != nil {
			return Image{}, err
		}
	}
	return Image{Digest: r.Digest, Layers: layers, Config: cfg, RawConfig: raw}, nil
}

// checkLayerSizes refuses an image with a layer above the layer cap, before
// anything is fetched: it cannot fit the rootfs.
func (p *Puller) checkLayerSizes(layers []Layer) error {
	for _, l := range layers {
		if p.maxLayerBytes > 0 && l.Size > p.maxLayerBytes {
			return fail(codeTooLarge, fmt.Errorf("layer %s is larger than the cap", l.Digest))
		}
	}
	return nil
}

// resolveManifest fetches the manifest at digest; an index is resolved to
// the manifest of the host platform.
func (p *Puller) resolveManifest(ctx context.Context, s *session, digest string) (manifestDoc, error) {
	m, mt, err := s.fetchManifest(ctx, digest)
	if err != nil {
		return manifestDoc{}, err
	}
	if !isIndex(mt) {
		return m, nil
	}
	d, ok := p.pickPlatform(m.Manifests)
	if !ok {
		return manifestDoc{}, fail(codePlatformMissing, fmt.Errorf("%w: want %s", ErrPlatformMissing, p.platformString()))
	}
	m, mt, err = s.fetchManifest(ctx, d.Digest)
	if err != nil {
		return manifestDoc{}, err
	}
	if isIndex(mt) {
		return manifestDoc{}, fail(codeMediaType, fmt.Errorf("%w: nested index", ErrMediaType))
	}
	return m, nil
}

func (p *Puller) platformString() string {
	s := p.os + "/" + p.arch
	if p.variant != "" {
		s += "/" + p.variant
	}
	return s
}

// pickPlatform returns the first manifest of the index for the host
// platform.
func (p *Puller) pickPlatform(ms []descriptor) (descriptor, bool) {
	for _, d := range ms {
		if (d.MediaType == MediaTypeOCIManifest || d.MediaType == MediaTypeDockerManifest) && p.matches(d.Platform) {
			return d, true
		}
	}
	return descriptor{}, false
}

func (p *Puller) matches(pl *platform) bool {
	if pl == nil || pl.OS != p.os || pl.Architecture != p.arch {
		return false
	}
	switch {
	case p.variant != "":
		return pl.Variant == p.variant
	case p.arch == arm64:
		return pl.Variant == "" || pl.Variant == arm64DefaultVariant
	default:
		return pl.Variant == ""
	}
}

var manifestAccept = []string{MediaTypeOCIIndex, MediaTypeDockerManifestList, MediaTypeOCIManifest, MediaTypeDockerManifest}

func isIndex(mt string) bool { return mt == MediaTypeOCIIndex || mt == MediaTypeDockerManifestList }

// fetchManifest GETs the manifest at digest (at most 4 MiB), checks it
// against the digest and returns it with its media type: the document's
// own mediaType, else the response's Content-Type.
func (s *session) fetchManifest(ctx context.Context, digest string) (manifestDoc, string, error) {
	if !validDigest(digest) {
		return manifestDoc{}, "", fail(codeDigestUnsupported, fmt.Errorf("manifest digest %q is not sha256", digest))
	}
	resp, err := s.get(ctx, s.url("manifests", digest), manifestAccept)
	if err != nil {
		return manifestDoc{}, "", err
	}
	defer drain(resp)
	if resp.StatusCode != http.StatusOK {
		return manifestDoc{}, "", statusError("manifest", resp.StatusCode)
	}
	if resp.ContentLength > maxManifestBytes {
		return manifestDoc{}, "", fail(codeTooLarge, errors.New("manifest exceeds 4 MiB"))
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxManifestBytes+1))
	if err != nil {
		return manifestDoc{}, "", transportError(ctx, err)
	}
	if len(body) > maxManifestBytes {
		return manifestDoc{}, "", fail(codeTooLarge, errors.New("manifest exceeds 4 MiB"))
	}
	if digestBytes(body) != digest {
		return manifestDoc{}, "", fail(codeDigestMismatch, fmt.Errorf("%w: manifest %s", ErrDigestMismatch, digest))
	}
	var m manifestDoc
	if err := json.Unmarshal(body, &m); err != nil {
		return manifestDoc{}, "", fail(codeManifestInvalid, errors.New("manifest is not JSON"))
	}
	mt := m.MediaType
	if mt == "" {
		mt, _, _ = mime.ParseMediaType(resp.Header.Get("Content-Type"))
	}
	if !slices.Contains(manifestAccept, mt) || m.SchemaVersion != 2 {
		return manifestDoc{}, "", fail(codeMediaType, fmt.Errorf("%w: manifest %q", ErrMediaType, mt))
	}
	return m, mt, nil
}

// url is the registry URL of the ref's repository for kind ("manifests" or
// "blobs") and digest: plain http for a loopback registry (Docker's
// default, which the storage mirror's forwarders rely on), https otherwise.
func (s *session) url(kind, digest string) string {
	scheme := "https"
	if isLoopbackHost(s.ref.Registry) {
		scheme = "http"
	}
	return scheme + "://" + s.ref.Registry + "/v2/" + s.ref.Repository + "/" + kind + "/" + digest
}

var layerTypes = []string{MediaTypeOCILayer, MediaTypeOCILayerGzip, MediaTypeOCILayerZstd, MediaTypeDockerLayerGzip}

// checkManifest validates the config and layer descriptors of m before any
// blob is fetched: accepted media types, sha256 digests, sizes, no
// external URLs.
func checkManifest(m manifestDoc) ([]Layer, error) {
	c := m.Config
	if c.MediaType != MediaTypeOCIConfig && c.MediaType != MediaTypeDockerConfig {
		return nil, fail(codeMediaType, fmt.Errorf("%w: config %q", ErrMediaType, c.MediaType))
	}
	if !validDigest(c.Digest) {
		return nil, fail(codeDigestUnsupported, errors.New("config digest is not sha256"))
	}
	if c.Size < 0 || c.Size > maxConfigBytes {
		return nil, fail(codeTooLarge, errors.New("config exceeds 4 MiB"))
	}
	layers := make([]Layer, 0, len(m.Layers))
	for _, l := range m.Layers {
		if !slices.Contains(layerTypes, l.MediaType) || len(l.URLs) > 0 {
			return nil, fail(codeMediaType, fmt.Errorf("%w: layer %q", ErrMediaType, l.MediaType))
		}
		if !validDigest(l.Digest) {
			return nil, fail(codeDigestUnsupported, errors.New("layer digest is not sha256"))
		}
		if l.Size < 0 {
			return nil, fail(codeManifestInvalid, errors.New("layer with a negative size"))
		}
		layers = append(layers, Layer{Digest: l.Digest, MediaType: l.MediaType, Size: l.Size})
	}
	return layers, nil
}

// ParseConfig extracts the run configuration of a config blob (a pulled
// one, or one the image store read from a delivered layout). A blob that is
// no image config is a *PullError (config_invalid).
func ParseConfig(raw []byte) (Config, error) {
	var doc struct {
		Config struct {
			Entrypoint   []string            `json:"Entrypoint"`
			Cmd          []string            `json:"Cmd"`
			Env          []string            `json:"Env"`
			WorkingDir   string              `json:"WorkingDir"`
			User         string              `json:"User"`
			ExposedPorts map[string]struct{} `json:"ExposedPorts"`
		} `json:"config"`
	}
	if err := json.Unmarshal(raw, &doc); err != nil {
		return Config{}, fail(codeConfigInvalid, errors.New("config is not an image config"))
	}
	c := doc.Config
	var ports []string
	for k := range c.ExposedPorts {
		ports = append(ports, k)
	}
	slices.Sort(ports)
	return Config{Entrypoint: c.Entrypoint, Cmd: c.Cmd, Env: c.Env, WorkingDir: c.WorkingDir, User: c.User, ExposedPorts: ports}, nil
}

func digestBytes(b []byte) string {
	sum := sha256.Sum256(b)
	return DigestPrefix + hex.EncodeToString(sum[:])
}
