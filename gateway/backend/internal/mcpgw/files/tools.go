// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package files

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/url"
	"op-ai-gateway/internal/areas"
	"op-ai-gateway/internal/mcpconf"
	"op-ai-gateway/internal/mcpgw"
	"op-ai-gateway/internal/mcpgw/filesrc"
	"path"
	"regexp"
	"slices"
	"strings"
	"time"
	"unicode/utf8"
)

// nodeOut is a node as the model sees it: under the path of its root, with the
// version a later write passes as expected_version.
type nodeOut struct {
	Path     string `json:"path"`
	Type     string `json:"type"`
	Size     int64  `json:"size,omitempty"`
	MTime    string `json:"mtime,omitempty"`
	Version  string `json:"version,omitempty"`
	Exec     bool   `json:"exec,omitempty"`
	Target   string `json:"target,omitempty"`
	Writable *bool  `json:"writable,omitempty"`
}

func (r Root) view(n areas.Node) nodeOut {
	out := nodeOut{Path: r.outer(n.Path), Type: n.Type, Size: n.Size, Version: n.VersionID, Exec: n.Exec, Target: n.Target}
	if !n.MTime.IsZero() {
		out.MTime = n.MTime.UTC().Format(time.RFC3339)
	}
	return out
}

// emptyRoot is the node of a root that has no area yet.
func (r Root) emptyRoot() nodeOut {
	w := r.Writable
	return nodeOut{Path: r.Path, Type: "dir", Writable: &w}
}

// --- list and stat ---

func (c *call) list(args json.RawMessage) (mcpgw.Result, error) {
	var a struct {
		Path  string `json:"path"`
		Depth int    `json:"depth"`
	}
	if err := decode(args, &a); err != nil {
		return mcpgw.Result{}, err
	}
	if a.Path == "" || a.Path == "/" {
		out := make([]nodeOut, 0, len(c.roots))
		for _, r := range c.roots {
			out = append(out, r.emptyRoot())
		}
		slices.SortFunc(out, func(x, y nodeOut) int { return strings.Compare(x.Path, y.Path) })
		return ok(map[string]any{"path": "/", "entries": out})
	}
	if a.Depth <= 0 {
		a.Depth = defaultListDepth
	}
	a.Depth = min(a.Depth, maxListDepth)
	root, inner, err := c.resolve(a.Path)
	if err != nil {
		return mcpgw.Result{}, err
	}
	if root.AreaID == "" {
		if inner != "/" {
			return mcpgw.Result{}, &PathError{Code: codeNotFound}
		}
		return ok(map[string]any{"path": root.Path, "entries": []nodeOut{}})
	}
	nodes, err := c.fs.List(c.ctx, root.AreaID, inner, a.Depth)
	if err != nil {
		return mcpgw.Result{}, err
	}
	truncated := len(nodes) > maxListEntries
	nodes = nodes[:min(len(nodes), maxListEntries)]
	out := make([]nodeOut, 0, len(nodes))
	for _, n := range nodes {
		out = append(out, root.view(n))
	}
	return ok(map[string]any{"path": root.outer(inner), "entries": out, "truncated": truncated})
}

func (c *call) stat(args json.RawMessage) (mcpgw.Result, error) {
	var a struct {
		Path string `json:"path"`
	}
	if err := decode(args, &a); err != nil {
		return mcpgw.Result{}, err
	}
	root, inner, err := c.resolve(a.Path)
	if err != nil {
		return mcpgw.Result{}, err
	}
	if root.AreaID == "" {
		if inner != "/" {
			return mcpgw.Result{}, &PathError{Code: codeNotFound}
		}
		return ok(root.emptyRoot())
	}
	n, err := c.fs.Stat(c.ctx, root.AreaID, inner)
	if err != nil {
		return mcpgw.Result{}, err
	}
	return ok(root.view(n))
}

// --- read ---

