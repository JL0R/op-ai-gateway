// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package websearch

import (
	"bytes"
	"errors"
	"io"
	"net/url"
	"strconv"
	"strings"
	"unicode/utf8"

	"golang.org/x/net/html"
	"golang.org/x/net/html/atom"
	"golang.org/x/net/html/charset"
)

// brMark stands for <br> while a run of inline nodes is built; whitespace is
// collapsed around it afterwards.
const brMark = "\x01"

// The conversion of one page is bounded in input, output and nesting work, so
// a hostile page costs no more than an ordinary large one.
const (
	// maxMarkdownBytes is the output budget: rendering stops once the
	// Markdown reaches it (20 pages of the largest max_length and more).
	maxMarkdownBytes = 1 << 20
	// maxConvertHTMLBytes bounds the decoded HTML handed to the parser, whose
	// tree costs about 100 times the HTML in memory.
	maxConvertHTMLBytes = 2 << 20
	// maxParserClones bounds the elements the parser may clone while it
	// reopens formatting elements (see parserCloneEstimate); a page above it
	// is converted to its tag-stripped text instead.
	maxParserClones = 1 << 20
	// maxTableColumns caps the cells kept per table row.
	maxTableColumns = 64
	// maxInlineNesting caps the nested links, code and emphasis that are
	// marked up; deeper ones contribute their text only.
	maxInlineNesting = 16

	truncatedConvertMsg = "[page truncated at the conversion size limit]"
)

// HTMLToMarkdown converts an HTML document to Markdown. The text is decoded
// with the charset of contentType or of a <meta> tag. The main content is the
// first <main>, else the first <article>, else the body minus header, footer
// and aside; scripts, styles, navigation and forms are always dropped. Links
// are made absolute against base. Headings, paragraphs, lists, links, code and
// tables are kept; everything else contributes its text only. At most
// maxConvertHTMLBytes of decoded HTML are converted and at most
// maxMarkdownBytes of Markdown are produced; a cut page ends with
// truncatedConvertMsg.
func HTMLToMarkdown(r io.Reader, contentType string, base *url.URL) (title, markdown string, err error) {
	cr, err := charset.NewReader(r, contentType)
	if errors.Is(err, io.EOF) {
		return "", "", nil // an empty document
	}
	if err != nil {
		return "", "", err
	}
	decoded, err := io.ReadAll(io.LimitReader(cr, maxConvertHTMLBytes+1))
	if err != nil {
		return "", "", err
	}
	decoded, cut := cutToConvertBudget(decoded)
	title, md, full := convertDecodedHTML(decoded, base)
	return title, finishMarkdown(md, cut || full), nil
}

// cutToConvertBudget cuts decoded HTML at maxConvertHTMLBytes (on a rune
// boundary) and reports whether it did.
func cutToConvertBudget(decoded []byte) ([]byte, bool) {
	if len(decoded) <= maxConvertHTMLBytes {
		return decoded, false
	}
	end := maxConvertHTMLBytes
	for end > 0 && !utf8.RuneStart(decoded[end]) {
		end--
	}
	return decoded[:end], true
}

// finishMarkdown strips control characters from md and, when the page was cut
// anywhere, ends it with truncatedConvertMsg.
func finishMarkdown(md string, truncated bool) string {
	md = stripControl(md)
	if !truncated {
		return md
	}
	if md != "" {
		md += "\n\n"
	}
	return md + truncatedConvertMsg
}

// convertDecodedHTML renders decoded HTML as Markdown: the title, the
// Markdown, and whether the output budget cut it. A document the parser would
// blow up on (parserCloneEstimate) or cannot parse keeps its text only.
func convertDecodedHTML(decoded []byte, base *url.URL) (title, md string, full bool) {
	if parserCloneEstimate(decoded) > maxParserClones {
		md, full = cutToBudget(tagStrippedText(decoded))
		return "", md, full
	}
	doc, err := html.Parse(bytes.NewReader(decoded))
	if err != nil {
		// e.g. nested deeper than the parser allows: keep the text
		md, full = cutToBudget(tagStrippedText(decoded))
		return "", md, full
	}
	if t := findElem(doc, atom.Title); t != nil {
		title = oneLine(nodeText(t))
	}
	m := &mdRenderer{base: base, limit: maxMarkdownBytes}
	m.frames = []*mdFrame{{}}
	m.render(m.contentRoot(doc))
	return stripControl(title), m.out.String(), m.full
}

