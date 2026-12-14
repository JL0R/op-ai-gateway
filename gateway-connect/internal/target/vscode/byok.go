// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package vscode

import (
	"cmp"
	"context"
	"encoding/json"
	"op-ai-gateway-connect/internal/copilotcat"
	"op-ai-gateway-connect/internal/fsx"
	"op-ai-gateway-connect/internal/gatewayapi"
	"op-ai-gateway-connect/internal/gwurl"
	"op-ai-gateway-connect/internal/jsonobj"
	"op-ai-gateway-connect/internal/target"
	"op-ai-gateway-connect/internal/targetutil"
	"op-ai-gateway-connect/internal/vscodecfg"
	"slices"
	"strings"
)

// The Custom Endpoint group gateway-connect manages in
// chatLanguageModels.json; VS Code names its models customendpoint/<id>.
const (
	groupName   = "OP AI Gateway"
	groupVendor = "customendpoint"

	// maxOutput is declared for every model: /v1/models publishes no
	// output limit, and VS Code requires one.
	maxOutput = 16384

	msgGroupsShape = "chatLanguageModels.json ist keine gültige JSONC-Liste; nichts geändert."
	msgGroupURLs   = "Die Modelle der Gruppe OP AI Gateway nennen verschiedene oder ungültige Gateway-Adressen; gateway-connect vscode setup erneut ausführen."
	// gateway-connect.json's auth_scheme chooses the header in neither mode:
	// in BYOK mode Copilot Chat picks it per model (VS Code reserves
	// Authorization, so no setting can add one), and the extension always
	// sends a bearer.
	msgSchemeBYOK      = "Die Einstellung x-api-key (auth_scheme) gilt für VS Code nicht: Copilot Chat wählt den Header selbst und sendet den Gateway-Token für ein Messages-Modell als „x-api-key“, für jedes andere als „Authorization: Bearer“."
	msgSchemeExtension = "Die Einstellung x-api-key (auth_scheme) gilt für VS Code nicht: die Erweiterung OP AI Gateway sendet den Gateway-Token immer als „Authorization: Bearer“."
	msgNotSetUp        = "VS Code hat keine Gruppe OP AI Gateway; zuerst gateway-connect vscode setup ausführen."
)

// wireAPI maps a wire to VS Code's apiType and the gateway path.
var wireAPI = map[string][2]string{
	copilotcat.WireMessages:        {"messages", "/v1/messages"},
	copilotcat.WireResponses:       {"responses", "/v1/responses"},
	copilotcat.WireChatCompletions: {"chat-completions", "/v1/chat/completions"},
}

// groupsDoc is chatLanguageModels.json: the decoded groups and the indexes
// of the gateway group (normally at most one).
type groupsDoc struct {
	snap   fsx.Snapshot
	groups []any
	ours   []int
}

// readGroups reads chatLanguageModels.json; a missing file has no groups.
func readGroups(path string) (groupsDoc, error) {
	snap, err := targetutil.Snapshot(path)
	if err != nil {
		return groupsDoc{}, err
	}
	elems, err := vscodecfg.Elements(snap.Data)
	if err != nil {
		return groupsDoc{}, targetutil.Fail(msgGroupsShape)
	}
	d := groupsDoc{snap: snap}
	for i, raw := range elems {
		v, err := jsonobj.Decode(raw)
		if err != nil {
			return groupsDoc{}, targetutil.Fail(msgGroupsShape)
		}
		d.groups = append(d.groups, v)
		if isGateway(v) {
			d.ours = append(d.ours, i)
		}
	}
	return d, nil
}

// isGateway reports whether v is the gateway group.
func isGateway(v any) bool {
	o, ok := v.(*jsonobj.Object)
	return ok && targetutil.Get(o, "name") == groupName && targetutil.Get(o, "vendor") == groupVendor
}

// gateway returns the gateway group, nil when absent.
func (d groupsDoc) gateway() *jsonobj.Object {
	if len(d.ours) == 0 {
		return nil
	}
	g, _ := d.groups[d.ours[0]].(*jsonobj.Object)
	return g
}