// isBinary reports a NUL in the first binarySniffBytes of b.
func isBinary(b []byte) bool {
	return bytes.IndexByte(b[:min(len(b), binarySniffBytes)], 0) >= 0
}

func (c *call) read(args json.RawMessage) (mcpgw.Result, error) {
	var a struct {
		Path       string `json:"path"`
		OffsetLine int    `json:"offset_line"`
		LimitLines int    `json:"limit_lines"`
		OffsetByte *int64 `json:"offset_byte"`
		LimitBytes *int64 `json:"limit_bytes"`
	}
	if err := decode(args, &a); err != nil {
		return mcpgw.Result{}, err
	}
	root, inner, err := ReadTarget(c.roots, a.Path)
	if err != nil {
		return mcpgw.Result{}, err
	}
	// The head decides text or binary and yields the node in one call.
	head, node, err := c.fs.ReadRange(c.ctx, root.AreaID, inner, 0, binarySniffBytes)
	if err != nil {
		return mcpgw.Result{}, err
	}
	view := root.view(node)
	if isBinary(head) {
		return c.readBinary(root, inner, view, node)
	}
	if a.OffsetByte != nil || a.LimitBytes != nil {
		return c.readBytes(root, inner, view, a.OffsetByte, a.LimitBytes)
	}
	return c.readLines(root, inner, view, a.OffsetLine, a.LimitLines)
}

// readBinary answers a read of a binary file: its metadata, and the bytes as
// an embedded resource under the file:// URL of its path (the chat keeps it as
// a file of the chat, an /mcp caller receives the bytes). A file over
// maxBinaryReadBytes, by the node's size or by what the read finds, is
// answered with the metadata and its download path instead.
func (c *call) readBinary(root Root, inner string, view nodeOut, node areas.Node) (mcpgw.Result, error) {
	if node.Size > maxBinaryReadBytes {
		return binaryTooLarge(view, node)
	}
	rc, cur, err := c.fs.Open(c.ctx, root.AreaID, inner)
	if err != nil {
		return mcpgw.Result{}, err
	}
	data, err := io.ReadAll(io.LimitReader(rc, maxBinaryReadBytes+1))
	_ = rc.Close()
	if err != nil {
		return mcpgw.Result{}, err
	}
	if len(data) > maxBinaryReadBytes {
		// The node's size may be stale: report what the read found, at least
		// one byte past the cap.
		cur.Size = max(cur.Size, int64(len(data)))
		return binaryTooLarge(view, cur)
	}
	// The metadata is that of the bytes returned: the file may have changed
	// since its head was read.
	meta := map[string]any{"path": view.Path, "type": view.Type, "size": int64(len(data)), "version": cur.VersionID, "binary": true}
	raw, err := json.Marshal(meta)
	if err != nil {
		return mcpgw.Result{}, err
	}
	res := mcpgw.Content{
		Type: "resource", Data: data,
		MimeType: mcpgw.AreaFileType(path.Base(view.Path), data),
		URI:      (&url.URL{Scheme: "file", Path: view.Path}).String(),
	}
	if name := path.Base(view.Path); mcpgw.ValidFileName(name) {
		res.Name = name
	}
	return mcpgw.Result{Content: []mcpgw.Content{{Type: "text", Text: string(raw)}, res}, Structured: meta}, nil
}

// binaryTooLarge is the answer for a binary file over maxBinaryReadBytes: its
// metadata and the path the user downloads it from.
func binaryTooLarge(view nodeOut, node areas.Node) (mcpgw.Result, error) {
	return ok(map[string]any{
		"path": view.Path, "type": view.Type, "size": node.Size, "version": node.VersionID, "binary": true,
		"download": "/api/portal/files/content?path=" + url.QueryEscape(view.Path),
		"message": fmt.Sprintf("The file is binary and larger than %d bytes, too large to read; its content is not returned. "+
			"The user can download it from the download path.", maxBinaryReadBytes),
	})
}

