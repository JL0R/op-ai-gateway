// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package vscodecfg

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strconv"

	"github.com/tailscale/hujson"
)

// parseArray parses src as a JSONC document whose top level is an array.
// Empty or whitespace-only input means "[]".
func parseArray(src []byte) (*hujson.Value, *hujson.Array, error) {
	if len(bytes.TrimSpace(src)) == 0 {
		src = []byte("[]\n")
	}
	root, err := hujson.Parse(src)
	if err != nil {
		return nil, nil, fmt.Errorf("JSONC lesen: %w", err)
	}
	arr, ok := root.Value.(*hujson.Array)
	if !ok {
		return nil, nil, errors.New("JSONC lesen: die oberste Ebene ist keine Liste")
	}
	return &root, arr, nil
}

// Elements returns the elements of a JSONC document whose top level is an
// array, as plain JSON (comments and trailing commas stripped). Empty input
// has no elements.
func Elements(src []byte) ([]json.RawMessage, error) {
	_, arr, err := parseArray(src)
	if err != nil {
		return nil, err
	}
	out := make([]json.RawMessage, 0, len(arr.Elements))
	for _, e := range arr.Elements {
		v := e.Clone()
		v.BeforeExtra, v.AfterExtra = nil, nil
		std, err := hujson.Standardize(v.Pack())
		if err != nil {
			return nil, fmt.Errorf("JSONC lesen: %w", err)
		}
		out = append(out, json.RawMessage(std))
	}
	return out, nil
}

// elementIndent returns the whitespace before the first element when the
// array is laid out one element per line, else "".
func elementIndent(arr *hujson.Array) string {
	for _, e := range arr.Elements {
		if tail, ok := lineTail(e.BeforeExtra); ok {
			return tail
		}
	}
	return ""
}

// EditElements edits a JSONC document whose top level is an array: the
// element at each index of replace gets the new value (the comments around
// it stay), the elements at the indexes of remove are dropped together with
// their own comments, and the values of add are appended in order. Indexes
// refer to the input; an index may not be both replaced and removed.
// Everything else keeps its bytes.
func EditElements(src []byte, replace map[int]any, remove []int, add []any) ([]byte, error) {
	root, arr, err := parseArray(src)
	if err != nil {
		return nil, err
	}
	n := len(arr.Elements)
	for i := range replace {
		if i < 0 || i >= n || slices.Contains(remove, i) {
			return nil, fmt.Errorf("JSONC ändern: ungültiger Index %d", i)
		}
	}
	for _, i := range remove {
		if i < 0 || i >= n {
			return nil, fmt.Errorf("JSONC ändern: ungültiger Index %d", i)
		}
	}
	indent := elementIndent(arr)
	if indent == "" {
		indent = "\t"
	}
	for i, v := range replace {
		val, err := marshalValue(v, indent)
		if err != nil {
			return nil, fmt.Errorf("JSONC ändern: Element %d: %w", i, err)
		}
		old := &arr.Elements[i]
		val.BeforeExtra, val.AfterExtra = old.BeforeExtra, old.AfterExtra
		*old = val
	}
	desc := slices.Clone(remove)
	slices.Sort(desc)
	desc = slices.Compact(desc)
	slices.Reverse(desc)
	for _, i := range desc {
		// hujson's patch removal moves the element's leading and same-line
		// comments out with it and keeps the neighbours' comments.
		op := `[{"op":"remove","path":"/` + strconv.Itoa(i) + `"}]`
		if err := root.Patch([]byte(op)); err != nil {
			return nil, fmt.Errorf("JSONC ändern: %w", err)
		}
	}
	for _, v := range add {
		val, err := marshalValue(v, indent)
		if err != nil {
			return nil, fmt.Errorf("JSONC ändern: %w", err)
		}
		appendElement(arr, val, indent)
	}
	return root.Pack(), nil
}

// appendElement appends val on a new line, keeping the array's trailing
// comma state and a comment on the previous element's line with it.
func appendElement(arr *hujson.Array, val hujson.Value, indent string) {
	val.BeforeExtra = hujson.Extra("\n" + indent)
	val.AfterExtra = nil
	if n := len(arr.Elements); n > 0 {
		if arr.Elements[n-1].AfterExtra != nil {
			val.AfterExtra = hujson.Extra{} // keep the file's trailing comma
		}
		same, rest := splitSameLine(arr.AfterExtra)
		if len(same) > 0 {
			val.BeforeExtra = append(slices.Clone(same), val.BeforeExtra...)
			arr.AfterExtra = rest
		}
	}
	if !bytes.Contains(arr.AfterExtra, []byte("\n")) {
		arr.AfterExtra = append(hujson.Extra("\n"), arr.AfterExtra...)
	}
	arr.Elements = append(arr.Elements, val)
}
