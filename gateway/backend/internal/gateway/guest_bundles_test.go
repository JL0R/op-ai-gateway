// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package gateway

import (
	"encoding/json"
	"mime"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
)

const testGuestManifest = `{"schema":1,"version":"0.42.0","built_at":"2026-12-27T10:00:00Z","bundles":[` +
	`{"arch":"amd64","filename":"op-guest-linux-amd64.tar.gz","size":5,"sha256":"abc123"},` +
	`{"arch":"arm64","filename":"op-guest-linux-arm64.tar.gz","size":5,"sha256":"def456"}]}`

// writeGuestBundles writes <dir>/guest/manifest.json and the amd64 tarball.
func writeGuestBundles(t *testing.T, dir string) {
	t.Helper()
	guest := filepath.Join(dir, "guest")
	if err := os.MkdirAll(guest, 0o755); err != nil {
		t.Fatal(err)
	}
	for name, body := range map[string]string{
		"manifest.json":               testGuestManifest,
		"op-guest-linux-amd64.tar.gz": "GUEST",
		"hashes-amd64.txt":            "a:b:c\n",
	} {
		if err := os.WriteFile(filepath.Join(guest, name), []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
}

func getPortal(t *testing.T, s *Server, path string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(http.MethodGet, path, nil)
	authAsPortalUser(t, req)
	rec := httptest.NewRecorder()
	s.mux.ServeHTTP(rec, req)
	return rec
}

func TestGuestManifestServed(t *testing.T) {
	dir := t.TempDir()
	writeManifest(t, dir, `{"schema":1,"agent_version":"0.42.0","binaries":[{"os":"linux","arch":"amd64","filename":"server-agent-linux-amd64","size":1,"sha256":"aa"}]}`)
	writeGuestBundles(t, dir)
	s := newAgentBinTestServer(t, dir)

	rec := getPortal(t, s, "/api/portal/agent-binaries")
	if rec.Code != http.StatusOK {
		t.Fatalf("list status = %d body=%s", rec.Code, rec.Body.String())
	}
	var got agentBinariesResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
		t.Fatal(err)
	}
	if got.Guest == nil {
		t.Fatalf("no guest block: %s", rec.Body.String())
	}
	if got.Guest.Version != "0.42.0" || got.Guest.BuiltAt != "2026-12-27T10:00:00Z" || len(got.Guest.Bundles) != 2 {
		t.Fatalf("guest block = %+v", got.Guest)
	}
	if b := got.Guest.Bundles[0]; b != (guestBundle{Arch: "amd64", Filename: "op-guest-linux-amd64.tar.gz", Size: 5, SHA256: "abc123"}) {
		t.Fatalf("bundle = %+v", b)
	}

	rec = getPortal(t, s, "/api/portal/agent-binaries/guest/op-guest-linux-amd64.tar.gz")
	if rec.Code != http.StatusOK {
		t.Fatalf("download status = %d body=%s", rec.Code, rec.Body.String())
	}
	if rec.Body.String() != "GUEST" {
		t.Errorf("body = %q", rec.Body.String())
	}
	if got := rec.Header().Get("X-Checksum-SHA256"); got != "abc123" {
		t.Errorf("checksum header = %q", got)
	}
	if got := rec.Header().Get("Content-Disposition"); got != `attachment; filename=op-guest-linux-amd64.tar.gz` {
		t.Errorf("content-disposition = %q", got)
	}
	if got := rec.Header().Get("Content-Type"); got != "application/octet-stream" {
		t.Errorf("content-type = %q", got)
	}
}

func TestGuestManifestAbsentIsEmpty(t *testing.T) {
	dir := t.TempDir()
	writeManifest(t, dir, `{"schema":1,"agent_version":"0.42.0","binaries":[{"os":"linux","arch":"amd64","filename":"server-agent-linux-amd64","size":1,"sha256":"aa"}]}`)
	s := newAgentBinTestServer(t, dir)
	rec := getPortal(t, s, "/api/portal/agent-binaries")
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d body=%s", rec.Code, rec.Body.String())
	}
	var raw map[string]json.RawMessage
	if err := json.Unmarshal(rec.Body.Bytes(), &raw); err != nil {
		t.Fatal(err)
	}
	if _, ok := raw["guest"]; ok {
		t.Fatalf("guest block present without a guest dir: %s", rec.Body.String())
	}
	if _, err := loadGuestManifest(dir); err == nil {
		t.Fatal("loadGuestManifest without a guest dir: no error")
	}
	if _, err := loadGuestManifest(""); err == nil {
		t.Fatal("loadGuestManifest with distribution off: no error")
	}

	// A manifest without bundles reads as absent too.
	if err := os.MkdirAll(filepath.Join(dir, "guest"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "guest", "manifest.json"), []byte(`{"schema":1,"version":"0.42.0","bundles":[]}`), 0o644); err != nil {
		t.Fatal(err)
	}
	rec = getPortal(t, s, "/api/portal/agent-binaries")
	if bytesContains(rec.Body.Bytes(), `"guest"`) {
		t.Fatalf("guest block for an empty manifest: %s", rec.Body.String())
	}
}