func (c *call) readBytes(root Root, inner string, view nodeOut, offset, limit *int64) (mcpgw.Result, error) {
	off, n := int64(0), int64(maxReadBytes)
	if offset != nil {
		off = *offset
	}
	if limit != nil {
		n = min(*limit, maxReadBytes)
	}
	if off < 0 || n < 0 {
		return mcpgw.Result{}, fail(codeInvalidArgs, "offset_byte and limit_bytes must not be negative")
	}
	data, node, err := c.fs.ReadRange(c.ctx, root.AreaID, inner, off, n)
	if err != nil {
		return mcpgw.Result{}, err
	}
	out := map[string]any{
		"path": view.Path, "type": "file", "size": node.Size, "version": node.VersionID,
		"content": string(data), "offset_byte": off, "bytes": len(data), "truncated": off+int64(len(data)) < node.Size,
	}
	return ok(out)
}

func (c *call) readLines(root Root, inner string, view nodeOut, first, limit int) (mcpgw.Result, error) {
	if first <= 0 {
		first = 1
	}
	if limit <= 0 {
		limit = defaultReadLines
	}
	rc, node, err := c.fs.Open(c.ctx, root.AreaID, inner)
	if err != nil {
		return mcpgw.Result{}, err
	}
	defer func() { _ = rc.Close() }()
	content, got, more, cut, err := scanLines(rc, first-1, limit, maxReadBytes)
	if err != nil {
		return mcpgw.Result{}, err
	}
	out := map[string]any{
		"path": view.Path, "type": "file", "size": node.Size, "version": node.VersionID,
		"content": string(content), "first_line": first, "lines": got, "truncated": more,
	}
	switch {
	case cut:
		out["message"] = fmt.Sprintf("Line %d is longer than the %d byte cap of one read; read it with offset_byte and limit_bytes.", first+got, maxReadBytes)
	case more:
		out["next_offset_line"] = first + got
	}
	return ok(out)
}

// readLine reads one line from br, keeping at most room bytes of it (the rest
// is consumed and dropped, cut reports that). A line read with err nil ends in
// "\n"; at the end of input err is io.EOF and line is the unterminated rest.
func readLine(br *bufio.Reader, room int) (line []byte, cut bool, err error) {
	for {
		chunk, e := br.ReadSlice('\n')
		take := chunk
		if len(line)+len(take) > room {
			take = take[:max(room-len(line), 0)]
			cut = cut || len(take) < len(chunk)
		}
		line = append(line, take...)
		if e != bufio.ErrBufferFull {
			return line, cut, e
		}
	}
}

// scanLines returns up to limit lines of r after skipping skip lines, and at
// most budget bytes. more reports content beyond what was returned; cut a line
// that did not fit the budget whole (only its start is returned).
func scanLines(r io.Reader, skip, limit, budget int) (out []byte, got int, more, cut bool, err error) {
	br := bufio.NewReaderSize(r, 64<<10)
	for n := 0; ; n++ {
		keep := n >= skip
		if keep && scanFull(got, limit, len(out), budget) {
			_, perr := br.Peek(1)
			return out, got, perr == nil, false, nil
		}
		line, wasCut, e := readLine(br, lineRoom(keep, budget, len(out)))
		if e != nil && e != io.EOF {
			return nil, 0, false, false, e
		}
		if keep && lineRead(line, e) {
			out = append(out, line...)
			got++
			if wasCut {
				return out, got - 1, true, true, nil
			}
		}
		if e == io.EOF {
			return out, got, false, false, nil
		}
	}
}

// scanFull reports whether a scan holds limit lines or budget bytes.
func scanFull(got, limit, used, budget int) bool {
	return got >= limit || used >= budget
}

// lineRead reports whether readLine returned a line: content, or an empty
// line that ended in a newline (not the end of the reader).
func lineRead(line []byte, err error) bool {
	return len(line) > 0 || err == nil
}

// lineRoom is the budget left for the next line: none for a skipped line.
func lineRoom(keep bool, budget, used int) int {
	if !keep {
		return 0
	}
	return budget - used
}

