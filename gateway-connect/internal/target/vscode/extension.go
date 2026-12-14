// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package vscode

import (
	"bytes"
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"op-ai-gateway-connect/internal/copilotcat"
	"op-ai-gateway-connect/internal/fsx"
	"op-ai-gateway-connect/internal/gatewayapi"
	"op-ai-gateway-connect/internal/gwurl"
	"op-ai-gateway-connect/internal/jsonobj"
	"op-ai-gateway-connect/internal/target"
	"op-ai-gateway-connect/internal/targetutil"
	"os"
	"os/exec"
	"strings"
	"time"
	"unicode/utf8"
)

// Extension mode: gateway-connect installs the OP AI Gateway extension
// from the gateway with the code CLI and hands it the token through a
// one-time handoff file in the extension's global storage, which the
// extension moves into VS Code's secret storage and deletes. The code CLI
// cannot disable an extension, so off uninstalls it and on installs it
// again from the gateway (which needs the token).
const (
	// extensionID is the OP AI Gateway extension's id.
	extensionID = "op-ai-gateway.op-ai-gateway"
	// extensionVendor is the extension's language-model vendor; VS Code
	// names its models op-ai-gateway/<id>.
	extensionVendor = "op-ai-gateway"
	// handoffName, in <user-dir>/globalStorage/<extensionID>, is the
	// handoff file the extension consumes.
	handoffName = "handoff.json"

	manifestURLPath  = "/api/connect/v1/download/vscode-extension.json"
	extensionURLPath = "/api/connect/v1/download/vscode-extension"
	maxManifest      = 64 << 10
	maxVSIX          = 64 << 20

	// cliTimeout bounds one run of the code CLI; maxCLIError caps the
	// share of its standard error an error message repeats.
	cliTimeout  = 2 * time.Minute
	maxCLIError = 500
	// vsixTimeout is the least time the VSIX download gets; the manifest
	// keeps the normal request timeout.
	vsixTimeout = 5 * time.Minute

	// The CLI step that already ran when a later file write failed.
	stepInstalled   = "installiert"
	stepUninstalled = "deinstalliert"

	msgNoCLI            = "Der VS-Code-Befehl code wurde nicht gefunden; in VS Code über die Befehlspalette „Shell Command: Install 'code' command in PATH“ ausführen oder code in den PATH aufnehmen."
	msgNoCLISetup       = msgNoCLI + " Alternativ --mode byok verwenden."
	msgNoExtension      = "Das Gateway bietet keine VS-Code-Erweiterung an; ein Administrator muss die Agents bauen lassen (BUILD_AGENTS), oder --mode byok verwenden."
	msgBadManifest      = "Das Gateway lieferte eine ungültige Beschreibung der VS-Code-Erweiterung; nichts installiert."
	msgChecksum         = "Die heruntergeladene VS-Code-Erweiterung passt nicht zur Prüfsumme des Gateways; nichts installiert."
	msgCLIFailed        = "VS Code (code %s) ist fehlgeschlagen: %s"
	msgExtRestart       = "VS Code neu starten oder das Fenster neu laden (Befehl „Developer: Reload Window“); die Erweiterung übernimmt den Token, und die Gateway-Modelle stehen in der Chat-Modellauswahl unter OP AI Gateway."
	msgExtGhostText     = "Ghost Text: Befehl „OP AI Gateway: Select completion model“ ausführen und ein Modell wählen; GitHub Copilots eigene Code-Vervollständigung ist abgeschaltet."
	msgCopilotOffNow    = "GitHub Copilots eigene Code-Vervollständigung wurde abgeschaltet."
	msgExtensionUpdates = "Im Extension-Modus aktualisiert sich die OP-AI-Gateway-Erweiterung selbst (Modellliste und Version); nichts zu tun."
	// msgExtensionSelfUpdates is msgExtensionUpdates without "nichts zu tun",
	// for an update that did switch the Copilot keys off again.
	msgExtensionSelfUpdates = "Die OP-AI-Gateway-Erweiterung selbst aktualisiert sich im Extension-Modus weiterhin eigenständig (Modellliste und Version)."
	msgHandoffPending       = "Token liegt bereit und wird beim nächsten Start von VS Code übernommen"
	msgExtNotInstalled      = "Die OP-AI-Gateway-Erweiterung ist nicht installiert; gateway-connect vscode setup --mode extension erneut ausführen."
	msgExtListFailed        = "Die installierten VS-Code-Erweiterungen konnten nicht abgefragt werden (code --list-extensions)."
	msgPartial              = "Die OP-AI-Gateway-Erweiterung wurde bereits %s, die VS-Code-Dateien aber nicht geändert: %s Denselben Befehl erneut ausführen; er schließt den Vorgang ab."
)

