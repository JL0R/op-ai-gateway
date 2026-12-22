// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

// Package safefetch is an HTTP client that reaches only public addresses. Outbound
// requests whose target an end user or a remote server influences (web fetch, image
// URL inputs, OAuth client-metadata documents) go through it: the dialer resolves the
// host once per hop, refuses the hop if any answer is not public, and connects to
// exactly the checked address, so a DNS answer that changes between check and
// connect cannot redirect the request. It is a leaf package (standard library only).
package safefetch

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"syscall"
	"time"
)

// Errors. ErrSchemeNotAllowed and ErrInvalidURL share their text on purpose.
var (
	ErrAddressNotPublic = errors.New("address_not_public")
	ErrTooManyRedirects = errors.New("too_many_redirects")
	ErrSchemeNotAllowed = errors.New("invalid_url")
	ErrInvalidURL       = errors.New("invalid_url")
	ErrTooLarge         = errors.New("too_large")
)

// Resolver resolves a host to addresses. net.DefaultResolver satisfies it.
type Resolver interface {
	LookupNetIP(ctx context.Context, network, host string) ([]netip.Addr, error)
}

// Options configures NewClient.
type Options struct {
	// Resolver defaults to net.DefaultResolver.
	Resolver Resolver
	// DenyAddrs are refused even though they are public (the gateway's own listeners).
	DenyAddrs []netip.Addr
	// Timeout bounds a whole request including redirects and the body read; 0 is none.
	Timeout time.Duration
	// MaxRedirects is the number of redirects followed; 0 follows none.
	MaxRedirects int
	// MaxBytes > 0 caps the response body: reads fail with ErrTooLarge. 0 means no
	// cap (callers that want truncation read with their own io.LimitReader).
	MaxBytes int64
	// UserAgent, when set, is sent on every request.
	UserAgent string
	// CheckURL runs on every request including the first hop; its error is wrapped.
	CheckURL func(*url.URL) error
	// AllowPrivate also permits the private ranges an operator's own services live
	// in (loopback, RFC 1918, CGNAT 100.64/10, unique-local IPv6). Link-local
	// (cloud metadata), multicast, reserved and unspecified addresses, and
	// DenyAddrs, stay refused. Set only for a target an administrator vouched for.
	AllowPrivate bool
	// RootCAs replaces the system roots for the TLS handshake (nil in production).
	RootCAs *x509.CertPool

	allowLoopback bool
}

// RelaxToLoopback is INTERNAL: it exists for package safefetchtest, which archtest
// forbids any production package to import. It returns o with the address rule
// relaxed to also permit loopback addresses and with RootCAs set.
func RelaxToLoopback(o Options, rootCAs *x509.CertPool) Options {
	o.allowLoopback = true
	o.RootCAs = rootCAs
	return o
}

func (o Options) checkAddr(a netip.Addr) error {
	if o.allowLoopback && a.Unmap().IsLoopback() {
		return nil
	}
	err := CheckAddr(a, o.DenyAddrs)
	if err != nil && o.AllowPrivate && allowedPrivate(a, o.DenyAddrs) {
		return nil
	}
	return err
}

// NewClient returns a client without cookie jar or proxy whose dialer connects only to
// checked public addresses.
func NewClient(o Options) *http.Client {
	resolver := o.Resolver
	if resolver == nil {
		resolver = net.DefaultResolver
	}
	d := &checkedDialer{
		o:        o,
		resolver: resolver,
		dialer:   &net.Dialer{Timeout: 30 * time.Second, Control: o.dialControl},
	}
	tr := &http.Transport{
		Proxy:                 nil,
		DisableKeepAlives:     true, // every hop dials, so every hop is checked
		TLSHandshakeTimeout:   15 * time.Second,
		ResponseHeaderTimeout: 0,
		TLSClientConfig:       &tls.Config{MinVersion: tls.VersionTLS12, RootCAs: o.RootCAs},
		DialContext:           d.DialContext,
	}
	return &http.Client{
		Transport: &checkedTransport{next: tr, o: o},
		Timeout:   o.Timeout,
		CheckRedirect: func(_ *http.Request, via []*http.Request) error {
			if len(via) > o.MaxRedirects {
				return ErrTooManyRedirects
			}
			return nil
		},
	}
}

