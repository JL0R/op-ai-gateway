// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package gateway

import (
	"context"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"net/http"
	"op-ai-gateway/internal/areas"
	"op-ai-gateway/internal/portal"
	"op-ai-gateway/internal/store"
	"slices"
	"sync"
	"time"
)

// listenerTransports is the transport cache shared by every client of the
// storage agents' listeners: the upload relay, the container router proxy
// and the file area client. TLS transports are cached per (server name,
// CA-bundle digest) -- a rotated bundle gets a fresh transport -- and
// bounded; each verifies the listener's certificate for the server name
// against the system roots plus the gateway's CA bundle. Plaintext (mesh or
// loopback only, decided by the portal) shares one transport. No transport
// ever reads a proxy from the environment: listeners are reached directly.
type listenerTransports struct {
	caBundle func(context.Context) (string, error)
	// base builds a transport without TLS settings (baseStorageTransport).
	base func() *http.Transport

	mu         sync.Mutex
	transports map[storageTransportKey]*http.Transport
	order      []storageTransportKey
	plain      *http.Transport
}

type storageTransportKey struct {
	serverName string
	bundle     [sha256.Size]byte
}

func newListenerTransports(caBundle func(context.Context) (string, error), base func() *http.Transport) listenerTransports {
	return listenerTransports{caBundle: caBundle, base: base, transports: map[storageTransportKey]*http.Transport{}}
}

// internalCABundle reads the gateway CA bundle ("" when there is no internal
// CA, so the listener's leaf must chain to a system root).
func (c *listenerTransports) internalCABundle(ctx context.Context) (string, error) {
	if c.caBundle == nil {
		return "", nil
	}
	b, err := c.caBundle(ctx)
	switch {
	case err == nil:
		return b, nil
	case errors.Is(err, portal.ErrCertificateNotFound):
		// No internal CA: the listener's leaf must chain to a system root.
		return "", nil
	default:
		return "", fmt.Errorf("read the gateway CA bundle: %w", err)
	}
}

// newStorageTLSTransport builds a transport from base that verifies the
// listener's leaf for serverName against the system roots plus the internal
// CA bundle.
func newStorageTLSTransport(base func() *http.Transport, serverName, bundle string) *http.Transport {
	roots, err := x509.SystemCertPool()
	if err != nil || roots == nil {
		roots = x509.NewCertPool()
	}
	if bundle != "" {
		roots.AppendCertsFromPEM([]byte(bundle))
	}
	tr := base()
	tr.TLSClientConfig = &tls.Config{ServerName: serverName, RootCAs: roots, MinVersion: tls.VersionTLS12}
	return tr
}

// evictOldestTransportLocked drops the least recently used transport once the
// cache is full. The caller holds c.mu.
func (c *listenerTransports) evictOldestTransportLocked() {
	if len(c.order) < storageListenerMaxTransports {
		return
	}
	oldest := c.order[0]
	c.order = c.order[1:]
	if old, ok := c.transports[oldest]; ok {
		old.CloseIdleConnections()
		delete(c.transports, oldest)
	}
}

// transport returns the transport for t.
func (c *listenerTransports) transport(ctx context.Context, t portal.StorageListenerTarget) (*http.Transport, error) {
	if !t.TLS {
		c.mu.Lock()
		defer c.mu.Unlock()
		if c.plain == nil {
			c.plain = c.base()
		}
		return c.plain, nil
	}
	if t.ServerName == "" {
		return nil, errStorageAgentUnreachable
	}
	bundle, err := c.internalCABundle(ctx)
	if err != nil {
		return nil, err
	}
	key := storageTransportKey{serverName: t.ServerName, bundle: sha256.Sum256([]byte(bundle))}
	c.mu.Lock()
	defer c.mu.Unlock()
	if tr, ok := c.transports[key]; ok {
		// Least recently used order: a hit moves the key to the back.
		if i := slices.Index(c.order, key); i >= 0 {
			c.order = append(slices.Delete(c.order, i, i+1), key)
		}
		return tr, nil
	}
	tr := newStorageTLSTransport(c.base, t.ServerName, bundle)
	c.evictOldestTransportLocked()
	c.transports[key] = tr
	c.order = append(c.order, key)
	return tr, nil
}