// withGroup returns the change that makes group the gateway group: the
// first one is replaced in place and any further one dropped, else group
// is appended. The user's groups and comments stay.
func (d groupsDoc) withGroup(group *jsonobj.Object) (fsx.Change, error) {
	if len(d.ours) == 1 && jsonobj.Equal(d.gateway(), group) {
		return keepFile(d.snap), nil
	}
	raw, err := encodeRaw(group)
	if err != nil {
		return fsx.Change{}, err
	}
	var data []byte
	if len(d.ours) == 0 {
		data, err = vscodecfg.EditElements(d.snap.Data, nil, nil, []any{raw})
	} else {
		data, err = vscodecfg.EditElements(d.snap.Data, map[int]any{d.ours[0]: raw}, d.ours[1:], nil)
	}
	return fsx.Change{Expected: d.snap, Data: data}, err
}

// withoutGroup returns the change that removes the gateway group.
func (d groupsDoc) withoutGroup() (fsx.Change, error) {
	if len(d.ours) == 0 {
		return keepFile(d.snap), nil
	}
	data, err := vscodecfg.EditElements(d.snap.Data, nil, d.ours, nil)
	return fsx.Change{Expected: d.snap, Data: data}, err
}

// keepFile is a change that leaves the file as it is.
func keepFile(snap fsx.Snapshot) fsx.Change {
	if !snap.Exists {
		return fsx.Change{Expected: snap, Remove: true}
	}
	return fsx.Change{Expected: snap, Data: snap.Data}
}

// encodeRaw encodes a JSON value for the JSONC editors.
func encodeRaw(v any) (json.RawMessage, error) {
	raw, err := jsonobj.Encode(v)
	return json.RawMessage(raw), err
}

// gatewayGroup returns base (the existing gateway group, nil for none)
// with the models replaced; every other key, VS Code's apiKey reference
// included, stays. gateway-connect never writes an apiKey.
func gatewayGroup(base *jsonobj.Object, root string, models []copilotcat.Model) *jsonobj.Object {
	g := &jsonobj.Object{}
	if base != nil {
		g, _ = jsonobj.DeepCopy(base).(*jsonobj.Object)
	} else {
		g.Set("name", groupName)
		g.Set("vendor", groupVendor)
	}
	entries := make([]any, len(models))
	for i, m := range models {
		entries[i] = modelEntry(root, m)
	}
	g.Set("models", entries)
	return g
}

func modelEntry(root string, m copilotcat.Model) *jsonobj.Object {
	api, ok := wireAPI[m.Wire]
	if !ok {
		api = wireAPI[copilotcat.WireChatCompletions]
	}
	e := &jsonobj.Object{}
	e.Set("id", m.ID)
	e.Set("name", m.Name)
	e.Set("url", root+api[1])
	e.Set("apiType", api[0])
	if m.Wire == copilotcat.WireResponses {
		// The gateway keeps no response state between requests.
		e.Set("statefulResponses", false)
	}
	if len(m.ReasoningLevels) > 0 {
		// VS Code shows an Effort Level picker with these levels and sends
		// the choice in the body shape of the model's wire: output_config.effort,
		// reasoning.effort or reasoning_effort. thinking (and the Messages
		// thinking budgets) stay unset: the effort needs none of them.
		ordered := effortLevels(m.ReasoningLevels, m.ReasoningDefault)
		levels := make([]any, len(ordered))
		for i, l := range ordered {
			levels[i] = l
		}
		e.Set("supportsReasoningEffort", levels)
		e.Set("reasoningEffortFormat", api[0])
	}
	e.Set("toolCalling", true)
	e.Set("vision", m.Vision)
	out := maxOutput
	if m.ContextLength > 0 {
		e.Set("maxInputTokens", m.ContextLength)
		out = min(out, m.ContextLength)
	}
	e.Set("maxOutputTokens", out)
	return e
}

