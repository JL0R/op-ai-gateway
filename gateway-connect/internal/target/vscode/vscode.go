// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

// Package vscode wires the GitHub Copilot Chat built into VS Code to the
// gateway. In BYOK mode it declares the gateway's chat models as the
// Custom Endpoint group "OP AI Gateway" in chatLanguageModels.json and
// refreshes that list; VS Code keeps the token in its own secret storage
// and gateway-connect never writes it. In Extension mode it installs the
// OP AI Gateway extension from the gateway with the code CLI and hands it
// the token through a one-time private handoff file; the extension keeps
// its model list and itself up to date. Both modes point the utility-model
// settings at a gateway model and switch between the gateway and GitHub
// Copilot; setup with the other --mode switches modes.
package vscode

import (
	"context"
	"fmt"
	"op-ai-gateway-connect/internal/gwurl"
	"op-ai-gateway-connect/internal/target"
	"op-ai-gateway-connect/internal/targetutil"
	"op-ai-gateway-connect/internal/vscodecfg"
	"os"
	"path/filepath"
	"strconv"
)

const (
	flagMode      = "mode"
	flagUserDir   = "user-dir"
	flagFlavor    = "flavor"
	flagBackupDir = "backup-dir"

	modeBYOK      = "byok"
	modeExtension = "extension"

	// ownDir, in the VS Code user directory, holds the switch state and the
	// default backups.
	ownDir       = "op-ai-gateway"
	groupsName   = "chatLanguageModels.json"
	settingsName = "settings.json"
	stateName    = "state.json"

	prefixSetup  = "vscode-setup-"
	prefixUpdate = "vscode-update-"

	msgByokGhostText = "Ghost Text (Code-Vervollständigung) gibt es nur im Extension-Modus (gateway-connect vscode setup --mode extension); GitHub Copilots eigene Code-Vervollständigung ist abgeschaltet."
	msgModeMissing   = "--mode fehlt: byok (Custom Endpoint in Copilot Chat) oder extension angeben."
	msgModeInvalid   = "--mode erwartet byok oder extension."
	msgModeSetupOnly = "--mode ist nur bei setup erlaubt."
	msgNoVSCode      = "VS Code wurde nicht gefunden (%s fehlt); VS Code einmal starten oder --user-dir bzw. --flavor angeben."
	msgBadToken      = "Der Gateway-Token ist leer oder enthält ungültige Zeichen."
	msgNoModels      = "Das Gateway bietet keine Chat-Modelle an; nichts geändert."
	msgChanged       = "VS-Code-Dateien wurden parallel geändert; den Vorgang erneut starten."
	msgFailed        = "VS-Code-Einrichtung fehlgeschlagen; Dateien und Zugriffsrechte prüfen."
	msgCurrent       = "Die VS-Code-Modellliste ist aktuell."
	msgUpdated       = "VS Code neu starten; die Modellliste unter OP AI Gateway ist aktualisiert."
	msgStoredUpdated = "Die gespeicherte Gateway-Modellliste wurde aktualisiert; sie gilt nach gateway-connect vscode on."
	msgRestart       = "VS Code neu starten; die Gateway-Modelle stehen in der Chat-Modellauswahl unter OP AI Gateway."
	msgSignOut       = "Über das Konten-Menü (Personensymbol unten links) von GitHub Copilot abmelden; sonst kann Copilot Chat weiter GitHub statt des Gateways nutzen."
	// The key is entered through a model's context menu: VS Code shows the
	// group's own row (with the gear) only while more than one group exists,
	// which after signing out of GitHub Copilot is usually not the case.
	msgEnterToken = "Den Gateway-Token einmal in VS Code eingeben: Befehl „Chat: Manage Language Models“ (deutsche Oberfläche: „Chat: Sprachmodelle verwalten“) öffnen, ein beliebiges Modell der Gruppe OP AI Gateway mit der rechten Maustaste anklicken und „Update API Key“ wählen; der Schlüssel gilt für die ganze Gruppe. gateway-connect speichert ihn nicht."
	msgKeyMissing = "In VS Code ist für OP AI Gateway noch kein API-Schlüssel eingetragen: im Befehl „Chat: Manage Language Models“ (deutsche Oberfläche: „Chat: Sprachmodelle verwalten“) ein Modell der Gruppe OP AI Gateway mit der rechten Maustaste anklicken und „Update API Key“ wählen."
)

