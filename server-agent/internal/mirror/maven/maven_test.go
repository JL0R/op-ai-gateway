// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package maven

import (
	"bytes"
	"crypto/md5"  //nolint:gosec // test fixtures of Maven's .md5 sidecars
	"crypto/sha1" //nolint:gosec // test fixtures of Maven's .sha1 sidecars
	"crypto/sha256"
	"crypto/sha512"
	"encoding/hex"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"op-ai-server-agent/internal/mirror"
	"op-ai-server-agent/internal/mirror/store"
	"os"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

const (
	testBase    = "https://repo.maven.apache.org/maven2/"
	jarPath     = "org/demo/lib/1.0/lib-1.0.jar"
	metaPath    = "org/demo/lib/maven-metadata.xml"
	ascBody     = "-----BEGIN PGP SIGNATURE-----\n\niQEzBAABCAAdFiEE\n-----END PGP SIGNATURE-----\n"
	htmlBody    = "<!DOCTYPE html>\n<html><body>Not here</body></html>\n"
	ctypeJar    = "application/java-archive"
	codeUpFail  = "mirror.upstream_failed"
	codeUnknown = "mirror.integrity_unknown"
)

var (
	jarBody  = []byte("PK lib 1.0 jar bytes")
	metaBody = []byte("<metadata><groupId>org.demo</groupId><artifactId>lib</artifactId><versioning><latest>1.0</latest></versioning></metadata>\n")
)

func sha1Hex(b []byte) string {
	s := sha1.Sum(b) //nolint:gosec // see the import
	return hex.EncodeToString(s[:])
}

func sha256Hex(b []byte) string {
	s := sha256.Sum256(b)
	return hex.EncodeToString(s[:])
}

func sha512Hex(b []byte) string {
	s := sha512.Sum512(b)
	return hex.EncodeToString(s[:])
}

func md5Hex(b []byte) string {
	s := md5.Sum(b) //nolint:gosec // see the import
	return hex.EncodeToString(s[:])
}

// fakeCentral answers the fetcher in memory: files by escaped path, every
// request logged in order; status overrides a path's answer.
type fakeCentral struct {
	mu     sync.Mutex
	files  map[string][]byte
	status map[string]int
	// gate, when set, holds a jar body back after its first bytes until it
	// is closed.
	gate chan struct{}
	log  []string
}

func (u *fakeCentral) RoundTrip(r *http.Request) (*http.Response, error) {
	p := strings.TrimPrefix(r.URL.EscapedPath(), "/maven2/")
	u.mu.Lock()
	defer u.mu.Unlock()
	u.log = append(u.log, p)
	resp := &http.Response{Request: r, Header: http.Header{}, StatusCode: http.StatusNotFound, Body: http.NoBody}
	if s := u.status[p]; s != 0 {
		resp.StatusCode = s
		return resp, nil
	}
	body, ok := u.files[p]
	if !ok {
		return resp, nil
	}
	ctype := "text/plain"
	switch {
	case strings.HasSuffix(p, ".jar"):
		ctype = ctypeJar
	case strings.HasSuffix(p, ".xml"):
		ctype = "application/xml"
	}
	resp.StatusCode, resp.ContentLength = http.StatusOK, int64(len(body))
	resp.Header.Set("Content-Type", ctype)
	resp.Body = io.NopCloser(bytes.NewReader(body))
	if u.gate != nil && ctype == ctypeJar {
		resp.Body = &gatedBody{first: body[:len(body)/2], rest: body[len(body)/2:], gate: u.gate}
	}
	return resp, nil
}

func (u *fakeCentral) set(p string, b []byte) {
	u.mu.Lock()
	u.files[p] = b
	u.mu.Unlock()
}

func (u *fakeCentral) del(p string) {
	u.mu.Lock()
	delete(u.files, p)
	u.mu.Unlock()
}

func (u *fakeCentral) setStatus(p string, s int) {
	u.mu.Lock()
	u.status[p] = s
	u.mu.Unlock()
}

func (u *fakeCentral) count() int {
	u.mu.Lock()
	defer u.mu.Unlock()
	return len(u.log)
}

func (u *fakeCentral) seen() []string {
	u.mu.Lock()
	defer u.mu.Unlock()
	return slices.Clone(u.log)
}

func (u *fakeCentral) reset() {
	u.mu.Lock()
	u.log = nil
	u.mu.Unlock()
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

type mavenEnv struct {
	t      *testing.T
	up     *fakeCentral
	online atomic.Bool
	// shift moves the store's clock, which stamps FetchedAt.
	shift atomic.Int64
	st    *store.Store
	cache *mirror.Cache
	h     http.Handler
	src   mirror.Source
}

// newMavenEnv publishes org/demo/lib 1.0 (jar with .sha1, .md5 and .asc, no
// .sha256) and org/demo/lib/maven-metadata.xml with its .sha1, over a fresh
// store.
func newMavenEnv(t *testing.T) *mavenEnv {
	t.Helper()
	e := &mavenEnv{
		t:   t,
		up:  &fakeCentral{files: map[string][]byte{}, status: map[string]int{}},
		src: mirror.Source{Name: "central", Type: "maven", BaseURLField: BaseURLField, Config: map[string]string{BaseURLField: testBase}},
	}
	e.online.Store(true)
	e.up.files[jarPath] = jarBody
	e.up.files[jarPath+".sha1"] = []byte(sha1Hex(jarBody))
	e.up.files[jarPath+".md5"] = []byte(md5Hex(jarBody))
	e.up.files[jarPath+".asc"] = []byte(ascBody)
	e.up.files[metaPath] = metaBody
	e.up.files[metaPath+".sha1"] = []byte(sha1Hex(metaBody))
	now := func() time.Time { return time.Now().Add(time.Duration(e.shift.Load())) }
	st, err := store.Open(t.TempDir(), store.Options{Now: now, Logger: slog.New(slog.DiscardHandler)})
	if err != nil {
		t.Fatal(err)
	}
	e.st = st
	t.Cleanup(func() { _ = st.Close() })
	f := mirror.NewFetcher(mirror.FetcherOptions{
		Internet: e.online.Load, Transport: e.up,
		Getenv: func(string) string { return "" }, Logger: slog.New(slog.DiscardHandler),
	})
	e.cache = mirror.NewCache(st, f)
	e.h = New().Handler(e.env())
	return e
}

func (e *mavenEnv) env() mirror.Env {
	return mirror.Env{Source: e.src, Cache: e.cache, Origin: store.OriginOnDemand}
}

type answer struct {
	status  int
	header  http.Header
	body    []byte
	aborted bool
}

func (e *mavenEnv) get(target string) answer {
	e.t.Helper()
	return e.do(http.MethodGet, target, httptest.NewRecorder())
}

func (e *mavenEnv) do(method, target string, w http.ResponseWriter) answer {
	e.t.Helper()
	req := httptest.NewRequest(method, "/"+target, http.NoBody)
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
		e.t.Fatal("unknown response writer")
	}
	return answer{status: rec.Code, header: rec.Header(), body: rec.Body.Bytes(), aborted: aborted}
}

func (e *mavenEnv) stored(key string) bool {
	_, ok := e.st.Lookup(e.src.Name, key)
	return ok
}

func (e *mavenEnv) entry(key string) store.Entry {
	e.t.Helper()
	ent, ok := e.st.Lookup(e.src.Name, key)
	if !ok {
		e.t.Fatalf("%s not stored", key)
	}
	return ent
}

// age re-stores the meta entry key as if fetched d ago.
func (e *mavenEnv) age(key string, d time.Duration) {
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

func wantSeen(t *testing.T, u *fakeCentral, want ...string) {
	t.Helper()
	if got := u.seen(); !slices.Equal(got, want) {
		t.Fatalf("upstream saw %q, want %q", got, want)
	}
}

// TestMain discards the adapter's error log of an unusable base URL, which
// a test provokes on purpose.
func TestMain(m *testing.M) {
	slog.SetDefault(slog.New(slog.DiscardHandler))
	os.Exit(m.Run())
}

func TestMavenArtifactVerifiedAgainstSHA1(t *testing.T) {
	e := newMavenEnv(t)
	a := e.get(jarPath)
	wantStatus(t, a, http.StatusOK)
	wantSeen(t, e.up, jarPath+".sha1", jarPath)
	if !bytes.Equal(a.body, jarBody) || a.header.Get("Content-Type") != ctypeJar {
		t.Fatalf("jar %q, type %q", a.body, a.header.Get("Content-Type"))
	}
	if ent := e.entry(jarPath); ent.Kind != store.KindArtifact || ent.SHA256 != sha256Hex(jarBody) {
		t.Fatalf("jar entry %+v", ent)
	}
	if ent := e.entry(jarPath + ".sha1"); ent.Kind != store.KindMeta {
		t.Fatalf("sidecar entry %+v", ent)
	}

	// The sidecar is served from its own key: text/plain, as fetched.
	e.up.reset()
	s := e.get(jarPath + ".sha1")
	wantStatus(t, s, http.StatusOK)
	if string(s.body) != sha1Hex(jarBody) || s.header.Get("Content-Type") != "text/plain" || s.header.Get(mirror.HeaderKey) != "" || e.up.count() != 0 {
		t.Fatalf("sidecar %q, type %q, %d requests", s.body, s.header.Get("Content-Type"), e.up.count())
	}

	// A tampered jar streamed after its first bytes went out: aborted,
	// nothing stored.
	t2 := newMavenEnv(t)
	t2.up.set(jarPath, []byte("PK lib 1.0 TAMPERED bytes"))
	t2.up.gate = make(chan struct{})
	w := &signalWriter{ResponseRecorder: httptest.NewRecorder(), wrote: t2.up.gate}
	if b := t2.do(http.MethodGet, jarPath, w); !b.aborted {
		t.Fatalf("tampered jar: status %d, body %q, not aborted", b.status, b.body)
	}
	if t2.stored(jarPath) {
		t.Fatal("tampered jar stored")
	}
}

func TestMavenSidecarForms(t *testing.T) {
	t.Run("sha256 when no sha1", func(t *testing.T) {
		e := newMavenEnv(t)
		e.up.del(jarPath + ".sha1")
		e.up.set(jarPath+".sha256", []byte(sha256Hex(jarBody)+"\n"))
		wantStatus(t, e.get(jarPath), http.StatusOK)
		wantSeen(t, e.up, jarPath+".sha1", jarPath+".sha256", jarPath)
		if !e.stored(jarPath) || !e.stored(jarPath+".sha256") || e.stored(jarPath+".sha1") {
			t.Fatal("jar and its sha256 sidecar not stored, or the 404 stored")
		}

		// A wrong SHA-256, the body streamed after its first bytes went
		// out: aborted, nothing stored.
		e2 := newMavenEnv(t)
		e2.up.del(jarPath + ".sha1")
		e2.up.set(jarPath+".sha256", []byte(sha256Hex([]byte("other"))))
		e2.up.gate = make(chan struct{})
		w := &signalWriter{ResponseRecorder: httptest.NewRecorder(), wrote: e2.up.gate}
		if a := e2.do(http.MethodGet, jarPath, w); !a.aborted {
			t.Fatalf("jar against a wrong sha256: status %d, body %q, not aborted", a.status, a.body)
		}
		if e2.stored(jarPath) {
			t.Fatal("jar stored against a wrong sha256")
		}
	})
	t.Run("sum tool form", func(t *testing.T) {
		e := newMavenEnv(t)
		e.up.set(jarPath+".sha1", []byte(sha1Hex(jarBody)+"  lib-1.0.jar\n"))
		wantStatus(t, e.get(jarPath), http.StatusOK)
		if !e.stored(jarPath) {
			t.Fatal("jar not stored")
		}
	})
	t.Run("upper case", func(t *testing.T) {
		e := newMavenEnv(t)
		e.up.set(jarPath+".sha1", []byte(strings.ToUpper(sha1Hex(jarBody))))
		wantStatus(t, e.get(jarPath), http.StatusOK)
		if !e.stored(jarPath) {
			t.Fatal("jar not stored")
		}
	})
	t.Run("openssl form", func(t *testing.T) {
		e := newMavenEnv(t)
		e.up.set(jarPath+".sha1", []byte("SHA1(lib-1.0.jar)= "+sha1Hex(jarBody)+"\n"))
		wantStatus(t, e.get(jarPath), http.StatusOK)
		if !e.stored(jarPath) {
			t.Fatal("jar not stored")
		}
		e2 := newMavenEnv(t)
		e2.up.del(jarPath + ".sha1")
		e2.up.set(jarPath+".sha256", []byte("SHA256(lib-1.0.jar)= "+sha256Hex(jarBody)+"\n"))
		wantStatus(t, e2.get(jarPath), http.StatusOK)
		if !e2.stored(jarPath) {
			t.Fatal("jar not stored against an openssl-form sha256")
		}
	})
	t.Run("html sidecar", func(t *testing.T) {
		e := newMavenEnv(t)
		e.up.set(jarPath+".sha1", []byte(htmlBody))
		wantCode(t, e.get(jarPath), http.StatusBadGateway, codeUpFail)
		wantSeen(t, e.up, jarPath+".sha1")
		if e.stored(jarPath) || e.stored(jarPath+".sha1") {
			t.Fatal("an html sidecar or its jar was stored")
		}
		wantCode(t, e.get(jarPath+".sha1"), http.StatusBadGateway, codeUpFail)
	})
	t.Run("no sidecar", func(t *testing.T) {
		e := newMavenEnv(t)
		e.up.del(jarPath + ".sha1")
		wantCode(t, e.get(jarPath), http.StatusConflict, codeUnknown)
		wantSeen(t, e.up, jarPath+".sha1", jarPath+".sha256")
		if e.stored(jarPath) || e.stored(jarPath+".sha1") || e.stored(jarPath+".sha256") {
			t.Fatal("something was stored")
		}
	})
	t.Run("sidecar failing", func(t *testing.T) {
		e := newMavenEnv(t)
		e.up.setStatus(jarPath+".sha1", http.StatusForbidden)
		wantCode(t, e.get(jarPath), http.StatusBadGateway, codeUpFail)
		wantSeen(t, e.up, jarPath+".sha1")
	})
}

func TestMavenHeldArtifactOffline(t *testing.T) {
	e := newMavenEnv(t)
	wantStatus(t, e.get(jarPath), http.StatusOK)
	e.h = New().Handler(e.env())
	e.online.Store(false)
	e.up.reset()
	a := e.get(jarPath)
	wantStatus(t, a, http.StatusOK)
	if !bytes.Equal(a.body, jarBody) || e.up.count() != 0 {
		t.Fatalf("held jar %q, %d requests", a.body, e.up.count())
	}

	// Not held, internet off: a miss offline.
	b := e.get("org/demo/lib/1.0/lib-1.0.pom")
	wantStatus(t, b, http.StatusNotFound)
	if b.header.Get(mirror.HeaderMirror) != mirror.MissOffline {
		t.Fatalf("offline miss headers %v", b.header)
	}
}

func TestMavenArtifactHead(t *testing.T) {
	e := newMavenEnv(t)
	// Not held: the HEAD answers the upstream's length and warms the cache.
	a := e.do(http.MethodHead, jarPath, httptest.NewRecorder())
	wantStatus(t, a, http.StatusOK)
	if len(a.body) != 0 || a.header.Get("Content-Length") != strconv.Itoa(len(jarBody)) || a.header.Get("Content-Type") != ctypeJar {
		t.Fatalf("HEAD: body %q, headers %v", a.body, a.header)
	}
	deadline := time.Now().Add(5 * time.Second)
	for !e.stored(jarPath) {
		if time.Now().After(deadline) {
			t.Fatal("a HEAD did not store the jar")
		}
		time.Sleep(10 * time.Millisecond)
	}

	// Held, internet off: answered from the store, no body, no request.
	e.online.Store(false)
	e.up.reset()
	b := e.do(http.MethodHead, jarPath, httptest.NewRecorder())
	wantStatus(t, b, http.StatusOK)
	if len(b.body) != 0 || b.header.Get("Content-Length") != strconv.Itoa(len(jarBody)) || e.up.count() != 0 {
		t.Fatalf("held HEAD: body %q, headers %v, %d requests", b.body, b.header, e.up.count())
	}
}

func TestMavenMetadataChecked(t *testing.T) {
	e := newMavenEnv(t)
	a := e.get(metaPath)
	wantStatus(t, a, http.StatusOK)
	wantSeen(t, e.up, metaPath, metaPath+".sha1")
	if !bytes.Equal(a.body, metaBody) || a.header.Get("Content-Type") != "text/xml" || a.header.Get(mirror.HeaderKey) != "" {
		t.Fatalf("metadata %q, type %q", a.body, a.header.Get("Content-Type"))
	}
	old := e.entry(metaPath).SHA256
	if old != sha256Hex(metaBody) || e.stored(metaPath+".sha1") {
		t.Fatal("metadata not stored as fetched, or its sidecar stored")
	}

	e.up.reset()
	e.age(metaPath, 9*time.Minute)
	wantStatus(t, e.get(metaPath), http.StatusOK)
	if n := e.up.count(); n != 0 {
		t.Fatalf("within 10 min: %d requests", n)
	}

	// Upstream changes the document but not its sidecar: the refresh fails
	// the check, the old copy is served and kept.
	e.age(metaPath, 11*time.Minute)
	e.up.set(metaPath, []byte("<metadata>changed</metadata>\n"))
	b := e.get(metaPath)
	wantStatus(t, b, http.StatusOK)
	wantSeen(t, e.up, metaPath, metaPath+".sha1")
	if !bytes.Equal(b.body, metaBody) || e.entry(metaPath).SHA256 != old {
		t.Fatalf("after a failed check: served %q, stored %s", b.body, e.entry(metaPath).SHA256)
	}

	e.online.Store(false)
	e.up.reset()
	c := e.get(metaPath)
	wantStatus(t, c, http.StatusOK)
	if !bytes.Equal(c.body, metaBody) || e.up.count() != 0 {
		t.Fatalf("offline: %q, %d requests", c.body, e.up.count())
	}
}

func TestMavenMetadataCheckAnswers(t *testing.T) {
	t.Run("no published sha1", func(t *testing.T) {
		e := newMavenEnv(t)
		e.up.del(metaPath + ".sha1")
		wantStatus(t, e.get(metaPath), http.StatusOK)
		if !e.stored(metaPath) {
			t.Fatal("metadata without a sidecar not stored")
		}
	})
	t.Run("gone sha1", func(t *testing.T) {
		e := newMavenEnv(t)
		e.up.setStatus(metaPath+".sha1", http.StatusGone)
		wantStatus(t, e.get(metaPath), http.StatusOK)
	})
	t.Run("sha1 disagrees, nothing held", func(t *testing.T) {
		e := newMavenEnv(t)
		e.up.set(metaPath+".sha1", []byte(sha1Hex([]byte("other"))))
		wantCode(t, e.get(metaPath), http.StatusBadGateway, "mirror.integrity_failed")
		if e.stored(metaPath) {
			t.Fatal("metadata failing its check stored")
		}
	})
	t.Run("sha1 html", func(t *testing.T) {
		e := newMavenEnv(t)
		e.up.set(metaPath+".sha1", []byte(htmlBody))
		wantCode(t, e.get(metaPath), http.StatusBadGateway, "mirror.integrity_failed")
	})
	t.Run("sha1 failing", func(t *testing.T) {
		e := newMavenEnv(t)
		e.up.setStatus(metaPath+".sha1", http.StatusForbidden)
		wantCode(t, e.get(metaPath), http.StatusBadGateway, codeUpFail)
		if e.stored(metaPath) {
			t.Fatal("metadata stored without a check")
		}
	})
}

func TestMavenMetadataSidecarsComputed(t *testing.T) {
	e := newMavenEnv(t)
	// Upstream's own sidecars of the other algs say something else.
	e.up.set(metaPath+".md5", []byte(md5Hex([]byte("upstream"))))
	e.up.set(metaPath+".sha256", []byte(sha256Hex([]byte("upstream"))))
	want := map[string]string{
		"sha1": sha1Hex(metaBody), "sha256": sha256Hex(metaBody),
		"sha512": sha512Hex(metaBody), "md5": md5Hex(metaBody),
	}
	for _, alg := range []string{"sha1", "sha256", "md5", "sha512"} {
		a := e.get(metaPath + "." + alg)
		wantStatus(t, a, http.StatusOK)
		if string(a.body) != want[alg] || a.header.Get("Content-Type") != "text/plain" || a.header.Get(mirror.HeaderKey) != metaPath {
			t.Fatalf("%s: %q, headers %v", alg, a.body, a.header)
		}
		if e.stored(metaPath + "." + alg) {
			t.Fatalf("%s stored as an entry", alg)
		}
	}
	wantSeen(t, e.up, metaPath, metaPath+".sha1")

	// A stale copy served offline answers its own digests.
	e.age(metaPath, time.Hour)
	e.up.set(metaPath, []byte("<metadata>changed</metadata>\n"))
	e.online.Store(false)
	e.up.reset()
	a := e.get(metaPath + ".sha256")
	wantStatus(t, a, http.StatusOK)
	if string(a.body) != sha256Hex(metaBody) || e.up.count() != 0 {
		t.Fatalf("offline: %q, %d requests", a.body, e.up.count())
	}
}

func TestMavenNotServed(t *testing.T) {
	e := newMavenEnv(t)
	e.up.set("org/demo/lib/1.1-SNAPSHOT/lib-1.1-SNAPSHOT.jar", jarBody)
	e.up.set("archetype-catalog.xml", []byte("<catalog/>"))
	e.up.set("org/demo/lib/1.1-snapshot/lib-1.1-snapshot.jar", jarBody)
	e.up.set("org/x.jar.sha1", []byte(sha1Hex([]byte("x"))))
	e.up.set("org/demo/x.jar.asc", []byte(ascBody))
	for _, p := range []string{
		"", "org/demo/lib/1.1-SNAPSHOT/lib-1.1-SNAPSHOT.jar", "org/demo/lib/1.1-SNAPSHOT/maven-metadata.xml",
		"org/demo/lib/1.0/", "org/", "archetype-catalog.xml", "archetype-catalog.xml.sha1", ".index/x", ".meta/a/b/c",
		"org/x.jar", "org/demo/x.jar", "maven-metadata.xml", "maven-metadata.xml.sha1",
		"org/demo/lib/1.1-snapshot/lib-1.1-snapshot.jar", "org/demo/lib/1.1SNAPSHOT/lib-1.1SNAPSHOT.pom",
		"org/demo/lib/1.1-Snapshot/lib-1.1-Snapshot.jar.sha1",
		// Sidecars and signatures of paths too short to be an artifact.
		"foo.sha1", "foo.asc", "org/x.jar.sha1", "org/x.jar.asc", "org/demo/x.jar.md5", "org/demo/x.jar.asc",
	} {
		wantPlain404(t, e.get(p))
	}
	if n := e.up.count(); n != 0 {
		t.Fatalf("not-served paths made %d requests: %q", n, e.up.seen())
	}
	for _, p := range []string{
		"org/demo/../x", "org/./x/y/z", "org//x/y", "org/demo%20lib/1.0/x.jar", "org/demo/lib@1/1.0/x.jar",
		"org/demo/lib/1.0/x.jar?x=1", "org/demo/lib/1.0/x.jar?", strings.Repeat("a/", 520) + "x.jar",
	} {
		a := e.get(p)
		wantCode(t, a, http.StatusBadRequest, "mirror.bad_request")
	}
	if n := e.up.count(); n != 0 {
		t.Fatalf("bad paths made %d requests", n)
	}
	put := e.do(http.MethodPut, jarPath, httptest.NewRecorder())
	if put.status != http.StatusMethodNotAllowed || put.header.Get("Allow") != "GET, HEAD" {
		t.Fatalf("PUT: %d %v", put.status, put.header)
	}
}

func TestMavenSnapshotOnlyAtVersion(t *testing.T) {
	e := newMavenEnv(t)
	for _, p := range []string{"org/foo-snapshot/demo/1.0/demo-1.0.jar", "org/demo/snapshot/1.0/snapshot-1.0.jar"} {
		body := []byte("jar of " + p)
		e.up.set(p, body)
		e.up.set(p+".sha1", []byte(sha1Hex(body)))
		e.up.reset()
		a := e.get(p)
		wantStatus(t, a, http.StatusOK)
		wantSeen(t, e.up, p+".sha1", p)
		if !bytes.Equal(a.body, body) || !e.stored(p) {
			t.Fatalf("%s: %q, stored %v", p, a.body, e.stored(p))
		}
	}
	// A group directory ending in snapshot keeps its metadata served.
	meta := "org/foo-snapshot/demo/maven-metadata.xml"
	e.up.set(meta, metaBody)
	wantStatus(t, e.get(meta), http.StatusOK)

	snap := "org/demo/x/1.0-snapshot/x-1.0-snapshot.jar"
	e.up.set(snap, jarBody)
	e.up.set(snap+".sha1", []byte(sha1Hex(jarBody)))
	e.up.reset()
	wantPlain404(t, e.get(snap))
	wantPlain404(t, e.get("org/demo/x/1.0-snapshot/maven-metadata.xml"))
	if n := e.up.count(); n != 0 {
		t.Fatalf("snapshot paths made %d requests", n)
	}
}

func TestMavenUpstreamNotFound(t *testing.T) {
	e := newMavenEnv(t)
	// A sidecar published, the artifact not: a plain 404, nothing stored.
	pom := "org/demo/lib/1.0/lib-1.0.pom"
	e.up.set(pom+".sha1", []byte(sha1Hex([]byte("pom"))))
	wantPlain404(t, e.get(pom))
	wantPlain404(t, e.get("org/demo/lib/maven-metadata.xml.asc"))
	wantPlain404(t, e.get("org/demo/other/maven-metadata.xml"))
	wantPlain404(t, e.get("org/demo/other/maven-metadata.xml.sha1"))
	wantPlain404(t, e.get("org/demo/lib/1.0/lib-1.0.pom.md5"))
	for _, k := range []string{pom, "org/demo/lib/maven-metadata.xml.asc", "org/demo/other/maven-metadata.xml", "org/demo/lib/1.0/lib-1.0.pom.md5"} {
		if e.stored(k) {
			t.Fatalf("an upstream 404 was stored: %s", k)
		}
	}
	e.online.Store(false)
	a := e.get("org/demo/other/maven-metadata.xml")
	if a.status != http.StatusNotFound || a.header.Get(mirror.HeaderMirror) != mirror.MissOffline {
		t.Fatalf("metadata miss offline: %d %v", a.status, a.header)
	}
}

func TestMavenAscShape(t *testing.T) {
	e := newMavenEnv(t)
	a := e.get(jarPath + ".asc")
	wantStatus(t, a, http.StatusOK)
	if string(a.body) != ascBody || a.header.Get("Content-Type") != "text/plain" || !e.stored(jarPath+".asc") {
		t.Fatalf("asc %q, type %q", a.body, a.header.Get("Content-Type"))
	}
	pom := "org/demo/lib/1.0/lib-1.0.pom.asc"
	e.up.set(pom, []byte(htmlBody))
	wantCode(t, e.get(pom), http.StatusBadGateway, codeUpFail)
	big := "org/demo/lib/1.0/lib-1.0-sources.jar.asc"
	e.up.set(big, []byte(ascBody+strings.Repeat("A", 64<<10)))
	wantCode(t, e.get(big), http.StatusBadGateway, codeUpFail)
	if e.stored(pom) || e.stored(big) {
		t.Fatal("a malformed signature was stored")
	}
}

func TestMavenSidecarRouteMd5(t *testing.T) {
	e := newMavenEnv(t)
	a := e.get(jarPath + ".md5")
	wantStatus(t, a, http.StatusOK)
	if string(a.body) != md5Hex(jarBody) || !e.stored(jarPath+".md5") {
		t.Fatalf("md5 sidecar %q", a.body)
	}
	e.up.set(jarPath+".sha512", []byte(htmlBody))
	wantCode(t, e.get(jarPath+".sha512"), http.StatusBadGateway, codeUpFail)
}

func TestMavenDescriptor(t *testing.T) {
	d := New().Type()
	if d.Type != "maven" || d.Tool != "mvn" || !d.Primary || d.AdapterVersion != 1 || d.Unverified || d.OwnPort {
		t.Fatalf("descriptor %+v", d)
	}
	if len(d.ConfigFields) != 1 || d.ConfigFields[0].Name != BaseURLField || d.ConfigFields[0].Kind != "url" || !d.ConfigFields[0].Required {
		t.Fatalf("config fields %+v", d.ConfigFields)
	}
	if d.TargetFields == nil || len(d.TargetFields) != 0 {
		t.Fatalf("target fields %+v", d.TargetFields)
	}
	if len(d.Presets) != 1 || d.Presets[0].Name != "maven-central" || d.Presets[0].Config[BaseURLField] != "https://repo.maven.apache.org/maven2/" ||
		d.Presets[0].RedirectHosts == nil || len(d.Presets[0].RedirectHosts) != 0 {
		t.Fatalf("presets %+v", d.Presets)
	}
	if New().BaseURLField() != BaseURLField {
		t.Fatal("base URL field")
	}
	for _, s := range []string{"org.slf4j:slf4j-api:2.0.16", "com.example:app:1.0:jar:tests", "a:b:1.0+build", "a_b:c-d:1:pom", "a:b:1.0-snapshot-x"} {
		if !ValidCoordinate(s) {
			t.Errorf("ValidCoordinate(%q) = false", s)
		}
	}
	for _, s := range []string{
		"a:b", "a:b:1.0-SNAPSHOT", "a:b:[1.0,2.0)", "-Dx:y:1", "a:b:1:c:d:e", "", "a::1", "a:b:1:JAR", "a:b+c:1",
		"a:b:1:jar:x+y", "a b:c:1", "a:b:1.0-snapshot", "a:b:1.0SNAPSHOT", "a:b:1.0-Snapshot", strings.Repeat("a", 251) + ":b:1.0", "a:b:1:", "a:b:1:jar:",
	} {
		if ValidCoordinate(s) {
			t.Errorf("ValidCoordinate(%q) = true", s)
		}
	}
}

func TestMavenBadBaseURL(t *testing.T) {
	e := newMavenEnv(t)
	src := e.src
	src.Config = map[string]string{BaseURLField: "http://repo.example/maven2/"}
	h := New().Handler(mirror.Env{Source: src, Cache: e.cache, Origin: store.OriginOnDemand})
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/"+jarPath, http.NoBody))
	if rec.Code != http.StatusBadGateway || e.up.count() != 0 {
		t.Fatalf("bad base: %d, %d requests", rec.Code, e.up.count())
	}
}
