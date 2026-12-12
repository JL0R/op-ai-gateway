// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package conda

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"op-ai-server-agent/internal/mirror"
	"op-ai-server-agent/internal/mirror/pypi"
	"op-ai-server-agent/internal/mirror/store"
	"os"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/klauspost/compress/zstd"
)

const (
	testBase    = "https://conda.anaconda.org/conda-forge/"
	testChannel = "conda-forge"
	zlibFile    = "zlib-1.3.1-h4ab18f5_1.tar.bz2"
	numpyFile   = "numpy-2.1.0-py312h1103770_0.conda"
	pythonFile  = "python-3.12.7-hc5c86c4_0_cpython.conda"
	newpkgFile  = "newpkg-1.0-0.conda"
)

// The package bytes the fixture repodata (testdata/repodata.json) lists the
// SHA-256 of.
var (
	zlibBody   = []byte("zlib tar.bz2 package bytes")
	numpyBody  = []byte("numpy conda package bytes")
	pythonBody = []byte("python conda package bytes")
	newpkgBody = []byte("newpkg conda package bytes")
)

// fixture returns a testdata file.
func fixture(t *testing.T, name string) []byte {
	t.Helper()
	b, err := os.ReadFile("testdata/" + name)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func zstdOf(t *testing.T, b []byte) []byte {
	t.Helper()
	var out bytes.Buffer
	w, err := zstd.NewWriter(&out)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := w.Write(b); err != nil {
		t.Fatal(err)
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	return out.Bytes()
}

// repodataOf is a plain repodata listing files with the SHA-256 of their
// bodies (.conda names under packages.conda, the rest under packages).
func repodataOf(files map[string][]byte) []byte {
	pkgs, condas := map[string]any{}, map[string]any{}
	for name, body := range files {
		rec := map[string]any{"sha256": sha256Hex(body), "size": len(body)}
		if strings.HasSuffix(name, ".conda") {
			condas[name] = rec
		} else {
			pkgs[name] = rec
		}
	}
	b, err := json.Marshal(map[string]any{"info": map[string]any{"subdir": "linux-64"}, "packages": pkgs, "packages.conda": condas, "repodata_version": 1})
	if err != nil {
		panic(err)
	}
	return b
}

// fakeChannel answers the fetcher in memory by escaped path below the host
// ("conda-forge/linux-64/repodata.json"), logging every path in order. A
// path in broken answers 200 with a body that fails after its first bytes;
// a path in gated sends the first half of its body, then the rest only once
// its gate is closed.
type fakeChannel struct {
	mu     sync.Mutex
	files  map[string][]byte
	broken map[string]bool
	gated  map[string]chan struct{}
	log    []string
}

func (u *fakeChannel) RoundTrip(r *http.Request) (*http.Response, error) {
	p := strings.TrimPrefix(r.URL.EscapedPath(), "/")
	u.mu.Lock()
	defer u.mu.Unlock()
	u.log = append(u.log, p)
	resp := &http.Response{Request: r, Header: http.Header{}, StatusCode: http.StatusNotFound, Body: http.NoBody}
	if u.broken[p] {
		resp.StatusCode = http.StatusOK
		resp.Body = io.NopCloser(io.MultiReader(strings.NewReader("{\"info\":"), errReader{}))
		return resp, nil
	}
	body, ok := u.files[p]
	if !ok {
		return resp, nil
	}
	resp.StatusCode, resp.ContentLength = http.StatusOK, int64(len(body))
	ctype := "application/octet-stream"
	if strings.HasSuffix(p, ".json") {
		ctype = "application/json"
	}
	resp.Header.Set("Content-Type", ctype)
	resp.Body = io.NopCloser(bytes.NewReader(body))
	if gate := u.gated[p]; gate != nil {
		resp.Body = io.NopCloser(io.MultiReader(bytes.NewReader(body[:len(body)/2]), &gatedReader{gate: gate, rest: body[len(body)/2:]}))
	}
	return resp, nil
}

// gatedReader returns rest once gate is closed.
type gatedReader struct {
	gate chan struct{}
	rest []byte
}

func (g *gatedReader) Read(p []byte) (int, error) {
	<-g.gate
	if len(g.rest) == 0 {
		return 0, io.EOF
	}
	n := copy(p, g.rest)
	g.rest = g.rest[n:]
	return n, nil
}

type errReader struct{}

func (errReader) Read([]byte) (int, error) { return 0, errors.New("connection reset") }

func (u *fakeChannel) set(p string, b []byte) {
	u.mu.Lock()
	defer u.mu.Unlock()
	if b == nil {
		delete(u.files, p)
		return
	}
	u.files[p] = b
}

func (u *fakeChannel) count() int {
	u.mu.Lock()
	defer u.mu.Unlock()
	return len(u.log)
}

func (u *fakeChannel) seen() []string {
	u.mu.Lock()
	defer u.mu.Unlock()
	return slices.Clone(u.log)
}

func (u *fakeChannel) reset() {
	u.mu.Lock()
	u.log = nil
	u.mu.Unlock()
}

type condaEnv struct {
	t      *testing.T
	up     *fakeChannel
	online atomic.Bool
	// shift moves the store's clock, which stamps FetchedAt.
	shift atomic.Int64
	dir   string
	st    *store.Store
	cache *mirror.Cache
	a     adapter
	h     http.Handler
	src   mirror.Source
	// plain, zst are the fixture repodata as served for linux-64.
	plain, zst []byte
}

// newCondaEnv publishes the fixture repodata for linux-64 in all three
// variants and its three packages, over a fresh store, with an adapter
// whose index bound is maxEntries.
func newCondaEnv(t *testing.T, maxEntries int) *condaEnv {
	t.Helper()
	e := &condaEnv{
		t:   t,
		up:  &fakeChannel{files: map[string][]byte{}, broken: map[string]bool{}, gated: map[string]chan struct{}{}},
		dir: t.TempDir(),
		src: mirror.Source{
			Name: "conda-forge", Type: "conda", BaseURLField: BaseURLField,
			Config: map[string]string{BaseURLField: testBase, ChannelField: testChannel},
		},
		a: adapter{st: newState(maxEntries)},
	}
	e.online.Store(true)
	e.plain = fixture(t, "repodata.json")
	e.zst = zstdOf(t, e.plain)
	e.up.files["conda-forge/linux-64/repodata.json"] = e.plain
	e.up.files["conda-forge/linux-64/repodata.json.zst"] = e.zst
	e.up.files["conda-forge/linux-64/repodata.json.bz2"] = fixture(t, "repodata.json.bz2")
	e.up.files["conda-forge/linux-64/"+zlibFile] = zlibBody
	e.up.files["conda-forge/linux-64/"+numpyFile] = numpyBody
	e.up.files["conda-forge/linux-64/"+pythonFile] = pythonBody
	e.open()
	t.Cleanup(func() { _ = e.st.Close() })
	return e
}

// open opens the store on e.dir with the env's adapter over it.
func (e *condaEnv) open() {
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
	e.h = e.a.Handler(e.env())
}

func (e *condaEnv) env() mirror.Env {
	return mirror.Env{Source: e.src, Cache: e.cache, Origin: store.OriginOnDemand}
}

type answer struct {
	status  int
	header  http.Header
	body    []byte
	aborted bool
}

// get sends a GET of target with the given header pairs.
func (e *condaEnv) get(target string, hdr ...string) answer {
	e.t.Helper()
	return e.do(http.MethodGet, target, hdr...)
}

func (e *condaEnv) do(method, target string, hdr ...string) answer {
	e.t.Helper()
	return e.serve(method, target, httptest.NewRecorder(), hdr...)
}

// serve answers the request with w, which is or embeds a recorder.
func (e *condaEnv) serve(method, target string, w http.ResponseWriter, hdr ...string) answer {
	req := httptest.NewRequest(method, "/"+target, http.NoBody)
	for i := 0; i+1 < len(hdr); i += 2 {
		req.Header.Set(hdr[i], hdr[i+1])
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
	rec, ok := w.(*httptest.ResponseRecorder)
	if s, isSignal := w.(*signalWriter); isSignal {
		rec, ok = s.ResponseRecorder, true
	}
	if !ok {
		panic("serve: not a recorder")
	}
	return answer{status: rec.Code, header: rec.Header(), body: rec.Body.Bytes(), aborted: aborted}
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

// tamperedMidStream serves the listed package file with wrong bytes whose
// second half the upstream holds back until the answer's first body bytes
// were written: the download then fails its check mid-stream, so the
// connection must be aborted, and nothing is stored.
func (e *condaEnv) tamperedMidStream(file string) {
	e.t.Helper()
	key := "conda-forge/linux-64/" + file
	gate := make(chan struct{})
	var closeGate sync.Once
	release := func() { closeGate.Do(func() { close(gate) }) }
	e.t.Cleanup(release)
	e.up.mu.Lock()
	e.up.files[key] = []byte("tampered package bytes")
	e.up.gated[key] = gate
	e.up.mu.Unlock()
	w := &signalWriter{ResponseRecorder: httptest.NewRecorder(), wrote: make(chan struct{})}
	done := make(chan answer, 1)
	go func() { done <- e.serve(http.MethodGet, key, w) }()
	var a answer
	select {
	case <-w.wrote:
		release()
		a = <-done
	case a = <-done:
		e.t.Fatalf("%s: answered %d before any body byte (aborted %v)", file, a.status, a.aborted)
	}
	if !a.aborted || a.status != http.StatusOK || !bytes.HasPrefix([]byte("tampered package bytes"), a.body) || e.stored(key) {
		e.t.Fatalf("%s mid-stream: status %d aborted %v body %q, stored %v", file, a.status, a.aborted, a.body, e.stored(key))
	}
}

// tamperedBeforeBody serves the listed package file with wrong bytes that
// fail the check before any byte can be sent (an empty body): the failure
// is answered 502 mirror.integrity_failed, and nothing is stored.
func (e *condaEnv) tamperedBeforeBody(file string) {
	e.t.Helper()
	key := "conda-forge/linux-64/" + file
	e.up.mu.Lock()
	e.up.files[key] = []byte{}
	delete(e.up.gated, key)
	e.up.mu.Unlock()
	wantCode(e.t, e.get(key), http.StatusBadGateway, "mirror.integrity_failed")
	if e.stored(key) {
		e.t.Fatalf("%s: tampered bytes stored", file)
	}
}

func (e *condaEnv) stored(key string) bool {
	_, ok := e.st.Lookup(e.src.Name, key)
	return ok
}

func (e *condaEnv) entry(key string) store.Entry {
	e.t.Helper()
	ent, ok := e.st.Lookup(e.src.Name, key)
	if !ok {
		e.t.Fatalf("%s not stored", key)
	}
	return ent
}

// replace stores body as the meta entry key, keeping its metadata.
func (e *condaEnv) replace(key string, body []byte) {
	e.t.Helper()
	ent := e.entry(key)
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

// age re-stores the meta entry key as if fetched d ago.
func (e *condaEnv) age(key string, d time.Duration) {
	e.t.Helper()
	ent := e.entry(key)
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

func wantCode(t *testing.T, a answer, status int, code string) {
	t.Helper()
	wantStatus(t, a, status)
	if got := errCode(t, a); got != code {
		t.Fatalf("code %q, want %q", got, code)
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

func wantSeen(t *testing.T, u *fakeChannel, want ...string) {
	t.Helper()
	if got := u.seen(); !slices.Equal(got, want) {
		t.Fatalf("upstream saw %q, want %q", got, want)
	}
}

func sha256Hex(b []byte) string {
	s := sha256.Sum256(b)
	return hex.EncodeToString(s[:])
}

// TestMain discards the adapter's logs (an unusable config, a base_url
// warning), which tests provoke on purpose.
func TestMain(m *testing.M) {
	slog.SetDefault(slog.New(slog.DiscardHandler))
	os.Exit(m.Run())
}

func TestCondaRepodataByteExactETag(t *testing.T) {
	e := newCondaEnv(t, maxIndexEntries)
	const p = "conda-forge/linux-64/repodata.json.zst"
	a := e.get(p)
	wantStatus(t, a, http.StatusOK)
	if !bytes.Equal(a.body, e.zst) {
		t.Fatal("repodata not byte-identical")
	}
	etag := `"` + sha256Hex(e.zst) + `"`
	if got := a.header.Get("ETag"); got != etag {
		t.Fatalf("ETag %q, want %q", got, etag)
	}
	if got := a.header.Get("Cache-Control"); got != "public, max-age=1200" {
		t.Fatalf("Cache-Control %q", got)
	}
	if got := a.header.Get("Content-Type"); got != "application/octet-stream" {
		t.Fatalf("Content-Type %q, want the stored one", got)
	}
	e.up.reset()
	a = e.get(p, "If-None-Match", etag)
	wantStatus(t, a, http.StatusNotModified)
	if len(a.body) != 0 || e.up.count() != 0 {
		t.Fatalf("304 body %q, %d upstream requests", a.body, e.up.count())
	}
	e.age(p, 21*time.Minute)
	wantStatus(t, e.get(p), http.StatusOK)
	wantSeen(t, e.up, p)
	e.age(p, 21*time.Minute)
	e.up.reset()
	e.online.Store(false)
	a = e.get(p)
	wantStatus(t, a, http.StatusOK)
	if !bytes.Equal(a.body, e.zst) || e.up.count() != 0 {
		t.Fatalf("offline: body identical %v, %d upstream requests", bytes.Equal(a.body, e.zst), e.up.count())
	}
}

func TestCondaRepodataUpstream404(t *testing.T) {
	e := newCondaEnv(t, maxIndexEntries)
	wantPlain404(t, e.get("conda-forge/linux-aarch64/repodata.json"))
	if e.stored("conda-forge/linux-aarch64/repodata.json") {
		t.Fatal("upstream 404 stored")
	}
}

func TestCondaChannelData(t *testing.T) {
	e := newCondaEnv(t, maxIndexEntries)
	doc := []byte(`{"channeldata_version":1,"packages":{}}`)
	e.up.set("conda-forge/channeldata.json", doc)
	a := e.get("conda-forge/channeldata.json")
	wantStatus(t, a, http.StatusOK)
	if !bytes.Equal(a.body, doc) || !e.stored("conda-forge/channeldata.json") {
		t.Fatalf("channeldata %q, stored %v", a.body, e.stored("conda-forge/channeldata.json"))
	}
	// Fresh for an hour.
	e.age("conda-forge/channeldata.json", 50*time.Minute)
	e.up.reset()
	wantStatus(t, e.get("conda-forge/channeldata.json"), http.StatusOK)
	if e.up.count() != 0 {
		t.Fatalf("channeldata refreshed within its hour: %q", e.up.seen())
	}
}

func TestCondaChannelSegment(t *testing.T) {
	e := newCondaEnv(t, maxIndexEntries)
	e.src.Name = "cf"
	e.h = e.a.Handler(e.env())
	noarch := zstdOf(t, repodataOf(nil))
	e.up.set("conda-forge/noarch/repodata.json.zst", noarch)
	a := e.get("conda-forge/noarch/repodata.json.zst")
	wantStatus(t, a, http.StatusOK)
	if !bytes.Equal(a.body, noarch) {
		t.Fatal("noarch repodata not byte-identical")
	}
	wantSeen(t, e.up, "conda-forge/noarch/repodata.json.zst")
	if !e.stored("conda-forge/noarch/repodata.json.zst") {
		t.Fatal("not stored under the full path")
	}
	e.up.reset()
	wantPlain404(t, e.get("other/noarch/repodata.json.zst"))
	if e.up.count() != 0 {
		t.Fatalf("another channel asked the upstream: %q", e.up.seen())
	}
}

// TestCondaChannellessForm: libmamba does not append the channel name to a
// custom_channels URL that already ends with it, so with a source named like
// its channel micromamba asks <source>/<subdir>/… — served from the same
// store keys as the full form. With any other source name that form stays a
// plain 404 without an upstream request.
func TestCondaChannellessForm(t *testing.T) {
	e := newCondaEnv(t, maxIndexEntries)
	a := e.get("linux-64/repodata.json.zst")
	wantStatus(t, a, http.StatusOK)
	if !bytes.Equal(a.body, e.zst) || !e.stored("conda-forge/linux-64/repodata.json.zst") {
		t.Fatalf("channel-less repodata: identical %v, stored under the full path %v",
			bytes.Equal(a.body, e.zst), e.stored("conda-forge/linux-64/repodata.json.zst"))
	}
	a = e.get("linux-64/" + numpyFile)
	wantStatus(t, a, http.StatusOK)
	if !bytes.Equal(a.body, numpyBody) || !e.stored("conda-forge/linux-64/"+numpyFile) {
		t.Fatalf("channel-less package: body %q, stored %v", a.body, e.stored("conda-forge/linux-64/"+numpyFile))
	}
	e.up.reset()
	wantStatus(t, e.get("conda-forge/linux-64/"+numpyFile), http.StatusOK)
	if e.up.count() != 0 {
		t.Fatalf("the full form refetched what the channel-less form stored: %q", e.up.seen())
	}

	e.src.Name = "cf"
	e.h = e.a.Handler(e.env())
	e.up.reset()
	wantPlain404(t, e.get("linux-64/repodata.json.zst"))
	if e.up.count() != 0 {
		t.Fatalf("a channel-less path under another source name asked the upstream: %q", e.up.seen())
	}
}

func TestCondaPackageVerified(t *testing.T) {
	e := newCondaEnv(t, maxIndexEntries)
	wantStatus(t, e.get("conda-forge/linux-64/repodata.json.zst"), http.StatusOK)
	for _, c := range []struct {
		file string
		body []byte
	}{{numpyFile, numpyBody}, {zlibFile, zlibBody}} {
		key := "conda-forge/linux-64/" + c.file
		a := e.get(key)
		wantStatus(t, a, http.StatusOK)
		if !bytes.Equal(a.body, c.body) || !e.stored(key) {
			t.Fatalf("%s: body %q, stored %v", c.file, a.body, e.stored(key))
		}
	}
	e.up.set("conda-forge/linux-64/zlib-1.3.1-other_0.tar.bz2", []byte("tampered package bytes"))
	// The listed .conda with wrong bytes fails closed both ways the failure
	// can surface: mid-stream (aborted) and before the first byte (502).
	e.tamperedMidStream(pythonFile)
	e.tamperedBeforeBody(pythonFile)
	// A .tar.bz2 the repodata does not list is never fetched.
	e.up.reset()
	wantPlain404(t, e.get("conda-forge/linux-64/zlib-1.3.1-other_0.tar.bz2"))
	if e.up.count() != 0 || e.stored("conda-forge/linux-64/zlib-1.3.1-other_0.tar.bz2") {
		t.Fatalf("unlisted .tar.bz2: upstream %q", e.up.seen())
	}
}

func TestCondaTamperedTarBz2(t *testing.T) {
	e := newCondaEnv(t, maxIndexEntries)
	wantStatus(t, e.get("conda-forge/linux-64/repodata.json.zst"), http.StatusOK)
	e.tamperedMidStream(zlibFile)
	e.tamperedBeforeBody(zlibFile)
}

func TestCondaPackageWithoutHeldRepodata(t *testing.T) {
	e := newCondaEnv(t, maxIndexEntries)
	a := e.get("conda-forge/linux-64/" + numpyFile)
	wantStatus(t, a, http.StatusOK)
	if !bytes.Equal(a.body, numpyBody) {
		t.Fatalf("body %q", a.body)
	}
	wantSeen(t, e.up, "conda-forge/linux-64/repodata.json.zst", "conda-forge/linux-64/"+numpyFile)

	// Without a .zst upstream, the plain repodata is asked after its 404.
	f := newCondaEnv(t, maxIndexEntries)
	f.up.set("conda-forge/linux-64/repodata.json.zst", nil)
	wantStatus(t, f.get("conda-forge/linux-64/"+numpyFile), http.StatusOK)
	wantSeen(t, f.up, "conda-forge/linux-64/repodata.json.zst", "conda-forge/linux-64/repodata.json", "conda-forge/linux-64/"+numpyFile)

	// Internet off, nothing held: cannot judge.
	g := newCondaEnv(t, maxIndexEntries)
	g.online.Store(false)
	wantMissOffline(t, g.get("conda-forge/linux-64/"+numpyFile))
	if g.up.count() != 0 {
		t.Fatalf("offline requests: %q", g.up.seen())
	}

	// The package held: served offline without any repodata lookup.
	e.online.Store(false)
	e.up.reset()
	a = e.get("conda-forge/linux-64/" + numpyFile)
	wantStatus(t, a, http.StatusOK)
	if !bytes.Equal(a.body, numpyBody) || e.up.count() != 0 {
		t.Fatalf("held package offline: body %q, upstream %q", a.body, e.up.seen())
	}
}

func TestCondaPackageNewerThanHeldRepodata(t *testing.T) {
	const zst = "conda-forge/linux-64/repodata.json.zst"
	newer := zstdOf(t, repodataOf(map[string][]byte{zlibFile: zlibBody, numpyFile: numpyBody, pythonFile: pythonBody, newpkgFile: newpkgBody}))
	setup := func(age time.Duration) *condaEnv {
		e := newCondaEnv(t, maxIndexEntries)
		wantStatus(t, e.get(zst), http.StatusOK)
		wantStatus(t, e.get("conda-forge/linux-64/"+numpyFile), http.StatusOK) // builds the index
		e.age(zst, age)
		e.up.set(zst, newer)
		e.up.set("conda-forge/linux-64/"+newpkgFile, newpkgBody)
		e.up.reset()
		return e
	}

	e := setup(25 * time.Minute)
	builds := e.a.st.builds.Load()
	a := e.get("conda-forge/linux-64/" + newpkgFile)
	wantStatus(t, a, http.StatusOK)
	if !bytes.Equal(a.body, newpkgBody) {
		t.Fatalf("body %q", a.body)
	}
	wantSeen(t, e.up, zst, "conda-forge/linux-64/"+newpkgFile)
	if got := e.a.st.builds.Load() - builds; got != 1 {
		t.Fatalf("%d rebuilds, want 1", got)
	}

	f := setup(5 * time.Minute)
	builds = f.a.st.builds.Load()
	wantPlain404(t, f.get("conda-forge/linux-64/"+newpkgFile))
	if f.up.count() != 0 || f.a.st.builds.Load() != builds {
		t.Fatalf("fresh repodata refreshed or rebuilt: upstream %q, builds %d -> %d", f.up.seen(), builds, f.a.st.builds.Load())
	}
}

func TestCondaUnknownFilenameNoRebuild(t *testing.T) {
	e := newCondaEnv(t, maxIndexEntries)
	wantStatus(t, e.get("conda-forge/linux-64/repodata.json.zst"), http.StatusOK)
	wantPlain404(t, e.get("conda-forge/linux-64/unknown-1.0-0.conda"))
	e.up.reset()
	wantPlain404(t, e.get("conda-forge/linux-64/unknown-1.0-0.conda"))
	if got := e.a.st.builds.Load(); got != 1 || e.up.count() != 0 {
		t.Fatalf("builds %d, upstream %q; want 1 build and no request", got, e.up.seen())
	}
}

func TestCondaNotServed(t *testing.T) {
	e := newCondaEnv(t, maxIndexEntries)
	for _, p := range []string{
		"conda-forge/linux-64/repodata_shards.msgpack.zst",
		"conda-forge/linux-64/shards/abc.msgpack.zst",
		"conda-forge/linux-64/repodata.json.jlap",
		"conda-forge/label/rc/linux-64/repodata.json",
		"conda-forge/linux-64/notes.txt",
		"conda-forge/Linux-64/repodata.json",
		"conda-forge/",
		"conda-forge",
		"",
	} {
		wantPlain404(t, e.get(p))
	}
	if e.up.count() != 0 {
		t.Fatalf("upstream asked: %q", e.up.seen())
	}
}

func TestCondaBadRequests(t *testing.T) {
	e := newCondaEnv(t, maxIndexEntries)
	for _, p := range []string{
		"conda-forge/linux-64/repodata.json?x=1",
		"conda-forge/linux-64/repodata.json?",
		"conda-forge/../linux-64/repodata.json",
		"conda-forge/./repodata.json",
		"conda-forge/linux-64/a%20b.conda",
		"conda-forge//repodata.json",
	} {
		wantCode(t, e.get(p), http.StatusBadRequest, "mirror.bad_request")
	}
	a := e.do(http.MethodPost, "conda-forge/linux-64/repodata.json")
	wantStatus(t, a, http.StatusMethodNotAllowed)
	if a.header.Get("Allow") != "GET, HEAD" {
		t.Fatalf("Allow %q", a.header.Get("Allow"))
	}
	if e.up.count() != 0 {
		t.Fatalf("upstream asked: %q", e.up.seen())
	}
}

// TestCondaPlainRepodataOverBound: a plain repodata the core refuses (over
// the metadata bound, which package mirror tests with its own hook, or a
// body that breaks off) is an ErrUpstream from MetaStream, answered 502
// mirror.upstream_failed with nothing stored.
func TestCondaPlainRepodataOverBound(t *testing.T) {
	e := newCondaEnv(t, maxIndexEntries)
	const p = "conda-forge/linux-64/repodata.json"
	e.up.broken[p] = true
	wantCode(t, e.get(p), http.StatusBadGateway, "mirror.upstream_failed")
	if e.stored(p) {
		t.Fatal("refused repodata stored")
	}
}

// TestCondaOverBoundVariantTriesNext: a channel without .zst whose plain
// repodata is over the metadata bound (mirror.ErrMetaTooLarge, made here by
// the hook: package mirror tests the bound itself) still serves packages
// from its .bz2, as after a not-found; any other upstream failure of a
// variant still ends the search. It sets testHookMetaStream, so it must not
// run in parallel.
func TestCondaOverBoundVariantTriesNext(t *testing.T) {
	const (
		zst   = "conda-forge/linux-64/repodata.json.zst"
		plain = "conda-forge/linux-64/repodata.json"
		bz2   = "conda-forge/linux-64/repodata.json.bz2"
	)
	for name, c := range map[string]struct {
		plainErr   error
		wantStatus int
	}{
		"over the bound": {plainErr: fmt.Errorf("%w (test)", mirror.ErrMetaTooLarge), wantStatus: http.StatusOK},
		"other failure":  {plainErr: fmt.Errorf("%w: connection reset (test)", mirror.ErrUpstream), wantStatus: http.StatusBadGateway},
	} {
		t.Run(name, func(t *testing.T) {
			e := newCondaEnv(t, maxIndexEntries)
			e.up.set(zst, nil)
			testHookMetaStream = func(env mirror.Env, ctx context.Context, key, upstream string, h http.Header, ttl time.Duration) (mirror.Stream, error) {
				if key == plain {
					return nil, c.plainErr
				}
				return env.MetaStream(ctx, key, upstream, h, ttl)
			}
			t.Cleanup(func() { testHookMetaStream = nil })
			a := e.get("conda-forge/linux-64/" + numpyFile)
			wantStatus(t, a, c.wantStatus)
			if c.wantStatus != http.StatusOK {
				if e.stored(bz2) {
					t.Fatal("the .bz2 was asked after a failure that is not over the bound")
				}
				return
			}
			if !bytes.Equal(a.body, numpyBody) || !e.stored(bz2) || e.stored(plain) {
				t.Fatalf("body %q, bz2 stored %v, plain stored %v", a.body, e.stored(bz2), e.stored(plain))
			}
		})
	}
}

func TestCondaOfflineAfterRestart(t *testing.T) {
	e := newCondaEnv(t, maxIndexEntries)
	const zst = "conda-forge/linux-64/repodata.json.zst"
	wantStatus(t, e.get(zst), http.StatusOK)
	wantStatus(t, e.get("conda-forge/linux-64/"+numpyFile), http.StatusOK)
	e.age(zst, 30*24*time.Hour)
	if err := e.st.Close(); err != nil {
		t.Fatal(err)
	}
	e.a = adapter{st: newState(maxIndexEntries)}
	e.online.Store(false)
	e.open()
	e.up.reset()
	a := e.get(zst)
	wantStatus(t, a, http.StatusOK)
	if !bytes.Equal(a.body, e.zst) {
		t.Fatal("repodata after restart not byte-identical")
	}
	a = e.get("conda-forge/linux-64/" + numpyFile)
	wantStatus(t, a, http.StatusOK)
	if !bytes.Equal(a.body, numpyBody) || e.up.count() != 0 {
		t.Fatalf("package after restart %q, upstream %q", a.body, e.up.seen())
	}
}

// TestCondaPackageOnRefetchPeerCache: on a fill's refetch handler (Held is
// always false) the lookup reads the repodata the local store holds
// (Env.Stored) and takes only the package from the holder, verified.
func TestCondaPackageOnRefetchPeerCache(t *testing.T) {
	e := newCondaEnv(t, maxIndexEntries)
	wantStatus(t, e.get("conda-forge/linux-64/repodata.json.zst"), http.StatusOK)
	var (
		mu    sync.Mutex
		asked []string
	)
	get := func(_ context.Context, _ mirror.Source, key string, _ http.Header) (*http.Response, error) {
		mu.Lock()
		asked = append(asked, key)
		mu.Unlock()
		resp := &http.Response{StatusCode: http.StatusNotFound, Header: http.Header{}, Body: http.NoBody}
		if key == "conda-forge/linux-64/"+numpyFile {
			resp.StatusCode, resp.ContentLength = http.StatusOK, int64(len(numpyBody))
			resp.Body = io.NopCloser(bytes.NewReader(numpyBody))
		}
		return resp, nil
	}
	peer := mirror.Env{Source: e.src, Cache: mirror.NewPeerCache(e.st, get, true), Origin: store.OriginPrefill}
	e.h = adapter{st: newState(maxIndexEntries)}.Handler(peer)
	e.up.reset()
	a := e.get("conda-forge/linux-64/" + numpyFile)
	wantStatus(t, a, http.StatusOK)
	if !bytes.Equal(a.body, numpyBody) {
		t.Fatalf("body %q", a.body)
	}
	mu.Lock()
	defer mu.Unlock()
	if !slices.Equal(asked, []string{"conda-forge/linux-64/" + numpyFile}) || e.up.count() != 0 {
		t.Fatalf("holder asked %q, upstream %q", asked, e.up.seen())
	}
}

func TestCondaBadConfig(t *testing.T) {
	e := newCondaEnv(t, maxIndexEntries)
	e.src.Config = map[string]string{BaseURLField: "http://conda.anaconda.org/conda-forge/", ChannelField: testChannel}
	e.h = New().Handler(e.env())
	wantCode(t, e.get("conda-forge/linux-64/repodata.json.zst"), http.StatusBadGateway, "mirror.host_not_allowed")
	e.src.Config = map[string]string{BaseURLField: testBase, ChannelField: "Conda Forge"}
	e.h = New().Handler(e.env())
	wantPlain404(t, e.get("Conda%20Forge/linux-64/repodata.json.zst"))
	if e.up.count() != 0 {
		t.Fatalf("upstream asked: %q", e.up.seen())
	}
}

func TestCondaDescriptor(t *testing.T) {
	d := New().Type()
	if d.Type != "conda" || d.AdapterVersion != 1 || d.Tool != "micromamba" || d.Primary || d.Unverified || d.OwnPort {
		t.Fatalf("descriptor %+v", d)
	}
	if New().BaseURLField() != BaseURLField {
		t.Fatal("base URL field")
	}
	if len(d.ConfigFields) != 2 || d.ConfigFields[0].Name != BaseURLField || d.ConfigFields[0].Kind != "url" || !d.ConfigFields[0].Required ||
		d.ConfigFields[1].Name != ChannelField || d.ConfigFields[1].Kind != "pattern" || !d.ConfigFields[1].Required ||
		d.ConfigFields[1].Pattern != "[a-z0-9][a-z0-9._-]{0,62}" {
		t.Fatalf("config fields %+v", d.ConfigFields)
	}
	if len(d.Presets) != 1 || d.Presets[0].Name != "conda-forge" ||
		d.Presets[0].Config[BaseURLField] != "https://conda.anaconda.org/conda-forge/" || d.Presets[0].Config[ChannelField] != "conda-forge" ||
		d.Presets[0].RedirectHosts == nil || len(d.Presets[0].RedirectHosts) != 0 {
		t.Fatalf("presets %+v", d.Presets)
	}
	fields := map[string]int{}
	for i, f := range d.TargetFields {
		fields[f.Name] = i
	}
	sub := d.TargetFields[fields[TargetSubdir]]
	if len(d.TargetFields) != 4 || sub.Kind != "enum" || sub.Default != DefaultSubdir || DefaultSubdir != "linux-64" ||
		!slices.Equal(sub.Enum, []string{"linux-64", "linux-aarch64", "linux-ppc64le"}) {
		t.Fatalf("target fields %+v", d.TargetFields)
	}
	if d.TargetFields[fields[TargetCUDA]].Pattern != `[0-9]{1,2}(\.[0-9]{1,2})?` || d.TargetFields[fields[TargetGlibc]].Pattern != `2\.[0-9]{1,2}` {
		t.Fatalf("cuda/glibc patterns %+v", d.TargetFields)
	}
	var pyPattern string
	for _, f := range pypi.New().Type().TargetFields {
		if f.Name == TargetPython {
			pyPattern = f.Pattern
		}
	}
	py := d.TargetFields[fields[TargetPython]]
	if pyPattern == "" || py.Pattern != pyPattern || py.Kind != "pattern" || py.Required {
		t.Fatalf("python_version %+v, pypi's pattern %q", py, pyPattern)
	}
	for _, ok := range []string{"numpy", "numpy>=1.26", "numpy 1.26.*", "pytorch 2.5.* *cuda*", "python=3.12", "libgcc-ng >=12,<14", "_openmp_mutex"} {
		if !ValidSpec(ok) {
			t.Errorf("ValidSpec(%q) = false", ok)
		}
	}
	for _, bad := range []string{
		"conda-forge::numpy", "-c", "numpy[build=x]", "./local", "https://x/y.conda", "", "Numpy", "numpy ", "numpy 1.0 py_0 extra",
		"numpy:1", strings.Repeat("a", 257),
	} {
		if ValidSpec(bad) {
			t.Errorf("ValidSpec(%q) = true", bad)
		}
	}
}

func TestCondaValidators(t *testing.T) {
	for _, ok := range []string{"conda-forge", "pytorch", "nvidia", "a", "a.b_c-d", strings.Repeat("a", 63)} {
		if !ValidChannel(ok) {
			t.Errorf("ValidChannel(%q) = false", ok)
		}
	}
	for _, bad := range []string{"", "-a", ".a", "Conda", "a/b", "a b", strings.Repeat("a", 64)} {
		if ValidChannel(bad) {
			t.Errorf("ValidChannel(%q) = true", bad)
		}
	}
	for _, ok := range []string{"noarch", "linux-64", "linux-aarch64", "osx-arm64", "win-64", "linux-ppc64le"} {
		if !ValidSubdir(ok) {
			t.Errorf("ValidSubdir(%q) = false", ok)
		}
	}
	for _, bad := range []string{"", "linux", "Linux-64", "linux-64-x", "-64", "linux-", strings.Repeat("a", 30) + "-64"} {
		if ValidSubdir(bad) {
			t.Errorf("ValidSubdir(%q) = true", bad)
		}
	}
	for _, ok := range []string{numpyFile, zlibFile, "_libgcc_mutex-0.1-conda_forge.tar.bz2", "a+b-1.0-0.conda"} {
		if !ValidFilename(ok) {
			t.Errorf("ValidFilename(%q) = false", ok)
		}
	}
	for _, bad := range []string{"", ".conda", "-x.conda", "x.tar.gz", "x.whl", "x conda.conda", strings.Repeat("a", 250) + ".conda"} {
		if ValidFilename(bad) {
			t.Errorf("ValidFilename(%q) = true", bad)
		}
	}
	sub, py, cuda, glibc, ok := ValidTarget(map[string]string{})
	if !ok || sub != DefaultSubdir || py != "" || cuda != "" || glibc != "" {
		t.Fatalf("empty target: %q %q %q %q %v", sub, py, cuda, glibc, ok)
	}
	sub, py, cuda, glibc, ok = ValidTarget(map[string]string{TargetSubdir: "linux-aarch64", TargetPython: "3.12", TargetCUDA: "12.4", TargetGlibc: "2.28"})
	if !ok || sub != "linux-aarch64" || py != "3.12" || cuda != "12.4" || glibc != "2.28" {
		t.Fatalf("full target: %q %q %q %q %v", sub, py, cuda, glibc, ok)
	}
	for _, bad := range []map[string]string{
		{TargetSubdir: "osx-arm64"}, {TargetPython: "2.7"}, {TargetPython: "3.12\n"}, {TargetCUDA: "12.4.1"}, {TargetGlibc: "3.1"}, {TargetGlibc: "2.28 "},
	} {
		if _, _, _, _, ok := ValidTarget(bad); ok {
			t.Errorf("ValidTarget(%v) ok", bad)
		}
	}
}

// TestCondaRepodataRefreshedByClient: a client's repodata request that
// stores newer content makes the next unknown package rebuild the index from
// it (step 3) without another refresh.
func TestCondaRepodataRefreshedByClient(t *testing.T) {
	e := newCondaEnv(t, maxIndexEntries)
	const zst = "conda-forge/linux-64/repodata.json.zst"
	wantStatus(t, e.get(zst), http.StatusOK)
	wantStatus(t, e.get("conda-forge/linux-64/"+numpyFile), http.StatusOK)
	e.age(zst, 21*time.Minute)
	e.up.set(zst, zstdOf(t, repodataOf(map[string][]byte{newpkgFile: newpkgBody})))
	e.up.set("conda-forge/linux-64/"+newpkgFile, newpkgBody)
	wantStatus(t, e.get(zst), http.StatusOK)
	e.up.reset()
	wantStatus(t, e.get("conda-forge/linux-64/"+newpkgFile), http.StatusOK)
	wantSeen(t, e.up, "conda-forge/linux-64/"+newpkgFile)
	if got := e.a.st.builds.Load(); got != 2 {
		t.Fatalf("%d builds, want 2", got)
	}
	// The older index's packages are gone with it: python, never fetched,
	// is not listed by the newer repodata.
	wantPlain404(t, e.get("conda-forge/linux-64/"+pythonFile))
}
