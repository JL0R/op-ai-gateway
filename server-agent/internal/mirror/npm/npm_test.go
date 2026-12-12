// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package npm

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"op-ai-server-agent/internal/mirror"
	"op-ai-server-agent/internal/mirror/store"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

const (
	testBase       = "https://registry.npmjs.org/"
	testClientBase = "http://127.0.0.1:7480/npmjs/"
	demoName       = "demo-pkg"
	scopedName     = "@demo/scoped"
	demoTgzPath    = "demo-pkg/-/demo-pkg-1.0.0.tgz"
	corgiAccept    = "application/vnd.npm.install-v1+json; q=1.0, application/json; q=0.8, */*"
)

var (
	demoTgz100 = []byte("demo-pkg 1.0.0 tarball bytes")
	demoTgz110 = []byte("demo-pkg 1.1.0 tarball bytes")
	demoTgz200 = []byte("demo-pkg 2.0.0 tarball bytes")
	scopedTgz  = []byte("@demo/scoped 1.0.0 tarball bytes")
)

// version is one version of a fixture packument: its dist members ("" =
// absent; signatures is raw JSON).
type version struct {
	tarball, integrity, shasum, signatures string
}

func demoVersion(v string, body []byte) version {
	return version{
		tarball:    testBase + "demo-pkg/-/demo-pkg-" + v + ".tgz",
		integrity:  sri512(body),
		shasum:     hex1(body),
		signatures: `[{"keyid":"SHA256:demo","sig":"MEUC+/a<b>=="}]`,
	}
}

func scopedVersion() version {
	return version{tarball: testBase + "@demo/scoped/-/scoped-1.0.0.tgz", integrity: sri512(scopedTgz) + " " + sri1(scopedTgz)}
}

func versionsJSON(versions map[string]version) map[string]any {
	vs := map[string]any{}
	for v, x := range versions {
		dist := map[string]any{}
		if x.tarball != "" {
			dist["tarball"] = x.tarball
		}
		if x.integrity != "" {
			dist["integrity"] = x.integrity
		}
		if x.shasum != "" {
			dist["shasum"] = x.shasum
		}
		if x.signatures != "" {
			dist["signatures"] = json.RawMessage(x.signatures)
		}
		vs[v] = map[string]any{"name": "x", "version": v, "dist": dist}
	}
	return vs
}

func marshal(v any) []byte {
	var b bytes.Buffer
	enc := json.NewEncoder(&b)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(v); err != nil {
		panic(err)
	}
	return b.Bytes()
}

// fullDoc is the full packument of name (it has a description).
func fullDoc(name string, versions map[string]version) []byte {
	return marshal(map[string]any{
		"name": name, "description": "A <demo> & package", "dist-tags": map[string]string{"latest": "1.0.0"},
		"versions": versionsJSON(versions),
	})
}

// corgiDoc is the abbreviated packument of name (no description).
func corgiDoc(name string, versions map[string]version) []byte {
	return marshal(map[string]any{
		"name": name, "modified": "2026-12-01T00:00:00.000Z", "dist-tags": map[string]string{"latest": "1.0.0"},
		"versions": versionsJSON(versions),
	})
}

// fakeRegistry answers the fetcher in memory: packuments by escaped path
// and form (chosen by the request's Accept), files by escaped path; every
// request logged in order as "<path> <accept>".
type fakeRegistry struct {
	mu    sync.Mutex
	full  map[string][]byte
	corgi map[string][]byte
	files map[string][]byte
	// gate, when set, holds a file body back after its first bytes until
	// it is closed.
	gate chan struct{}
	log  []string
}

func (u *fakeRegistry) RoundTrip(r *http.Request) (*http.Response, error) {
	p := strings.TrimPrefix(r.URL.EscapedPath(), "/")
	accept := r.Header.Get("Accept")
	u.mu.Lock()
	defer u.mu.Unlock()
	u.log = append(u.log, p+" "+accept)
	resp := &http.Response{Request: r, Header: http.Header{}, StatusCode: http.StatusNotFound, Body: http.NoBody}
	body, ok := u.files[p]
	ctype := "application/octet-stream"
	if !ok {
		body, ok = u.full[p], u.full[p] != nil
		ctype = "application/json"
		if c := u.corgi[p]; c != nil && strings.Contains(accept, AcceptCorgi) {
			body, ok, ctype = c, true, AcceptCorgi
		}
	}
	if !ok {
		return resp, nil
	}
	resp.StatusCode, resp.ContentLength = http.StatusOK, int64(len(body))
	resp.Header.Set("Content-Type", ctype)
	resp.Body = io.NopCloser(bytes.NewReader(body))
	if u.gate != nil && ctype == "application/octet-stream" {
		resp.Body = &gatedBody{first: body[:len(body)/2], rest: body[len(body)/2:], gate: u.gate}
	}
	return resp, nil
}

