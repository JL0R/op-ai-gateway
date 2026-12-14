// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package vscodecfg

import (
	"encoding/json"
	"strings"
	"testing"
)

const groupsSample = `[
	// the user's own group
	{
		"name": "Mine", // mine
		"vendor": "customendpoint"
	},
	/* ours */
	{
		"name": "Ours",
		"models": []
	}, // ours trailing
	{"name": "Last"},
]
`

func TestElementsReturnsPlainJSON(t *testing.T) {
	elems, err := Elements([]byte(groupsSample))
	if err != nil {
		t.Fatal(err)
	}
	if len(elems) != 3 {
		t.Fatalf("got %d elements", len(elems))
	}
	var first map[string]any
	if err := json.Unmarshal(elems[0], &first); err != nil || first["name"] != "Mine" {
		t.Fatalf("first = %s (%v)", elems[0], err)
	}
	for _, empty := range []string{"", " \n", "[]"} {
		if elems, err := Elements([]byte(empty)); err != nil || len(elems) != 0 {
			t.Errorf("%q: %v %v", empty, elems, err)
		}
	}
	for _, bad := range []string{"{}", "[1,", "\"x\""} {
		if _, err := Elements([]byte(bad)); err == nil {
			t.Errorf("%q accepted", bad)
		}
	}
}

func TestEditElementsReplaceKeepsSurroundingComments(t *testing.T) {
	out, err := EditElements([]byte(groupsSample), map[int]any{1: map[string]any{"name": "Ours", "models": []int{1}}}, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	got := string(out)
	for _, keep := range []string{
		"\t// the user's own group\n\t{\n\t\t\"name\": \"Mine\", // mine\n\t\t\"vendor\": \"customendpoint\"\n\t},\n",
		"\t/* ours */\n\t{\n\t\t\"models\": [\n\t\t\t1\n\t\t],\n\t\t\"name\": \"Ours\"\n\t}, // ours trailing\n",
		"\t{\"name\": \"Last\"},\n]\n",
	} {
		if !strings.Contains(got, keep) {
			t.Errorf("missing %q in:\n%s", keep, got)
		}
	}
}

func TestEditElementsRemoveDropsOwnComments(t *testing.T) {
	out, err := EditElements([]byte(groupsSample), nil, []int{1}, nil)
	if err != nil {
		t.Fatal(err)
	}
	got := string(out)
	for _, gone := range []string{"Ours", "/* ours */", "ours trailing"} {
		if strings.Contains(got, gone) {
			t.Errorf("%q left in:\n%s", gone, got)
		}
	}
	if !strings.Contains(got, "// the user's own group") || !strings.Contains(got, "{\"name\": \"Last\"},\n]") {
		t.Errorf("other elements changed:\n%s", got)
	}
	if elems, err := Elements(out); err != nil || len(elems) != 2 {
		t.Fatalf("result: %v %v", elems, err)
	}
	// Several indexes, in any order.
	out, err = EditElements([]byte(groupsSample), nil, []int{0, 2}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if elems, err := Elements(out); err != nil || len(elems) != 1 || !strings.Contains(string(elems[0]), "Ours") {
		t.Fatalf("remove 0,2: %s %v", out, err)
	}
}

func TestEditElementsAppendIndentsAndKeepsTrailingComma(t *testing.T) {
	out, err := EditElements([]byte(groupsSample), nil, nil, []any{map[string]any{"name": "New"}})
	if err != nil {
		t.Fatal(err)
	}
	if want := "\t{\"name\": \"Last\"},\n\t{\n\t\t\"name\": \"New\"\n\t},\n]\n"; !strings.HasSuffix(string(out), want) {
		t.Errorf("got:\n%s\nwant suffix:\n%s", out, want)
	}
	// Without a trailing comma; a comment on the last line stays with it.
	out, err = EditElements([]byte("[\n  {\"a\": 1} // a\n]\n"), nil, nil, []any{1})
	if err != nil {
		t.Fatal(err)
	}
	if want := "[\n  {\"a\": 1}, // a\n  1\n]\n"; string(out) != want {
		t.Errorf("got %q want %q", out, want)
	}
}

func TestEditElementsOnEmptyOrMissingFile(t *testing.T) {
	for _, src := range []string{"", "[]", "[\n]\n"} {
		out, err := EditElements([]byte(src), nil, nil, []any{map[string]any{"name": "New"}})
		if err != nil {
			t.Fatal(err)
		}
		elems, err := Elements(out)
		if err != nil || len(elems) != 1 {
			t.Fatalf("%q → %q: %v", src, out, err)
		}
		if !strings.HasPrefix(string(out), "[\n\t{\n\t\t\"name\": \"New\"\n\t}") {
			t.Errorf("%q → %q", src, out)
		}
	}
}

func TestEditElementsRejectsBadIndexes(t *testing.T) {
	if _, err := EditElements([]byte(groupsSample), map[int]any{3: 1}, nil, nil); err == nil {
		t.Error("replace out of range accepted")
	}
	if _, err := EditElements([]byte(groupsSample), nil, []int{-1}, nil); err == nil {
		t.Error("remove out of range accepted")
	}
	if _, err := EditElements([]byte(groupsSample), map[int]any{1: 1}, []int{1}, nil); err == nil {
		t.Error("replace and remove of one index accepted")
	}
}
