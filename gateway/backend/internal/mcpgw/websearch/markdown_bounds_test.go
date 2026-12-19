// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package websearch

import (
	"fmt"
	"runtime"
	"strings"
	"testing"
	"time"
)

// Hostile pages must cost bounded output, memory and time. The bounds below
// are generous (the fixed converter stays far below them); the unbounded
// converter produced hundreds of MB of output and GBs of allocations for the
// same inputs.
const (
	hostileAllocBound = 256 << 20
	hostileTimeBound  = 10 * time.Second
)

// convertBounded converts h and fails the test when the result, the bytes
// allocated or the time taken exceed the hostile-page bounds.
func convertBounded(t *testing.T, h string) string {
	t.Helper()
	var before, after runtime.MemStats
	runtime.GC()
	runtime.ReadMemStats(&before)
	start := time.Now()
	_, md, err := HTMLToMarkdown(strings.NewReader(h), "text/html; charset=utf-8", nil)
	took := time.Since(start)
	runtime.ReadMemStats(&after)
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("%d bytes of HTML: %d bytes of Markdown, %d KB allocated, %v", len(h), len(md), (after.TotalAlloc-before.TotalAlloc)>>10, took)
	if limit := maxMarkdownBytes + len(truncatedConvertMsg) + 2; len(md) > limit {
		t.Errorf("markdown is %d bytes, want at most %d", len(md), limit)
	}
	if alloc := after.TotalAlloc - before.TotalAlloc; alloc > hostileAllocBound {
		t.Errorf("conversion allocated %d MB, want at most %d MB", alloc>>20, hostileAllocBound>>20)
	}
	if took > hostileTimeBound {
		t.Errorf("conversion took %v, want at most %v", took, hostileTimeBound)
	}
	return md
}

func TestHTMLToMarkdownHostileWideTable(t *testing.T) {
	// one 10 000-cell row and 10 000 one-cell rows: padding every row to the
	// widest made 130 KB of HTML into 300 MB of Markdown
	h := "<table><tr>" + strings.Repeat("<td>", 10000) + strings.Repeat("<tr><td>x", 10000)
	md := convertBounded(t, h)
	lines := strings.Split(md, "\n")
	if got := strings.Count(lines[0], " | ") + 1; got != maxTableColumns {
		t.Errorf("header has %d columns, want the cap %d", got, maxTableColumns)
	}
	if !strings.Contains(md, "\n| x |\n") {
		t.Errorf("a one-cell body row is padded: %q", lines[2])
	}
}

func TestHTMLToMarkdownHostileNestedQuotes(t *testing.T) {
	// 500 nested blockquotes around 20 000 lines: re-prefixing the rendered
	// subtree at every level churned 10 GB
	h := strings.Repeat("<blockquote>", 500) + strings.Repeat("x<br>", 20000)
	md := convertBounded(t, h)
	if !strings.HasPrefix(md, strings.Repeat("> ", 500)+"x\n") {
		t.Errorf("the first line does not carry the 500 quote prefixes: %.80q", md)
	}
	if !strings.HasSuffix(md, truncatedConvertMsg) {
		t.Errorf("an output cut at the budget lacks the trailer: ...%q", md[max(0, len(md)-80):])
	}
}

func TestHTMLToMarkdownHostileNestedLists(t *testing.T) {
	h := strings.Repeat("<ul><li>", 250) + strings.Repeat("x<br>", 20000)
	md := convertBounded(t, h)
	if !strings.HasPrefix(md, strings.Repeat("- ", 250)+"x\n"+strings.Repeat("  ", 250)+"x\n") {
		t.Errorf("nested list lines lost their markers or indent: %.80q", md)
	}
	if !strings.HasSuffix(md, truncatedConvertMsg) {
		t.Errorf("an output cut at the budget lacks the trailer")
	}
}