// statusListTimeout bounds the extension listing of status, which must
// not hang; the tests shorten it.
var statusListTimeout = 10 * time.Second

// afterCLI explains a failed file write that followed the CLI step step
// ("" when none ran): the step already happened, and running the same
// command again completes the change. generic replaces a file-system
// error's text, as targetutil.Translate does.
func afterCLI(err error, step, generic string) error {
	if err == nil || step == "" {
		return err
	}
	return targetutil.Fail(fmt.Sprintf(msgPartial, step, targetutil.Translate(err, generic, generic).Error()))
}

// runCLI runs the code CLI directly, without a shell, for at most timeout
// and returns its standard output. The token is never an argument or in
// its environment. A failure becomes a German error with the CLI's trimmed
// standard error.
func runCLI(ctx context.Context, timeout time.Duration, cli string, args ...string) ([]byte, error) {
	run, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	cmd := exec.CommandContext(run, cli, args...)
	cmd.WaitDelay = 5 * time.Second
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	if err := cmd.Run(); err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		detail := cmp.Or(strings.TrimSpace(stderr.String()), err.Error())
		return nil, targetutil.Fail(fmt.Sprintf(msgCLIFailed, args[0], clip(detail, maxCLIError)))
	}
	return stdout.Bytes(), nil
}

// clip shortens s to at most n bytes on a rune boundary.
func clip(s string, n int) string {
	if len(s) <= n {
		return s
	}
	for n > 0 && !utf8.RuneStart(s[n]) {
		n--
	}
	return s[:n] + "…"
}

// installedVersion asks the code CLI, for at most timeout, for the
// installed version of the extension; listed is false when it is not
// installed.
func installedVersion(ctx context.Context, timeout time.Duration, cli string) (version string, listed bool, err error) {
	out, err := runCLI(ctx, timeout, cli, "--list-extensions", "--show-versions")
	if err != nil {
		return "", false, err
	}
	for _, line := range strings.Split(string(out), "\n") {
		id, v, _ := strings.Cut(strings.TrimSpace(line), "@")
		if strings.EqualFold(id, extensionID) {
			return v, true, nil
		}
	}
	return "", false, nil
}

// uninstallExtension uninstalls the extension when the code CLI lists it
// and reports whether it did.
func uninstallExtension(ctx context.Context, cli string) (bool, error) {
	_, listed, err := installedVersion(ctx, cliTimeout, cli)
	if err != nil || !listed {
		return false, err
	}
	_, err = runCLI(ctx, cliTimeout, cli, "--uninstall-extension", extensionID)
	return err == nil, err
}

// leaveExtension uninstalls the extension before setup switches to BYOK
// and reports whether it did. While Extension mode is on the code CLI is
// required; otherwise a missing CLI leaves nothing to uninstall.
func leaveExtension(ctx context.Context, l localState, dryRun bool) (bool, error) {
	switch {
	case l.p.cli == "" && l.saved.active:
		return false, targetutil.Fail(msgNoCLI)
	case l.p.cli == "" || dryRun:
		return false, nil
	}
	return uninstallExtension(ctx, l.p.cli)
}

// downloadExtension fetches the extension's manifest and VSIX with the
// token (as a bearer header only) and returns the VSIX and its lower-case
// hex SHA-256 once that matches both the download's X-Checksum-SHA256
// header and the manifest. The manifest has the normal request timeout,
// the VSIX at least vsixTimeout.
func downloadExtension(ctx context.Context, root, token string, o target.Options) (vsix []byte, sum string, err error) {
	c := gatewayapi.New(token, gatewayapi.Bearer, o.Timeout)
	c.Flavor = gatewayapi.FlavorOpenAI
	_, raw, err := c.Get(ctx, root+manifestURLPath, maxManifest)
	if err != nil {
		return nil, "", downloadError(err)
	}
	var m struct {
		SHA256 string `json:"sha256"`
	}
	if err := json.Unmarshal(raw, &m); err != nil || !isSHA256(m.SHA256) {
		return nil, "", targetutil.Fail(msgBadManifest)
	}
	c.Header = http.Header{"Accept": {"application/octet-stream"}}
	c.Timeout = max(o.Timeout, vsixTimeout)
	header, vsix, err := c.Get(ctx, root+extensionURLPath, maxVSIX)
	if err != nil {
		return nil, "", downloadError(err)
	}
	digest := sha256.Sum256(vsix)
	sum = hex.EncodeToString(digest[:])
	if !strings.EqualFold(header.Get("X-Checksum-SHA256"), sum) || !strings.EqualFold(m.SHA256, sum) {
		return nil, "", targetutil.Fail(msgChecksum)
	}
	return vsix, sum, nil
}