// gatedBody returns first, then waits for gate (at most 5 s) before rest.
type gatedBody struct {
	first, rest []byte
	gate        chan struct{}
	waited      bool
}

func (g *gatedBody) Read(p []byte) (int, error) {
	if len(g.first) > 0 {
		n := copy(p, g.first)
		g.first = g.first[n:]
		return n, nil
	}
	if !g.waited {
		g.waited = true
		select {
		case <-g.gate:
		case <-time.After(5 * time.Second):
		}
	}
	if len(g.rest) == 0 {
		return 0, io.EOF
	}
	n := copy(p, g.rest)
	g.rest = g.rest[n:]
	return n, nil
}

func (g *gatedBody) Close() error { return nil }

func (u *fakeRegistry) count() int {
	u.mu.Lock()
	defer u.mu.Unlock()
	return len(u.log)
}

func (u *fakeRegistry) seen() []string {
	u.mu.Lock()
	defer u.mu.Unlock()
	return slices.Clone(u.log)
}

func (u *fakeRegistry) reset() {
	u.mu.Lock()
	u.log = nil
	u.mu.Unlock()
}

func (u *fakeRegistry) setFull(p string, b []byte) {
	u.mu.Lock()
	u.full[p] = b
	u.mu.Unlock()
}

type npmEnv struct {
	t      *testing.T
	up     *fakeRegistry
	online atomic.Bool
	// shift moves the store's clock, which stamps FetchedAt.
	shift atomic.Int64
	dir   string
	st    *store.Store
	cache *mirror.Cache
	h     http.Handler
	src   mirror.Source
}

// newNpmEnv publishes demo-pkg (1.0.0 in both forms; 2.0.0 without any
// hash) and @demo/scoped with their tarballs, over a fresh store.
func newNpmEnv(t *testing.T) *npmEnv {
	t.Helper()
	e := &npmEnv{
		t:   t,
		up:  &fakeRegistry{full: map[string][]byte{}, corgi: map[string][]byte{}, files: map[string][]byte{}},
		dir: t.TempDir(),
		src: mirror.Source{Name: "npmjs", Type: "npm", BaseURLField: BaseURLField, Config: map[string]string{BaseURLField: testBase}},
	}
	e.online.Store(true)
	demo := map[string]version{"1.0.0": demoVersion("1.0.0", demoTgz100), "2.0.0": {tarball: testBase + "demo-pkg/-/demo-pkg-2.0.0.tgz"}}
	e.up.full[demoName] = fullDoc(demoName, demo)
	e.up.corgi[demoName] = corgiDoc(demoName, demo)
	e.up.full["@demo%2fscoped"] = fullDoc(scopedName, map[string]version{"1.0.0": scopedVersion()})
	e.up.files[demoTgzPath] = demoTgz100
	e.up.files["demo-pkg/-/demo-pkg-1.1.0.tgz"] = demoTgz110
	e.up.files["demo-pkg/-/demo-pkg-2.0.0.tgz"] = demoTgz200
	e.up.files["@demo/scoped/-/scoped-1.0.0.tgz"] = scopedTgz
	e.open()
	t.Cleanup(func() { _ = e.st.Close() })
	return e
}

// open opens a store on a fresh directory with a new adapter over it.
func (e *npmEnv) open() {
	e.t.Helper()
	now := func() time.Time { return time.Now().Add(time.Duration(e.shift.Load())) }
	st, err := store.Open(e.dir, store.Options{Now: now, Logger: slog.New(slog.DiscardHandler)})
	if err != nil {
		e.t.Fatal(err)
	}
	e.st = st
	f := mirror.NewFetcher(mirror.FetcherOptions{
		Internet: e.online.Load, Transport: e.up,
		Getenv: func(string) string { return "" }, Logger: slog.New(slog.DiscardHandler),
	})
	e.cache = mirror.NewCache(st, f)
	e.h = New().Handler(e.env())
}

// fresh replaces the store with an empty one in a new directory.
func (e *npmEnv) fresh() {
	e.t.Helper()
	if err := e.st.Close(); err != nil {
		e.t.Fatal(err)
	}
	e.dir = e.t.TempDir()
	e.open()
}

