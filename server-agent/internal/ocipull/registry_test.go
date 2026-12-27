// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package ocipull

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
)

// regOpts configures the in-process registry of newTestRegistry.
type regOpts struct {
	// auth is "" (anonymous), "bearer" (token realm on a second host) or
	// "basic".
	auth       string
	user, pass string
	// redirect answers every blob GET with a 307 to a third host (a CDN).
	redirect bool
	// tokenTTL is the realm's expires_in (0 = absent).
	tokenTTL int
	// plain serves the registry, the realm and the CDN over plain http;
	// plainCDN only the CDN.
	plain, plainCDN bool
	// realmRedirect makes the token realm answer 307 to the CDN host,
	// which hands out the token.
	realmRedirect bool
	// realm, when set, is the realm URL of the Bearer challenge.
	realm string
	// cdnSameHost addresses the CDN of a redirect by tlsHost (another
	// port of the registry's host name), which net/http alone would hand
	// the Authorization header.
	cdnSameHost bool
	// gzipEncoded labels every blob answer Content-Encoding: gzip, as a
	// CDN with mislabelled objects does (the bytes are sent unchanged).
	gzipEncoded bool
}

const (
	testToken   = "tok-123"
	testService = "test-registry"
	testRepo    = "team/app"
)

// served is one manifest the registry answers: its media type (the
// Content-Type) and its exact bytes.
type served struct {
	mediaType string
	body      []byte
}

// testRegistry is an in-process OCI distribution registry over TLS, with an
// optional Bearer token realm and a blob CDN on two further hosts. Every
// host records the Authorization header of each request it sees.
type testRegistry struct {
	t    *testing.T
	opts regOpts

	srv, tokenSrv, cdn *httptest.Server

	mu           sync.Mutex
	manifests    map[string]served
	blobs        map[string][]byte
	blobGets     map[string]int
	manifestGets int
	tokenGets    int
	regAuth      []string
	tokenAuth    []string
	tokenScopes  []string
	cdnAuth      []string
	// blobGate, when set, holds every blob GET until it is closed.
	blobGate chan struct{}
	// holdDigest's body, when holdBody is set, stops after its first half
	// until holdBody is closed.
	holdDigest string
	holdBody   chan struct{}
}

func newTestRegistry(t *testing.T, o regOpts) *testRegistry {
	t.Helper()
	r := &testRegistry{
		t: t, opts: o,
		manifests: map[string]served{},
		blobs:     map[string][]byte{},
		blobGets:  map[string]int{},
	}
	start := func(plain bool, h http.HandlerFunc) *httptest.Server {
		if plain {
			return httptest.NewServer(h)
		}
		return httptest.NewTLSServer(h)
	}
	r.tokenSrv = start(o.plain, r.serveToken)
	r.cdn = start(o.plain || o.plainCDN, r.serveCDN)
	r.srv = start(o.plain, r.serveRegistry)
	t.Cleanup(func() {
		r.mu.Lock()
		if r.blobGate != nil {
			select {
			case <-r.blobGate:
			default:
				close(r.blobGate)
			}
		}
		r.mu.Unlock()
		r.srv.Close()
		r.cdn.Close()
		r.tokenSrv.Close()
	})
	return r
}

// tlsHost is the name a TLS registry goes by: not a loopback name (so the
// puller speaks https to it), covered by the httptest certificate
// (*.example.com), and dialled to the loopback listener by client().
const tlsHost = "registry.example.com"

// host is the registry's host:port, the registry part of a reference: the
// loopback address of a plain registry, tlsHost with the port otherwise.
func (r *testRegistry) host() string {
	addr := r.srv.Listener.Addr().String()
	if r.opts.plain {
		return addr
	}
	_, port, _ := net.SplitHostPort(addr)
	return tlsHost + ":" + port
}

// client trusts the httptest certificate and dials tlsHost:<port> to the
// loopback listener of that port; other hosts are dialled as they are.
func (r *testRegistry) client() *http.Client {
	c := r.srv.Client()
	if r.opts.plain {
		return c
	}
	tr := c.Transport.(*http.Transport).Clone()
	var d net.Dialer
	tr.DialContext = func(ctx context.Context, network, a string) (net.Conn, error) {
		if h, port, err := net.SplitHostPort(a); err == nil && h == tlsHost {
			a = net.JoinHostPort("127.0.0.1", port)
		}
		return d.DialContext(ctx, network, a)
	}
	return &http.Client{Transport: tr}
}

// ref is the digest-pinned reference of testRepo at d.
func (r *testRegistry) ref(d string) string { return r.host() + "/" + testRepo + "@" + d }

