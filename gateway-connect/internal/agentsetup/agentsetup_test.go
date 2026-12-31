// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package agentsetup

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

var fakeBinary string

func TestMain(m *testing.M) {
	os.Exit(run(m))
}

func run(m *testing.M) int {
	dir, err := os.MkdirTemp("", "fakecodex-")
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	defer os.RemoveAll(dir)
	fakeBinary = filepath.Join(dir, "codex")
	if runtime.GOOS == "windows" {
		fakeBinary += ".exe"
	}
	build := exec.Command("go", "build", "-o", fakeBinary, "../target/codex/testdata/fakecodex")
	build.Env = append(os.Environ(), "CGO_ENABLED=0")
	if out, err := build.CombinedOutput(); err != nil {
		fmt.Fprintf(os.Stderr, "build fakecodex: %v\n%s", err, out)
		return 1
	}
	return m.Run()
}

const runToken = "run-token-secret-value"

// gateway answers /v1/models and /v1/codex/features and counts requests.
type gateway struct {
	*httptest.Server
	requests atomic.Int32
	status   int
	models   string
	features string
	hang     chan struct{}
}

func handler(g *gateway) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		g.requests.Add(1)
		if g.hang != nil {
			select {
			case <-g.hang:
			case <-r.Context().Done():
			}
			return
		}
		if g.status != 0 {
			http.Error(w, "boom", g.status)
			return
		}
		if r.Header.Get("Authorization") != "Bearer "+runToken {
			http.Error(w, "no", http.StatusUnauthorized)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/v1/models":
			_, _ = w.Write([]byte(g.models))
		case "/v1/codex/features":
			if g.features == "" {
				http.Error(w, "boom", http.StatusInternalServerError)
				return
			}
			_, _ = w.Write([]byte(g.features))
		default:
			http.NotFound(w, r)
		}
	})
}

func newGateway(t *testing.T, features string) *gateway {
	t.Helper()
	g := &gateway{models: `{"data":[{"id":"local-qwen"}]}`, features: features}
	g.Server = httptest.NewServer(handler(g))
	t.Cleanup(g.Close)
	return g
}

func setup(t *testing.T, g *gateway) (Config, *bytes.Buffer) {
	t.Helper()
	t.Setenv("FAKECODEX_MODE", "config")
	t.Setenv("OP_RUN_TOKEN", runToken)
	var stderr bytes.Buffer
	return Config{
		GatewayURL: g.URL, CodexHome: filepath.Join(t.TempDir(), "codex"), CodexBinary: fakeBinary,
		Budget: 20 * time.Second, Stderr: &stderr,
	}, &stderr
}

func writeFile(t *testing.T, path, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
}

func readConfig(t *testing.T, home string) map[string]any {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(home, "config.toml"))
	if err != nil {
		t.Fatal(err)
	}
	var cfg map[string]any
	if err := json.Unmarshal(data, &cfg); err != nil {
		t.Fatal(err)
	}
	return cfg
}

func provider(t *testing.T, home string) map[string]any {
	t.Helper()
	providers, _ := readConfig(t, home)["model_providers"].(map[string]any)
	p, _ := providers["custom-gateway"].(map[string]any)
	return p
}

const bothKeys = `{"model_providers":{"custom-gateway":{"name":"op-ai-gateway","http_headers":{"x-openai-actor-authorization":"op-ai-gateway"},` +
	`"supports_standalone_web_search":true}}}`

func TestRunInstallsCatalogAndFeatures(t *testing.T) {
	g := newGateway(t, `{"image_generation":true,"web_search":true}`)
	c, _ := setup(t, g)
	writeFile(t, filepath.Join(c.CodexHome, "config.toml"), "{}")

	got, err := Run(context.Background(), c)
	if err != nil {
		t.Fatal(err)
	}
	if want := (Summary{Models: 1, ImageGeneration: true, WebSearch: true}); got != want {
		t.Fatalf("summary %+v want %+v", got, want)
	}
	catalog := filepath.Join(c.CodexHome, "op-gateway-models.json")
	st, err := os.Stat(catalog)
	if err != nil {
		t.Fatal(err)
	}
	if runtime.GOOS != "windows" && st.Mode().Perm() != 0o600 {
		t.Errorf("catalog mode %v", st.Mode().Perm())
	}
	data, _ := os.ReadFile(catalog)
	if !strings.Contains(string(data), `"local-qwen"`) {
		t.Errorf("catalog lacks local-qwen: %.200s", data)
	}
	cfg := readConfig(t, c.CodexHome)
	if cfg["model_catalog_json"] != catalog {
		t.Errorf("model_catalog_json %v", cfg["model_catalog_json"])
	}
	want := map[string]any{
		"name":                           "op-ai-gateway",
		"http_headers":                   map[string]any{"x-openai-actor-authorization": "op-ai-gateway"},
		"supports_standalone_web_search": true,
	}
	if p := provider(t, c.CodexHome); !reflect.DeepEqual(p, want) {
		t.Errorf("provider %v want %v", p, want)
	}
}

