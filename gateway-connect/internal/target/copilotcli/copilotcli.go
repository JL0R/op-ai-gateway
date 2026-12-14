// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

// Package copilotcli wires the GitHub Copilot CLI to the gateway: it
// declares the gateway's chat models in the CLI's providers.json, one
// provider per wire, keeps the CLI off GitHub (a COPILOT_OFFLINE wrapper or
// a warning), switches between the gateway and GitHub Copilot, and
// refreshes the model list later.
package copilotcli

import (
	"context"
	"fmt"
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

	msgRestart    = "Copilot CLI neu starten; Modelle wählen mit /model oder --model <Provider>/<Modell-ID>, z. B. --model %s/%s."
	msgCurrent    = "Die Copilot-CLI-Modellliste ist aktuell."
	msgChanged    = "Copilot-Dateien wurden parallel geändert; den Vorgang erneut starten."
	msgNoModels   = "Das Gateway bietet keine Chat-Modelle an; nichts geändert."
	msgBearerOnly = "Die Einstellung x-api-key (auth_scheme) gilt für die Copilot CLI nicht: sie sendet den Gateway-Token immer als „Authorization: Bearer“."
	msgBadToken   = "Der Gateway-Token ist leer oder enthält ungültige Zeichen."
	msgFailed     = "Copilot-CLI-Einrichtung fehlgeschlagen; providers.json und Zugriffsrechte prüfen."
)

type cli struct{}

// New returns the GitHub Copilot CLI target.
func New() target.Target { return cli{} }

func (cli) ID() string { return "copilot-cli" }

func (cli) Title() string { return "GitHub Copilot CLI" }

// Supports reports every action.
func (cli) Supports(target.Action) bool { return true }

func (cli) Flags() []target.FlagSpec {
	return []target.FlagSpec{
		{Name: flagHome, Usage: "Copilot-Verzeichnis (Standard: $COPILOT_HOME oder ~/.copilot)"},
		{Name: flagProviders, Usage: "Ziel: providers.json (Standard: $COPILOT_PROVIDERS_CONFIG oder <copilot-home>/providers.json)"},
		{Name: flagBackupDir, Usage: "Private Sicherungen (Standard: backups neben providers.json)"},
		{Name: flagOffline, Usage: "Nur bei setup: wrapper (<copilot-home>/bin/copilot erzwingt COPILOT_OFFLINE=true) oder warn (nur Warnung)"},
	}
}

// NeedsCredentials: setup asks for URL and token; update reads them back
// from providers.json.
func (cli) NeedsCredentials(a target.Action, _ target.Options) bool {
	return a == target.ActionSetup
}

// PreflightSetup rejects a gateway URL or an offline choice that setup
// would refuse, before the token prompt.
func (cli) PreflightSetup(_ context.Context, env target.Env, rawURL string, o target.Options) error {
	if _, err := gwurl.ClaudeRoot(rawURL); err != nil {
		return err
	}
	_, err := setupOffline(env, o)
	return err
}

// offlineSetup is the offline mode setup records; binary is the CLI the
// wrapper starts.
type offlineSetup struct{ mode, binary string }

