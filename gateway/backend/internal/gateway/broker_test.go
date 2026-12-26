// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package gateway

import (
	"context"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"net/url"
	"op-ai-gateway/internal/routing"
	"op-ai-gateway/internal/safefetch"
	"op-ai-gateway/internal/safefetch/safefetchtest"
	"strings"
	"sync"
	"testing"
)

const (
	brokerGitHost  = "git.example.org"
	brokerAPIHost  = "api.example.org"
	brokerValue    = "ghp_broker_secret_value_1"
	brokerValue2   = "ghp_broker_secret_value_2"
	brokerAPIValue = "api_broker_secret_value_3"
)

// upstreamSeen is what the TLS test upstream received.
type upstreamSeen struct {
	method, path, rawQuery, body string
	header                       http.Header
}

// brokerEnv is the run token env with a TLS upstream on loopback and the
// broker seams pointed at it: the options allow loopback and trust the
// upstream's certificate, and every built target URL is redirected to the
// upstream's listener (the host names of the entries stay fictional).
type brokerEnv struct {
	*runTokenEnv
	upstream *httptest.Server
	pool     *x509.CertPool
	mu       sync.Mutex
	seen     []upstreamSeen
	handler  http.HandlerFunc
}

func newBrokerEnv(t *testing.T) *brokerEnv {
	t.Helper()
	x := &brokerEnv{runTokenEnv: newRunTokenEnv(t)}
	x.upstream = httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		x.mu.Lock()
		x.seen = append(x.seen, upstreamSeen{r.Method, r.URL.EscapedPath(), r.URL.RawQuery, string(body), r.Header.Clone()})
		h := x.handler
		x.mu.Unlock()
		if h != nil {
			h(w, r)
			return
		}
		w.Header().Set("Set-Cookie", "sid=upstream")
		_, _ = io.WriteString(w, "upstream-ok")
	}))
	t.Cleanup(x.upstream.Close)
	x.pool = x.upstream.Client().Transport.(*http.Transport).TLSClientConfig.RootCAs
	x.srv.brokerTransform = func(o safefetch.Options) safefetch.Options { return safefetchtest.LoopbackOptions(o, x.pool) }
	x.srv.brokerRewriteURL = func(u *url.URL) { u.Host = x.upstream.Listener.Addr().String() }
	return x
}

// setHandler installs the upstream's handler; the upstream goroutines read
// it under x.mu.
func (x *brokerEnv) setHandler(h http.HandlerFunc) {
	x.mu.Lock()
	x.handler = h
	x.mu.Unlock()
}

func (x *brokerEnv) hits() []upstreamSeen {
	x.mu.Lock()
	defer x.mu.Unlock()
	return append([]upstreamSeen(nil), x.seen...)
}

