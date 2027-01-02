// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package mcpgw

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

const testBootID = "0123456789abcdef0123456789abcdef"

func routerStubRefusal(w http.ResponseWriter, status int, code, reason string) {
	body := map[string]string{"code": code}
	if reason != "" {
		body["reason"] = reason
	}
	w.Header().Set(routerErrorHeader, "1")
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(body)
}

func relayTarget(srv *httptest.Server) RouterTarget {
	return RouterTarget{BaseURL: srv.URL + "/c/ctr", Token: "tok", Client: srv.Client(), StartBudget: 5 * time.Second}
}

func TestDialInstanceRelayReturnsBootID(t *testing.T) {
	for name, tc := range map[string]struct{ header, want string }{
		"valid":     {testBootID, testBootID},
		"missing":   {"", ""},
		"uppercase": {strings.ToUpper(testBootID), ""},
		"short":     {"abc", ""},
		"not hex":   {strings.Repeat("z", 32), ""},
	} {
		t.Run(name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				if tc.header != "" {
					w.Header().Set(headerBootID, tc.header)
				}
				w.Header().Set("Connection", "Upgrade")
				w.Header().Set("Upgrade", stdioUpgradeToken)
				w.WriteHeader(http.StatusSwitchingProtocols)
			}))
			defer srv.Close()
			conn, boot, err := DialInstanceRelay(context.Background(), relayTarget(srv), "k", map[string]string{"A": "b"}, "")
			if err != nil {
				t.Fatalf("Dial: %v", err)
			}
			_ = conn.Close()
			if boot != tc.want {
				t.Fatalf("boot id = %q, want %q", boot, tc.want)
			}
		})
	}
}

// TestDialInstanceRelaySendsAreasWithTheEnvironment: the areas go to the router only with
// the environment, on the retry after its 409 instance_env_required, never on the first
// attempt; without areas no X-OP-Instance-Areas is sent at all.
func TestDialInstanceRelaySendsAreasWithTheEnvironment(t *testing.T) {
	const areas = "W3sicm9vdCI6Ii9tZSJ9XQ=="
	for name, sent := range map[string]string{"with areas": areas, "without areas": ""} {
		t.Run(name, func(t *testing.T) {
			var seen []string
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				seen = append(seen, r.Header.Get(instanceEnvHeader)+"|"+r.Header.Get(instanceAreasHeader))
				if r.Header.Get(instanceEnvHeader) == "" {
					routerStubRefusal(w, http.StatusConflict, codeInstanceEnvRequired, "")
					return
				}
				w.Header().Set("Connection", "Upgrade")
				w.Header().Set("Upgrade", stdioUpgradeToken)
				w.WriteHeader(http.StatusSwitchingProtocols)
			}))
			defer srv.Close()
			conn, _, err := DialInstanceRelay(context.Background(), relayTarget(srv), "k", map[string]string{"A": "b"}, sent)
			if err != nil {
				t.Fatalf("Dial: %v", err)
			}
			_ = conn.Close()
			if len(seen) != 2 || seen[0] != "|" || !strings.HasSuffix(seen[1], "|"+sent) || strings.HasPrefix(seen[1], "|") {
				t.Fatalf("requests (env|areas) = %q", seen)
			}
		})
	}
	// An areas document over the router's limit is refused before sending.
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		routerStubRefusal(w, http.StatusConflict, codeInstanceEnvRequired, "")
	}))
	defer srv.Close()
	big := strings.Repeat("A", (maxInstanceAreasBytes+3)/3*4+8)
	var rerr *routerError
	if _, _, err := DialInstanceRelay(context.Background(), relayTarget(srv), "k", map[string]string{"A": "b"}, big); !errors.As(err, &rerr) || rerr.reason != reasonInstanceEnvTooLarge {
		t.Fatalf("oversized areas: %v", err)
	}
}

