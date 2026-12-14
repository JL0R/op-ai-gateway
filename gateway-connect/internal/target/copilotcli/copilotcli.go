// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

// Package copilotcli wires the GitHub Copilot CLI to the gateway: it
// declares the gateway's chat models in the CLI's providers.json, one
// provider per wire, and refreshes that model list later.
package copilotcli

import (
	"context"
	"errors"
	"fmt"
	"op-ai-gateway-connect/internal/cliversion"
	"op-ai-gateway-connect/internal/copilotcat"
	"op-ai-gateway-connect/internal/fsx"
	"op-ai-gateway-connect/internal/gatewayapi"
	"op-ai-gateway-connect/internal/gwurl"
	"op-ai-gateway-connect/internal/jsonobj"
	"op-ai-gateway-connect/internal/target"
	"op-ai-gateway-connect/internal/targetutil"
	"os"
	"path/filepath"
	"strconv"
)

const (
	flagHome      = "copilot-home"
	flagProviders = "providers-file"
	flagBackupDir = "backup-dir"

	prefixSetup  = "copilot-cli-setup-"
	prefixUpdate = "copilot-cli-update-"
	stateName    = "state.json"

	msgRestart  = "Copilot CLI neu starten; Modelle wählen mit /model oder --model <Provider>/<Modell-ID>, z. B. --model %s/%s."
	msgCurrent  = "Die Copilot-CLI-Modellliste ist aktuell."
	msgChanged  = "providers.json wurde parallel geändert; den Vorgang erneut starten."
	msgNoModels = "Das Gateway bietet keine Chat-Modelle an; nichts geändert."
	msgBadToken = "Der Gateway-Token ist leer oder enthält ungültige Zeichen."
	msgFailed   = "Copilot-CLI-Einrichtung fehlgeschlagen; providers.json und Zugriffsrechte prüfen."
)

type cli struct{}

// New returns the GitHub Copilot CLI target.
func New() target.Target { return cli{} }

func (cli) ID() string { return "copilot-cli" }

func (cli) Title() string { return "GitHub Copilot CLI" }

// Supports reports setup and update; on/off follow with the switch state.
func (cli) Supports(a target.Action) bool {
	return a == target.ActionSetup || a == target.ActionUpdate
}

func (cli) Flags() []target.FlagSpec {
	return []target.FlagSpec{
		{Name: flagHome, Usage: "Copilot-Verzeichnis (Standard: $COPILOT_HOME oder ~/.copilot)"},
		{Name: flagProviders, Usage: "Ziel: providers.json (Standard: $COPILOT_PROVIDERS_CONFIG oder <copilot-home>/providers.json)"},
		{Name: flagBackupDir, Usage: "Private Sicherungen (Standard: backups neben providers.json)"},
	}
}

// NeedsCredentials: setup asks for URL and token; update reads them back
// from providers.json.
func (cli) NeedsCredentials(a target.Action, _ target.Options) bool {
	return a == target.ActionSetup
}

// PreflightSetup rejects a gateway URL that setup would refuse, before the
// token prompt.
func (cli) PreflightSetup(_ context.Context, _ target.Env, rawURL string, _ target.Options) error {
	_, err := gwurl.ClaudeRoot(rawURL)
	return err
}

// copilotHome is --copilot-home, else COPILOT_HOME, else ~/.copilot.
func copilotHome(env target.Env, o target.Options) string {
	p := o.Extra[flagHome]
	if p == "" {
		p = targetutil.Getenv(env, "COPILOT_HOME")
	}
	if p == "" {
		p = filepath.Join(env.Home, ".copilot")
	}
	return targetutil.Absolute(env, p)
}

// providersPath is --providers-file, else COPILOT_PROVIDERS_CONFIG, else
// <copilot-home>/providers.json.
func providersPath(env target.Env, o target.Options) string {
	p := o.Extra[flagProviders]
	if p == "" {
		p = targetutil.Getenv(env, "COPILOT_PROVIDERS_CONFIG")
	}
	if p == "" {
		return filepath.Join(copilotHome(env, o), "providers.json")
	}
	return targetutil.Absolute(env, p)
}

func backupRoot(env target.Env, o target.Options, providers string) string {
	if p := o.Extra[flagBackupDir]; p != "" {
		return targetutil.Absolute(env, p)
	}
	return filepath.Join(filepath.Dir(providers), "backups")
}

// validToken accepts a non-empty printable-ASCII token without surrounding
// space: it is written into a JSON file and sent as a bearer header.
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