func TestGuestBundleRouteNotAnAgentTarget(t *testing.T) {
	// No agent manifest at all: a guest file is still served, so it is never
	// looked up as an agent target.
	dir := t.TempDir()
	writeGuestBundles(t, dir)
	s := newAgentBinTestServer(t, dir)

	rec := getPortal(t, s, "/api/portal/agent-binaries/guest/op-guest-linux-amd64.tar.gz")
	if rec.Code != http.StatusOK || rec.Body.String() != "GUEST" {
		t.Fatalf("status = %d body=%q, want the guest bundle", rec.Code, rec.Body.String())
	}

	for _, path := range []string{
		"/api/portal/agent-binaries/guest/..%2fx",
		"/api/portal/agent-binaries/guest/..%2f..%2fetc%2fpasswd",
		"/api/portal/agent-binaries/guest/op-guest-linux-arm64.tar.gz", // in the manifest, not on disk
		"/api/portal/agent-binaries/guest/hashes-amd64.txt",            // on disk, not in the manifest
		"/api/portal/agent-binaries/guest/manifest.json",
		"/api/portal/agent-binaries/guest/",
		"/api/portal/agent-binaries/guest/linux-amd64",
	} {
		rec := getPortal(t, s, path)
		if rec.Code != http.StatusNotFound {
			t.Errorf("%s: status = %d, want 404; body=%s", path, rec.Code, rec.Body.String())
			continue
		}
		// serveAgentBinary is never reached: without an agent manifest it
		// would answer agent.binaries_unavailable.
		if !bytesContains(rec.Body.Bytes(), codeGuestBundleNotFound) {
			t.Errorf("%s: body = %s, want %s", path, rec.Body.String(), codeGuestBundleNotFound)
		}
	}

	// The literal dot-dot path, as the handler sees it behind a proxy that
	// does not clean paths.
	req := httptest.NewRequest(http.MethodGet, "/api/portal/agent-binaries/x", nil)
	req.URL.Path = "/api/portal/agent-binaries/guest/../x"
	authAsPortalUser(t, req)
	rec = httptest.NewRecorder()
	s.handlePortalAgentBinaryDownload(rec, req)
	if rec.Code != http.StatusNotFound || !bytesContains(rec.Body.Bytes(), codeGuestBundleNotFound) {
		t.Fatalf("guest/../x: status = %d body=%s", rec.Code, rec.Body.String())
	}
}

func TestGuestBundleRouteKeepsMethodAndAuth(t *testing.T) {
	dir := t.TempDir()
	writeGuestBundles(t, dir)
	s := newAgentBinTestServer(t, dir)

	req := httptest.NewRequest(http.MethodGet, "/api/portal/agent-binaries/guest/op-guest-linux-amd64.tar.gz", nil)
	rec := httptest.NewRecorder()
	s.mux.ServeHTTP(rec, req)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("unauthenticated: status = %d, want 401", rec.Code)
	}

	req = httptest.NewRequest(http.MethodPost, "/api/portal/agent-binaries/guest/op-guest-linux-amd64.tar.gz", nil)
	authAsPortalUser(t, req)
	rec = httptest.NewRecorder()
	s.mux.ServeHTTP(rec, req)
	if rec.Code != http.StatusMethodNotAllowed {
		t.Fatalf("POST: status = %d, want 405", rec.Code)
	}
}

func TestGuestManifestRejectsUnsafeFilename(t *testing.T) {
	// A manifest naming a path outside guest/ is never followed.
	dir := t.TempDir()
	guest := filepath.Join(dir, "guest")
	if err := os.MkdirAll(guest, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "secret"), []byte("S"), 0o644); err != nil {
		t.Fatal(err)
	}
	m := `{"schema":1,"version":"0.42.0","bundles":[{"arch":"amd64","filename":"../secret","size":1,"sha256":"aa"}]}`
	if err := os.WriteFile(filepath.Join(guest, "manifest.json"), []byte(m), 0o644); err != nil {
		t.Fatal(err)
	}
	s := newAgentBinTestServer(t, dir)
	req := httptest.NewRequest(http.MethodGet, "/api/portal/agent-binaries/x", nil)
	req.URL.Path = "/api/portal/agent-binaries/guest/../secret"
	authAsPortalUser(t, req)
	rec := httptest.NewRecorder()
	s.handlePortalAgentBinaryDownload(rec, req)
	if rec.Code != http.StatusNotFound {
		t.Fatalf("status = %d body=%q, want 404", rec.Code, rec.Body.String())
	}
}

// A filename with a quote is escaped in Content-Disposition, so it cannot end the
// parameter early.
func TestGuestBundleContentDispositionEscapesFilename(t *testing.T) {
	dir := t.TempDir()
	guest := filepath.Join(dir, "guest")
	if err := os.MkdirAll(guest, 0o755); err != nil {
		t.Fatal(err)
	}
	name := `op"guest;x.tar.gz`
	manifest := `{"schema":1,"version":"0.42.0","bundles":[{"arch":"amd64","filename":"op\"guest;x.tar.gz","size":5,"sha256":"abc123"}]}`
	for file, body := range map[string]string{"manifest.json": manifest, name: "GUEST"} {
		if err := os.WriteFile(filepath.Join(guest, file), []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	s := newAgentBinTestServer(t, dir)
	rec := getPortal(t, s, "/api/portal/agent-binaries/guest/op%22guest%3Bx.tar.gz")
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d body=%s", rec.Code, rec.Body.String())
	}
	_, params, err := mime.ParseMediaType(rec.Header().Get("Content-Disposition"))
	if err != nil || params["filename"] != name {
		t.Fatalf("content-disposition %q parses to %v (%v), want filename %q", rec.Header().Get("Content-Disposition"), params, err, name)
	}
}
