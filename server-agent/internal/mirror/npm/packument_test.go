// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package npm

import (
	"bytes"
	"encoding/json"
	"errors"
	"net/http"
	"op-ai-server-agent/internal/mirror"
	"op-ai-server-agent/internal/mirror/store"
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
		for _, marker := range []string{`\u0000op-mirror`, `\u0000OP-Mirror`, `\u0000\u006fp-mirror`, `\U0000`, `x\u0000y`, `http://mirror.invalid/npmjs/x`, `//MIRROR.Invalid/`} {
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
	if got := absolutize([]byte(`{"tarball":"\u0000op-mirror\u0000/`+NotMirroredPath+`"}`), "npmjs", testClientBase); string(got) != `{"tarball":"`+testClientBase+NotMirroredPath+`"}` {
		t.Fatalf("not mirrored: %s", got)
	}
	if strings.Contains(string(a.body), `\u0000`) || strings.Contains(string(a.body), FallbackHost) {
		t.Fatalf("answer still carries a stored form: %s", a.body)
	}
	// A base that itself starts with the fallback base is inserted once.
	odd := fallbackBase("npmjs") + "x/npmjs/"
	stored := []byte(`{"a":"\u0000op-mirror\u0000/f.tgz","b":"` + fallbackBase("npmjs") + `g.tgz"}`)
	if got := string(absolutize(stored, "npmjs", odd)); got != `{"a":"`+odd+`f.tgz","b":"`+odd+`g.tgz"}` {
		t.Fatalf("base re-scanned: %s", got)
	}
}

// TestPeerFillFallbackForm: a packument a peer fill stored as the holder
// answered it (tarball URLs below http://mirror.invalid/<source>/) is
// answered below the request's base, and its tarballs are found in it. The
// fallback base of another source is not a stored form.
func TestPeerFillFallbackForm(t *testing.T) {
	e := newNpmEnv(t)
	other := demoVersion("1.1.0", demoTgz110)
	other.tarball = "http://" + FallbackHost + "/other/demo-pkg/-/demo-pkg-1.1.0.tgz"
	// What the holder answers a peer (no base: the fallback form), plus a
	// version below another source's fallback base.
	v100 := demoVersion("1.0.0", demoTgz100)
	v100.tarball = fallbackBase("npmjs") + demoTgzPath
	held := fullDoc(demoName, map[string]version{"1.0.0": v100, "1.1.0": other})
	stored, err := rewriteTarballs(fullDoc(demoName, map[string]version{"1.0.0": demoVersion("1.0.0", demoTgz100)}), demoName, testBaseURL(t))
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Contains(absolutize(stored, "npmjs", fallbackBase("npmjs")), []byte(`"tarball":"`+v100.tarball+`"`)) {
		t.Fatalf("the holder's answer is not the fixture's form: %s", absolutize(stored, "npmjs", fallbackBase("npmjs")))
	}
	if !bytes.Contains(held, []byte(`"http://mirror.invalid/npmjs/demo-pkg/-/demo-pkg-1.0.0.tgz"`)) || bytes.Contains(held, encodedSentinel) {
		t.Fatalf("fixture not in the fallback form: %s", held)
	}
	w, err := e.st.Begin(e.src.Name, demoName, store.KindMeta)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := w.Write(held); err != nil {
		t.Fatal(err)
	}
	if _, err := w.Commit(map[string]string{mirror.MetaContentType: "application/json"}, store.OriginPrefill, ""); err != nil {
		t.Fatal(err)
	}

	a := e.get(demoName)
	wantStatus(t, a, http.StatusOK)
	dists := rawDists(t, a.body)
	if got, want := tarballOf(t, dists["1.0.0"]), testClientBase+demoTgzPath; got != want {
		t.Fatalf("tarball %q, want %q", got, want)
	}
	if got := tarballOf(t, dists["1.1.0"]); got != other.tarball {
		t.Fatalf("another source's fallback form rewritten: %q", got)
	}
	if bytes.Contains(a.body, []byte("http://"+FallbackHost+"/npmjs/")) {
		t.Fatalf("fallback form left in the answer: %s", a.body)
	}
	// Without a valid base the fallback form stays.
	if got := tarballOf(t, rawDists(t, e.get(demoName, mirror.HeaderBase, "").body)["1.0.0"]); got != fallbackBase("npmjs")+demoTgzPath {
		t.Fatalf("no base: %q", got)
	}

	e.up.reset()
	b := e.get(demoTgzPath)
	wantStatus(t, b, http.StatusOK)
	if !bytes.Equal(b.body, demoTgz100) || !e.stored(demoTgzPath) {
		t.Fatalf("tarball %q, stored %v", b.body, e.stored(demoTgzPath))
	}
	if got := e.up.seen(); len(got) != 1 || !strings.HasPrefix(got[0], demoTgzPath+" ") {
		t.Fatalf("upstream saw %q, want the tarball only", got)
	}
	// Below another source's fallback base: not listed, no request (the
	// held copy is fresh).
	e.up.reset()
	wantPlain404(t, e.get("demo-pkg/-/demo-pkg-1.1.0.tgz"))
	if n := e.up.count(); n != 0 {
		t.Fatalf("not listed tarball made %d requests", n)
	}
}
