// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package storage

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"op-ai-server-agent/internal/transfer"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

const (
	ghTestRepo     = "ggml-org/llama.cpp"
	ghTestTokenEnv = "TEST_GH_TOKEN"
	ghTestToken    = "ghp-test-token-never-leaves"
	ghAPIHost      = "api.github.com"
	ghAssetHost    = "release-assets.githubusercontent.com"
)

type ghStubRequest struct {
	host, path, query, auth, accept, rng, version string
}

// ghStub is one httptest TLS server answering for every host name: the
// client under test dials it for any address (mapHosts), so the allowlisted
// GitHub host names resolve to it and nothing contacts the real GitHub. A
// handler is keyed by "host path".
type ghStub struct {
	srv *httptest.Server

	mu     sync.Mutex
	reqs   []ghStubRequest
	handle map[string]http.HandlerFunc
}

func newGHStub(t *testing.T) *ghStub {
	t.Helper()
	st := &ghStub{handle: map[string]http.HandlerFunc{}}
	st.srv = httptest.NewTLSServer(http.HandlerFunc(st.serve))
	t.Cleanup(st.srv.Close)
	return st
}

func (st *ghStub) on(host, path string, h http.HandlerFunc) {
	st.mu.Lock()
	defer st.mu.Unlock()
	st.handle[host+" "+path] = h
}

func (st *ghStub) serve(w http.ResponseWriter, r *http.Request) {
	host, _, err := net.SplitHostPort(r.Host)
	if err != nil {
		host = r.Host
	}
	st.mu.Lock()
	st.reqs = append(st.reqs, ghStubRequest{
		host: host, path: r.URL.Path, query: r.URL.RawQuery, auth: r.Header.Get("Authorization"),
		accept: r.Header.Get("Accept"), rng: r.Header.Get("Range"), version: r.Header.Get("X-GitHub-Api-Version"),
	})
	h := st.handle[host+" "+r.URL.Path]
	st.mu.Unlock()
	if h == nil {
		http.NotFound(w, r)
		return
	}
	h(w, r)
}

func (st *ghStub) requests() []ghStubRequest {
	st.mu.Lock()
	defer st.mu.Unlock()
	return append([]ghStubRequest(nil), st.reqs...)
}

// mapHosts makes tr dial the stub for every address and trust its
// certificate (issued for example.com, so that name is verified). The
// production policy (no proxy, TLS 1.2+) stays as it is.
func (st *ghStub) mapHosts(tr *http.Transport) {
	addr := st.srv.Listener.Addr().String()
	d := &net.Dialer{}
	tr.DialContext = func(ctx context.Context, network, _ string) (net.Conn, error) {
		return d.DialContext(ctx, network, addr)
	}
	pool := x509.NewCertPool()
	pool.AddCert(st.srv.Certificate())
	tr.TLSClientConfig.RootCAs = pool
	tr.TLSClientConfig.ServerName = "example.com"
}

func (st *ghStub) client(tokenEnv string) *githubClient {
	c := newGitHubClient(defaultGitHubAPI, tokenEnv)
	st.mapHosts(c.tr)
	return c
}

// serveAsset answers the API asset URL with a redirect to the asset host,
// which serves content (with Range support).
func (st *ghStub) serveAsset(id int64, content []byte) {
	idStr := strconv.FormatInt(id, 10)
	st.on(ghAPIHost, "/repos/"+ghTestRepo+"/releases/assets/"+idStr, func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "https://"+ghAssetHost+"/assets/"+idStr+"?sig=signed", http.StatusFound)
	})
	st.on(ghAssetHost, "/assets/"+idStr, func(w http.ResponseWriter, r *http.Request) {
		http.ServeContent(w, r, "", time.Time{}, bytes.NewReader(content))
	})
}

func ghErrCode(err error) string {
	var fe *fetchError
	if errors.As(err, &fe) {
		return fe.code
	}
	return ""
}

func TestGitHubClientPolicy(t *testing.T) {
	c := newGitHubClient("", "")
	if c.apiBase != defaultGitHubAPI || c.tr.Proxy != nil || c.tr.TLSClientConfig == nil ||
		c.tr.TLSClientConfig.MinVersion != tls.VersionTLS12 || !c.tr.DisableCompression {
		t.Fatalf("policy: base=%q proxy=%v tls=%+v compression-off=%v", c.apiBase, c.tr.Proxy != nil, c.tr.TLSClientConfig, c.tr.DisableCompression)
	}
	for _, h := range []string{"api.github.com", "github.com", "release-assets.githubusercontent.com", "objects.githubusercontent.com", "API.GitHub.com"} {
		if !ghHostAllowed(&url.URL{Scheme: "https", Host: h}) {
			t.Errorf("%s refused", h)
		}
	}
	for _, u := range []url.URL{
		{Scheme: "http", Host: "api.github.com"},
		{Scheme: "https", Host: "api.github.com:8443"},
		{Scheme: "https", Host: "evil.example.com"},
		{Scheme: "https", Host: "api.github.com.evil.example"},
		{Scheme: "https", Host: "uploads.github.com"},
		{Scheme: "https", Host: "api.github.com", User: url.User("x")},
	} {
		if ghHostAllowed(&u) {
			t.Errorf("%s allowed", u.String())
		}
	}
}

