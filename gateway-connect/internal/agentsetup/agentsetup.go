// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

// Package agentsetup prepares the Codex agent's $CODEX_HOME before codex-acp
// starts: it installs a model catalog listing the gateway's models and sets
// the provider keys that make Codex offer image generation and web search
// when the gateway grants them to the run token.
package agentsetup

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"op-ai-gateway-connect/internal/fsx"
	"op-ai-gateway-connect/internal/gatewayapi"
	"op-ai-gateway-connect/internal/gwurl"
	"op-ai-gateway-connect/internal/jsonobj"
	"op-ai-gateway-connect/internal/target/codex"
	"os"
	"path/filepath"
	"strings"
	"time"
)

const (
	// DefaultBudget bounds one whole run; the agent must not wait longer.
	DefaultBudget = 20 * time.Second

	catalogFile = "op-gateway-models.json"
	configFile  = "config.toml"
	providerKey = "model_providers.custom-gateway"
	// providerName is the display name given to the catalog's local models and
	// the name of the custom-gateway provider table (Codex requires one).
	providerName = "op-ai-gateway"
	tokenEnv     = "OP_RUN_TOKEN"
	// rpcTimeout caps one app-server request; the run's budget bounds the
	// sum.
	rpcTimeout = 15 * time.Second
	// binaryGlob is where the image installs the Codex binary bundled with
	// codex-acp.
	binaryGlob = "/usr/local/lib/node_modules/@agentclientprotocol/codex-acp/" +
		"node_modules/@openai/codex-linux-*/vendor/*/bin/codex"
)

// Config is one run's input.
type Config struct {
	GatewayURL, CodexHome, CodexBinary string
	// AllowHTTP permits a plain http gateway URL on a non-loopback host.
	AllowHTTP bool
	// Budget bounds the whole run (zero: DefaultBudget).
	Budget time.Duration
	// Stderr receives diagnostics; nil discards them. The token never goes
	// there.
	Stderr io.Writer
	// Transport replaces the default HTTP transport (nil keeps it); tests
	// use it for TLS trust and a custom dialer.
	Transport http.RoundTripper
}

// Summary is what a successful run installed.
type Summary struct {
	Models                     int
	ImageGeneration, WebSearch bool
}

// FeaturesError reports that the catalog was installed but the gateway's
// features could not be read, so the provider table stays as it was.
type FeaturesError struct{ Err error }

func (e *FeaturesError) Error() string { return e.Err.Error() }
func (e *FeaturesError) Unwrap() error { return e.Err }

// ConfigError reports that the catalog file was installed but config.toml
// could not be updated, so Codex does not use the new catalog yet.
type ConfigError struct{ Err error }

func (e *ConfigError) Error() string { return e.Err.Error() }
func (e *ConfigError) Unwrap() error { return e.Err }

// imageModel is never a catalog entry, so it does not count as a model.
const imageModel = "gpt-image-2"

func countModels(rows []gatewayapi.Row) int {
	n := 0
	for _, r := range rows {
		if r["id"] != imageModel {
			n++
		}
	}
	return n
}

// ConfigFromEnv reads the run's input from the environment.
func ConfigFromEnv(getenv func(string) string) (Config, error) {
	c := Config{
		GatewayURL:  getenv("OP_GATEWAY_URL"),
		CodexHome:   getenv("CODEX_HOME"),
		CodexBinary: getenv("CODEX_PATH"),
		AllowHTTP:   getenv("OP_CATALOG_ALLOW_HTTP") == "1",
		Budget:      DefaultBudget,
	}
	if c.GatewayURL == "" {
		return Config{}, errors.New("OP_GATEWAY_URL is not set")
	}
	if c.CodexHome == "" {
		home := getenv("HOME")
		if home == "" {
			return Config{}, errors.New("neither CODEX_HOME nor HOME is set")
		}
		c.CodexHome = filepath.Join(home, ".codex")
	}
	if c.CodexBinary == "" {
		matches, _ := filepath.Glob(binaryGlob)
		for _, m := range matches {
			if st, err := os.Stat(m); err == nil && !st.IsDir() {
				c.CodexBinary = m
				break
			}
		}
	}
	if c.CodexBinary == "" {
		return Config{}, errors.New("the Codex binary was not found (set CODEX_PATH)")
	}
	return c, nil
}

