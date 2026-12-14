// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package vscode

import (
	"context"
	"encoding/json"
	"errors"
	"op-ai-gateway-connect/internal/fsx"
	"op-ai-gateway-connect/internal/gwurl"
	"op-ai-gateway-connect/internal/jsonobj"
	"op-ai-gateway-connect/internal/target"
	"op-ai-gateway-connect/internal/targetutil"
	"slices"
)

// SwitchStateFile, in <user-dir>/op-ai-gateway, keeps the mode setup chose,
// the managed settings keys (the values gateway-connect sets and, while
// the gateway is on, the values they replaced) and a gateway group: in
// BYOK mode the one off removed while the gateway is off, in Extension
// mode the one the switch from BYOK removed, so a later BYOK setup keeps
// its apiKey. In Extension mode it also keeps the gateway root and whether
// the gateway is on (the extension installed). It never holds the token:
// the group's apiKey is only VS Code's reference into its secret storage.
const SwitchStateFile = "gateway-switch-state.json"

const (
	prefixSwitch = "vscode-switch-"

	msgRestartGitHub  = "VS Code neu starten; für GitHub Copilot über das Konten-Menü wieder anmelden."
	msgAlreadyGateway = "VS Code nutzt bereits das Gateway."
	msgAlreadyGitHub  = "VS Code nutzt bereits GitHub Copilot."
	msgNoGateway      = "Kein Gateway gespeichert; zuerst gateway-connect vscode setup ausführen."
	msgBrokenState    = "Ungültige op-ai-gateway/gateway-switch-state.json im VS-Code-Benutzerverzeichnis; private Sicherung wiederherstellen."
	msgSwitchChanged  = "VS-Code-Dateien wurden parallel geändert; Umschaltung erneut starten."
	msgSwitchFailed   = "VS-Code-Umschaltung fehlgeschlagen; Dateien und Berechtigungen prüfen."
)

// switchState is the content of SwitchStateFile. mode is "" before any
// setup recorded one. In BYOK mode group is nil while the gateway is on;
// gateway and active are only used in Extension mode.
type switchState struct {
	mode     string
	settings map[string]entry
	group    *jsonobj.Object
	gateway  string
	active   bool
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
	keys := o.Keys()
	slices.Sort(keys)
	mode, _ := targetutil.Get(o, "mode").(string)
	want := map[string][]string{
		modeBYOK:      {"group", "mode", "schema", "settings"},
		modeExtension: {"active", "gateway", "group", "mode", "schema", "settings"},
	}[mode]
	if want == nil || !slices.Equal(keys, want) {
		return switchState{}, false
	}
	if n, ok := targetutil.Get(o, "schema").(json.Number); !ok || n.String() != "1" {
		return switchState{}, false
	}
	settings, ok := parseSettings(targetutil.Get(o, "settings"))
	if !ok {
		return switchState{}, false
	}
	st := switchState{mode: mode, settings: settings}
	if mode == modeExtension {
		gateway, _ := targetutil.Get(o, "gateway").(string)
		active, isBool := targetutil.Get(o, "active").(bool)
		if root, err := gwurl.ClaudeRoot(gateway); err != nil || root != gateway || !isBool {
			return switchState{}, false
		}
		st.gateway, st.active = gateway, active
	}
	switch g := targetutil.Get(o, "group").(type) {
	case nil:
	case *jsonobj.Object:
		if _, isList := targetutil.Get(g, "models").([]any); !isGateway(g) || !isList {
			return switchState{}, false
		}
		st.group = g
	default:
		return switchState{}, false
	}
	return st, true
}

// parseSettings validates the stored entries: managed keys only, each with
// a gateway value and an optional before value.
func parseSettings(v any) (map[string]entry, bool) {
	o, ok := v.(*jsonobj.Object)
	if !ok {
		return nil, false
	}
	out := map[string]entry{}
	for _, key := range o.Keys() {
		e, ok := targetutil.Get(o, key).(*jsonobj.Object)
		if !ok || !slices.Contains(managedKeys, key) {
			return nil, false
		}
		gateway, hasGateway := e.Get("gateway")
		before, hadBefore := e.Get("before")
		if !hasGateway || e.Len() != 1+boolInt(hadBefore) {
			return nil, false
		}
		out[key] = entry{gateway: gateway, before: before, hadBefore: hadBefore}
	}
	return out, true
}

func boolInt(b bool) int {
	if b {
		return 1
	}
	return 0
}