// downloadError names a gateway without the extension (404
// connect.extension_unavailable, or an older gateway without the route).
func downloadError(err error) error {
	var status *gatewayapi.StatusError
	if errors.As(err, &status) && status.Code == http.StatusNotFound {
		return targetutil.Fail(msgNoExtension)
	}
	return err
}

func isSHA256(s string) bool {
	b, err := hex.DecodeString(s)
	return err == nil && len(b) == sha256.Size
}

// installExtension writes the verified VSIX to a private temporary file
// and installs it with the code CLI; the file is removed afterwards.
func installExtension(ctx context.Context, cli string, vsix []byte) error {
	f, err := os.CreateTemp("", "op-ai-gateway-*.vsix")
	if err != nil {
		return err
	}
	name := f.Name()
	defer func() { _ = os.Remove(name) }()
	_, err = f.Write(vsix)
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		return err
	}
	_, err = runCLI(ctx, cliTimeout, cli, "--install-extension", name, "--force")
	return err
}

// handoffChange writes the handoff file: the gateway root (the extension
// appends its paths), the token and the SHA-256 of the VSIX just installed
// (the extension keys its self-update on it). It replaces an unconsumed
// earlier one and, holding the token, is private and never backed up.
func handoffChange(snap fsx.Snapshot, root, token, vsixSHA256 string) (fsx.Change, error) {
	data, err := json.Marshal(struct {
		GatewayURL string `json:"gateway_url"`
		Token      string `json:"token"`
		VSIXSHA256 string `json:"vsix_sha256,omitempty"`
	}{root, token, vsixSHA256})
	return fsx.Change{Expected: snap, Data: append(data, '\n'), Secret: true}, err
}

// removeHandoff deletes an unconsumed handoff file without backing it up.
func removeHandoff(snap fsx.Snapshot) fsx.Change {
	return fsx.Change{Expected: snap, Remove: true, Secret: true}
}

// setupExtension installs the extension, hands it the token, removes the
// gateway group (keeping it, with VS Code's apiKey reference, in the
// switch state for a later BYOK setup) and points the managed settings at
// the extension's models. Nothing is written when the download or the
// install fails.
func setupExtension(ctx context.Context, env target.Env, o target.Options, l localState, root, token string, models []copilotcat.Model) (target.Result, error) {
	vsix, sum, err := downloadExtension(ctx, root, token, o)
	if err != nil {
		return target.Result{}, err
	}
	step := ""
	if !o.DryRun {
		if err := installExtension(ctx, l.p.cli, vsix); err != nil {
			return target.Result{}, err
		}
		step = stepInstalled
	}
	stash := l.saved.group
	if g := l.groups.gateway(); g != nil {
		stash, _ = jsonobj.DeepCopy(g).(*jsonobj.Object)
	}
	edit := l.settings.edit()
	state := switchState{
		mode: modeExtension, gateway: root, active: true, group: stash,
		settings: takeOver(edit, l.saved.settings, gatewaySettings(models, extensionVendor), l.on()),
	}
	groups, err := l.groups.withoutGroup()
	if err != nil {
		return target.Result{}, err
	}
	handoff, err := handoffChange(l.handoff, root, token, sum)
	if err != nil {
		return target.Result{}, err
	}
	res, err := apply(env, o, l, writeSet{prefix: prefixSetup, changed: msgChanged, state: state, edit: edit, groups: groups, extra: []fsx.Change{handoff}})
	if err != nil {
		return target.Result{}, afterCLI(err, step, msgFailed)
	}
	if !o.DryRun {
		res.Message = msgExtRestart + "\nEinmalig in VS Code: " + msgSignOut + "\n" + msgExtGhostText
	}
	return res, nil
}