// contentRoot is the node holding the main content: the first <main>, else
// the first <article>, else the body (or the document) with the fallback set,
// so the page chrome is dropped.
func (m *mdRenderer) contentRoot(doc *html.Node) *html.Node {
	if root := m.findMain(doc, atom.Main); root != nil {
		return root
	}
	if root := m.findMain(doc, atom.Article); root != nil {
		return root
	}
	m.fallback = true
	if root := findElem(doc, atom.Body); root != nil {
		return root
	}
	return doc
}

// cutToBudget cuts s at maxMarkdownBytes (on a rune boundary) and reports
// whether it did.
func cutToBudget(s string) (string, bool) {
	if len(s) <= maxMarkdownBytes {
		return s, false
	}
	end := maxMarkdownBytes
	for end > 0 && !utf8.RuneStart(s[end]) {
		end--
	}
	return s[:end], true
}

// isFormattingTag reports the elements the parser keeps in its list of active
// formatting elements and reopens (clones) after they were closed implicitly.
func isFormattingTag(name string) bool {
	switch name {
	case "a", "b", "big", "code", "em", "font", "i", "nobr", "s", "small", "strike", "strong", "tt", "u":
		return true
	}
	return false
}

// parserCloneEstimate is an upper bound of the elements html.Parse clones when
// it reopens formatting elements: at every token at most the formatting
// elements opened and not yet closed (per tag name) are reopened. A paragraph
// closed around 400 open <b> elements otherwise makes every later paragraph
// cost 400 nodes, so 200 KB of HTML become ten million nodes. Ordinary pages
// keep a handful of formatting elements open and stay far below the bound.
func parserCloneEstimate(data []byte) int {
	z := html.NewTokenizer(bytes.NewReader(data))
	open := map[string]int{}
	total, clones := 0, 0
	for clones <= maxParserClones {
		switch z.Next() {
		case html.ErrorToken:
			return clones
		case html.StartTagToken:
			name, _ := z.TagName()
			if isFormattingTag(string(name)) {
				open[string(name)]++
				total++
			}
			clones += total
		case html.EndTagToken:
			name, _ := z.TagName()
			if n := open[string(name)]; n > 0 && isFormattingTag(string(name)) {
				open[string(name)] = n - 1
				total--
			}
		case html.TextToken:
			clones += total
		}
	}
	return clones
}

// tagStrippedText is the fallback when the document cannot be parsed: the text
// tokens outside script, style and similar elements, one line each.
func tagStrippedText(data []byte) string {
	z := html.NewTokenizer(bytes.NewReader(data))
	var lines []string
	skip := 0
	for {
		switch tt := z.Next(); tt {
		case html.ErrorToken:
			return strings.Join(lines, "\n")
		case html.StartTagToken, html.EndTagToken:
			skip = inertDepth(z, tt, skip)
		case html.TextToken:
			if skip == 0 {
				lines = appendNonEmptyLine(lines, oneLine(string(z.Text())))
			}
		}
	}
}

// inertDepth is the nesting of inert elements after the tag token tt.
func inertDepth(z *html.Tokenizer, tt html.TokenType, skip int) int {
	name, _ := z.TagName()
	if !isInertTag(string(name)) {
		return skip
	}
	if tt == html.StartTagToken {
		return skip + 1
	}
	return max(skip-1, 0)
}

func appendNonEmptyLine(lines []string, t string) []string {
	if t == "" {
		return lines
	}
	return append(lines, t)
}

func isInertTag(name string) bool {
	switch name {
	case "script", "style", "noscript", "template", "svg", "head":
		return true
	}
	return false
}