// puller builds a Puller with client() (all httptest TLS servers share one
// certificate), on linux/amd64 unless o says otherwise.
func (r *testRegistry) puller(o Options) *Puller {
	if o.Dir == "" {
		o.Dir = r.t.TempDir()
	}
	if o.Client == nil {
		o.Client = r.client()
	}
	if o.OS == "" {
		o.OS = "linux"
	}
	if o.Arch == "" {
		o.Arch = "amd64"
	}
	return New(o)
}

func (r *testRegistry) authorized(req *http.Request) bool {
	switch r.opts.auth {
	case "bearer":
		return req.Header.Get("Authorization") == "Bearer "+testToken
	case "basic":
		u, p, ok := req.BasicAuth()
		return ok && u == r.opts.user && p == r.opts.pass
	default:
		return true
	}
}

func (r *testRegistry) serveRegistry(w http.ResponseWriter, req *http.Request) {
	r.mu.Lock()
	r.regAuth = append(r.regAuth, req.Header.Get("Authorization"))
	r.mu.Unlock()
	if !r.authorized(req) {
		switch r.opts.auth {
		case "bearer":
			realm := r.tokenSrv.URL + "/token"
			if r.opts.realm != "" {
				realm = r.opts.realm
			}
			w.Header().Set("WWW-Authenticate", fmt.Sprintf(`Bearer realm=%q,service=%q,scope="repository:%s:pull"`, realm, testService, testRepo))
		case "basic":
			w.Header().Set("WWW-Authenticate", `Basic realm="test"`)
		}
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return
	}
	path := strings.TrimPrefix(req.URL.Path, "/v2/"+testRepo+"/")
	if d, ok := strings.CutPrefix(path, "manifests/"); ok {
		r.mu.Lock()
		r.manifestGets++
		m, found := r.manifests[d]
		r.mu.Unlock()
		if !found {
			http.NotFound(w, req)
			return
		}
		w.Header().Set("Content-Type", m.mediaType)
		_, _ = w.Write(m.body)
		return
	}
	if d, ok := strings.CutPrefix(path, "blobs/"); ok {
		r.mu.Lock()
		r.blobGets[d]++
		gate := r.blobGate
		r.mu.Unlock()
		if gate != nil {
			<-gate
		}
		if r.opts.redirect {
			http.Redirect(w, req, r.cdnURL()+"/b/"+d, http.StatusTemporaryRedirect)
			return
		}
		r.writeBlob(w, req, d)
		return
	}
	http.NotFound(w, req)
}

// cdnURL is the base URL blob redirects go to.
func (r *testRegistry) cdnURL() string {
	if !r.opts.cdnSameHost {
		return r.cdn.URL
	}
	_, port, _ := net.SplitHostPort(r.cdn.Listener.Addr().String())
	return "https://" + net.JoinHostPort(tlsHost, port)
}

func (r *testRegistry) writeBlob(w http.ResponseWriter, req *http.Request, d string) {
	r.mu.Lock()
	b, found := r.blobs[d]
	r.mu.Unlock()
	if !found {
		http.NotFound(w, req)
		return
	}
	w.Header().Set("Content-Type", "application/octet-stream")
	if r.opts.gzipEncoded {
		w.Header().Set("Content-Encoding", "gzip")
	}
	r.mu.Lock()
	hold := r.holdBody
	if d != r.holdDigest {
		hold = nil
	}
	r.mu.Unlock()
	if hold != nil {
		_, _ = w.Write(b[:len(b)/2])
		w.(http.Flusher).Flush()
		<-hold
		b = b[len(b)/2:]
	}
	_, _ = w.Write(b)
}

func (r *testRegistry) serveToken(w http.ResponseWriter, req *http.Request) {
	r.mu.Lock()
	r.tokenGets++
	r.tokenAuth = append(r.tokenAuth, req.Header.Get("Authorization"))
	r.tokenScopes = append(r.tokenScopes, req.URL.Query().Get("scope"))
	r.mu.Unlock()
	if r.opts.realmRedirect {
		http.Redirect(w, req, r.cdn.URL+"/token?"+req.URL.RawQuery, http.StatusTemporaryRedirect)
		return
	}
	r.writeToken(w, req)
}

// writeToken answers a token request: the credential must match when the
// registry has one.
func (r *testRegistry) writeToken(w http.ResponseWriter, req *http.Request) {
	if r.opts.user != "" {
		u, p, ok := req.BasicAuth()
		if !ok || u != r.opts.user || p != r.opts.pass {
			http.Error(w, "denied", http.StatusUnauthorized)
			return
		}
	}
	w.Header().Set("Content-Type", "application/json")
	doc := map[string]any{"token": testToken}
	if r.opts.tokenTTL > 0 {
		doc["expires_in"] = r.opts.tokenTTL
	}
	_ = json.NewEncoder(w).Encode(doc)
}