func (e *npmEnv) env() mirror.Env {
	return mirror.Env{Source: e.src, Cache: e.cache, Origin: store.OriginOnDemand}
}

type answer struct {
	status  int
	header  http.Header
	body    []byte
	aborted bool
}

// get sends a GET of target with the test's base header and the given
// header pairs (an empty value removes the header).
func (e *npmEnv) get(target string, hdr ...string) answer {
	e.t.Helper()
	return e.do(http.MethodGet, target, httptest.NewRecorder(), hdr...)
}

func (e *npmEnv) do(method, target string, w http.ResponseWriter, hdr ...string) answer {
	e.t.Helper()
	req := httptest.NewRequest(method, "/"+target, http.NoBody)
	req.Header.Set(mirror.HeaderBase, testClientBase)
	for i := 0; i+1 < len(hdr); i += 2 {
		if hdr[i+1] == "" {
			req.Header.Del(hdr[i])
		} else {
			req.Header.Set(hdr[i], hdr[i+1])
		}
	}
	aborted := false
	func() {
		defer func() {
			if p := recover(); p != nil {
				if p != http.ErrAbortHandler {
					panic(p)
				}
				aborted = true
			}
		}()
		e.h.ServeHTTP(w, req)
	}()
	rec := recorderOf(w)
	return answer{status: rec.Code, header: rec.Header(), body: rec.Body.Bytes(), aborted: aborted}
}

func recorderOf(w http.ResponseWriter) *httptest.ResponseRecorder {
	if s, ok := w.(*signalWriter); ok {
		return s.ResponseRecorder
	}
	return w.(*httptest.ResponseRecorder)
}

// signalWriter closes wrote on the first body write.
type signalWriter struct {
	*httptest.ResponseRecorder
	once  sync.Once
	wrote chan struct{}
}

func (s *signalWriter) Write(b []byte) (int, error) {
	n, err := s.ResponseRecorder.Write(b)
	s.once.Do(func() { close(s.wrote) })
	return n, err
}

func (e *npmEnv) stored(key string) bool {
	_, ok := e.st.Lookup(e.src.Name, key)
	return ok
}

// age re-stores the meta entry key as if fetched d ago.
func (e *npmEnv) age(key string, d time.Duration) {
	e.t.Helper()
	ent, ok := e.st.Lookup(e.src.Name, key)
	if !ok {
		e.t.Fatalf("age: %s not stored", key)
	}
	b, err := e.st.OpenBlob(ent)
	if err != nil {
		e.t.Fatal(err)
	}
	body, err := io.ReadAll(b)
	_ = b.Close()
	if err != nil {
		e.t.Fatal(err)
	}
	e.shift.Store(int64(-d))
	defer e.shift.Store(0)
	w, err := e.st.Begin(e.src.Name, key, store.KindMeta)
	if err != nil {
		e.t.Fatal(err)
	}
	if _, err := w.Write(body); err != nil {
		e.t.Fatal(err)
	}
	if _, err := w.Commit(ent.Meta, ent.Origin, ""); err != nil {
		e.t.Fatal(err)
	}
}

func errCode(t *testing.T, a answer) string {
	t.Helper()
	var v struct {
		Code string `json:"code"`
	}
	if err := json.Unmarshal(a.body, &v); err != nil {
		t.Fatalf("error body %q: %v", a.body, err)
	}
	return v.Code
}

func wantStatus(t *testing.T, a answer, status int) {
	t.Helper()
	if a.status != status || a.aborted {
		t.Fatalf("status %d (aborted %v), want %d; body %q", a.status, a.aborted, status, a.body)
	}
}

func wantPlain404(t *testing.T, a answer) {
	t.Helper()
	wantStatus(t, a, http.StatusNotFound)
	if a.header.Get(mirror.HeaderMirror) != "" {
		t.Fatalf("plain 404 carries %s: %q", mirror.HeaderMirror, a.header.Get(mirror.HeaderMirror))
	}
}

func wantMissOffline(t *testing.T, a answer) {
	t.Helper()
	wantStatus(t, a, http.StatusNotFound)
	if a.header.Get(mirror.HeaderMirror) != mirror.MissOffline {
		t.Fatalf("404 without miss-offline: %v", a.header)
	}
}

func sha256Hex(b []byte) string {
	s := sha256.Sum256(b)
	return hex.EncodeToString(s[:])
}