func TestListReleasesParsesDigest(t *testing.T) {
	sum := strings.Repeat("ab", 32)
	st := newGHStub(t)
	st.on(ghAPIHost, "/repos/"+ghTestRepo+"/releases", func(w http.ResponseWriter, _ *http.Request) {
		_ = json.NewEncoder(w).Encode([]map[string]any{
			{"tag_name": "b3", "draft": false, "prerelease": true, "published_at": "2026-12-15T10:00:00Z", "assets": []map[string]any{
				{"id": 31, "name": "llama-b3-bin-win-cuda-12.4-x64.zip", "size": 10, "state": "uploaded", "digest": "sha256:" + sum},
				{"id": 32, "name": "llama-b3-ui.tar.gz", "size": 5, "state": "uploaded", "digest": nil},
			}},
			{"tag_name": "b9", "draft": true, "prerelease": false, "published_at": nil, "assets": []any{}},
			{"tag_name": "b4", "draft": false, "prerelease": false, "published_at": "2026-12-16T08:00:00Z", "assets": []map[string]any{
				{"id": 41, "name": "x.zip", "size": 1, "state": "uploaded", "digest": "md5:abc"},
			}},
			{"tag_name": "b2", "draft": false, "prerelease": true, "published_at": "2026-12-14T00:00:00Z", "assets": []map[string]any{
				{"id": 21, "name": "y.zip", "size": 1, "state": "open", "digest": "sha256:" + sum},
			}},
		})
	})
	t.Setenv(ghTestTokenEnv, ghTestToken)
	rels, err := st.client(ghTestTokenEnv).ListReleases(context.Background(), ghTestRepo, 20)
	if err != nil {
		t.Fatal(err)
	}
	if len(rels) != 3 || rels[0].Tag != "b4" || rels[1].Tag != "b3" || rels[2].Tag != "b2" {
		t.Fatalf("releases (newest first, no draft) = %+v", rels)
	}
	if !rels[1].Prerelease || rels[0].Prerelease || !rels[0].PublishedAt.Equal(time.Date(2026, 12, 16, 8, 0, 0, 0, time.UTC)) {
		t.Errorf("flags/times = %+v", rels)
	}
	want := []ghAsset{
		{ID: 31, Name: "llama-b3-bin-win-cuda-12.4-x64.zip", Size: 10, SHA256: sum},
		{ID: 32, Name: "llama-b3-ui.tar.gz", Size: 5},
	}
	if len(rels[1].Assets) != 2 || rels[1].Assets[0] != want[0] || rels[1].Assets[1] != want[1] {
		t.Errorf("b3 assets = %+v", rels[1].Assets)
	}
	if len(rels[0].Assets) != 1 || rels[0].Assets[0].SHA256 != "" {
		t.Errorf("a non-sha256 digest is not a digest: %+v", rels[0].Assets)
	}
	if len(rels[2].Assets) != 0 {
		t.Errorf("an asset not uploaded is listed: %+v", rels[2].Assets)
	}
	reqs := st.requests()
	if len(reqs) != 1 || reqs[0].query != "per_page=20" || reqs[0].auth != "Bearer "+ghTestToken ||
		reqs[0].accept != "application/vnd.github+json" || reqs[0].version != "2022-11-28" {
		t.Errorf("request = %+v", reqs)
	}
	if _, err := st.client("").ListReleases(context.Background(), "not a repo", 20); ghErrCode(err) != errGitHubInvalidRequest {
		t.Errorf("invalid repo: %v", err)
	}
	if reqs := st.requests(); len(reqs) != 1 {
		t.Errorf("an invalid repo was requested: %+v", reqs)
	}
}

func TestListReleasesWithoutTokenIsUnauthenticated(t *testing.T) {
	st := newGHStub(t)
	st.on(ghAPIHost, "/repos/"+ghTestRepo+"/releases", func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`[]`))
	})
	t.Setenv(ghTestTokenEnv, "")
	for _, env := range []string{"", ghTestTokenEnv} {
		rels, err := st.client(env).ListReleases(context.Background(), ghTestRepo, 5)
		if err != nil || len(rels) != 0 {
			t.Fatalf("env %q: %v %v", env, rels, err)
		}
	}
	for _, r := range st.requests() {
		if r.auth != "" {
			t.Errorf("Authorization sent without a token: %+v", r)
		}
	}
}

func TestListReleasesMapsStatuses(t *testing.T) {
	for status, want := range map[int]string{
		http.StatusNotFound:            errGitHubNotFound,
		http.StatusUnauthorized:        errGitHubUnauthorized,
		http.StatusForbidden:           errGitHubUnauthorized,
		http.StatusInternalServerError: errGitHubUnavailable,
		http.StatusTeapot:              errGitHubBadResponse,
	} {
		st := newGHStub(t)
		st.on(ghAPIHost, "/repos/"+ghTestRepo+"/releases", func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(status)
		})
		if _, err := st.client("").ListReleases(context.Background(), ghTestRepo, 5); ghErrCode(err) != want {
			t.Errorf("HTTP %d: %v, want %s", status, err, want)
		}
	}
}

