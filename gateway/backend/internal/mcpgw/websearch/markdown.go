// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package websearch

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"net/url"
	"strings"

	"golang.org/x/net/html"
	"golang.org/x/net/html/atom"
	"golang.org/x/net/html/charset"
)

// brMark stands for <br> while a run of inline nodes is built; whitespace is
// collapsed around it afterwards.
const brMark = "\x01"

// HTMLToMarkdown converts an HTML document to Markdown. The text is decoded
// with the charset of contentType or of a <meta> tag. The main content is the
// first <main>, else the first <article>, else the body minus header, footer
// and aside; scripts, styles, navigation and forms are always dropped. Links
// are made absolute against base. Headings, paragraphs, lists, links, code and
// tables are kept; everything else contributes its text only.
func HTMLToMarkdown(r io.Reader, contentType string, base *url.URL) (title, markdown string, err error) {
	cr, err := charset.NewReader(r, contentType)
	if errors.Is(err, io.EOF) {
		return "", "", nil // an empty document
	}
	if err != nil {
		return "", "", err
	}
	decoded, err := io.ReadAll(cr)
	if err != nil {
		return "", "", err
	}
	doc, err := html.Parse(bytes.NewReader(decoded))
	if err != nil {
		// e.g. nested deeper than the parser allows: keep the text
		return "", stripControl(tagStrippedText(decoded)), nil
	}
	if t := findElem(doc, atom.Title); t != nil {
		title = oneLine(nodeText(t))
	}
	m := &mdRenderer{base: base}
	root := m.findMain(doc, atom.Main)
	if root == nil {
		root = m.findMain(doc, atom.Article)
	}
	if root == nil {
		m.fallback = true
		if root = findElem(doc, atom.Body); root == nil {
			root = doc
		}
	}
	parts := make([]string, 0)
	for _, b := range m.blocks(root) {
		parts = append(parts, b.s)
	}
	return stripControl(title), stripControl(strings.Join(parts, "\n\n")), nil
}

// tagStrippedText is the fallback when the document cannot be parsed: the text
// tokens outside script, style and similar elements, one line each.
func tagStrippedText(data []byte) string {
	z := html.NewTokenizer(bytes.NewReader(data))
	var lines []string
	skip := 0
	for {
		switch z.Next() {
		case html.ErrorToken:
			return strings.Join(lines, "\n")
		case html.StartTagToken:
			if name, _ := z.TagName(); isInertTag(string(name)) {
				skip++
			}
		case html.EndTagToken:
			if name, _ := z.TagName(); isInertTag(string(name)) && skip > 0 {
				skip--
			}
		case html.TextToken:
			if skip == 0 {
				if t := oneLine(string(z.Text())); t != "" {
					lines = append(lines, t)
				}
			}
		}
	}
}

func isInertTag(name string) bool {
	switch name {
	case "script", "style", "noscript", "template", "svg", "head":
		return true
	}
	return false
}

type mdBlock struct{ s string }

type mdRenderer struct {
	base *url.URL
	// fallback is set when no <main> or <article> was found: header, footer and
	// aside are then dropped as page chrome.
	fallback bool
}

func findElem(n *html.Node, a atom.Atom) *html.Node {
	if n.Type == html.ElementNode && n.DataAtom == a {
		return n
	}
	for c := n.FirstChild; c != nil; c = c.NextSibling {
		if f := findElem(c, a); f != nil {
			return f
		}
	}
	return nil
}

func nodeText(n *html.Node) string {
	var sb strings.Builder
	var walk func(*html.Node)
	walk = func(x *html.Node) {
		if x.Type == html.TextNode {
			sb.WriteString(x.Data)
		}
		for c := x.FirstChild; c != nil; c = c.NextSibling {
			walk(c)
		}
	}
	walk(n)
	return sb.String()
}

func hasAttr(n *html.Node, key string) bool {
	for _, a := range n.Attr {
		if a.Key == key {
			return true
		}
	}
	return false
}

