// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package vscodecfg

import (
	"encoding/json"
	"strings"
	"testing"
)

const sample = `{
	// editor look
	"editor.fontSize": 14, // keep
	/* block */
	"github.copilot.enable": {
		"*": true,
	},
	"zzz": "last",
}
`

func TestSetKeysPreservesCommentsAndTrailingCommas(t *testing.T) {
	out, err := SetKeys([]byte(sample), map[string]any{
		"editor.fontSize": 16,
		"chat.models":     map[string]any{"a": []string{"x"}},
	}, nil)
	if err != nil {
		t.Fatal(err)
	}
	got := string(out)
	for _, line := range []string{
		"\t// editor look\n",
		"\t/* block */\n",
		"\t\"github.copilot.enable\": {\n\t\t\"*\": true,\n\t},\n",
		"\t\"zzz\": \"last\",\n",
	} {
		if !strings.Contains(got, line) {
			t.Errorf("untouched text %q missing in:\n%s", line, got)
		}
	}
	if !strings.Contains(got, "\"editor.fontSize\": 16, // keep") {
		t.Errorf("replaced value or its comment wrong:\n%s", got)
	}
	if !strings.Contains(got, "\t\"chat.models\": {\n\t\t\"a\": [\n\t\t\t\"x\"\n\t\t]\n\t}") {
		t.Errorf("appended value not indented:\n%s", got)
	}
	if strings.Index(got, "chat.models") < strings.Index(got, "\"zzz\"") {
		t.Errorf("new key must be appended last:\n%s", got)
	}
	raw, ok, err := GetKey(out, "chat.models")
	if err != nil || !ok || string(raw) == "" {
		t.Fatalf("GetKey = %s %v %v", raw, ok, err)
	}
	if _, _, err := GetKey(out, "zzz"); err != nil {
		t.Fatalf("result is not valid JSONC: %v", err)
	}
	// Setting the same value again changes nothing.
	again, err := SetKeys(out, map[string]any{"editor.fontSize": 16}, nil)
	if err != nil || string(again) != got {
		t.Fatalf("not idempotent: %v\n%s", err, again)
	}
}

func TestSetKeysOnEmptyOrMissingFile(t *testing.T) {
	for _, in := range []string{"", "  \n\t"} {
		out, err := SetKeys([]byte(in), map[string]any{"a": 1, "b": "x"}, nil)
		if err != nil {
			t.Fatal(err)
		}
		want := "{\n\t\"a\": 1,\n\t\"b\": \"x\"\n}\n"
		if string(out) != want {
			t.Fatalf("got %q want %q", out, want)
		}
	}
	out, err := SetKeys([]byte("{}"), map[string]any{"a": 1}, nil)
	if err != nil || !strings.Contains(string(out), "\"a\": 1") {
		t.Fatalf("%q %v", out, err)
	}
}

func TestSetKeysRejectsNonObject(t *testing.T) {
	if _, err := SetKeys([]byte("[1]"), map[string]any{"a": 1}, nil); err == nil {
		t.Fatal("want error")
	}
	if _, err := SetKeys([]byte("{"), map[string]any{"a": 1}, nil); err == nil {
		t.Fatal("want error for invalid input")
	}
}

func TestRemoveKeys(t *testing.T) {
	out, err := SetKeys([]byte(sample), nil, []string{"editor.fontSize", "nope"})
	if err != nil {
		t.Fatal(err)
	}
	got := string(out)
	if strings.Contains(got, "fontSize") {
		t.Fatalf("key not removed:\n%s", got)
	}
	if !strings.Contains(got, "\t\"zzz\": \"last\",\n}") || !strings.Contains(got, "\"*\": true,") {
		t.Fatalf("neighbours damaged:\n%s", got)
	}
	// Removing the last key keeps the rest valid.
	out, err = SetKeys(out, nil, []string{"zzz"})
	if err != nil {
		t.Fatal(err)
	}
	if _, ok, err := GetKey(out, "github.copilot.enable"); err != nil || !ok {
		t.Fatalf("%v %v\n%s", ok, err, out)
	}
	// Removing from empty input is a no-op that still yields an object.
	out, err = SetKeys(nil, nil, []string{"a"})
	if err != nil || strings.TrimSpace(string(out)) != "{}" {
		t.Fatalf("%q %v", out, err)
	}
}