// --- search ---

type hit struct {
	Path string `json:"path"`
	Type string `json:"type,omitempty"`
	Size int64  `json:"size,omitempty"`
	Line int    `json:"line,omitempty"`
	Text string `json:"text,omitempty"`
}

// searchState is one search across its roots.
type searchState struct {
	glob                 string
	re                   *regexp.Regexp
	max                  int
	hits                 []hit
	truncated, scanLimit bool
	skippedLarge         int
	skippedBinary        int
	scanned              int64
}

func (c *call) search(args json.RawMessage) (mcpgw.Result, error) {
	var a struct {
		Path       string `json:"path"`
		NameGlob   string `json:"name_glob"`
		Content    string `json:"content"`
		MaxResults int    `json:"max_results"`
	}
	if err := decode(args, &a); err != nil {
		return mcpgw.Result{}, err
	}
	st, err := newSearchState(a.NameGlob, a.Content, a.MaxResults)
	if err != nil {
		return mcpgw.Result{}, err
	}
	scopes, err := c.searchScopes(a.Path)
	if err != nil {
		return mcpgw.Result{}, err
	}
	for _, sc := range scopes {
		if sc.root.AreaID == "" {
			if sc.inner != "/" {
				return mcpgw.Result{}, &PathError{Code: codeNotFound}
			}
			continue
		}
		if err := c.searchRoot(st, sc.root, sc.inner); err != nil {
			return mcpgw.Result{}, err
		}
		if st.truncated || st.scanLimit {
			break
		}
	}
	if st.hits == nil {
		st.hits = []hit{}
	}
	return ok(map[string]any{
		"results": st.hits, "truncated": st.truncated, "scan_limit_reached": st.scanLimit,
		"skipped_large": st.skippedLarge, "skipped_binary": st.skippedBinary,
	})
}

// newSearchState checks the glob and the content pattern of a search and
// caps its result count.
func newSearchState(glob, content string, maxResults int) (*searchState, error) {
	st := &searchState{glob: glob, max: maxResults}
	if st.max <= 0 {
		st.max = defaultSearchResults
	}
	st.max = min(st.max, maxSearchResults)
	if _, err := path.Match(glob, ""); err != nil {
		return nil, fail(codeInvalidPat, "name_glob is not a valid glob pattern")
	}
	if content != "" {
		re, err := regexp.Compile(content)
		if err != nil {
			return nil, fail(codeInvalidPat, "content is not a valid RE2 regular expression")
		}
		st.re = re
	}
	return st, nil
}

// searchScope is one root a search walks and the directory in it.
type searchScope struct {
	root  Root
	inner string
}

// searchScopes resolves the path of a search: every root for the top, else
// the one root holding p.
func (c *call) searchScopes(p string) ([]searchScope, error) {
	if p == "" || p == "/" {
		var scopes []searchScope
		for _, r := range c.roots {
			scopes = append(scopes, searchScope{r, "/"})
		}
		return scopes, nil
	}
	root, inner, err := c.resolve(p)
	if err != nil {
		return nil, err
	}
	return []searchScope{{root, inner}}, nil
}

// nameMatches reports whether the base name of p matches the search's glob
// (every name does without one).
func (st *searchState) nameMatches(p string) bool {
	if st.glob == "" {
		return true
	}
	m, _ := path.Match(st.glob, path.Base(p))
	return m
}

// full reports the result cap is reached and records it.
func (st *searchState) add(h hit) bool {
	if len(st.hits) >= st.max {
		st.truncated = true
		return false
	}
	st.hits = append(st.hits, h)
	return true
}