// findMain returns the first element a of the page that is not inside a
// subtree the renderer drops (so a <main> in a <template> or a card <article>
// in an <aside> is never the page's content).
func (m *mdRenderer) findMain(n *html.Node, a atom.Atom) *html.Node {
	if n.Type == html.ElementNode {
		if m.droppedAlways(n) || n.DataAtom == atom.Header || n.DataAtom == atom.Footer {
			return nil
		}
		if n.DataAtom == a {
			return n
		}
	}
	for c := n.FirstChild; c != nil; c = c.NextSibling {
		if f := m.findMain(c, a); f != nil {
			return f
		}
	}
	return nil
}

func (m *mdRenderer) dropped(n *html.Node) bool {
	switch n.DataAtom {
	case atom.Header, atom.Footer:
		return m.fallback
	}
	return m.droppedAlways(n)
}

func (m *mdRenderer) droppedAlways(n *html.Node) bool {
	switch n.DataAtom {
	case atom.Script, atom.Style, atom.Noscript, atom.Template, atom.Svg, atom.Iframe,
		atom.Nav, atom.Form, atom.Head, atom.Object, atom.Button, atom.Select, atom.Textarea,
		atom.Input, atom.Canvas, atom.Aside:
		return true
	}
	return hasAttr(n, "hidden")
}

func isBlockAtom(a atom.Atom) bool {
	switch a {
	case atom.Address, atom.Article, atom.Blockquote, atom.Body, atom.Dd, atom.Details, atom.Div,
		atom.Dl, atom.Dt, atom.Fieldset, atom.Figcaption, atom.Figure, atom.Footer, atom.H1, atom.H2,
		atom.H3, atom.H4, atom.H5, atom.H6, atom.Header, atom.Hr, atom.Li, atom.Main, atom.Ol, atom.P,
		atom.Pre, atom.Section, atom.Table, atom.Ul, atom.Summary, atom.Html:
		return true
	}
	return false
}

// blocks renders the children of n as a sequence of blocks; runs of inline
// nodes between block elements become one paragraph each.
func (m *mdRenderer) blocks(n *html.Node) []mdBlock {
	var out []mdBlock
	var run []*html.Node
	flush := func() {
		if len(run) > 0 {
			if t := m.inlineNodes(run); t != "" {
				out = append(out, mdBlock{s: t})
			}
			run = nil
		}
	}
	for c := n.FirstChild; c != nil; c = c.NextSibling {
		if c.Type == html.CommentNode {
			continue
		}
		if c.Type == html.ElementNode {
			if m.dropped(c) {
				continue
			}
			if isBlockAtom(c.DataAtom) {
				flush()
				out = append(out, m.block(c)...)
				continue
			}
		}
		run = append(run, c)
	}
	flush()
	return out
}

func (m *mdRenderer) block(n *html.Node) []mdBlock {
	switch n.DataAtom {
	case atom.H1, atom.H2, atom.H3, atom.H4, atom.H5, atom.H6:
		t := m.inlineNodes([]*html.Node{n})
		t = strings.Join(strings.Fields(t), " ")
		if t == "" {
			return nil
		}
		return []mdBlock{{s: strings.Repeat("#", int(n.Data[1]-'0')) + " " + t}}
	case atom.Hr:
		return []mdBlock{{s: "---"}}
	case atom.Pre:
		if s := m.codeBlock(n); s != "" {
			return []mdBlock{{s: s}}
		}
		return nil
	case atom.Ul, atom.Ol:
		if s := m.list(n); s != "" {
			return []mdBlock{{s: s}}
		}
		return nil
	case atom.Blockquote:
		inner := joinBlocks(m.blocks(n))
		if inner == "" {
			return nil
		}
		lines := strings.Split(inner, "\n")
		for i, l := range lines {
			lines[i] = strings.TrimRight("> "+l, " ")
		}
		return []mdBlock{{s: strings.Join(lines, "\n")}}
	case atom.Table:
		if s := m.table(n); s != "" {
			return []mdBlock{{s: s}}
		}
		return nil
	}
	return m.blocks(n)
}

func joinBlocks(bs []mdBlock) string {
	parts := make([]string, 0, len(bs))
	for _, b := range bs {
		parts = append(parts, b.s)
	}
	return strings.Join(parts, "\n\n")
}

