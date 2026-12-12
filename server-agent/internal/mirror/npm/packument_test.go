// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package npm

import (
	"bytes"
	"encoding/json"
	"errors"
	"net/http"
	"net/url"
	"op-ai-server-agent/internal/mirror"
	"strings"
	"testing"
)

// testBaseURL is the parsed base of the test source.
func testBaseURL(t *testing.T) baseURL {
	t.Helper()
	b, err := parseBase(testBase)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

// rawDists decodes a packument's versions.*.dist objects into their raw
// members.
func rawDists(t *testing.T, body []byte) map[string]map[string]json.RawMessage {
	t.Helper()
	var doc struct {
		Versions map[string]struct {
			Dist map[string]json.RawMessage `json:"dist"`
		} `json:"versions"`
	}
	if err := json.Unmarshal(body, &doc); err != nil {
		t.Fatalf("packument %q: %v", body, err)
	}
	out := map[string]map[string]json.RawMessage{}
	for v, ver := range doc.Versions {
		out[v] = ver.Dist
	}
	return out
}

func tarballOf(t *testing.T, dist map[string]json.RawMessage) string {
	t.Helper()
	var s string
	if err := json.Unmarshal(dist["tarball"], &s); err != nil {
		t.Fatalf("tarball %q: %v", dist["tarball"], err)
	}
	return s
}

func TestRewriteKeepsHashes(t *testing.T) {
	up := fullDoc(demoName, map[string]version{"1.0.0": demoVersion("1.0.0", demoTgz100), "1.1.0": demoVersion("1.1.0", demoTgz110)})
	out, err := rewriteTarballs(up, demoName, testBaseURL(t))
	if err != nil {
		t.Fatal(err)
	}
	upDists, outDists := rawDists(t, up), rawDists(t, out)
	if len(outDists) != 2 {
		t.Fatalf("versions %v", outDists)
	}
	for v, ud := range upDists {
		od := outDists[v]
		for _, k := range []string{"integrity", "shasum", "signatures"} {
			if !bytes.Equal(ud[k], od[k]) {
				t.Errorf("%s %s = %s, want %s", v, k, od[k], ud[k])
			}
		}
		if got, want := tarballOf(t, od), sentinel+"demo-pkg/-/demo-pkg-"+v+".tgz"; got != want {
			t.Errorf("%s tarball %q, want %q", v, got, want)
		}
	}
	if !bytes.Contains(out, []byte(`"tarball":"\u0000op-mirror\u0000/demo-pkg/-/demo-pkg-1.0.0.tgz"`)) {
		t.Fatalf("stored body %s", out)
	}
	// Every other member is kept, HTML characters unescaped.
	if !bytes.Contains(out, []byte(`"description":"A <demo> & package"`)) {
		t.Fatalf("description not kept: %s", out)
	}
}

func TestPackumentTarballRewriteEdges(t *testing.T) {
	base := testBaseURL(t)
	notMirrored := sentinel + NotMirroredPath
	tests := []struct{ tarball, want string }{
		{"https://evil.example/demo-pkg/-/x.tgz", notMirrored},
		{"https://registry.npmjs.org/other/-/x.tgz", notMirrored},
		{"https://registry.npmjs.org/demo-pkg/-/../x.tgz", notMirrored},
		{"https://registry.npmjs.org/demo-pkg/-/x.zip", notMirrored},
		{"https://registry.npmjs.org/demo-pkg/-/a%2fb.tgz", notMirrored},
		{"https://registry.npmjs.org/demo-pkg/-/x.tgz?y=1", notMirrored},
		{"https://user@registry.npmjs.org/demo-pkg/-/x.tgz", notMirrored},
		{"ftp://registry.npmjs.org/demo-pkg/-/x.tgz", notMirrored},
		{"http://registry.npmjs.org/demo-pkg/-/demo-pkg-0.1.0.tgz", sentinel + "demo-pkg/-/demo-pkg-0.1.0.tgz"},
		{"https://REGISTRY.npmjs.org:443/demo-pkg/-/demo-pkg-1.0.0.tgz", sentinel + "demo-pkg/-/demo-pkg-1.0.0.tgz"},
	}
	for _, tc := range tests {
		t.Run(tc.tarball, func(t *testing.T) {
			v := demoVersion("1.0.0", demoTgz100)
			v.tarball = tc.tarball
			out, err := rewriteTarballs(fullDoc(demoName, map[string]version{"1.0.0": v}), demoName, base)
			if err != nil {
				t.Fatal(err)
			}
			if got := tarballOf(t, rawDists(t, out)["1.0.0"]); got != tc.want {
				t.Fatalf("tarball %q, want %q", got, tc.want)
			}
		})
	}
	t.Run("scoped", func(t *testing.T) {
		out, err := rewriteTarballs(fullDoc(scopedName, map[string]version{"1.0.0": scopedVersion()}), scopedName, base)
		if err != nil {
			t.Fatal(err)
		}
		if got, want := tarballOf(t, rawDists(t, out)["1.0.0"]), sentinel+"@demo/scoped/-/scoped-1.0.0.tgz"; got != want {
			t.Fatalf("tarball %q, want %q", got, want)
		}
	})
	t.Run("marker in the body", func(t *testing.T) {
		for _, marker := range []string{`\u0000op-mirror`, `\u0000OP-Mirror`} {
			doc := bytes.Replace(fullDoc(demoName, map[string]version{"1.0.0": demoVersion("1.0.0", demoTgz100)}),
				[]byte(`A <demo> & package`), []byte(`a `+marker+` text`), 1)
			if _, err := rewriteTarballs(doc, demoName, base); !errors.Is(err, mirror.ErrUpstream) {
				t.Fatalf("%s: err %v, want ErrUpstream", marker, err)
			}
		}
	})
	t.Run("another name", func(t *testing.T) {
		doc := fullDoc("other", map[string]version{"1.0.0": demoVersion("1.0.0", demoTgz100)})
		if _, err := rewriteTarballs(doc, demoName, base); !errors.Is(err, mirror.ErrUpstream) {
			t.Fatalf("err %v, want ErrUpstream", err)
		}
	})
	t.Run("not a packument", func(t *testing.T) {
		for _, doc := range []string{`[]`, `{"name":"demo-pkg","versions":[]}`, `{"name":"demo-pkg","versions":{"1.0.0":{"dist":{"tarball":1}}}}`, `{`} {
			if _, err := rewriteTarballs([]byte(doc), demoName, base); !errors.Is(err, mirror.ErrUpstream) {
				t.Fatalf("%s: err %v, want ErrUpstream", doc, err)
			}
		}
	})
}

func TestAbsolutize(t *testing.T) {
	e := newNpmEnv(t)
	tarball := func(a answer) string {
		t.Helper()
		wantStatus(t, a, http.StatusOK)
		return tarballOf(t, rawDists(t, a.body)["1.0.0"])
	}
	want := testClientBase + "demo-pkg/-/demo-pkg-1.0.0.tgz"
	a := e.get(demoName)
	if !bytes.Contains(a.body, []byte(`"tarball":"`+want+`"`)) {
		t.Fatalf("valid base: %s", a.body)
	}
	fallback := "http://" + FallbackHost + "/npmjs/demo-pkg/-/demo-pkg-1.0.0.tgz"
	if got := tarball(e.get(demoName, mirror.HeaderBase, "")); got != fallback {
		t.Fatalf("no base: %q, want %q", got, fallback)
	}
	if got := tarball(e.get(demoName, mirror.HeaderBase, "http://x/other/")); got != fallback {
		t.Fatalf("invalid base: %q, want %q", got, fallback)
	}
	// A not mirrored tarball points at the 404 path below the base.
	if got := absolutize([]byte(`{"tarball":"\u0000op-mirror\u0000/`+NotMirroredPath+`"}`), testClientBase); string(got) != `{"tarball":"`+testClientBase+NotMirroredPath+`"}` {
		t.Fatalf("not mirrored: %s", got)
	}
	if _, err := url.Parse(want); err != nil || strings.Contains(string(a.body), `\u0000`) {
		t.Fatalf("answer still carries the marker: %s", a.body)
	}
}