func (c *call) searchRoot(st *searchState, root Root, inner string) error {
	nodes, err := c.fs.List(c.ctx, root.AreaID, inner, 0)
	if err != nil {
		return err
	}
	for _, n := range nodes {
		if !st.nameMatches(n.Path) {
			continue
		}
		if st.re == nil {
			if !st.add(hit{Path: root.outer(n.Path), Type: n.Type, Size: n.Size}) {
				return nil
			}
			continue
		}
		if n.Type != "file" {
			continue
		}
		if cont, err := c.grepFile(st, root, n); err != nil || !cont {
			return err
		}
	}
	return nil
}

// grepFile adds the matching lines of n and reports whether the search goes on.
func (c *call) grepFile(st *searchState, root Root, n areas.Node) (bool, error) {
	if n.Size > maxSearchFileBytes {
		st.skippedLarge++
		return true, nil
	}
	if st.scanned+n.Size > maxSearchScanBytes {
		st.scanLimit = true
		return false, nil
	}
	st.scanned += n.Size
	rc, _, err := c.fs.Open(c.ctx, root.AreaID, n.Path)
	if err != nil {
		if areas.Code(err) == codeNotFound {
			return true, nil // changed or removed since the listing
		}
		return false, err
	}
	data, err := io.ReadAll(io.LimitReader(rc, maxSearchFileBytes+1))
	_ = rc.Close()
	if err != nil {
		return false, err
	}
	if len(data) > maxSearchFileBytes {
		st.skippedLarge++
		return true, nil
	}
	if isBinary(data) {
		st.skippedBinary++
		return true, nil
	}
	for i, line := range strings.Split(string(data), "\n") {
		if !st.re.MatchString(line) {
			continue
		}
		if !st.add(hit{Path: root.outer(n.Path), Line: i + 1, Text: snippet(line)}) {
			return false, nil
		}
	}
	return true, nil
}

// snippet cuts a matching line to maxSnippetBytes on a rune boundary.
func snippet(line string) string {
	line = strings.TrimRight(line, "\r")
	if len(line) <= maxSnippetBytes {
		return line
	}
	cut := maxSnippetBytes
	for cut > 0 && !utf8.RuneStart(line[cut]) {
		cut--
	}
	return line[:cut] + "..."
}

// --- write, edit ---

// commit is the answer of a write: the new head, and where the content went
// when the write lost a race; saved names that content in the message
// ("Your content", or "The copied file" for a source write).
func commit(root Root, res areas.WriteResult, saved string, extra map[string]any) (mcpgw.Result, error) {
	out := map[string]any{"path": root.outer(res.Node.Path), "type": "file", "size": res.Node.Size, "version": res.Node.VersionID}
	if res.ConflictPath != "" {
		conflict := root.outer(res.ConflictPath)
		out["conflict_path"] = conflict
		out["message"] = "The file changed after the version you passed. " + saved + " was saved as " + conflict +
			" next to it; the original file is unchanged. Read both and merge them."
	}
	for k, v := range extra {
		out[k] = v
	}
	return ok(out)
}

func (c *call) write(args json.RawMessage) (mcpgw.Result, error) {
	var a struct {
		Path            string  `json:"path"`
		Content         *string `json:"content"`
		Source          *string `json:"source"`
		ExpectedVersion string  `json:"expected_version"`
	}
	if err := decode(args, &a); err != nil {
		return mcpgw.Result{}, err
	}
	if (a.Content == nil) == (a.Source == nil) {
		return mcpgw.Result{}, fail(codeInvalidArgs, "pass exactly one of content (the text of the file) and source (a file to copy)")
	}
	// The target first: a write into a read-only root reads no source.
	root, inner, area, err := c.writeTarget(a.Path, true)
	if err != nil {
		return mcpgw.Result{}, err
	}
	if inner == "/" {
		return mcpgw.Result{}, &PathError{Code: codeInvalidPath}
	}
	data, err := c.writeData(a.Content, a.Source)
	if err != nil {
		return mcpgw.Result{}, err
	}
	base := a.ExpectedVersion
	if base == "" {
		if _, err := c.fs.Stat(c.ctx, area, inner); err == nil {
			return mcpgw.Result{}, fail(codeExists, root.outer(inner)+" already exists. Read or stat it first and pass its version as expected_version, or pass \"*\" to overwrite it deliberately.")
		} else if areas.Code(err) != codeNotFound {
			return mcpgw.Result{}, err
		}
	}
	res, err := c.fs.Write(c.ctx, area, inner, bytes.NewReader(data), areas.WriteOptions{BaseVersion: base, Writer: c.writer()})
	if err != nil {
		return mcpgw.Result{}, err
	}
	saved := "Your content"
	if a.Source != nil {
		saved = "The copied file"
	}
	return commit(root, res, saved, nil)
}