func (m *mdRenderer) codeBlock(n *html.Node) string {
	var sb strings.Builder
	var walk func(*html.Node)
	lang := ""
	walk = func(x *html.Node) {
		switch {
		case x.Type == html.TextNode:
			sb.WriteString(x.Data)
		case x.Type == html.ElementNode && x.DataAtom == atom.Br:
			sb.WriteByte('\n')
		case x.Type == html.ElementNode && x.DataAtom == atom.Code && lang == "":
			for _, f := range strings.Fields(attr(x, "class")) {
				if l, ok := strings.CutPrefix(f, "language-"); ok {
					lang = l
				}
			}
		}
		for c := x.FirstChild; c != nil; c = c.NextSibling {
			walk(c)
		}
	}
	walk(n)
	text := strings.TrimRight(strings.TrimLeft(sb.String(), "\r\n"), " \t\r\n")
	if strings.TrimSpace(text) == "" {
		return ""
	}
	fence := strings.Repeat("`", max(3, longestBackticks(text)+1))
	return fence + lang + "\n" + text + "\n" + fence
}

func longestBackticks(s string) int {
	best, cur := 0, 0
	for _, r := range s {
		if r == '`' {
			cur++
			best = max(best, cur)
		} else {
			cur = 0
		}
	}
	return best
}

func (m *mdRenderer) list(n *html.Node) string {
	var items []string
	i := 0
	for li := n.FirstChild; li != nil; li = li.NextSibling {
		if li.Type != html.ElementNode || li.DataAtom != atom.Li || m.dropped(li) {
			continue
		}
		var lines []string
		for _, b := range m.blocks(li) {
			lines = append(lines, b.s)
		}
		body := strings.Join(lines, "\n")
		if strings.TrimSpace(body) == "" {
			continue
		}
		i++
		marker := "- "
		if n.DataAtom == atom.Ol {
			marker = fmt.Sprintf("%d. ", i)
		}
		ls := strings.Split(body, "\n")
		for j := range ls {
			if j == 0 {
				ls[j] = marker + ls[j]
			} else if ls[j] != "" {
				ls[j] = strings.Repeat(" ", len(marker)) + ls[j]
			}
		}
		items = append(items, strings.Join(ls, "\n"))
	}
	return strings.Join(items, "\n")
}

func (m *mdRenderer) table(n *html.Node) string {
	var rows [][]string
	var walk func(*html.Node)
	walk = func(x *html.Node) {
		for c := x.FirstChild; c != nil; c = c.NextSibling {
			if c.Type != html.ElementNode || m.dropped(c) {
				continue
			}
			switch c.DataAtom {
			case atom.Tr:
				var cells []string
				for d := c.FirstChild; d != nil; d = d.NextSibling {
					if d.Type == html.ElementNode && (d.DataAtom == atom.Td || d.DataAtom == atom.Th) {
						t := strings.Join(strings.Fields(strings.ReplaceAll(m.inlineNodes(childList(d)), brMark, " ")), " ")
						cells = append(cells, strings.ReplaceAll(t, "|", `\|`))
					}
				}
				if len(cells) > 0 {
					rows = append(rows, cells)
				}
			case atom.Thead, atom.Tbody, atom.Tfoot:
				walk(c)
			}
		}
	}
	walk(n)
	if len(rows) == 0 {
		return ""
	}
	width := 0
	for _, r := range rows {
		width = max(width, len(r))
	}
	line := func(r []string) string {
		cells := make([]string, width)
		for i := range cells {
			if i < len(r) {
				cells[i] = r[i]
			}
		}
		return "| " + strings.Join(cells, " | ") + " |"
	}
	sep := make([]string, width)
	for i := range sep {
		sep[i] = "---"
	}
	out := []string{line(rows[0]), "| " + strings.Join(sep, " | ") + " |"}
	for _, r := range rows[1:] {
		out = append(out, line(r))
	}
	return strings.Join(out, "\n")
}

func childList(n *html.Node) []*html.Node {
	var out []*html.Node
	for c := n.FirstChild; c != nil; c = c.NextSibling {
		out = append(out, c)
	}
	return out
}

