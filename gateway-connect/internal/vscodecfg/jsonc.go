// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package vscodecfg

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/tailscale/hujson"
)

// parseObject parses src as a JSONC document whose top level is an object.
// Empty or whitespace-only input means "{}".
func parseObject(src []byte) (*hujson.Value, *hujson.Object, error) {
	if len(bytes.TrimSpace(src)) == 0 {
		src = []byte("{}\n")
	}
	root, err := hujson.Parse(src)
	if err != nil {
		return nil, nil, fmt.Errorf("JSONC lesen: %w", err)
	}
	obj, ok := root.Value.(*hujson.Object)
	if !ok {
		return nil, nil, errors.New("JSONC lesen: die oberste Ebene ist kein Objekt")
	}
	return &root, obj, nil
}

func memberName(m hujson.ObjectMember) string {
	if lit, ok := m.Name.Value.(hujson.Literal); ok {
		return lit.String()
	}
	return ""
}

// memberIndent returns the whitespace before the first member's key when the
// object is laid out one member per line, else "".
func memberIndent(obj *hujson.Object) string {
	for _, m := range obj.Members {
		if tail, ok := lineTail(m.Name.BeforeExtra); ok {
			return tail
		}
	}
	return ""
}

// lineTail returns the blanks after the last newline of extra; ok is false
// when extra has no newline or something other than blanks follows it.
func lineTail(extra hujson.Extra) (string, bool) {
	s := string(extra)
	i := strings.LastIndexByte(s, '\n')
	if i < 0 {
		return "", false
	}
	tail := s[i+1:]
	return tail, strings.TrimLeft(tail, " \t") == ""
}

func marshalValue(v any, indent string) (hujson.Value, error) {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	enc.SetIndent(indent, indent)
	if err := enc.Encode(v); err != nil {
		return hujson.Value{}, err
	}
	return hujson.Parse(bytes.TrimRight(buf.Bytes(), "\n"))
}

// SetKeys sets and removes top-level keys of a JSONC document, preserving
// comments, trailing commas and formatting outside the touched keys. An
// existing key keeps its place, a new key is appended. Removing a missing key
// is a no-op. Keys in both set and remove end up set.
func SetKeys(src []byte, set map[string]any, remove []string) ([]byte, error) {
	root, obj, err := parseObject(src)
	if err != nil {
		return nil, err
	}
	indent := memberIndent(obj)
	if indent == "" {
		indent = "\t"
	}

	for _, key := range remove {
		removeMember(obj, key)
	}

	keys := make([]string, 0, len(set))
	for k := range set {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	for _, key := range keys {
		val, err := marshalValue(set[key], indent)
		if err != nil {
			return nil, fmt.Errorf("wert für %q: %w", key, err)
		}
		replaced := false
		for i := len(obj.Members) - 1; i >= 0; i-- { // the last duplicate wins, like GetKey and VS Code
			if memberName(obj.Members[i]) != key {
				continue
			}
			old := &obj.Members[i].Value
			val.BeforeExtra, val.AfterExtra = old.BeforeExtra, old.AfterExtra
			*old = val
			replaced = true
			break
		}
		if !replaced {
			appendMember(obj, key, val, indent)
		}
	}
	return root.Pack(), nil
}

func removeMember(obj *hujson.Object, key string) {
	for i := 0; i < len(obj.Members); {
		if memberName(obj.Members[i]) != key {
			i++
			continue
		}
		wasLast := i == len(obj.Members)-1
		trailing := obj.Members[i].Value.AfterExtra != nil
		// A comment on the previous member's line sits in this member's
		// leading extra and stays; this member's own same-line comment
		// follows its comma, in the next member's leading extra (or the
		// object's tail), and goes with it. Its own leading comments go
		// with its Name.
		prevSame, _ := splitSameLine(obj.Members[i].Name.BeforeExtra)
		if wasLast {
			_, rest := splitSameLine(obj.AfterExtra)
			obj.AfterExtra = append(slices.Clone(prevSame), rest...)
		} else {
			next := &obj.Members[i+1].Name.BeforeExtra
			_, rest := splitSameLine(*next)
			*next = append(slices.Clone(prevSame), rest...)
		}
		obj.Members = slices.Delete(obj.Members, i, i+1)
		if wasLast && len(obj.Members) > 0 {
			// The new last member takes over the trailing-comma state.
			last := &obj.Members[len(obj.Members)-1].Value
			switch {
			case trailing && last.AfterExtra == nil:
				last.AfterExtra = hujson.Extra{}
			case !trailing && last.AfterExtra != nil:
				obj.AfterExtra = append(slices.Clone(last.AfterExtra), obj.AfterExtra...)
				last.AfterExtra = nil
			}
		}
	}
}

func appendMember(obj *hujson.Object, key string, val hujson.Value, indent string) {
	name, _ := hujson.Parse([]byte(hujson.String(key)))
	name.BeforeExtra = hujson.Extra("\n" + indent)
	val.BeforeExtra = hujson.Extra(" ")
	val.AfterExtra = nil
	if n := len(obj.Members); n > 0 {
		if obj.Members[n-1].Value.AfterExtra != nil {
			val.AfterExtra = hujson.Extra{} // keep the file's trailing comma
		}
		// A comment on the previous member's line belongs to that member:
		// it moves behind the comma that now follows it.
		same, rest := splitSameLine(obj.AfterExtra)
		if len(same) > 0 {
			name.BeforeExtra = append(slices.Clone(same), name.BeforeExtra...)
			obj.AfterExtra = rest
		}
	} else if !bytes.Contains(obj.AfterExtra, []byte("\n")) {
		obj.AfterExtra = append(hujson.Extra("\n"), obj.AfterExtra...)
	}
	obj.Members = append(obj.Members, hujson.ObjectMember{Name: name, Value: val})
}

// GetKey returns the value of a top-level key as plain JSON (comments and
// trailing commas stripped). ok is false when the key is absent or the
// document is empty.
func GetKey(src []byte, key string) (json.RawMessage, bool, error) {
	_, obj, err := parseObject(src)
	if err != nil {
		return nil, false, err
	}
	for i := len(obj.Members) - 1; i >= 0; i-- { // the last duplicate wins
		if memberName(obj.Members[i]) != key {
			continue
		}
		v := obj.Members[i].Value.Clone()
		v.BeforeExtra, v.AfterExtra = nil, nil
		std, err := hujson.Standardize(v.Pack())
		if err != nil {
			return nil, false, fmt.Errorf("JSONC lesen: %w", err)
		}
		return json.RawMessage(std), true, nil
	}
	return nil, false, nil
}

// splitSameLine splits extra into the comment that starts on the current line
// (leading blanks included, a line comment without its newline, a block
// comment through its closing marker) and the remainder.
func splitSameLine(extra []byte) (same, rest []byte) {
	i := 0
	for i < len(extra) && (extra[i] == ' ' || extra[i] == '\t') {
		i++
	}
	switch {
	case bytes.HasPrefix(extra[i:], []byte("//")):
		end := bytes.IndexByte(extra[i:], '\n')
		if end < 0 {
			return extra, nil
		}
		return extra[:i+end], extra[i+end:]
	case bytes.HasPrefix(extra[i:], []byte("/*")):
		end := bytes.Index(extra[i+2:], []byte("*/"))
		if end < 0 {
			return nil, extra
		}
		n := i + 2 + end + 2
		return extra[:n], extra[n:]
	}
	return nil, extra
}