func TestPackumentFormsByAccept(t *testing.T) {
	e := newNpmEnv(t)
	a := e.get(demoName, "Accept", corgiAccept)
	wantStatus(t, a, http.StatusOK)
	if got := e.up.seen(); len(got) != 1 || got[0] != demoName+" "+AcceptCorgi {
		t.Fatalf("upstream saw %q", got)
	}
	if !e.stored(CorgiPrefix+demoName) || e.stored(demoName) {
		t.Fatalf("abbreviated form not stored under its key")
	}
	if a.header.Get(mirror.HeaderKey) != CorgiPrefix+demoName || a.header.Get("Content-Type") != AcceptCorgi {
		t.Fatalf("abbreviated answer headers %v", a.header)
	}
	if bytes.Contains(a.body, []byte("description")) {
		t.Fatalf("abbreviated answer is the full form: %s", a.body)
	}
	f := e.get(demoName, "Accept", "application/json")
	wantStatus(t, f, http.StatusOK)
	if got := e.up.seen(); len(got) != 2 || got[1] != demoName+" application/json" {
		t.Fatalf("upstream saw %q", got)
	}
	if !e.stored(demoName) || f.header.Get(mirror.HeaderKey) != "" || f.header.Get("Content-Type") != "application/json" {
		t.Fatalf("full answer headers %v", f.header)
	}
	if !bytes.Contains(f.body, []byte("description")) {
		t.Fatalf("full answer is not the full form: %s", f.body)
	}
	for _, x := range []answer{a, f} {
		if x.header.Get("Cache-Control") != "public, max-age=300" || x.header.Get("Vary") != "Accept, X-OP-Mirror-Base" {
			t.Fatalf("cache headers %v", x.header)
		}
	}
	e.up.reset()
	wantStatus(t, e.get(demoName, "Accept", corgiAccept), http.StatusOK)
	wantStatus(t, e.get(demoName), http.StatusOK)
	if n := e.up.count(); n != 0 {
		t.Fatalf("second GETs within 5 min made %d requests", n)
	}
	// Older than 5 min: refreshed.
	e.age(demoName, 6*time.Minute)
	wantStatus(t, e.get(demoName), http.StatusOK)
	if n := e.up.count(); n != 1 {
		t.Fatalf("stale packument: %d requests", n)
	}
	// HEAD answers the headers only.
	h := e.do(http.MethodHead, demoName, httptest.NewRecorder())
	if h.status != http.StatusOK || len(h.body) != 0 || h.header.Get("Content-Type") != "application/json" {
		t.Fatalf("HEAD: %d %v %q", h.status, h.header, h.body)
	}
}

func TestCorgiFallsBackToFull(t *testing.T) {
	e := newNpmEnv(t)
	wantStatus(t, e.get(demoName), http.StatusOK)
	e.online.Store(false)
	e.up.reset()
	a := e.get(demoName, "Accept", corgiAccept)
	wantStatus(t, a, http.StatusOK)
	if a.header.Get("Content-Type") != "application/json" || !bytes.Contains(a.body, []byte("description")) {
		t.Fatalf("fallback answer %v %s", a.header, a.body)
	}
	if a.header.Get(mirror.HeaderKey) != "" {
		t.Fatalf("full form at its own path names a key: %v", a.header)
	}
	// The abbreviated path answered with the full form names the full key.
	c := e.get(CorgiPrefix + demoName)
	wantStatus(t, c, http.StatusOK)
	if c.header.Get(mirror.HeaderKey) != demoName || c.header.Get("Content-Type") != "application/json" {
		t.Fatalf("corgi path fallback headers %v", c.header)
	}
	if n := e.up.count(); n != 0 {
		t.Fatalf("offline fallback made %d requests", n)
	}
	// Nothing held at all: a miss offline.
	wantMissOffline(t, e.get(CorgiPrefix+"other-pkg"))
}

func TestCorgiPathServesAbbreviated(t *testing.T) {
	e := newNpmEnv(t)
	a := e.get(CorgiPrefix+demoName, "Accept", "application/json")
	wantStatus(t, a, http.StatusOK)
	if a.header.Get("Content-Type") != AcceptCorgi || a.header.Get(mirror.HeaderKey) != CorgiPrefix+demoName {
		t.Fatalf("corgi path headers %v", a.header)
	}
	if got := e.up.seen(); len(got) != 1 || got[0] != demoName+" "+AcceptCorgi {
		t.Fatalf("upstream saw %q", got)
	}
}