// addEntry creates a personal entry through the portal API, grants it to the
// template and adds it to the session's selection. It returns the entry id.
func (x *brokerEnv) addEntry(t *testing.T, body string) string {
	t.Helper()
	rec := doJSON(t, x.srv, x.owner, http.MethodPost, "/api/portal/me/vault", body)
	if rec.Code != http.StatusCreated {
		t.Fatalf("create entry = %d %s", rec.Code, rec.Body.String())
	}
	var dto struct {
		ID string `json:"id"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &dto); err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	ids, err := x.srv.Routes.VaultEntryAgents(ctx, dto.ID)
	if err != nil {
		t.Fatal(err)
	}
	if err := x.srv.Routes.SetVaultEntryAgents(ctx, dto.ID, append(ids, x.template.ID)); err != nil {
		t.Fatal(err)
	}
	sess, err := x.srv.Routes.AgentSessionByID(ctx, x.sess.ID)
	if err != nil {
		t.Fatal(err)
	}
	sess.VaultEntryIDs = append(sess.VaultEntryIDs, dto.ID)
	if err := x.srv.Routes.UpdateAgentSession(ctx, sess); err != nil {
		t.Fatal(err)
	}
	return dto.ID
}

func (x *brokerEnv) git(method, path, extra string) *httptest.ResponseRecorder {
	return x.req(method, path, x.token, runAgentAddr, extra)
}

func (x *brokerEnv) rows(t *testing.T, entryID string) []routing.VaultAccess {
	t.Helper()
	rows, err := x.srv.Routes.VaultAccessByEntry(context.Background(), entryID, 50)
	if err != nil {
		t.Fatal(err)
	}
	return rows
}

func gitEntry(name, prefix, value string, push bool) string {
	return fmt.Sprintf(`{"name":%q,"kind":"git","value":%q,"host":%q,"path_prefix":%q,"allow_push":%t}`, name, value, brokerGitHost, prefix, push)
}

func basic(user, value string) string {
	return "Basic " + base64.StdEncoding.EncodeToString([]byte(user+":"+value))
}

func TestGitBrokerAddsCredentialForMatchingEntry(t *testing.T) {
	x := newBrokerEnv(t)
	id := x.addEntry(t, gitEntry("gh", "owner/", brokerValue, false))
	r := httptest.NewRequest(http.MethodGet, "/git/"+brokerGitHost+"/owner/repo.git/info/refs?service=git-upload-pack", nil)
	r.RemoteAddr = runAgentAddr + ":4711"
	r.Header.Set("Authorization", "Bearer "+x.token)
	r.Header.Set("Cookie", "portal=session")
	r.Header.Set("X-OP-Internal-Auth", "secret")
	r.Header.Set("Git-Protocol", "version=2")
	rec := httptest.NewRecorder()
	x.srv.ServeHTTP(rec, r)
	if rec.Code != http.StatusOK || rec.Body.String() != "upstream-ok" {
		t.Fatalf("GET = %d %s", rec.Code, rec.Body.String())
	}
	if rec.Header().Get("Set-Cookie") != "" {
		t.Fatalf("upstream cookie leaked: %v", rec.Header())
	}
	hits := x.hits()
	if len(hits) != 1 {
		t.Fatalf("hits = %d", len(hits))
	}
	h := hits[0]
	if h.header.Get("Authorization") != basic("x-access-token", brokerValue) {
		t.Fatalf("Authorization = %q", h.header.Get("Authorization"))
	}
	for k, v := range h.header {
		if strings.Contains(strings.Join(v, ","), x.token) {
			t.Fatalf("run token reached the upstream in %s", k)
		}
	}
	if h.header.Get("Cookie") != "" || h.header.Get("X-Op-Internal-Auth") != "" || h.header.Get("Git-Protocol") != "version=2" {
		t.Fatalf("headers = %v", h.header)
	}
	if h.path != "/owner/repo.git/info/refs" || h.rawQuery != "service=git-upload-pack" {
		t.Fatalf("target = %s?%s", h.path, h.rawQuery)
	}
	rows := x.rows(t, id)
	if len(rows) != 1 || rows[0].Kind != routing.VaultAccessGitFetch || rows[0].Outcome != "ok" || rows[0].Bytes != int64(len("upstream-ok")) {
		t.Fatalf("rows = %+v", rows)
	}
	// A POST streams the body up.
	rec = x.git(http.MethodPost, "/git/"+brokerGitHost+"/owner/repo.git/git-upload-pack", "0032want abc\n")
	if rec.Code != http.StatusOK || x.hits()[1].body != "0032want abc\n" || x.hits()[1].method != http.MethodPost {
		t.Fatalf("POST = %d hits=%+v", rec.Code, x.hits())
	}
}

func TestGitBrokerLongestPrefixWins(t *testing.T) {
	x := newBrokerEnv(t)
	x.addEntry(t, gitEntry("org", "owner/", brokerValue, false))
	x.addEntry(t, gitEntry("repo", "owner/repo", brokerValue2, false))
	for path, want := range map[string]string{
		"owner/repo.git":   brokerValue2,
		"owner/repo/sub":   brokerValue2,
		"owner/other.git":  brokerValue,
		"owner/repository": brokerValue, // not a segment boundary of owner/repo
	} {
		before := len(x.hits())
		rec := x.git(http.MethodPost, "/git/"+brokerGitHost+"/"+path+"/git-upload-pack", "x")
		if rec.Code != http.StatusOK {
			t.Fatalf("%s = %d %s", path, rec.Code, rec.Body.String())
		}
		if got := x.hits()[before].header.Get("Authorization"); got != basic("x-access-token", want) {
			t.Fatalf("%s used %q, want the entry with %q", path, got, want)
		}
	}
}

func TestGitBrokerPushNeedsAllowPush(t *testing.T) {
	x := newBrokerEnv(t)
	id := x.addEntry(t, gitEntry("ro", "", brokerValue, false))
	for _, c := range []struct{ method, path string }{
		{http.MethodPost, "/git/" + brokerGitHost + "/o/r.git/git-receive-pack"},
		{http.MethodGet, "/git/" + brokerGitHost + "/o/r.git/info/refs?service=git-receive-pack"},
	} {
		rec := x.git(c.method, c.path, "")
		if code, ec := errorCodeAndStatus(t, rec); code != http.StatusForbidden || ec != "broker.push_not_allowed" {
			t.Fatalf("%s = %d %q", c.path, code, ec)
		}
	}
	if len(x.hits()) != 0 {
		t.Fatalf("a refused push reached the upstream: %+v", x.hits())
	}
	rows := x.rows(t, id)
	if len(rows) != 2 || rows[0].Kind != routing.VaultAccessGitPush || rows[0].Outcome != "refused" {
		t.Fatalf("rows = %+v", rows)
	}
	// With allow_push the same requests go out.
	x2 := newBrokerEnv(t)
	x2.addEntry(t, gitEntry("rw", "", brokerValue, true))
	if rec := x2.git(http.MethodPost, "/git/"+brokerGitHost+"/o/r.git/git-receive-pack", "pack"); rec.Code != http.StatusOK {
		t.Fatalf("push with allow_push = %d %s", rec.Code, rec.Body.String())
	}
}

func TestGitBrokerPublicRepoWithoutEntryOnlyForAllowedHosts(t *testing.T) {
	x := newBrokerEnv(t)
	tpl, err := x.srv.Routes.AgentTemplateByID(context.Background(), x.template.ID)
	if err != nil {
		t.Fatal(err)
	}
	tpl.RepoURL, tpl.RepoHosts = "https://tpl.example.org/o/r.git", []string{"extra.example.org"}
	if _, err := x.srv.Routes.UpdateAgentTemplate(context.Background(), tpl); err != nil {
		t.Fatal(err)
	}
	for _, host := range []string{"tpl.example.org", "extra.example.org"} {
		rec := x.git(http.MethodGet, "/git/"+host+"/o/r.git/info/refs?service=git-upload-pack", "")
		if rec.Code != http.StatusOK {
			t.Fatalf("%s = %d %s", host, rec.Code, rec.Body.String())
		}
		if got := x.hits()[len(x.hits())-1].header.Get("Authorization"); got != "" {
			t.Fatalf("%s forwarded with Authorization %q", host, got)
		}
	}
	rec := x.git(http.MethodGet, "/git/other.example.org/o/r.git/info/refs?service=git-upload-pack", "")
	if code, ec := errorCodeAndStatus(t, rec); code != http.StatusNotFound || ec != "broker.not_found" {
		t.Fatalf("other host = %d %q", code, ec)
	}
	// A push without a credential is refused even on an allowed host.
	rec = x.git(http.MethodPost, "/git/tpl.example.org/o/r.git/git-receive-pack", "")
	if code, ec := errorCodeAndStatus(t, rec); code != http.StatusForbidden || ec != "broker.push_not_allowed" {
		t.Fatalf("keyless push = %d %q", code, ec)
	}
	if len(x.hits()) != 2 {
		t.Fatalf("hits = %d, want 2", len(x.hits()))
	}
}

func TestGitBrokerRejectsOtherPaths(t *testing.T) {
	x := newBrokerEnv(t)
	x.addEntry(t, gitEntry("gh", "", brokerValue, true))
	base := "/git/" + brokerGitHost + "/o/r.git"
	for _, c := range []struct{ method, path string }{
		{http.MethodGet, base + "/HEAD"},
		{http.MethodGet, base + "/info/refs"},
		{http.MethodGet, base + "/info/refs?service=other"},
		{http.MethodGet, base + "/info/refs?service=git-upload-pack&service=git-receive-pack"},
		{http.MethodPost, base + "/info/refs?service=git-upload-pack"},
		{http.MethodGet, base + "/git-upload-pack"},
		{http.MethodDelete, base + "/git-upload-pack"},
		{http.MethodGet, "/git/" + brokerGitHost},
		{http.MethodPost, "/git/" + brokerGitHost + "/git-upload-pack"},
	} {
		rec := x.git(c.method, c.path, "")
		if code, ec := errorCodeAndStatus(t, rec); code != http.StatusNotFound || ec != "broker.not_found" {
			t.Fatalf("%s %s = %d %q", c.method, c.path, code, ec)
		}
	}
	if len(x.hits()) != 0 {
		t.Fatalf("hits = %+v", x.hits())
	}
}

func TestBrokerBadPaths(t *testing.T) {
	x := newBrokerEnv(t)
	x.addEntry(t, gitEntry("gh", "", brokerValue, true))
	x.addEntry(t, fmt.Sprintf(`{"name":"api","kind":"http","value":%q,"base_url":"https://%s/v1"}`, brokerAPIValue, brokerAPIHost))
	for _, p := range []string{
		"/git/" + brokerGitHost + "/o/../r.git/git-upload-pack",
		"/git/" + brokerGitHost + "/o/%2e%2e/r.git/git-upload-pack",
		"/git/" + brokerGitHost + "/o/%2E%2e/r.git/git-upload-pack",
		"/git/" + brokerGitHost + "/o/./r.git/git-upload-pack",
		"/git/" + brokerGitHost + "/o/r%5cx.git/git-upload-pack",
		"/git/" + brokerGitHost + "/o//r.git/git-upload-pack",
		"/git/" + brokerGitHost + "/o%2fr.git/git-upload-pack",
		"/git/" + brokerGitHost + "/o/r.git/git-upload-pack/",
		"/git/" + brokerGitHost + "%3a8443/o/r.git/git-upload-pack",
		"/git/" + brokerGitHost + "/o/r%00.git/git-upload-pack",
		"/broker/api/../admin",
		"/broker/api/%2e%2e/admin",
		"/broker/api/a//b",
		"/broker/api/a%5Cb",
		"/broker/api/a%0d%0ab",
	} {
		rec := x.git(http.MethodPost, p, "")
		if code, ec := errorCodeAndStatus(t, rec); code != http.StatusBadRequest || ec != "broker.bad_path" {
			t.Fatalf("%s = %d %q", p, code, ec)
		}
	}
	r := httptest.NewRequest(http.MethodPost, "/git/"+brokerGitHost+"/o/r.git/git-upload-pack", nil)
	r.URL.Path, r.URL.RawPath = "/git/"+brokerGitHost+`/o/r\x.git/git-upload-pack`, ""
	r.Header.Set("Authorization", "Bearer "+x.token)
	r.RemoteAddr = runAgentAddr + ":1"
	rec := httptest.NewRecorder()
	x.srv.ServeHTTP(rec, r)
	if code, ec := errorCodeAndStatus(t, rec); code != http.StatusBadRequest || ec != "broker.bad_path" {
		t.Fatalf("raw backslash = %d %q", code, ec)
	}
	if len(x.hits()) != 0 {
		t.Fatalf("a bad path reached the upstream: %+v", x.hits())
	}
}

func TestBrokerDoesNotFollowRedirect(t *testing.T) {
	x := newBrokerEnv(t)
	x.addEntry(t, gitEntry("gh", "", brokerValue, false))
	x.setHandler(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Location", "https://elsewhere.example.org/o/r.git/info/refs")
		w.WriteHeader(http.StatusFound)
	})
	rec := x.git(http.MethodGet, "/git/"+brokerGitHost+"/o/r.git/info/refs?service=git-upload-pack", "")
	if rec.Code != http.StatusFound || rec.Header().Get("Location") != "https://elsewhere.example.org/o/r.git/info/refs" {
		t.Fatalf("redirect = %d %v", rec.Code, rec.Header())
	}
	if len(x.hits()) != 1 {
		t.Fatalf("hits = %d, a redirect was followed", len(x.hits()))
	}
}

func TestHTTPBrokerInjectsHeaderAndStripsInbound(t *testing.T) {
	x := newBrokerEnv(t)
	id := x.addEntry(t, fmt.Sprintf(`{"name":"api","kind":"http","value":%q,"base_url":"https://%s/v1/"}`, brokerAPIValue, brokerAPIHost))
	x.addEntry(t, fmt.Sprintf(`{"name":"keyed","kind":"http","value":%q,"base_url":"https://%s","header_name":"X-Api-Key","header_prefix":""}`, brokerValue2, brokerAPIHost))
	x.addEntry(t, gitEntry("gitonly", "", brokerValue, false))

	r := httptest.NewRequest(http.MethodPost, "/broker/api/items/a%20b?x=1&y=2", strings.NewReader(`{"k":1}`))
	r.RemoteAddr = runAgentAddr + ":4711"
	r.Header.Set("Authorization", "Bearer "+x.token)
	r.Header.Set("Cookie", "portal=session")
	r.Header.Set("X-OP-Internal-User", "u")
	r.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	x.srv.ServeHTTP(rec, r)
	if rec.Code != http.StatusOK || rec.Body.String() != "upstream-ok" {
		t.Fatalf("broker = %d %s", rec.Code, rec.Body.String())
	}
	h := x.hits()[0]
	if h.header.Get("Authorization") != "Bearer "+brokerAPIValue || h.header.Get("Cookie") != "" || h.header.Get("X-Op-Internal-User") != "" {
		t.Fatalf("headers = %v", h.header)
	}
	if h.method != http.MethodPost || h.path != "/v1/items/a%20b" || h.rawQuery != "x=1&y=2" || h.body != `{"k":1}` || h.header.Get("Content-Type") != "application/json" {
		t.Fatalf("request = %+v", h)
	}
	if rows := x.rows(t, id); len(rows) != 1 || rows[0].Kind != routing.VaultAccessHTTP || rows[0].Outcome != "ok" {
		t.Fatalf("rows = %+v", rows)
	}

	// A custom header with no prefix; a forged header of that name is replaced.
	r = httptest.NewRequest(http.MethodGet, "/broker/keyed/ping", nil)
	r.RemoteAddr = runAgentAddr + ":4711"
	r.Header.Set("Authorization", "Bearer "+x.token)
	r.Header.Set("X-Api-Key", "forged")
	rec = httptest.NewRecorder()
	x.srv.ServeHTTP(rec, r)
	h = x.hits()[1]
	if rec.Code != http.StatusOK || h.header.Get("X-Api-Key") != brokerValue2 || h.header.Get("Authorization") != "" || h.path != "/ping" {
		t.Fatalf("keyed = %d %+v", rec.Code, h)
	}

	// Unknown names and names of another kind are one and the same 404.
	var want string
	for i, name := range []string{"ghost", "gitonly", "A", "a/b"} {
		rec := x.git(http.MethodGet, "/broker/"+name+"/x", "")
		code, ec := errorCodeAndStatus(t, rec)
		if code != http.StatusNotFound || ec != "broker.not_found" {
			t.Fatalf("%q = %d %q", name, code, ec)
		}
		if i == 0 {
			want = rec.Body.String()
		} else if rec.Body.String() != want {
			t.Fatalf("%q body differs: %s vs %s", name, rec.Body.String(), want)
		}
	}
	if len(x.hits()) != 2 {
		t.Fatalf("hits = %d", len(x.hits()))
	}
}

func TestBrokerLogsAccessWithoutValue(t *testing.T) {
	x := newBrokerEnv(t)
	gid := x.addEntry(t, gitEntry("gh", "", brokerValue, false))
	hid := x.addEntry(t, fmt.Sprintf(`{"name":"api","kind":"http","value":%q,"base_url":"https://%s"}`, brokerAPIValue, brokerAPIHost))
	x.git(http.MethodPost, "/git/"+brokerGitHost+"/o/r.git/git-upload-pack", "abc")
	x.git(http.MethodGet, "/broker/api/x", "")
	for id, kind := range map[string]string{gid: "git_fetch", hid: "http"} {
		rows := x.rows(t, id)
		if len(rows) != 1 || rows[0].Kind != kind || rows[0].Outcome != "ok" || rows[0].AgentSessionID != x.sess.ID || rows[0].UserID != "usr_owner" || rows[0].Bytes == 0 {
			t.Fatalf("rows of %s = %+v", kind, rows)
		}
		if dump := fmt.Sprintf("%+v", rows); strings.Contains(dump, brokerValue) || strings.Contains(dump, brokerAPIValue) {
			t.Fatalf("the log holds a value: %s", dump)
		}
		rec := doJSON(t, x.srv, x.owner, http.MethodGet, "/api/portal/me/vault/"+id+"/log", "")
		if rec.Code != http.StatusOK || strings.Contains(rec.Body.String(), brokerValue) || strings.Contains(rec.Body.String(), brokerAPIValue) {
			t.Fatalf("log endpoint = %d %s", rec.Code, rec.Body.String())
		}
	}
}

func TestBrokerRefusesPortalSession(t *testing.T) {
	x := newBrokerEnv(t)
	x.addEntry(t, gitEntry("gh", "", brokerValue, true))
	x.addEntry(t, fmt.Sprintf(`{"name":"api","kind":"http","value":%q,"base_url":"https://%s"}`, brokerAPIValue, brokerAPIHost))
	for _, p := range []string{"/git/" + brokerGitHost + "/o/r.git/git-upload-pack", "/broker/api/x"} {
		x.wantUnknownBearer(t, doJSON(t, x.srv, x.owner, http.MethodPost, p, ""), "portal session "+p)
		x.wantUnknownBearer(t, x.req(http.MethodPost, p, "own-secret", runAgentAddr, ""), "API token "+p)
		x.wantUnknownBearer(t, x.req(http.MethodPost, p, RunTokenUnknown, runAgentAddr, ""), "unknown run token "+p)
		x.wantUnknownBearer(t, x.req(http.MethodPost, p, "", runAgentAddr, ""), "no credential "+p)
		x.wantUnknownBearer(t, x.req(http.MethodPost, p, x.token, runOtherAddr, ""), "wrong address "+p)
		// A bad path does not get past authentication either.
		x.wantUnknownBearer(t, x.req(http.MethodPost, p+"/../x", "own-secret", runAgentAddr, ""), "bad path unauthenticated "+p)
	}
	if len(x.hits()) != 0 {
		t.Fatalf("hits = %+v", x.hits())
	}
}

// fakeResolver answers fixed names.
type fakeResolver map[string][]netip.Addr

func (f fakeResolver) LookupNetIP(_ context.Context, _, host string) ([]netip.Addr, error) {
	if a, ok := f[host]; ok {
		return a, nil
	}
	return nil, fmt.Errorf("no such host")
}

func TestBrokerRefusesPrivateTargetsUnlessEntryAllowsThem(t *testing.T) {
	loop := []netip.Addr{netip.MustParseAddr("127.0.0.1")}
	x := newBrokerEnv(t)
	id := x.addEntry(t, gitEntry("gh", "", brokerValue, false))
	// Production options: no loopback relaxation. The seam still redirects the
	// built URL to the loopback listener; a literal and two names that resolve
	// privately are all refused at dial time.
	x.srv.brokerTransform = func(o safefetch.Options) safefetch.Options { o.RootCAs = x.pool; return o }
	x.srv.brokerResolver = fakeResolver{"127.1": loop, "rebind.nip.io": loop, brokerGitHost: loop}
	check := func(what string) {
		t.Helper()
		rec := x.git(http.MethodGet, "/git/"+brokerGitHost+"/o/r.git/info/refs?service=git-upload-pack", "")
		if code, ec := errorCodeAndStatus(t, rec); code != http.StatusBadGateway || ec != "broker.upstream_error" {
			t.Fatalf("%s = %d %q %s", what, code, ec, rec.Body.String())
		}
		if strings.Contains(rec.Body.String(), "127.0.0.1") || strings.Contains(rec.Body.String(), brokerGitHost) {
			t.Fatalf("%s: the error names the target: %s", what, rec.Body.String())
		}
	}
	check("loopback literal")
	if len(x.hits()) != 0 {
		t.Fatalf("the upstream was reached: %+v", x.hits())
	}
	if rows := x.rows(t, id); len(rows) != 1 || rows[0].Outcome != "upstream_error" {
		t.Fatalf("rows = %+v", rows)
	}

	// Names that resolve to loopback: no URL rewrite, so the dialer resolves.
	x.srv.brokerRewriteURL = nil
	check("name resolving to loopback")
	for _, host := range []string{"127.1", "rebind.nip.io"} {
		rec := x.git(http.MethodGet, "/git/"+host+"/o/r.git/info/refs?service=git-upload-pack", "")
		// Not an entry host: refused as unknown before any dial.
		if rec.Code != http.StatusNotFound {
			t.Fatalf("%s without entry or repo host = %d", host, rec.Code)
		}
	}
	tpl, _ := x.srv.Routes.AgentTemplateByID(context.Background(), x.template.ID)
	tpl.RepoHosts = []string{"127.1", "rebind.nip.io"}
	if _, err := x.srv.Routes.UpdateAgentTemplate(context.Background(), tpl); err != nil {
		t.Fatal(err)
	}
	for _, host := range []string{"127.1", "rebind.nip.io"} {
		rec := x.git(http.MethodGet, "/git/"+host+"/o/r.git/info/refs?service=git-upload-pack", "")
		if code, ec := errorCodeAndStatus(t, rec); code != http.StatusBadGateway || ec != "broker.upstream_error" {
			t.Fatalf("%s = %d %q", host, code, ec)
		}
	}
	if len(x.hits()) != 0 {
		t.Fatalf("the upstream was reached: %+v", x.hits())
	}

	// The entry's allow_private_address opens loopback for that entry only.
	e, err := x.srv.Routes.VaultEntryByID(context.Background(), id)
	if err != nil {
		t.Fatal(err)
	}
	e.AllowPrivateAddress = true
	if _, err := x.srv.Routes.UpdateVaultEntry(context.Background(), e); err != nil {
		t.Fatal(err)
	}
	x.srv.brokerRewriteURL = func(u *url.URL) { u.Host = x.upstream.Listener.Addr().String() }
	rec := x.git(http.MethodGet, "/git/"+brokerGitHost+"/o/r.git/info/refs?service=git-upload-pack", "")
	if rec.Code != http.StatusOK || len(x.hits()) != 1 {
		t.Fatalf("allow_private_address = %d %s", rec.Code, rec.Body.String())
	}
	// ... but never the gateway's own listener addresses.
	x.srv.brokerDenyAddrs = []netip.Addr{netip.MustParseAddr("127.0.0.1")}
	check("own address")
}

func TestBrokerCapsBodies(t *testing.T) {
	x := newBrokerEnv(t)
	x.addEntry(t, gitEntry("gh", "", brokerValue, false))
	x.srv.brokerMaxBytes = 10
	rec := x.git(http.MethodPost, "/git/"+brokerGitHost+"/o/r.git/git-upload-pack", strings.Repeat("a", 11))
	if code, ec := errorCodeAndStatus(t, rec); code != http.StatusRequestEntityTooLarge || ec != "broker.too_large" {
		t.Fatalf("request = %d %q", code, ec)
	}
	if len(x.hits()) != 0 {
		t.Fatalf("an oversized request reached the upstream")
	}
	// A body of unknown length over the cap fails while streaming.
	r := httptest.NewRequest(http.MethodPost, "/git/"+brokerGitHost+"/o/r.git/git-upload-pack", io.NopCloser(strings.NewReader(strings.Repeat("a", 64))))
	r.ContentLength = -1
	r.Header.Set("Authorization", "Bearer "+x.token)
	r.RemoteAddr = runAgentAddr + ":1"
	rec = httptest.NewRecorder()
	x.srv.ServeHTTP(rec, r)
	if code, ec := errorCodeAndStatus(t, rec); code != http.StatusRequestEntityTooLarge || ec != "broker.too_large" {
		t.Fatalf("streamed request = %d %q", code, ec)
	}
	// A response that declares more than the cap.
	x.setHandler(func(w http.ResponseWriter, _ *http.Request) { _, _ = io.WriteString(w, strings.Repeat("b", 64)) })
	rec = x.git(http.MethodPost, "/git/"+brokerGitHost+"/o/r.git/git-upload-pack", "ok")
	if code, ec := errorCodeAndStatus(t, rec); code != http.StatusRequestEntityTooLarge || ec != "broker.too_large" {
		t.Fatalf("response = %d %q", code, ec)
	}
}