// dialControl checks the address a connection is about to be made to, after
// resolution: the last line of defence against DNS rebinding.
func (o Options) dialControl(_, address string, _ syscall.RawConn) error {
	host, _, err := net.SplitHostPort(address)
	if err != nil {
		return ErrAddressNotPublic
	}
	a, err := netip.ParseAddr(host)
	if err != nil {
		return ErrAddressNotPublic
	}
	return o.checkAddr(a)
}

// checkedDialer resolves a host, refuses it unless every address it resolves
// to passes the address rule, and dials the first one.
type checkedDialer struct {
	o        Options
	resolver Resolver
	dialer   *net.Dialer
}

func (d *checkedDialer) DialContext(ctx context.Context, network, addr string) (net.Conn, error) {
	host, port, err := net.SplitHostPort(addr)
	if err != nil {
		return nil, err
	}
	ips, err := d.lookup(ctx, host)
	if err != nil {
		return nil, err
	}
	if len(ips) == 0 {
		return nil, fmt.Errorf("safefetch: no addresses for %q", host)
	}
	for _, ip := range ips {
		if err := d.o.checkAddr(ip); err != nil {
			return nil, err
		}
	}
	return d.dialer.DialContext(ctx, network, net.JoinHostPort(ips[0].Unmap().String(), port))
}

// lookup is the addresses of host: an IP literal is its own.
func (d *checkedDialer) lookup(ctx context.Context, host string) ([]netip.Addr, error) {
	if ip, err := netip.ParseAddr(host); err == nil {
		return []netip.Addr{ip}, nil
	}
	return d.resolver.LookupNetIP(ctx, "ip", host)
}

// checkedTransport runs the URL checks on every request, the first hop included.
type checkedTransport struct {
	next http.RoundTripper
	o    Options
}

func (c *checkedTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	if err := c.checkRequest(req.URL); err != nil {
		if req.Body != nil {
			_ = req.Body.Close()
		}
		return nil, err
	}
	if c.o.UserAgent != "" {
		req = req.Clone(req.Context())
		req.Header.Set("User-Agent", c.o.UserAgent)
	}
	resp, err := c.next.RoundTrip(req)
	if err != nil {
		return nil, err
	}
	if c.o.MaxBytes > 0 {
		resp.Body = &limitedBody{Reader: LimitBody(resp.Body, c.o.MaxBytes), Closer: resp.Body}
	}
	return resp, nil
}

func (c *checkedTransport) checkRequest(u *url.URL) error {
	if u == nil || u.Host == "" || u.Hostname() == "" {
		return ErrInvalidURL
	}
	if u.Scheme != "http" && u.Scheme != "https" {
		return ErrSchemeNotAllowed
	}
	if u.User != nil {
		return ErrInvalidURL
	}
	if c.o.CheckURL != nil {
		if err := c.o.CheckURL(u); err != nil {
			return fmt.Errorf("safefetch: url refused: %w", err)
		}
	}
	return nil
}

type limitedBody struct {
	io.Reader
	io.Closer
}

// LimitBody returns a reader that fails with ErrTooLarge once r yields more than limit bytes.
func LimitBody(r io.Reader, limit int64) io.Reader {
	return &limitReader{r: r, left: limit}
}

type limitReader struct {
	r    io.Reader
	left int64
	err  error
}

func (l *limitReader) Read(p []byte) (int, error) {
	if l.err != nil {
		return 0, l.err
	}
	if int64(len(p)) > l.left+1 {
		p = p[:l.left+1]
	}
	n, err := l.r.Read(p)
	if int64(n) > l.left {
		n = int(l.left)
		l.left = 0
		l.err = ErrTooLarge
		return n, ErrTooLarge
	}
	l.left -= int64(n)
	return n, err
}
