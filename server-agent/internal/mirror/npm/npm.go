// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

// Package npm is the mirror adapter for npm registries. A packument is
// stored in two forms, the full one under "<name>" and the abbreviated one
// (application/vnd.npm.install-v1+json) under CorgiPrefix+"<name>", both
// with every dist.tarball below the source's base URL rewritten to a
// marker string that serve time turns into the client-visible base; every
// other byte of meaning (integrity, shasum, signatures) is kept. A copy a
// peer fill stored as the holder answered it carries the fallback base
// (FallbackHost) instead of the marker; serve time and the tarball lookup
// read that form too. A tarball
// "<name>/-/<file>.tgz" is verified against every hash its packument
// publishes for it; a tarball held verified is served without any
// packument (npm ci asks for tarballs only).
package npm

import (
	"errors"
	"log/slog"
	"net/http"
	"net/url"
	"op-ai-server-agent/internal/mirror"
	"op-ai-server-agent/internal/sample"
	"regexp"
	"strings"
	"sync"
	"time"
)

const (
	// BaseURLField is the source's config field holding the registry URL.
	BaseURLField = "base_url"
	// TargetOS and TargetCPU are the profile's target fields: the npm os
	// and cpu a prefill resolves for.
	TargetOS  = "npm_os"
	TargetCPU = "npm_cpu"
	// CorgiPrefix starts the store key and path of an abbreviated packument.
	CorgiPrefix = "-/op-mirror/corgi/"
	// NotMirroredPath is where a tarball outside the base URL points; it is
	// answered with a plain 404.
	NotMirroredPath = "-/op-mirror/not-mirrored"
	// FallbackHost is the host of the base a packument is answered with
	// when the request carries no valid X-OP-Mirror-Base (an RFC 2606 name
	// that never resolves).
	FallbackHost = "mirror.invalid"
	// AcceptCorgi is the media type of the abbreviated packument.
	AcceptCorgi = "application/vnd.npm.install-v1+json"
)

const (
	// packumentTTL is how long a stored packument answers without a refresh
	// (the registry's max-age).
	packumentTTL = 5 * time.Minute
	// keysTTL is that of the registry's signing keys.
	keysTTL = time.Hour
	// heldTTL makes a stored packument usable whatever its age: a tarball
	// is checked against the copy held, refreshed only when it does not
	// list the tarball.
	heldTTL = 100 * 365 * 24 * time.Hour

	// maxIndexedPackuments and maxIndexedVersions bound the parsed
	// packuments kept per adapter.
	maxIndexedPackuments = 512
	maxIndexedVersions   = 1000000
)

type adapter struct{ st *state }

// New returns the npm adapter.
func New() mirror.Adapter { return adapter{st: newState()} }

func (adapter) BaseURLField() string { return BaseURLField }

func (adapter) Type() sample.MirrorType {
	return sample.MirrorType{
		Type: "npm", AdapterVersion: 1, Tool: "npm", Primary: true,
		ConfigFields: []sample.MirrorField{{Name: BaseURLField, Kind: "url", Required: true}},
		TargetFields: []sample.MirrorField{
			{Name: TargetOS, Kind: "enum", Enum: []string{"linux", "darwin", "win32"}, Default: "linux"},
			{Name: TargetCPU, Kind: "enum", Enum: []string{"x64", "arm64"}, Default: "x64"},
		},
		Presets: []sample.MirrorPreset{{
			Name: "npmjs", Config: map[string]string{BaseURLField: "https://registry.npmjs.org/"}, RedirectHosts: []string{},
		}},
	}
}

func (a adapter) Handler(env mirror.Env) http.Handler {
	base, err := parseBase(env.Source.Config[env.Source.BaseURLField])
	if _, herr := env.Source.BaseHost(); err != nil || herr != nil {
		slog.Default().Error("mirror: npm source has no usable base URL", "source", env.Source.Name)
		return http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			mirror.WriteError(w, mirror.ErrHostNotAllowed)
		})
	}
	st := a.st
	if st == nil { // the zero adapter
		st = newState()
	}
	return &handler{env: env, base: base, st: st}
}

// baseURL is a source's registry URL: as configured with its trailing
// slash, its normalized host and its escaped path (ending in "/").
type baseURL struct {
	url, host, path string
}