func TestRunConfigWriteFailureIsTyped(t *testing.T) {
	g := newGateway(t, `{"image_generation":true,"web_search":true}`)
	c, _ := setup(t, g)
	t.Setenv("FAKECODEX_WRITE_ERROR", "1")
	writeFile(t, filepath.Join(c.CodexHome, "config.toml"), "{}")
	_, err := Run(context.Background(), c)
	var ce *ConfigError
	if !errors.As(err, &ce) {
		t.Fatalf("err %v", err)
	}
	if _, err := os.Stat(filepath.Join(c.CodexHome, "op-gateway-models.json")); err != nil {
		t.Errorf("catalog should be on disk: %v", err)
	}
}

// An okOverridden answer that is not the bootstrap flag winning (managed settings, say) is a
// refusal; the bootstrap-only one is accepted by every other test here. Each condition is tested
// on its own.
func TestRunForeignOverrideIsRefused(t *testing.T) {
	cases := []struct{ name, status, layer, value string }{
		{"no metadata", "okOverridden", "", ""},
		{"session flags, other value", "", "sessionFlags", "/elsewhere/catalog.json"},
		{"other layer, bootstrap value", "", "mdm", ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			g := newGateway(t, `{"image_generation":true,"web_search":true}`)
			c, _ := setup(t, g)
			if tc.status != "" {
				t.Setenv("FAKECODEX_WRITE_STATUS", tc.status)
			}
			t.Setenv("FAKECODEX_OVERRIDE_LAYER", tc.layer)
			t.Setenv("FAKECODEX_OVERRIDE_VALUE", tc.value)
			writeFile(t, filepath.Join(c.CodexHome, "config.toml"), "{}")
			_, err := Run(context.Background(), c)
			var ce *ConfigError
			if !errors.As(err, &ce) {
				t.Fatalf("err %v", err)
			}
		})
	}
}

func TestRunCountsOnlyCatalogModels(t *testing.T) {
	g := newGateway(t, `{}`)
	g.models = `{"data":[{"id":"local-qwen"},{"id":"gpt-image-2"}]}`
	c, _ := setup(t, g)
	got, err := Run(context.Background(), c)
	if err != nil || got.Models != 1 {
		t.Fatalf("got %+v, %v", got, err)
	}
}

func TestRunCreatesMissingConfig(t *testing.T) {
	g := newGateway(t, `{"image_generation":false,"web_search":true}`)
	c, _ := setup(t, g)
	if _, err := Run(context.Background(), c); err != nil {
		t.Fatal(err)
	}
	if p := provider(t, c.CodexHome); !reflect.DeepEqual(p, map[string]any{"name": "op-ai-gateway", "supports_standalone_web_search": true}) {
		t.Errorf("provider %v", p)
	}
}

func TestRunFeatureCombinations(t *testing.T) {
	header := map[string]any{"x-openai-actor-authorization": "op-ai-gateway"}
	cases := []struct {
		name          string
		image, search bool
		want          map[string]any
	}{
		{"both", true, true, map[string]any{"name": "op-ai-gateway", "http_headers": header, "supports_standalone_web_search": true}},
		{"image only", true, false, map[string]any{"name": "op-ai-gateway", "http_headers": header}},
		{"search only", false, true, map[string]any{"name": "op-ai-gateway", "supports_standalone_web_search": true}},
		{"neither", false, false, map[string]any{"name": "op-ai-gateway"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			g := newGateway(t, fmt.Sprintf(`{"image_generation":%t,"web_search":%t}`, tc.image, tc.search))
			c, _ := setup(t, g)
			writeFile(t, filepath.Join(c.CodexHome, "config.toml"), bothKeys)
			got, err := Run(context.Background(), c)
			if err != nil {
				t.Fatal(err)
			}
			if got.ImageGeneration != tc.image || got.WebSearch != tc.search {
				t.Errorf("summary %+v", got)
			}
			if p := provider(t, c.CodexHome); !reflect.DeepEqual(p, tc.want) {
				t.Errorf("provider %v want %v", p, tc.want)
			}
		})
	}
}