func TestHTMLToMarkdownHostileFormattingReconstruction(t *testing.T) {
	// formatting elements left open after a closed paragraph are cloned by the
	// parser into every later paragraph: 200 KB of HTML became 10 million nodes
	var sb strings.Builder
	sb.WriteString("<p>")
	for i := range 400 {
		fmt.Fprintf(&sb, "<b a=%d>", i)
	}
	sb.WriteString("</p>")
	for sb.Len() < 200<<10 {
		sb.WriteString("<p>x</p>")
	}
	md := convertBounded(t, sb.String())
	if !strings.HasPrefix(md, "x\nx\n") {
		t.Errorf("the page's text is lost: %.80q", md)
	}
}

func TestHTMLToMarkdownHostileNestedInline(t *testing.T) {
	// every nested inline element copied its whole rendered content again
	h := "<p>" + strings.Repeat("<b><i>", 250) + strings.Repeat("word ", 200000)
	md := convertBounded(t, h)
	if !strings.HasPrefix(md, strings.Repeat("***", maxInlineNesting/2)) {
		t.Errorf("the outer emphasis is lost: %.80q", md)
	}
}

func TestHTMLToMarkdownLargePageIsCut(t *testing.T) {
	h := "<main><p>first</p>" + strings.Repeat("<p>x", (maxConvertHTMLBytes/4)+1000) + "<p>LAST"
	md := convertBounded(t, h)
	if !strings.HasPrefix(md, "first\n\nx\n\nx") {
		t.Errorf("the page start is lost: %.80q", md)
	}
	if strings.Contains(md, "LAST") || !strings.HasSuffix(md, "\n\n"+truncatedConvertMsg) {
		t.Errorf("HTML past the conversion cap was converted, or the trailer is missing: ...%q", md[max(0, len(md)-80):])
	}
}

func TestHTMLToMarkdownTableColumns(t *testing.T) {
	conv := func(h string) string {
		_, md, err := HTMLToMarkdown(strings.NewReader(h), "text/html; charset=utf-8", nil)
		if err != nil {
			t.Fatal(err)
		}
		return md
	}
	// the header is padded to the widest row, body rows keep their own cells
	if got, want := conv("<table><tr><td>a<tr><td>b<td>c<td>d<tr><td>e</table>"),
		"| a |  |  |\n| --- | --- | --- |\n| b | c | d |\n| e |"; got != want {
		t.Errorf("table = %q, want %q", got, want)
	}
	wide := "<table><tr>" + strings.Repeat("<td>c", 100) + "</table>"
	if got := strings.Count(conv(wide), "| c "); got != maxTableColumns {
		t.Errorf("a 100-column row kept %d cells, want %d", got, maxTableColumns)
	}
}

func TestHTMLToMarkdownNesting(t *testing.T) {
	conv := func(h string) string {
		_, md, err := HTMLToMarkdown(strings.NewReader(h), "text/html; charset=utf-8", nil)
		if err != nil {
			t.Fatal(err)
		}
		return md
	}
	for _, c := range []struct{ in, want string }{
		{"<p>a</p><blockquote><p>b</p><p>c</p></blockquote><p>d</p>", "a\n\n> b\n>\n> c\n\nd"},
		{"<blockquote><blockquote><p>a</p><p>b</p></blockquote></blockquote>", "> > a\n> >\n> > b"},
		{"<ul><li>a<ul><li>b</li><li>c</li></ul></li><li>d</li></ul>", "- a\n  - b\n  - c\n- d"},
		{"<ol><li>a</li><li></li><li>b<br>c</li></ol>", "1. a\n2. b\n   c"},
		{"<ul><li><ul><li>x</li></ul></li></ul>", "- - x"},
		{"<ul><li><blockquote><p>a</p><p>b</p></blockquote></li></ul>", "- > a\n  >\n  > b"},
		{"<blockquote><ul><li>a</li><li><pre>x\n\ny</pre></li></ul></blockquote>", "> - a\n> - ```\n>   x\n>\n>   y\n>   ```"},
		{"<ul><li><pre>x\n\ny</pre></li></ul>", "- ```\n  x\n\n  y\n  ```"},
		{"<p>a</p><ul><li>b</li></ul><ul><li>c</li></ul>", "a\n\n- b\n\n- c"},
	} {
		if got := conv(c.in); got != c.want {
			t.Errorf("%s\n got %q\nwant %q", c.in, got, c.want)
		}
	}
}
