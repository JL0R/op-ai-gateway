// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package npm

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net/http"
	"op-ai-server-agent/internal/mirror"
	"op-ai-server-agent/internal/mirror/store"
	"strings"
	"time"
)

const (
	// maxPath bounds a decoded request path.
	maxPath = 512

	codeBadRequest = "mirror.bad_request"

	// specialPrefix starts the registry's own paths (no package name starts
	// with "-/"); pingPath and keysPath are the two served.
	specialPrefix = "-/"
	pingPath      = "-/ping"
	keysPath      = "-/npm/v1/keys"

	ctypeJSON = "application/json"

	// headerContentType is the response header naming the body media type.
	headerContentType = "Content-Type"
)

type handler struct {
	env  mirror.Env
	base baseURL
	st   *state
}

func (h *handler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		w.Header().Set("Allow", "GET, HEAD")
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	p := strings.TrimPrefix(r.URL.Path, "/")
	if r.URL.RawQuery == "" && !r.URL.ForceQuery && p == "" {
		notFound(w) // the source's root
		return
	}
	if r.URL.RawQuery != "" || r.URL.ForceQuery || !validPath(p) {
		mirror.WriteCode(w, http.StatusBadRequest, codeBadRequest)
		return
	}
	if p == "-" || strings.HasPrefix(p, specialPrefix) {
		h.serveSpecial(w, r, p)
		return
	}
	name, rest := splitName(p)
	switch {
	case !ValidName(name):
		notFound(w)
	case rest == "":
		h.servePackument(w, r, p, name, strings.Contains(strings.Join(r.Header.Values("Accept"), ","), AcceptCorgi))
	default:
		file, ok := strings.CutPrefix(rest, "-/")
		if !ok || !validFile(file) {
			notFound(w)
			return
		}
		h.serveTarball(w, r, name, file)
	}
}

// serveSpecial answers a registry path starting with "-": the ping, the
// signing keys and the abbreviated packument path; anything else (search,
// dist-tags, the not-mirrored path) is a plain 404 without an upstream
// request.
func (h *handler) serveSpecial(w http.ResponseWriter, r *http.Request, p string) {
	switch {
	case p == pingPath:
		w.Header().Set(headerContentType, ctypeJSON)
		_, _ = io.WriteString(w, "{}")
	case p == keysPath:
		_, body, err := h.env.Meta(r.Context(), keysPath, h.base.url+keysPath, nil, keysTTL, nil)
		if err != nil {
			writeError(w, err)
			return
		}
		w.Header().Set(headerContentType, ctypeJSON)
		http.ServeContent(w, r, "", time.Time{}, bytes.NewReader(body))
	case strings.HasPrefix(p, CorgiPrefix):
		name := strings.TrimPrefix(p, CorgiPrefix)
		if !ValidName(name) {
			notFound(w)
			return
		}
		h.servePackument(w, r, p, name, true)
	default:
		notFound(w)
	}
}

// servePackument answers the packument of name at path p: the abbreviated
// form when corgi, else the full one, with its tarball URLs below the
// client-visible base. An abbreviated form that cannot be fetched while the
// full form is held is answered with the full form. X-OP-Mirror-Key names
// the served key on the abbreviated form and whenever it is not p. The
// answer is cacheable for 5 minutes and varies by Accept and
// X-OP-Mirror-Base.
func (h *handler) servePackument(w http.ResponseWriter, r *http.Request, p, name string, corgi bool) {
	body, servedCorgi, err := h.packumentAnswer(r.Context(), name, corgi)
	if err != nil {
		writeError(w, err)
		return
	}
	key, ctype := name, ctypeJSON
	if servedCorgi {
		key, ctype = CorgiPrefix+name, AcceptCorgi
	}
	hd := w.Header()
	hd.Set(headerContentType, ctype)
	hd.Set("Cache-Control", "public, max-age=300")
	// The form follows Accept and the tarball URLs X-OP-Mirror-Base, so a
	// shared cache must key the answer on both.
	hd.Set("Vary", "Accept, "+mirror.HeaderBase)
	if servedCorgi || key != p {
		hd.Set(mirror.HeaderKey, key)
	}
	http.ServeContent(w, r, "", time.Time{}, bytes.NewReader(absolutize(body, h.env.Source.Name, h.clientBase(r))))
}

