// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package provider

import (
	"errors"
	"net/http"
	"strings"
	"testing"
)

func TestUpstreamErrorCodeType(t *testing.T) {
	long := strings.Repeat("x", 150)
	cases := []struct{ name, body, code, typ string }{
		{"strings", `{"error":{"code":"quota_exceeded","type":"billing","message":"never read"}}`, "quota_exceeded", "billing"},
		{"numeric code", `{"error":{"code":429}}`, "429", ""},
		{"truncated", `{"error":{"code":"` + long + `"}}`, strings.Repeat("x", UpstreamErrorFieldMax), ""},
		{"control chars", `{"error":{"type":"a\nb"}}`, "", "a b"},
		{"not json", `rate limited`, "", ""},
		{"object code", `{"error":{"code":{"a":1}}}`, "", ""},
		{"no error", `{"message":"x"}`, "", ""},
	}
	for _, tc := range cases {
		code, typ := UpstreamErrorCodeType([]byte(tc.body))
		if code != tc.code || typ != tc.typ {
			t.Errorf("%s: got (%q, %q), want (%q, %q)", tc.name, code, typ, tc.code, tc.typ)
		}
	}
}

func TestUpstreamStatusErrorCarriesLimitCodeAndType(t *testing.T) {
	resp := &http.Response{StatusCode: http.StatusTooManyRequests, Header: http.Header{}}
	err := upstreamStatusError(resp, `{ "error": { "code": "quota_exceeded", "type": "billing" } }`)
	var limit *LimitError
	if !errors.As(err, &limit) || limit.Code != "quota_exceeded" || limit.Type != "billing" {
		t.Fatalf("err = %#v, want a LimitError with code and type", err)
	}
}
