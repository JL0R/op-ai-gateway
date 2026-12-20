// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

// Package mcpjwt signs and verifies the ES256 JWTs the gateway mints for its
// container MCP servers, and builds the JWKS that publishes the verification
// keys. It is a leaf: standard library only.
package mcpjwt

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"math/big"
	"strings"
	"time"
)

// Algorithm is the only signature algorithm: ECDSA P-256 with SHA-256.
const Algorithm = "ES256"

// Verify's bounds on iat and the lifetime: a token issued more than maxIatSkew
// in the future, or valid for longer than maxLifetime, is refused (the gateway
// mints 300 s tokens).
const (
	maxIatSkew  = 60 * time.Second
	maxLifetime = time.Hour
)

// coordLen is the byte length of a P-256 coordinate and of r and s.
const coordLen = 32

// Key is one signing key: its id (the JWT header kid) and the private key.
type Key struct {
	KID     string
	Private *ecdsa.PrivateKey
}

// Claims are the JWT claims. The user-only fields are omitted for a service
// principal, ClientID unless the call came through OAuth.
type Claims struct {
	Iss      string   `json:"iss"`
	Aud      string   `json:"aud"`
	Sub      string   `json:"sub"`
	Email    string   `json:"email,omitempty"`
	Name     string   `json:"name,omitempty"`
	Groups   []string `json:"groups,omitempty"`
	Project  string   `json:"project,omitempty"`
	TokenID  string   `json:"token_id,omitempty"`
	ClientID string   `json:"client_id,omitempty"`
	Iat      int64    `json:"iat"`
	Exp      int64    `json:"exp"`
	Jti      string   `json:"jti"`
}

// GenerateKey creates a P-256 key whose id is derived from its public key.
func GenerateKey() (Key, error) {
	priv, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return Key{}, fmt.Errorf("generate signing key: %w", err)
	}
	return Key{KID: thumbprint(&priv.PublicKey), Private: priv}, nil
}

// thumbprint is the RFC 7638 SHA-256 thumbprint of an EC public key, base64url.
func thumbprint(pub *ecdsa.PublicKey) string {
	canonical := `{"crv":"P-256","kty":"EC","x":"` + b64(coord(pub.X)) + `","y":"` + b64(coord(pub.Y)) + `"}`
	sum := sha256.Sum256([]byte(canonical))
	return b64(sum[:])
}

// MarshalPrivate encodes the private key as PKCS#8 PEM.
func MarshalPrivate(k Key) (string, error) {
	if k.Private == nil {
		return "", errors.New("mcpjwt: no private key")
	}
	der, err := x509.MarshalPKCS8PrivateKey(k.Private)
	if err != nil {
		return "", fmt.Errorf("marshal signing key: %w", err)
	}
	return string(pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: der})), nil
}

// ParsePrivate decodes a PKCS#8 PEM P-256 private key into the key kid.
func ParsePrivate(kid, pemText string) (Key, error) {
	block, _ := pem.Decode([]byte(pemText))
	if block == nil {
		return Key{}, errors.New("mcpjwt: signing key is not PEM")
	}
	parsed, err := x509.ParsePKCS8PrivateKey(block.Bytes)
	if err != nil {
		return Key{}, fmt.Errorf("parse signing key: %w", err)
	}
	priv, ok := parsed.(*ecdsa.PrivateKey)
	if !ok || priv.Curve != elliptic.P256() {
		return Key{}, errors.New("mcpjwt: signing key is not an ECDSA P-256 key")
	}
	return Key{KID: kid, Private: priv}, nil
}

type jwk struct {
	Kty string `json:"kty"`
	Crv string `json:"crv"`
	Use string `json:"use"`
	Alg string `json:"alg"`
	Kid string `json:"kid"`
	X   string `json:"x"`
	Y   string `json:"y"`
}

type jwks struct {
	Keys []jwk `json:"keys"`
}

func toJWK(kid string, pub *ecdsa.PublicKey) jwk {
	return jwk{Kty: "EC", Crv: "P-256", Use: "sig", Alg: Algorithm, Kid: kid, X: b64(coord(pub.X)), Y: b64(coord(pub.Y))}
}

func (j jwk) public() (*ecdsa.PublicKey, error) {
	if j.Kty != "EC" || j.Crv != "P-256" {
		return nil, errors.New("mcpjwt: not an EC P-256 key")
	}
	xb, errX := base64.RawURLEncoding.DecodeString(j.X)
	yb, errY := base64.RawURLEncoding.DecodeString(j.Y)
	if errX != nil || errY != nil || len(xb) != coordLen || len(yb) != coordLen {
		return nil, errors.New("mcpjwt: malformed key coordinates")
	}
	pub := &ecdsa.PublicKey{Curve: elliptic.P256(), X: new(big.Int).SetBytes(xb), Y: new(big.Int).SetBytes(yb)}
	// ECDH performs the on-curve check.
	if _, err := pub.ECDH(); err != nil {
		return nil, errors.New("mcpjwt: key is not on the curve")
	}
	return pub, nil
}

// PublicJWK is the JWK JSON of the key's public half.
func PublicJWK(k Key) (string, error) {
	if k.Private == nil {
		return "", errors.New("mcpjwt: no private key")
	}
	raw, err := json.Marshal(toJWK(k.KID, &k.Private.PublicKey))
	if err != nil {
		return "", err
	}
	return string(raw), nil
}