func TestRunFeaturesUnansweredCountsAsOff(t *testing.T) {
	g := newGateway(t, `{"image_generation":true}`)
	g.Server.Config.Handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/v1/codex/features" {
			http.NotFound(w, r)
			return
		}
		handler(g).ServeHTTP(w, r)
	})
	c, _ := setup(t, g)
	writeFile(t, filepath.Join(c.CodexHome, "config.toml"), bothKeys)
	got, err := Run(context.Background(), c)
	if err != nil || got.ImageGeneration || got.WebSearch {
		t.Fatalf("got %+v, %v", got, err)
	}
	if p := provider(t, c.CodexHome); !reflect.DeepEqual(p, map[string]any{"name": "op-ai-gateway"}) {
		t.Errorf("provider %v", p)
	}
}

func TestRunFeaturesErrorInstallsCatalogOnly(t *testing.T) {
	g := newGateway(t, "") // /codex/features answers 500
	c, _ := setup(t, g)
	writeFile(t, filepath.Join(c.CodexHome, "config.toml"), bothKeys)
	got, err := Run(context.Background(), c)
	var fe *FeaturesError
	if !errors.As(err, &fe) {
		t.Fatalf("err %v", err)
	}
	if got.Models != 1 {
		t.Errorf("summary %+v", got)
	}
	catalog := filepath.Join(c.CodexHome, "op-gateway-models.json")
	if _, err := os.Stat(catalog); err != nil {
		t.Fatal(err)
	}
	cfg := readConfig(t, c.CodexHome)
	if cfg["model_catalog_json"] != catalog {
		t.Errorf("model_catalog_json %v", cfg["model_catalog_json"])
	}
	var before map[string]any
	_ = json.Unmarshal([]byte(bothKeys), &before)
	if !reflect.DeepEqual(cfg["model_providers"], before["model_providers"]) {
		t.Errorf("provider changed: %v", cfg["model_providers"])
	}
}

func TestRunFetchFailureKeepsFiles(t *testing.T) {
	g := newGateway(t, `{"image_generation":true,"web_search":true}`)
	g.status = http.StatusInternalServerError
	c, _ := setup(t, g)
	catalog := filepath.Join(c.CodexHome, "op-gateway-models.json")
	config := filepath.Join(c.CodexHome, "config.toml")
	writeFile(t, catalog, `{"models":[{"slug":"old"}]}`)
	writeFile(t, config, bothKeys)

	if _, err := Run(context.Background(), c); err == nil {
		t.Fatal("expected an error")
	}
	for path, want := range map[string]string{catalog: `{"models":[{"slug":"old"}]}`, config: bothKeys} {
		if got, _ := os.ReadFile(path); string(got) != want {
			t.Errorf("%s changed: %s", filepath.Base(path), got)
		}
	}
}

func TestRunEmptyModelListWritesNothing(t *testing.T) {
	g := newGateway(t, `{"image_generation":true,"web_search":true}`)
	g.models = `{"data":[]}`
	c, _ := setup(t, g)
	if _, err := Run(context.Background(), c); err == nil {
		t.Fatal("expected an error")
	}
	if entries, _ := os.ReadDir(c.CodexHome); len(entries) != 0 {
		t.Errorf("files written: %v", entries)
	}
}

func TestRunHonoursBudget(t *testing.T) {
	g := newGateway(t, `{}`)
	g.hang = make(chan struct{})
	t.Cleanup(func() { close(g.hang) })
	c, _ := setup(t, g)
	c.Budget = 300 * time.Millisecond

	start := time.Now()
	_, err := Run(context.Background(), c)
	if err == nil {
		t.Fatal("expected an error")
	}
	if elapsed := time.Since(start); elapsed > c.Budget+2*time.Second {
		t.Errorf("took %v", elapsed)
	}
}

func TestRunHTTPRule(t *testing.T) {
	features := `{"image_generation":false,"web_search":false}`
	t.Run("https over TLS", func(t *testing.T) {
		g := &gateway{models: `{"data":[{"id":"local-qwen"}]}`, features: features}
		g.Server = httptest.NewTLSServer(handler(g))
		t.Cleanup(g.Close)
		c, _ := setup(t, g)
		c.Transport = g.Client().Transport
		if got, err := Run(context.Background(), c); err != nil || got.Models != 1 {
			t.Fatalf("got %+v, %v", got, err)
		}
	})
	t.Run("loopback http", func(t *testing.T) {
		g := newGateway(t, features)
		c, _ := setup(t, g)
		if got, err := Run(context.Background(), c); err != nil || got.Models != 1 {
			t.Fatalf("got %+v, %v", got, err)
		}
	})
	dialer := func(g *gateway) http.RoundTripper {
		return &http.Transport{DialContext: func(ctx context.Context, network, _ string) (net.Conn, error) {
			return (&net.Dialer{}).DialContext(ctx, network, g.Listener.Addr().String())
		}}
	}
	t.Run("other host refused without AllowHTTP", func(t *testing.T) {
		g := newGateway(t, features)
		c, _ := setup(t, g)
		c.GatewayURL, c.Transport = "http://gw.example", dialer(g)
		_, err := Run(context.Background(), c)
		if err == nil || !strings.Contains(err.Error(), "catalog_allow_http") {
			t.Fatalf("err %v", err)
		}
		if n := g.requests.Load(); n != 0 {
			t.Errorf("%d requests sent", n)
		}
	})
	t.Run("other host allowed with AllowHTTP", func(t *testing.T) {
		g := newGateway(t, features)
		c, _ := setup(t, g)
		c.GatewayURL, c.Transport, c.AllowHTTP = "http://gw.example", dialer(g), true
		if got, err := Run(context.Background(), c); err != nil || got.Models != 1 {
			t.Fatalf("got %+v, %v", got, err)
		}
	})
}