func TestRateLimitReported(t *testing.T) {
	reset := time.Now().Add(20 * time.Minute).Truncate(time.Second)
	for _, status := range []int{http.StatusForbidden, http.StatusTooManyRequests} {
		st := newGHStub(t)
		st.on(ghAPIHost, "/repos/"+ghTestRepo+"/releases", func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("X-RateLimit-Remaining", "0")
			w.Header().Set("X-RateLimit-Reset", strconv.FormatInt(reset.Unix(), 10))
			w.WriteHeader(status)
		})
		_, err := st.client("").ListReleases(context.Background(), ghTestRepo, 5)
		var fe *fetchError
		if !errors.As(err, &fe) || fe.code != errGitHubRateLimited || !fe.resetAt.Equal(reset) || !fe.retryable || fe.retryAfter <= 0 {
			t.Fatalf("HTTP %d: %+v", status, err)
		}

		// Through the document: the listing result carries code and reset.
		e := newGHEnv(t, st, nil)
		applyGH(e.s, "e1", nil, transfer.GitHubList{ID: "l1", Repo: ghTestRepo})
		res := waitGitHubList(t, e.s, "l1")
		if res.ErrorCode != errGitHubRateLimited || res.RateLimitReset == nil || !res.RateLimitReset.Equal(reset) || len(res.Releases) != 0 {
			t.Fatalf("HTTP %d: list result = %+v", status, res)
		}
	}
}

func TestRedirectToUnlistedHostRefused(t *testing.T) {
	for name, target := range map[string]string{
		"foreign host": "https://evil.example.com/assets/42",
		"plain http":   "http://" + ghAssetHost + "/assets/42",
		"other port":   "https://" + ghAssetHost + ":8443/assets/42",
	} {
		st := newGHStub(t)
		st.on(ghAPIHost, "/repos/"+ghTestRepo+"/releases/assets/42", func(w http.ResponseWriter, r *http.Request) {
			http.Redirect(w, r, target, http.StatusFound)
		})
		root, _ := newRootDir(t)
		rf := openResumable(t, root, "f")
		err := st.client("").download(context.Background(), ghTestRepo, 42, 3, rf, func(int64) {})
		_ = rf.Close()
		if ghErrCode(err) != errGitHubHostNotAllowed {
			t.Errorf("%s: %v", name, err)
		}
		if reqs := st.requests(); len(reqs) != 1 || reqs[0].host != ghAPIHost {
			t.Errorf("%s: the redirect was followed: %+v", name, reqs)
		}
	}
}

func TestRedirectsAreCapped(t *testing.T) {
	st := newGHStub(t)
	n := 0
	st.on("github.com", "/loop", func(w http.ResponseWriter, r *http.Request) {
		n++
		http.Redirect(w, r, "https://github.com/loop?n="+strconv.Itoa(n), http.StatusFound)
	})
	st.on(ghAPIHost, "/repos/"+ghTestRepo+"/releases/assets/42", func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "https://github.com/loop", http.StatusFound)
	})
	root, _ := newRootDir(t)
	rf := openResumable(t, root, "f")
	defer rf.Close()
	if err := st.client("").download(context.Background(), ghTestRepo, 42, 3, rf, func(int64) {}); ghErrCode(err) != errGitHubBadResponse {
		t.Fatalf("redirect loop: %v", err)
	}
	if got := len(st.requests()); got != ghMaxRedirects+1 {
		t.Errorf("requests = %d, want %d", got, ghMaxRedirects+1)
	}
}

func TestTokenNotSentToAssetHost(t *testing.T) {
	content := []byte("archive bytes")
	st := newGHStub(t)
	st.serveAsset(42, content)
	t.Setenv(ghTestTokenEnv, ghTestToken)
	logs := captureLogs(t)
	root, _ := newRootDir(t)
	rf := openResumable(t, root, "f")
	defer rf.Close()
	if err := st.client(ghTestTokenEnv).download(context.Background(), ghTestRepo, 42, int64(len(content)), rf, func(int64) {}); err != nil {
		t.Fatal(err)
	}
	reqs := st.requests()
	if len(reqs) != 2 || reqs[0].host != ghAPIHost || reqs[1].host != ghAssetHost {
		t.Fatalf("requests = %+v", reqs)
	}
	if reqs[0].auth != "Bearer "+ghTestToken || reqs[0].accept != "application/octet-stream" {
		t.Errorf("API request = %+v", reqs[0])
	}
	if reqs[1].auth != "" {
		t.Errorf("the token reached the asset host: %+v", reqs[1])
	}

	// A failing import never carries the token into its report or logs.
	st.on(ghAPIHost, "/repos/"+ghTestRepo+"/releases/assets/43", func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "https://evil.example.com/"+r.Header.Get("Authorization"), http.StatusFound)
	})
	e := newGHEnv(t, st, nil)
	spec := ghImportSpec("job-gh-tok", 43, content)
	applyGH(e.s, "e1", []transfer.GitHubImport{spec})
	j := waitPhase(t, e.s, "job-gh-tok", transfer.PhaseFailed, transfer.PhaseDone)
	raw, _ := json.Marshal(e.s.Report())
	if j.ErrorCode != errGitHubHostNotAllowed || strings.Contains(string(raw), ghTestToken) || strings.Contains(logs.String(), ghTestToken) {
		t.Fatalf("report %s / logs %s", raw, logs.String())
	}
}