func TestScopedNameEncodedAndPlain(t *testing.T) {
	e := newNpmEnv(t)
	wantStatus(t, e.get("@demo%2fscoped"), http.StatusOK)
	wantStatus(t, e.get("@demo/scoped"), http.StatusOK)
	if got := e.up.seen(); len(got) != 1 || got[0] != "@demo%2fscoped application/json" {
		t.Fatalf("upstream saw %q", got)
	}
	if !e.stored(scopedName) {
		t.Fatalf("scoped packument not stored under %s", scopedName)
	}
	a := e.get("@demo/scoped/-/scoped-1.0.0.tgz")
	wantStatus(t, a, http.StatusOK)
	if !bytes.Equal(a.body, scopedTgz) {
		t.Fatalf("scoped tarball %q", a.body)
	}
}

func TestTarballVerified(t *testing.T) {
	e := newNpmEnv(t)
	wantStatus(t, e.get(demoName), http.StatusOK)
	a := e.get(demoTgzPath)
	wantStatus(t, a, http.StatusOK)
	if !bytes.Equal(a.body, demoTgz100) || !e.stored(demoTgzPath) {
		t.Fatalf("tarball %q, stored %v", a.body, e.stored(demoTgzPath))
	}

	// A tampered body streamed after its first bytes went out: aborted,
	// nothing stored.
	t2 := newNpmEnv(t)
	t2.up.files[demoTgzPath] = []byte("demo-pkg 1.0.0 TAMPERED bytes")
	wantStatus(t, t2.get(demoName), http.StatusOK)
	t2.up.gate = make(chan struct{})
	w := &signalWriter{ResponseRecorder: httptest.NewRecorder(), wrote: t2.up.gate}
	b := t2.do(http.MethodGet, demoTgzPath, w)
	if !b.aborted {
		t.Fatalf("tampered tarball: status %d, body %q, not aborted", b.status, b.body)
	}
	if t2.stored(demoTgzPath) {
		t.Fatal("tampered tarball stored")
	}
}

func TestTarballWithoutPackument(t *testing.T) {
	e := newNpmEnv(t)
	a := e.get(demoTgzPath)
	wantStatus(t, a, http.StatusOK)
	if got := e.up.seen(); len(got) != 2 || got[0] != demoName+" application/json" || !strings.HasPrefix(got[1], demoTgzPath+" ") {
		t.Fatalf("upstream saw %q", got)
	}
	if !bytes.Equal(a.body, demoTgz100) {
		t.Fatalf("tarball %q", a.body)
	}

	// A store holding only the tarball, internet off: served from it.
	e.fresh()
	if _, err := e.env().PutArtifact(demoTgzPath, demoTgz100, sha256Hex(demoTgz100), nil); err != nil {
		t.Fatal(err)
	}
	e.online.Store(false)
	e.up.reset()
	a = e.get(demoTgzPath)
	wantStatus(t, a, http.StatusOK)
	if !bytes.Equal(a.body, demoTgz100) || e.up.count() != 0 {
		t.Fatalf("held tarball %q, %d requests", a.body, e.up.count())
	}

	// Nothing held, internet off: a miss offline.
	e.fresh()
	e.online.Store(false)
	wantMissOffline(t, e.get(demoTgzPath))
}

func TestTarballNotListedRefreshesOnce(t *testing.T) {
	e := newNpmEnv(t)
	wantStatus(t, e.get(demoName), http.StatusOK)
	e.age(demoName, 6*time.Minute)
	// Upstream publishes 1.1.0 since.
	e.up.setFull(demoName, fullDoc(demoName, map[string]version{"1.0.0": demoVersion("1.0.0", demoTgz100), "1.1.0": demoVersion("1.1.0", demoTgz110)}))
	e.up.reset()
	a := e.get("demo-pkg/-/demo-pkg-1.1.0.tgz")
	wantStatus(t, a, http.StatusOK)
	if got := e.up.seen(); len(got) != 2 || got[0] != demoName+" application/json" {
		t.Fatalf("upstream saw %q", got)
	}
	if !bytes.Equal(a.body, demoTgz110) {
		t.Fatalf("tarball %q", a.body)
	}

	// A version still absent: one refresh of the stale copy, then a plain
	// 404; asked again against the fresh copy, no request.
	e.age(demoName, 6*time.Minute)
	e.up.reset()
	wantPlain404(t, e.get("demo-pkg/-/demo-pkg-9.9.9.tgz"))
	wantPlain404(t, e.get("demo-pkg/-/demo-pkg-9.9.9.tgz"))
	if got := e.up.seen(); len(got) != 1 || got[0] != demoName+" application/json" {
		t.Fatalf("upstream saw %q, want exactly one refresh", got)
	}
}

