// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package mcpgw

import "testing"

func TestFileNameOf(t *testing.T) {
	for _, tc := range []struct {
		c    Content
		want string
	}{
		{Content{URI: "https://x/a/report.pdf"}, "report.pdf"},
		{Content{URI: "https://x/a/report.pdf?v=1#top", MimeType: "application/pdf"}, "report.pdf"},
		{Content{URI: "op://x/", MimeType: "audio/wav"}, "file.wav"},
		{Content{URI: "../..", MimeType: ""}, "file"},
		{Content{URI: "a\\b\"c", MimeType: ""}, "file"},
		{Content{MimeType: "application/x-nonsense-type"}, "file"},
	} {
		if got := FileName(tc.c); got != tc.want {
			t.Errorf("FileName(%+v) = %q, want %q", tc.c, got, tc.want)
		}
	}
}
