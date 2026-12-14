// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package copilotcli

import (
	"bytes"
	"op-ai-gateway-connect/internal/fsx"
	"op-ai-gateway-connect/internal/target"
	"op-ai-gateway-connect/internal/targetutil"
	"os"
	"path/filepath"
	"strings"
)

// Copilot CLI 1.0.125 has no persistent offline setting; only the
// COPILOT_OFFLINE environment variable keeps it off GitHub. Setup either
// writes a wrapper that sets it (wrapper) or only warns while it is unset
// (warn).
const (
	flagOffline    = "offline"
	offlineWrapper = "wrapper"
	offlineWarn    = "warn"

	// wrapperMarker identifies the wrapper gateway-connect wrote; a file
	// without it at the wrapper path belongs to the user.
	wrapperMarker = "op-ai-gateway-connect copilot-cli wrapper"

	msgOfflineMissing   = "--offline fehlt: wrapper (ein Wrapper erzwingt COPILOT_OFFLINE=true) oder warn (nur Warnung) angeben."
	msgOfflineInvalid   = "--offline erwartet wrapper oder warn."
	msgOfflineSetupOnly = "--offline ist nur bei setup erlaubt."
	msgNoRealCopilot    = "copilot wurde im PATH nicht gefunden; der Wrapper braucht die installierte Copilot CLI. Copilot CLI installieren oder --offline warn verwenden."
	msgForeignWrapper   = "Am Wrapper-Pfad liegt bereits eine copilot-Datei, die nicht von gateway-connect stammt; sie entfernen oder --offline warn verwenden."
	msgForeignWrapperOn = "Am Wrapper-Pfad liegt bereits eine copilot-Datei, die nicht von gateway-connect stammt; sie entfernen oder gateway-connect copilot-cli setup --offline warn ausführen."
	msgPathHintPOSIX    = "Damit der Wrapper vor der Copilot CLI liegt, diese Zeile in die Shell-Startdatei (z. B. ~/.zshrc oder ~/.bashrc) eintragen und die Shell neu starten:\n  "
	msgPathHintWindows  = "Damit der Wrapper vor der Copilot CLI liegt, diese Zeile einmal in PowerShell ausführen und das Terminal neu starten:\n  "
	msgOfflineHint      = "Damit die Copilot CLI nur das Gateway nutzt, COPILOT_OFFLINE=true setzen, z. B. mit dieser Zeile in der Shell-Startdatei:\n  "
	msgOfflineHintWin   = "Damit die Copilot CLI nur das Gateway nutzt, COPILOT_OFFLINE=true setzen, z. B. einmal mit:\n  "
	msgWrapperBehind    = "Der Wrapper liegt im PATH nicht vor der Copilot CLI; copilot läuft ohne COPILOT_OFFLINE=true. Verzeichnis voranstellen: "
	msgWrapperMissing   = "Der Copilot-Wrapper fehlt; gateway-connect copilot-cli setup erneut ausführen."
	msgRealMissing      = "Die Copilot CLI, die der Wrapper startet, fehlt; gateway-connect copilot-cli setup erneut ausführen."
	msgOfflineUnset     = "COPILOT_OFFLINE=true ist nicht gesetzt; die Copilot CLI kann GitHub statt des Gateways nutzen."
	msgGitHubToken      = " ist gesetzt; ohne COPILOT_OFFLINE=true meldet sich die Copilot CLI damit bei GitHub an. Variable entfernen, um nur das Gateway zu nutzen."
	msgOfflineStillSet  = "COPILOT_OFFLINE=true ist gesetzt; für GitHub Copilot diese Einstellung wieder entfernen."
)

// gitHubTokenVars are the variables that sign the CLI in to GitHub.
var gitHubTokenVars = []string{"GH_TOKEN", "GITHUB_TOKEN", "COPILOT_GITHUB_TOKEN"}

// SetupChoices asks whether setup enforces the gateway with a wrapper or
// only warns.
func (cli) SetupChoices(target.Env, target.Options) []target.SetupChoice {
	return []target.SetupChoice{{
		Flag:  flagOffline,
		Title: "Copilot CLI nur über das Gateway erzwingen?",
		Options: []target.ChoiceOption{
			{Value: offlineWrapper, Label: "Wrapper: <copilot-home>/bin/copilot setzt COPILOT_OFFLINE=true (erzwungen)"},
			{Value: offlineWarn, Label: "Nur Warnung: COPILOT_OFFLINE=true selbst setzen; status warnt, solange es fehlt"},
		},
	}}
}

// offlineMode returns the --offline value setup was given.
func offlineMode(o target.Options) (string, error) {
	switch m := o.Extra[flagOffline]; m {
	case offlineWrapper, offlineWarn:
		return m, nil
	case "":
		return "", targetutil.Fail(msgOfflineMissing)
	}
	return "", targetutil.Fail(msgOfflineInvalid)
}

