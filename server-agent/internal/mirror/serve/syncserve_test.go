// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package serve

import (
	"bytes"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"net/url"
	"op-ai-server-agent/internal/mirror"
	"op-ai-server-agent/internal/mirror/store"
	"op-ai-server-agent/internal/transfer"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

const ociManifestType = "application/vnd.oci.image.manifest.v1+json"

// syncSection is section(internet) with sync on for "pypi", a served source
// "nosync" without sync, a sync source "empty" holding nothing, and a
// storage key that opens only "nosync".
func syncSection(internet bool) *transfer.MirrorServeSection {
	m := section(internet)
	m.Sources[0].Sync = true
	empty := pypiSpec("empty")
	empty.Sync = true
	m.Sources = append(m.Sources, pypiSpec("nosync"), empty)
	m.Keys = []transfer.MirrorKeyGrant{
		grant(aiKey, "ai", "pypi", "nosync", "empty"),
		grant(storageKey, "storage", "pypi", "nosync", "empty"),
		grant("narrow-storage", "storage", "nosync"),
	}
	return m
}

func (e *svcEnv) sync(t *testing.T, method, path, key string) answer {
	t.Helper()
	return do(t, method, e.srv.URL+"/v1/mirror-sync/"+path, key, nil)
}

// putMeta commits key into "pypi" with the given meta and returns the entry.
func putMeta(t *testing.T, st *store.Store, key, data string, meta map[string]string, unverified bool) store.Entry {
	t.Helper()
	w, err := st.Begin("pypi", key, store.KindArtifact)
	if err != nil {
		t.Fatal(err)
	}
	_, _ = w.Write([]byte(data))
	var e store.Entry
	if unverified {
		e, err = w.CommitUnverified(meta, store.OriginOnDemand)
	} else {
		e, err = w.Commit(meta, store.OriginOnDemand, "")
	}
	if err != nil {
		t.Fatal(err)
	}
	return e
}

func decodePage(t *testing.T, a answer) syncIndexPage {
	t.Helper()
	var p syncIndexPage
	if err := json.Unmarshal(a.body, &p); err != nil {
		t.Fatalf("index body %q: %v", a.body, err)
	}
	return p
}

func TestSyncRouteAuthOrder(t *testing.T) {
	e := newSvc(t, nil)
	e.s.Apply(docOf(syncSection(true)))

	cases := []struct {
		name, path, key string
		status          int
		code            string
	}{
		{"no key", "pypi/index", "", 401, "mirror.unauthorized"},
		{"unknown key", "pypi/index", "nope", 401, "mirror.unauthorized"},
		{"no key, unknown route", "pypi/other", "", 401, "mirror.unauthorized"},
		{"no key, unknown source", "absent/index", "", 401, "mirror.unauthorized"},
		{"ai key, unknown source", "absent/index", aiKey, 403, "mirror.sync_forbidden"},
		{"ai key, sync source", "pypi/blob?key=x", aiKey, 403, "mirror.sync_forbidden"},
		{"storage key, unknown source", "absent/index", storageKey, 404, "mirror.source_unknown"},
		{"narrow key, unknown source", "absent/index", "narrow-storage", 404, "mirror.source_unknown"},
		{"storage key, sync off", "nosync/index", storageKey, 404, "mirror.sync_off"},
		{"storage key without the source", "pypi/index", "narrow-storage", 403, "mirror.source_forbidden"},
		{"storage key without the source, unknown route", "pypi/other", "narrow-storage", 403, "mirror.source_forbidden"},
	}
	for _, c := range cases {
		a := e.sync(t, http.MethodGet, c.path, c.key)
		if a.status != c.status || a.code() != c.code {
			t.Errorf("%s: got %d %q, want %d %q", c.name, a.status, a.body, c.status, c.code)
		}
		if c.status == 401 && a.header.Get("WWW-Authenticate") != "Bearer" {
			t.Errorf("%s: WWW-Authenticate %q", c.name, a.header.Get("WWW-Authenticate"))
		}
	}
	// The path shape is checked only once the key opens the source.
	for _, p := range []string{"pypi/other", "pypi/index/x", "pypi/blob/", "pypi", "pypi/"} {
		if a := e.sync(t, http.MethodGet, p, storageKey); a.status != 404 || a.code() != "" {
			t.Errorf("%s: got %d %q, want a plain 404", p, a.status, a.body)
		}
	}
	for _, m := range []string{http.MethodPost, http.MethodPut, http.MethodDelete} {
		a := e.sync(t, m, "pypi/index", storageKey)
		if a.status != 405 || a.header.Get("Allow") != "GET, HEAD" {
			t.Errorf("%s: %d Allow %q", m, a.status, a.header.Get("Allow"))
		}
	}
	for _, m := range []string{http.MethodGet, http.MethodHead} {
		if a := e.sync(t, m, "pypi/index", storageKey); a.status != 200 {
			t.Errorf("%s index: %d %q", m, a.status, a.body)
		}
	}
	// The read routes are unchanged: the ai key still reads the source.
	if a := e.get(t, "pypi/simple/demo/", aiKey); a.status != 200 {
		t.Fatalf("read route: %d %q", a.status, a.body)
	}
}

// TestSyncRouteFollowsToggle: the toggle is read from the document's spec
// every Apply, also when the source's handlers are reused (sameSpec ignores
// Sync).
func TestSyncRouteFollowsToggle(t *testing.T) {
	e := newSvc(t, nil)
	m := section(true)
	e.s.Apply(docOf(m))
	first := e.s.cfg.Load().sources["pypi"]
	for i, on := range []bool{false, true, false, true} {
		m := section(true)
		m.Sources[0].Sync = on
		e.s.Apply(docOf(m))
		if e.s.cfg.Load().sources["pypi"] != first {
			t.Fatalf("step %d: the source's handlers were rebuilt", i)
		}
		a := e.sync(t, http.MethodGet, "pypi/index", storageKey)
		if on && a.status != 200 {
			t.Errorf("step %d (on): %d %q", i, a.status, a.body)
		}
		if !on && (a.status != 404 || a.code() != "mirror.sync_off") {
			t.Errorf("step %d (off): %d %q", i, a.status, a.body)
		}
	}
	// A source that leaves the document is unknown, whatever its toggle was.
	m = section(true)
	m.Sources = nil
	e.s.Apply(docOf(m))
	if a := e.sync(t, http.MethodGet, "pypi/index", storageKey); a.status != 404 || a.code() != "mirror.source_unknown" {
		t.Fatalf("source that left: %d %q", a.status, a.body)
	}
}

func TestSyncIndexPage(t *testing.T) {
	e := newSvc(t, nil)
	e.s.Apply(docOf(syncSection(true)))

	// A source holding nothing answers an empty list, never null.
	a := e.sync(t, http.MethodGet, "empty/index", storageKey)
	if a.status != 200 || !bytes.Contains(a.body, []byte(`"entries":[]`)) || !bytes.Contains(a.body, []byte(`"next":""`)) {
		t.Fatalf("empty source: %d %q", a.status, a.body)
	}

	putEntry(t, e.s.st, "files/c.whl", store.KindArtifact, store.OriginPrefill, "ccc", false)
	putEntry(t, e.s.st, "files/a.whl", store.KindArtifact, store.OriginOnDemand, "a", false)
	putEntry(t, e.s.st, "files/b.whl", store.KindArtifact, store.OriginOnDemand, "bb", true)
	putEntry(t, e.s.st, "simple/demo/", store.KindMeta, store.OriginOnDemand, "page", false)

	a = e.sync(t, http.MethodGet, "pypi/index", storageKey)
	if a.status != 200 || a.header.Get("Content-Type") != "application/json" || a.header.Get("Cache-Control") != "no-store" {
		t.Fatalf("index: %d %v %q", a.status, a.header, a.body)
	}
	p := decodePage(t, a)
	want := []syncIndexEntry{
		{Key: "files/a.whl", SHA256: hexSum([]byte("a")), Size: 1},
		{Key: "files/b.whl", SHA256: hexSum([]byte("bb")), Size: 2, Unverified: true},
		{Key: "files/c.whl", SHA256: hexSum([]byte("ccc")), Size: 3},
	}
	if fmt.Sprint(p.Entries) != fmt.Sprint(want) || p.Next != "" {
		t.Fatalf("index page %+v, want %+v and no next", p, want)
	}
	if n := bytes.Count(a.body, []byte(`"unverified"`)); n != 1 {
		t.Fatalf("unverified appears %d times in %q", n, a.body)
	}

	a = e.sync(t, http.MethodGet, "pypi/index?limit=2", storageKey)
	if p := decodePage(t, a); len(p.Entries) != 2 || p.Entries[1].Key != "files/b.whl" || p.Next != "files/b.whl" {
		t.Fatalf("limit=2: %+v", p)
	}
	a = e.sync(t, http.MethodGet, "pypi/index?limit=2&after=files%2Fb.whl", storageKey)
	if p := decodePage(t, a); len(p.Entries) != 1 || p.Entries[0].Key != "files/c.whl" || p.Next != "" {
		t.Fatalf("after=files/b.whl: %+v", p)
	}

	// HEAD answers the headers only.
	a = e.sync(t, http.MethodHead, "pypi/index", storageKey)
	if a.status != 200 || len(a.body) != 0 || a.header.Get("Content-Type") != "application/json" || a.header.Get("Cache-Control") != "no-store" {
		t.Fatalf("HEAD index: %d %v %q", a.status, a.header, a.body)
	}

	for _, q := range []string{
		"limit=0", "limit=1001", "limit=x", "limit=-1", "limit=+5", "limit=", "limit=10000",
		"after=" + strings.Repeat("a", 1025), "after=%01", "after=%ff", "after=%zz",
	} {
		a := e.sync(t, http.MethodGet, "pypi/index?"+q, storageKey)
		if a.status != 400 || a.code() != "mirror.bad_request" {
			t.Errorf("%.40s: %d %q", q, a.status, a.body)
		}
	}
	for _, q := range []string{"limit=1", "limit=1000", "after=" + strings.Repeat("a", 1024)} {
		if a := e.sync(t, http.MethodGet, "pypi/index?"+q, storageKey); a.status != 200 {
			t.Errorf("%.40s: %d %q", q, a.status, a.body)
		}
	}
	if n := e.up.total(); n != 0 {
		t.Fatalf("%d upstream requests", n)
	}
}

// TestSyncPageBoundedBySize: a page stops at maxSyncPageBytes of encoded
// JSON (no HTML escaping) and names the last key it holds as next, so paging
// on from it misses and repeats nothing.
func TestSyncPageBoundedBySize(t *testing.T) {
	const n = 1000
	entries := make([]store.Entry, n)
	for i := range entries {
		entries[i] = store.Entry{Key: fmt.Sprintf("%04d", i) + strings.Repeat("&", 1020), SHA256: hexSum([]byte("x")), Size: 1}
	}
	var seen []string
	rest := entries
	for pages := 0; len(rest) > 0; pages++ {
		if pages > 3 {
			t.Fatal("too many pages")
		}
		p := syncPage(rest, "")
		var buf bytes.Buffer
		enc := json.NewEncoder(&buf)
		enc.SetEscapeHTML(false)
		if err := enc.Encode(p); err != nil {
			t.Fatal(err)
		}
		if buf.Len() > maxSyncPageBytes {
			t.Fatalf("page %d is %d bytes, over %d", pages, buf.Len(), maxSyncPageBytes)
		}
		if len(p.Entries) == 0 {
			t.Fatalf("page %d is empty", pages)
		}
		for _, en := range p.Entries {
			seen = append(seen, en.Key)
		}
		rest = rest[len(p.Entries):]
		switch {
		case len(rest) == 0 && p.Next != "":
			t.Fatalf("last page %d names next %q", pages, p.Next)
		case len(rest) > 0 && p.Next != p.Entries[len(p.Entries)-1].Key:
			t.Fatalf("page %d: next is not the last key", pages)
		case pages == 0 && len(rest) == 0:
			t.Fatal("the first page was not cut by size")
		}
	}
	if len(seen) != n {
		t.Fatalf("paged %d keys, want %d", len(seen), n)
	}
	for i := range entries {
		if seen[i] != entries[i].Key {
			t.Fatalf("key %d out of order", i)
		}
	}
	// A page the store ends early keeps the store's next.
	if p := syncPage(entries[:2], entries[1].Key); len(p.Entries) != 2 || p.Next != entries[1].Key {
		t.Fatalf("store-limited page: %d entries, next %q", len(p.Entries), p.Next)
	}
}

// TestSyncIndexKeepsAmpersands: the index answer is encoded without HTML
// escaping.
func TestSyncIndexKeepsAmpersands(t *testing.T) {
	e := newSvc(t, nil)
	e.s.Apply(docOf(syncSection(true)))
	putEntry(t, e.s.st, "files/a&b.whl", store.KindArtifact, store.OriginOnDemand, "x", false)
	a := e.sync(t, http.MethodGet, "pypi/index", storageKey)
	if a.status != 200 || !bytes.Contains(a.body, []byte(`"files/a&b.whl"`)) || bytes.Contains(a.body, []byte(`\u0026`)) {
		t.Fatalf("index: %d %q", a.status, a.body)
	}
}

// TestSyncBlobFileMissing: an entry whose blob file is gone answers 500
// mirror.io_failed (store damage), not 404 mirror.not_held.
func TestSyncBlobFileMissing(t *testing.T) {
	e := newSvc(t, nil)
	e.s.log = slog.New(slog.DiscardHandler)
	e.s.Apply(docOf(syncSection(true)))
	en := putMeta(t, e.s.st, "files/a.whl", "aaa", nil, false)
	if err := os.Remove(filepath.Join(e.s.opts.Dir, "blobs", "sha256", en.SHA256[:2], en.SHA256)); err != nil {
		t.Fatal(err)
	}
	if a := e.sync(t, http.MethodGet, "pypi/blob?key=files%2Fa.whl", storageKey); a.status != 500 || a.code() != "mirror.io_failed" {
		t.Fatalf("blob: %d %q", a.status, a.body)
	}
}

func TestSyncBlob(t *testing.T) {
	var tick atomic.Int64
	base := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	e := newSvc(t, func(o *Options) {
		o.Now = func() time.Time { return base.Add(time.Duration(tick.Add(1)) * time.Second) }
	})
	e.s.Apply(docOf(syncSection(true)))
	manifest := `{"schemaVersion":2}`
	putMeta(t, e.s.st, "v2/lib/demo/manifests/sha256:abc", manifest, map[string]string{mirror.MetaContentType: ociManifestType}, false)
	putMeta(t, e.s.st, "files/raw.bin", "raw", nil, true)
	putEntry(t, e.s.st, "simple/demo/", store.KindMeta, store.OriginOnDemand, "page", false)
	before, _ := e.s.st.Lookup("pypi", "v2/lib/demo/manifests/sha256:abc")

	q := "pypi/blob?key=" + url.QueryEscape("v2/lib/demo/manifests/sha256:abc")
	a := do(t, http.MethodGet, e.srv.URL+"/v1/mirror-sync/"+q, storageKey, http.Header{"Range": {"bytes=0-1"}})
	h := a.header
	if a.status != 200 || string(a.body) != manifest {
		t.Fatalf("blob: %d %q", a.status, a.body)
	}
	if h.Get("Content-Length") != strconv.Itoa(len(manifest)) || h.Get(mirror.HeaderSHA256) != hexSum([]byte(manifest)) ||
		h.Get(mirror.HeaderContentTypeCopy) != ociManifestType || h.Get("Content-Type") != "application/octet-stream" ||
		h.Get("Cache-Control") != "no-store" || h.Get(mirror.HeaderUnverified) != "" || h.Get("Content-Range") != "" {
		t.Fatalf("blob headers: %v", h)
	}

	a = e.sync(t, http.MethodHead, q, storageKey)
	if a.status != 200 || len(a.body) != 0 || a.header.Get("Content-Length") != strconv.Itoa(len(manifest)) ||
		a.header.Get(mirror.HeaderSHA256) != hexSum([]byte(manifest)) || a.header.Get(mirror.HeaderContentTypeCopy) != ociManifestType {
		t.Fatalf("HEAD blob: %d %v %q", a.status, a.header, a.body)
	}

	a = e.sync(t, http.MethodGet, "pypi/blob?key=files%2Fraw.bin", storageKey)
	if a.status != 200 || string(a.body) != "raw" || a.header.Get(mirror.HeaderUnverified) != "1" ||
		a.header.Get(mirror.HeaderSHA256) != hexSum([]byte("raw")) || a.header.Get(mirror.HeaderContentTypeCopy) != "" {
		t.Fatalf("unverified blob: %d %v %q", a.status, a.header, a.body)
	}

	for _, p := range []string{"pypi/blob?key=simple%2Fdemo%2F", "pypi/blob?key=files%2Fabsent.whl", "empty/blob?key=files%2Fraw.bin"} {
		if a := e.sync(t, http.MethodGet, p, storageKey); a.status != 404 || a.code() != "mirror.not_held" {
			t.Errorf("%s: %d %q", p, a.status, a.body)
		}
	}
	for _, p := range []string{"pypi/blob", "pypi/blob?key=", "pypi/blob?key=" + strings.Repeat("k", 1025), "pypi/blob?key=a%7F", "pypi/blob?key=%zz"} {
		if a := e.sync(t, http.MethodGet, p, storageKey); a.status != 400 || a.code() != "mirror.bad_request" {
			t.Errorf("%.40s: %d %q", p, a.status, a.body)
		}
	}

	after, _ := e.s.st.Lookup("pypi", "v2/lib/demo/manifests/sha256:abc")
	if !after.LastAccess.Equal(before.LastAccess) {
		t.Fatalf("LastAccess moved from %v to %v", before.LastAccess, after.LastAccess)
	}
	if n := e.up.total(); n != 0 {
		t.Fatalf("%d upstream requests (internet on)", n)
	}
}
