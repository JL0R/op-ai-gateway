// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package runtime

import (
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"testing"
)

// TestInjectLibraryDirs: the dirs are prepended to the GOOS's library path
// variable -- PATH with ";" on windows (key matched case-insensitively,
// its spelling kept), LD_LIBRARY_PATH with ":" on linux, DYLD_LIBRARY_PATH
// with ":" on darwin -- the existing value kept after them, a dir already
// present (or listed twice) added once, and an empty existing value giving
// no trailing separator. No dirs, or only present ones, leave env as it is;
// the input slice is never written.
func TestInjectLibraryDirs(t *testing.T) {
	cases := []struct {
		name string
		goos string
		env  []string
		dirs []string
		want []string
	}{
		{"linux, unset", "linux", []string{"HOME=/h"}, []string{"/s/a", "/s/b"}, []string{"HOME=/h", "LD_LIBRARY_PATH=/s/a:/s/b"}},
		{"linux, existing kept", "linux", []string{"LD_LIBRARY_PATH=/opt/x", "HOME=/h"}, []string{"/s/a"}, []string{"LD_LIBRARY_PATH=/s/a:/opt/x", "HOME=/h"}},
		{"linux, empty existing", "linux", []string{"LD_LIBRARY_PATH="}, []string{"/s/a"}, []string{"LD_LIBRARY_PATH=/s/a"}},
		{"linux, present dir skipped", "linux", []string{"LD_LIBRARY_PATH=/s/a:/opt/x"}, []string{"/s/a", "/s/b", "/s/b"}, []string{"LD_LIBRARY_PATH=/s/b:/s/a:/opt/x"}},
		{"linux, all present", "linux", []string{"LD_LIBRARY_PATH=/s/a"}, []string{"/s/a"}, []string{"LD_LIBRARY_PATH=/s/a"}},
		{"linux, case-sensitive key", "linux", []string{"ld_library_path=/x"}, []string{"/s/a"}, []string{"ld_library_path=/x", "LD_LIBRARY_PATH=/s/a"}},
		{"linux, last duplicate edited", "linux", []string{"LD_LIBRARY_PATH=/one", "LD_LIBRARY_PATH=/two"}, []string{"/s/a"}, []string{"LD_LIBRARY_PATH=/one", "LD_LIBRARY_PATH=/s/a:/two"}},
		{"linux, PATH untouched", "linux", []string{"PATH=/usr/bin"}, []string{"/s/a"}, []string{"PATH=/usr/bin", "LD_LIBRARY_PATH=/s/a"}},
		{"darwin", "darwin", []string{"DYLD_LIBRARY_PATH=/opt/x", "LD_LIBRARY_PATH=/l"}, []string{"/s/a"}, []string{"DYLD_LIBRARY_PATH=/s/a:/opt/x", "LD_LIBRARY_PATH=/l"}},
		{"darwin, unset", "darwin", nil, []string{"/s/a"}, []string{"DYLD_LIBRARY_PATH=/s/a"}},
		{"windows, spelling kept", "windows", []string{`Path=C:\Windows\system32`}, []string{`D:\ai\.shared\cudart\12.4`}, []string{`Path=D:\ai\.shared\cudart\12.4;C:\Windows\system32`}},
		{"windows, present dir folded", "windows", []string{`PATH=d:\AI\.shared\cudart\12.4;C:\Windows`}, []string{`D:\ai\.shared\cudart\12.4`}, []string{`PATH=d:\AI\.shared\cudart\12.4;C:\Windows`}},
		{"windows, unset", "windows", []string{`SYSTEMROOT=C:\Windows`}, []string{`D:\s`}, []string{`SYSTEMROOT=C:\Windows`, `PATH=D:\s`}},
		{"windows, drive entries ignored", "windows", []string{`=C:=C:\`, `path=C:\x`}, []string{`D:\s`}, []string{`=C:=C:\`, `path=D:\s;C:\x`}},
		{"windows, LD_LIBRARY_PATH untouched", "windows", []string{"LD_LIBRARY_PATH=/l"}, []string{`D:\s`}, []string{"LD_LIBRARY_PATH=/l", `PATH=D:\s`}},
		{"no dirs", "linux", []string{"LD_LIBRARY_PATH=/x"}, nil, []string{"LD_LIBRARY_PATH=/x"}},
		{"empty dir ignored", "linux", []string{"HOME=/h"}, []string{""}, []string{"HOME=/h"}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			in := slices.Clone(c.env)
			got := injectLibraryDirs(c.env, c.goos, c.dirs)
			if !reflect.DeepEqual(got, c.want) && !(len(got) == 0 && len(c.want) == 0) {
				t.Fatalf("injectLibraryDirs = %q, want %q", got, c.want)
			}
			if !reflect.DeepEqual(c.env, in) {
				t.Fatalf("the input env was written: %q, was %q", c.env, in)
			}
		})
	}
}

// TestWithLibraryDirsKeepsSpans: injecting into an entry shifts its secret
// spans with it and keeps its provenance; a new entry is agent-provided and
// carries no span, so the masked report of the launch stays right.
func TestWithLibraryDirsKeepsSpans(t *testing.T) {
	ex := expandedSpec{
		env:         []string{"HOME=/h", "LD_LIBRARY_PATH=/tok/x"},
		envSpans:    [][]secretSpan{nil, {{start: 17, end: 20, name: "T", mask: "${AGENT_ENV:T}"}}},
		envFromSpec: []bool{false, true},
	}
	got := ex.withLibraryDirs("linux", []string{"/s/a"})
	if got.env[1] != "LD_LIBRARY_PATH=/s/a:/tok/x" || !got.envFromSpec[1] {
		t.Fatalf("entry = %q (from spec %v)", got.env[1], got.envFromSpec[1])
	}
	if sp := got.envSpans[1][0]; got.env[1][sp.start:sp.end] != "tok" {
		t.Fatalf("span covers %q, want %q", got.env[1][sp.start:sp.end], "tok")
	}
	if ex.env[1] != "LD_LIBRARY_PATH=/tok/x" || ex.envSpans[1][0].start != 17 {
		t.Fatal("the original expansion was written")
	}
	added := expandedSpec{env: []string{"HOME=/h"}, envSpans: [][]secretSpan{nil}, envFromSpec: []bool{false}}.withLibraryDirs("darwin", []string{"/s/a"})
	if len(added.env) != 2 || added.env[1] != "DYLD_LIBRARY_PATH=/s/a" || added.envFromSpec[1] || added.envSpans[1] != nil {
		t.Fatalf("added = %+v", added)
	}
}

// TestCheckLibraryDirs: only absolute, clean dirs without the host's list
// separator are injected.
func TestCheckLibraryDirs(t *testing.T) {
	root := t.TempDir()
	sep := string(filepath.Separator)
	ok := []string{filepath.Join(root, ".shared", "cudart", "12.4"), filepath.Join(root, ".shared", "cublas", "12.4", "lib")}
	if err := checkLibraryDirs(ok); err != nil {
		t.Fatalf("checkLibraryDirs(%q) = %v", ok, err)
	}
	for _, bad := range [][]string{
		{filepath.Join("relative", "dir")},
		{root + sep + ".." + sep + "etc"},
		{ok[0] + sep},
		{root + string(os.PathListSeparator) + "b"},
		{""},
		{ok[0], "lib"},
	} {
		if err := checkLibraryDirs(bad); err == nil {
			t.Errorf("checkLibraryDirs(%q) accepted", bad)
		}
	}
}