// rejectOfflineFlag refuses --offline outside setup.
func rejectOfflineFlag(o target.Options) error {
	if _, given := o.Extra[flagOffline]; given {
		return targetutil.Fail(msgOfflineSetupOnly)
	}
	return nil
}

// binDir is <copilot-home>/bin, the directory of the wrapper.
func binDir(env target.Env, o target.Options) string {
	return filepath.Join(copilotHome(env, o), "bin")
}

// wrapperPath is the wrapper: copilot, on Windows copilot.cmd.
func wrapperPath(env target.Env, o target.Options) string {
	name := "copilot"
	if env.GOOS == "windows" {
		name = "copilot.cmd"
	}
	return filepath.Join(binDir(env, o), name)
}

// copilotNames are the file names that start the CLI from a PATH
// directory; on Windows npm installs copilot.cmd.
func copilotNames(goos string) []string {
	if goos == "windows" {
		return []string{"copilot.exe", "copilot.cmd"}
	}
	return []string{"copilot"}
}

// sameDir reports whether a and b name the same directory.
func sameDir(a, b string) bool {
	if filepath.Clean(a) == filepath.Clean(b) {
		return true
	}
	fa, errA := os.Stat(a)
	fb, errB := os.Stat(b)
	return errA == nil && errB == nil && os.SameFile(fa, fb)
}

// isWrapper reports whether the file at p is a wrapper gateway-connect
// wrote (wherever it lies).
func isWrapper(p string) bool {
	fi, err := os.Stat(p)
	if err != nil || fi.Size() > 4096 {
		return false
	}
	data, err := os.ReadFile(p)
	return err == nil && bytes.Contains(data, []byte(wrapperMarker))
}