// setupOffline validates --offline and, for the wrapper, resolves the CLI
// it starts.
func setupOffline(env target.Env, o target.Options) (offlineSetup, error) {
	mode, err := offlineMode(o)
	if err != nil || mode != offlineWrapper {
		return offlineSetup{mode: mode}, err
	}
	binary, err := realCopilot(env, o)
	return offlineSetup{mode: mode, binary: binary}, err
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
// typed token, records the offline mode and writes or removes the wrapper.
// The gateway is on afterwards.
func (cli) Setup(ctx context.Context, env target.Env, c target.Connection, o target.Options) (target.Result, error) {
	root, err := gwurl.ClaudeRoot(c.Root)
	if err != nil {
		return target.Result{}, err
	}
	offline, err := setupOffline(env, o)
	if err != nil {
		return target.Result{}, err
	}
	if !validToken(c.Token) {
		return target.Result{}, targetutil.Fail(msgBadToken)
	}
	res, err := syncProviders(ctx, env, o, syncRequest{conn: &connection{root: root, token: c.Token}, setup: &offline})
	if err == nil && c.Scheme != "" && c.Scheme != gatewayapi.Bearer {
		res.Warnings = append(res.Warnings, msgBearerOnly)
	}
	return res, targetutil.Translate(err, msgFailed, msgFailed)
}

// Update refreshes the model list with the gateway and token stored in
// providers.json, or, while the gateway is off, the stored gateway entries
// in the switch state (providers.json stays untouched).
func (cli) Update(ctx context.Context, env target.Env, o target.Options) (target.Result, error) {
	if err := rejectOfflineFlag(o); err != nil {
		return target.Result{}, err
	}
	res, err := syncProviders(ctx, env, o, syncRequest{})
	return res, targetutil.Translate(err, msgFailed, msgFailed)
}

// syncRequest describes one syncProviders run: conn nil means the stored
// connection, setup nil an update.
type syncRequest struct {
	conn  *connection
	setup *offlineSetup
}

// syncBase is the validated local state a sync run starts from.
type syncBase struct {
	snap, stateSnap, wrapSnap fsx.Snapshot
	current                   *jsonobj.Object
	saved                     switchState
	// stored: an update while off works on the stored gateway entries.
	stored bool
	// base is the providers object the model list is built on.
	base *jsonobj.Object
}

func loadSyncBase(env target.Env, o target.Options, setup bool) (syncBase, error) {
	var b syncBase
	var err error
	if b.snap, err = targetutil.Snapshot(providersPath(env, o)); err != nil {
		return b, err
	}
	if b.current, err = readProviders(b.snap); err != nil {
		return b, err
	}
	// An update while the gateway is on needs no switch state.
	if setup || !hasGateway(b.current) {
		if b.stateSnap, b.saved, err = loadState(statePath(env, o)); err != nil {
			return b, err
		}
	}
	if setup {
		if b.wrapSnap, err = readWrapper(env, o); err != nil {
			return b, err
		}
	}
	b.stored = !setup && !hasGateway(b.current) && b.saved.gateway != nil
	b.base = b.current
	if b.stored {
		b.base = b.saved.gateway.object()
	}
	return b, nil
}

// syncProviders validates the local files before contacting the gateway,
// fetches the chat models and writes only files whose content changes:
// setup writes providers.json, the switch state (offline mode, no stored
// gateway) and the wrapper; an update writes providers.json, or the switch
// state while the gateway is off.
func syncProviders(ctx context.Context, env target.Env, o target.Options, req syncRequest) (target.Result, error) {
	b, err := loadSyncBase(env, o, req.setup != nil)
	if err != nil {
		return target.Result{}, err
	}
	conn, err := syncConnection(req, b)
	if err != nil {
		return target.Result{}, err
	}
	var wrapper fsx.Change
	if req.setup != nil {
		if wrapper, err = setupWrapper(env, b.wrapSnap, *req.setup); err != nil {
			return target.Result{}, err
		}
	}
	models, warnings, err := copilotcat.Fetch(ctx, gatewayapi.New(conn.token, gatewayapi.Bearer, o.Timeout), conn.root)
	if err != nil {
		return target.Result{}, err
	}
	if len(models) == 0 {
		return target.Result{}, targetutil.Fail(msgNoModels)
	}
	changes, err := syncChanges(&b, withGateway(b.base, *conn, models), req.setup, wrapper)
	if err != nil {
		return target.Result{}, err
	}
	prefix := prefixUpdate
	if req.setup != nil {
		prefix = prefixSetup
	}
	applied, err := applyChanges(env, o, prefix, msgChanged, changes...)
	if err != nil {
		return target.Result{}, err
	}
	res := target.Result{Changed: applied.Changed, BackupDir: applied.BackupDir, Warnings: warnings}
	if o.DryRun {
		return res, nil
	}
	res.Message = syncMessage(res, b.stored, models[0])
	if req.setup != nil {
		if hint := setupHint(env, o, req.setup.mode); hint != "" {
			res.Message += "\n" + hint
		}
	}
	return res, nil
}

// syncConnection returns the request's connection, or the one stored in the
// providers.json base when the request carries none.
func syncConnection(req syncRequest, b syncBase) (*connection, error) {
	if req.conn != nil {
		return req.conn, nil
	}
	stored, err := storedConnection(b.base)
	if err != nil {
		return nil, err
	}
	return &stored, nil
}

// syncMessage is the result message of a sync run that was not a dry run.
func syncMessage(res target.Result, stored bool, first copilotcat.Model) string {
	switch {
	case len(res.Changed) > 0 && stored:
		return msgStoredUpdated
	case len(res.Changed) > 0:
		return fmt.Sprintf(msgRestart, providerName(first.Wire), first.ID)
	default:
		return msgCurrent
	}
}

// setupWrapper writes the wrapper in wrapper mode and removes the own
// wrapper in warn mode.
func setupWrapper(env target.Env, snap fsx.Snapshot, offline offlineSetup) (fsx.Change, error) {
	if offline.mode == offlineWrapper {
		return writeWrapper(env, snap, offline.binary, msgForeignWrapper)
	}
	return removeWrapper(snap), nil
}

// syncChanges returns the changes of a sync run in write order.
func syncChanges(b *syncBase, updated *jsonobj.Object, setup *offlineSetup, wrapper fsx.Change) ([]fsx.Change, error) {
	saved := b.saved
	if b.stored {
		saved.gateway = gatewayEntries(updated)
		state, err := jsonChange(b.stateSnap, saved.object())
		return []fsx.Change{state}, err
	}
	providers, err := jsonChange(b.snap, updated)
	if err != nil || setup == nil {
		return []fsx.Change{providers}, err
	}
	// Setup turns the gateway on: a gateway stored by off is replaced.
	saved = switchState{offline: setup.mode, realBinary: setup.binary}
	state, err := jsonChange(b.stateSnap, saved.object())
	return []fsx.Change{providers, state, wrapper}, err
}

// jsonChange writes v unless the file already holds the same JSON value.
func jsonChange(snap fsx.Snapshot, v any) (fsx.Change, error) {
	if snap.Exists {
		if old, err := jsonobj.Decode(snap.Data); err == nil && jsonobj.Equal(old, v) {
			return fsx.Change{Expected: snap, Data: snap.Data}, nil
		}
	}
	raw, err := jsonobj.Encode(v)
	return fsx.Change{Expected: snap, Data: raw}, err
}

// Status: Installed when copilot is on PATH or the Copilot directory
// exists; Active when providers.json declares the gateway providers;
// Configured also when off stored them. Detail names the gateway and the
// number of gateway models; while active, Warnings name what lets the CLI
// reach GitHub. It never fails.
func (cli) Status(_ context.Context, env target.Env, o target.Options) target.Status {
	_, onPath := findCopilot(env, "")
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
	_, saved, stateErr := loadState(statePath(env, o))
	values := current
	st.Active = hasGateway(current)
	if !st.Active {
		if stateErr != nil || saved.gateway == nil {
			return st
		}
		values = saved.gateway.object()
	}
	st.Configured = true
	gateway := ""
	if conn, err := storedConnection(values); err == nil {
		gateway = gwurl.ClaudeDisplayName(conn.root)
	}
	st.Detail = targetutil.JoinDetail(gateway, strconv.Itoa(gatewayModelCount(values))+" Modelle")
	switch {
	case st.Active && stateErr != nil:
		// The offline mode is unknown: name the broken file instead of
		// guessing a mode.
		st.Warnings = append(tokenWarnings(env), msgBrokenState)
	case st.Active:
		st.Warnings = offlineWarnings(env, o, saved)
	}
	return st
}
