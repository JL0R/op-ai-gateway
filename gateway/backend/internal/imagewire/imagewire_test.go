// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package imagewire

import (
	"encoding/json"
	"strings"
	"testing"
)

func TestPartsFromEmitsOneImagePartPerItemWithItsRevisedPrompt(t *testing.T) {
	raw, err := PartsFrom(Response{OutputFormat: "png", Data: []Item{
		{B64JSON: "AAAA", RevisedPrompt: "a red cat"},
		{B64JSON: ""},
		{B64JSON: "BBBB"},
	}})
	if err != nil {
		t.Fatalf("PartsFrom: %v", err)
	}
	want := `[{"type":"text","text":"a red cat"},{"type":"image_url","image_url":{"url":"data:image/png;base64,AAAA"}},{"type":"image_url","image_url":{"url":"data:image/png;base64,BBBB"}}]`
	if string(raw) != want {
		t.Fatalf("parts = %s, want %s", raw, want)
	}
	if !json.Valid(raw) {
		t.Fatal("parts are not valid JSON")
	}
}

func TestPartsFromRefusesAnEmptyOrUnnamedResponse(t *testing.T) {
	if _, err := PartsFrom(Response{OutputFormat: "png", Data: []Item{{}}}); err == nil || err.Error() != NoImageMessage {
		t.Fatalf("no payload: err = %v, want %q", err, NoImageMessage)
	}
	if _, err := PartsFrom(Response{Data: []Item{{B64JSON: "AAAA"}}}); err == nil || err.Error() != FormatUnknownMessage {
		t.Fatalf("no format: err = %v, want %q", err, FormatUnknownMessage)
	}
}

func TestUpstreamErrorCode(t *testing.T) {
	if got := UpstreamErrorCode([]byte(`{"error":{"code":"images.upstream_error","message":"x"}}`), "502 Bad Gateway"); got != "images.upstream_error" {
		t.Fatalf("envelope code = %q", got)
	}
	for _, body := range []string{`<html>`, `{"error":{"code":"  "}}`, ``} {
		if got := UpstreamErrorCode([]byte(body), "503 Service Unavailable"); got != "upstream status 503 Service Unavailable" {
			t.Fatalf("fallback for %q = %q", body, got)
		}
	}
}

// MediaType is the one place an upstream-controlled string is
// interpolated into a URL the browser loads and the download names a file
// from, so what it accepts is pinned directly rather than only through the
// end-to-end cases above.
func TestMediaTypeAcceptsOnlyABareSubtype(t *testing.T) {
	cases := []struct {
		name         string
		outputFormat string
		want         string
		wantErr      bool
	}{
		{name: "the value sd-server reports", outputFormat: "png", want: "image/png"},
		{name: "another real value", outputFormat: "jpeg", want: "image/jpeg"},
		{name: "surrounding space", outputFormat: "  webp  ", want: "image/webp"},
		{name: "case is normalised, a media type is case-insensitive", outputFormat: "PNG", want: "image/png"},
		// Absent: the media type is unknown, and image/png would be invented.
		{name: "absent", outputFormat: "", wantErr: true},
		// A full media type is refused rather than repaired: accepting one
		// would let an upstream choose the whole type, and "text/html" in a
		// data: URL is saved and opened as markup.
		{name: "a full media type", outputFormat: "image/png", wantErr: true},
		{name: "a forged type", outputFormat: "text/html", wantErr: true},
		// Anything that could break out of the data: URL's own grammar.
		{name: "url punctuation", outputFormat: `png;base64,AAAA`, wantErr: true},
		{name: "a comma", outputFormat: "png,x", wantErr: true},
		// The length is bounded (32) independently of the alphabet check: an
		// upstream-controlled string this long, interpolated into every data:
		// URL the part produces, has no legitimate reason to exceed a real
		// media subtype's length -- see subtypePattern's own doc comment.
		{name: "at the 32-char length cap", outputFormat: strings.Repeat("a", 32), want: "image/" + strings.Repeat("a", 32)},
		{name: "one character past the cap is refused", outputFormat: strings.Repeat("a", 33), wantErr: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := MediaType(tc.outputFormat)
			if tc.wantErr {
				if err == nil {
					t.Fatalf("MediaType(%q) = %q, want an error", tc.outputFormat, got)
				}
				if err.Error() != FormatUnknownMessage {
					t.Fatalf("error = %q, want %q", err, FormatUnknownMessage)
				}
				return
			}
			if err != nil {
				t.Fatalf("MediaType(%q): %v", tc.outputFormat, err)
			}
			if got != tc.want {
				t.Fatalf("MediaType(%q) = %q, want %q", tc.outputFormat, got, tc.want)
			}
		})
	}
}