// ParsePublicJWK decodes the JWK JSON PublicJWK wrote.
func ParsePublicJWK(raw string) (kid string, pub *ecdsa.PublicKey, err error) {
	var j jwk
	if err := json.Unmarshal([]byte(raw), &j); err != nil {
		return "", nil, fmt.Errorf("parse jwk: %w", err)
	}
	pub, err = j.public()
	if err != nil {
		return "", nil, err
	}
	return j.Kid, pub, nil
}

// JWKS renders the key set document for the public keys (kids[i] names keys[i]).
func JWKS(keys []*ecdsa.PublicKey, kids []string) ([]byte, error) {
	if len(keys) != len(kids) {
		return nil, errors.New("mcpjwt: keys and kids differ in length")
	}
	set := jwks{Keys: make([]jwk, 0, len(keys))}
	for i, k := range keys {
		set.Keys = append(set.Keys, toJWK(kids[i], k))
	}
	return json.Marshal(set)
}

type header struct {
	Alg string `json:"alg"`
	Typ string `json:"typ"`
	Kid string `json:"kid"`
}

// Sign returns base64url(header).base64url(claims).base64url(r||s).
func Sign(k Key, c Claims) (string, error) {
	if k.Private == nil {
		return "", errors.New("mcpjwt: no private key")
	}
	h, err := json.Marshal(header{Alg: Algorithm, Typ: "JWT", Kid: k.KID})
	if err != nil {
		return "", err
	}
	body, err := json.Marshal(c)
	if err != nil {
		return "", err
	}
	signing := b64(h) + "." + b64(body)
	digest := sha256.Sum256([]byte(signing))
	r, s, err := ecdsa.Sign(rand.Reader, k.Private, digest[:])
	if err != nil {
		return "", fmt.Errorf("sign: %w", err)
	}
	sig := append(coord(r), coord(s)...)
	return signing + "." + b64(sig), nil
}

// Verify checks the signature against the key of the header kid in jwks, then
// the issuer, the audience, the expiry, the issue time (at most 60 s ahead)
// and the lifetime (at most one hour) at now, and returns the claims.
func Verify(token string, jwksDoc []byte, iss, aud string, now time.Time) (Claims, error) {
	parts := strings.Split(token, ".")
	if len(parts) != 3 {
		return Claims{}, errors.New("mcpjwt: malformed token")
	}
	hb, err := base64.RawURLEncoding.DecodeString(parts[0])
	if err != nil {
		return Claims{}, errors.New("mcpjwt: malformed header")
	}
	var h header
	if err := json.Unmarshal(hb, &h); err != nil || h.Alg != Algorithm {
		return Claims{}, errors.New("mcpjwt: unsupported algorithm")
	}
	pub, err := lookupKey(jwksDoc, h.Kid)
	if err != nil {
		return Claims{}, err
	}
	sig, err := base64.RawURLEncoding.DecodeString(parts[2])
	if err != nil || len(sig) != 2*coordLen {
		return Claims{}, errors.New("mcpjwt: malformed signature")
	}
	digest := sha256.Sum256([]byte(parts[0] + "." + parts[1]))
	if !ecdsa.Verify(pub, digest[:], new(big.Int).SetBytes(sig[:coordLen]), new(big.Int).SetBytes(sig[coordLen:])) {
		return Claims{}, errors.New("mcpjwt: bad signature")
	}
	cb, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil {
		return Claims{}, errors.New("mcpjwt: malformed claims")
	}
	var c Claims
	if err := json.Unmarshal(cb, &c); err != nil {
		return Claims{}, errors.New("mcpjwt: malformed claims")
	}
	if err := checkClaims(c, iss, aud, now); err != nil {
		return Claims{}, err
	}
	return c, nil
}

// lookupKey is the public key with kid in the JWKS document jwksDoc.
func lookupKey(jwksDoc []byte, kid string) (*ecdsa.PublicKey, error) {
	var set jwks
	if err := json.Unmarshal(jwksDoc, &set); err != nil {
		return nil, fmt.Errorf("parse jwks: %w", err)
	}
	for _, j := range set.Keys {
		if j.Kid == kid {
			return j.public()
		}
	}
	return nil, errors.New("mcpjwt: unknown key id")
}

// checkClaims checks the issuer, the audience, the expiry, the issue time (at
// most 60 s ahead) and the lifetime (at most one hour) of c at now.
func checkClaims(c Claims, iss, aud string, now time.Time) error {
	switch {
	case c.Iss != iss:
		return errors.New("mcpjwt: wrong issuer")
	case c.Aud != aud:
		return errors.New("mcpjwt: wrong audience")
	case now.Unix() >= c.Exp:
		return errors.New("mcpjwt: token expired")
	case c.Iat > now.Add(maxIatSkew).Unix():
		return errors.New("mcpjwt: token issued in the future")
	case c.Exp <= c.Iat || c.Exp-c.Iat > int64(maxLifetime/time.Second):
		return errors.New("mcpjwt: implausible token lifetime")
	}
	return nil
}

func b64(b []byte) string { return base64.RawURLEncoding.EncodeToString(b) }

// coord is v as a fixed 32-byte big-endian value.
func coord(v *big.Int) []byte { return v.FillBytes(make([]byte, coordLen)) }
