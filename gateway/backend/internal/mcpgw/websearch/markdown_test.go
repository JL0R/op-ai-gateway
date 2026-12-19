// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package websearch

import (
	"bytes"
	"net/url"
	"strings"
	"testing"
)

func TestHTMLToMarkdownFixtures(t *testing.T) {
	base, _ := url.Parse("https://example.com/blog/post")
	cases := []struct{ name, title string }{
		{"article", "Field Notes on Caching"},
		{"table", "Sizes"},
		{"nav_heavy", "Nav heavy"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			title, md, err := HTMLToMarkdown(bytes.NewReader(fixture(t, c.name+".html")), "text/html", base)
			if err != nil {
				t.Fatal(err)
			}
			if title != c.title {
				t.Errorf("title = %q, want %q", title, c.title)
			}
			want := strings.TrimRight(string(fixture(t, c.name+".md")), "\n")
			if md != want {
				t.Errorf("markdown mismatch\n--- got ---\n%s\n--- want ---\n%s", md, want)
			}
			for _, banned := range []string{"alert(1)", "window.track", "color: red", "Subscribe", "Sidebar ad", "Footer links", "Enable JavaScript", "Site Name"} {
				if strings.Contains(md, banned) {
					t.Errorf("markdown contains dropped content %q", banned)
				}
			}
		})
	}
}

func TestCharsetDecoding(t *testing.T) {
	for _, c := range []struct{ name, ct string }{
		{"latin1.html", "text/html; charset=iso-8859-1"},
		{"meta_charset.html", "text/html"},
	} {
		t.Run(c.name, func(t *testing.T) {
			_, md, err := HTMLToMarkdown(bytes.NewReader(fixture(t, c.name)), c.ct, nil)
			if err != nil {
				t.Fatal(err)
			}
			if !strings.Contains(md, "Größe") {
				t.Errorf("markdown = %q, want it to contain Größe", md)
			}
			if c.name == "latin1.html" {
				if want := strings.TrimRight(string(fixture(t, "latin1.md")), "\n"); md != want {
					t.Errorf("markdown = %q, want %q", md, want)
				}
			}
		})
	}
}

func TestHTMLToMarkdownEdgeCases(t *testing.T) {
	conv := func(h string) string {
		_, md, err := HTMLToMarkdown(strings.NewReader(h), "text/html; charset=utf-8", nil)
		if err != nil {
			t.Fatal(err)
		}
		return md
	}
	if got := conv(""); got != "" {
		t.Errorf("empty document = %q", got)
	}
	if got := conv("<p>a<p>b"); got != "a\n\nb" {
		t.Errorf("unclosed paragraphs = %q", got)
	}
	// a relative link without a base is dropped to its text
	if got := conv(`<p><a href="/x">t</a></p>`); got != "t" {
		t.Errorf("relative link without base = %q", got)
	}
	// inert subtrees never supply the page's content
	if got := conv("<template><main>TEMPLATE</main></template><main hidden>HIDDEN</main><main>REAL</main>"); got != "REAL" {
		t.Errorf("main in a template = %q, want REAL", got)
	}
	if got := conv("<aside><article><p>Teaser</p></article></aside><div><h1>Story</h1><p>Real body</p></div>"); got != "# Story\n\nReal body" {
		t.Errorf("article in an aside = %q", got)
	}
	if got := conv("<nav><main>NAV</main></nav><header><article>HEAD</article></header><article><p>Body</p></article>"); got != "Body" {
		t.Errorf("main in a nav = %q", got)
	}
	// a page nested beyond the parser's limit falls back to its text
	deep := strings.Repeat("<div>", 600) + "deep text<script>x()</script>" + strings.Repeat("</div>", 600)
	if got := conv(deep); got != "deep text" {
		t.Errorf("deeply nested page = %q, want its text", got)
	}
	// control characters never reach the output
	if got := conv("<p>a&#27;[31mb&#1;c</p><pre>x\x1by</pre>"); strings.ContainsAny(got, "\x1b\x01") {
		t.Errorf("control characters survive: %q", got)
	}
	// a fence inside code never ends the block early
	if got := conv("<pre>a ``` b</pre>"); got != "````\na ``` b\n````" {
		t.Errorf("fence = %q", got)
	}
}

func TestPageText(t *testing.T) {
	text := strings.Repeat("ä", 25)
	page, next, more := pageText(text, 0, 10)
	if len([]rune(page)) != 10 || next != 10 || !more {
		t.Errorf("first page = %d runes, next %d, more %v", len([]rune(page)), next, more)
	}
	page, next, more = pageText(text, 20, 10)
	if len([]rune(page)) != 5 || next != 25 || more {
		t.Errorf("last page = %d runes, next %d, more %v", len([]rune(page)), next, more)
	}
	if page, next, more = pageText("ab", 0, 10); page != "ab" || next != 2 || more {
		t.Errorf("short text = %q %d %v", page, next, more)
	}
	if page, next, more = pageText(text, 99, 10); page != "" || next != 25 || more {
		t.Errorf("past the end = %q %d %v", page, next, more)
	}
}

// stripControl drops C0 controls (but tab and line feed), DEL and the C1
// controls (U+0080 to U+009F, among them the 8-bit CSI U+009B).
func TestStripControl(t *testing.T) {
	for in, want := range map[string]string{
		"plain\ttext\n":             "plain\ttext\n",
		"a\x1b[31mb\x01c\r":         "a[31mbc",
		"del\x7f!":                  "del!",
		"csi\u009b31m c1\u0085!":    "csi31m c1!",
		"keep \u00a0 \u00e4 \u20ac": "keep \u00a0 \u00e4 \u20ac",
	} {
		if got := stripControl(in); got != want {
			t.Errorf("stripControl(%q) = %q, want %q", in, got, want)
		}
	}
}
