// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package serve

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/url"
	"op-ai-server-agent/internal/mirror"
	"op-ai-server-agent/internal/mirror/store"
	"strconv"
	"strings"
)

// syncPrefix is where the storage listener mounts the sync routes:
// <syncPrefix><source>/index and <syncPrefix><source>/blob.
const syncPrefix = "/v1/mirror-sync/"

// Limits of the sync routes.
const (
	// defaultSyncPageLimit and maxSyncPageLimit bound an index page's
	// entries (the limit parameter: absent = default, 1..max).
	defaultSyncPageLimit = 500
	maxSyncPageLimit     = 1000
	// maxSyncKeyBytes bounds the after and key parameters.
	maxSyncKeyBytes = 1024
	// maxSyncPageBytes bounds an index page's encoded body; a page that
	// would outgrow it ends early and names its last key as next.
	maxSyncPageBytes = 1 << 20
	// syncPageEnvelope is reserved in that bound for the page's envelope
	// and its next key (at most maxSyncKeyBytes, which JSON escaping
	// without HTML escaping at most doubles, plus quotes).
	syncPageEnvelope = 4096
)

// syncIndexEntry is one stored artifact of an index page: its key, the
// SHA-256 and size of its content, and whether it was never checked against
// a published hash.
type syncIndexEntry struct {
	Key        string `json:"key"`
	SHA256     string `json:"sha256"`
	Size       int64  `json:"size"`
	Unverified bool   `json:"unverified,omitempty"`
}

// syncIndexPage is one index answer: the artifacts after the requested key,
// ascending by key (never null), and next, the key to ask after for the
// following page ("" when this page is the last).
type syncIndexPage struct {
	Entries []syncIndexEntry `json:"entries"`
	Next    string           `json:"next"`
}

// serveSync serves the sync routes to another storage server: GET and HEAD
// only; then the read key (401 mirror.unauthorized), a storage key (403
// mirror.sync_forbidden), the source served (404 mirror.source_unknown),
// its sync toggle (404 mirror.sync_off) and the key's scope (403
// mirror.source_forbidden), in that order. Only then is the path checked
// (plain 404 for anything but index and blob), so no route is discoverable
// without a key. Both routes read the local store only: never an upstream
// or an adapter.
func (s *Service) serveSync(w http.ResponseWriter, r *http.Request) {
	if !methodAllowed(w, r) {
		return
	}
	rest, ok := strings.CutPrefix(r.URL.Path, syncPrefix)
	if !ok {
		http.NotFound(w, r)
		return
	}
	name, route, _ := strings.Cut(rest, "/")
	if !s.cfg.Load().authorizeSync(w, r, name) {
		return
	}
	switch route {
	case "index":
		s.serveSyncIndex(w, r, name)
	case "blob":
		s.serveSyncBlob(w, r, name)
	default:
		http.NotFound(w, r)
	}
}

// authorizeSync checks a sync request for source name in serveSync's order
// and answers a refusal itself; it reports whether the request may go on.
func (c *config) authorizeSync(w http.ResponseWriter, r *http.Request, name string) bool {
	g := c.authorize(r.Header.Get("Authorization"))
	switch {
	case g == nil:
		w.Header().Set("WWW-Authenticate", "Bearer")
		writeCode(w, http.StatusUnauthorized, codeUnauthorized)
	case g.kind != kindStorage:
		writeCode(w, http.StatusForbidden, codeSyncForbidden)
	case c.sources[name] == nil:
		writeCode(w, http.StatusNotFound, codeSourceUnknown)
	case !c.syncOn[name]:
		writeCode(w, http.StatusNotFound, codeSyncOff)
	case !g.sources[name]:
		writeCode(w, http.StatusForbidden, codeSourceForbidden)
	default:
		return true
	}
	return false
}