// locateInstall finds VS Code; the tests point its CLI at a fake.
var locateInstall = vscodecfg.Locate

type vscode struct{}

// New returns the VS Code target.
func New() target.Target { return vscode{} }

func (vscode) ID() string { return "vscode" }

func (vscode) Title() string { return "VS Code (GitHub Copilot Chat)" }

// Supports reports every action.
func (vscode) Supports(target.Action) bool { return true }

func (vscode) Flags() []target.FlagSpec {
	return []target.FlagSpec{
		{Name: flagMode, Usage: "Nur bei setup: byok (Custom Endpoint in Copilot Chat) oder extension (OP-AI-Gateway-Erweiterung)"},
		{Name: flagUserDir, Usage: "VS-Code-Benutzerverzeichnis mit settings.json (Standard: je nach System und --flavor)"},
		{Name: flagFlavor, Usage: "stable oder insiders (Standard: stable)"},
		{Name: flagBackupDir, Usage: "Private Sicherungen (Standard: <user-dir>/op-ai-gateway/backups)"},
	}
}

// NeedsCredentials: setup and update fetch the model list with the token;
// VS Code keeps the token itself, so update asks for it again. On may need
// it: in Extension mode it installs the extension again from the gateway.
// NeedsToken decides from the recorded mode.
func (vscode) NeedsCredentials(a target.Action, _ target.Options) bool {
	return a != target.ActionOff
}

// SetupChoices asks how VS Code is connected.
func (vscode) SetupChoices(target.Env, target.Options) []target.SetupChoice {
	return []target.SetupChoice{{
		Flag:  flagMode,
		Title: "VS Code anbinden über [B]YOK oder die [E]xtension?",
		Options: []target.ChoiceOption{
			{Value: modeExtension, Label: "Extension: Chat und Ghost Text (Code-Vervollständigung); gateway-connect installiert die OP-AI-Gateway-Erweiterung und übergibt ihr den Token"},
			{Value: modeBYOK, Label: "BYOK: nur Chat (Custom Endpoint in Copilot Chat); den Token einmal in VS Code eingeben"},
		},
	}}
}

// setupMode validates and returns --mode for setup.
func setupMode(o target.Options) (string, error) {
	switch m := o.Extra[flagMode]; m {
	case modeBYOK, modeExtension:
		return m, nil
	case "":
		return "", targetutil.Fail(msgModeMissing)
	}
	return "", targetutil.Fail(msgModeInvalid)
}

// rejectModeFlag refuses --mode outside setup.
func rejectModeFlag(o target.Options) error {
	if _, given := o.Extra[flagMode]; given {
		return targetutil.Fail(msgModeSetupOnly)
	}
	return nil
}

// paths are the files of one VS Code user directory; handoff is the
// extension's handoff file and cli the code CLI ("" when none was found).
type paths struct {
	userDir, groups, settings, state, backups, handoff, cli string
}

// locate resolves the VS Code user directory from --user-dir and --flavor.
func locate(env target.Env, o target.Options) (paths, error) {
	dir := o.Extra[flagUserDir]
	if dir != "" {
		dir = targetutil.Absolute(env, dir)
	}
	inst, err := locateInstall(env, dir, o.Extra[flagFlavor])
	if err != nil {
		return paths{}, targetutil.Fail(err.Error())
	}
	p := paths{
		userDir:  inst.UserDir,
		groups:   filepath.Join(inst.UserDir, groupsName),
		settings: filepath.Join(inst.UserDir, settingsName),
		state:    filepath.Join(inst.UserDir, ownDir, SwitchStateFile),
		backups:  filepath.Join(inst.UserDir, ownDir, "backups"),
		handoff:  filepath.Join(inst.UserDir, "globalStorage", extensionID, handoffName),
		cli:      inst.CLI,
	}
	if b := o.Extra[flagBackupDir]; b != "" {
		p.backups = targetutil.Absolute(env, b)
	}
	return p, nil
}

func isDir(p string) bool {
	fi, err := os.Stat(p)
	return err == nil && fi.IsDir()
}

// locateForSetup is locate for setup, which needs an existing user
// directory.
func locateForSetup(env target.Env, o target.Options) (paths, error) {
	p, err := locate(env, o)
	if err == nil && !isDir(p.userDir) {
		err = targetutil.Fail(fmt.Sprintf(msgNoVSCode, p.userDir))
	}
	return p, err
}

