// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package copilotcli

import (
	"context"
	"encoding/json"
	"errors"
	"op-ai-gateway-connect/internal/fsx"
	"op-ai-gateway-connect/internal/jsonobj"
	"op-ai-gateway-connect/internal/target"
	"op-ai-gateway-connect/internal/targetutil"
	"path/filepath"
	"slices"
)

// SwitchStateFile, in the Copilot directory, keeps the offline mode setup
// chose and, while the gateway is off, the gateway providers and models
// gateway-connect removed. Those hold the token, so the file is private.
const SwitchStateFile = "gateway-switch-state.json"

const (
	prefixSwitch = "copilot-cli-switch-"

	msgRestartOn      = "Copilot CLI neu starten; Modelle wählen mit /model."
	msgRestartGitHub  = "Copilot CLI neu starten; sie nutzt wieder GitHub Copilot."
	msgAlreadyGateway = "Die Copilot CLI nutzt bereits das Gateway."
	msgAlreadyGitHub  = "Die Copilot CLI nutzt bereits GitHub Copilot."
	msgNoGateway      = "Kein Gateway gespeichert; zuerst gateway-connect copilot-cli setup ausführen."
	msgBrokenState    = "Ungültige gateway-switch-state.json; private Sicherung wiederherstellen."
	msgSwitchChanged  = "Copilot-Dateien wurden parallel geändert; Umschaltung erneut starten."
	msgSwitchFailed   = "Copilot-CLI-Umschaltung fehlgeschlagen; Dateien und Berechtigungen prüfen."
	msgStoredUpdated  = "Die gespeicherte Gateway-Modellliste wurde aktualisiert; sie gilt nach gateway-connect copilot-cli on."
	msgTokenKept      = "Der Gateway-Token bleibt in gateway-switch-state.json gespeichert; Datei und Sicherungen nicht weitergeben."
)

// storedGateway are the gateway providers and models off removed from
// providers.json, token included.
type storedGateway struct {
	providers, models []any
}

// switchState is the content of SwitchStateFile. offline is the mode
// setup chose ("" before any setup recorded one), realBinary the CLI the
// wrapper starts, gateway the entries off removed (nil while on).
type switchState struct {
	offline, realBinary string
	gateway             *storedGateway
}

func statePath(env target.Env, o target.Options) string {
	return filepath.Join(copilotHome(env, o), SwitchStateFile)
}

// loadState reads the switch state; a missing file stores nothing.
func loadState(path string) (fsx.Snapshot, switchState, error) {
	snap, err := targetutil.Snapshot(path)
	if err != nil || !snap.Exists {
		return snap, switchState{}, err
	}
	st, ok := parseState(snap.Data)
	if !ok {
		return snap, switchState{}, targetutil.Fail(msgBrokenState)
	}
	return snap, st, nil
}

func parseState(data []byte) (switchState, bool) {
	o, err := jsonobj.DecodeObject(data)
	if err != nil {
		return switchState{}, false
	}
	for _, k := range o.Keys() {
		if !slices.Contains([]string{"schema", "offline", "realBinary", "gateway"}, k) {
			return switchState{}, false
		}
	}
	if n, ok := targetutil.Get(o, "schema").(json.Number); !ok || n.String() != "1" {
		return switchState{}, false
	}
	var st switchState
	var okMode, okReal bool
	st.offline, okMode = optionalString(o, "offline")
	st.realBinary, okReal = optionalString(o, "realBinary")
	if !okMode || !okReal {
		return switchState{}, false
	}
	switch st.offline {
	case offlineWrapper:
		if !filepath.IsAbs(st.realBinary) {
			return switchState{}, false
		}
	case offlineWarn, "":
		if st.realBinary != "" {
			return switchState{}, false
		}
	default:
		return switchState{}, false
	}
	gateway, ok := parseGateway(targetutil.Get(o, "gateway"))
	st.gateway = gateway
	return st, ok
}