func TestGitHubDownloadResumesWithRange(t *testing.T) {
	content := randomBytes(t, 64<<10)
	st := newGHStub(t)
	st.serveAsset(42, content)
	root, _ := newRootDir(t)
	rf := openResumable(t, root, "f")
	if _, err := rf.Write(content[:1000]); err != nil {
		t.Fatal(err)
	}
	if err := rf.Checkpoint(); err != nil {
		t.Fatal(err)
	}
	if err := st.client("").download(context.Background(), ghTestRepo, 42, int64(len(content)), rf, func(int64) {}); err != nil {
		t.Fatal(err)
	}
	if rf.Offset() != int64(len(content)) || rf.Sum() != sha(content) {
		t.Fatalf("offset %d sum %s", rf.Offset(), rf.Sum())
	}
	_ = rf.Close()
	reqs := st.requests()
	if len(reqs) != 2 || reqs[0].rng != "bytes=1000-" || reqs[1].rng != "bytes=1000-" {
		t.Errorf("requests = %+v", reqs)
	}
}

// --- imports through the document ---

type ghEnv struct {
	s        *Server
	bin, mod string
}

func newGHEnv(t *testing.T, st *ghStub, tune func(*Options)) *ghEnv {
	t.Helper()
	bin, mod := t.TempDir(), t.TempDir()
	opts := Options{
		BinariesDir: bin, ModelsDir: mod, ListenPort: 8700, MaxConcurrent: 2,
		GitHubTokenEnv: ghTestTokenEnv,
		freeSpace:      func(string) (uint64, error) { return 1 << 50, nil },
		volumeOf:       func(string) string { return "vol" },
	}
	opts.hooks.hfBackoff = func(int) time.Duration { return time.Millisecond }
	opts.hooks.githubTransport = st.mapHosts
	if tune != nil {
		tune(&opts)
	}
	s, err := New(opts)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(s.Close)
	return &ghEnv{s: s, bin: bin, mod: mod}
}

func ghImportSpec(job string, assetID int64, content []byte) transfer.GitHubImport {
	return transfer.GitHubImport{
		JobID: job, PackageID: "spk_" + strings.ReplaceAll(job, "-", "_"), Repo: ghTestRepo, Tag: "b1",
		AssetID: assetID, AssetName: "llama-b1-bin-win-cuda-12.4-x64.zip", Size: int64(len(content)), SHA256: sha(content),
		Name: "llama", Version: "b1", Variant: "cuda-12.4", Platform: "windows-x86_64",
	}
}

func applyGH(s *Server, etag string, imports []transfer.GitHubImport, lists ...transfer.GitHubList) {
	s.Apply(transfer.Document{ETag: etag, Storage: &transfer.StorageSection{GitHubImports: imports, GitHubLists: lists}})
}

