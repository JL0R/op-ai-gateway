// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package mirror

import (
	"bytes"
	"context"
	"crypto/sha1" //nolint:gosec // the side hash under test is SHA-1
	"crypto/sha512"
	"encoding/hex"
	"errors"
	"net/http"
	"op-ai-server-agent/internal/mirror/store"
	"strings"
	"testing"
)

func sha512Hex(b []byte) string {
	s := sha512.Sum512(b)
	return hex.EncodeToString(s[:])
}

func sha1Hex(b []byte) string {
	s := sha1.Sum(b) //nolint:gosec // see the import
	return hex.EncodeToString(s[:])
}

func TestCheckSHA512AndSHA1(t *testing.T) {
	body := []byte("tarball")
	newEnv := func(t *testing.T) *cacheEnv {
		return newCacheEnv(t, func(r *http.Request) (*http.Response, error) { return respond(r, 200, string(body)), nil })
	}
	get := func(t *testing.T, e *cacheEnv, chk Check) ([]byte, error) {
		t.Helper()
		s, err := e.cache.ArtifactChecked(context.Background(), testSource(), "pkg.tgz", fileURL, chk, store.OriginOnDemand)
		return readAll(t, s, err)
	}
	for name, chk := range map[string]Check{
		"both":       {SHA512: sha512Hex(body), SHA1: sha1Hex(body)},
		"sha512":     {SHA512: sha512Hex(body)},
		"sha1":       {SHA1: sha1Hex(body)},
		"upper hex":  {SHA512: strings.ToUpper(sha512Hex(body)), SHA1: strings.ToUpper(sha1Hex(body))},
		"all hashes": {SHA256: sum(body), SHA512: sha512Hex(body), SHA1: sha1Hex(body)},
	} {
		t.Run("match "+name, func(t *testing.T) {
			e := newEnv(t)
			got, err := get(t, e, chk)
			if err != nil || !bytes.Equal(got, body) {
				t.Fatalf("got %q, %v", got, err)
			}
			ent, ok := e.st.Lookup("pypi", "pkg.tgz")
			if !ok || ent.Unverified || ent.SHA256 != sum(body) {
				t.Fatalf("entry = %+v, %v; want stored and verified", ent, ok)
			}
		})
	}
	for name, chk := range map[string]Check{
		"wrong sha512":              {SHA512: sha512Hex([]byte("other"))},
		"wrong sha1, right sha512":  {SHA512: sha512Hex(body), SHA1: sha1Hex([]byte("other"))},
		"right sha256, wrong sha1":  {SHA256: sum(body), SHA1: sha1Hex([]byte("other"))},
		"right sha1, wrong sha512":  {SHA1: sha1Hex(body), SHA512: sha512Hex([]byte("other"))},
		"right git id, wrong sha1":  {GitBlobSHA1: gitBlobHex(body), Size: int64(len(body)), SHA1: sha1Hex([]byte("other"))},
		"right sha512, wrong gitid": {SHA512: sha512Hex(body), GitBlobSHA1: strings.Repeat("0", 40), Size: int64(len(body))},
	} {
		t.Run(name, func(t *testing.T) {
			e := newEnv(t)
			if _, err := get(t, e, chk); !errors.Is(err, store.ErrIntegrity) {
				t.Fatalf("err = %v, want store.ErrIntegrity", err)
			}
			if _, ok := e.st.Lookup("pypi", "pkg.tgz"); ok {
				t.Fatal("a mismatching body was stored")
			}
		})
	}
	t.Run("malformed sha1", func(t *testing.T) {
		e := newEnv(t)
		if _, err := get(t, e, Check{SHA1: "xyz"}); !errors.Is(err, ErrIntegrityUnknown) {
			t.Fatalf("err = %v, want ErrIntegrityUnknown", err)
		}
		if n := len(e.ft.requests()); n != 0 {
			t.Fatalf("%d requests, want 0", n)
		}
	})
}

func gitBlobHex(b []byte) string {
	h := newGitBlobHash(int64(len(b)))
	_, _ = h.Write(b)
	return hex.EncodeToString(h.Sum(nil))
}

