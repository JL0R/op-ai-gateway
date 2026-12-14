// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

// Package vscodecfg finds a VS Code install and edits its JSONC settings
// files. It is pure path resolution and bytes-in/bytes-out editing; callers
// write the result through fsx.Apply.
package vscodecfg

import (
	"fmt"
	"op-ai-gateway-connect/internal/target"
	"op-ai-gateway-connect/internal/targetutil"
	"os"
	"path/filepath"
)

// Flavors of VS Code.
const (
	FlavorStable   = "stable"
	FlavorInsiders = "insiders"
)

// Install is a located VS Code install.
type Install struct {
	Flavor  string // FlavorStable or FlavorInsiders
	UserDir string // the "User" settings directory; need not exist
	CLI     string // the code CLI, "" when none was found
}

// statFile is replaceable so the macOS app-bundle fallback is testable.
var statFile = os.Stat

// Locate resolves the VS Code user directory and CLI from env. A non-empty
// userDirFlag is used verbatim. An empty flavorFlag means stable. A missing
// CLI is not an error: it is only needed to install the extension.
func Locate(env target.Env, userDirFlag, flavorFlag string) (Install, error) {
	flavor := flavorFlag
	if flavor == "" {
		flavor = FlavorStable
	}
	if flavor != FlavorStable && flavor != FlavorInsiders {
		return Install{}, fmt.Errorf("unbekannte VS-Code-Variante %q (erlaubt: %s, %s)", flavorFlag, FlavorStable, FlavorInsiders)
	}
	product, cliName, appName := "Code", "code", "Visual Studio Code"
	if flavor == FlavorInsiders {
		product, cliName, appName = "Code - Insiders", "code-insiders", "Visual Studio Code - Insiders"
	}

	userDir := userDirFlag
	if userDir == "" {
		switch env.GOOS {
		case "darwin":
			userDir = filepath.Join(env.Home, "Library", "Application Support", product, "User")
		case "linux":
			userDir = filepath.Join(env.Home, ".config", product, "User")
		case "windows":
			appData := targetutil.Getenv(env, "APPDATA")
			if appData == "" {
				appData = filepath.Join(env.Home, "AppData", "Roaming")
			}
			userDir = filepath.Join(appData, product, "User")
		default:
			return Install{}, fmt.Errorf("VS Code wird auf %q nicht unterstützt", env.GOOS)
		}
	}

	cli, ok := findOnPath(env, cliName)
	if !ok && env.GOOS == "darwin" {
		bundle := filepath.Join("/Applications", appName+".app", "Contents", "Resources", "app", "bin", "code")
		if info, err := statFile(bundle); err == nil && info.Mode().IsRegular() {
			cli = bundle
		}
	}
	return Install{Flavor: flavor, UserDir: userDir, CLI: cli}, nil
}

// findOnPath looks name up in the PATH of env. It mirrors cliversion.Find,
// except that on Windows VS Code ships a name.cmd launcher rather than an
// .exe. Relative PATH entries are skipped. filepath.SplitList and IsAbs use
// the host's rules, not env.GOOS; that is fine because in production
// env.GOOS == runtime.GOOS.
func findOnPath(env target.Env, name string) (string, bool) {
	file := name
	if env.GOOS == "windows" {
		file += ".cmd"
	}
	for _, dir := range filepath.SplitList(targetutil.Getenv(env, "PATH")) {
		if dir == "" || !filepath.IsAbs(dir) {
			continue
		}
		p := filepath.Join(dir, file)
		info, err := statFile(p)
		if err != nil || !info.Mode().IsRegular() {
			continue
		}
		if env.GOOS != "windows" && info.Mode().Perm()&0o111 == 0 {
			continue
		}
		return p, true
	}
	return "", false
}