// serveSyncIndex answers one page of the source's stored artifacts after
// the optional after key (at most maxSyncKeyBytes, ValidKeyText), at most
// limit of them (decimal 1..1000, absent = 500), and at most
// maxSyncPageBytes of JSON; anything else is 400 mirror.bad_request. HEAD
// answers the headers only.
func (s *Service) serveSyncIndex(w http.ResponseWriter, r *http.Request, name string) {
	q, err := url.ParseQuery(r.URL.RawQuery)
	limit, ok := syncLimit(q)
	after := q.Get("after")
	if err != nil || !ok || !validSyncKey(after) {
		writeCode(w, http.StatusBadRequest, codeBadRequest)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	if r.Method == http.MethodHead {
		w.WriteHeader(http.StatusOK)
		return
	}
	entries, next := s.st.ListArtifacts(name, after, limit)
	enc := json.NewEncoder(w)
	enc.SetEscapeHTML(false)
	_ = enc.Encode(syncPage(entries, next))
}

// syncPage builds the index page of entries, ending it early (next = the
// last key it holds) where its encoding would outgrow maxSyncPageBytes. It
// always holds the first entry, so paging on from next makes progress.
func syncPage(entries []store.Entry, next string) syncIndexPage {
	page := syncIndexPage{Entries: make([]syncIndexEntry, 0, len(entries)), Next: next}
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	size := syncPageEnvelope
	for _, e := range entries {
		en := syncIndexEntry{Key: e.Key, SHA256: e.SHA256, Size: e.Size, Unverified: e.Unverified}
		buf.Reset()
		_ = enc.Encode(en) // its trailing newline stands for the separating comma
		if len(page.Entries) > 0 && size+buf.Len() > maxSyncPageBytes {
			page.Next = page.Entries[len(page.Entries)-1].Key
			break
		}
		size += buf.Len()
		page.Entries = append(page.Entries, en)
	}
	return page
}

// syncLimit reads the limit parameter: absent is defaultSyncPageLimit, else
// it must be decimal digits naming 1..maxSyncPageLimit.
func syncLimit(q url.Values) (int, bool) {
	vs, ok := q["limit"]
	if !ok {
		return defaultSyncPageLimit, true
	}
	v := vs[0]
	if v == "" || len(v) > len(strconv.Itoa(maxSyncPageLimit)) || strings.ContainsFunc(v, notDigit) {
		return 0, false
	}
	n, err := strconv.Atoi(v)
	return n, err == nil && n >= 1 && n <= maxSyncPageLimit
}

func notDigit(r rune) bool { return r < '0' || r > '9' }

// validSyncKey reports whether k may name a store key of the sync routes.
func validSyncKey(k string) bool {
	return len(k) <= maxSyncKeyBytes && store.ValidKeyText(k)
}

// serveSyncBlob answers the content of the stored artifact named by the key
// parameter (1..maxSyncKeyBytes bytes, ValidKeyText, else 400
// mirror.bad_request), whole: no Range. A key not stored as an artifact is
// 404 mirror.not_held. The answer states the entry's SHA-256, its
// unverified mark and its stored content type; HEAD sends the headers only.
// The read does not touch the entry's LastAccess (OpenBlobQuiet).
func (s *Service) serveSyncBlob(w http.ResponseWriter, r *http.Request, name string) {
	q, err := url.ParseQuery(r.URL.RawQuery)
	key := q.Get("key")
	if err != nil || key == "" || !validSyncKey(key) {
		writeCode(w, http.StatusBadRequest, codeBadRequest)
		return
	}
	e, ok := s.st.Lookup(name, key)
	if !ok || e.Kind != store.KindArtifact {
		writeCode(w, http.StatusNotFound, codeNotHeld)
		return
	}
	b, err := s.st.OpenBlobQuiet(e)
	if errors.Is(err, store.ErrNotFound) {
		writeCode(w, http.StatusNotFound, codeNotHeld)
		return
	}
	if err != nil {
		s.log.Warn("mirror: sync blob unreadable", "source", name, "error", mirror.PathFree(err))
		writeCode(w, http.StatusInternalServerError, codeIOFailed)
		return
	}
	defer b.Close()
	h := w.Header()
	h.Set("Content-Type", "application/octet-stream")
	h.Set("Content-Length", strconv.FormatInt(e.Size, 10))
	h.Set("Cache-Control", "no-store")
	h.Set(mirror.HeaderSHA256, e.SHA256)
	if e.Unverified {
		h.Set(mirror.HeaderUnverified, "1")
	}
	if ct := e.Meta[mirror.MetaContentType]; ct != "" {
		h.Set(mirror.HeaderContentTypeCopy, ct)
	}
	w.WriteHeader(http.StatusOK)
	if r.Method == http.MethodHead {
		return
	}
	// A short copy leaves the body under Content-Length, which the server
	// answers by closing the connection: the peer sees a failed read.
	_, _ = io.CopyN(w, b, e.Size)
}