func TestCheckValidSideHashes(t *testing.T) {
	s512, s1 := sha512Hex([]byte("x")), sha1Hex([]byte("x"))
	for _, tc := range []struct {
		name string
		c    Check
		ok   bool
	}{
		{"sha512", Check{SHA512: s512}, true},
		{"sha1", Check{SHA1: s1}, true},
		{"upper", Check{SHA512: strings.ToUpper(s512), SHA1: strings.ToUpper(s1)}, true},
		{"sha512 short", Check{SHA512: s512[:126]}, false},
		{"sha512 not hex", Check{SHA512: strings.Repeat("g", 128)}, false},
		{"sha1 long", Check{SHA1: s1 + "00"}, false},
		{"sha1 not hex", Check{SHA1: "xyz"}, false},
		{"sha256 with a bad sha1", Check{SHA256: "ab", SHA1: "xyz"}, false},
		{"sha512 negative max", Check{SHA512: s512, MaxSize: -1}, false},
	} {
		if got := tc.c.valid(); got != tc.ok {
			t.Errorf("%s: valid() = %v, want %v", tc.name, got, tc.ok)
		}
	}
}

func TestSameCheckComparesSideHashes(t *testing.T) {
	a := Check{SHA256: "a", GitBlobSHA1: "b", SHA512: "c", SHA1: "d", Size: 1, MaxSize: 2}
	if !sameCheck(a, a) {
		t.Fatal("a check differs from itself")
	}
	up := a
	up.SHA512, up.SHA1 = "C", "D"
	if !sameCheck(a, up) {
		t.Fatal("case matters")
	}
	for name, change := range map[string]func(*Check){
		"sha512": func(c *Check) { c.SHA512 = "x" },
		"sha1":   func(c *Check) { c.SHA1 = "x" },
	} {
		b := a
		change(&b)
		if sameCheck(a, b) {
			t.Errorf("%s: checks with different side hashes are the same", name)
		}
	}
}

func TestCheckSideHashOnUnverifiedHit(t *testing.T) {
	body := []byte("unpublished tarball")
	e := newCacheEnv(t, func(r *http.Request) (*http.Response, error) { return respond(r, 200, string(body)), nil })
	ctx := context.Background()
	src := unverifiedSource(true)
	s, err := e.cache.ArtifactUnverified(ctx, src, "f", fileURL, store.OriginOnDemand)
	if _, err := readAll(t, s, err); err != nil {
		t.Fatal(err)
	}
	other := []byte("other")
	for name, chk := range map[string]Check{
		"wrong sha512":             {SHA512: sha512Hex(other)},
		"wrong sha1":               {SHA1: sha1Hex(other)},
		"right sha256, wrong sha1": {SHA256: sum(body), SHA1: sha1Hex(other)},
		"right sha512, wrong sha1": {SHA512: sha512Hex(body), SHA1: sha1Hex(other)},
	} {
		_, err := e.cache.ArtifactChecked(ctx, src, "f", fileURL, chk, store.OriginOnDemand)
		if !errors.Is(err, ErrUnverifiedMismatch) {
			t.Fatalf("%s: err = %v, want ErrUnverifiedMismatch", name, err)
		}
		if ent, _ := e.st.Lookup("pypi", "f"); !ent.Unverified {
			t.Fatalf("%s: a mismatch marked the entry verified", name)
		}
	}
	s, err = e.cache.ArtifactChecked(ctx, src, "f", fileURL, Check{SHA512: sha512Hex(body)}, store.OriginOnDemand)
	if got, err := readAll(t, s, err); err != nil || !bytes.Equal(got, body) {
		t.Fatalf("got %q, %v", got, err)
	}
	if ent, _ := e.st.Lookup("pypi", "f"); ent.Unverified {
		t.Fatal("entry still unverified after a matching SHA-512 hit")
	}
	if n := len(e.ft.requests()); n != 1 {
		t.Fatalf("%d requests, want 1", n)
	}
}

func TestCheckAllHashesOnUnverifiedHit(t *testing.T) {
	body := []byte("unpublished tarball")
	e := newCacheEnv(t, func(r *http.Request) (*http.Response, error) { return respond(r, 200, string(body)), nil })
	ctx := context.Background()
	src := unverifiedSource(true)
	s, err := e.cache.ArtifactUnverified(ctx, src, "f", fileURL, store.OriginOnDemand)
	if _, err := readAll(t, s, err); err != nil {
		t.Fatal(err)
	}
	chk := Check{SHA256: sum(body), SHA512: sha512Hex(body), SHA1: sha1Hex(body), GitBlobSHA1: gitBlobHex(body), Size: int64(len(body))}
	s, err = e.cache.ArtifactChecked(ctx, src, "f", fileURL, chk, store.OriginOnDemand)
	if got, err := readAll(t, s, err); err != nil || !bytes.Equal(got, body) {
		t.Fatalf("got %q, %v", got, err)
	}
	if ent, _ := e.st.Lookup("pypi", "f"); ent.Unverified {
		t.Fatal("entry still unverified after every hash matched")
	}
}
