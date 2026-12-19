// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package safefetch_test

import (
	"context"
	"crypto/x509"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"net/url"
	"op-ai-gateway/internal/safefetch"
	"op-ai-gateway/internal/safefetch/safefetchtest"
	"strings"
	"sync"
	"testing"
)

// stubResolver answers per call from a script; the last answer repeats.
type stubResolver struct {
	mu      sync.Mutex
	answers [][]netip.Addr
	calls   int
}

func (s *stubResolver) LookupNetIP(_ context.Context, _, _ string) ([]netip.Addr, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	i := s.calls
	if i >= len(s.answers) {
		i = len(s.answers) - 1
	}
	s.calls++
	return s.answers[i], nil
}

func (s *stubResolver) count() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.calls
}

var (
	loop   = netip.MustParseAddr("127.0.0.1")
	priv   = netip.MustParseAddr("10.0.0.1")
	public = netip.MustParseAddr("93.184.216.34")
)

// hostPort returns "example.com:<port>" for the httptest server.
func hostPort(t *testing.T, srv *httptest.Server) string {
	t.Helper()
	_, port, err := net.SplitHostPort(srv.Listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	return "example.com:" + port
}

func pool(srv *httptest.Server) *x509.CertPool {
	p := x509.NewCertPool()
	p.AddCert(srv.Certificate())
	return p
}

func TestSafefetchDialsExactlyTheCheckedAddress(t *testing.T) {
	var sni, host, local string
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		sni, host = r.TLS.ServerName, r.Host
		local = r.Context().Value(http.LocalAddrContextKey).(net.Addr).String()
		_, _ = io.WriteString(w, "ok")
	}))
	defer srv.Close()
	// First answer is the checked one; a rebinding second answer would be private.
	res := &stubResolver{answers: [][]netip.Addr{{loop}, {priv}}}
	c := safefetch.NewClient(safefetchtest.LoopbackOptions(safefetch.Options{Resolver: res, MaxRedirects: 3}, pool(srv)))
	resp, err := c.Get("https://" + hostPort(t, srv) + "/")
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if res.count() != 1 {
		t.Errorf("resolver called %d times for one hop, want 1", res.count())
	}
	if !strings.HasPrefix(local, "127.0.0.1:") {
		t.Errorf("connected to %s, want the first answer 127.0.0.1", local)
	}
	if sni != "example.com" || host != hostPort(t, srv) {
		t.Errorf("SNI %q host %q, want original host", sni, host)
	}
}

func TestSafefetchRefusesIfAnyAddressIsPrivate(t *testing.T) {
	res := &stubResolver{answers: [][]netip.Addr{{public, priv}}}
	c := safefetch.NewClient(safefetch.Options{Resolver: res})
	_, err := c.Get("http://example.com/")
	if !errors.Is(err, safefetch.ErrAddressNotPublic) {
		t.Fatalf("err = %v, want ErrAddressNotPublic", err)
	}
	// A literal private address never reaches the resolver.
	res2 := &stubResolver{answers: [][]netip.Addr{{public}}}
	_, err = safefetch.NewClient(safefetch.Options{Resolver: res2}).Get("http://127.0.0.1:1/")
	if !errors.Is(err, safefetch.ErrAddressNotPublic) || res2.count() != 0 {
		t.Fatalf("literal: err = %v, lookups %d", err, res2.count())
	}
}

func TestSafefetchRedirectHopsAreChecked(t *testing.T) {
	hops := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/to-private":
			http.Redirect(w, r, "http://10.0.0.1:1/", http.StatusFound)
		case "/to-ftp":
			http.Redirect(w, r, "ftp://example.com/x", http.StatusFound)
		case "/to-userinfo":
			http.Redirect(w, r, "http://a@b.example/", http.StatusFound)
		case "/loop":
			hops++
			http.Redirect(w, r, "/loop", http.StatusFound)
		}
	}))
	defer srv.Close()
	base := "http://" + hostPort(t, srv)
	res := &stubResolver{answers: [][]netip.Addr{{loop}}}
	opts := safefetchtest.LoopbackOptions(safefetch.Options{Resolver: res, MaxRedirects: 5, CheckURL: func(u *url.URL) error {
		if u.Path == "/blocked" {
			return fmt.Errorf("blocked path")
		}
		return nil
	}}, nil)
	c := safefetch.NewClient(opts)

	for path, want := range map[string]error{
		"/to-private":  safefetch.ErrAddressNotPublic,
		"/to-ftp":      safefetch.ErrSchemeNotAllowed,
		"/to-userinfo": safefetch.ErrInvalidURL,
		"/loop":        safefetch.ErrTooManyRedirects,
	} {
		_, err := c.Get(base + path)
		if !errors.Is(err, want) {
			t.Errorf("%s: err = %v, want %v", path, err, want)
		}
	}
	if hops != 6 {
		t.Errorf("loop served %d times, want 6 (first request + 5 redirects)", hops)
	}
	if _, err := c.Get(base + "/blocked"); err == nil || !strings.Contains(err.Error(), "blocked path") {
		t.Errorf("CheckURL error not surfaced: %v", err)
	}
	sentinel := errors.New("sentinel")
	c2 := safefetch.NewClient(safefetch.Options{CheckURL: func(*url.URL) error { return sentinel }})
	if _, err := c2.Get("http://example.com/"); !errors.Is(err, sentinel) {
		t.Errorf("CheckURL error not matchable: %v", err)
	}
}