func TestGetKey(t *testing.T) {
	raw, ok, err := GetKey([]byte(sample), "github.copilot.enable")
	if err != nil || !ok {
		t.Fatal(ok, err)
	}
	var v map[string]bool
	if err := json.Unmarshal(raw, &v); err != nil || !v["*"] {
		t.Fatalf("raw=%s err=%v", raw, err)
	}
	if _, ok, _ := GetKey([]byte(sample), "missing"); ok {
		t.Fatal("missing key reported present")
	}
	if _, ok, err := GetKey(nil, "a"); ok || err != nil {
		t.Fatalf("empty input: %v %v", ok, err)
	}
}

func TestSetKeysDuplicateKeysLastWins(t *testing.T) {
	src := "{\n\t\"a\": 1,\n\t\"b\": 0,\n\t\"a\": 2\n}\n"
	out, err := SetKeys([]byte(src), map[string]any{"a": 9}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if want := "{\n\t\"a\": 1,\n\t\"b\": 0,\n\t\"a\": 9\n}\n"; string(out) != want {
		t.Fatalf("got %q want %q", out, want)
	}
	raw, ok, err := GetKey(out, "a")
	if err != nil || !ok || string(raw) != "9" {
		t.Fatalf("GetKey = %s %v %v", raw, ok, err)
	}
	raw, _, _ = GetKey([]byte(src), "a")
	if string(raw) != "2" {
		t.Fatalf("GetKey on source = %s, want last duplicate", raw)
	}
	out, err = SetKeys([]byte(src), nil, []string{"a"})
	if err != nil || strings.Contains(string(out), "\"a\"") {
		t.Fatalf("remove must drop all duplicates: %q %v", out, err)
	}
}

func TestSetKeysAppendKeepsTrailingCommentWithItsMember(t *testing.T) {
	tests := []struct{ name, in, want string }{
		{"line comment after comma", "{\n\t\"a\": 1, // c\n}", "{\n\t\"a\": 1, // c\n\t\"b\": 2,\n}"},
		{"line comment without comma", "{\"a\":1 // c\n}", "{\"a\":1, // c\n\t\"b\": 2\n}"},
		{"block comment", "{\n\t\"a\": 1 /* x */\n}", "{\n\t\"a\": 1, /* x */\n\t\"b\": 2\n}"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			out, err := SetKeys([]byte(tc.in), map[string]any{"b": 2}, nil)
			if err != nil {
				t.Fatal(err)
			}
			if string(out) != tc.want {
				t.Fatalf("got %q want %q", out, tc.want)
			}
			if raw, ok, err := GetKey(out, "b"); err != nil || !ok || string(raw) != "2" {
				t.Fatalf("not valid JSONC: %s %v %v", raw, ok, err)
			}
		})
	}
}

func TestRemoveKeyDropsItsComments(t *testing.T) {
	src := "{\n\t\"a\": 1,\n\t// about b\n\t\"b\": 2, // b trailing\n\t\"c\": 3, // c trailing\n}\n"
	out, err := SetKeys([]byte(src), nil, []string{"b"})
	if err != nil {
		t.Fatal(err)
	}
	if want := "{\n\t\"a\": 1,\n\t\"c\": 3, // c trailing\n}\n"; string(out) != want {
		t.Fatalf("middle: got %q want %q", out, want)
	}
	out, err = SetKeys([]byte(src), nil, []string{"c"})
	if err != nil {
		t.Fatal(err)
	}
	if want := "{\n\t\"a\": 1,\n\t// about b\n\t\"b\": 2, // b trailing\n}\n"; string(out) != want {
		t.Fatalf("last: got %q want %q", out, want)
	}
	out, err = SetKeys([]byte(src), nil, []string{"a"})
	if err != nil || !strings.HasPrefix(string(out), "{\n\t// about b\n\t\"b\": 2,") {
		t.Fatalf("first: %q %v", out, err)
	}
}

func TestSetKeysReplaceWithMultilineValue(t *testing.T) {
	src := "{\n  \"a\": 1, // keep\n  \"b\": true\n}\n"
	out, err := SetKeys([]byte(src), map[string]any{"a": map[string]any{"x": []int{1}}}, nil)
	if err != nil {
		t.Fatal(err)
	}
	want := "{\n  \"a\": {\n    \"x\": [\n      1\n    ]\n  }, // keep\n  \"b\": true\n}\n"
	if string(out) != want {
		t.Fatalf("got %q want %q", out, want)
	}
}
