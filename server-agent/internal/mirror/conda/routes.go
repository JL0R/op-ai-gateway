// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package conda

import (
	"errors"
	"net/http"
	"op-ai-server-agent/internal/mirror"
	"strings"
	"time"
)

const (
	// maxPath bounds a decoded request path.
	maxPath = 1024

	channeldataName = "channeldata.json"
	labelSegment    = "label"
	shardsName      = "repodata_shards.msgpack.zst"
	jlapSuffix      = ".jlap"
	codeBadRequest  = "mirror.bad_request"
	cacheControl    = "public, max-age=1200"
)

// repodataNames are the repodata documents of a subdir served byte for
// byte.
var repodataNames = map[string]bool{
	"repodata.json": true, "repodata.json.zst": true, "repodata.json.bz2": true, "current_repodata.json": true,
}

type handler struct {
	env     mirror.Env
	base    string
	channel string
	st      *state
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
	segs := strings.Split(p, "/")
	if trimmed != p || p == "" {
		notFound(w) // the root, a directory listing
		return
	}
	if segs[0] != h.channel {
		if !h.channelless(segs) {
			notFound(w) // another channel
			return
		}
		// The channel-less form: served from the full form's store key.
		p, segs = h.channel+"/"+p, append([]string{h.channel}, segs...)
	}
	h.route(w, r, p, segs[1:])
}

// channelless reports whether segs (a path below the source without the
// channel segment) is the channel-less form a source named like its channel
// receives: libmamba does not append the channel name to a custom_channels
// URL that already ends with it, so micromamba asks <source>/<subdir>/… and
// <source>/channeldata.json. Under any other source name the form is not
// accepted (conda always appends the channel).
func (h *handler) channelless(segs []string) bool {
	if h.env.Source.Name != h.channel {
		return false
	}
	return ValidSubdir(segs[0]) || len(segs) == 1 && segs[0] == channeldataName
}

// route answers the path p (the full decoded path below the source, which
// is also the store key) by its segments below the channel.
func (h *handler) route(w http.ResponseWriter, r *http.Request, p string, rest []string) {
	switch {
	case len(rest) == 1 && rest[0] == channeldataName:
		h.serveMeta(w, r, p, h.base+channeldataName, channeldataTTL)
	case len(rest) != 2 || rest[0] == labelSegment || !ValidSubdir(rest[0]):
		notFound(w) // labels, shards/…, anything else
	case repodataNames[rest[1]]:
		h.serveMeta(w, r, p, h.base+rest[0]+"/"+rest[1], repodataTTL)
	case rest[1] == shardsName || strings.HasSuffix(rest[1], jlapSuffix):
		notFound(w) // clients fall back to the whole repodata
	case ValidFilename(rest[1]):
		h.servePackage(w, r, p, rest[0], rest[1])
	default:
		notFound(w)
	}
}

// serveMeta answers the repodata or channeldata document key byte for byte
// (MetaStream, refreshed after ttl), with ETag "<entry sha256>" (a matching
// If-None-Match is a 304, which http.ServeContent answers from it) and the
// repodata max-age.
func (h *handler) serveMeta(w http.ResponseWriter, r *http.Request, key, upstream string, ttl time.Duration) {
	s, err := h.env.MetaStream(r.Context(), key, upstream, nil, ttl)
	if err != nil {
		writeError(w, err)
		return
	}
	if e, ok := mirror.StreamEntry(s); ok {
		w.Header().Set("ETag", `"`+e.SHA256+`"`)
	}
	w.Header().Set("Cache-Control", cacheControl)
	mirror.ServeStream(w, r, s)
}

// servePackage answers the package file fn of subdir at key: held verified,
// as stored; else fetched and verified against the sha256 the held
// repodata of subdir lists (lookup). Not listed is a plain 404 without an
// upstream request; no repodata to judge by with internet off is a 404
// with miss-offline.
func (h *handler) servePackage(w http.ResponseWriter, r *http.Request, key, subdir, fn string) {
	if s, ok := h.env.HeldArtifact(key); ok {
		mirror.ServeStream(w, r, s)
		return
	}
	sum, err := h.lookup(r.Context(), subdir, fn)
	if err != nil {
		writeError(w, err)
		return
	}
	s, err := h.env.Cache.ArtifactChecked(r.Context(), h.env.Source, key, h.base+subdir+"/"+fn, mirror.Check{SHA256: sum}, h.env.Origin)
	if err != nil {
		writeError(w, err)
		return
	}
	mirror.ServeStream(w, r, s)
}

// notFound is the plain native 404.
func notFound(w http.ResponseWriter) {
	http.Error(w, "not found", http.StatusNotFound)
}

// writeError answers err: not listed or an upstream 404 or 410 is a plain
// 404 (no miss-offline header, so a forwarder does not fail over), anything
// else the mirror's answer (a miss offline is a 404 with X-OP-Mirror:
// miss-offline).
func writeError(w http.ResponseWriter, err error) {
	if errors.Is(err, errNotListed) || isNotFound(err) {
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
// of segments of [A-Za-z0-9._+-], none empty, "." or "..".
func validPath(p string) bool {
	for seg := range strings.SplitSeq(p, "/") {
		if seg == "" || seg == "." || seg == ".." {
			return false
		}
		for i := range len(seg) {
			if !pathByte(seg[i]) {
				return false
			}
		}
	}
	return true
}

func pathByte(c byte) bool {
	return c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || strings.IndexByte("._+-", c) >= 0
}
