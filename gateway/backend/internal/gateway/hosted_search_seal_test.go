// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package gateway

import (
	"encoding/base64"
	"encoding/json"
	"op-ai-gateway/internal/auth"
	"op-ai-gateway/internal/capture"
	"op-ai-gateway/internal/mcpgw"
	"op-ai-gateway/internal/mcpgw/websearch"
	"strings"
	"testing"
)

// cipherSealer seals like the portal does with a capture cipher configured.
type cipherSealer struct{ c *capture.Cipher }

func newCipherSealer(t *testing.T) cipherSealer {
	t.Helper()
	c, err := capture.New(strings.Repeat("ab", 32))
	if err != nil {
		t.Fatal(err)
	}
	return cipherSealer{c}
}

func (s cipherSealer) SealMcpBlob(raw []byte) (int, []byte) { return capture.KeyVersion, s.c.Seal(raw) }

func (s cipherSealer) OpenMcpBlob(v int, sealed []byte) ([]byte, error) {
	if v == 0 {
		return sealed, nil
	}
	return s.c.Open(sealed)
}

func principalOf(user string) mcpgw.Principal {
	return mcpgw.Principal{Token: auth.Token{ID: "tok_" + user, UserID: user}}
}

func TestSealedResultsBoundToPrincipal(t *testing.T) {
	srv := &Server{mcpSealer: newCipherSealer(t)}
	a, b := principalOf("usr_a"), principalOf("usr_b")
	hit := websearch.Hit{Title: "T", URL: "https://a.com/1", Snippet: "SNIP", PageAge: "1 day"}

	enc, err := srv.sealSearchResult(a, hit)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(enc, "SNIP") || strings.Contains(enc, "a.com") {
		t.Fatalf("encrypted_content %q shows the hit", enc)
	}
	if got, ok := srv.openSearchResult(a, enc); !ok || got != hit {
		t.Fatalf("open as the sealing principal = %+v, %v; want the hit", got, ok)
	}
	if got, ok := srv.openSearchResult(b, enc); ok || got != (websearch.Hit{}) {
		t.Fatalf("open as another principal = %+v, %v; want nothing", got, ok)
	}

	// The encoded form is base64url of {"v","s"}.
	raw, err := base64.RawURLEncoding.DecodeString(enc)
	if err != nil {
		t.Fatalf("not base64url: %v", err)
	}
	var env struct {
		V int    `json:"v"`
		S string `json:"s"`
	}
	if err := json.Unmarshal(raw, &env); err != nil || env.V != capture.KeyVersion || env.S == "" {
		t.Fatalf("envelope %s = %+v, %v; want v=%d and s", raw, env, err, capture.KeyVersion)
	}
	if _, err := base64.StdEncoding.DecodeString(env.S); err != nil {
		t.Fatalf("s is not base64: %v", err)
	}

	reenc := func(v any) string {
		b, _ := json.Marshal(v)
		return base64.RawURLEncoding.EncodeToString(b)
	}
	sealed, _ := base64.StdEncoding.DecodeString(env.S)
	tampered := append([]byte{}, sealed...)
	tampered[len(tampered)-1] ^= 0x01
	for name, bad := range map[string]string{
		"tampered":         reenc(map[string]any{"v": env.V, "s": base64.StdEncoding.EncodeToString(tampered)}),
		"version stripped": reenc(map[string]any{"s": env.S}),
		"empty":            "",
		"not base64url":    "!!!",
		"not json":         base64.RawURLEncoding.EncodeToString([]byte("plain")),
		"s not base64":     reenc(map[string]any{"v": 1, "s": "***"}),
		"empty seal":       reenc(map[string]any{"v": 1, "s": ""}),
	} {
		if got, ok := srv.openSearchResult(a, bad); ok || got != (websearch.Hit{}) {
			t.Fatalf("%s: open = %+v, %v; want nothing", name, got, ok)
		}
	}

	// A forged plain envelope (version 0, readable payload of the caller's own
	// principal) is refused while a cipher is configured, and honoured only when
	// the sealer itself seals plain.
	forged, _ := json.Marshal(sealedResult{Principal: a.Key(), Hit: hit})
	plainEnv := reenc(map[string]any{"v": 0, "s": base64.StdEncoding.EncodeToString(forged)})
	if got, ok := srv.openSearchResult(a, plainEnv); ok || got != (websearch.Hit{}) {
		t.Fatalf("forged plain envelope opened with a cipher: %+v, %v", got, ok)
	}
	plain := &Server{mcpSealer: plainSealer{}}
	penc, err := plain.sealSearchResult(a, hit)
	if err != nil {
		t.Fatal(err)
	}
	if got, ok := plain.openSearchResult(a, penc); !ok || got != hit {
		t.Fatalf("plain mode round trip = %+v, %v", got, ok)
	}
	if _, ok := plain.openSearchResult(b, penc); ok {
		t.Fatal("plain mode opened for another principal")
	}

	// Without a sealer nothing seals and nothing opens.
	bare := &Server{}
	if _, err := bare.sealSearchResult(a, hit); err == nil {
		t.Fatal("sealed without a sealer")
	}
	if _, ok := bare.openSearchResult(a, enc); ok {
		t.Fatal("opened without a sealer")
	}
}

// plainSealer is the portal without a cipher: key version 0, bytes as they are.
type plainSealer struct{}

func (plainSealer) SealMcpBlob(raw []byte) (int, []byte)             { return 0, raw }
func (plainSealer) OpenMcpBlob(_ int, sealed []byte) ([]byte, error) { return sealed, nil }