func TestTarballNoUsableHash(t *testing.T) {
	e := newNpmEnv(t)
	wantStatus(t, e.get(demoName), http.StatusOK)
	e.up.reset()
	a := e.get("demo-pkg/-/demo-pkg-2.0.0.tgz")
	wantStatus(t, a, http.StatusConflict)
	if errCode(t, a) != "mirror.integrity_unknown" {
		t.Fatalf("code %q", errCode(t, a))
	}
	if e.stored("demo-pkg/-/demo-pkg-2.0.0.tgz") || e.up.count() != 0 {
		t.Fatalf("stored %v, %d requests", e.stored("demo-pkg/-/demo-pkg-2.0.0.tgz"), e.up.count())
	}
}

func TestTarballFromAbbreviatedForm(t *testing.T) {
	e := newNpmEnv(t)
	wantStatus(t, e.get(demoName, "Accept", corgiAccept), http.StatusOK)
	e.up.reset()
	wantStatus(t, e.get(demoTgzPath), http.StatusOK)
	if got := e.up.seen(); len(got) != 1 || !strings.HasPrefix(got[0], demoTgzPath+" ") {
		t.Fatalf("upstream saw %q, want the tarball only", got)
	}
}

func TestNpmSpecialRoutes(t *testing.T) {
	e := newNpmEnv(t)
	e.up.full["-/npm/v1/keys"] = []byte(`{"keys":[{"keyid":"SHA256:demo"}]}`)
	a := e.get("-/ping")
	wantStatus(t, a, http.StatusOK)
	if string(a.body) != "{}" || e.up.count() != 0 {
		t.Fatalf("ping %q, %d requests", a.body, e.up.count())
	}
	k := e.get("-/npm/v1/keys")
	wantStatus(t, k, http.StatusOK)
	if string(k.body) != `{"keys":[{"keyid":"SHA256:demo"}]}` || k.header.Get("Content-Type") != "application/json" || !e.stored("-/npm/v1/keys") {
		t.Fatalf("keys %v %q", k.header, k.body)
	}
	e.up.reset()
	e.age("-/npm/v1/keys", 59*time.Minute)
	wantStatus(t, e.get("-/npm/v1/keys"), http.StatusOK)
	if n := e.up.count(); n != 0 {
		t.Fatalf("keys within 1 h: %d requests", n)
	}
	e.age("-/npm/v1/keys", 61*time.Minute)
	wantStatus(t, e.get("-/npm/v1/keys"), http.StatusOK)
	if n := e.up.count(); n != 1 {
		t.Fatalf("keys after 1 h: %d requests", n)
	}
	e.up.reset()
	q := e.get("-/v1/search?text=x")
	wantStatus(t, q, http.StatusBadRequest)
	if errCode(t, q) != "mirror.bad_request" {
		t.Fatalf("query code %q", errCode(t, q))
	}
	for _, p := range []string{"-/v1/search", NotMirroredPath, "-/package/demo-pkg/dist-tags", "-"} {
		wantPlain404(t, e.get(p))
	}
	if n := e.up.count(); n != 0 {
		t.Fatalf("special routes made %d requests", n)
	}
	put := e.do(http.MethodPut, demoName, httptest.NewRecorder())
	if put.status != http.StatusMethodNotAllowed || put.header.Get("Allow") != "GET, HEAD" {
		t.Fatalf("PUT: %d %v", put.status, put.header)
	}
}

func TestNpmBadPaths(t *testing.T) {
	e := newNpmEnv(t)
	for _, p := range []string{"demo-pkg/../x", "demo-pkg/./x", "demo%20pkg", "demo-pkg/", "a//b", strings.Repeat("a", 513), "demo-pkg?", "demo:pkg"} {
		a := e.get(p)
		if a.status != http.StatusBadRequest {
			t.Errorf("%q: status %d, want 400", p, a.status)
		}
	}
	for _, p := range []string{"", "_demo", ".demo", "demo-pkg/-/x.zip", "demo-pkg/-/a/b.tgz", "demo-pkg/x", "@demo", "@demo/scoped/x"} {
		wantPlain404(t, e.get(p))
	}
	if n := e.up.count(); n != 0 {
		t.Fatalf("bad paths made %d requests", n)
	}
}

func TestUpstream404NotStored(t *testing.T) {
	e := newNpmEnv(t)
	wantPlain404(t, e.get("unknown-pkg"))
	wantPlain404(t, e.get("unknown-pkg", "Accept", corgiAccept))
	wantPlain404(t, e.get("unknown-pkg/-/unknown-pkg-1.0.0.tgz"))
	if e.stored("unknown-pkg") || e.stored(CorgiPrefix+"unknown-pkg") {
		t.Fatal("an upstream 404 was stored")
	}
}

