// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package images

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"op-ai-gateway/internal/mcpgw"
	"op-ai-gateway/internal/routing"
	"op-ai-gateway/internal/storeerr"
	"regexp"
	"strings"
	"time"
)

const (
	// imageIDTTL is how long an image id stays usable.
	imageIDTTL = 24 * time.Hour
	// maxImageIDsPerPrincipal is the live ids one principal keeps; the oldest
	// are evicted first.
	maxImageIDsPerPrincipal = 200

	idPrefix = "img_"
)

// idPattern is the form of an image id: "img_" and 24 lowercase hex digits.
var idPattern = regexp.MustCompile(`^img_[0-9a-f]{24}$`)

func newID() (string, error) {
	var b [12]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", err
	}
	return idPrefix + hex.EncodeToString(b[:]), nil
}

// keep stores one result image, sealed, under a new id of the principal.
func (s *Server) keep(ctx context.Context, p mcpgw.Principal, srv routing.McpServer, mimeType string, raw []byte) (string, error) {
	if s.o.Store == nil || s.o.Sealer == nil {
		return "", errors.New("images: no store configured")
	}
	id, err := newID()
	if err != nil {
		return "", err
	}
	version, sealed := s.o.Sealer.SealMcpBlob(raw)
	now := s.o.Now()
	err = s.o.Store.InsertMcpImage(ctx, routing.McpImage{
		ID: id, ServerID: srv.ID, Principal: p.Key(), TokenID: p.Token.ID,
		MimeType: mimeType, CreatedAt: now, ExpiresAt: now.Add(imageIDTTL),
		KeyVersion: version, Blob: sealed,
	}, maxImageIDsPerPrincipal)
	if err != nil {
		return "", err
	}
	return id, nil
}

// isID reports whether ref names an image id (rather than a URL or a path): a
// malformed "img_" reference is an unknown id, not a bad argument.
func isID(ref string) bool { return strings.HasPrefix(ref, idPrefix) }

// load returns the bytes of an image id of this principal. An unknown id, an
// expired one and one of another principal are all image_not_found. A store or
// sealing failure is returned as the failure it is.
func (s *Server) load(ctx context.Context, p mcpgw.Principal, id string) (source, error) {
	notFound := &failure{codeImageNotFound, ""}
	if !idPattern.MatchString(id) {
		return source{}, notFound
	}
	if s.o.Store == nil || s.o.Sealer == nil {
		return source{}, errors.New("images: no store configured")
	}
	img, err := s.o.Store.McpImage(ctx, id)
	if errors.Is(err, storeerr.ErrNotFound) {
		return source{}, notFound
	}
	if err != nil {
		return source{}, err
	}
	if img.Principal != p.Key() || !s.o.Now().Before(img.ExpiresAt) {
		return source{}, notFound
	}
	raw, err := s.o.Sealer.OpenMcpBlob(img.KeyVersion, img.Blob)
	if err != nil {
		return source{}, err
	}
	return source{data: raw, mime: img.MimeType}, nil
}
