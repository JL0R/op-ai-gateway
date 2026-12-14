// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package vscodecfg

import (
	"op-ai-gateway-connect/internal/target"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func touchExe(t *testing.T, dir, name string) string {
	t.Helper()
	p := filepath.Join(dir, name)
	if err := os.WriteFile(p, []byte("x"), 0o755); err != nil {
		t.Fatal(err)
	}
	return p
}

func TestLocatePerOS(t *testing.T) {
	home := filepath.Join(t.TempDir(), "home")
	tests := []struct {
		name, goos, flavorFlag string
		appdata                string
		wantFlavor, wantDir    string
		cliName                string
	}{
		{"darwin stable", "darwin", "", "", "stable", filepath.Join(home, "Library", "Application Support", "Code", "User"), "code"},
		{"darwin insiders", "darwin", "insiders", "", "insiders", filepath.Join(home, "Library", "Application Support", "Code - Insiders", "User"), "code-insiders"},
		{"linux stable", "linux", "stable", "", "stable", filepath.Join(home, ".config", "Code", "User"), "code"},
		{"linux insiders", "linux", "insiders", "", "insiders", filepath.Join(home, ".config", "Code - Insiders", "User"), "code-insiders"},
		{"windows stable", "windows", "", filepath.Join(home, "Roaming"), "stable", filepath.Join(home, "Roaming", "Code", "User"), "code.cmd"},
		{"windows insiders", "windows", "insiders", filepath.Join(home, "Roaming"), "insiders", filepath.Join(home, "Roaming", "Code - Insiders", "User"), "code-insiders.cmd"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			bin := t.TempDir()
			want := touchExe(t, bin, tc.cliName)
			env := target.Env{
				Home: home,
				GOOS: tc.goos,
				Getenv: func(k string) string {
					switch k {
					case "PATH":
						return bin
					case "APPDATA":
						return tc.appdata
					}
					return ""
				},
			}
			got, err := Locate(env, "", tc.flavorFlag)
			if err != nil {
				t.Fatal(err)
			}
			if got.Flavor != tc.wantFlavor || got.UserDir != tc.wantDir || got.CLI != want {
				t.Fatalf("got %+v, want flavor=%s dir=%s cli=%s", got, tc.wantFlavor, tc.wantDir, want)
			}
		})
	}
}

func TestLocateUserDirFlagAndMissingCLI(t *testing.T) {
	env := target.Env{Home: "/h", GOOS: "linux", Getenv: func(string) string { return "" }}
	got, err := Locate(env, "/custom/User", "")
	if err != nil {
		t.Fatal(err)
	}
	if got.UserDir != "/custom/User" || got.CLI != "" || got.Flavor != "stable" {
		t.Fatalf("got %+v", got)
	}
}

func TestLocateDarwinAppBundleFallback(t *testing.T) {
	app := "/Applications/Visual Studio Code - Insiders.app/Contents/Resources/app/bin/code"
	old := statFile
	statFile = func(p string) (os.FileInfo, error) {
		if p == app {
			return os.Stat(os.Args[0])
		}
		return nil, os.ErrNotExist
	}
	t.Cleanup(func() { statFile = old })
	env := target.Env{Home: "/h", GOOS: "darwin", Getenv: func(string) string { return "" }}
	got, err := Locate(env, "", "insiders")
	if err != nil {
		t.Fatal(err)
	}
	if got.CLI != app {
		t.Fatalf("CLI = %q", got.CLI)
	}
}

func TestLocateErrors(t *testing.T) {
	env := target.Env{Home: "/h", GOOS: "linux", Getenv: func(string) string { return "" }}
	if _, err := Locate(env, "", "nightly"); err == nil || !strings.Contains(err.Error(), "stable") || !strings.Contains(err.Error(), "insiders") {
		t.Fatalf("flavor error = %v", err)
	}
	env.GOOS = "plan9"
	if _, err := Locate(env, "", ""); err == nil {
		t.Fatal("want error for unsupported GOOS")
	}
	// An explicit user dir needs no known GOOS layout.
	if _, err := Locate(env, "/x", ""); err != nil {
		t.Fatalf("userDirFlag on unknown GOOS: %v", err)
	}
}

func TestLocateWindowsAppDataUnset(t *testing.T) {
	env := target.Env{Home: filepath.Join("C:", "Users", "u"), GOOS: "windows", Getenv: func(string) string { return "" }}
	got, err := Locate(env, "", "")
	if err != nil {
		t.Fatal(err)
	}
	if want := filepath.Join(env.Home, "AppData", "Roaming", "Code", "User"); got.UserDir != want {
		t.Fatalf("UserDir = %q, want %q", got.UserDir, want)
	}
}