// TestDialInstanceRelayLazyBuildsOnlyForACreate: a lazy dial builds the environment
// and areas only when the router answers instance_env_required; a live instance never
// makes it build, and a build error fails the dial.
func TestDialInstanceRelayLazyBuildsOnlyForACreate(t *testing.T) {
	const areas = "W3sicm9vdCI6Ii9tZSJ9XQ=="
	stub := func(exists bool, seen *[]string) *httptest.Server {
		return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			*seen = append(*seen, r.Header.Get(instanceEnvHeader)+"|"+r.Header.Get(instanceAreasHeader))
			if !exists && r.Header.Get(instanceEnvHeader) == "" {
				routerStubRefusal(w, http.StatusConflict, codeInstanceEnvRequired, "")
				return
			}
			w.Header().Set("Connection", "Upgrade")
			w.Header().Set("Upgrade", stdioUpgradeToken)
			w.WriteHeader(http.StatusSwitchingProtocols)
		}))
	}
	builds := 0
	build := func(context.Context) (map[string]string, string, error) {
		builds++
		return map[string]string{"A": "b"}, areas, nil
	}

	var seen []string
	live := stub(true, &seen)
	defer live.Close()
	conn, _, err := DialInstanceRelayLazy(context.Background(), relayTarget(live), "k", build)
	if err != nil {
		t.Fatalf("Dial to a live instance: %v", err)
	}
	_ = conn.Close()
	if builds != 0 || len(seen) != 1 || seen[0] != "|" {
		t.Fatalf("live instance: %d builds, requests %q", builds, seen)
	}

	seen = nil
	gone := stub(false, &seen)
	defer gone.Close()
	conn, _, err = DialInstanceRelayLazy(context.Background(), relayTarget(gone), "k", build)
	if err != nil {
		t.Fatalf("Dial creating the instance: %v", err)
	}
	_ = conn.Close()
	if builds != 1 || len(seen) != 2 || !strings.HasSuffix(seen[1], "|"+areas) || strings.HasPrefix(seen[1], "|") {
		t.Fatalf("create: %d builds, requests %q", builds, seen)
	}

	fail := func(context.Context) (map[string]string, string, error) {
		return nil, "", errors.New("areas unreadable")
	}
	if _, _, err := DialInstanceRelayLazy(context.Background(), relayTarget(gone), "k", fail); err == nil || !strings.Contains(err.Error(), "areas unreadable") {
		t.Fatalf("a failed build: %v", err)
	}
}

func TestInstanceLastStderr(t *testing.T) {
	var status int
	var body string
	var gotPath, gotMethod, gotAuth string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath, gotMethod, gotAuth = r.URL.Path, r.Method, r.Header.Get("Authorization")
		w.Header().Set(headerBootID, testBootID)
		switch status {
		case http.StatusOK:
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, body)
		case http.StatusNotFound:
			routerStubRefusal(w, status, "container.not_found", "instance_not_found")
		default:
			routerStubRefusal(w, status, "container.unavailable", "start_timeout")
		}
	}))
	defer srv.Close()
	target := relayTarget(srv)
	ctx := context.Background()

	status, body = http.StatusOK, `{"text":"boom\n","truncated":true,"live":true}`
	got, err := InstanceLastStderr(ctx, target, "k1")
	if err != nil || got != (LastStderr{Text: "boom\n", Truncated: true, Live: true, BootID: testBootID}) {
		t.Fatalf("200 = %+v, %v", got, err)
	}
	// A retained tail (and an answer without the field) is not live.
	for _, b := range []string{`{"text":"boom\n","truncated":false,"live":false}`, `{"text":"boom\n"}`} {
		body = b
		if got, err := InstanceLastStderr(ctx, target, "k1"); err != nil || got != (LastStderr{Text: "boom\n", BootID: testBootID}) {
			t.Fatalf("200 %s = %+v, %v", b, got, err)
		}
	}
	if gotPath != "/c/ctr/u/k1/last-stderr" || gotMethod != http.MethodGet || gotAuth != "Bearer tok" {
		t.Fatalf("request = %s %s auth %q", gotMethod, gotPath, gotAuth)
	}

	status = http.StatusNotFound
	got, err = InstanceLastStderr(ctx, target, "k1")
	if !errors.Is(err, ErrInstanceNotFound) || got.BootID != testBootID {
		t.Fatalf("404 = %+v, %v", got, err)
	}

	status = http.StatusServiceUnavailable
	var un *UnavailableError
	if _, err = InstanceLastStderr(ctx, target, "k1"); !errors.As(err, &un) || un.Reason != "start_timeout" {
		t.Fatalf("503 = %v", err)
	}

	srv.Close()
	if _, err = InstanceLastStderr(ctx, target, "k1"); !errors.As(err, &un) {
		t.Fatalf("refused connection = %v, want *UnavailableError", err)
	}
}