// PreflightSetup rejects the mode, the URL, a missing VS Code or, in
// Extension mode, a missing code CLI before the token prompt.
func (vscode) PreflightSetup(_ context.Context, env target.Env, rawURL string, o target.Options) error {
	mode, err := setupMode(o)
	if err != nil {
		return err
	}
	if _, err := gwurl.ClaudeRoot(rawURL); err != nil {
		return err
	}
	p, err := locateForSetup(env, o)
	if err == nil && mode == modeExtension && p.cli == "" {
		err = targetutil.Fail(msgNoCLISetup)
	}
	return err
}

// NeedsToken: update needs the token in BYOK mode (VS Code keeps it to
// itself); it is rejected before the prompt when there is no gateway group
// to refresh or a file cannot be read. In Extension mode update has
// nothing to do, and on needs the token to install the extension from the
// gateway again while it is off (rejected without a code CLI). Off never
// needs it.
func (vscode) NeedsToken(_ context.Context, env target.Env, a target.Action, o target.Options) (bool, error) {
	if a == target.ActionOff {
		return false, nil
	}
	if err := rejectModeFlag(o); err != nil {
		return false, err
	}
	need, err := needsToken(env, a, o)
	return need, targetutil.Translate(err, msgFailed, msgFailed)
}

func needsToken(env target.Env, a target.Action, o target.Options) (bool, error) {
	if a == target.ActionUpdate {
		l, err := loadUpdate(env, o)
		return err == nil && l.saved.mode != modeExtension, err
	}
	l, err := loadLocal(env, o, false)
	if err != nil || l.saved.mode != modeExtension || l.saved.active {
		return false, err
	}
	if l.p.cli == "" {
		return false, targetutil.Fail(msgNoCLI)
	}
	return true, nil
}

// validToken accepts a non-empty printable-ASCII token without surrounding
// space: it is sent as a bearer header.
func validToken(token string) bool {
	if token == "" {
		return false
	}
	for i := range len(token) {
		if token[i] <= ' ' || token[i] > '~' {
			return false
		}
	}
	return true
}

// Status: Installed when the user directory exists or the code CLI is
// found. In BYOK mode Active when chatLanguageModels.json holds the
// gateway group, Configured also when off stored it; Detail names the
// mode, the gateway and the number of models; Warnings name a broken
// switch state and, while active, a key VS Code does not hold yet. In
// Extension mode see extensionStatus. It never fails.
func (vscode) Status(ctx context.Context, env target.Env, o target.Options) target.Status {
	p, err := locate(env, o)
	if err != nil || !isDir(p.userDir) && (o.Extra[flagUserDir] != "" || p.cli == "") {
		return target.Status{}
	}
	st := target.Status{Installed: true}
	_, saved, stateErr := loadState(p.state)
	if stateErr == nil && saved.mode == modeExtension {
		return copilotWarning(p, saved.active, extensionStatus(ctx, p, saved))
	}
	groups, err := readGroups(p.groups)
	if err != nil {
		return st
	}
	if stateErr != nil {
		st.Warnings = append(st.Warnings, msgBrokenState)
	}
	group := groups.gateway()
	st.Active = group != nil
	if !st.Active {
		if saved.group == nil {
			return st
		}
		group = saved.group
	}
	st.Configured = true
	gateway := ""
	if root, err := groupRoot(group); err == nil {
		gateway = gwurl.ClaudeDisplayName(root)
	}
	st.Detail = targetutil.JoinDetail("Modus BYOK", gateway, strconv.Itoa(modelCount(group))+" Modelle")
	if st.Active && !hasAPIKey(group) {
		st.Warnings = append(st.Warnings, msgKeyMissing)
	}
	return copilotWarning(p, st.Active, st)
}

// copilotWarning adds the warning that GitHub Copilot's own completions are
// on while the gateway is. An unreadable settings.json adds nothing.
func copilotWarning(p paths, active bool, st target.Status) target.Status {
	if !active {
		return st
	}
	if doc, err := readSettings(p.settings); err == nil && !doc.copilotOff() {
		st.Warnings = append(st.Warnings, msgCopilotCompletionsOn)
	}
	return st
}
