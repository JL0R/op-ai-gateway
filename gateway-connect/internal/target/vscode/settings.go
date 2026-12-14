// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package vscode

import (
	"op-ai-gateway-connect/internal/copilotcat"
	"op-ai-gateway-connect/internal/fsx"
	"op-ai-gateway-connect/internal/jsonobj"
	"op-ai-gateway-connect/internal/targetutil"
	"op-ai-gateway-connect/internal/vscodecfg"
	"os"
	"slices"
	"strings"
)

// The settings.json keys gateway-connect manages; a switch never touches
// any other key.
const (
	keyAgentHost      = "chat.agentHost.byokModels.enabled"
	keyUtilityDefault = "chat.byokUtilityModelDefault"
	keyUtility        = "chat.utilityModel"
	keyUtilitySmall   = "chat.utilitySmallModel"

	msgSettingsShape = "settings.json ist kein gültiges JSONC-Objekt; nichts geändert."
)

var managedKeys = []string{keyAgentHost, keyUtilityDefault, keyUtility, keyUtilitySmall}

// utilityHints mark a small, fast model in an id.
var utilityHints = []string{"mini", "haiku", "flash"}

// gatewaySettings are the values of the managed keys for models (at least
// one) of vendor (groupVendor in BYOK mode, extensionVendor in Extension
// mode): BYOK models on the agent host, utility requests on the selected
// model, and both utility models on the first small one (else the first).
func gatewaySettings(models []copilotcat.Model, vendor string) map[string]any {
	utility := models[0].ID
	for _, m := range models {
		id := strings.ToLower(m.ID)
		if slices.ContainsFunc(utilityHints, func(h string) bool { return strings.Contains(id, h) }) {
			utility = m.ID
			break
		}
	}
	ref := vendor + "/" + utility
	return map[string]any{
		keyAgentHost:      true,
		keyUtilityDefault: "mainAgent",
		keyUtility:        ref,
		keyUtilitySmall:   ref,
	}
}

// settingsDoc is settings.json and the mode it keeps.
type settingsDoc struct {
	snap fsx.Snapshot
	mode os.FileMode
}

// readSettings reads settings.json (missing: empty) and checks that it is
// a JSONC object.
func readSettings(path string) (settingsDoc, error) {
	snap, err := targetutil.Snapshot(path)
	if err != nil {
		return settingsDoc{}, err
	}
	if _, _, err := vscodecfg.GetKey(snap.Data, ""); err != nil {
		return settingsDoc{}, targetutil.Fail(msgSettingsShape)
	}
	d := settingsDoc{snap: snap}
	if fi, err := os.Stat(path); err == nil && snap.Exists {
		d.mode = fi.Mode().Perm()
	}
	return d, nil
}

// value returns the decoded value of key; ok is false when it is absent.
func (d settingsDoc) value(key string) (any, bool) {
	raw, ok, err := vscodecfg.GetKey(d.snap.Data, key)
	if err != nil || !ok {
		return nil, false
	}
	v, err := jsonobj.Decode(raw)
	return v, err == nil
}

// settingsEdit collects the managed keys to set and remove.
type settingsEdit struct {
	doc    settingsDoc
	set    map[string]any
	remove []string
}

func (d settingsDoc) edit() *settingsEdit {
	return &settingsEdit{doc: d, set: map[string]any{}}
}

// put sets key to v unless it already holds v.
func (e *settingsEdit) put(key string, v any) {
	if cur, ok := e.doc.value(key); ok && jsonobj.Equal(cur, v) {
		return
	}
	e.set[key] = v
}

func (e *settingsEdit) del(key string) {
	if _, ok := e.doc.value(key); ok {
		e.remove = append(e.remove, key)
	}
}

// change writes the collected keys; comments and other keys stay, and the
// file keeps its mode (settings.json holds no secret).
func (e *settingsEdit) change() (fsx.Change, error) {
	if len(e.set) == 0 && len(e.remove) == 0 {
		return keepFile(e.doc.snap), nil
	}
	set := make(map[string]any, len(e.set))
	for k, v := range e.set {
		raw, err := encodeRaw(v)
		if err != nil {
			return fsx.Change{}, err
		}
		set[k] = raw
	}
	data, err := vscodecfg.SetKeys(e.doc.snap.Data, set, e.remove)
	return fsx.Change{Expected: e.doc.snap, Data: data, Mode: e.doc.mode}, err
}

// entry records one managed key: the value gateway-connect sets and, while
// the gateway is on, the value it replaced (hadBefore false: the key was
// absent).
type entry struct {
	gateway   any
	before    any
	hadBefore bool
}

// takeOver sets the managed keys to values and returns their entries. A
// key the active gateway set earlier and that still holds that value keeps
// the value recorded before; otherwise its current value is the one off
// restores.
func takeOver(e *settingsEdit, old map[string]entry, values map[string]any, active bool) map[string]entry {
	out := map[string]entry{}
	for _, key := range managedKeys {
		v, ok := values[key]
		if !ok {
			continue
		}
		cur, present := e.doc.value(key)
		en := entry{gateway: v, before: cur, hadBefore: present}
		if prev, had := old[key]; had && active && present && jsonobj.Equal(cur, prev.gateway) {
			en.before, en.hadBefore = prev.before, prev.hadBefore
		}
		e.put(key, v)
		out[key] = en
	}
	return out
}

// follow moves the managed keys that still hold what gateway-connect set
// to the new values; a key the user changed keeps the user's value. Keys
// without an entry are not managed.
func follow(e *settingsEdit, entries map[string]entry, values map[string]any) map[string]entry {
	out := map[string]entry{}
	for _, key := range managedKeys {
		en, ok := entries[key]
		if !ok {
			continue
		}
		v, ok := values[key]
		if !ok {
			v = en.gateway
		}
		if cur, present := e.doc.value(key); present && jsonobj.Equal(cur, en.gateway) {
			e.put(key, v)
		}
		en.gateway = v
		out[key] = en
	}
	return out
}

// retarget records new gateway values without touching settings.json, for
// an update while the gateway is off.
func retarget(entries map[string]entry, values map[string]any) map[string]entry {
	out := map[string]entry{}
	for key, en := range entries {
		if v, ok := values[key]; ok {
			en.gateway = v
		}
		out[key] = en
	}
	return out
}

// revert restores every managed key that still holds what gateway-connect
// set to its value before (removing it when it was absent); a key the user
// changed keeps the user's value.
func revert(e *settingsEdit, entries map[string]entry) map[string]entry {
	out := map[string]entry{}
	for _, key := range managedKeys {
		en, ok := entries[key]
		if !ok {
			continue
		}
		if cur, present := e.doc.value(key); present && jsonobj.Equal(cur, en.gateway) {
			if en.hadBefore {
				e.put(key, en.before)
			} else {
				e.del(key)
			}
		}
		out[key] = entry{gateway: en.gateway}
	}
	return out
}

// gatewayValues are the gateway values of entries.
func gatewayValues(entries map[string]entry) map[string]any {
	out := make(map[string]any, len(entries))
	for k, en := range entries {
		out[k] = en.gateway
	}
	return out
}