// writeData is the bytes of a write: content as given (an empty one is an
// empty file), or the file source resolves to, taken as it is; the caller has
// checked that exactly one of the two is given. The source is resolved under
// the files rules: the caller of a files tool holds the files grant those
// rules ask for.
func (c *call) writeData(content, source *string) ([]byte, error) {
	if content != nil {
		if len(*content) > maxWriteBytes {
			return nil, fail(codeTooLarge, fmt.Sprintf("content is larger than %d bytes; write a smaller file", maxWriteBytes))
		}
		return []byte(*content), nil
	}
	if c.s.o.Files == nil {
		return nil, fail(filesrc.CodeUnavailable, "this gateway has no chat files or file sources; pass content instead")
	}
	f, err := c.s.o.Files.Resolve(c.ctx, c.p, mcpconf.SaveToFilesRules, *source, maxSourceWriteBytes)
	switch {
	case errors.Is(err, filesrc.ErrTooLarge):
		return nil, fail(codeTooLarge, fmt.Sprintf("the source is larger than %d bytes, the most a write copies", maxSourceWriteBytes))
	case errors.Is(err, filesrc.ErrNotInChat):
		return nil, fail(codeInvalidArgs, filesrc.ErrNotInChat.Error())
	case errors.Is(err, filesrc.ErrInvalid):
		return nil, fail(codeInvalidArgs, err.Error())
	case err != nil:
		return nil, err
	}
	return f.Data, nil
}

func (c *call) edit(args json.RawMessage) (mcpgw.Result, error) {
	var a struct {
		Path            string  `json:"path"`
		OldString       string  `json:"old_string"`
		NewString       *string `json:"new_string"`
		ReplaceAll      bool    `json:"replace_all"`
		ExpectedVersion string  `json:"expected_version"`
	}
	if err := decode(args, &a); err != nil {
		return mcpgw.Result{}, err
	}
	if a.OldString == "" || a.NewString == nil {
		return mcpgw.Result{}, fail(codeInvalidArgs, "old_string must not be empty and new_string is required")
	}
	root, inner, area, err := c.writeTarget(a.Path, false)
	if err != nil {
		return mcpgw.Result{}, err
	}
	if inner == "/" {
		return mcpgw.Result{}, &PathError{Code: codeInvalidPath}
	}
	rc, node, err := c.fs.Open(c.ctx, area, inner)
	if err != nil {
		return mcpgw.Result{}, err
	}
	data, err := io.ReadAll(io.LimitReader(rc, maxWriteBytes+1))
	_ = rc.Close()
	if err != nil {
		return mcpgw.Result{}, err
	}
	if len(data) > maxWriteBytes {
		return mcpgw.Result{}, fail(codeTooLarge, fmt.Sprintf("the file is larger than %d bytes; edit a smaller file", maxWriteBytes))
	}
	if isBinary(data) {
		return mcpgw.Result{}, fail(codeBinary, "the file is binary and cannot be edited as text")
	}
	if v := a.ExpectedVersion; v != "" && v != "*" && v != node.VersionID {
		return mcpgw.Result{}, fail(codeStale, "the file changed since version "+v+"; read it again and repeat the edit")
	}
	text := string(data)
	n := strings.Count(text, a.OldString)
	switch {
	case n == 0:
		return mcpgw.Result{}, fail(codeEditNoMatch, "old_string does not occur in the file; read it again and copy the text exactly")
	case n > 1 && !a.ReplaceAll:
		return mcpgw.Result{}, fail(codeEditAmbig, fmt.Sprintf("old_string occurs %d times; add context to make it unique or pass replace_all", n))
	}
	text = strings.ReplaceAll(text, a.OldString, *a.NewString)
	if len(text) > maxWriteBytes {
		return mcpgw.Result{}, fail(codeTooLarge, fmt.Sprintf("the edited file would be larger than %d bytes", maxWriteBytes))
	}
	res, err := c.fs.Write(c.ctx, area, inner, strings.NewReader(text), areas.WriteOptions{BaseVersion: node.VersionID, Exec: node.Exec, Writer: c.writer()})
	if err != nil {
		return mcpgw.Result{}, err
	}
	return commit(root, res, "Your content", map[string]any{"replacements": n})
}