// Run fetches the gateway's models and features and installs them. A models
// error or an empty model list writes nothing. A features error installs the
// catalog only and returns a *FeaturesError.
func Run(ctx context.Context, c Config) (Summary, error) {
	budget := c.Budget
	if budget <= 0 {
		budget = DefaultBudget
	}
	ctx, cancel := context.WithTimeout(ctx, budget)
	defer cancel()

	base, err := gatewayBase(c)
	if err != nil {
		return Summary{}, err
	}
	provider := map[string]any{"base_url": base + "/v1", "env_key": tokenEnv}
	opts := codex.FetchOptions{Timeout: budget, AllowPlainHTTP: c.AllowHTTP, Transport: c.Transport}

	rows, err := codex.FetchModelsWith(ctx, provider, opts)
	if err != nil {
		return Summary{}, err
	}
	features, featuresErr := codex.FetchFeaturesWith(ctx, provider, opts)

	tmp, err := os.MkdirTemp("", "op-codex-setup-")
	if err != nil {
		return Summary{}, fmt.Errorf("temporary directory: %w", err)
	}
	defer func() { _ = os.RemoveAll(tmp) }()
	env := childEnv(tmp)

	catalogPath := filepath.Join(c.CodexHome, catalogFile)
	encoded, bootstrap, err := stageCatalog(ctx, c, rows, catalogPath, tmp, env)
	if err != nil {
		return Summary{}, err
	}

	if err := os.MkdirAll(c.CodexHome, 0o700); err != nil {
		return Summary{}, fmt.Errorf("creating CODEX_HOME: %w", err)
	}
	if err := fsx.WritePrivate(catalogPath, encoded); err != nil {
		return Summary{}, fmt.Errorf("installing the catalog: %w", err)
	}
	summary := Summary{Models: countModels(rows)}
	edits := []map[string]any{{"keyPath": "model_catalog_json", "value": catalogPath}}
	if featuresErr == nil {
		summary.ImageGeneration, summary.WebSearch = features.ImageGeneration, features.WebSearch
		edits = append(edits, map[string]any{"keyPath": providerKey, "value": providerTable(features)})
	}
	if err := writeConfig(ctx, c, bootstrap, edits); err != nil {
		return Summary{}, &ConfigError{Err: err}
	}
	if featuresErr != nil {
		return Summary{Models: countModels(rows)}, &FeaturesError{Err: featuresErr}
	}
	return summary, nil
}

// stageCatalog builds the catalog from the gateway rows, the bundled catalog
// and the previously installed one, validates it with the Codex binary in tmp,
// and writes the bundled catalog to tmp as the config bootstrap. It returns the
// encoded catalog and the bootstrap path; nothing is installed yet.
func stageCatalog(ctx context.Context, c Config, rows []gatewayapi.Row, catalogPath, tmp string, env []string) ([]byte, string, error) {
	bundled, err := codex.BundledCatalog(ctx, c.CodexBinary, env)
	if err != nil {
		return nil, "", err
	}
	previous := previousCatalog(catalogPath, c.Stderr)
	catalog, warnings, err := codex.BuildCatalogWithTexts(rows, bundled, previous, providerName, codex.EnglishCatalogTexts)
	if err != nil {
		return nil, "", err
	}
	for _, w := range warnings {
		logf(c.Stderr, "op-codex-setup: %s\n", w)
	}
	encoded, err := jsonobj.Encode(catalog)
	if err != nil {
		return nil, "", errors.New("the catalog could not be encoded")
	}
	candidate := filepath.Join(tmp, catalogFile)
	if err := fsx.WritePrivate(candidate, encoded); err != nil {
		return nil, "", fmt.Errorf("writing the catalog for validation: %w", err)
	}
	if err := codex.ValidateCatalog(ctx, c.CodexBinary, candidate, env); err != nil {
		return nil, "", err
	}
	bootstrap := filepath.Join(tmp, "bundled.json")
	bundledBytes, err := jsonobj.Encode(bundled)
	if err != nil {
		return nil, "", errors.New("the bundled catalog could not be encoded")
	}
	if err := fsx.WritePrivate(bootstrap, bundledBytes); err != nil {
		return nil, "", fmt.Errorf("writing the bundled catalog: %w", err)
	}
	return encoded, bootstrap, nil
}