// optionalString returns o[key] when it is a string or absent.
func optionalString(o *jsonobj.Object, key string) (string, bool) {
	v, present := o.Get(key)
	if !present {
		return "", true
	}
	s, ok := v.(string)
	return s, ok
}

// parseGateway validates the stored entries: exactly providers and models,
// each a list of entries naming a gateway provider.
func parseGateway(v any) (*storedGateway, bool) {
	if v == nil {
		return nil, true
	}
	o, ok := v.(*jsonobj.Object)
	if !ok || o.Len() != 2 {
		return nil, false
	}
	providers, okP := targetutil.Get(o, "providers").([]any)
	models, okM := targetutil.Get(o, "models").([]any)
	if !okP || !okM || len(providers) == 0 {
		return nil, false
	}
	for _, p := range providers {
		if !isManaged(field(p, "name")) {
			return nil, false
		}
	}
	for _, m := range models {
		if !isManaged(field(m, "provider")) {
			return nil, false
		}
	}
	return &storedGateway{providers: providers, models: models}, true
}

func (s switchState) object() *jsonobj.Object {
	o := &jsonobj.Object{}
	o.Set("schema", json.Number("1"))
	if s.offline != "" {
		o.Set("offline", s.offline)
	}
	if s.realBinary != "" {
		o.Set("realBinary", s.realBinary)
	}
	if s.gateway == nil {
		o.Set("gateway", nil)
	} else {
		o.Set("gateway", s.gateway.object())
	}
	return o
}

// object is the stored entries as a providers.json-shaped object.
func (g *storedGateway) object() *jsonobj.Object {
	o := &jsonobj.Object{}
	o.Set("providers", g.providers)
	o.Set("models", g.models)
	return o
}

// gatewayEntries returns copies of the gateway providers and models of
// current.
func gatewayEntries(current *jsonobj.Object) *storedGateway {
	g := &storedGateway{providers: []any{}, models: []any{}}
	for _, p := range list(current, "providers") {
		if isManaged(field(p, "name")) {
			g.providers = append(g.providers, jsonobj.DeepCopy(p))
		}
	}
	for _, m := range list(current, "models") {
		if isManaged(field(m, "provider")) {
			g.models = append(g.models, jsonobj.DeepCopy(m))
		}
	}
	return g
}

// withoutGateway returns a copy of current without the gateway providers
// and models; every other key and entry keeps its place.
func withoutGateway(current *jsonobj.Object) *jsonobj.Object {
	updated, _ := jsonobj.DeepCopy(current).(*jsonobj.Object)
	for _, kv := range [][2]string{{"providers", "name"}, {"models", "provider"}} {
		if _, ok := updated.Get(kv[0]); ok {
			updated.Set(kv[0], keep(list(updated, kv[0]), kv[1]))
		}
	}
	return updated
}

// withStored returns a copy of current with the stored gateway entries
// appended after the user's own.
func withStored(current *jsonobj.Object, g *storedGateway) *jsonobj.Object {
	updated := withoutGateway(current)
	stored, _ := jsonobj.DeepCopy(g.object()).(*jsonobj.Object)
	updated.Set("providers", append(list(updated, "providers"), list(stored, "providers")...))
	updated.Set("models", append(list(updated, "models"), list(stored, "models")...))
	return updated
}

// applyChanges writes the changes with one backup next to providers.json;
// a concurrent edit becomes the German message changed.
func applyChanges(env target.Env, o target.Options, prefix, changed string, changes ...fsx.Change) (fsx.ApplyResult, error) {
	applied, err := fsx.Apply(changes, fsx.ApplyOptions{
		BackupRoot: backupRoot(env, o, providersPath(env, o)), Prefix: prefix, StateName: stateName,
		DryRun: o.DryRun, Now: env.Now,
	})
	if errors.Is(err, fsx.ErrConcurrentEdit) {
		err = targetutil.Fail(changed)
	}
	return applied, err
}