// effortLevels orders a model's levels for VS Code's picker. VS Code sends a
// level on every request, the user's pick or else its own default: medium or
// high (by model family) when listed, otherwise the first level; a Custom
// Endpoint model cannot declare one. Unless both medium and high are listed,
// the gateway's default therefore goes first and, without one, off goes last,
// so the implicit pick never turns reasoning off.
func effortLevels(levels []string, def string) []string {
	out := slices.Clone(levels)
	if slices.Contains(out, "medium") && slices.Contains(out, "high") {
		return out
	}
	front := def
	if front == "" && len(out) > 1 && out[0] == "off" {
		return append(out[1:], "off")
	}
	if i := slices.Index(out, front); i > 0 {
		out = slices.Insert(slices.Delete(out, i, i+1), 0, front)
	}
	return out
}

// groupModels returns the model entries of a group.
func groupModels(group *jsonobj.Object) []any {
	l, _ := targetutil.Get(group, "models").([]any)
	return l
}

func modelCount(group *jsonobj.Object) int { return len(groupModels(group)) }

// hasAPIKey reports whether VS Code stored a key reference in the group.
func hasAPIKey(group *jsonobj.Object) bool {
	s, _ := targetutil.Get(group, "apiKey").(string)
	return s != ""
}

// groupRoot reads the gateway root back from the model URLs; they must all
// name the same gateway.
func groupRoot(group *jsonobj.Object) (string, error) {
	root := ""
	for _, m := range groupModels(group) {
		o, _ := m.(*jsonobj.Object)
		if o == nil {
			return "", targetutil.Fail(msgGroupURLs)
		}
		url, _ := targetutil.Get(o, "url").(string)
		r, ok := "", false
		for _, api := range wireAPI {
			if targetutil.Get(o, "apiType") == api[0] {
				r, ok = strings.CutSuffix(url, api[1])
			}
		}
		if !ok || root != "" && r != root {
			return "", targetutil.Fail(msgGroupURLs)
		}
		root = r
	}
	if root == "" {
		return "", targetutil.Fail(msgGroupURLs)
	}
	if _, err := gwurl.ClaudeRoot(root); err != nil {
		return "", targetutil.Fail(msgGroupURLs)
	}
	return root, nil
}

// localState is everything setup, update and switch read before they
// change anything.
type localState struct {
	p         paths
	groups    groupsDoc
	settings  settingsDoc
	stateSnap fsx.Snapshot
	saved     switchState
	handoff   fsx.Snapshot
}

// on reports whether the gateway is on: in Extension mode as recorded, in
// BYOK mode while chatLanguageModels.json holds the gateway group.
func (l localState) on() bool {
	if l.saved.mode == modeExtension {
		return l.saved.active
	}
	return l.groups.gateway() != nil
}

func loadLocal(env target.Env, o target.Options, setup bool) (localState, error) {
	var l localState
	var err error
	if setup {
		l.p, err = locateForSetup(env, o)
	} else {
		l.p, err = locate(env, o)
	}
	if err != nil {
		return l, err
	}
	if l.groups, err = readGroups(l.p.groups); err != nil {
		return l, err
	}
	if l.settings, err = readSettings(l.p.settings); err != nil {
		return l, err
	}
	if l.stateSnap, l.saved, err = loadState(l.p.state); err != nil {
		return l, err
	}
	if l.handoff, err = targetutil.Snapshot(l.p.handoff); err != nil {
		return l, err
	}
	if group := l.groups.gateway(); group != nil && !l.stateSnap.Exists {
		// The state file is gone while the gateway is on: the keys that
		// still hold what gateway-connect sets for this group are its own
		// (their earlier values are unknown, so off removes them).
		l.saved = switchState{mode: modeBYOK, settings: ownedEntries(l.settings, group)}
	}
	return l, nil
}

// ownedEntries are the entries of the managed keys that hold what
// gateway-connect sets for the models of group. The Copilot keys' values
// are generic, so with the state file missing they are claimed as the
// gateway's own too.
func ownedEntries(settings settingsDoc, group *jsonobj.Object) map[string]entry {
	var models []copilotcat.Model
	for _, m := range groupModels(group) {
		if o, ok := m.(*jsonobj.Object); ok {
			if id, _ := targetutil.Get(o, "id").(string); id != "" {
				models = append(models, copilotcat.Model{ID: id})
			}
		}
	}
	if len(models) == 0 {
		return nil
	}
	out := map[string]entry{}
	for key, v := range gatewaySettings(models, groupVendor) {
		if cur, ok := settings.value(key); ok && jsonobj.Equal(cur, v) {
			out[key] = entry{gateway: v}
		}
	}
	return out
}