// mdFrame is one open container of the output: the document, a blockquote, a
// list or a list item. Containers pass their line prefixes down, so every line
// is written once with all of them, however deep the nesting.
type mdFrame struct {
	quote   bool   // a blockquote: every line starts with "> "
	marker  string // a list item: its first line starts with marker, the rest with as many spaces
	used    bool   // the marker has been written
	tight   bool   // blocks inside follow each other without a blank line (list, list item)
	content bool   // a line has been written inside
	pending bool   // a new block started inside: separate it from the content before
}

type mdRenderer struct {
	base *url.URL
	// fallback is set when no <main> or <article> was found: header, footer and
	// aside are then dropped as page chrome.
	fallback bool

	out    strings.Builder
	line   []byte     // the line being written
	frames []*mdFrame // the open containers, the document first
	lines  int        // lines written so far
	limit  int        // the output budget in bytes
	full   bool       // the budget is reached: render nothing more
	depth  int        // nesting of marked-up inline elements
}

func (m *mdRenderer) top() *mdFrame { return m.frames[len(m.frames)-1] }

func (m *mdRenderer) push(f *mdFrame) {
	m.top().pending = true
	m.frames = append(m.frames, f)
}

func (m *mdRenderer) pop() { m.frames = m.frames[:len(m.frames)-1] }

// leaf writes a finished block (paragraph, heading, code block, table) into
// the innermost container, separated from what came before.
func (m *mdRenderer) leaf(text string) {
	if text == "" || m.full {
		return
	}
	m.top().pending = true
	for i, f := range m.frames {
		if f.pending && f.content {
			if !f.tight {
				m.writeLine(i+1, "")
			}
			break
		}
	}
	for rest := text; !m.full; {
		l, next, more := strings.Cut(rest, "\n")
		m.writeLine(len(m.frames), l)
		if !more {
			break
		}
		rest = next
	}
	for _, f := range m.frames {
		f.pending, f.content = false, true
	}
}

