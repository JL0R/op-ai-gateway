//go:build windows

package fsx

import (
	"os"
	"testing"

	"golang.org/x/sys/windows"
)

func TestIsLinkUnsupportedWindows(t *testing.T) {
	link := func(e error) error { return &os.LinkError{Op: "link", Old: "a", New: "b", Err: e} }
	for _, tc := range []struct {
		name string
		err  error
		want bool
	}{
		{"not same device", link(windows.ERROR_NOT_SAME_DEVICE), true},
		{"not supported", link(windows.ERROR_NOT_SUPPORTED), true},
		{"invalid function", link(windows.ERROR_INVALID_FUNCTION), true},
		{"access denied", link(windows.ERROR_ACCESS_DENIED), true},
		{"too many links is no capability", link(windows.ERROR_TOO_MANY_LINKS), false},
		{"file not found", link(windows.ERROR_FILE_NOT_FOUND), false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := IsLinkUnsupported(tc.err); got != tc.want {
				t.Fatalf("IsLinkUnsupported(%v) = %v, want %v", tc.err, got, tc.want)
			}
		})
	}
	if !IsLinkLimit(link(windows.ERROR_TOO_MANY_LINKS)) {
		t.Fatal("ERROR_TOO_MANY_LINKS is not a link limit")
	}
}