func waitGitHubList(t *testing.T, s *Server, id string) transfer.GitHubListResult {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		for _, r := range s.Report().GitHubLists {
			if r.ID == id {
				return r
			}
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatalf("no result for list %s", id)
	return transfer.GitHubListResult{}
}

func TestGitHubListThroughDocument(t *testing.T) {
	sum := strings.Repeat("cd", 32)
	st := newGHStub(t)
	st.on(ghAPIHost, "/repos/"+ghTestRepo+"/releases", func(w http.ResponseWriter, _ *http.Request) {
		_ = json.NewEncoder(w).Encode([]map[string]any{
			{"tag_name": "b1", "prerelease": true, "published_at": "2026-12-15T10:00:00Z", "assets": []map[string]any{
				{"id": 7, "name": "a.zip", "size": 9, "state": "uploaded", "digest": "sha256:" + sum},
			}},
		})
	})
	e := newGHEnv(t, st, nil)
	applyGH(e.s, "e1", nil, transfer.GitHubList{ID: "l1", Repo: ghTestRepo}, transfer.GitHubList{ID: "bad id", Repo: ghTestRepo})
	res := waitGitHubList(t, e.s, "l1")
	want := transfer.GitHubAsset{ID: 7, Name: "a.zip", Size: 9, SHA256: sum}
	if res.ErrorCode != "" || len(res.Releases) != 1 || res.Releases[0].Tag != "b1" || !res.Releases[0].Prerelease ||
		len(res.Releases[0].Assets) != 1 || res.Releases[0].Assets[0] != want {
		t.Fatalf("result = %+v", res)
	}
	if got := len(e.s.Report().GitHubLists); got != 1 {
		t.Errorf("an invalid list id was answered: %d results", got)
	}
	// Once answered it is not listed again; leaving the document forgets it.
	applyGH(e.s, "e2", nil, transfer.GitHubList{ID: "l1", Repo: ghTestRepo})
	if n := len(st.requests()); n != 1 {
		t.Errorf("requests = %d", n)
	}
	applyGH(e.s, "e3", nil)
	if got := e.s.Report().GitHubLists; len(got) != 0 {
		t.Errorf("results after leaving = %+v", got)
	}
}

func TestDownloadVerifiesDigest(t *testing.T) {
	content := zipOf(t, map[string]string{"llama-server.exe": "MZ server", "ggml.dll": "dll"})
	st := newGHStub(t)
	st.serveAsset(42, content)
	e := newGHEnv(t, st, nil)
	applyGH(e.s, "e1", []transfer.GitHubImport{ghImportSpec("job-gh", 42, content)})
	j := waitPhase(t, e.s, "job-gh", transfer.PhaseDone, transfer.PhaseFailed)
	if j.Phase != transfer.PhaseDone || j.Result == nil {
		t.Fatalf("report: %+v", j)
	}
	want := transfer.FileSpec{RelPath: "b1/windows-x86_64/cuda-12.4.zip", Size: int64(len(content)), SHA256: sha(content)}
	if len(j.Result.Files) != 1 || j.Result.Files[0] != want {
		t.Fatalf("result files = %+v, want %+v", j.Result.Files, want)
	}
	var entries []map[string]any
	if err := json.Unmarshal(j.Result.Entries, &entries); err != nil || len(entries) != 2 {
		t.Fatalf("entries = %s (%v)", j.Result.Entries, err)
	}
	for _, en := range entries {
		if s, _ := en["sha256"].(string); len(s) != 64 {
			t.Errorf("entry without its SHA-256: %v", en)
		}
	}
}

func TestDownloadRefusesDigestMismatch(t *testing.T) {
	content := zipOf(t, map[string]string{"llama-server": "elf"})
	st := newGHStub(t)
	st.serveAsset(42, content)
	e := newGHEnv(t, st, nil)
	spec := ghImportSpec("job-gh-bad", 42, content)
	spec.SHA256 = sha([]byte("something else"))
	applyGH(e.s, "e1", []transfer.GitHubImport{spec})
	j := waitPhase(t, e.s, "job-gh-bad", transfer.PhaseDone, transfer.PhaseFailed)
	if j.Phase != transfer.PhaseFailed || j.ErrorCode != errGitHubDigestMismatch {
		t.Fatalf("report: %+v", j)
	}
	if _, err := os.Stat(filepath.Join(e.bin, "llama")); !os.IsNotExist(err) {
		t.Errorf("a mismatching asset entered the layout: %v", err)
	}
}

func TestImportRefusesAssetWithoutDigest(t *testing.T) {
	content := zipOf(t, map[string]string{"llama-server": "elf"})
	st := newGHStub(t)
	st.serveAsset(42, content)
	e := newGHEnv(t, st, nil)
	spec := ghImportSpec("job-gh-nodigest", 42, content)
	spec.SHA256 = ""
	applyGH(e.s, "e1", []transfer.GitHubImport{spec})
	j := waitPhase(t, e.s, "job-gh-nodigest", transfer.PhaseDone, transfer.PhaseFailed)
	if j.Phase != transfer.PhaseFailed || j.ErrorCode != errGitHubAssetNoDigest {
		t.Fatalf("report: %+v", j)
	}
	if reqs := st.requests(); len(reqs) != 0 {
		t.Errorf("an asset without a digest was downloaded: %+v", reqs)
	}
}

func TestGitHubImportRefusesInvalidSpecs(t *testing.T) {
	content := zipOf(t, map[string]string{"a": "b"})
	st := newGHStub(t)
	e := newGHEnv(t, st, nil)
	for name, set := range map[string]func(*transfer.GitHubImport){
		"repo":       func(g *transfer.GitHubImport) { g.Repo = "../x" },
		"asset id":   func(g *transfer.GitHubImport) { g.AssetID = 0 },
		"asset name": func(g *transfer.GitHubImport) { g.AssetName = "llama.exe" },
		"slash name": func(g *transfer.GitHubImport) { g.AssetName = "a/b.zip" },
		"size":       func(g *transfer.GitHubImport) { g.Size = 0 },
		"sha256":     func(g *transfer.GitHubImport) { g.SHA256 = "XYZ" },
		"package id": func(g *transfer.GitHubImport) { g.PackageID = "Bad" },
		"name":       func(g *transfer.GitHubImport) { g.Name = ".." },
		"version":    func(g *transfer.GitHubImport) { g.Version = "" },
		"variant":    func(g *transfer.GitHubImport) { g.Variant = "_" },
		"platform":   func(g *transfer.GitHubImport) { g.Platform = "amiga" },
		"tag":        func(g *transfer.GitHubImport) { g.Tag = "" },
	} {
		spec := ghImportSpec("job-inv", 42, content)
		set(&spec)
		applyGH(e.s, "e-"+name, []transfer.GitHubImport{spec})
		j := waitPhase(t, e.s, "job-inv", transfer.PhaseFailed, transfer.PhaseDone)
		if j.Phase != transfer.PhaseFailed || j.ErrorCode != errGitHubInvalidRequest {
			t.Errorf("%s: %+v", name, j)
		}
		applyGH(e.s, "e-clear-"+name, nil)
	}
	if reqs := st.requests(); len(reqs) != 0 {
		t.Errorf("an invalid import made requests: %+v", reqs)
	}
}

func TestGitHubImportPlacesThroughContentStore(t *testing.T) {
	content := zipOf(t, map[string]string{"llama-server": "elf", "lib/libggml.so": "so"})
	st := newGHStub(t)
	st.serveAsset(42, content)
	e := newGHEnv(t, st, nil)
	spec := ghImportSpec("job-gh-store", 42, content)
	spec.AssetName, spec.Platform, spec.Shared = "cudart-llama-bin-ubuntu-cuda-12.4-x64.zip", "linux-x86_64", true
	applyGH(e.s, "e1", []transfer.GitHubImport{spec})
	j := waitPhase(t, e.s, "job-gh-store", transfer.PhaseDone, transfer.PhaseFailed)
	if j.Phase != transfer.PhaseDone {
		t.Fatalf("report: %+v", j)
	}
	final := filepath.Join(e.bin, "llama", "b1", "linux-x86_64", "cuda-12.4.zip")
	if got := readBytes(t, final); !bytes.Equal(got, content) {
		t.Fatal("installed archive differs")
	}
	if !sameFile(t, final, blobPath(e.bin, sha(content))) {
		t.Error("the archive is not a link to its content-store blob")
	}
	ent, ok, err := readCatalogEntry(e.s.bin, spec.PackageID)
	if err != nil || !ok || ent.Kind != "binary" || ent.ArchiveFormat != "zip" || ent.Platform != "linux-x86_64" ||
		ent.Variant != "cuda-12.4" || len(ent.Entries) == 0 {
		t.Fatalf("manifest = %+v ok=%v err=%v", ent, ok, err)
	}
	// The job leaving the document after done leaves the package in place;
	// a restart with the same import finds the manifest and is done at once.
	applyGH(e.s, "e2", nil)
	if _, err := os.Stat(final); err != nil {
		t.Fatalf("package removed: %v", err)
	}
	before := len(st.requests())
	applyGH(e.s, "e3", []transfer.GitHubImport{spec})
	if j := waitPhase(t, e.s, "job-gh-store", transfer.PhaseDone, transfer.PhaseFailed); j.Phase != transfer.PhaseDone || len(j.Result.Entries) == 0 {
		t.Fatalf("re-applied: %+v", j)
	}
	if after := len(st.requests()); after != before {
		t.Errorf("a done import downloaded again: %d requests", after-before)
	}
}

func TestGitHubImportRefusesBadArchive(t *testing.T) {
	content := []byte("this is not a zip archive at all")
	st := newGHStub(t)
	st.serveAsset(42, content)
	e := newGHEnv(t, st, nil)
	applyGH(e.s, "e1", []transfer.GitHubImport{ghImportSpec("job-gh-arch", 42, content)})
	j := waitPhase(t, e.s, "job-gh-arch", transfer.PhaseDone, transfer.PhaseFailed)
	if j.Phase != transfer.PhaseFailed || !strings.HasPrefix(j.ErrorCode, "archive.") {
		t.Fatalf("report: %+v", j)
	}
	if _, err := os.Stat(filepath.Join(e.bin, "llama")); !os.IsNotExist(err) {
		t.Errorf("a refused archive entered the layout: %v", err)
	}
}

func TestGitHubImportWaitsOutRateLimit(t *testing.T) {
	content := zipOf(t, map[string]string{"llama-server": "elf"})
	st := newGHStub(t)
	st.serveAsset(42, content)
	var mu sync.Mutex
	limited := hfMaxAttempts + 2 // more rate-limited answers than failed attempts allowed
	apiPath := "/repos/" + ghTestRepo + "/releases/assets/42"
	served := st.handle[ghAPIHost+" "+apiPath]
	st.on(ghAPIHost, apiPath, func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		limit := limited > 0
		limited--
		mu.Unlock()
		if limit {
			w.Header().Set("X-RateLimit-Remaining", "0")
			w.Header().Set("X-RateLimit-Reset", strconv.FormatInt(time.Now().Add(time.Hour).Unix(), 10))
			w.WriteHeader(http.StatusForbidden)
			return
		}
		served(w, r)
	})
	var waits []time.Duration
	var wmu sync.Mutex
	e := newGHEnv(t, st, func(o *Options) {
		o.hooks.retryWait = func(d time.Duration) time.Duration {
			wmu.Lock()
			waits = append(waits, d)
			wmu.Unlock()
			return time.Millisecond
		}
	})
	applyGH(e.s, "e1", []transfer.GitHubImport{ghImportSpec("job-gh-rl", 42, content)})
	j := waitPhase(t, e.s, "job-gh-rl", transfer.PhaseDone, transfer.PhaseFailed)
	if j.Phase != transfer.PhaseDone {
		t.Fatalf("a rate limit failed the job: %+v", j)
	}
	wmu.Lock()
	defer wmu.Unlock()
	if len(waits) != hfMaxAttempts+2 || waits[0] < 50*time.Minute || waits[0] > ghRateLimitWaitMax {
		t.Errorf("waits = %v, want the reset time each", waits)
	}
}