// inlineNodes renders a run of nodes as one inline text: whitespace collapsed,
// a <br> kept as a line break.
func (m *mdRenderer) inlineNodes(ns []*html.Node) string {
	var sb strings.Builder
	for _, n := range ns {
		if n.Type == html.ElementNode && n.DataAtom != 0 && isBlockAtom(n.DataAtom) {
			// A heading handed in by block(): render its children.
			m.inlineChildren(n, &sb)
			continue
		}
		m.inline(n, &sb)
	}
	return tidyInline(sb.String())
}

func tidyInline(s string) string {
	for strings.Contains(s, "  ") {
		s = strings.ReplaceAll(s, "  ", " ")
	}
	parts := strings.Split(s, brMark)
	out := parts[:0]
	for _, p := range parts {
		if p = strings.TrimSpace(p); p != "" {
			out = append(out, p)
		}
	}
	return strings.Join(out, "\n")
}

func (m *mdRenderer) inlineChildren(n *html.Node, sb *strings.Builder) {
	for c := n.FirstChild; c != nil; c = c.NextSibling {
		m.inline(c, sb)
	}
}

func (m *mdRenderer) inline(n *html.Node, sb *strings.Builder) {
	switch n.Type {
	case html.TextNode:
		sb.WriteString(collapseSpace(n.Data))
		return
	case html.ElementNode:
	default:
		return
	}
	if m.dropped(n) {
		return
	}
	switch n.DataAtom {
	case atom.Br:
		sb.WriteString(brMark)
	case atom.Img:
		// images carry no text for the model
	case atom.A:
		inner := m.inlineText(n)
		href := m.resolve(attr(n, "href"))
		if strings.TrimSpace(inner) == "" || href == "" {
			sb.WriteString(inner)
		} else {
			wrapInline(sb, inner, "[", "]("+href+")")
		}
	case atom.Code, atom.Kbd, atom.Samp, atom.Tt:
		inner := m.inlineText(n)
		fence := strings.Repeat("`", longestBackticks(inner)+1)
		wrapInline(sb, strings.ReplaceAll(inner, brMark, " "), fence, fence)
	case atom.Strong, atom.B:
		wrapInline(sb, m.inlineText(n), "**", "**")
	case atom.Em, atom.I:
		wrapInline(sb, m.inlineText(n), "*", "*")
	default:
		if isBlockAtom(n.DataAtom) {
			sb.WriteString(" ")
			m.inlineChildren(n, sb)
			sb.WriteString(" ")
			return
		}
		m.inlineChildren(n, sb)
	}
}

func (m *mdRenderer) inlineText(n *html.Node) string {
	var sb strings.Builder
	m.inlineChildren(n, &sb)
	return sb.String()
}

// wrapInline writes inner between open and close, keeping the whitespace at
// its edges outside the markers (Markdown does not honor "** x**").
func wrapInline(sb *strings.Builder, inner, opening, closing string) {
	t := strings.TrimSpace(strings.ReplaceAll(inner, brMark, " "))
	if t == "" {
		sb.WriteString(" ")
		return
	}
	if strings.HasPrefix(inner, " ") {
		sb.WriteString(" ")
	}
	sb.WriteString(opening + t + closing)
	if strings.HasSuffix(inner, " ") {
		sb.WriteString(" ")
	}
}

func collapseSpace(s string) string {
	var sb strings.Builder
	sp := false
	for _, r := range s {
		switch r {
		case ' ', '\t', '\n', '\r', '\f':
			if !sp {
				sb.WriteByte(' ')
			}
			sp = true
		default:
			sb.WriteRune(r)
			sp = false
		}
	}
	return sb.String()
}

// resolve makes href absolute against the page URL. Only http and https links
// survive; fragments, mailto: and javascript: links come back empty.
func (m *mdRenderer) resolve(href string) string {
	href = strings.TrimSpace(href)
	if href == "" || strings.HasPrefix(href, "#") {
		return ""
	}
	u, err := url.Parse(href)
	if err != nil {
		return ""
	}
	if m.base != nil {
		u = m.base.ResolveReference(u)
	}
	if (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return ""
	}
	u.User = nil
	return strings.NewReplacer("(", "%28", ")", "%29", " ", "%20").Replace(u.String())
}
