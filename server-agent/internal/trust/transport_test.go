// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package trust

import (
	"net/http"
	"net/http/httptest"
	"op-ai-server-agent/internal/gwapi"
	"testing"
	"time"
)

// Every gateway request names this process by its boot id (#603), on a clone
// so the caller's request stays untouched, and a response carrying the
// refusal header reports the refusal (main stops the agent on it).
func TestTransportSendsBootIDAndReportsRefusal(t *testing.T) {
	refused := make(chan string, 2)
	gwapi.SetRefusalHandler(func(reason string) { refused <- reason })
	t.Cleanup(func() { gwapi.SetRefusalHandler(nil) })

	var gotBoot string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotBoot = r.Header.Get(gwapi.HeaderBootID)
		if r.URL.Path == "/refuse" {
			w.Header().Set(gwapi.HeaderRefused, gwapi.RefusedConcurrentProcess)
			w.WriteHeader(http.StatusConflict)
		}
	}))
	t.Cleanup(srv.Close)
	store, err := New(Options{TLSInsecure: true})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	client := store.HTTPClient(2 * time.Second)

	req, _ := http.NewRequest(http.MethodGet, srv.URL+"/ok", nil)
	resp, err := client.Do(req)
	if err != nil {
		t.Fatalf("GET: %v", err)
	}
	_ = resp.Body.Close()
	if gotBoot != gwapi.BootID() {
		t.Fatalf("boot id header = %q, want %q", gotBoot, gwapi.BootID())
	}
	if req.Header.Get(gwapi.HeaderBootID) != "" {
		t.Fatal("the caller's request was modified")
	}
	select {
	case r := <-refused:
		t.Fatalf("refusal reported without the header (%q)", r)
	case <-time.After(50 * time.Millisecond):
	}

	resp, err = client.Get(srv.URL + "/refuse")
	if err != nil {
		t.Fatalf("GET refuse: %v", err)
	}
	_ = resp.Body.Close()
	select {
	case r := <-refused:
		if r != gwapi.RefusedConcurrentProcess {
			t.Fatalf("reason = %q", r)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("refusal not reported")
	}
}
