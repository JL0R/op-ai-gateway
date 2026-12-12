// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package npm

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/url"
	"op-ai-server-agent/internal/mirror"
	"strings"
)

// sentinel starts every stored tarball URL. A JSON string holding NUL never
// appears in a registry document -- an upstream body with any \u0000 escape
// (NUL's only JSON spelling) is refused -- and serve time replaces its
// encoded form with the client-visible base.
const sentinel = "\x00op-mirror\x00/"

var (
	// encodedSentinel is how sentinel starts a stored JSON string.
	encodedSentinel = []byte(`"\u0000op-mirror\u0000/`)
	// refusedNUL and refusedFallback are what an upstream body must not
	// contain (compared ASCII case-insensitively): any NUL, so no member,
	// key or value, can decode to the sentinel; and the fallback host of
	// fallbackBase, which absolutize reads as a second stored form.
	refusedNUL      = []byte(`\u0000`)
	refusedFallback = []byte("//" + FallbackHost + "/")
)

// rewriteTarballs is the packument fetch transform: it refuses a body that
// holds a NUL or the fallback host, or names another package, and replaces every
// versions.*.dist.tarball with its stored form (storedTarball). Every other
// member is copied as raw JSON, so integrity, shasum and signatures stay
// byte-equal; the objects it decodes are re-encoded without HTML escaping.
// A malformed document is mirror.ErrUpstream.
func rewriteTarballs(body []byte, name string, base baseURL) ([]byte, error) {
	if lower := bytes.ToLower(body); bytes.Contains(lower, refusedNUL) || bytes.Contains(lower, refusedFallback) {
		return nil, fmt.Errorf("%w: npm packument carries the mirror's marker", mirror.ErrUpstream)
	}
	top, err := decodeObject(body)
	if err != nil {
		return nil, err
	}
	var got string
	if err := json.Unmarshal(top["name"], &got); err != nil || got != name {
		return nil, fmt.Errorf("%w: npm packument names another package", mirror.ErrUpstream)
	}
	if raw, ok := top["versions"]; ok {
		if top["versions"], err = rewriteVersions(raw, name, base); err != nil {
			return nil, err
		}
	}
	return encodeJSON(top)
}

// rewriteVersions rewrites the tarball of every version of a packument's
// versions object.
func rewriteVersions(raw json.RawMessage, name string, base baseURL) (json.RawMessage, error) {
	vs, err := decodeObject(raw)
	if err != nil {
		return nil, err
	}
	for k, v := range vs {
		if vs[k], err = rewriteVersion(v, name, base); err != nil {
			return nil, err
		}
	}
	return encodeJSON(vs)
}

// rewriteVersion rewrites one version's dist.tarball; a version without one
// is kept as it is.
func rewriteVersion(raw json.RawMessage, name string, base baseURL) (json.RawMessage, error) {
	ver, err := decodeObject(raw)
	if err != nil {
		return nil, err
	}
	distRaw, ok := ver["dist"]
	if !ok {
		return raw, nil
	}
	dist, err := decodeObject(distRaw)
	if err != nil {
		return nil, err
	}
	tb, ok := dist["tarball"]
	if !ok {
		return raw, nil
	}
	var u string
	if err := json.Unmarshal(tb, &u); err != nil {
		return nil, fmt.Errorf("%w: npm tarball is not a string", mirror.ErrUpstream)
	}
	if dist["tarball"], err = encodeJSON(storedTarball(u, name, base)); err != nil {
		return nil, err
	}
	if ver["dist"], err = encodeJSON(dist); err != nil {
		return nil, err
	}
	return encodeJSON(ver)
}

// storedTarball is the stored form of the tarball URL raw of package name:
// sentinel + "<name>/-/<file>" when raw (http or https) is on the base --
// its normalized host is the base host and its path the base path followed
// by TarballPath(name, file) with a valid file, no query, fragment or
// userinfo -- else sentinel + NotMirroredPath.
func storedTarball(raw, name string, base baseURL) string {
	u, err := url.Parse(raw)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.User != nil || u.Opaque != "" ||
		u.RawQuery != "" || u.ForceQuery || u.Fragment != "" || mirror.NormalizeHost(u.Host) != base.host {
		return sentinel + NotMirroredPath
	}
	rest, ok := strings.CutPrefix(u.EscapedPath(), base.path)
	if !ok {
		return sentinel + NotMirroredPath
	}
	if _, ok := tarballFile(name, rest); !ok {
		return sentinel + NotMirroredPath
	}
	return sentinel + rest
}

