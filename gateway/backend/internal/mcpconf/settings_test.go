// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package mcpconf

import (
	"encoding/json"
	"errors"
	"strings"
	"testing"
)

func web(extra string) json.RawMessage {
	body := `"provider":"searxng","searxng_url":"https://s.example.org"`
	if extra != "" {
		body += "," + extra
	}
	return json.RawMessage("{" + body + "}")
}

func TestParseSettingsDefaultsAndRanges(t *testing.T) {
	v, err := ParseSettings(KindWebSearch, web(""))
	if err != nil {
		t.Fatal(err)
	}
	s := v.(WebSearchSettings)
	if s.MaxResults != 8 || s.FetchMaxBytes != 5<<20 || s.CallsPerMinute != 30 || s.Approval != ApprovalAuto || s.FilterMode != FilterAllowlist {
		t.Fatalf("defaults = %+v", s)
	}
	if v, _ := ParseSettings(KindWebSearch, web(`"max_results":0`)); v.(WebSearchSettings).MaxResults != 8 {
		t.Fatal("max_results 0 must default to 8")
	}
	manyDomains := make([]string, 201)
	for i := range manyDomains {
		manyDomains[i] = "\"d" + strings.Repeat("a", i%5) + string(rune('a'+i%26)) + string(rune('a'+i/26)) + ".com\""
	}
	bad := map[string]json.RawMessage{
		"max_results 21":       web(`"max_results":21`),
		"max_results negative": web(`"max_results":-1`),
		"fetch 65535":          web(`"fetch_max_bytes":65535`),
		"fetch above 20 MiB":   web(`"fetch_max_bytes":20971521`),
		"calls 601":            web(`"calls_per_minute":601`),
		"201 domains":          web(`"domains":[` + strings.Join(manyDomains, ",") + `]`),
		"bad provider":         json.RawMessage(`{"provider":"bing"}`),
		"no provider":          json.RawMessage(`{}`),
		"searxng without url":  json.RawMessage(`{"provider":"searxng"}`),
		"searxng ftp url":      json.RawMessage(`{"provider":"searxng","searxng_url":"ftp://x"}`),
		"url with userinfo":    json.RawMessage(`{"provider":"searxng","searxng_url":"https://u:p@x.org"}`),
		"bad filter mode":      web(`"filter_mode":"deny"`),
		"bad approval":         web(`"approval":"never"`),
		"not an object":        json.RawMessage(`[1]`),
		"wrong type":           web(`"max_results":"8"`),
	}
	for name, raw := range bad {
		if _, err := ParseSettings(KindWebSearch, raw); !errors.Is(err, ErrSettingsInvalid) {
			t.Errorf("%s: err = %v, want ErrSettingsInvalid", name, err)
		}
	}
	if _, err := ParseSettings(KindWebSearch, web(`"domains":["https://x.com"]`)); !errors.Is(err, ErrDomainInvalid) {
		t.Errorf("bad domain err = %v", err)
	}
	if _, err := ParseSettings(KindWebSearch, json.RawMessage(`{"provider":"duckduckgo"}`)); err != nil {
		t.Errorf("duckduckgo needs no url: %v", err)
	}
	if _, err := ParseSettings("nope", nil); !errors.Is(err, ErrSettingsInvalid) {
		t.Errorf("unknown kind err = %v", err)
	}
}

func TestParseSettingsNormalisesDomains(t *testing.T) {
	v, err := ParseSettings(KindWebSearch, web(`"domains":["Example.COM","example.com.","bücher.de"]`))
	if err != nil {
		t.Fatal(err)
	}
	if got := v.(WebSearchSettings).Domains; len(got) != 2 || got[0] != "example.com" || got[1] != "xn--bcher-kva.de" {
		t.Fatalf("domains = %v", got)
	}
}

