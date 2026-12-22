// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package wlrt

import (
	"io"
	"net/http"
	"net/http/httptest"
	"regexp"
	"testing"
)

func TestBootIDStableAndHex(t *testing.T) {
	a, b := BootID(), BootID()
	if a != b {
		t.Fatalf("BootID changed between calls: %q vs %q", a, b)
	}
	if !regexp.MustCompile(`^[0-9a-f]{32}$`).MatchString(a) {
		t.Fatalf("BootID %q is not 32 lowercase hex characters", a)
	}
	if HeaderBootID != "X-OP-Agent-Boot-Id" {
		t.Fatalf("HeaderBootID = %q", HeaderBootID)
	}
}

func TestRouterSetsBootIDOnEveryResponse(t *testing.T) {
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, "hello")
	}))
	defer up.Close()
	fe := &fakeEnsurer{addr: hostOf(up), wtype: WorkloadTypeAgent}
	srv := routerServer(t, fe)

	do := func(method, path, token string) *http.Response {
		t.Helper()
		req, err := http.NewRequest(method, srv.URL+path, nil)
		if err != nil {
			t.Fatal(err)
		}
		if token != "" {
			req.Header.Set("Authorization", "Bearer "+token)
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = resp.Body.Close() })
		return resp
	}
	cases := []struct {
		name, method, path, token string
		status                    int
	}{
		{"bad bearer", http.MethodGet, "/c/ag/x", "wrong", http.StatusUnauthorized},
		{"unknown container", http.MethodGet, "/nope", testToken, http.StatusNotFound},
		{"bare instance PUT", http.MethodPut, "/c/ag/u/" + ikey(1), testToken, http.StatusMethodNotAllowed},
		{"instance DELETE", http.MethodDelete, "/c/ag/u/" + ikey(1), testToken, http.StatusNoContent},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			resp := do(tc.method, tc.path, tc.token)
			if resp.StatusCode != tc.status {
				t.Fatalf("status %d, want %d", resp.StatusCode, tc.status)
			}
			if got := resp.Header.Get(HeaderBootID); got != BootID() {
				t.Fatalf("%s = %q, want %q", HeaderBootID, got, BootID())
			}
		})
	}

	t.Run("proxied", func(t *testing.T) {
		proxied := routerServer(t, &fakeEnsurer{addr: hostOf(up)})
		resp := authedGet(t, proxied.URL+"/c/abc/x", nil)
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("status %d", resp.StatusCode)
		}
		if got := resp.Header.Get(HeaderBootID); got != BootID() {
			t.Fatalf("%s = %q, want %q", HeaderBootID, got, BootID())
		}
	})
}

func TestStdioUpgradeCarriesBootID(t *testing.T) {
	fd := newFakeDocker()
	h := newHarness(t, fd, nil)
	h.r.Apply(docOf(stdioSpec("a")))
	host := stdioRouter(t, h)
	hdr := map[string]string{}
	for k, v := range upgradeHdr {
		hdr[k] = v
	}
	resp, c := openStdio(t, host, "/c/a/stdio", hdr)
	if resp.StatusCode != http.StatusSwitchingProtocols {
		t.Fatalf("status %d", resp.StatusCode)
	}
	if got := resp.Header.Get(HeaderBootID); got != BootID() {
		t.Fatalf("101 %s = %q, want %q", HeaderBootID, got, BootID())
	}
	_ = c.Close()
}