// --- mkdir, move, delete ---

func (c *call) mkdir(args json.RawMessage) (mcpgw.Result, error) {
	var a struct {
		Path string `json:"path"`
	}
	if err := decode(args, &a); err != nil {
		return mcpgw.Result{}, err
	}
	root, inner, area, err := c.writeTarget(a.Path, true)
	if err != nil {
		return mcpgw.Result{}, err
	}
	if inner == "/" {
		return mcpgw.Result{}, &PathError{Code: codeInvalidPath}
	}
	n, err := c.fs.Mkdir(c.ctx, area, inner, c.writer())
	if err != nil {
		return mcpgw.Result{}, err
	}
	return ok(root.view(n))
}

func (c *call) move(args json.RawMessage) (mcpgw.Result, error) {
	var a struct {
		From string `json:"from"`
		To   string `json:"to"`
	}
	if err := decode(args, &a); err != nil {
		return mcpgw.Result{}, err
	}
	root, from, area, err := c.writeTarget(a.From, false)
	if err != nil {
		return mcpgw.Result{}, err
	}
	toRoot, to, err := c.resolve(a.To)
	if err != nil {
		return mcpgw.Result{}, err
	}
	if toRoot.Path != root.Path {
		return mcpgw.Result{}, fail(codeCrossRoot, "move works inside one root; read the file and write it to the other root, then delete the original")
	}
	if from == "/" || to == "/" {
		return mcpgw.Result{}, &PathError{Code: codeInvalidPath}
	}
	n, err := c.fs.Move(c.ctx, area, from, to, c.writer())
	if err != nil {
		return mcpgw.Result{}, err
	}
	return ok(root.view(n))
}

func (c *call) delete(args json.RawMessage) (mcpgw.Result, error) {
	var a struct {
		Path            string `json:"path"`
		ExpectedVersion string `json:"expected_version"`
	}
	if err := decode(args, &a); err != nil {
		return mcpgw.Result{}, err
	}
	root, inner, area, err := c.writeTarget(a.Path, false)
	if err != nil {
		return mcpgw.Result{}, err
	}
	if inner == "/" {
		return mcpgw.Result{}, &PathError{Code: codeInvalidPath}
	}
	// No expected version deletes the current head, as the area client defines it.
	if err := c.fs.Delete(c.ctx, area, inner, a.ExpectedVersion, c.writer()); err != nil {
		return mcpgw.Result{}, err
	}
	return ok(map[string]any{"path": root.outer(inner), "deleted": true})
}

// --- tool list ---

func schema(props map[string]any, required ...string) json.RawMessage {
	s := map[string]any{"type": "object", "properties": props}
	if len(required) > 0 {
		s["required"] = required
	}
	raw, _ := json.Marshal(s)
	return raw
}

func str(desc string) map[string]any { return map[string]any{"type": "string", "description": desc} }

func integer(desc string) map[string]any {
	return map[string]any{"type": "integer", "description": desc}
}

const versionDesc = "The version of the file you last read or statted. Omit it only for a new file; \"*\" overwrites whatever is there."

