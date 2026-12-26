// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package mcpgw

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"maps"
	"net/http"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
)

const perUserSettings = `{"identity":"per_user","user_credentials":[{"name":"api_key","env":"API_KEY","required":true}]}`

// TestInstanceKey pins the instance key: the first 24 hex digits of
// sha256("<container>|<user>|<credentials version>|<identity hash>").
func TestInstanceKey(t *testing.T) {
	if got := InstanceKey("ctr1", "u1", 1, "abc"); got != "2a35e18b6cca9f31f712f317" {
		t.Fatalf("InstanceKey = %q", got)
	}
	base := InstanceKey("ctr1", "u1", 1, "abc")
	for name, other := range map[string]string{
		"credentials version": InstanceKey("ctr1", "u1", 2, "abc"),
		"identity":            InstanceKey("ctr1", "u1", 1, "abd"),
		"user":                InstanceKey("ctr1", "u2", 1, "abc"),
		"container":           InstanceKey("ctr2", "u1", 1, "abc"),
	} {
		if other == base || len(other) != 24 {
			t.Errorf("%s change: key %q (base %q)", name, other, base)
		}
	}
}

// TestPerUserRetryOnceOnEnvRequired: a per-user call addresses
// /c/<id>/u/<key>/mcp without the environment; the router's 409
// instance_env_required is answered by one retry carrying the base64 JSON
// environment, and only that request carries it. A second 409 ends the call
// with container_unavailable: instance_env_required.
func TestPerUserRetryOnceOnEnvRequired(t *testing.T) {
	e := newRemoteEnv(t, perUserSettings, nil, "echo")
	cs := e.connect(t, "tokA", "/mcp", protoModern, nil, nil)
	if got := listNames(t, cs); !slices.Equal(got, []string{"files_echo"}) {
		t.Fatalf("tools/list = %v", got)
	}
	if res, text := callText(t, cs, "files_echo"); res.IsError || text != "echo:ok" {
		t.Fatalf("call = %v %q", res.IsError, text)
	}
	key := InstanceKey(testContainerID, "u1", 1, "hash-u1")
	prefix := "/c/" + testContainerID + "/u/" + key + "/mcp"
	withEnv, conflicts := 0, 0
	for _, r := range e.router.requests() {
		if r.path != prefix {
			t.Errorf("path = %q, want %q", r.path, prefix)
		}
		if r.status == http.StatusConflict {
			conflicts++
		}
		h := r.header.Get(instanceEnvHeader)
		if h == "" {
			continue
		}
		withEnv++
		raw, err := base64.StdEncoding.DecodeString(h)
		if err != nil {
			t.Fatalf("env header is not base64: %v", err)
		}
		var env map[string]string
		if err := json.Unmarshal(raw, &env); err != nil {
			t.Fatalf("env header is not JSON: %v", err)
		}
		if want := map[string]string{"OP_USER_ID": "u1", "API_KEY": "k-u1"}; !maps.Equal(env, want) {
			t.Fatalf("env = %v, want %v", env, want)
		}
	}
	if withEnv != 1 || conflicts != 1 {
		t.Fatalf("requests with env = %d, 409s = %d; want 1 and 1", withEnv, conflicts)
	}

	e.router.setInject(func(_ *http.Request, rpc string) (int, string, string) {
		if rpc == "tools/call" {
			return http.StatusConflict, "instance_env_required", ""
		}
		return 0, "", ""
	})
	before := e.router.count("tools/call")
	res := e.callInProcess(t, "tokA", "files_echo")
	if !res.IsError || resultTextOf(res) != "container_unavailable: instance_env_required" {
		t.Fatalf("result = %v %q", res.IsError, resultTextOf(res))
	}
	if n := e.router.count("tools/call") - before; n != 2 {
		t.Fatalf("tools/call sent %d times after the 409s, want 2", n)
	}
	if rec := e.lastRecord(t); rec.Outcome != OutcomeToolError || rec.ErrorCode != codeContainerUnavailable {
		t.Fatalf("record = %+v", rec)
	}
}

// TestServicePrincipalRefusedOnPerUser: a service has no credential store, so
// a per-user server shows it no tools (tools/list lists exactly what the
// caller may use) and a call is refused without the router being asked.
func TestServicePrincipalRefusedOnPerUser(t *testing.T) {
	e := newRemoteEnv(t, perUserSettings, nil, "echo")
	if got := e.listInProcess(t, "tokA"); !slices.Equal(got, []string{"files_echo"}) {
		t.Fatalf("list = %v", got)
	}
	if got := e.listInProcess(t, "tokS"); len(got) != 0 {
		t.Fatalf("service list = %v, want none", got)
	}
	before := len(e.router.requests())
	if res := e.callInProcess(t, "tokS", "files_echo"); !res.IsError {
		t.Fatalf("service call through the catalog = %+v", res)
	}
	res, err := e.g.remote.Call(context.Background(), e.principals["tokS"], e.srv, "echo", json.RawMessage(`{}`))
	if err != nil {
		t.Fatalf("Call: %v", err)
	}
	if !res.IsError || !res.refused || res.ErrorCode != codeRefused || !strings.HasPrefix(resultTextOf(res), "refused") {
		t.Fatalf("result = %+v", res)
	}
	if n := len(e.router.requests()); n != before {
		t.Fatalf("the router was asked for a refused call (%d -> %d)", before, n)
	}
}