// fetchModels lists the gateway's chat models with the typed token.
func fetchModels(ctx context.Context, root, token string, o target.Options) ([]copilotcat.Model, []string, error) {
	models, warnings, err := copilotcat.Fetch(ctx, gatewayapi.New(token, gatewayapi.Bearer, o.Timeout), root)
	if err == nil && len(models) == 0 {
		err = targetutil.Fail(msgNoModels)
	}
	return models, warnings, err
}

// Setup connects VS Code in the mode --mode names, switching from the
// other mode when that one is set up, and records the mode. The token
// lists the models (both modes) and, in Extension mode, downloads the
// extension and is handed to it. The gateway is on afterwards.
func (vscode) Setup(ctx context.Context, env target.Env, c target.Connection, o target.Options) (target.Result, error) {
	res, err := setup(ctx, env, c, o)
	return res, targetutil.Translate(err, msgFailed, msgFailed)
}

func setup(ctx context.Context, env target.Env, c target.Connection, o target.Options) (target.Result, error) {
	mode, err := setupMode(o)
	if err != nil {
		return target.Result{}, err
	}
	root, err := gwurl.ClaudeRoot(c.Root)
	if err != nil {
		return target.Result{}, err
	}
	l, err := loadLocal(env, o, true)
	if err != nil {
		return target.Result{}, err
	}
	if mode == modeExtension && l.p.cli == "" {
		return target.Result{}, targetutil.Fail(msgNoCLISetup)
	}
	if !validToken(c.Token) {
		return target.Result{}, targetutil.Fail(msgBadToken)
	}
	models, warnings, err := fetchModels(ctx, root, c.Token, o)
	if err != nil {
		return target.Result{}, err
	}
	var res target.Result
	if mode == modeExtension {
		res, err = setupExtension(ctx, env, o, l, root, c.Token, models)
	} else {
		res, err = setupBYOK(ctx, env, o, l, root, models)
	}
	if err != nil {
		return target.Result{}, err
	}
	res.Warnings = append(warnings, res.Warnings...)
	if c.Scheme != "" && c.Scheme != gatewayapi.Bearer {
		if mode == modeExtension {
			res.Warnings = append(res.Warnings, msgSchemeExtension)
		} else {
			res.Warnings = append(res.Warnings, msgSchemeBYOK)
		}
	}
	return res, nil
}

// setupBYOK writes the gateway group and the managed settings. Coming from
// Extension mode it first uninstalls the extension and deletes an
// unconsumed handoff file; the group that switch stored comes back with
// VS Code's apiKey reference.
func setupBYOK(ctx context.Context, env target.Env, o target.Options, l localState, root string, models []copilotcat.Model) (target.Result, error) {
	var extra []fsx.Change
	step := ""
	if l.saved.mode == modeExtension {
		removed, err := leaveExtension(ctx, l, o.DryRun)
		if err != nil {
			return target.Result{}, err
		}
		if removed {
			step = stepUninstalled
		}
		extra = append(extra, removeHandoff(l.handoff))
	}
	// The group off (or the switch to Extension mode) stored still carries
	// VS Code's apiKey reference.
	base := cmp.Or(l.groups.gateway(), l.saved.group)
	group := gatewayGroup(base, root, models)
	edit := l.settings.edit()
	entries := takeOver(edit, l.saved.settings, gatewaySettings(models, groupVendor), l.on())
	// Setup turns the gateway on: the group lives in the file again.
	state := switchState{mode: modeBYOK, settings: entries}
	groups, err := l.groups.withGroup(group)
	if err != nil {
		return target.Result{}, err
	}
	res, err := apply(env, o, l, writeSet{prefix: prefixSetup, changed: msgChanged, state: state, edit: edit, groups: groups, extra: extra})
	if err != nil {
		return target.Result{}, afterCLI(err, step, msgFailed)
	}
	if o.DryRun {
		return res, nil
	}
	// A key VS Code holds for another gateway must be entered again.
	newKey := false
	if base != nil {
		oldRoot, _ := groupRoot(base)
		newKey = oldRoot != root
	}
	res.Message = msgRestart + "\n" + oneTimeSteps(group, newKey) + "\n" + msgByokGhostText
	return res, nil
}