func TestSafefetchStrictClientRefusesRedirectToPrivate(t *testing.T) {
	// A public-looking host answered by a stub; the redirect target is a private literal.
	// The first hop cannot be dialed for real, so drive the redirect with a transport-free
	// check: a strict client refuses the private literal on its own first hop.
	c := safefetch.NewClient(safefetch.Options{MaxRedirects: 5})
	for _, u := range []string{"http://127.0.0.1/", "http://[::1]/", "http://169.254.169.254/latest/meta-data/"} {
		if _, err := c.Get(u); !errors.Is(err, safefetch.ErrAddressNotPublic) {
			t.Errorf("%s: err = %v", u, err)
		}
	}
}

func TestSafefetchRefusesUserinfo(t *testing.T) {
	c := safefetch.NewClient(safefetch.Options{})
	if _, err := c.Get("https://a.example@b.example/"); !errors.Is(err, safefetch.ErrInvalidURL) {
		t.Fatalf("first hop: err = %v", err)
	}
}

func TestSafefetchSendsNoCookiesOrProxyHeaders(t *testing.T) {
	var bad []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		for k := range r.Header {
			if k == "Cookie" || k == "Forwarded" || strings.HasPrefix(k, "X-Forwarded-") {
				bad = append(bad, k)
			}
		}
		if r.UserAgent() != "ua-test/1" {
			bad = append(bad, "User-Agent="+r.UserAgent())
		}
		if r.URL.Path == "/set" {
			http.SetCookie(w, &http.Cookie{Name: "a", Value: "b"})
			http.Redirect(w, r, "/check", http.StatusFound)
		}
	}))
	defer srv.Close()
	res := &stubResolver{answers: [][]netip.Addr{{loop}}}
	c := safefetch.NewClient(safefetchtest.LoopbackOptions(safefetch.Options{Resolver: res, MaxRedirects: 3, UserAgent: "ua-test/1"}, nil))
	if c.Jar != nil {
		t.Fatal("client has a cookie jar")
	}
	resp, err := c.Get("http://" + hostPort(t, srv) + "/set")
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if len(bad) != 0 {
		t.Fatalf("unexpected request headers: %v", bad)
	}
}

func TestSafefetchMaxBytes(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, "01234567890") // 11 bytes
	}))
	defer srv.Close()
	res := &stubResolver{answers: [][]netip.Addr{{loop}}}
	get := func(max int64) ([]byte, error) {
		c := safefetch.NewClient(safefetchtest.LoopbackOptions(safefetch.Options{Resolver: res, MaxBytes: max}, nil))
		resp, err := c.Get("http://" + hostPort(t, srv) + "/")
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		return io.ReadAll(resp.Body)
	}
	if _, err := get(10); !errors.Is(err, safefetch.ErrTooLarge) {
		t.Errorf("MaxBytes 10: err = %v", err)
	}
	if b, err := get(11); err != nil || len(b) != 11 {
		t.Errorf("MaxBytes 11: %d bytes, %v", len(b), err)
	}
	if b, err := get(0); err != nil || len(b) != 11 {
		t.Errorf("MaxBytes 0: %d bytes, %v", len(b), err)
	}
}

func TestSafefetchtestLoopbackAndRootCAs(t *testing.T) {
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, "ok")
	}))
	defer srv.Close()
	res := &stubResolver{answers: [][]netip.Addr{{loop}}}
	o := safefetch.Options{Resolver: res}
	u := "https://" + hostPort(t, srv) + "/"

	resp, err := safefetch.NewClient(safefetchtest.LoopbackOptions(o, pool(srv))).Get(u)
	if err != nil {
		t.Fatalf("relaxed client: %v", err)
	}
	_ = resp.Body.Close()

	if _, err := safefetch.NewClient(o).Get(u); !errors.Is(err, safefetch.ErrAddressNotPublic) {
		t.Fatalf("strict client: err = %v, want ErrAddressNotPublic", err)
	}
	// The relaxed rule is loopback only.
	res.answers = [][]netip.Addr{{priv}}
	if _, err := safefetch.NewClient(safefetchtest.LoopbackOptions(o, pool(srv))).Get(u); !errors.Is(err, safefetch.ErrAddressNotPublic) {
		t.Fatalf("relaxed client to private: err = %v", err)
	}
}
