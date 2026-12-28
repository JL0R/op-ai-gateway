// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

// Package ocipull is the agent's own registry client: it pulls a
// digest-pinned OCI or Docker image for the host platform without Docker,
// verifies every manifest and blob against its digest and keeps the layers
// in a content-addressed blob directory. Unpacking the layers is not its
// job (the preparation guest does that).
package ocipull

import (
	"errors"
	"fmt"
	"net"
	"regexp"
	"strings"
)

const (
	// dockerHubRegistry is the registry host of docker.io references.
	dockerHubRegistry = "registry-1.docker.io"
	// maxNameLen bounds a repository name (the distribution spec's limit).
	maxNameLen = 255
	// DigestPrefix is the algorithm prefix of the only digests taken
	// ("sha256:<64 hex>").
	DigestPrefix = "sha256:"
)

var (
	// nameRe is the distribution name grammar: path components of lower-case
	// alphanumerics joined by ".", "_", "__" or runs of "-", separated by "/".
	nameRe = regexp.MustCompile(`^[a-z0-9]+((\.|_|__|-+)[a-z0-9]+)*(/[a-z0-9]+((\.|_|__|-+)[a-z0-9]+)*)*$`)
	tagRe  = regexp.MustCompile(`^[A-Za-z0-9_][A-Za-z0-9._-]{0,127}$`)
	// digestRe is the only digest taken: sha256 in lower-case hex.
	digestRe = regexp.MustCompile(`^sha256:[a-f0-9]{64}$`)
	// domainRe is a registry host with an optional port, lower-cased.
	domainRe = regexp.MustCompile(`^(localhost|[a-z0-9]([a-z0-9-]*[a-z0-9])?(\.[a-z0-9]([a-z0-9-]*[a-z0-9])?)*)(:[0-9]{1,5})?$`)
	// ipv6HostRe is a bracketed IPv6 registry host with an optional port.
	ipv6HostRe = regexp.MustCompile(`^\[([0-9a-f:.]+)\](:[0-9]{1,5})?$`)
)

// errRefInvalid: the reference is not in the docker reference grammar.
var errRefInvalid = errors.New("ocipull: invalid image reference")

// Ref is a parsed digest-pinned image reference. Registry is the host[:port]
// the requests go to (docker.io references become registry-1.docker.io);
// Repository is the registry's name (a one-component Docker Hub name gets
// the "library/" prefix); Digest is "sha256:<64 hex>".
type Ref struct{ Registry, Repository, Digest string }

// String is the canonical form registry/repository@digest.
func (r Ref) String() string { return r.Registry + "/" + r.Repository + "@" + r.Digest }

// ParseRef parses s in the docker reference grammar
// [registry/]name[:tag]@sha256:<64 hex>. A reference without a digest, or
// with a digest of another algorithm, is ErrUnpinned; a tag next to the
// digest is checked and then ignored. The first path component is the
// registry when it holds a "." or ":", is "localhost" or has an upper-case
// letter; it is lower-cased.
func ParseRef(s string) (Ref, error) {
	if s == "" {
		return Ref{}, errRefInvalid
	}
	rest, digest, pinned := strings.Cut(s, "@")
	if !pinned || !strings.HasPrefix(digest, DigestPrefix) {
		return Ref{}, fmt.Errorf("%w: %q has no sha256 digest", ErrUnpinned, s)
	}
	if !digestRe.MatchString(digest) {
		return Ref{}, errRefInvalid
	}
	if i := strings.LastIndex(rest, ":"); i > strings.LastIndex(rest, "/") {
		if !tagRe.MatchString(rest[i+1:]) {
			return Ref{}, errRefInvalid
		}
		rest = rest[:i]
	}
	registry, rest, ok := splitRegistry(rest)
	if !ok {
		return Ref{}, errRefInvalid
	}
	if len(rest) > maxNameLen || !nameRe.MatchString(rest) {
		return Ref{}, errRefInvalid
	}
	return Ref{Registry: registry, Repository: rest, Digest: digest}, nil
}

// splitRegistry splits the registry off the name part of a reference (tag
// and digest already cut): the first path component when it names one
// (lower-cased), else Docker Hub. Docker Hub's aliases become
// dockerHubRegistry, and a one-component Docker Hub name gets the
// "library/" prefix. ok is false for an invalid registry host.
func splitRegistry(rest string) (registry, name string, ok bool) {
	registry = dockerHubRegistry
	if first, after, found := strings.Cut(rest, "/"); found && isDomain(first) {
		registry = strings.ToLower(first)
		if !validRegistryHost(registry) {
			return "", "", false
		}
		rest = after
	}
	if registry == "docker.io" || registry == "index.docker.io" {
		registry = dockerHubRegistry
	}
	if registry == dockerHubRegistry && !strings.Contains(rest, "/") {
		rest = "library/" + rest
	}
	return registry, rest, true
}

// isDomain reports whether the first component of a reference names a
// registry (docker's rule).
func isDomain(c string) bool {
	return strings.ContainsAny(c, ".:") || c == "localhost" || strings.ToLower(c) != c
}

// validRegistryHost reports whether h (lower-cased) is a host name or a
// bracketed IPv6 address, each with an optional port.
func validRegistryHost(h string) bool {
	if m := ipv6HostRe.FindStringSubmatch(h); m != nil {
		return net.ParseIP(m[1]) != nil
	}
	return domainRe.MatchString(h)
}

// isLoopbackHost reports whether hostport (with or without a port) is
// localhost, an address of 127.0.0.0/8 or ::1: the hosts Docker talks plain
// http to by default.
func isLoopbackHost(hostport string) bool {
	host := hostport
	if h, _, err := net.SplitHostPort(hostport); err == nil {
		host = h
	}
	host = strings.TrimSuffix(strings.TrimPrefix(host, "["), "]")
	if strings.EqualFold(host, "localhost") {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

// validDigest reports whether d is a sha256 digest in lower-case hex.
func validDigest(d string) bool { return digestRe.MatchString(d) }
