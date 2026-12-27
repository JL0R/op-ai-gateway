// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package gateway

import (
	"encoding/json"
	"errors"
	"mime"
	"net/http"
	"op-ai-gateway/internal/apierror"
	"os"
	"path/filepath"
	"strings"
)

// The VM guest bundle: the agent-builder writes op-guest-linux-<arch>.tar.gz and
// manifest.json into <agentBinaryDir>/guest, from the same run as the agents, whose
// Linux builds carry the bundle's hashes. It is served beside the agent binaries under
// /api/portal/agent-binaries/guest/<filename>.
const (
	guestBundlePrefix       = "guest/"
	codeGuestBundleNotFound = "agent.guest_bundle_not_found"
	msgGuestBundleNotFound  = "guest bundle not found"
)

var errGuestBundlesUnavailable = errors.New("guest bundles unavailable")

type guestBundle struct {
	Arch     string `json:"arch"`
	Filename string `json:"filename"`
	Size     int64  `json:"size"`
	SHA256   string `json:"sha256"`
}

// guestManifest is <agentBinaryDir>/guest/manifest.json; it is also the guest block
// of the agent-binaries list.
type guestManifest struct {
	Schema  int           `json:"schema"`
	Version string        `json:"version"`
	BuiltAt string        `json:"built_at"`
	Bundles []guestBundle `json:"bundles"`
}

// loadGuestManifest reads <agentBinaryDir>/guest/manifest.json. Distribution off, no
// guest dir (no bundle built), an unreadable or malformed manifest, or one without
// bundles all read as errGuestBundlesUnavailable: the bundle is optional.
func loadGuestManifest(agentBinaryDir string) (guestManifest, error) {
	if agentBinaryDir == "" {
		return guestManifest{}, errGuestBundlesUnavailable
	}
	raw, err := os.ReadFile(filepath.Join(agentBinaryDir, "guest", "manifest.json"))
	if err != nil {
		return guestManifest{}, errGuestBundlesUnavailable
	}
	var m guestManifest
	if json.Unmarshal(raw, &m) != nil || len(m.Bundles) == 0 {
		return guestManifest{}, errGuestBundlesUnavailable
	}
	return m, nil
}

// serveGuestBundle streams the bundle the manifest lists under filename, with the same
// headers and checksum as an agent binary. filename is only ever compared with the
// manifest's names; the file read is the manifest's name, which must be a plain file
// name inside guest/ (anything else is not found).
func (s *Server) serveGuestBundle(w http.ResponseWriter, r *http.Request, filename string) {
	notFound := func() {
		writeJSON(w, http.StatusNotFound, apierror.Response(codeGuestBundleNotFound, msgGuestBundleNotFound, ""))
	}
	m, err := loadGuestManifest(s.agentBinaryDir)
	if err != nil {
		notFound()
		return
	}
	var b guestBundle
	found := false
	for _, c := range m.Bundles {
		if c.Filename == filename {
			b, found = c, true
			break
		}
	}
	if !found || b.Filename == "" || b.Filename != filepath.Base(b.Filename) || strings.ContainsAny(b.Filename, `/\`) || b.Filename == ".." {
		notFound()
		return
	}
	f, err := os.Open(filepath.Join(s.agentBinaryDir, "guest", b.Filename))
	if err != nil {
		notFound()
		return
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil || !info.Mode().IsRegular() {
		notFound()
		return
	}
	w.Header().Set("Content-Type", "application/octet-stream")
	// FormatMediaType quotes and escapes the name (or RFC 2231-encodes it), so an
	// odd manifest filename cannot break out of the parameter.
	w.Header().Set("Content-Disposition", mime.FormatMediaType("attachment", map[string]string{"filename": b.Filename}))
	if b.SHA256 != "" {
		w.Header().Set("X-Checksum-SHA256", b.SHA256)
	}
	http.ServeContent(w, r, b.Filename, info.ModTime(), f)
}
