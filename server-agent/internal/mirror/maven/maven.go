// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

// Package maven is the mirror adapter for Maven repositories (release
// repositories in the Maven 2 layout). An artifact
// "<group…>/<artifact>/<version>/<file>" is verified against the .sha1
// sidecar its repository publishes, else the .sha256; the sidecars and .asc
// signatures are metadata documents of their own, kept for good once
// fetched. maven-metadata.xml is refreshed after 10 minutes and checked
// against its published .sha1; its sidecars are computed from the stored
// copy. Snapshots, directory listings and the archetype catalog are not
// served.
package maven

import (
	"errors"
	"log/slog"
	"net/http"
	"net/url"
	"op-ai-server-agent/internal/mirror"
	"op-ai-server-agent/internal/sample"
	"strings"
	"time"
)

// BaseURLField is the source's config field holding the repository URL.
const BaseURLField = "base_url"

const (
	// metadataTTL is how long a stored maven-metadata.xml answers without a
	// refresh.
	metadataTTL = 10 * time.Minute
	// heldTTL makes a stored document usable whatever its age: sidecars and
	// signatures of a release never change, and the digests of the stored
	// maven-metadata.xml need no fresh copy.
	heldTTL = 100 * 365 * 24 * time.Hour

	snapshotSuffix = "SNAPSHOT"
	maxCoordinate  = 256
)

type adapter struct{}

// New returns the maven adapter.
func New() mirror.Adapter { return adapter{} }

func (adapter) BaseURLField() string { return BaseURLField }

func (adapter) Type() sample.MirrorType {
	return sample.MirrorType{
		Type: "maven", AdapterVersion: 1, Tool: "mvn", Primary: true,
		ConfigFields: []sample.MirrorField{{Name: BaseURLField, Kind: "url", Required: true}},
		TargetFields: []sample.MirrorField{},
		Presets: []sample.MirrorPreset{{
			Name: "maven-central", Config: map[string]string{BaseURLField: "https://repo.maven.apache.org/maven2/"}, RedirectHosts: []string{},
		}},
	}
}

func (adapter) Handler(env mirror.Env) http.Handler {
	base, err := parseBase(env.Source.Config[env.Source.BaseURLField])
	if _, herr := env.Source.BaseHost(); err != nil || herr != nil {
		slog.Default().Error("mirror: maven source has no usable base URL", "source", env.Source.Name)
		return http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			mirror.WriteError(w, mirror.ErrHostNotAllowed)
		})
	}
	// The metadata check asks the base host only, never a redirect host.
	baseOnly := env.Source
	baseOnly.RedirectHosts = nil
	return &handler{env: env, base: base, baseOnly: baseOnly}
}

// parseBase returns a configured repository URL with its trailing slash
// (which may be missing).
func parseBase(raw string) (string, error) {
	raw = strings.TrimSuffix(raw, "/") + "/"
	u, err := url.Parse(raw)
	if err != nil || u.Hostname() == "" {
		return "", errors.New("maven: invalid base URL")
	}
	return raw, nil
}

// ValidCoordinate reports whether spec is a prefill coordinate
// "groupId:artifactId:version[:packaging[:classifier]]": groupId, artifactId
// and classifier of [A-Za-z0-9_.-], the version of [A-Za-z0-9_.+-] not a
// snapshot (isSnapshot), the packaging of [a-z0-9-], none empty; at most 256 bytes,
// never starting with "-" (so never read as a Maven option).
func ValidCoordinate(spec string) bool {
	if len(spec) > maxCoordinate || strings.HasPrefix(spec, "-") {
		return false
	}
	parts := strings.Split(spec, ":")
	if len(parts) < 3 || len(parts) > 5 {
		return false
	}
	if !allBytes(parts[0], coordByte) || !allBytes(parts[1], coordByte) {
		return false
	}
	if !allBytes(parts[2], versionByte) || isSnapshot(parts[2]) {
		return false
	}
	if len(parts) > 3 && !allBytes(parts[3], packagingByte) {
		return false
	}
	return len(parts) < 5 || allBytes(parts[4], coordByte)
}

// isSnapshot reports whether a version (or path segment) is a snapshot: it
// ends in "SNAPSHOT" in any case, as Maven's own check reads it.
func isSnapshot(v string) bool {
	return len(v) >= len(snapshotSuffix) && strings.EqualFold(v[len(v)-len(snapshotSuffix):], snapshotSuffix)
}

// allBytes reports whether s is non-empty and every byte satisfies ok.
func allBytes(s string, ok func(byte) bool) bool {
	if s == "" {
		return false
	}
	for i := range len(s) {
		if !ok(s[i]) {
			return false
		}
	}
	return true
}

func alnum(c byte) bool {
	return c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9'
}

func coordByte(c byte) bool { return alnum(c) || c == '_' || c == '.' || c == '-' }

func versionByte(c byte) bool { return coordByte(c) || c == '+' }

func packagingByte(c byte) bool {
	return c >= 'a' && c <= 'z' || c >= '0' && c <= '9' || c == '-'
}