// parseBase parses a configured registry URL (the trailing slash may be
// missing).
func parseBase(raw string) (baseURL, error) {
	raw = strings.TrimSuffix(raw, "/") + "/"
	u, err := url.Parse(raw)
	if err != nil || u.Hostname() == "" {
		return baseURL{}, errors.New("npm: invalid base URL")
	}
	return baseURL{url: raw, host: mirror.NormalizeHost(u.Host), path: u.EscapedPath()}, nil
}

// state is what an adapter keeps across its handlers: the parsed
// packuments.
type state struct {
	indexes *mirror.LRU[*packIndex]
	log     *slog.Logger
	// parseMu serializes parsing stored packuments (not reading them), so
	// concurrent lookups of one not yet cached packument parse it once.
	parseMu sync.Mutex
}

// minIndexCost is the least an index counts against maxIndexedVersions, so
// the one bound of the LRU also keeps at most maxIndexedPackuments indexes.
const minIndexCost = maxIndexedVersions / maxIndexedPackuments

func newState() *state {
	return &state{
		indexes: mirror.NewLRU[*packIndex](maxIndexedVersions, func(ix *packIndex) int { return max(minIndexCost, len(ix.files)) }),
		log:     slog.Default(),
	}
}

const (
	maxNameLen  = 214
	maxSpecLen  = 256
	maxFileLen  = 255
	tarballExt  = ".tgz"
	tarballPart = "/-/"
)

var rangeRe = regexp.MustCompile(`^[A-Za-z0-9.*^~<>=| +_-]{1,128}$`)

// ValidName reports whether name is an npm package name: "<name>" or
// "@<scope>/<name>", each part of [A-Za-z0-9._~-] not starting with "." or
// "_", at most 214 bytes in all.
func ValidName(name string) bool {
	if len(name) == 0 || len(name) > maxNameLen {
		return false
	}
	if scope, rest, ok := strings.Cut(name, "/"); ok {
		return strings.HasPrefix(scope, "@") && validNamePart(scope[1:]) && validNamePart(rest)
	}
	return validNamePart(name)
}

func validNamePart(s string) bool {
	if s == "" || s[0] == '.' || s[0] == '_' {
		return false
	}
	for i := range len(s) {
		if !nameByte(s[i]) {
			return false
		}
	}
	return true
}

func nameByte(c byte) bool {
	switch {
	case c >= 'a' && c <= 'z', c >= 'A' && c <= 'Z', c >= '0' && c <= '9':
		return true
	}
	return strings.IndexByte("._~-", c) >= 0
}

// ValidSpec reports whether spec is a prefill package spec: a ValidName
// with an optional "@<range>" (1 to 128 bytes of [A-Za-z0-9.*^~<>=| +_-],
// so never a ':' or '/'), at most 256 bytes. A spec never starts with "-",
// so it cannot be read as an npm option.
func ValidSpec(spec string) bool {
	if len(spec) > maxSpecLen || strings.HasPrefix(spec, "-") {
		return false
	}
	name, rng, hasRange := spec, "", false
	if i := strings.IndexByte(spec[min(1, len(spec)):], '@'); i >= 0 {
		name, rng, hasRange = spec[:i+1], spec[i+2:], true
	}
	return ValidName(name) && (!hasRange || rangeRe.MatchString(rng))
}

// TarballPath is the registry path, and the store key, of the tarball file
// of package name.
func TarballPath(name, file string) string { return name + tarballPart + file }

// validFile reports whether file is a tarball file name: 1 to 255 bytes of
// [A-Za-z0-9._~+-] ending in ".tgz".
func validFile(file string) bool {
	if len(file) > maxFileLen || !strings.HasSuffix(file, tarballExt) {
		return false
	}
	for i := range len(file) {
		if c := file[i]; !nameByte(c) && c != '+' {
			return false
		}
	}
	return true
}

// SplitTarballPath splits the registry path, and store key, of a tarball
// (TarballPath(name, file), decoded) into its package name and file; ok is
// false for any other path: the name must be a ValidName and the file 1 to
// 255 bytes of [A-Za-z0-9._~+-] ending in ".tgz".
func SplitTarballPath(p string) (name, file string, ok bool) {
	name, _ = splitName(p)
	file, ok = tarballFile(name, p)
	if !ok || !ValidName(name) {
		return "", "", false
	}
	return name, file, true
}

// tarballFile returns the file of a registry path that is TarballPath(name,
// file) with a valid file.
func tarballFile(name, rest string) (string, bool) {
	file, ok := strings.CutPrefix(rest, name+tarballPart)
	return file, ok && validFile(file)
}
