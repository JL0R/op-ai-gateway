package wlrt

import (
	"bytes"
	"encoding/json"
	"fmt"
	"log/slog"
	"op-ai-server-agent/internal/wlrt/docker"
	"strings"
	"testing"
)

const testDigest = "@sha256:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"

func TestImagePermitted(t *testing.T) {
	rows := []struct {
		name    string
		image   string
		allowed []string
		gateway bool
		ok      bool
		reason  string
	}{
		{"tag only", "ghcr.io/acme/tool:1.2", []string{"ghcr.io/acme/tool"}, false, false, "image_digest_required"},
		{"short digest", "ghcr.io/acme/tool@sha256:abc", []string{"ghcr.io/acme/tool"}, true, false, "image_digest_required"},
		{"empty", "", nil, true, false, "image_digest_required"},
		{"listed", "ghcr.io/acme/tool" + testDigest, []string{"ghcr.io/acme/tool"}, false, true, ""},
		{"listed with tag and digest", "ghcr.io/acme/tool:1.2" + testDigest, []string{"ghcr.io/acme/tool"}, false, true, ""},
		{"unlisted", "ghcr.io/other/tool" + testDigest, []string{"ghcr.io/acme/tool"}, false, false, "image_not_allowed"},
		{"empty list", "ghcr.io/acme/tool" + testDigest, nil, false, false, "image_not_allowed"},
		{"unlisted gateway", "ghcr.io/other/tool" + testDigest, nil, true, true, ""},
		{"library normalised", "nginx" + testDigest, []string{"docker.io/library/nginx"}, false, true, ""},
		{"docker.io normalised", "docker.io/acme/tool" + testDigest, []string{"acme/tool"}, false, true, ""},
		{"entry normalised", "docker.io/library/nginx" + testDigest, []string{"nginx"}, false, true, ""},
		{"entries trimmed, blanks ignored", "ghcr.io/acme/tool" + testDigest, []string{"", "  ", " ghcr.io/acme/tool "}, false, true, ""},
		{"blank entry matches nothing", "ghcr.io/acme/tool" + testDigest, []string{"  "}, false, false, "image_not_allowed"},
		{"foreign registry with library path", "evil.io/library/nginx" + testDigest, []string{"nginx"}, false, false, "image_not_allowed"},
		{"docker.io short vs library entry", "docker.io/nginx" + testDigest, []string{"docker.io/library/nginx"}, false, true, ""},
		{"uppercase hex digest", "nginx@sha256:" + strings.Repeat("A", 64), []string{"nginx"}, true, false, "image_digest_required"},
		{"63 hex digest", "nginx@sha256:" + strings.Repeat("a", 63), []string{"nginx"}, true, false, "image_digest_required"},
		{"65 hex digest", "nginx@sha256:" + strings.Repeat("a", 65), []string{"nginx"}, true, false, "image_digest_required"},
		{"host port repo tag digest", "host:5000/repo:tag" + testDigest, []string{"host:5000/repo"}, false, true, ""},
		{"surrounding whitespace", " nginx" + testDigest, []string{"nginx"}, true, false, "image_digest_required"},
		{"trailing newline", "nginx" + testDigest + "\n", []string{"nginx"}, true, false, "image_digest_required"},
		{"registry port is not a tag", "localhost:5000/tool" + testDigest, []string{"localhost:5000/tool"}, false, true, ""},
	}
	for _, r := range rows {
		t.Run(r.name, func(t *testing.T) {
			ok, reason := ImagePermitted(r.image, r.allowed, r.gateway)
			if ok != r.ok || reason != r.reason {
				t.Fatalf("got (%v, %q), want (%v, %q)", ok, reason, r.ok, r.reason)
			}
		})
	}
}

func spec() ContainerSpec {
	port, cpu := 8080, 1500
	return ContainerSpec{
		ID: "c1", Slug: "tool", Image: "ghcr.io/acme/tool" + testDigest,
		Port: &port, Args: []string{"serve"}, Env: map[string]string{"A": "1"},
		Secrets:  map[string]string{"TOKEN": "s3cr3t"},
		MemoryMB: 256, CPUMillis: &cpu, SpecHash: "h1",
	}
}

