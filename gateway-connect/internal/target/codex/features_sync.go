// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package codex

import (
	"context"
	"op-ai-gateway-connect/internal/fsx"
	"op-ai-gateway-connect/internal/jsonobj"
	"op-ai-gateway-connect/internal/target"
	"op-ai-gateway-connect/internal/targetutil"
	"os"
	"path/filepath"
	"strings"
)

const (
	msgFeaturesBlocked = "Profil oder verwaltete Vorgaben überschreiben den Provider; der Header wurde nicht geschrieben."
	msgFeaturesOlder   = "Das Gateway bietet keine Codex-Funktionen an (/codex/features nicht vorhanden)."
	msgHeadersNotTable = "Der Header konnte nicht gesetzt werden: http_headers des Providers ist keine Tabelle und bleibt unverändert."
)

// SyncFeatures asks the gateway what the calling token gets in Codex
// (GET /codex/features, with the stored provider's credentials, so no token
// is needed) and brings the provider in config.toml in line: the actor
// header is set with image generation and removed without, and
// supports_standalone_web_search is set with web search and removed without. Only config.toml
// changes, and only when the provider differs. Unlike setup it fails when
// the endpoint cannot be asked, because syncing is its only purpose.
func (cx) SyncFeatures(ctx context.Context, env target.Env, o target.Options) (res target.Result, err error) {
	binary, err := locate(ctx, env, o)
	if err != nil {
		return target.Result{}, err
	}
	home := codexHome(env, o)
	out, err := syncFeatures(ctx, binary, home, o.Extra["provider"], env, o)
	if err != nil {
		warnLeftover(env, out.leftover)
		return target.Result{}, withCLIHint(ctx, finalErr(err, ""), binary)
	}
	lines := out.lines
	if out.applied.Changed != nil && !o.DryRun {
		lines = append(lines, msgRestart)
	}
	return target.Result{
		Changed: out.applied.Changed, BackupDir: out.applied.BackupDir,
		Warnings: out.leftover, Message: strings.Join(lines, "\n"),
	}, nil
}

type featuresOutcome struct {
	applied  fsx.ApplyResult
	lines    []string
	leftover []string
}

func syncFeatures(ctx context.Context, binary, home, explicit string, env target.Env, o target.Options) (out featuresOutcome, err error) {
	if fi, err := os.Stat(home); err != nil || !fi.IsDir() {
		return featuresOutcome{}, targetutil.Fail(msgNoHome)
	}
	fallback, err := savedGatewayProvider(home, explicit)
	if err != nil {
		return featuresOutcome{}, err
	}
	configSnap, err := targetutil.Snapshot(filepath.Join(home, configFile))
	if err != nil {
		return featuresOutcome{}, err
	}
	st, cleanup, err := newStage("codex-gateway-features-")
	if err != nil {
		return featuresOutcome{}, err
	}
	defer closeStage(cleanup, &out.leftover)
	if err := st.copyConfig(configSnap); err != nil {
		return featuresOutcome{}, err
	}
	bundled, err := BundledCatalog(ctx, binary, st.env)
	if err != nil {
		return featuresOutcome{}, err
	}
	read, err := st.readWithBootstrap(ctx, binary, bundled, "models.json", true)
	if err != nil {
		return featuresOutcome{}, err
	}
	providerID, provider, err := updateProvider(table(read.state, "config"), explicit, fallback)
	if err != nil {
		return featuresOutcome{}, err
	}
	features, err := FetchFeatures(ctx, plain(provider).(map[string]any), o.Timeout)
	if err != nil {
		return featuresOutcome{}, err
	}
	// Codex reports every unset optional provider table as null; drop those
	// first (as setup does), so an absent http_headers is not taken for a
	// value that is not a table and no null is written back.
	current := copyProviderOptions(provider)
	desired := jsonobj.DeepCopy(current).(*jsonobj.Object)
	withActorHeader(desired, features.ImageGeneration)
	withStandaloneSearch(desired, features.WebSearch)
	out.lines = featureLines(features, desired, current)
	if jsonobj.Equal(desired, current) {
		return out, nil
	}
	verification, err := st.writeConfig(ctx, binary, read.bootstrap, read.state, []edit{{"model_providers." + providerID, desired}})
	if err != nil {
		return featuresOutcome{}, err
	}
	if !providerVerified(verification, providerID, desired) {
		return featuresOutcome{}, targetutil.Fail(msgFeaturesBlocked)
	}
	data, err := os.ReadFile(st.path(configFile))
	if err != nil {
		return featuresOutcome{}, err
	}
	out.applied, err = install(home, []fsx.Change{{Expected: configSnap, Data: data}}, o.DryRun, env.Now)
	return out, err
}

// featureLines is the German report: what the header and the search flag do
// now, what the gateway answered, and whether the header could be set at all.
func featureLines(f Features, desired, current *jsonobj.Object) []string {
	imageState, searchState := "ausgeschaltet", "ausgeschaltet"
	if f.ImageGeneration {
		imageState = "eingeschaltet"
	}
	if f.WebSearch {
		searchState = "eingeschaltet"
	}
	imageSame := hasActorHeader(desired) == hasActorHeader(current)
	// A stale "false" left by an earlier run counts as a change: it is removed.
	searchSame := field(desired, standaloneSearchKey) == field(current, standaloneSearchKey)
	var lines []string
	switch {
	case f.ImageGeneration && !hasActorHeader(desired):
		lines = append(lines, msgHeadersNotTable)
		if !searchSame {
			lines = append(lines, searchLine(f.WebSearch))
		}
	case imageSame && searchSame:
		lines = append(lines, "Bereits aktuell: Bildgenerierung in Codex ist "+imageState+", Websuche in Codex ist "+searchState+".")
	default:
		// One part changed; the other is still reported, as unchanged.
		if imageSame {
			lines = append(lines, "Bildgenerierung in Codex: "+imageState+" (unverändert).")
		} else {
			lines = append(lines, imageLine(f.ImageGeneration))
		}
		if searchSame {
			lines = append(lines, "Websuche in Codex: "+searchState+" (unverändert).")
		} else {
			lines = append(lines, searchLine(f.WebSearch))
		}
	}
	if !f.Answered {
		return append(lines, msgFeaturesOlder)
	}
	return lines
}

func imageLine(on bool) string {
	if on {
		return "Bildgenerierung in Codex: eingeschaltet (Header gesetzt)."
	}
	return "Bildgenerierung in Codex: ausgeschaltet (Header entfernt)."
}

func searchLine(on bool) string {
	if on {
		return "Websuche in Codex: eingeschaltet (" + standaloneSearchKey + " gesetzt)."
	}
	return "Websuche in Codex: ausgeschaltet (" + standaloneSearchKey + " entfernt)."
}

func hasActorHeader(provider *jsonobj.Object) bool {
	for _, name := range table(provider, "http_headers").Keys() {
		if strings.EqualFold(name, actorHeader) {
			return true
		}
	}
	return false
}