// TestGitHubBare429IsRateLimited pins the documented rule: any 429 is a rate
// limit; without a reset time it is an ordinary (counted) retry.
func TestGitHubBare429IsRateLimited(t *testing.T) {
	st := newGHStub(t)
	st.on(ghAPIHost, "/repos/"+ghTestRepo+"/releases", func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusTooManyRequests)
	})
	_, err := st.client("").ListReleases(context.Background(), ghTestRepo, 5)
	var fe *fetchError
	if !errors.As(err, &fe) || fe.code != errGitHubRateLimited || fe.free || !fe.resetAt.IsZero() || !fe.retryable {
		t.Fatalf("bare 429: %+v", err)
	}
	// A 403 without an exhausted limit or Retry-After is access denied.
	st.on(ghAPIHost, "/repos/"+ghTestRepo+"/releases", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("X-RateLimit-Remaining", "12")
		w.WriteHeader(http.StatusForbidden)
	})
	if _, err := st.client("").ListReleases(context.Background(), ghTestRepo, 5); ghErrCode(err) != errGitHubUnauthorized {
		t.Fatalf("plain 403: %v", err)
	}
}

// TestCheckGitHubRedirectDropsAuthorization calls the redirect policy
// directly: net/http already strips Authorization across domains, so only a
// direct call shows the explicit delete (kept as defence in depth).
func TestCheckGitHubRedirectDropsAuthorization(t *testing.T) {
	first, _ := http.NewRequest(http.MethodGet, "https://api.github.com/repos/o/r/releases/assets/1", http.NoBody)
	for host, keep := range map[string]bool{
		"objects.githubusercontent.com":        false,
		"release-assets.githubusercontent.com": false,
		"github.com":                           true,
		"api.github.com":                       true,
	} {
		req, _ := http.NewRequest(http.MethodGet, "https://"+host+"/x", http.NoBody)
		req.Header.Set("Authorization", "Bearer "+ghTestToken)
		if err := checkGitHubRedirect(req, []*http.Request{first}); err != nil {
			t.Fatalf("%s: %v", host, err)
		}
		if got := req.Header.Get("Authorization") != ""; got != keep {
			t.Errorf("%s: Authorization kept = %v, want %v", host, got, keep)
		}
	}
}