func TestInstanceAreaStates(t *testing.T) {
	var status int
	var gotPath, gotMethod string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath, gotMethod = r.URL.Path, r.Method
		w.Header().Set(headerBootID, testBootID)
		switch status {
		case http.StatusOK:
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `[{"root":"/me","mode":"live","path":"direct","rtt_ms":4,"pending_local":0,"last_push":"2026-12-24T09:00:00Z","last_pull":null,"conflicts":1,"paused":false,"error":""},`+
				`{"root":"","kind":"state","mode":"interval","path":"relay","rtt_ms":0,"pending_local":2,"last_push":null,"last_pull":null,"conflicts":0,"paused":true,"error":"lease_lost"}]`)
		case http.StatusNotFound:
			routerStubRefusal(w, status, "container.not_found", "instance_not_found")
		default:
			routerStubRefusal(w, status, "container.unavailable", "")
		}
	}))
	defer srv.Close()
	target := relayTarget(srv)
	ctx := context.Background()

	status = http.StatusOK
	got, err := InstanceAreaStates(ctx, target, "k1")
	if err != nil || len(got) != 2 {
		t.Fatalf("200 = %+v, %v", got, err)
	}
	push := time.Date(2026, 12, 24, 9, 0, 0, 0, time.UTC)
	if g := got[0]; g.Root != "/me" || g.Mode != "live" || g.Path != "direct" || g.RTTMillis != 4 || g.Conflicts != 1 ||
		g.LastPush == nil || !g.LastPush.Equal(push) || g.LastPull != nil {
		t.Fatalf("first = %+v", g)
	}
	if g := got[1]; g.Kind != "state" || g.Path != "relay" || !g.Paused || g.PendingLocal != 2 || g.Error != "lease_lost" {
		t.Fatalf("second = %+v", g)
	}
	if gotPath != "/c/ctr/u/k1/areas" || gotMethod != http.MethodGet {
		t.Fatalf("request = %s %s", gotMethod, gotPath)
	}
	status = http.StatusNotFound
	if _, err := InstanceAreaStates(ctx, target, "k1"); !errors.Is(err, ErrInstanceNotFound) {
		t.Fatalf("404 = %v", err)
	}
	status = http.StatusServiceUnavailable
	var un *UnavailableError
	if _, err := InstanceAreaStates(ctx, target, "k1"); !errors.As(err, &un) {
		t.Fatalf("503 = %v", err)
	}
}

