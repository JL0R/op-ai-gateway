package ociimage

import (
	"crypto/sha256"
	"encoding/hex"
	"strings"
	"testing"
)

func TestNormalizePlatform(t *testing.T) {
	cases := []struct {
		in   Platform
		want Platform
		ok   bool
	}{
		{Platform{"linux", "amd64", ""}, Platform{"linux", "amd64", ""}, true},
		{Platform{"linux", "arm64", "v8"}, Platform{"linux", "arm64", ""}, true},
		{Platform{"linux", "arm64", ""}, Platform{"linux", "arm64", ""}, true},
		{Platform{"linux", "arm", "v7"}, Platform{}, false},
		{Platform{"linux", "amd64", "v2"}, Platform{}, false},
		{Platform{"windows", "amd64", ""}, Platform{}, false},
		{Platform{"unknown", "unknown", ""}, Platform{}, false},
	}
	for _, c := range cases {
		got, ok := NormalizePlatform(c.in)
		if ok != c.ok || (ok && got != c.want) {
			t.Errorf("NormalizePlatform(%+v) = %+v, %v", c.in, got, ok)
		}
	}
}

func TestCanonicalIndexIsDeterministic(t *testing.T) {
	amd := PlatformImage{Platform: Platform{"linux", "amd64", ""}, Manifest: Descriptor{MediaType: "application/vnd.oci.image.manifest.v1+json", Digest: "sha256:aa", Size: 10}}
	arm := PlatformImage{Platform: Platform{"linux", "arm64", ""}, Manifest: Descriptor{MediaType: "application/vnd.oci.image.manifest.v1+json", Digest: "sha256:bb", Size: 20}}
	raw1, d1 := CanonicalIndex([]PlatformImage{amd, arm})
	raw2, d2 := CanonicalIndex([]PlatformImage{arm, amd})
	if string(raw1) != string(raw2) || d1 != d2 {
		t.Fatalf("not deterministic:\n%s\n%s", raw1, raw2)
	}
	want := `{"schemaVersion":2,"mediaType":"application/vnd.oci.image.index.v1+json","manifests":[` +
		`{"mediaType":"application/vnd.oci.image.manifest.v1+json","digest":"sha256:aa","size":10,"platform":{"os":"linux","architecture":"amd64"}},` +
		`{"mediaType":"application/vnd.oci.image.manifest.v1+json","digest":"sha256:bb","size":20,"platform":{"os":"linux","architecture":"arm64"}}]}`
	if string(raw1) != want {
		t.Fatalf("raw = %s", raw1)
	}
	sum := sha256.Sum256(raw1)
	if d1 != "sha256:"+hex.EncodeToString(sum[:]) {
		t.Fatalf("digest = %s", d1)
	}
}

func TestLayoutIndexJSON(t *testing.T) {
	got := string(LayoutIndexJSON("sha256:abc", 123))
	want := `{"schemaVersion":2,"mediaType":"application/vnd.oci.image.index.v1+json","manifests":[{"mediaType":"application/vnd.oci.image.index.v1+json","digest":"sha256:abc","size":123}]}`
	if got != want {
		t.Fatalf("got %s", got)
	}
}

func TestBytesAndError(t *testing.T) {
	p := PlatformImage{Manifest: Descriptor{Size: 1}, Config: Descriptor{Size: 2}, Layers: []Descriptor{{Size: 4}, {Size: 8}}}
	if p.Bytes() != 15 {
		t.Fatalf("Bytes = %d", p.Bytes())
	}
	if (&ImageError{Code: CodeNoPlatform}).Error() != "image.no_platform" {
		t.Fatal("error text")
	}
}

func TestCanonicalIndexEmptyIsAnArray(t *testing.T) {
	raw, _ := CanonicalIndex(nil)
	if !strings.Contains(string(raw), `"manifests":[]`) {
		t.Fatalf("raw = %s", raw)
	}
	raw, _ = CanonicalIndex([]PlatformImage{})
	if !strings.Contains(string(raw), `"manifests":[]`) {
		t.Fatalf("raw = %s", raw)
	}
}

func TestCanonicalIndexNormalisesArm64Variant(t *testing.T) {
	mk := func(variant string) PlatformImage {
		return PlatformImage{Platform: Platform{"linux", "arm64", variant}, Manifest: Descriptor{MediaType: "m", Digest: "sha256:bb", Size: 1}}
	}
	a, da := CanonicalIndex([]PlatformImage{mk("v8")})
	b, db := CanonicalIndex([]PlatformImage{mk("")})
	if string(a) != string(b) || da != db {
		t.Fatalf("v8 and empty variant differ:\n%s\n%s", a, b)
	}
}