func TestNpmDescriptor(t *testing.T) {
	d := New().Type()
	if d.Type != "npm" || d.Tool != "npm" || !d.Primary || d.AdapterVersion != 1 {
		t.Fatalf("descriptor %+v", d)
	}
	if len(d.ConfigFields) != 1 || d.ConfigFields[0].Name != BaseURLField || d.ConfigFields[0].Kind != "url" || !d.ConfigFields[0].Required {
		t.Fatalf("config fields %+v", d.ConfigFields)
	}
	if len(d.Presets) != 1 || d.Presets[0].Name != "npmjs" || d.Presets[0].Config[BaseURLField] != "https://registry.npmjs.org/" ||
		d.Presets[0].RedirectHosts == nil || len(d.Presets[0].RedirectHosts) != 0 {
		t.Fatalf("presets %+v", d.Presets)
	}
	if len(d.TargetFields) != 2 {
		t.Fatalf("target fields %+v", d.TargetFields)
	}
	osF, cpuF := d.TargetFields[0], d.TargetFields[1]
	if osF.Name != TargetOS || osF.Kind != "enum" || osF.Default != "linux" || !slices.Equal(osF.Enum, []string{"linux", "darwin", "win32"}) {
		t.Fatalf("os field %+v", osF)
	}
	if cpuF.Name != TargetCPU || cpuF.Kind != "enum" || cpuF.Default != "x64" || !slices.Equal(cpuF.Enum, []string{"x64", "arm64"}) {
		t.Fatalf("cpu field %+v", cpuF)
	}
	if New().BaseURLField() != BaseURLField {
		t.Fatal("BaseURLField")
	}
	for _, s := range []string{"lodash", "lodash@^4.17.0", "@types/node@>=20 <23", "JSONStream@1.3.5", "@demo/scoped", "a.b~c-d"} {
		if !ValidSpec(s) {
			t.Errorf("ValidSpec(%q) = false", s)
		}
	}
	for _, s := range []string{"-g", ".hidden", "npm:lodash@1", "user/repo", "git+https://x", "file:../x", "a@b:c", "", "lodash@", "_x", "@/x", "@a/", "lodash@1/2", strings.Repeat("a", 215), "a@" + strings.Repeat("1", 129)} {
		if ValidSpec(s) {
			t.Errorf("ValidSpec(%q) = true", s)
		}
	}
	if !ValidName(strings.Repeat("a", 214)) || ValidName(strings.Repeat("a", 215)) || !ValidName("@demo/scoped") || ValidName("@.demo/x") {
		t.Error("ValidName bounds")
	}
	if TarballPath(scopedName, "scoped-1.0.0.tgz") != "@demo/scoped/-/scoped-1.0.0.tgz" {
		t.Error("TarballPath")
	}
}

// TestTarballUnusableSums: a version whose integrity SHA-1 disagrees with
// its shasum, and a file two versions list with different sums, answer
// mirror.integrity_unknown without a request; nothing is stored.
func TestTarballUnusableSums(t *testing.T) {
	e := newNpmEnv(t)
	bad := demoVersion("3.0.0", demoTgz100)
	bad.integrity = sri1(demoTgz100) // the shasum is that of demoTgz100 too ...
	bad.shasum = hex1(demoTgz110)    // ... but not any more
	twiceA := demoVersion("3.1.0", demoTgz100)
	twiceB := demoVersion("3.1.0", demoTgz110) // the same file, other sums
	e.up.setFull(demoName, fullDoc(demoName, map[string]version{"3.0.0": bad, "3.1.0": twiceA, "3.1.0-again": twiceB}))
	e.up.files["demo-pkg/-/demo-pkg-3.0.0.tgz"] = demoTgz100
	e.up.files["demo-pkg/-/demo-pkg-3.1.0.tgz"] = demoTgz100
	wantStatus(t, e.get(demoName), http.StatusOK)
	e.up.reset()
	for _, p := range []string{"demo-pkg/-/demo-pkg-3.0.0.tgz", "demo-pkg/-/demo-pkg-3.1.0.tgz"} {
		a := e.get(p)
		wantStatus(t, a, http.StatusConflict)
		if errCode(t, a) != "mirror.integrity_unknown" || e.stored(p) {
			t.Fatalf("%s: code %q, stored %v", p, errCode(t, a), e.stored(p))
		}
	}
	if n := e.up.count(); n != 0 {
		t.Fatalf("unusable sums made %d requests", n)
	}
}