// TestCredentialsMissingToolError: a required credential the user has not set
// is the tool error credentials_missing, naming the portal page.
func TestCredentialsMissingToolError(t *testing.T) {
	e := newRemoteEnv(t, perUserSettings, nil, "echo")
	_ = e.listInProcess(t, "tokA")
	e.ienv.setMissing(true)
	before := len(e.router.requests())
	res := e.callInProcess(t, "tokA", "files_echo")
	if !res.IsError || res.ErrorCode != codeCredentialsMissing || !strings.Contains(resultTextOf(res), "My MCP connections") ||
		!strings.HasPrefix(resultTextOf(res), "credentials_missing") {
		t.Fatalf("result = %+v", res)
	}
	if n := len(e.router.requests()); n != before {
		t.Fatalf("the router was asked without credentials (%d -> %d)", before, n)
	}
	if rec := e.lastRecord(t); rec.Outcome != OutcomeToolError || rec.ErrorCode != codeCredentialsMissing {
		t.Fatalf("record = %+v", rec)
	}
}

// TestPerUserTemplateInstanceList: a per-user server lists its tools from the
// instance of the first user who uses it; the next user sees the cached list
// without any request to the router.
func TestPerUserTemplateInstanceList(t *testing.T) {
	e := newRemoteEnv(t, perUserSettings, nil, "echo")
	if got := e.listInProcess(t, "tokA"); !slices.Equal(got, []string{"files_echo"}) {
		t.Fatalf("first user's list = %v", got)
	}
	reqs := e.router.requests()
	key := InstanceKey(testContainerID, "u1", 1, "hash-u1")
	for _, r := range reqs {
		if !strings.Contains(r.path, "/u/"+key+"/") {
			t.Fatalf("template list went to %q", r.path)
		}
	}
	if got := e.listInProcess(t, "tokB"); !slices.Equal(got, []string{"files_echo"}) {
		t.Fatalf("second user's list = %v", got)
	}
	if n := len(e.router.requests()); n != len(reqs) {
		t.Fatalf("the second user's list asked the router (%d -> %d)", len(reqs), n)
	}
	// A service sees no tools of a per-user server and never triggers a
	// template list.
	e.clock.advance(11 * time.Minute)
	if got := e.listInProcess(t, "tokS"); len(got) != 0 {
		t.Fatalf("service list after expiry = %v", got)
	}
	if n := len(e.router.requests()); n != len(reqs) {
		t.Fatalf("a service started a template list (%d -> %d)", len(reqs), n)
	}
}

// fakeInstanceVolumes answers "vol-<container>-<user>-<key>" and counts the
// asks.
type fakeInstanceVolumes struct {
	mu   sync.Mutex
	asks []string
}

func (f *fakeInstanceVolumes) WorkloadInstanceVolumes(_ context.Context, containerID, userID, key string) (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.asks = append(f.asks, userID+"/"+key)
	return base64.StdEncoding.EncodeToString([]byte("vol-" + containerID + "-" + userID + "-" + key)), nil
}

// TestPerUserInstanceVolumesSentWithTheEnvironment: a per-user instance's
// volumes are made only when the router asks for the environment, for the
// instance's own user and key, and travel in X-OP-Instance-Areas on that
// request only.
func TestPerUserInstanceVolumesSentWithTheEnvironment(t *testing.T) {
	vols := &fakeInstanceVolumes{}
	e := newRemoteEnv(t, perUserSettings, func(o *RemoteOptions) { o.Volumes = vols }, "echo")
	cs := e.connect(t, "tokA", "/mcp", protoModern, nil, nil)
	if res, text := callText(t, cs, "files_echo"); res.IsError || text != "echo:ok" {
		t.Fatalf("call = %v %q", res.IsError, text)
	}
	key := InstanceKey(testContainerID, "u1", 1, "hash-u1")
	want := base64.StdEncoding.EncodeToString([]byte("vol-" + testContainerID + "-u1-" + key))
	withAreas := 0
	for _, r := range e.router.requests() {
		areas := r.header.Get(instanceAreasHeader)
		if (areas != "") != (r.header.Get(instanceEnvHeader) != "") {
			t.Errorf("%s: areas %q without the environment or the reverse", r.rpc, areas)
		}
		if areas != "" {
			withAreas++
			if areas != want {
				t.Errorf("areas = %q, want %q", areas, want)
			}
		}
	}
	vols.mu.Lock()
	asks := slices.Clone(vols.asks)
	vols.mu.Unlock()
	if withAreas != 1 || !slices.Equal(asks, []string{"u1/" + key}) {
		t.Fatalf("requests with areas = %d, asks = %v", withAreas, asks)
	}
	if res, _ := callText(t, cs, "files_echo"); res.IsError {
		t.Fatal("second call failed")
	}
	vols.mu.Lock()
	defer vols.mu.Unlock()
	if len(vols.asks) != 1 {
		t.Fatalf("a call to a live instance made the volumes again: %v", vols.asks)
	}
}