func TestParseSettingsImagesAndContainer(t *testing.T) {
	v, err := ParseSettings(KindImages, json.RawMessage(`{"models":["a","b"],"default_model":"b"}`))
	if err != nil {
		t.Fatal(err)
	}
	if s := v.(ImagesSettings); s.CallsPerMinute != 30 || s.Approval != ApprovalAuto || s.DefaultModel != "b" {
		t.Fatalf("images = %+v", s)
	}
	if _, err := ParseSettings(KindImages, json.RawMessage(`{"models":["a"],"default_model":"z"}`)); !errors.Is(err, ErrSettingsInvalid) {
		t.Errorf("default_model outside models: %v", err)
	}
	if _, err := ParseSettings(KindImages, json.RawMessage(`{"default_model":"z"}`)); err != nil {
		t.Errorf("default_model with empty models is fine: %v", err)
	}
	c, err := ParseSettings(KindContainer, nil)
	if err != nil || c.(ContainerSettings).Approval != ApprovalRequired {
		t.Fatalf("container default = %+v, %v", c, err)
	}
	if ApprovalOf(KindContainer, nil) != ApprovalRequired || ApprovalOf(KindImages, json.RawMessage(`{"approval":"required"}`)) != ApprovalRequired ||
		ApprovalOf(KindWebSearch, json.RawMessage(`garbage`)) != ApprovalAuto {
		t.Fatal("ApprovalOf")
	}
}

func fakeSeal(s string) (string, error) { return "enc:" + s, nil }

func TestMergeAndMaskSecrets(t *testing.T) {
	cur := json.RawMessage(`{"provider":"brave","brave_api_key":"enc:old","searxng_auth_header":"enc:hdr"}`)
	read := func(raw json.RawMessage) map[string]any {
		var m map[string]any
		if err := json.Unmarshal(raw, &m); err != nil {
			t.Fatal(err)
		}
		return m
	}
	keep, err := MergeSecrets(KindWebSearch, cur, json.RawMessage(`{"provider":"brave","max_results":3}`), fakeSeal)
	if err != nil {
		t.Fatal(err)
	}
	if m := read(keep); m["brave_api_key"] != "enc:old" || m["searxng_auth_header"] != "enc:hdr" || m["max_results"] != float64(3) {
		t.Fatalf("absent keeps: %v", m)
	}
	clr, _ := MergeSecrets(KindWebSearch, cur, json.RawMessage(`{"brave_api_key":""}`), fakeSeal)
	if m := read(clr); m["brave_api_key"] != nil || m["searxng_auth_header"] != "enc:hdr" {
		t.Fatalf("empty clears only that key: %v", m)
	}
	set, _ := MergeSecrets(KindWebSearch, cur, json.RawMessage(`{"brave_api_key":"new"}`), fakeSeal)
	if m := read(set); m["brave_api_key"] != "enc:new" {
		t.Fatalf("value is sealed: %v", m)
	}
	for _, bad := range []string{`{"brave_api_key":5}`, `{"brave_api_key":"a\nb"}`, `[]`} {
		if _, err := MergeSecrets(KindWebSearch, cur, json.RawMessage(bad), fakeSeal); !errors.Is(err, ErrSettingsInvalid) {
			t.Errorf("%s: err = %v", bad, err)
		}
	}
	sealErr := errors.New("no key")
	if _, err := MergeSecrets(KindWebSearch, nil, json.RawMessage(`{"brave_api_key":"x"}`), func(string) (string, error) { return "", sealErr }); !errors.Is(err, sealErr) {
		t.Errorf("seal error not returned: %v", err)
	}
	masked := read(MaskSecrets(KindWebSearch, set))
	if _, has := masked["brave_api_key"]; has || masked["brave_api_key_set"] != true || masked["searxng_auth_header_set"] != true {
		t.Fatalf("mask = %v", masked)
	}
	if strings.Contains(string(MaskSecrets(KindWebSearch, set)), "enc:") {
		t.Fatal("mask leaks the sealed value")
	}
	if m := read(MaskSecrets(KindWebSearch, json.RawMessage(`{}`))); m["brave_api_key_set"] != false {
		t.Fatalf("unset: %v", m)
	}
	opened, err := OpenSecrets(KindWebSearch, set, func(s string) (string, error) { return strings.TrimPrefix(s, "enc:"), nil })
	if err != nil || read(opened)["brave_api_key"] != "new" {
		t.Fatalf("open = %s, %v", opened, err)
	}
	if got := SecretFields(KindImages); got != nil {
		t.Fatalf("images has no secrets: %v", got)
	}
}