func TestMaskInstance(t *testing.T) {
	var status int
	var code string
	var gotBody []byte
	var gotPath, gotMethod string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath, gotMethod = r.URL.Path, r.Method
		gotBody, _ = io.ReadAll(r.Body)
		w.Header().Set(headerBootID, testBootID)
		switch status {
		case http.StatusOK:
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{"masked":2}`)
		case http.StatusBadRequest:
			routerStubRefusal(w, status, code, "")
		case http.StatusNotFound:
			routerStubRefusal(w, status, "container.not_found", "instance_not_found")
		default:
			routerStubRefusal(w, status, "container.unavailable", "")
		}
	}))
	defer srv.Close()
	target := relayTarget(srv)
	ctx := context.Background()
	values := []MaskValue{{Name: "api-key", Value: "s3cret-value"}, {Name: "tok", Value: "another-one"}}

	status = http.StatusOK
	res, err := MaskInstance(ctx, target, "k1", values)
	if err != nil || res != (MaskResult{Masked: 2, BootID: testBootID}) {
		t.Fatalf("200 = %+v, %v", res, err)
	}
	if gotPath != "/c/ctr/u/k1/mask" || gotMethod != http.MethodPost {
		t.Fatalf("request = %s %s", gotMethod, gotPath)
	}
	if want := `{"values":[{"name":"api-key","value":"s3cret-value"},{"name":"tok","value":"another-one"}]}`; strings.TrimSpace(string(gotBody)) != want {
		t.Fatalf("body = %s, want %s", gotBody, want)
	}

	status, code = http.StatusBadRequest, "mask_limit"
	if res, err = MaskInstance(ctx, target, "k1", values); !errors.Is(err, ErrMaskLimit) || res.BootID != testBootID {
		t.Fatalf("mask_limit = %+v, %v", res, err)
	}
	code = "invalid_mask_request"
	if _, err = MaskInstance(ctx, target, "k1", values); err == nil || errors.Is(err, ErrMaskLimit) || errors.Is(err, ErrInstanceNotFound) {
		t.Fatalf("invalid_mask_request = %v, want a plain error", err)
	}
	status = http.StatusNotFound
	if res, err = MaskInstance(ctx, target, "k1", values); !errors.Is(err, ErrInstanceNotFound) || res.BootID != testBootID {
		t.Fatalf("404 = %+v, %v", res, err)
	}
	status = http.StatusServiceUnavailable
	var un *UnavailableError
	if _, err = MaskInstance(ctx, target, "k1", values); !errors.As(err, &un) {
		t.Fatalf("503 = %v", err)
	}
}

// TestStopInstanceResult: a 204 is StopRemoved, the router's 404 instance_not_found is
// StopNotFound without an error, a 404 for an unknown container and a 503 are errors
// with StopUnknown.
func TestStopInstanceResult(t *testing.T) {
	status, reason := http.StatusNoContent, ""
	var gotMethod, gotPath string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotMethod, gotPath = r.Method, r.URL.Path
		switch status {
		case http.StatusNoContent:
			w.WriteHeader(status)
		case http.StatusNotFound:
			routerStubRefusal(w, status, "container.not_found", reason)
		default:
			routerStubRefusal(w, status, "container.unavailable", reason)
		}
	}))
	defer srv.Close()
	target := relayTarget(srv)
	ctx := context.Background()

	if res, err := StopInstance(ctx, target, "k1"); err != nil || res != StopRemoved {
		t.Fatalf("204 = %v, %v", res, err)
	}
	if gotMethod != http.MethodDelete || gotPath != "/c/ctr/u/k1" {
		t.Fatalf("request = %s %s", gotMethod, gotPath)
	}
	status, reason = http.StatusNotFound, "instance_not_found"
	if res, err := StopInstance(ctx, target, "k1"); err != nil || res != StopNotFound {
		t.Fatalf("404 instance_not_found = %v, %v", res, err)
	}
	status, reason = http.StatusNotFound, ""
	if res, err := StopInstance(ctx, target, "k1"); !errors.Is(err, ErrContainerNotFound) || res != StopUnknown {
		t.Fatalf("404 unknown container = %v, %v", res, err)
	}
	status, reason = http.StatusServiceUnavailable, "final_push_failed"
	var un *UnavailableError
	if res, err := StopInstance(ctx, target, "k1"); !errors.As(err, &un) || res != StopUnknown {
		t.Fatalf("503 = %v, %v", res, err)
	}
}