// packumentAnswer returns the stored body of name's packument in the asked
// form, or the held full form when the abbreviated one fails offline or
// upstream (an upstream 404 or 410 is final), and whether it is the
// abbreviated form.
func (h *handler) packumentAnswer(ctx context.Context, name string, corgi bool) ([]byte, bool, error) {
	_, body, err := h.packument(ctx, name, corgi, packumentTTL)
	if err == nil || !corgi || isNotFound(err) || !(errors.Is(err, mirror.ErrMissOffline) || errors.Is(err, mirror.ErrUpstream)) {
		return body, corgi, err
	}
	if _, held := h.env.Held(name); !held {
		return nil, false, err
	}
	if _, full, ferr := h.packument(ctx, name, false, heldTTL); ferr == nil {
		return full, false, nil
	}
	return nil, false, err
}

// packument is Env.Meta of name's packument in the abbreviated (corgi) or
// full form, with the tarball rewrite.
func (h *handler) packument(ctx context.Context, name string, corgi bool, ttl time.Duration) (store.Entry, []byte, error) {
	key, accept := name, ctypeJSON
	if corgi {
		key, accept = CorgiPrefix+name, AcceptCorgi
	}
	transform := func(body []byte, _ *http.Response) ([]byte, map[string]string, error) {
		out, err := rewriteTarballs(body, name, h.base)
		return out, nil, err
	}
	return h.env.Meta(ctx, key, h.packumentURL(name), http.Header{"Accept": {accept}}, ttl, transform)
}

// packumentURL is the registry URL of name's packument (a scoped name's
// slash sent as %2f, as npm does).
func (h *handler) packumentURL(name string) string {
	return h.base.url + strings.Replace(name, "/", "%2f", 1)
}

// clientBase is the base tarball URLs are answered below: the request's
// valid X-OP-Mirror-Base, else http://<FallbackHost>/<source>/.
func (h *handler) clientBase(r *http.Request) string {
	if base, ok := mirror.ValidBase(r.Header.Get(mirror.HeaderBase), h.env.Source.Name); ok {
		return base
	}
	return fallbackBase(h.env.Source.Name)
}

// serveTarball answers name's tarball file: held verified, as stored;
// else when name's packument lists it, fetched and verified against every
// hash it publishes. Not listed is a plain 404, listed without a usable
// hash mirror.integrity_unknown, no packument obtainable offline a miss
// offline.
func (h *handler) serveTarball(w http.ResponseWriter, r *http.Request, name, file string) {
	p := TarballPath(name, file)
	if s, ok := h.env.HeldArtifact(p); ok {
		mirror.ServeStream(w, r, s)
		return
	}
	sm, listed, err := h.tarballSums(r.Context(), name, file)
	switch {
	case err != nil:
		writeError(w, err)
		return
	case !listed:
		notFound(w)
		return
	case sm.has == 0:
		mirror.WriteError(w, mirror.ErrIntegrityUnknown)
		return
	}
	s, err := h.env.Cache.ArtifactChecked(r.Context(), h.env.Source, p, h.base.url+p, sm.check(), h.env.Origin)
	if err != nil {
		writeError(w, err)
		return
	}
	mirror.ServeStream(w, r, s)
}

// tarballSums returns the sums name's packument lists for file. A file the
// packument does not list refreshes it once through Meta with the packument
// TTL (a copy younger than that, or any copy offline, comes back unchanged
// without a request) and is looked up again when the refreshed copy
// differs.
func (h *handler) tarballSums(ctx context.Context, name, file string) (sums, bool, error) {
	key, e, idx, err := h.packumentIndex(ctx, name)
	if err != nil {
		return sums{}, false, err
	}
	if s, ok := idx.files[file]; ok {
		return s, true, nil
	}
	ne, body, err := h.packument(ctx, name, key != name, packumentTTL)
	if err != nil || ne.SHA256 == e.SHA256 {
		return sums{}, false, nil
	}
	s, ok := h.st.index(h.env, key, ne, body).files[file]
	return s, ok, nil
}

