// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

// Command fakecode is a minimal stand-in for the VS Code `code` CLI used by
// the package tests. FAKECODE_DIR names a directory that receives
// calls.jsonl (one JSON line per invocation: argv, environment and, for
// --install-extension, the SHA-256 of the installed file) and installed
// (the extension ids it installed, one per line). It understands
// --install-extension <file> --force, --uninstall-extension <id> and
// --list-extensions --show-versions. FAKECODE_FAIL makes every call print
// its value to stderr and exit 1; FAKECODE_VERSION is the version installs
// report (default 0.1.0); FAKECODE_SLEEP (a Go duration) delays
// --list-extensions.
package main

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"
)

const extensionID = "op-ai-gateway.op-ai-gateway"

func main() {
	dir := os.Getenv("FAKECODE_DIR")
	args := os.Args[1:]
	call := map[string]any{"args": args, "env": os.Environ()}
	// fail exits without running deferred calls, so it records itself.
	defer func() { record(dir, call) }()
	if msg := os.Getenv("FAKECODE_FAIL"); msg != "" {
		fail(dir, call, msg)
	}
	installed := readInstalled(dir)
	switch {
	case len(args) == 3 && args[0] == "--install-extension" && args[2] == "--force":
		data, err := os.ReadFile(args[1])
		if err != nil {
			fail(dir, call, "cannot read "+args[1])
		}
		sum := sha256.Sum256(data)
		call["sha256"] = hex.EncodeToString(sum[:])
		if fi, err := os.Stat(args[1]); err == nil {
			call["mode"] = fmt.Sprintf("%o", fi.Mode().Perm())
		}
		if !slices.Contains(installed, extensionID) {
			installed = append(installed, extensionID)
		}
		writeInstalled(dir, installed)
	case len(args) == 2 && args[0] == "--uninstall-extension":
		i := slices.Index(installed, args[1])
		if i < 0 {
			fail(dir, call, "Extension '"+args[1]+"' is not installed.")
		}
		writeInstalled(dir, slices.Delete(installed, i, i+1))
	case len(args) == 2 && args[0] == "--list-extensions" && args[1] == "--show-versions":
		if d, err := time.ParseDuration(os.Getenv("FAKECODE_SLEEP")); err == nil {
			time.Sleep(d)
		}
		version := os.Getenv("FAKECODE_VERSION")
		if version == "" {
			version = "0.1.0"
		}
		fmt.Println("github.copilot-chat@0.30.0")
		for _, id := range installed {
			fmt.Println(id + "@" + version)
		}
	default:
		fail(dir, call, "unexpected arguments")
	}
}

func fail(dir string, call map[string]any, msg string) {
	fmt.Fprintln(os.Stderr, msg)
	record(dir, call)
	os.Exit(1)
}

func record(dir string, call map[string]any) {
	if dir == "" {
		return
	}
	line, _ := json.Marshal(call)
	f, err := os.OpenFile(filepath.Join(dir, "calls.jsonl"), os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
	if err != nil {
		return
	}
	_, _ = f.Write(append(line, '\n'))
	_ = f.Close()
}

func readInstalled(dir string) []string {
	raw, _ := os.ReadFile(filepath.Join(dir, "installed"))
	return strings.Fields(string(raw))
}

func writeInstalled(dir string, ids []string) {
	_ = os.WriteFile(filepath.Join(dir, "installed"), []byte(strings.Join(ids, "\n")), 0o600)
}