// writeLine writes s as one output line behind the prefixes of the outermost
// depth containers. An empty line and every line inside a blockquote lose
// their trailing spaces. The line is cut where the output reaches the budget.
func (m *mdRenderer) writeLine(depth int, s string) {
	if m.full {
		return
	}
	b := m.line[:0]
	if m.lines > 0 {
		b = append(b, '\n')
	}
	m.lines++
	quoted := false
	for _, f := range m.frames[:depth] {
		switch {
		case f.quote:
			b = append(b, "> "...)
			quoted = true
		case f.marker != "" && !f.used:
			b = append(b, f.marker...)
			f.used = true
		case f.marker != "":
			for range len(f.marker) {
				b = append(b, ' ')
			}
		}
	}
	b = append(b, s...)
	if s == "" || quoted {
		b = bytes.TrimRight(b, " ")
	}
	if room := m.limit - m.out.Len(); len(b) > room {
		for room > 0 && !utf8.RuneStart(b[room]) {
			room--
		}
		b, m.full = b[:room], true
	}
	m.out.Write(b)
	m.line = b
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

// render renders the children of n as a sequence of blocks; runs of inline
// nodes between block elements become one paragraph each.
func (m *mdRenderer) render(n *html.Node) {
	var run []*html.Node
	flush := func() {
		if len(run) > 0 {
			m.leaf(m.inlineNodes(run))
			run = nil
		}
	}
	for c := n.FirstChild; c != nil && !m.full; c = c.NextSibling {
		if c.Type == html.CommentNode {
			continue
		}
		if c.Type == html.ElementNode {
			if m.dropped(c) {
				continue
			}
			if isBlockAtom(c.DataAtom) {
				flush()
				m.block(c)
				continue
			}
		}
		run = append(run, c)
	}
	flush()
}

func (m *mdRenderer) block(n *html.Node) {
	switch n.DataAtom {
	case atom.H1, atom.H2, atom.H3, atom.H4, atom.H5, atom.H6:
		t := m.inlineNodes([]*html.Node{n})
		if t = strings.Join(strings.Fields(t), " "); t != "" {
			m.leaf(strings.Repeat("#", int(n.Data[1]-'0')) + " " + t)
		}
	case atom.Hr:
		m.leaf("---")
	case atom.Pre:
		m.leaf(m.codeBlock(n))
	case atom.Ul, atom.Ol:
		m.list(n)
	case atom.Blockquote:
		m.push(&mdFrame{quote: true})
		m.render(n)
		m.pop()
	case atom.Table:
		m.leaf(m.table(n))
	default:
		m.render(n)
	}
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

// list renders the items of a <ul> or <ol>; an item without content is
// skipped and does not count.
func (m *mdRenderer) list(n *html.Node) {
	m.push(&mdFrame{tight: true})
	count := 0
	for li := n.FirstChild; li != nil && !m.full; li = li.NextSibling {
		if li.Type != html.ElementNode || li.DataAtom != atom.Li || m.dropped(li) {
			continue
		}
		marker := "- "
		if n.DataAtom == atom.Ol {
			marker = strconv.Itoa(count+1) + ". "
		}
		item := &mdFrame{marker: marker, tight: true}
		m.push(item)
		m.render(li)
		m.pop()
		if item.content {
			count++
		}
	}
	m.pop()
}

// table renders a pipe table. A row keeps at most maxTableColumns cells; the
// header row is padded to the widest row, the other rows keep their own cells
// (a short row's missing cells are empty in Markdown). Rows past the remaining
// output budget are not rendered.
func (m *mdRenderer) table(n *html.Node) string {
	tc := &tableCollector{m: m, room: m.limit - m.out.Len()}
	tc.walk(n)
	return pipeTable(tc.rows)
}

// tableCollector gathers a table's rows for table: size is the bytes they
// take so far, room the remaining output budget.
type tableCollector struct {
	m          *mdRenderer
	rows       [][]string
	size, room int
}

// walk collects the rows of x and of its row groups, until the budget is
// spent.
func (tc *tableCollector) walk(x *html.Node) {
	for c := x.FirstChild; c != nil && tc.size <= tc.room; c = c.NextSibling {
		if c.Type != html.ElementNode || tc.m.dropped(c) {
			continue
		}
		switch c.DataAtom {
		case atom.Tr:
			if cells := tc.cells(c); len(cells) > 0 {
				tc.rows = append(tc.rows, cells)
			}
		case atom.Thead, atom.Tbody, atom.Tfoot:
			tc.walk(c)
		}
	}
}

// cells is a row's first maxTableColumns cells as one-line, pipe-escaped text.
func (tc *tableCollector) cells(tr *html.Node) []string {
	var cells []string
	for d := tr.FirstChild; d != nil && len(cells) < maxTableColumns; d = d.NextSibling {
		if d.Type != html.ElementNode || (d.DataAtom != atom.Td && d.DataAtom != atom.Th) {
			continue
		}
		t := strings.Join(strings.Fields(strings.ReplaceAll(tc.m.inlineNodes(childList(d)), brMark, " ")), " ")
		cells = append(cells, strings.ReplaceAll(t, "|", `\|`))
		tc.size += len(t) + 3
	}
	return cells
}

// pipeTable formats rows as a pipe table, the first row the header, padded to
// the widest row ("" for no rows).
func pipeTable(rows [][]string) string {
	if len(rows) == 0 {
		return ""
	}
	width := 0
	for _, r := range rows {
		width = max(width, len(r))
	}
	row := func(cells []string) string { return "| " + strings.Join(cells, " | ") + " |" }
	header := make([]string, width)
	copy(header, rows[0])
	sep := make([]string, width)
	for i := range sep {
		sep[i] = "---"
	}
	out := []string{row(header), row(sep)}
	for _, r := range rows[1:] {
		out = append(out, row(r))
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
	case atom.A, atom.Code, atom.Kbd, atom.Samp, atom.Tt, atom.Strong, atom.B, atom.Em, atom.I:
		if m.depth >= maxInlineNesting {
			// each marked-up level copies its content once more: deeper
			// levels contribute their text only
			m.inlineChildren(n, sb)
			return
		}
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
	m.depth++
	m.inlineChildren(n, &sb)
	m.depth--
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