func TestRunNeverLeaksToken(t *testing.T) {
	g := newGateway(t, `{"image_generation":true,"web_search":true}`)
	c, stderr := setup(t, g)
	if _, err := Run(context.Background(), c); err != nil {
		t.Fatal(err)
	}
	// A failing run too: its message must not carry the token either.
	g.status = http.StatusInternalServerError
	_, err := Run(context.Background(), c)
	if err == nil {
		t.Fatal("expected an error")
	}
	var leaks []string
	collect := func(name, s string) {
		if strings.Contains(s, runToken) {
			leaks = append(leaks, name)
		}
	}
	collect("stderr", stderr.String())
	collect("error", err.Error())
	_ = filepath.WalkDir(c.CodexHome, func(p string, d os.DirEntry, _ error) error {
		if d != nil && !d.IsDir() {
			data, _ := os.ReadFile(p)
			collect(d.Name(), string(data))
		}
		return nil
	})
	if len(leaks) > 0 {
		t.Errorf("token leaked into %v", leaks)
	}
}

func TestConfigFromEnv(t *testing.T) {
	env := map[string]string{"OP_GATEWAY_URL": "https://gw", "CODEX_PATH": "/x/codex", "HOME": "/home/u", "OP_CATALOG_ALLOW_HTTP": "1"}
	c, err := ConfigFromEnv(func(k string) string { return env[k] })
	if err != nil {
		t.Fatal(err)
	}
	want := Config{
		GatewayURL: "https://gw", CodexHome: filepath.Join("/home/u", ".codex"), CodexBinary: "/x/codex",
		AllowHTTP: true, Budget: 20 * time.Second,
	}
	if c != want {
		t.Errorf("got %+v want %+v", c, want)
	}
	delete(env, "OP_GATEWAY_URL")
	if _, err := ConfigFromEnv(func(k string) string { return env[k] }); err == nil {
		t.Error("missing OP_GATEWAY_URL must fail")
	}
}

func TestConfigFromEnvRules(t *testing.T) {
	get := func(env map[string]string) func(string) string { return func(k string) string { return env[k] } }
	base := func() map[string]string {
		return map[string]string{"OP_GATEWAY_URL": "https://gw", "CODEX_PATH": "/x/codex", "HOME": "/home/u"}
	}
	t.Run("CODEX_PATH wins", func(t *testing.T) {
		c, err := ConfigFromEnv(get(base()))
		if err != nil || c.CodexBinary != "/x/codex" {
			t.Fatalf("%+v %v", c, err)
		}
	})
	t.Run("gateway url required", func(t *testing.T) {
		env := base()
		delete(env, "OP_GATEWAY_URL")
		if _, err := ConfigFromEnv(get(env)); err == nil {
			t.Fatal("expected an error")
		}
	})
	t.Run("CODEX_HOME default and override", func(t *testing.T) {
		c, _ := ConfigFromEnv(get(base()))
		if c.CodexHome != filepath.Join("/home/u", ".codex") {
			t.Errorf("home %q", c.CodexHome)
		}
		env := base()
		env["CODEX_HOME"] = "/custom"
		if c, _ = ConfigFromEnv(get(env)); c.CodexHome != "/custom" {
			t.Errorf("home %q", c.CodexHome)
		}
	})
	t.Run("allow http only for 1", func(t *testing.T) {
		for v, want := range map[string]bool{"1": true, "": false, "0": false, "true": false, "yes": false} {
			env := base()
			env["OP_CATALOG_ALLOW_HTTP"] = v
			if c, _ := ConfigFromEnv(get(env)); c.AllowHTTP != want {
				t.Errorf("%q -> %v", v, c.AllowHTTP)
			}
		}
	})
}