func TestBuildCreateConfigHardRefusals(t *testing.T) {
	cfg := BuildCreateConfig(spec(), "op-wl-c1", 0, nil)
	raw, err := json.Marshal(cfg)
	if err != nil {
		t.Fatal(err)
	}
	var m map[string]any
	if err := json.Unmarshal(raw, &m); err != nil {
		t.Fatal(err)
	}
	hc := m["HostConfig"].(map[string]any)
	for _, k := range []string{"Privileged", "CapAdd", "Devices", "DeviceRequests", "Binds", "Mounts", "PidMode", "IpcMode", "UTSMode", "Volumes", "Tmpfs"} {
		if _, ok := m[k]; ok {
			t.Errorf("top-level key %s present", k)
		}
		if _, ok := hc[k]; ok {
			t.Errorf("HostConfig key %s present", k)
		}
	}
	if cfg.HostConfig.NetworkMode != "op-wl-c1" {
		t.Errorf("NetworkMode = %q", cfg.HostConfig.NetworkMode)
	}
	if cfg.HostConfig.Memory != 256<<20 || cfg.HostConfig.MemorySwap != cfg.HostConfig.Memory {
		t.Errorf("memory %d swap %d", cfg.HostConfig.Memory, cfg.HostConfig.MemorySwap)
	}
	if cfg.HostConfig.NanoCPUs != 1_500_000_000 {
		t.Errorf("NanoCPUs = %d", cfg.HostConfig.NanoCPUs)
	}
	if cfg.HostConfig.PidsLimit != 512 {
		t.Errorf("PidsLimit = %d, want default 512", cfg.HostConfig.PidsLimit)
	}
	if got := cfg.HostConfig.SecurityOpt; len(got) != 1 || got[0] != "no-new-privileges" {
		t.Errorf("SecurityOpt = %v", got)
	}
	pb := cfg.HostConfig.PortBindings["8080/tcp"]
	if len(pb) != 1 || pb[0].HostIP != "127.0.0.1" || pb[0].HostPort != "" {
		t.Errorf("PortBindings = %+v", cfg.HostConfig.PortBindings)
	}
	if _, ok := cfg.ExposedPorts["8080/tcp"]; !ok {
		t.Errorf("ExposedPorts = %v", cfg.ExposedPorts)
	}
	if !strings.Contains(string(raw), `"HostIp":"127.0.0.1"`) {
		t.Errorf("wire form lacks HostIp: %s", raw)
	}

	// The area working copies are the only host paths a container ever
	// sees: bind mounts in HostConfig.Mounts, never Binds, Volumes or Tmpfs.
	mounts := []docker.Mount{
		{Type: docker.MountTypeBind, Source: "/srv/areas/i/far_1/work", Target: "/workspace/me"},
		{Type: docker.MountTypeBind, Source: "/srv/areas/i/far_2/work", Target: "/workspace/me/groups/g", ReadOnly: true},
	}
	cfg = BuildCreateConfig(spec(), "op-wl-c1", 0, mounts)
	raw, _ = json.Marshal(cfg)
	m = map[string]any{}
	if err := json.Unmarshal(raw, &m); err != nil {
		t.Fatal(err)
	}
	hc = m["HostConfig"].(map[string]any)
	for _, k := range []string{"Privileged", "CapAdd", "Devices", "DeviceRequests", "Binds", "PidMode", "IpcMode", "UTSMode", "Volumes", "Tmpfs"} {
		if _, ok := m[k]; ok {
			t.Errorf("with mounts: top-level key %s present", k)
		}
		if _, ok := hc[k]; ok {
			t.Errorf("with mounts: HostConfig key %s present", k)
		}
	}
	if len(cfg.HostConfig.Mounts) != 2 || cfg.HostConfig.Mounts[0] != mounts[0] || cfg.HostConfig.Mounts[1] != mounts[1] {
		t.Errorf("Mounts = %+v", cfg.HostConfig.Mounts)
	}
	mounts[0].Source = "/etc" // the config holds its own copy
	if cfg.HostConfig.Mounts[0].Source == "/etc" {
		t.Error("the config aliases the caller's mounts")
	}
	if !strings.Contains(string(raw), `"Mounts":[{"Type":"bind","Source":"/srv/areas/i/far_1/work","Target":"/workspace/me"}`) ||
		!strings.Contains(string(raw), `"ReadOnly":true`) {
		t.Errorf("wire form of the mounts: %s", raw)
	}
}

