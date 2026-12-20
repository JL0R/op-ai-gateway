// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package gateway

import (
	"encoding/base64"
	"encoding/json"
	"errors"
	"op-ai-gateway/internal/mcpgw"
	"op-ai-gateway/internal/mcpgw/websearch"
	"strings"
)

// mcpBlobSealer seals and opens bytes the way chat blobs are sealed (the
// portal's SealMcpBlob and OpenMcpBlob).
type mcpBlobSealer interface {
	SealMcpBlob(raw []byte) (keyVersion int, sealed []byte)
	OpenMcpBlob(keyVersion int, sealed []byte) ([]byte, error)
}

// sealedResult is what a web_search_result's encrypted_content holds: the
// principal it was sealed for and the hit.
type sealedResult struct {
	Principal string        `json:"p"`
	Hit       websearch.Hit `json:"h"`
}

// sealedEnvelope is the encoded form: the key version and the sealed bytes.
type sealedEnvelope struct {
	V int    `json:"v"`
	S string `json:"s"`
}

// sealSearchResult is the encrypted_content of one search result for the
// Messages client (MCP Gateway §12): the hit and its principal sealed with the
// chat blob key, as base64url of {"v": key version, "s": base64(sealed)}. The
// client sends it back untouched on later turns, where openSearchResult reads
// it only for the same principal.
func (s *Server) sealSearchResult(p mcpgw.Principal, hit websearch.Hit) (string, error) {
	if s.mcpSealer == nil {
		return "", errors.New("hosted web search: no sealer")
	}
	raw, err := json.Marshal(sealedResult{Principal: p.Key(), Hit: hit})
	if err != nil {
		return "", err
	}
	version, sealed := s.mcpSealer.SealMcpBlob(raw)
	env, err := json.Marshal(sealedEnvelope{V: version, S: base64.StdEncoding.EncodeToString(sealed)})
	if err != nil {
		return "", err
	}
	return base64.RawURLEncoding.EncodeToString(env), nil
}

// openSearchResult reverses sealSearchResult. A value of another principal, a
// tampered or foreign seal and a malformed envelope all give (Hit{}, false):
// a result is never an error for the request.
func (s *Server) openSearchResult(p mcpgw.Principal, encrypted string) (websearch.Hit, bool) {
	if s.mcpSealer == nil {
		return websearch.Hit{}, false
	}
	envRaw, err := base64.RawURLEncoding.DecodeString(strings.TrimRight(encrypted, "="))
	if err != nil {
		return websearch.Hit{}, false
	}
	var env sealedEnvelope
	if json.Unmarshal(envRaw, &env) != nil {
		return websearch.Hit{}, false
	}
	sealed, err := base64.StdEncoding.DecodeString(env.S)
	if err != nil || len(sealed) == 0 {
		return websearch.Hit{}, false
	}
	// The version is the client's: key version 0 means "not sealed" and is
	// honoured only while the sealer itself seals in plain mode (no cipher).
	// Otherwise a client could forge a result with a plain envelope.
	if env.V == 0 && !s.sealsPlain() {
		return websearch.Hit{}, false
	}
	raw, err := s.mcpSealer.OpenMcpBlob(env.V, sealed)
	if err != nil {
		return websearch.Hit{}, false
	}
	var res sealedResult
	if json.Unmarshal(raw, &res) != nil || res.Principal != p.Key() {
		return websearch.Hit{}, false
	}
	return res.Hit, true
}

// sealsPlain reports whether the sealer currently seals in plain mode (key
// version 0, no cipher configured).
func (s *Server) sealsPlain() bool {
	v, _ := s.mcpSealer.SealMcpBlob([]byte("probe"))
	return v == 0
}