// copilotIn returns the CLI file in dir, if any.
func copilotIn(env target.Env, dir string) (string, bool) {
	for _, name := range copilotNames(env.GOOS) {
		p := filepath.Join(dir, name)
		info, err := os.Stat(p)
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

// findCopilot looks the CLI up in the PATH of env, skipping the directory
// skip ("" skips none), relative entries and any gateway-connect wrapper.
func findCopilot(env target.Env, skip string) (string, bool) {
	for _, dir := range filepath.SplitList(targetutil.Getenv(env, "PATH")) {
		if dir == "" || !filepath.IsAbs(dir) || (skip != "" && sameDir(dir, skip)) {
			continue
		}
		if p, ok := copilotIn(env, dir); ok && !isWrapper(p) {
			return p, true
		}
	}
	return "", false
}

// binAhead reports whether bin comes before every other directory with
// the CLI on PATH.
func binAhead(env target.Env, bin string) bool {
	for _, dir := range filepath.SplitList(targetutil.Getenv(env, "PATH")) {
		if dir == "" || !filepath.IsAbs(dir) {
			continue
		}
		if sameDir(dir, bin) {
			return true
		}
		if _, ok := copilotIn(env, dir); ok {
			return false
		}
	}
	return false
}

// wrapperScript is the wrapper for goos: it sets COPILOT_OFFLINE=true and
// runs binary with all arguments. It never holds the token.
//
// On Windows the wrapper uses call because npm installs the real CLI as a
// .cmd script. Known limitation of call: cmd expands %VAR% references in
// the arguments a second time and doubles carets inside quoted arguments,
// so such arguments reach the CLI altered.
func wrapperScript(goos, binary string) []byte {
	if goos == "windows" {
		return []byte("@echo off\r\n" +
			"rem " + wrapperMarker + "\r\n" +
			"rem Startet die GitHub Copilot CLI nur mit dem Gateway; gateway-connect copilot-cli off entfernt diese Datei.\r\n" +
			"setlocal\r\n" +
			"set \"COPILOT_OFFLINE=true\"\r\n" +
			"call \"" + strings.ReplaceAll(binary, "%", "%%") + "\" %*\r\n" +
			"exit /b %ERRORLEVEL%\r\n")
	}
	return []byte("#!/bin/sh\n" +
		"# " + wrapperMarker + "\n" +
		"# Startet die GitHub Copilot CLI nur mit dem Gateway; gateway-connect copilot-cli off entfernt diese Datei.\n" +
		"COPILOT_OFFLINE=true\n" +
		"export COPILOT_OFFLINE\n" +
		"exec " + shellQuote(binary) + " \"$@\"\n")
}

// shellQuote quotes s for a POSIX shell.
func shellQuote(s string) string {
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}

// readWrapper reads the wrapper path; the snapshot refuses a symbolic link.
func readWrapper(env target.Env, o target.Options) (fsx.Snapshot, error) {
	return targetutil.Snapshot(wrapperPath(env, o))
}

// ownWrapper reports whether snap holds a wrapper gateway-connect wrote.
func ownWrapper(snap fsx.Snapshot) bool {
	return snap.Exists && bytes.Contains(snap.Data, []byte(wrapperMarker))
}

// writeWrapper writes the wrapper for binary, refusing to replace a file of
// the user with the message foreign.
func writeWrapper(env target.Env, snap fsx.Snapshot, binary, foreign string) (fsx.Change, error) {
	if snap.Exists && !ownWrapper(snap) {
		return fsx.Change{}, targetutil.Fail(foreign)
	}
	return fsx.Change{Expected: snap, Data: wrapperScript(env.GOOS, binary), Mode: 0o755}, nil
}

// removeWrapper removes the own wrapper; anything else stays.
func removeWrapper(snap fsx.Snapshot) fsx.Change {
	if !ownWrapper(snap) {
		return keepFile(snap)
	}
	return fsx.Change{Expected: snap, Remove: true, Mode: 0o755}
}

// keepFile is a change that leaves the file as it is.
func keepFile(snap fsx.Snapshot) fsx.Change {
	if !snap.Exists {
		return fsx.Change{Expected: snap, Remove: true}
	}
	return fsx.Change{Expected: snap, Data: snap.Data}
}

// realCopilot resolves the CLI the wrapper starts, skipping the wrapper's
// own directory.
func realCopilot(env target.Env, o target.Options) (string, error) {
	binary, ok := findCopilot(env, binDir(env, o))
	if !ok {
		return "", targetutil.Fail(msgNoRealCopilot)
	}
	return binary, nil
}

// pathLine is the line that puts bin ahead on PATH.
func pathLine(env target.Env, bin string) string {
	if env.GOOS == "windows" {
		q := strings.ReplaceAll(bin, "'", "''")
		return "[Environment]::SetEnvironmentVariable('Path', '" + q + ";' + [Environment]::GetEnvironmentVariable('Path', 'User'), 'User')"
	}
	r := strings.NewReplacer(`\`, `\\`, `"`, `\"`, "$", `\$`, "`", "\\`")
	return `export PATH="` + r.Replace(bin) + `:$PATH"`
}

// offlineLine is the line that sets COPILOT_OFFLINE=true.
func offlineLine(env target.Env) string {
	if env.GOOS == "windows" {
		return "setx COPILOT_OFFLINE true"
	}
	return "export COPILOT_OFFLINE=true"
}

func offlineSet(env target.Env) bool {
	return strings.EqualFold(targetutil.Getenv(env, "COPILOT_OFFLINE"), "true")
}

// setupHint is what the user still has to do for mode, "" when nothing.
func setupHint(env target.Env, o target.Options, mode string) string {
	switch {
	case mode == offlineWrapper && !binAhead(env, binDir(env, o)):
		if env.GOOS == "windows" {
			return msgPathHintWindows + pathLine(env, binDir(env, o))
		}
		return msgPathHintPOSIX + pathLine(env, binDir(env, o))
	case mode != offlineWrapper && !offlineSet(env):
		if env.GOOS == "windows" {
			return msgOfflineHintWin + offlineLine(env)
		}
		return msgOfflineHint + offlineLine(env)
	}
	return ""
}

// offlineWarnings are the status warnings while the gateway is active: a
// GitHub token in the environment, and whatever undermines the mode
// stored in the switch state (no state counts as warn).
func offlineWarnings(env target.Env, o target.Options, saved switchState) []string {
	warnings := tokenWarnings(env)
	if saved.offline != offlineWrapper {
		if !offlineSet(env) {
			warnings = append(warnings, msgOfflineUnset+" "+offlineLine(env))
		}
		return warnings
	}
	if snap, err := readWrapper(env, o); err != nil || !ownWrapper(snap) {
		warnings = append(warnings, msgWrapperMissing)
	} else if !realPresent(saved.realBinary) {
		warnings = append(warnings, msgRealMissing)
	}
	if bin := binDir(env, o); !binAhead(env, bin) {
		warnings = append(warnings, msgWrapperBehind+bin)
	}
	return warnings
}

// tokenWarnings name the GitHub token variables set in env, never their
// values.
func tokenWarnings(env target.Env) []string {
	var warnings []string
	for _, name := range gitHubTokenVars {
		if targetutil.Getenv(env, name) != "" {
			warnings = append(warnings, name+msgGitHubToken)
		}
	}
	return warnings
}

// realPresent reports whether the CLI the wrapper starts still exists.
func realPresent(binary string) bool {
	fi, err := os.Stat(binary)
	return err == nil && !fi.IsDir()
}