// gatewayBase checks the gateway URL and the http rule before any request.
func gatewayBase(c Config) (string, error) {
	u, err := url.Parse(c.GatewayURL)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" || u.User != nil {
		return "", errors.New("OP_GATEWAY_URL must be an http(s) URL without credentials")
	}
	if u.Scheme == "http" && !c.AllowHTTP && !gwurl.IsLoopback(u.Hostname()) {
		return "", errors.New("plain http to a non-loopback gateway is refused; " +
			"enable catalog_allow_http in the agent template to allow it")
	}
	return strings.TrimRight(c.GatewayURL, "/"), nil
}

// providerTable is the only content of the custom-gateway provider this
// program owns. Codex rejects a model_providers table without a non-empty name
// (config/batchWrite fails with -32600 configValidationError), so the name is
// always written.
func providerTable(f codex.Features) map[string]any {
	t := map[string]any{"name": providerName}
	if f.ImageGeneration {
		t["http_headers"] = map[string]any{"x-openai-actor-authorization": "op-ai-gateway"}
	}
	if f.WebSearch {
		t["supports_standalone_web_search"] = true
	}
	return t
}

// childEnv is the environment of the Codex child processes: CODEX_HOME is
// home and the run token is not passed on.
func childEnv(home string) []string {
	env := make([]string, 0, len(os.Environ())+1)
	for _, kv := range os.Environ() {
		name, _, _ := strings.Cut(kv, "=")
		if name == "CODEX_HOME" || name == tokenEnv {
			continue
		}
		env = append(env, kv)
	}
	return append(env, "CODEX_HOME="+home)
}

// previousCatalog reads the catalog an earlier run installed; a missing or
// unreadable one counts as none.
func previousCatalog(path string, stderr io.Writer) *jsonobj.Object {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil
	}
	catalog, err := jsonobj.DecodeObject(data)
	if err != nil {
		logf(stderr, "op-codex-setup: ignoring the unreadable previous catalog\n")
		return nil
	}
	return catalog
}

// writeConfig applies edits to $CODEX_HOME/config.toml through Codex, so the
// TOML stays Codex's to format.
func writeConfig(ctx context.Context, c Config, bootstrap string, edits []map[string]any) error {
	path := filepath.Join(c.CodexHome, configFile)
	if _, err := os.Stat(path); errors.Is(err, os.ErrNotExist) {
		if err := fsx.WritePrivate(path, nil); err != nil {
			return fmt.Errorf("creating config.toml: %w", err)
		}
	}
	env := childEnv(c.CodexHome)
	state, err := codex.AppServerRequest(ctx, c.CodexBinary, bootstrap, "config/read",
		map[string]any{"includeLayers": true}, rpcTimeout, env)
	if err != nil {
		return err
	}
	list := make([]any, 0, len(edits))
	for _, e := range edits {
		e["mergeStrategy"] = "replace"
		list = append(list, e)
	}
	result, err := codex.AppServerRequest(ctx, c.CodexBinary, bootstrap, "config/batchWrite", map[string]any{
		"edits": list, "filePath": path, "expectedVersion": userVersion(state),
	}, rpcTimeout, env)
	if err != nil {
		return err
	}
	if result["status"] != "ok" && !overriddenByBootstrap(result, bootstrap) {
		return errors.New("the Codex app-server did not accept the configuration edit")
	}
	return nil
}

// overriddenByBootstrap applies codex.BootstrapOverride to a decoded answer.
func overriddenByBootstrap(result map[string]any, bootstrap string) bool {
	meta, _ := result["overriddenMetadata"].(map[string]any)
	layer, _ := meta["overridingLayer"].(map[string]any)
	name, _ := layer["name"].(map[string]any)
	return codex.BootstrapOverride(result["status"], name["type"], meta["effectiveValue"], bootstrap)
}

// userVersion is the version of the main config.toml layer (nil: none).
func userVersion(state map[string]any) any {
	layers, _ := state["layers"].([]any)
	for _, l := range layers {
		layer, _ := l.(map[string]any)
		name, _ := layer["name"].(map[string]any)
		if name["type"] == "user" && name["profile"] == nil {
			return layer["version"]
		}
	}
	return nil
}

func logf(w io.Writer, format string, args ...any) {
	if w != nil {
		_, _ = fmt.Fprintf(w, format, args...)
	}
}