// oneTimeSteps is what the user does once in VS Code: sign out of GitHub
// Copilot and, while the group has no key or newKey is set, enter the
// token.
func oneTimeSteps(group *jsonobj.Object, newKey bool) string {
	if hasAPIKey(group) && !newKey {
		return "Einmalig in VS Code: " + msgSignOut
	}
	return "Einmalig in VS Code:\n  1. " + msgSignOut + "\n  2. " + msgEnterToken
}

// Update has nothing to do in Extension mode: the extension updates its
// model list and itself. In BYOK mode it needs the token, which VS Code
// keeps to itself; the CLI runs it through NeedsToken and RunWithToken, so
// a direct call fails on the missing token.
func (vscode) Update(ctx context.Context, env target.Env, o target.Options) (target.Result, error) {
	return vscode{}.RunWithToken(ctx, env, target.ActionUpdate, "", o)
}

// RunWithToken runs on or update with the typed token. On installs the
// extension again in Extension mode (see switchExtension). Update
// refreshes the BYOK model list: the gateway group in
// chatLanguageModels.json (its apiKey reference stays) and the utility
// models that still hold what gateway-connect set, or, while the gateway
// is off, the stored group in the switch state only.
func (vscode) RunWithToken(ctx context.Context, env target.Env, a target.Action, token string, o target.Options) (target.Result, error) {
	if a == target.ActionOn {
		res, err := switchMode(ctx, env, true, token, o)
		return res, targetutil.Translate(err, msgSwitchFailed, msgSwitchFailed)
	}
	res, err := update(ctx, env, token, o)
	return res, targetutil.Translate(err, msgFailed, msgFailed)
}

// loadUpdate reads the local state for an update and, in BYOK mode, checks
// there is a gateway group to refresh.
func loadUpdate(env target.Env, o target.Options) (localState, error) {
	l, err := loadLocal(env, o, false)
	if err == nil && l.saved.mode != modeExtension && l.groups.gateway() == nil && l.saved.group == nil {
		err = targetutil.Fail(msgNotSetUp)
	}
	return l, err
}

func update(ctx context.Context, env target.Env, token string, o target.Options) (target.Result, error) {
	if err := rejectModeFlag(o); err != nil {
		return target.Result{}, err
	}
	l, err := loadUpdate(env, o)
	if err != nil {
		return target.Result{}, err
	}
	if l.saved.mode == modeExtension {
		return updateExtension(env, o, l)
	}
	if !validToken(token) {
		return target.Result{}, targetutil.Fail(msgBadToken)
	}
	current := l.groups.gateway()
	stored := current == nil
	if stored {
		current = l.saved.group
	}
	root, err := groupRoot(current)
	if err != nil {
		return target.Result{}, err
	}
	models, warnings, err := fetchModels(ctx, root, token, o)
	if err != nil {
		return target.Result{}, err
	}
	group := gatewayGroup(current, root, models)
	state := l.saved
	if state.mode == "" {
		state.mode = modeBYOK
	}
	edit := l.settings.edit()
	groups := keepFile(l.groups.snap)
	if stored {
		state.group = group
		state.settings = retarget(state.settings, gatewaySettings(models, groupVendor))
	} else {
		state.settings = follow(edit, state.settings, gatewaySettings(models, groupVendor))
		// The group is in the file; a copy left from an earlier off is stale.
		state.group = nil
		if groups, err = l.groups.withGroup(group); err != nil {
			return target.Result{}, err
		}
	}
	res, err := apply(env, o, l, writeSet{prefix: prefixUpdate, changed: msgChanged, state: state, edit: edit, groups: groups})
	if err != nil {
		return target.Result{}, err
	}
	res.Warnings = append(warnings, res.Warnings...)
	switch {
	case o.DryRun:
	case len(res.Changed) > 0 && stored:
		res.Message = msgStoredUpdated
	case len(res.Changed) > 0:
		res.Message = msgUpdated
	default:
		res.Message = msgCurrent
	}
	return res, nil
}