// packumentIndex returns the parsed packument of name tarballs are checked
// against, with its key and entry: the local abbreviated form, else the
// local full form (Env.LocalMeta: Held, else Stored on a fill's refetch
// cache), else the full form through Meta (fetched only when none is
// stored).
func (h *handler) packumentIndex(ctx context.Context, name string) (string, store.Entry, *packIndex, error) {
	for _, key := range [2]string{CorgiPrefix + name, name} {
		if e, ok := h.env.LocalMeta(key); ok {
			if idx := h.st.storedIndex(ctx, h.env, key, e, h.packumentURL(name)); idx != nil {
				return key, e, idx, nil
			}
		}
	}
	e, body, err := h.packument(ctx, name, false, heldTTL)
	if err != nil {
		return "", store.Entry{}, nil, err
	}
	return name, e, h.st.index(h.env, name, e, body), nil
}

// storedIndex returns the parsed packument stored under key as e: the
// cached index of e's content, else the stored copy read and parsed now. It
// reads the blob as apt reads a held Packages file, through
// Cache.ArtifactChecked against e's own SHA-256, without holding parseMu.
// When the entry went away before the read, that starts a fetch (upstream,
// or the holder on a peer cache) which can never match the stored
// SHA-256: it is dropped at once (nil, nothing stored), so no packument is
// downloaded for nothing. An entry replaced meanwhile is a verified hit and
// is parsed under its own SHA-256. Nil when it cannot be read.
func (s *state) storedIndex(ctx context.Context, env mirror.Env, key string, e store.Entry, upstream string) *packIndex {
	if idx, ok := s.indexes.Get(env.Source.Name, key, e.SHA256); ok {
		return idx
	}
	stream, err := env.Cache.ArtifactChecked(ctx, env.Source, key, upstream, mirror.Check{SHA256: e.SHA256}, env.Origin)
	if err != nil {
		s.log.Debug("mirror: npm packument not readable", "source", env.Source.Name, "key", key, "error", mirror.PathFree(err))
		return nil
	}
	defer stream.Close()
	held, ok := mirror.StreamEntry(stream)
	if !ok {
		return nil // a download in flight: the stored copy went away
	}
	body, err := io.ReadAll(stream)
	if err != nil {
		return nil
	}
	s.parseMu.Lock()
	defer s.parseMu.Unlock()
	if idx, ok := s.indexes.Get(env.Source.Name, key, held.SHA256); ok {
		return idx // parsed by a concurrent lookup
	}
	return s.parse(env, key, held, body)
}

// index returns the parsed packument of key whose content body was just
// returned as e by Meta.
func (s *state) index(env mirror.Env, key string, e store.Entry, body []byte) *packIndex {
	if idx, ok := s.indexes.Get(env.Source.Name, key, e.SHA256); ok {
		return idx
	}
	return s.parse(env, key, e, body)
}

// parse parses body (the content of key's entry e) and keeps the index; a
// packument that does not parse is kept as one listing nothing.
func (s *state) parse(env mirror.Env, key string, e store.Entry, body []byte) *packIndex {
	files, err := parseIndex(body, env.Source.Name, strings.TrimPrefix(key, CorgiPrefix))
	if err != nil {
		s.log.Warn("mirror: npm packument not parsed; it lists nothing", "source", env.Source.Name, "key", key, "error", mirror.PathFree(err))
		files = map[string]sums{}
	}
	idx := &packIndex{files: files}
	s.indexes.Put(env.Source.Name, key, e.SHA256, idx)
	return idx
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

// splitName splits a path into the package name ("<name>" or
// "@<scope>/<name>") and the rest after it ("" for the packument).
func splitName(p string) (name, rest string) {
	if !strings.HasPrefix(p, "@") {
		name, rest, _ = strings.Cut(p, "/")
		return name, rest
	}
	scope, after, ok := strings.Cut(p, "/")
	if !ok {
		return p, ""
	}
	n, rest, _ := strings.Cut(after, "/")
	return scope + "/" + n, rest
}

// validPath reports whether p (decoded, without its leading slash) is at
// most 512 bytes of segments of [A-Za-z0-9@._~+-], none empty, "." or
// "..".
func validPath(p string) bool {
	if len(p) > maxPath {
		return false
	}
	for seg := range strings.SplitSeq(p, "/") {
		if !validSegment(seg) {
			return false
		}
	}
	return true
}

func validSegment(s string) bool {
	if s == "" || s == "." || s == ".." {
		return false
	}
	for i := range len(s) {
		if c := s[i]; !nameByte(c) && c != '@' && c != '+' {
			return false
		}
	}
	return true
}