// rateLimitForever answers the asset's API URL with an exhausted rate limit
// that resets in an hour.
func rateLimitForever(st *ghStub, id int64) {
	st.on(ghAPIHost, "/repos/"+ghTestRepo+"/releases/assets/"+strconv.FormatInt(id, 10), func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("X-RateLimit-Remaining", "0")
		w.Header().Set("X-RateLimit-Reset", strconv.FormatInt(time.Now().Add(time.Hour).Unix(), 10))
		w.WriteHeader(http.StatusForbidden)
	})
}

// TestGitHubRateLimitWaitReleasesSlot: a download waiting for a rate-limit
// reset gives its import slot back (another import runs meanwhile) and
// reports queued with the reason github.rate_limited and the reset time.
func TestGitHubRateLimitWaitReleasesSlot(t *testing.T) {
	limited := zipOf(t, map[string]string{"a": "1"})
	other := zipOf(t, map[string]string{"b": "2"})
	st := newGHStub(t)
	rateLimitForever(st, 42)
	st.serveAsset(43, other)
	e := newGHEnv(t, st, func(o *Options) {
		o.MaxConcurrent = 1
		o.hooks.retryWait = func(d time.Duration) time.Duration {
			if d > time.Minute {
				return 10 * time.Second // a rate-limit wait: long enough to observe
			}
			return time.Millisecond
		}
	})
	a := ghImportSpec("job-gh-a", 42, limited)
	applyGH(e.s, "e1", []transfer.GitHubImport{a})
	j := waitPhase(t, e.s, "job-gh-a", transfer.PhaseQueued, transfer.PhaseFailed, transfer.PhaseDone)
	deadline := time.Now().Add(10 * time.Second)
	for j.ErrorCode != errGitHubRateLimited && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
		j = waitPhase(t, e.s, "job-gh-a", transfer.PhaseQueued, transfer.PhaseFailed, transfer.PhaseDone)
	}
	if j.Phase != transfer.PhaseQueued || j.ErrorCode != errGitHubRateLimited || !strings.Contains(j.ErrorMessage, "until 20") {
		t.Fatalf("waiting report: %+v", j)
	}
	b := ghImportSpec("job-gh-b", 43, other)
	b.PackageID, b.Version = "spk_b", "b2"
	applyGH(e.s, "e2", []transfer.GitHubImport{a, b})
	if j := waitPhase(t, e.s, "job-gh-b", transfer.PhaseDone, transfer.PhaseFailed); j.Phase != transfer.PhaseDone {
		t.Fatalf("the other import did not run while one waited: %+v", j)
	}
}

// TestGitHubRateLimitWaitIsCapped: rate-limit waits of one download are
// bounded in total; past the bound the job fails as github.rate_limited.
func TestGitHubRateLimitWaitIsCapped(t *testing.T) {
	content := zipOf(t, map[string]string{"a": "1"})
	st := newGHStub(t)
	rateLimitForever(st, 42)
	var mu sync.Mutex
	waits := 0
	e := newGHEnv(t, st, func(o *Options) {
		o.hooks.rateLimitWaitTotal = 90 * time.Minute
		o.hooks.retryWait = func(time.Duration) time.Duration {
			mu.Lock()
			waits++
			mu.Unlock()
			return time.Millisecond
		}
	})
	applyGH(e.s, "e1", []transfer.GitHubImport{ghImportSpec("job-gh-cap", 42, content)})
	j := waitPhase(t, e.s, "job-gh-cap", transfer.PhaseFailed, transfer.PhaseDone)
	mu.Lock()
	defer mu.Unlock()
	if j.Phase != transfer.PhaseFailed || j.ErrorCode != errGitHubRateLimited || waits != 1 {
		t.Fatalf("report %+v after %d waits", j, waits)
	}
}