// TestTarballOnRefetchPeerCache: on a fill's refetch handler (a peer cache
// whose Held is always false) the lookup reads the packument the local store
// holds (Env.Stored) without asking the holder for it, and takes only the
// tarball from the holder, verified.
func TestTarballOnRefetchPeerCache(t *testing.T) {
	e := newNpmEnv(t)
	wantStatus(t, e.get(demoName), http.StatusOK)
	var (
		mu    sync.Mutex
		asked []string
	)
	get := func(_ context.Context, _ mirror.Source, key string, _ http.Header) (*http.Response, error) {
		mu.Lock()
		asked = append(asked, key)
		mu.Unlock()
		resp := &http.Response{StatusCode: http.StatusNotFound, Header: http.Header{}, Body: http.NoBody}
		if key == demoTgzPath {
			resp.StatusCode, resp.ContentLength = http.StatusOK, int64(len(demoTgz100))
			resp.Body = io.NopCloser(bytes.NewReader(demoTgz100))
		}
		return resp, nil
	}
	peer := mirror.Env{Source: e.src, Cache: mirror.NewPeerCache(e.st, get, true), Origin: store.OriginPrefill}
	if _, held := peer.Held(demoName); held {
		t.Fatal("refetch peer cache reports a held entry")
	}
	e.h = New().Handler(peer)
	e.up.reset()
	a := e.get(demoTgzPath)
	wantStatus(t, a, http.StatusOK)
	if !bytes.Equal(a.body, demoTgz100) || !e.stored(demoTgzPath) {
		t.Fatalf("tarball %q, stored %v", a.body, e.stored(demoTgzPath))
	}
	mu.Lock()
	defer mu.Unlock()
	if len(asked) != 1 || asked[0] != demoTgzPath || e.up.count() != 0 {
		t.Fatalf("holder asked %q, upstream %d requests; want the tarball from the holder only", asked, e.up.count())
	}
}

// TestStoredIndexEvictedEntry: a stored packument that goes away between
// the lookup and the read is not read from the download that starts (it can
// never match), and nothing is stored under its key.
func TestStoredIndexEvictedEntry(t *testing.T) {
	e := newNpmEnv(t)
	wantStatus(t, e.get(demoName), http.StatusOK)
	ent, ok := e.st.Lookup(e.src.Name, demoName)
	if !ok {
		t.Fatal("packument not stored")
	}
	if err := e.cache.Remove(e.src, demoName); err != nil {
		t.Fatal(err)
	}
	st := newState()
	if idx := st.storedIndex(t.Context(), e.env(), demoName, ent, testBase+demoName); idx != nil {
		t.Fatalf("index from a vanished entry: %+v", idx)
	}
	if e.stored(demoName) {
		t.Fatal("a vanished packument was replaced")
	}
}

func TestSplitTarballPath(t *testing.T) {
	for _, c := range []struct {
		p, name, file string
		ok            bool
	}{
		{"demo-pkg/-/demo-pkg-1.0.0.tgz", "demo-pkg", "demo-pkg-1.0.0.tgz", true},
		{"@demo/scoped/-/scoped-1.0.0+build.1.tgz", "@demo/scoped", "scoped-1.0.0+build.1.tgz", true},
		{"demo-pkg/-/.tgz", "demo-pkg", ".tgz", true}, // validFile's rule, the adapter's own
		{"demo-pkg/-/demo-pkg-1.0.0.tar", "", "", false},
		{"demo-pkg/-/sub/demo-pkg-1.0.0.tgz", "", "", false},
		{"demo-pkg/demo-pkg-1.0.0.tgz", "", "", false},
		{"@demo/-/x.tgz", "", "", false},
		{".hidden/-/x.tgz", "", "", false},
		{"demo-pkg", "", "", false},
		{"-/op-mirror/corgi/demo-pkg", "", "", false},
		{"demo pkg/-/x.tgz", "", "", false},
	} {
		name, file, ok := SplitTarballPath(c.p)
		if name != c.name || file != c.file || ok != c.ok {
			t.Errorf("SplitTarballPath(%q) = %q, %q, %v; want %q, %q, %v", c.p, name, file, ok, c.name, c.file, c.ok)
		}
		if ok && TarballPath(name, file) != c.p {
			t.Errorf("TarballPath(%q, %q) != %q", name, file, c.p)
		}
	}
}
