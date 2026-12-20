// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package mcpgw

import (
	"bytes"
	"context"
	"encoding/base64"
	"errors"
	"io"
	"net/http"
	"strings"
	"sync"
	"testing"
)

// scriptedRouter answers each request with the next of its answers and keeps
// the requests it saw.
type scriptedRouter struct {
	mu      sync.Mutex
	answers []func() *http.Response
	seen    []*http.Request
}

func (s *scriptedRouter) RoundTrip(req *http.Request) (*http.Response, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.seen = append(s.seen, req)
	next := s.answers[0]
	if len(s.answers) > 1 {
		s.answers = s.answers[1:]
	}
	return next(), nil
}

func plainAnswer(status int, header http.Header, body string) func() *http.Response {
	return func() *http.Response {
		if header == nil {
			header = http.Header{}
		}
		return &http.Response{StatusCode: status, Header: header, Body: io.NopCloser(strings.NewReader(body))}
	}
}

func envRequiredAnswer() func() *http.Response {
	h := http.Header{}
	h.Set(routerErrorHeader, "1")
	return plainAnswer(http.StatusConflict, h, `{"code":"instance_env_required"}`)
}

func roundTripWithEnv(t *testing.T, rt *scriptedRouter, env map[string]string) error {
	t.Helper()
	tr := &routerTransport{base: rt, token: routerToken}
	ctx := withRequestAuth(context.Background(), &requestAuth{env: env})
	req, _ := http.NewRequestWithContext(ctx, http.MethodPost, "http://router/c/x/u/k/mcp", bytes.NewReader([]byte(`{}`)))
	req.GetBody = func() (io.ReadCloser, error) { return io.NopCloser(bytes.NewReader([]byte(`{}`))), nil }
	res, err := tr.RoundTrip(req)
	if err == nil {
		_ = res.Body.Close()
	}
	return err
}

// The instance environment is sent without HTML escaping, so <, > and & stay
// one byte each instead of six (the header has a budget at the agent).
func TestInstanceEnvIsNotHTMLEscaped(t *testing.T) {
	rt := &scriptedRouter{answers: []func() *http.Response{envRequiredAnswer(), plainAnswer(http.StatusOK, nil, "")}}
	if err := roundTripWithEnv(t, rt, map[string]string{"GROUPS": "a<b>&c"}); err != nil {
		t.Fatal(err)
	}
	raw, err := base64.StdEncoding.DecodeString(rt.seen[1].Header.Get(instanceEnvHeader))
	if err != nil {
		t.Fatal(err)
	}
	if string(raw) != `{"GROUPS":"a<b>&c"}` {
		t.Fatalf("sent environment = %s; want it unescaped and without a trailing newline", raw)
	}
}

// assertEnvTooLarge checks that err ends as the tool error
// container_unavailable: instance_env_too_large.
func assertEnvTooLarge(t *testing.T, err error) {
	t.Helper()
	var re *routerError
	if !errors.As(err, &re) {
		t.Fatalf("err = %v; want a router error", err)
	}
	r := &remote{g: &Gateway{}}
	res, ferr := r.failure(context.Background(), containerServer(`{}`), err)
	if ferr != nil || !res.IsError || resultTextOf(res) != "container_unavailable: instance_env_too_large" {
		t.Fatalf("tool result = %+v, %v; want container_unavailable: instance_env_too_large", res, ferr)
	}
}

// An environment over the agent's 128 KiB limit is refused before it is sent,
// with a clear tool error instead of an opaque refusal.
func TestInstanceEnvOverTheLimitIsRefused(t *testing.T) {
	rt := &scriptedRouter{answers: []func() *http.Response{envRequiredAnswer(), plainAnswer(http.StatusOK, nil, "")}}
	err := roundTripWithEnv(t, rt, map[string]string{"GROUPS": strings.Repeat("g", maxInstanceEnvBytes)})
	assertEnvTooLarge(t, err)
	if len(rt.seen) != 1 {
		t.Fatalf("router saw %d requests; want only the first, never the oversized environment", len(rt.seen))
	}
}

// A 431 that net/http answered itself (no router marker) after the
// environment was sent is the same clear tool error, not the container's
// answer.
func TestUnmarked431IsInstanceEnvTooLarge(t *testing.T) {
	rt := &scriptedRouter{answers: []func() *http.Response{envRequiredAnswer(), plainAnswer(http.StatusRequestHeaderFieldsTooLarge, nil, "431 Request Header Fields Too Large")}}
	assertEnvTooLarge(t, roundTripWithEnv(t, rt, map[string]string{"GROUPS": "a"}))
}