// TestGitHubRateLimitReasonKeptUntilSlotRetaken: once its rate-limit wait
// is over, a download that waits for an import slot (another import holds
// it) still reports queued with github.rate_limited; the reason is cleared
// only when it holds a slot again.
func TestGitHubRateLimitReasonKeptUntilSlotRetaken(t *testing.T) {
	limited := zipOf(t, map[string]string{"a": "1"})
	other := zipOf(t, map[string]string{"b": "2"})
	st := newGHStub(t)
	var mu sync.Mutex
	calls := 0
	st.on(ghAPIHost, "/repos/"+ghTestRepo+"/releases/assets/42", func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		calls++
		first := calls == 1
		mu.Unlock()
		if first {
			w.Header().Set("X-RateLimit-Remaining", "0")
			w.Header().Set("X-RateLimit-Reset", strconv.FormatInt(time.Now().Add(time.Hour).Unix(), 10))
			w.WriteHeader(http.StatusForbidden)
			return
		}
		http.Redirect(w, r, "https://"+ghAssetHost+"/assets/42?sig=signed", http.StatusFound)
	})
	st.on(ghAssetHost, "/assets/42", func(w http.ResponseWriter, r *http.Request) {
		http.ServeContent(w, r, "", time.Time{}, bytes.NewReader(limited))
	})
	bStarted, hold := make(chan struct{}), make(chan struct{})
	var once, release sync.Once
	unhold := func() { release.Do(func() { close(hold) }) }
	st.on(ghAPIHost, "/repos/"+ghTestRepo+"/releases/assets/43", func(w http.ResponseWriter, r *http.Request) {
		once.Do(func() { close(bStarted) })
		<-hold
		http.Redirect(w, r, "https://"+ghAssetHost+"/assets/43?sig=signed", http.StatusFound)
	})
	st.on(ghAssetHost, "/assets/43", func(w http.ResponseWriter, r *http.Request) {
		http.ServeContent(w, r, "", time.Time{}, bytes.NewReader(other))
	})
	e := newGHEnv(t, st, func(o *Options) {
		o.MaxConcurrent = 1
		o.hooks.retryWait = func(d time.Duration) time.Duration {
			if d > time.Minute {
				return 300 * time.Millisecond // the rate-limit wait
			}
			return time.Millisecond
		}
	})
	t.Cleanup(unhold) // a failure must not leave the stub's handler blocked
	a := ghImportSpec("job-gh-a", 42, limited)
	applyGH(e.s, "e1", []transfer.GitHubImport{a})
	deadline := time.Now().Add(10 * time.Second)
	for j, _ := jobReport(e.s, "job-gh-a"); j.ErrorCode != errGitHubRateLimited; j, _ = jobReport(e.s, "job-gh-a") {
		if time.Now().After(deadline) {
			t.Fatalf("no rate-limit wait: %+v", j)
		}
		time.Sleep(time.Millisecond)
	}
	b := ghImportSpec("job-gh-b", 43, other)
	b.PackageID, b.Version = "spk_b", "b2"
	applyGH(e.s, "e2", []transfer.GitHubImport{a, b})
	select {
	case <-bStarted:
	case <-time.After(10 * time.Second):
		t.Fatal("the other import never started")
	}
	// The wait is over, but the slot is held by the other import.
	time.Sleep(600 * time.Millisecond)
	if j, _ := jobReport(e.s, "job-gh-a"); j.Phase != transfer.PhaseQueued || j.ErrorCode != errGitHubRateLimited {
		t.Fatalf("report while waiting for a slot after the reset: %+v", j)
	}
	unhold()
	if j := waitPhase(t, e.s, "job-gh-a", transfer.PhaseDone, transfer.PhaseFailed); j.Phase != transfer.PhaseDone || j.ErrorCode != "" {
		t.Fatalf("download after the slot came back: %+v", j)
	}
}

// TestWaitHFRetryClearsTheReasonWhenAbortedForASlot: a job that ends while
// it waits to retake its slot after a rate-limit wait leaves no waiting
// reason behind, like one that ends during the wait itself.
func TestWaitHFRetryClearsTheReasonWhenAbortedForASlot(t *testing.T) {
	s := &Server{}
	s.opts.hooks.retryWait = func(time.Duration) time.Duration { return time.Millisecond }
	sem := make(chan struct{}, 1)
	sem <- struct{}{} // another import holds the only slot
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	j := &importJob{ctx: ctx, cancel: cancel, slot: importSlot{sem: sem}}
	he := &fetchError{code: errGitHubRateLimited, msg: "github rate limit", free: true, retryable: true}
	done := make(chan bool, 1)
	go func() { done <- s.waitHFRetry(j, time.Hour, he) }()
	deadline := time.Now().Add(5 * time.Second)
	for {
		j.mu.Lock()
		code := j.waitCode
		j.mu.Unlock()
		if code == errGitHubRateLimited {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("the wait never recorded its reason")
		}
		time.Sleep(time.Millisecond)
	}
	time.Sleep(20 * time.Millisecond) // past the wait, now blocked on the slot
	cancel()
	select {
	case ok := <-done:
		if ok {
			t.Fatal("an aborted wait reported a retry")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the wait did not end with its job")
	}
	j.mu.Lock()
	defer j.mu.Unlock()
	if j.waitCode != "" || j.waitMsg != "" {
		t.Fatalf("reason after the abort = %q %q", j.waitCode, j.waitMsg)
	}
}