// fallbackBase is the base of source's packuments answered without a valid
// X-OP-Mirror-Base: http://<FallbackHost>/<source>/. A holder answers a
// peer's fill with it, and the peer cache stores that answer verbatim, so it
// is the second stored form of the sentinel.
func fallbackBase(source string) string {
	return "http://" + FallbackHost + "/" + source + "/"
}

// absolutize turns every stored tarball URL of a stored packument of source
// into one below base: the fallback form a peer fill leaves (which stays as
// it is when base is the fallback base), then the sentinel form -- in that
// order, so a base inserted is never scanned again.
func absolutize(body []byte, source, base string) []byte {
	out := body
	if fb := fallbackBase(source); base != fb {
		out = bytes.ReplaceAll(out, []byte(`"`+fb), []byte(`"`+base))
	}
	return bytes.ReplaceAll(out, encodedSentinel, []byte(`"`+base))
}

// decodeObject decodes raw as a JSON object into its members (null is an
// empty object); anything else is mirror.ErrUpstream.
func decodeObject(raw []byte) (map[string]json.RawMessage, error) {
	var m map[string]json.RawMessage
	if err := json.Unmarshal(raw, &m); err != nil {
		return nil, fmt.Errorf("%w: npm packument is not a JSON object", mirror.ErrUpstream)
	}
	return m, nil
}

// encodeJSON encodes v without HTML escaping and without the trailing
// newline.
func encodeJSON(v any) ([]byte, error) {
	var b bytes.Buffer
	enc := json.NewEncoder(&b)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(v); err != nil {
		return nil, fmt.Errorf("%w: npm packument not encodable: %w", mirror.ErrUpstream, err)
	}
	return bytes.TrimSuffix(b.Bytes(), []byte("\n")), nil
}

// packIndex is a parsed stored packument: the published sums of every
// tarball it lists below the base (in either stored form), by file name. A packument that failed to
// parse is kept as an empty index, so it is not parsed again while its
// stored entry stays the same.
//
// Memory: a sums value is 117 bytes; with the map's per-entry overhead and
// the file name (about 25 bytes) a version costs about 200 bytes, so the
// maxIndexedVersions bound keeps at most about 200 MB of indexes.
type packIndex struct {
	files map[string]sums
}

// parseIndex reads the tarballs of a stored packument of package name in
// source: each version's dist.tarball in a stored form (the sentinel, or
// the fallback base a peer fill leaves) below the base, with the sums of its
// integrity and shasum (none usable: zero sums, which serve as "listed
// without a usable hash"). Two versions naming one file with different
// sums leave it unusable.
func parseIndex(body []byte, source, name string) (map[string]sums, error) {
	top, err := decodeObject(body)
	if err != nil {
		return nil, err
	}
	files := map[string]sums{}
	raw, ok := top["versions"]
	if !ok {
		return files, nil
	}
	vs, err := decodeObject(raw)
	if err != nil {
		return nil, err
	}
	prefixes := [2]string{sentinel, fallbackBase(source)}
	for _, v := range vs {
		file, s, ok := indexVersion(v, name, prefixes)
		if !ok {
			continue
		}
		if prev, dup := files[file]; dup && prev != s {
			s = sums{}
		}
		files[file] = s
	}
	return files, nil
}

// indexVersion returns the file and sums of one stored version, false when
// it lists no tarball below the base in one of the stored forms prefixes.
func indexVersion(raw json.RawMessage, name string, prefixes [2]string) (string, sums, bool) {
	ver, err := decodeObject(raw)
	if err != nil {
		return "", sums{}, false
	}
	dist, err := decodeObject(ver["dist"])
	if err != nil {
		return "", sums{}, false
	}
	rest, ok := storedRest(jsonString(dist["tarball"]), prefixes)
	if !ok {
		return "", sums{}, false
	}
	file, ok := tarballFile(name, rest)
	if !ok {
		return "", sums{}, false
	}
	s, _ := parseSums(jsonString(dist["integrity"]), jsonString(dist["shasum"]))
	return file, s, true
}

// storedRest is the registry path of a stored tarball URL after the first
// of prefixes it starts with.
func storedRest(tarball string, prefixes [2]string) (string, bool) {
	for _, p := range prefixes {
		if rest, ok := strings.CutPrefix(tarball, p); ok {
			return rest, true
		}
	}
	return "", false
}

// jsonString is raw as a JSON string, "" when it is none.
func jsonString(raw json.RawMessage) string {
	var s string
	if json.Unmarshal(raw, &s) != nil {
		return ""
	}
	return s
}