func TestBuildCreateConfigLabelsEnvAndOptionals(t *testing.T) {
	cfg := BuildCreateConfig(spec(), "op-wl-c1", 64, nil)
	if cfg.HostConfig.PidsLimit != 64 {
		t.Errorf("PidsLimit = %d", cfg.HostConfig.PidsLimit)
	}
	want := map[string]string{"op.workload": "1", "op.workload.container": "c1", "op.workload.spec": "h1"}
	for k, v := range want {
		if cfg.Labels[k] != v {
			t.Errorf("label %s = %q, want %q", k, cfg.Labels[k], v)
		}
	}
	if len(cfg.Env) != 2 || cfg.Env[0] != "A=1" || cfg.Env[1] != "TOKEN=s3cr3t" {
		t.Errorf("Env = %v", cfg.Env)
	}
	if len(cfg.Cmd) != 1 || cfg.Cmd[0] != "serve" {
		t.Errorf("Cmd = %v", cfg.Cmd)
	}

	s := spec()
	s.Port, s.CPUMillis, s.Args = nil, nil, nil
	cfg = BuildCreateConfig(s, "n", 0, nil)
	if cfg.HostConfig.NanoCPUs != 0 || len(cfg.HostConfig.PortBindings) != 0 || len(cfg.ExposedPorts) != 0 {
		t.Errorf("optionals leaked: %+v", cfg)
	}
}

func TestContainerSpecDecodesGatewayDocument(t *testing.T) {
	doc := `{"id":"c1","slug":"s","name":"n","image":"i","port":null,"health_path":"/h","args":["a"],
	"env":{"A":"1"},"secrets":{"S":"x"},"registry_auth":"","memory_mb":128,"cpu_millis":null,"mode":"on_demand",
	"admin_state":"","idle_timeout_seconds":60,"startup_timeout_seconds":30,"spec_hash":"h"}`
	var s ContainerSpec
	if err := json.Unmarshal([]byte(doc), &s); err != nil {
		t.Fatal(err)
	}
	if s.Port != nil || s.CPUMillis != nil || s.MemoryMB != 128 || s.Secrets["S"] != "x" || s.StartupTimeoutSeconds != 30 || s.SpecHash != "h" {
		t.Errorf("decoded %+v", s)
	}
}

func TestContainerSpecFormattingRedacts(t *testing.T) {
	s := spec()
	s.RegistryAuth = `{"username":"u","password":"regpw-9"}`
	for _, f := range []string{"%v", "%+v", "%#v", "%s"} {
		out := fmt.Sprintf(f, s)
		out2 := fmt.Sprintf(f, &s)
		for _, o := range []string{out, out2} {
			if strings.Contains(o, "s3cr3t") || strings.Contains(o, "regpw-9") {
				t.Errorf("%s leaked: %s", f, o)
			}
		}
	}
	if !strings.Contains(fmt.Sprintf("%+v", s), "TOKEN") {
		t.Error("secret names should stay visible")
	}
	var buf bytes.Buffer
	slog.New(slog.NewTextHandler(&buf, nil)).Info("x", "spec", s)
	if strings.Contains(buf.String(), "s3cr3t") || strings.Contains(buf.String(), "regpw-9") {
		t.Errorf("slog leaked: %s", buf.String())
	}
	raw, _ := json.Marshal(s)
	if !strings.Contains(string(raw), "s3cr3t") {
		t.Error("JSON form must stay intact")
	}
}
