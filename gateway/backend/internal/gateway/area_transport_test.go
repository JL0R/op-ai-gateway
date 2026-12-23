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
	"op-ai-gateway/internal/areas"
	"op-ai-gateway/internal/portal"
	"testing"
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
