// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package mcpjwt

import (
	"crypto/ecdsa"
	"encoding/base64"
	"encoding/json"
	"strings"
	"testing"
	"time"
)

func testClaims(now time.Time) Claims {
	return Claims{
		Iss: "https://gw.example", Aud: "https://gw.example/mcp/s", Sub: "u1", Email: "a@b.c", Groups: []string{"g"},
		Iat: now.Unix(), Exp: now.Unix() + 300, Jti: "j1",
	}
}

func jwksOf(t *testing.T, ks ...Key) []byte {
	t.Helper()
	pubs := make([]*ecdsa.PublicKey, len(ks))
	kids := make([]string, len(ks))
	for i, k := range ks {
		pubs[i], kids[i] = &k.Private.PublicKey, k.KID
	}
	raw, err := JWKS(pubs, kids)
	if err != nil {
		t.Fatal(err)
	}
	return raw
}

func TestSignVerifyRoundTrip(t *testing.T) {
	now := time.Date(2026, 12, 19, 12, 0, 0, 0, time.UTC)
	k, err := GenerateKey()
	if err != nil {
		t.Fatal(err)
	}
	c := testClaims(now)
	tok, err := Sign(k, c)
	if err != nil {
		t.Fatal(err)
	}
	parts := strings.Split(tok, ".")
	if len(parts) != 3 {
		t.Fatalf("token has %d parts", len(parts))
	}
	hb, _ := base64.RawURLEncoding.DecodeString(parts[0])
	var h map[string]string
	if err := json.Unmarshal(hb, &h); err != nil || h["alg"] != "ES256" || h["kid"] != k.KID {
		t.Fatalf("header = %s, %v", hb, err)
	}
	if sig, _ := base64.RawURLEncoding.DecodeString(parts[2]); len(sig) != 64 {
		t.Fatalf("signature is %d bytes, want 64 (r||s)", len(sig))
	}
	set := jwksOf(t, k)
	var doc struct {
		Keys []map[string]string `json:"keys"`
	}
	if err := json.Unmarshal(set, &doc); err != nil || len(doc.Keys) != 1 {
		t.Fatalf("jwks = %s, %v", set, err)
	}
	if e := doc.Keys[0]; e["kty"] != "EC" || e["crv"] != "P-256" || e["use"] != "sig" || e["kid"] != k.KID {
		t.Fatalf("jwk = %v", e)
	}
	got, err := Verify(tok, set, c.Iss, c.Aud, now.Add(time.Minute))
	if err != nil || got.Sub != "u1" || got.Email != "a@b.c" || got.Jti != "j1" {
		t.Fatalf("verify = %+v, %v", got, err)
	}
	for name, run := range map[string]func() error{
		"wrong aud": func() error { _, err := Verify(tok, set, c.Iss, "https://gw.example/mcp/x", now); return err },
		"wrong iss": func() error { _, err := Verify(tok, set, "https://other", c.Aud, now); return err },
		"expired":   func() error { _, err := Verify(tok, set, c.Iss, c.Aud, now.Add(301*time.Second)); return err },
		"other key": func() error {
			o, _ := GenerateKey()
			o.KID = k.KID
			_, err := Verify(tok, jwksOf(t, o), c.Iss, c.Aud, now)
			return err
		},
		"unknown kid": func() error {
			o, _ := GenerateKey()
			_, err := Verify(tok, jwksOf(t, o), c.Iss, c.Aud, now)
			return err
		},
		"tampered": func() error {
			_, err := Verify(parts[0]+"."+parts[0]+"."+parts[2], set, c.Iss, c.Aud, now)
			return err
		},
	} {
		if run() == nil {
			t.Errorf("%s was accepted", name)
		}
	}
}

func TestPrivateAndPublicRoundTrip(t *testing.T) {
	k, _ := GenerateKey()
	pem, err := MarshalPrivate(k)
	if err != nil {
		t.Fatal(err)
	}
	back, err := ParsePrivate(k.KID, pem)
	if err != nil || !back.Private.Equal(k.Private) {
		t.Fatalf("parse = %v", err)
	}
	if _, err := ParsePrivate("x", "garbage"); err == nil {
		t.Error("garbage parsed")
	}
	jwk, err := PublicJWK(k)
	if err != nil {
		t.Fatal(err)
	}
	kid, pub, err := ParsePublicJWK(jwk)
	if err != nil || kid != k.KID || !pub.Equal(&k.Private.PublicKey) {
		t.Fatalf("public jwk = %q, %v", kid, err)
	}
}

func TestVerifyIatAndLifetime(t *testing.T) {
	now := time.Date(2026, 12, 19, 12, 0, 0, 0, time.UTC)
	k, _ := GenerateKey()
	set := jwksOf(t, k)
	sign := func(iat, exp int64) string {
		c := testClaims(now)
		c.Iat, c.Exp = iat, exp
		tok, err := Sign(k, c)
		if err != nil {
			t.Fatal(err)
		}
		return tok
	}
	check := func(name string, tok string, wantOK bool) {
		t.Helper()
		_, err := Verify(tok, set, "https://gw.example", "https://gw.example/mcp/s", now)
		if (err == nil) != wantOK {
			t.Errorf("%s: err = %v, want ok=%v", name, err, wantOK)
		}
	}
	n := now.Unix()
	check("normal", sign(n, n+300), true)
	check("small skew", sign(n+59, n+359), true)
	check("future iat", sign(n+120, n+420), false)
	check("exp far out", sign(n, n+7200), false)
	check("exp before iat", sign(n, n-10+1), false)
	check("exp equals iat", sign(n, n), false)
}

func TestVerifyRejectsMalformedShapes(t *testing.T) {
	now := time.Date(2026, 12, 19, 12, 0, 0, 0, time.UTC)
	k, _ := GenerateKey()
	set := jwksOf(t, k)
	c := testClaims(now)
	good, err := Sign(k, c)
	if err != nil {
		t.Fatal(err)
	}
	parts := strings.Split(good, ".")
	enc := func(v any) string {
		raw, _ := json.Marshal(v)
		return base64.RawURLEncoding.EncodeToString(raw)
	}
	body := parts[1]
	sig, _ := base64.RawURLEncoding.DecodeString(parts[2])
	der := append([]byte{0x30, 0x44, 0x02, 0x20}, sig[:32]...)
	der = append(append(der, 0x02, 0x20), sig[32:]...)
	cases := map[string]string{
		"alg none, empty signature": enc(map[string]string{"alg": "none", "typ": "JWT", "kid": k.KID}) + "." + body + ".",
		"alg none, real signature":  enc(map[string]string{"alg": "none", "kid": k.KID}) + "." + body + "." + parts[2],
		"alg HS256":                 enc(map[string]string{"alg": "HS256", "typ": "JWT", "kid": k.KID}) + "." + body + "." + parts[2],
		"65-byte signature":         parts[0] + "." + body + "." + base64.RawURLEncoding.EncodeToString(append(append([]byte{}, sig...), 0)),
		"DER signature":             parts[0] + "." + body + "." + base64.RawURLEncoding.EncodeToString(der),
		"63-byte signature":         parts[0] + "." + body + "." + base64.RawURLEncoding.EncodeToString(sig[:63]),
		"two parts":                 parts[0] + "." + body,
	}
	if _, err := Verify(good, set, c.Iss, c.Aud, now); err != nil {
		t.Fatalf("control: %v", err)
	}
	for name, tok := range cases {
		if _, err := Verify(tok, set, c.Iss, c.Aud, now); err == nil {
			t.Errorf("%s was accepted", name)
		}
	}
}
