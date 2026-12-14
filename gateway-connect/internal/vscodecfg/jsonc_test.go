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