// Switch moves the Copilot CLI between the gateway (on) and GitHub Copilot
// (off). Off moves the gateway providers and models from providers.json
// into the switch state and removes the wrapper; on puts them back and
// rewrites the wrapper. Nothing else in providers.json changes, and the
// gateway is never contacted.
func (cli) Switch(_ context.Context, env target.Env, on bool, o target.Options) (target.Result, error) {
	res, err := switchMode(env, on, o)
	return res, targetutil.Translate(err, msgSwitchFailed, msgSwitchFailed)
}

func switchMode(env target.Env, on bool, o target.Options) (target.Result, error) {
	if err := rejectOfflineFlag(o); err != nil {
		return target.Result{}, err
	}
	snap, err := targetutil.Snapshot(providersPath(env, o))
	if err != nil {
		return target.Result{}, err
	}
	current, err := readProviders(snap)
	if err != nil {
		return target.Result{}, err
	}
	stateSnap, saved, err := loadState(statePath(env, o))
	if err != nil {
		return target.Result{}, err
	}
	wrapSnap, err := readWrapper(env, o)
	if err != nil {
		return target.Result{}, err
	}
	if on == hasGateway(current) {
		return alreadyInMode(on, o.DryRun), nil
	}
	var res target.Result
	var updated *jsonobj.Object
	var wrapper fsx.Change
	if on {
		updated, wrapper, err = switchOn(env, current, &saved, wrapSnap, &res)
	} else {
		saved.gateway = gatewayEntries(current)
		updated = withoutGateway(current)
		wrapper = removeWrapper(wrapSnap)
	}
	if err != nil {
		return target.Result{}, err
	}
	providersChange, err := jsonChange(snap, updated)
	if err != nil {
		return target.Result{}, err
	}
	stateChange, err := jsonChange(stateSnap, saved.object())
	if err != nil {
		return target.Result{}, err
	}
	applied, err := applyChanges(env, o, prefixSwitch, msgSwitchChanged, providersChange, stateChange, wrapper)
	if err != nil {
		return target.Result{}, err
	}
	res.Changed, res.BackupDir = applied.Changed, applied.BackupDir
	if !o.DryRun {
		finishSwitch(&res, env, o, on, saved.offline)
	}
	return res, nil
}

// switchOn moves the stored gateway back into the providers and, for the
// wrapper offline mode, rewrites the wrapper. It clears saved.gateway and
// adds the missing-binary warning to res.
func switchOn(env target.Env, current *jsonobj.Object, saved *switchState, wrapSnap fsx.Snapshot, res *target.Result) (*jsonobj.Object, fsx.Change, error) {
	wrapper := keepFile(wrapSnap)
	if saved.gateway == nil {
		return nil, wrapper, targetutil.Fail(msgNoGateway)
	}
	updated := withStored(current, saved.gateway)
	saved.gateway = nil
	if saved.offline != offlineWrapper {
		return updated, wrapper, nil
	}
	wrapper, err := writeWrapper(env, wrapSnap, saved.realBinary, msgForeignWrapperOn)
	if err != nil {
		return nil, wrapper, err
	}
	if !realPresent(saved.realBinary) {
		res.Warnings = append(res.Warnings, msgRealMissing)
	}
	return updated, wrapper, nil
}

// alreadyInMode is the result of switching to the active mode.
func alreadyInMode(on, dryRun bool) target.Result {
	var res target.Result
	if !dryRun {
		res.Message = msgAlreadyGitHub
		if on {
			res.Message = msgAlreadyGateway
		}
	}
	return res
}

// finishSwitch sets the restart hint: after on with what the user still
// has to do for the offline mode, after off with the token note.
func finishSwitch(res *target.Result, env target.Env, o target.Options, on bool, mode string) {
	if on {
		res.Message = msgRestartOn
		if hint := setupHint(env, o, mode); hint != "" {
			res.Message += "\n" + hint
		}
		return
	}
	res.Message = msgRestartGitHub
	res.Warnings = append(res.Warnings, msgTokenKept)
	if offlineSet(env) {
		res.Warnings = append(res.Warnings, msgOfflineStillSet)
	}
}
