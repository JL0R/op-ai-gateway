// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package gateway

import (
	"bytes"
	"context"
	"encoding/pem"
	"io"
	"net/http"
	"net/http/httptest"
	"op-ai-gateway/internal/areacrypt"
	"op-ai-gateway/internal/areas"
	"op-ai-gateway/internal/portal"
	"op-ai-gateway/internal/store"
	"testing"
	"time"
)

// TestAreaHTTPClientUsesListenerTransports pins the area client's HTTP
// client: the storage listener's cached TLS transport (verified for the
// server name against the gateway CA bundle), no overall timeout, no cap on
// the answer, and no redirects.
func TestAreaHTTPClientUsesListenerTransports(t *testing.T) {
	big := bytes.Repeat([]byte("x"), 3<<20)
	mux := http.NewServeMux()
	mux.HandleFunc("GET /v1/areas/far_x/checkpoints/latest", func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write(big)
	})
	mux.HandleFunc("GET /moved", func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "/v1/areas/far_x/checkpoints/latest", http.StatusFound)
	})
	ts := httptest.NewTLSServer(mux)
	t.Cleanup(ts.Close)
	ca := string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: ts.Certificate().Raw}))

	s := &Server{}
	s.storageListener = newStorageListenerClient(func(context.Context) (string, error) { return ca, nil })
	hc := s.areaHTTPClient(areas.Target{BaseURL: ts.URL, ServerName: "example.com", Secret: "k", TLS: true})
	if hc.Timeout != 0 {
		t.Fatalf("area client timeout = %v, want none", hc.Timeout)
	}
	resp, err := hc.Get(ts.URL + "/v1/areas/far_x/checkpoints/latest")
	if err != nil {
		t.Fatal(err)
	}
	got, err := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if err != nil || !bytes.Equal(got, big) {
		t.Fatalf("read %d bytes (%v), want the whole %d-byte answer", len(got), err, len(big))
	}
	relay, err := s.storageListener.transport(context.Background(), portal.StorageListenerTarget{ServerName: "example.com", TLS: true})
	if err != nil {
		t.Fatal(err)
	}
	if len(s.storageListener.transports) != 1 || s.storageListener.transports[s.storageListener.order[0]] != relay {
		t.Fatal("the area client did not share the upload relay's cached transport")
	}

	resp, err = hc.Get(ts.URL + "/moved")
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusFound {
		t.Fatalf("redirect answered %d, want the 302 itself", resp.StatusCode)
	}

	other := s.areaHTTPClient(areas.Target{BaseURL: ts.URL, ServerName: "other.example", TLS: true})
	if resp, err := other.Get(ts.URL + "/v1/areas/far_x/checkpoints/latest"); err == nil {
		_ = resp.Body.Close()
		t.Fatal("a certificate that does not match the server name was accepted")
	}
}

// areaCallerPortal records the callers the area resolver asks the portal
// about; every other portal.API method is left nil.
type areaCallerPortal struct {
	portal.API
	callers  []portal.AreaCaller
	writable bool
	mode     string
	err      error
}

func (p *areaCallerPortal) AreaAccessFor(_ context.Context, c portal.AreaCaller, areaID string) (portal.AreaAccess, bool, error) {
	p.callers = append(p.callers, c)
	if p.err != nil {
		return portal.AreaAccess{}, false, p.err
	}
	keys, err := areacrypt.Derive(areaID, bytes.Repeat([]byte{1}, 32))
	if err != nil {
		return portal.AreaAccess{}, false, err
	}
	return portal.AreaAccess{
		Area: store.FileArea{ID: areaID, Mode: p.mode}, Keys: keys,
		Target: portal.StorageListenerTarget{BaseURL: "http://127.0.0.1:1", Secret: "k"},
	}, p.writable, nil
}

// TestResolveAreaWithoutCallerFailsClosed pins the gateway's area resolver:
// without a caller in ctx it refuses (files.not_found) before asking the
// portal; with one it resolves as that caller, takes write permission from
// that answer, and maps the portal's refusal to files.not_found.
func TestResolveAreaWithoutCallerFailsClosed(t *testing.T) {
	const areaID = "far_0123456789abcdef0123456789abcdef"
	p := &areaCallerPortal{}
	s := &Server{Portal: p}
	ctx := context.Background()
	if _, err := s.resolveArea(ctx, areaID); areas.Code(err) != "files.not_found" {
		t.Fatalf("no caller = %v, want files.not_found", err)
	}
	if _, err := s.resolveArea(withAreaCaller(ctx, portal.AreaCaller{}), areaID); areas.Code(err) != "files.not_found" {
		t.Fatalf("empty caller = %v, want files.not_found", err)
	}
	if len(p.callers) != 0 {
		t.Fatalf("the portal was asked for %v", p.callers)
	}

	user := portal.AreaCaller{UserID: "usr_a"}
	acc, err := s.resolveArea(withAreaCaller(ctx, user), areaID)
	if err != nil || acc.Writable || acc.AreaID != areaID || acc.Target.Secret != "k" {
		t.Fatalf("read-only user = %+v, %v", acc, err)
	}
	p.writable = true
	if acc, err = s.resolveArea(withAreaCaller(ctx, user), areaID); err != nil || !acc.Writable || acc.System || acc.Exclusive {
		t.Fatalf("writable user = %+v, %v", acc, err)
	}
	if len(p.callers) != 2 || p.callers[0] != user || p.callers[1] != user {
		t.Fatalf("portal callers = %v", p.callers)
	}
	// The access carries the area's exclusivity and whether the caller is
	// the gateway itself (the only one that may break a lease).
	p.mode = portal.AreaModeExclusive
	if acc, err = s.resolveArea(withAreaCaller(ctx, portal.AreaCaller{System: true}), areaID); err != nil || !acc.System || !acc.Exclusive {
		t.Fatalf("system caller on an exclusive area = %+v, %v", acc, err)
	}
	p.callers = p.callers[:2]
	p.err = portal.ErrFilesNotFound
	if _, err := s.resolveArea(withAreaCaller(ctx, user), areaID); areas.Code(err) != "files.not_found" {
		t.Fatalf("refused = %v, want files.not_found", err)
	}
}

// TestFilesLoopRunsAsSystem pins that compaction resolves its area as the
// system caller, the only caller that may reach every area.
func TestFilesLoopRunsAsSystem(t *testing.T) {
	p := &areaCallerPortal{err: portal.ErrFilesNotFound}
	s := &Server{Portal: p}
	s.Areas = areas.New(areas.Options{Resolve: s.resolveArea})
	t.Cleanup(s.Areas.Close)
	if _, err := s.CompactFileArea(context.Background(), "far_x", time.Now(), areas.DefaultRetention); areas.Code(err) != "files.not_found" {
		t.Fatalf("compact = %v", err)
	}
	if len(p.callers) != 1 || p.callers[0] != (portal.AreaCaller{System: true}) {
		t.Fatalf("compaction resolved as %v, want the system caller", p.callers)
	}
}