// switchExtension switches Extension mode: off uninstalls the extension,
// deletes an unconsumed handoff file and restores the managed settings
// keys; on installs the extension again from the gateway with token,
// hands the token over and sets the keys again.
func switchExtension(ctx context.Context, env target.Env, on bool, token string, o target.Options, l localState) (target.Result, error) {
	if on == l.saved.active {
		return alreadyInMode(on, o.DryRun), nil
	}
	if l.p.cli == "" {
		return target.Result{}, targetutil.Fail(msgNoCLI)
	}
	state := l.saved
	edit := l.settings.edit()
	var handoff fsx.Change
	var step string
	var err error
	if on {
		step, handoff, err = extensionOn(ctx, o, l, &state, edit, token)
	} else {
		step, handoff, err = extensionOff(ctx, o, l, &state, edit)
	}
	if err != nil {
		return target.Result{}, err
	}
	state.active = on
	res, err := apply(env, o, l, writeSet{prefix: prefixSwitch, changed: msgSwitchChanged, state: state, edit: edit, groups: keepFile(l.groups.snap), extra: []fsx.Change{handoff}})
	if err != nil {
		return target.Result{}, afterCLI(err, step, msgSwitchFailed)
	}
	if o.DryRun {
		return res, nil
	}
	res.Message = msgRestartGitHub
	if on {
		res.Message = msgExtRestart + "\nEinmalig in VS Code: " + msgSignOut + "\n" + msgExtGhostText
	}
	return res, nil
}

// extensionOn installs the extension again from the gateway, takes the
// managed settings keys over in state and returns the handoff change. step
// is the CLI step that ran (empty on a dry run).
func extensionOn(ctx context.Context, o target.Options, l localState, state *switchState, edit *settingsEdit, token string) (step string, handoff fsx.Change, err error) {
	if !validToken(token) {
		return "", handoff, targetutil.Fail(msgBadToken)
	}
	vsix, sum, err := downloadExtension(ctx, state.gateway, token, o)
	if err != nil {
		return "", handoff, err
	}
	if !o.DryRun {
		if err := installExtension(ctx, l.p.cli, vsix); err != nil {
			return "", handoff, err
		}
		step = stepInstalled
	}
	state.settings = takeOver(edit, nil, onValues(state.settings), false)
	handoff, err = handoffChange(l.handoff, state.gateway, token, sum)
	return step, handoff, err
}

// extensionOff uninstalls the extension, restores the managed settings keys
// in state and returns the change that deletes an unconsumed handoff file.
// step is the CLI step that ran (empty on a dry run or when nothing was
// installed).
func extensionOff(ctx context.Context, o target.Options, l localState, state *switchState, edit *settingsEdit) (step string, handoff fsx.Change, err error) {
	if !o.DryRun {
		removed, err := uninstallExtension(ctx, l.p.cli)
		if err != nil {
			return "", handoff, err
		}
		if removed {
			step = stepUninstalled
		}
	}
	state.settings = revert(edit, state.settings)
	return step, removeHandoff(l.handoff), nil
}

// updateExtension has nothing to do for the extension itself; while the
// gateway is on it switches the Copilot keys off again (also when the state
// predates them or the user turned them back on). Its message says "nichts zu
// tun" only when it changed nothing.
func updateExtension(env target.Env, o target.Options, l localState) (target.Result, error) {
	if !l.saved.active {
		return target.Result{Message: msgExtensionUpdates}, nil
	}
	state := l.saved
	edit := l.settings.edit()
	state.settings = follow(edit, state.settings, nil)
	res, err := apply(env, o, l, writeSet{prefix: prefixUpdate, changed: msgChanged, state: state, edit: edit, groups: keepFile(l.groups.snap)})
	if err != nil {
		return target.Result{}, err
	}
	res.Message = msgExtensionUpdates
	if len(edit.set) > 0 && !o.DryRun {
		res.Message = msgCopilotOffNow + "\n" + msgExtensionSelfUpdates
	}
	return res, nil
}

// extensionStatus is the status in Extension mode: the gateway, the
// installed version the code CLI reports (when there is one) and a
// handoff file the extension has not consumed yet. It never fails.
func extensionStatus(ctx context.Context, p paths, saved switchState) target.Status {
	st := target.Status{Installed: true, Configured: true, Active: saved.active}
	version := ""
	if p.cli != "" {
		v, listed, err := installedVersion(ctx, statusListTimeout, p.cli)
		switch {
		case err != nil:
			st.Warnings = append(st.Warnings, msgExtListFailed)
		case listed:
			version = "Erweiterung " + v
		case saved.active:
			st.Warnings = append(st.Warnings, msgExtNotInstalled)
		}
	}
	pending := ""
	if fi, err := os.Lstat(p.handoff); err == nil && fi.Mode().IsRegular() {
		pending = msgHandoffPending
	}
	st.Detail = targetutil.JoinDetail("Modus Extension", gwurl.ClaudeDisplayName(saved.gateway), version, pending)
	return st
}
