// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package files

import "testing"

func TestRootOuterPath(t *testing.T) {
	r := Root{Path: "/project/p"}
	if got := r.outer("/"); got != "/project/p" {
		t.Errorf("outer(/) = %q", got)
	}
	if got := r.outer("/a/b"); got != "/project/p/a/b" {
		t.Errorf("outer(/a/b) = %q", got)
	}
}