// areaHTTPClient is the HTTP client of the file area client for target t:
// the storage listener's transports and trust model, but no cap on the
// answer and no overall timeout, because a subscription is a long-lived
// response and a checkpoint may be large. The listener must start its
// answer within the transport's 2-minute response-header timeout; the area
// client itself cuts a request that stops making progress. Redirects are
// not followed.
func (s *Server) areaHTTPClient(t areas.Target) *http.Client {
	return &http.Client{
		Transport: &areaRoundTripper{
			transports: &s.storageListenerClient().listenerTransports,
			target:     portal.StorageListenerTarget{BaseURL: t.BaseURL, ServerName: t.ServerName, TLS: t.TLS},
		},
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
}

// areaRoundTripper picks the cached transport for its target per request,
// so a rotated CA bundle takes effect without a new client.
type areaRoundTripper struct {
	transports *listenerTransports
	target     portal.StorageListenerTarget
}

func (rt *areaRoundTripper) RoundTrip(req *http.Request) (*http.Response, error) {
	tr, err := rt.transports.transport(req.Context(), rt.target)
	if err != nil {
		if req.Body != nil {
			_ = req.Body.Close()
		}
		return nil, err
	}
	return tr.RoundTrip(req)
}

// areasAccess turns the portal's resolution of an area into the area
// client's, writable as the resolver decided for this call.
func areasAccess(a portal.AreaAccess, writable, system bool) areas.Access {
	return areas.Access{
		AreaID: a.Area.ID,
		Keys:   a.Keys,
		Target: areas.Target{
			BaseURL: a.Target.BaseURL, ServerName: a.Target.ServerName,
			Secret: a.Target.Secret, TLS: a.Target.TLS,
		},
		Writable:  writable,
		Exclusive: a.Area.Mode == portal.AreaModeExclusive,
		System:    system,
	}
}

type areaCallerKey struct{}

// withAreaCaller returns ctx carrying who the area operations under it run
// as. The area client resolves every operation for this caller.
func withAreaCaller(ctx context.Context, c portal.AreaCaller) context.Context {
	return context.WithValue(ctx, areaCallerKey{}, c)
}

// resolveArea is the area client's resolver. It runs on every area
// operation and resolves for the caller in ctx; a ctx without one (or with
// the zero caller) fails closed with files.not_found before the portal is
// asked. The portal's refusal is files.not_found too.
func (s *Server) resolveArea(ctx context.Context, areaID string) (areas.Access, error) {
	caller, ok := ctx.Value(areaCallerKey{}).(portal.AreaCaller)
	if !ok || (!caller.System && caller.UserID == "") {
		return areas.Access{}, areas.ErrNotFound
	}
	a, writable, err := s.Portal.AreaAccessFor(ctx, caller, areaID)
	if errors.Is(err, portal.ErrFilesNotFound) {
		return areas.Access{}, areas.ErrNotFound
	}
	if err != nil {
		return areas.Access{}, err
	}
	return areasAccess(a, writable, caller.System), nil
}

// CompactFileArea compacts one area as the system with its retention r; the
// files loop calls it.
func (s *Server) CompactFileArea(ctx context.Context, areaID string, now time.Time, r areas.Retention) (areas.CompactResult, error) {
	if s.Areas == nil {
		return areas.CompactResult{}, areas.ErrUnavailable
	}
	ctx = withAreaCaller(ctx, portal.AreaCaller{System: true})
	return s.Areas.Compact(ctx, areaID, now, r)
}

// FileAreaRetention is the area client's retention of an area: its own bands
// (file_areas.retention_*_seconds) with the defaults filled in.
func FileAreaRetention(a store.FileArea) areas.Retention {
	all, hourly, daily := portal.FileAreaRetentionOf(a).Effective()
	return areas.Retention{
		All: time.Duration(all) * time.Second, Hourly: time.Duration(hourly) * time.Second, Daily: time.Duration(daily) * time.Second,
	}
}

// PurgeFileArea removes a soft-deleted area and all its data from its
// storage server; the files loop's sweep purges with it. Purge takes the
// access directly and never resolves a caller, so none is put on ctx.
func (s *Server) PurgeFileArea(ctx context.Context, a portal.AreaAccess) error {
	if s.Areas == nil {
		return areas.ErrUnavailable
	}
	return s.Areas.Purge(ctx, areasAccess(a, true, true))
}