// Setup declares the gateway's chat models in providers.json with the
// typed token.
func (cli) Setup(ctx context.Context, env target.Env, c target.Connection, o target.Options) (target.Result, error) {
	root, err := gwurl.ClaudeRoot(c.Root)
	if err != nil {
		return target.Result{}, err
	}
	if !validToken(c.Token) {
		return target.Result{}, targetutil.Fail(msgBadToken)
	}
	res, err := syncProviders(ctx, env, o, &connection{root: root, token: c.Token}, prefixSetup)
	return res, targetutil.Translate(err, msgFailed, msgFailed)
}

// Update refreshes the model list with the gateway and token stored in
// providers.json.
func (cli) Update(ctx context.Context, env target.Env, o target.Options) (target.Result, error) {
	res, err := syncProviders(ctx, env, o, nil, prefixUpdate)
	return res, targetutil.Translate(err, msgFailed, msgFailed)
}

// syncProviders validates providers.json before contacting the gateway,
// fetches the chat models and writes the file when its JSON content
// changes. conn nil means the connection stored in the file.
func syncProviders(ctx context.Context, env target.Env, o target.Options, conn *connection, prefix string) (target.Result, error) {
	path := providersPath(env, o)
	snap, err := targetutil.Snapshot(path)
	if err != nil {
		return target.Result{}, err
	}
	current, err := readProviders(snap)
	if err != nil {
		return target.Result{}, err
	}
	if conn == nil {
		stored, err := storedConnection(current)
		if err != nil {
			return target.Result{}, err
		}
		conn = &stored
	}
	models, warnings, err := copilotcat.Fetch(ctx, gatewayapi.New(conn.token, gatewayapi.Bearer, o.Timeout), conn.root)
	if err != nil {
		return target.Result{}, err
	}
	if len(models) == 0 {
		return target.Result{}, targetutil.Fail(msgNoModels)
	}
	change, err := jsonChange(snap, withGateway(current, *conn, models))
	if err != nil {
		return target.Result{}, err
	}
	applied, err := fsx.Apply([]fsx.Change{change}, fsx.ApplyOptions{
		BackupRoot: backupRoot(env, o, path), Prefix: prefix, StateName: stateName,
		DryRun: o.DryRun, Now: env.Now,
	})
	if errors.Is(err, fsx.ErrConcurrentEdit) {
		err = targetutil.Fail(msgChanged)
	}
	if err != nil {
		return target.Result{}, err
	}
	res := target.Result{Changed: applied.Changed, BackupDir: applied.BackupDir, Warnings: warnings}
	switch {
	case o.DryRun:
	case len(res.Changed) > 0:
		res.Message = fmt.Sprintf(msgRestart, providerName(models[0].Wire), models[0].ID)
	default:
		res.Message = msgCurrent
	}
	return res, nil
}

// jsonChange writes v unless the file already holds the same JSON value.
func jsonChange(snap fsx.Snapshot, v *jsonobj.Object) (fsx.Change, error) {
	if snap.Exists {
		if old, err := jsonobj.Decode(snap.Data); err == nil && jsonobj.Equal(old, v) {
			return fsx.Change{Expected: snap, Data: snap.Data}, nil
		}
	}
	raw, err := jsonobj.Encode(v)
	return fsx.Change{Expected: snap, Data: raw}, err
}

// Status: Installed when copilot is on PATH or the Copilot directory
// exists; Configured and Active when providers.json declares the gateway
// providers. Detail names the gateway and the number of gateway models. It
// never fails.
func (cli) Status(_ context.Context, env target.Env, o target.Options) target.Status {
	_, onPath := cliversion.Find(env, "copilot")
	fi, err := os.Stat(copilotHome(env, o))
	if !onPath && (err != nil || !fi.IsDir()) {
		return target.Status{}
	}
	st := target.Status{Installed: true}
	snap, err := targetutil.Snapshot(providersPath(env, o))
	if err != nil {
		return st
	}
	current, err := readProviders(snap)
	if err != nil {
		return st
	}
	if !hasGateway(current) {
		return st
	}
	st.Configured, st.Active = true, true
	gateway := ""
	if conn, err := storedConnection(current); err == nil {
		gateway = gwurl.ClaudeDisplayName(conn.root)
	}
	st.Detail = targetutil.JoinDetail(gateway, strconv.Itoa(gatewayModelCount(current))+" Modelle")
	return st
}