func (s switchState) object() *jsonobj.Object {
	settings := &jsonobj.Object{}
	for _, key := range managedKeys {
		en, ok := s.settings[key]
		if !ok {
			continue
		}
		e := &jsonobj.Object{}
		e.Set("gateway", en.gateway)
		if en.hadBefore {
			e.Set("before", en.before)
		}
		settings.Set(key, e)
	}
	o := &jsonobj.Object{}
	o.Set("schema", json.Number("1"))
	o.Set("mode", s.mode)
	if s.mode == modeExtension {
		o.Set("gateway", s.gateway)
		o.Set("active", s.active)
	}
	o.Set("settings", settings)
	if s.group == nil {
		o.Set("group", nil)
	} else {
		o.Set("group", s.group)
	}
	return o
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

// writeSet is what apply writes besides the local files it already knows:
// the backup prefix, the German message for a concurrent edit, the new
// switch state, the settings edit, the chatLanguageModels.json change and
// extra changes (the handoff file).
type writeSet struct {
	prefix, changed string
	state           switchState
	edit            *settingsEdit
	groups          fsx.Change
	extra           []fsx.Change
}

// apply writes the switch state, settings.json, chatLanguageModels.json
// and the extra changes (the handoff file) in that order with one backup;
// a concurrent edit becomes the German message changed. Every file is
// written private except settings.json, which keeps its mode.
func apply(env target.Env, o target.Options, l localState, w writeSet) (target.Result, error) {
	stateChange, err := jsonChange(l.stateSnap, w.state.object())
	if err != nil {
		return target.Result{}, err
	}
	settingsChange, err := w.edit.change()
	if err != nil {
		return target.Result{}, err
	}
	changes := append([]fsx.Change{stateChange, settingsChange, w.groups}, w.extra...)
	applied, err := fsx.Apply(changes, fsx.ApplyOptions{
		BackupRoot: l.p.backups, Prefix: w.prefix, StateName: stateName,
		DryRun: o.DryRun, Now: env.Now,
	})
	if errors.Is(err, fsx.ErrConcurrentEdit) {
		err = targetutil.Fail(w.changed)
	}
	if err != nil {
		return target.Result{}, err
	}
	return target.Result{Changed: applied.Changed, BackupDir: applied.BackupDir}, nil
}

// Switch moves VS Code between the gateway (on) and GitHub Copilot (off).
// In BYOK mode off moves the gateway group into the switch state and
// restores the managed settings keys that still hold what gateway-connect
// set; on puts the group back and sets the keys again. Nothing else
// changes, and the gateway is never contacted. In Extension mode see
// switchExtension; there on needs the token and runs through RunWithToken.
func (vscode) Switch(ctx context.Context, env target.Env, on bool, o target.Options) (target.Result, error) {
	res, err := switchMode(ctx, env, on, "", o)
	return res, targetutil.Translate(err, msgSwitchFailed, msgSwitchFailed)
}

// switchMode switches in the recorded mode; token is used only to switch
// Extension mode on.
func switchMode(ctx context.Context, env target.Env, on bool, token string, o target.Options) (target.Result, error) {
	if err := rejectModeFlag(o); err != nil {
		return target.Result{}, err
	}
	l, err := loadLocal(env, o, false)
	if err != nil {
		return target.Result{}, err
	}
	if l.saved.mode == modeExtension {
		return switchExtension(ctx, env, on, token, o, l)
	}
	current := l.groups.gateway()
	if on == (current != nil) {
		return alreadyInMode(on, o.DryRun), nil
	}
	state := l.saved
	if state.mode == "" {
		state.mode = modeBYOK
	}
	edit := l.settings.edit()
	var groups fsx.Change
	restored := state.group
	if on {
		if restored == nil {
			return target.Result{}, targetutil.Fail(msgNoGateway)
		}
		state.settings = takeOver(edit, nil, gatewayValues(state.settings), false)
		state.group = nil
		groups, err = l.groups.withGroup(restored)
	} else {
		state.settings = revert(edit, state.settings)
		state.group, _ = jsonobj.DeepCopy(current).(*jsonobj.Object)
		groups, err = l.groups.withoutGroup()
	}
	if err != nil {
		return target.Result{}, err
	}
	res, err := apply(env, o, l, writeSet{prefix: prefixSwitch, changed: msgSwitchChanged, state: state, edit: edit, groups: groups})
	if err != nil || o.DryRun {
		return res, err
	}
	if on {
		res.Message = msgRestart + "\n" + oneTimeSteps(restored, false)
	} else {
		res.Message = msgRestartGitHub
	}
	return res, nil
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