func toolList() []mcpgw.Tool {
	return []mcpgw.Tool{
		{
			Name: "list", Title: "List files", ReadOnly: true,
			Description: "List the entries below a directory, depth levels down. The path / lists the roots you can use (such as /me or /chat) and whether each is writable.",
			InputSchema: schema(map[string]any{"path": str("Directory, default /."), "depth": integer("Levels to list, default 1, at most 5.")}),
		},
		{
			Name: "stat", Title: "Describe a file", ReadOnly: true,
			Description: "Describe one file or directory: type, size, modification time and version.",
			InputSchema: schema(map[string]any{"path": str("File or directory.")}, "path"),
		},
		{
			Name: "read", Title: "Read a file", ReadOnly: true,
			Description: "Read a text file by lines (offset_line, limit_lines) or bytes (offset_byte, limit_bytes). One call returns at most 256 KiB of text. A binary file of at most 20 MiB returns its metadata and the file itself as an embedded resource; a larger one returns its metadata and a download path. " +
				"In a chat the file comes back as a chat file reference (blob_...); pass that reference as the source of write to copy the file.",
			InputSchema: schema(map[string]any{
				"path":        str("File."),
				"offset_line": integer("First line to return, 1-based, default 1."),
				"limit_lines": integer("Lines to return, default 2000."),
				"offset_byte": integer("Byte offset; selects byte mode."),
				"limit_bytes": integer("Bytes to return, at most 262144; selects byte mode."),
			}, "path"),
		},
		{
			Name: "search", Title: "Search files", ReadOnly: true,
			Description: "Find files by name (name_glob, matched on the base name) and/or by content (content, an RE2 regular expression; files over 1 MiB are skipped). The path / searches every root.",
			InputSchema: schema(map[string]any{
				"path":        str("Directory to search, default /."),
				"name_glob":   str("Glob on the file name, for example *.md."),
				"content":     str("RE2 regular expression matched per line."),
				"max_results": integer("Default 100, at most 200."),
			}),
		},
		{
			Name: "write", Title: "Write a file",
			Description: "Write a file, creating missing directories: either content (text of at most 1 MiB) or source, a file of at most 20 MiB copied as it is. " +
				"An existing file needs expected_version; without it the call fails so you read the file first. If the file changed meanwhile, what you wrote (the content or the copied file) is saved as a conflict copy and the result names it.",
			InputSchema: schema(map[string]any{
				"path": str("File."), "content": str("The whole new content as text. Pass content or source, not both."),
				"source":           str("A file to copy instead of content: a chat file reference (blob_...), a file-area path (such as /me/a.png) or a base64 data: URL."),
				"expected_version": str(versionDesc),
			}, "path"),
		},
		{
			Name: "edit", Title: "Edit a file",
			Description: "Replace old_string with new_string in a text file. old_string must occur exactly once unless replace_all is set.",
			InputSchema: schema(map[string]any{
				"path": str("File."), "old_string": str("The exact text to replace."), "new_string": str("The replacement."),
				"replace_all":      map[string]any{"type": "boolean", "description": "Replace every occurrence."},
				"expected_version": str(versionDesc),
			}, "path", "old_string", "new_string"),
		},
		{
			Name: "mkdir", Title: "Create a directory",
			Description: "Create a directory and any missing parents.",
			InputSchema: schema(map[string]any{"path": str("Directory.")}, "path"),
		},
		{
			Name: "move", Title: "Move or rename",
			Description: "Move or rename a file or directory inside one root; the target must not exist.",
			InputSchema: schema(map[string]any{"from": str("Existing path."), "to": str("New path.")}, "from", "to"),
		},
		{
			Name: "delete", Title: "Delete",
			Description: "Delete a file, or a directory with everything below it. Earlier versions stay restorable for the retention period.",
			InputSchema: schema(map[string]any{"path": str("Path."), "expected_version": str("The version you last saw; omit to delete the current one.")}, "path"),
		},
	}
}