func (r *testRegistry) serveCDN(w http.ResponseWriter, req *http.Request) {
	r.mu.Lock()
	r.cdnAuth = append(r.cdnAuth, req.Header.Get("Authorization"))
	r.mu.Unlock()
	if req.URL.Path == "/token" {
		// The redirected realm: the credential never arrives here, so the
		// token is handed out without one.
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"token": testToken})
		return
	}
	r.writeBlob(w, req, strings.TrimPrefix(req.URL.Path, "/b/"))
}

func digestOf(b []byte) string {
	sum := sha256.Sum256(b)
	return "sha256:" + hex.EncodeToString(sum[:])
}

// addBlob stores b and returns its digest.
func (r *testRegistry) addBlob(b []byte) string {
	d := digestOf(b)
	r.mu.Lock()
	r.blobs[d] = b
	r.mu.Unlock()
	return d
}

// tamperBlob serves b under digest d (no longer the digest of what is served).
func (r *testRegistry) tamperBlob(d string, b []byte) {
	r.mu.Lock()
	r.blobs[d] = b
	r.mu.Unlock()
}

// addManifest stores v (marshalled) under media type mt and returns its digest.
func (r *testRegistry) addManifest(mt string, v any) string {
	body, err := json.Marshal(v)
	if err != nil {
		r.t.Fatal(err)
	}
	d := digestOf(body)
	r.mu.Lock()
	r.manifests[d] = served{mediaType: mt, body: body}
	r.mu.Unlock()
	return d
}

// tamperManifest serves body under digest d.
func (r *testRegistry) tamperManifest(d string, body []byte) {
	r.mu.Lock()
	m := r.manifests[d]
	m.body = body
	r.manifests[d] = m
	r.mu.Unlock()
}

func desc(mt string, b []byte) map[string]any {
	return map[string]any{"mediaType": mt, "digest": digestOf(b), "size": len(b)}
}

// testImage is an image the registry serves: its manifest digest, its
// config digest and its layers.
type testImage struct {
	digest, configDigest string
	layers               []Layer
}

// addImage stores the config and the layers as blobs and a manifest of
// media type manifestMT that lists them, all layers of media type layerMT.
func (r *testRegistry) addImage(manifestMT, configMT, layerMT string, cfg []byte, layers ...[]byte) testImage {
	img := testImage{configDigest: r.addBlob(cfg)}
	ls := make([]map[string]any, 0, len(layers))
	for _, l := range layers {
		d := r.addBlob(l)
		img.layers = append(img.layers, Layer{Digest: d, MediaType: layerMT, Size: int64(len(l))})
		ls = append(ls, desc(layerMT, l))
	}
	img.digest = r.addManifest(manifestMT, map[string]any{
		"schemaVersion": 2,
		"mediaType":     manifestMT,
		"config":        desc(configMT, cfg),
		"layers":        ls,
	})
	return img
}

// addOCIImage is addImage with OCI media types and gzip layers.
func (r *testRegistry) addOCIImage(cfg []byte, layers ...[]byte) testImage {
	return r.addImage(MediaTypeOCIManifest, MediaTypeOCIConfig, MediaTypeOCILayerGzip, cfg, layers...)
}

// indexEntry is one manifest of an index with its platform.
type indexEntry struct {
	img               testImage
	mediaType         string
	os, arch, variant string
	attestation       bool
}

// addIndex stores an index of media type mt over entries.
func (r *testRegistry) addIndex(mt string, entries ...indexEntry) string {
	ms := make([]map[string]any, 0, len(entries))
	for _, e := range entries {
		r.mu.Lock()
		body := r.manifests[e.img.digest].body
		r.mu.Unlock()
		emt := e.mediaType
		if emt == "" {
			emt = MediaTypeOCIManifest
		}
		pl := map[string]any{"os": e.os, "architecture": e.arch}
		if e.variant != "" {
			pl["variant"] = e.variant
		}
		m := map[string]any{"mediaType": emt, "digest": digestOf(body), "size": len(body), "platform": pl}
		if e.attestation {
			m["annotations"] = map[string]string{"vnd.docker.reference.type": "attestation-manifest"}
		}
		ms = append(ms, m)
	}
	return r.addManifest(mt, map[string]any{"schemaVersion": 2, "mediaType": mt, "manifests": ms})
}

// totalBlobGets is the number of blob GETs the registry served.
func (r *testRegistry) totalBlobGets() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	n := 0
	for _, c := range r.blobGets {
		n += c
	}
	return n
}

func (r *testRegistry) snapshot() (regAuth, tokenAuth, cdnAuth []string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]string(nil), r.regAuth...), append([]string(nil), r.tokenAuth...), append([]string(nil), r.cdnAuth...)
}
