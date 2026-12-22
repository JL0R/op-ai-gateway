// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package mcpgw

import (
	"context"
	"errors"
	"io"
	"net/http"
	"strings"
)

// The raw relay of an agent container (agent workloads): the same router
// dance as a container MCP server's stdio relay, but the caller keeps the
// connection and speaks its own protocol (ACP) over it.

// agentRouterTransport is the router transport of target: its token, the
// target's header budget, and the environment for an instance the router does
// not know yet.
func agentRouterTransport(target RouterTarget) *routerTransport {
	budget := target.StartBudget
	if budget <= 0 {
		budget = defaultStartBudget
	}
	return &routerTransport{base: baseTransport(target.Client), token: target.Token, pause: instanceStoppingPause, headerBudget: budget}
}

// DialInstanceRelay opens GET <target>/u/<instanceKey>/stdio with the
// op-mcp-stdio upgrade and returns the raw connection after the 101. The
// router's 409 instance_env_required is answered once with env
// (X-OP-Instance-Env). A router 503 is an *UnavailableError carrying the
// router's reason; any other router refusal is a plain error.
func DialInstanceRelay(ctx context.Context, target RouterTarget, instanceKey string, env map[string]string) (io.ReadWriteCloser, error) {
	ctx = withRequestAuth(ctx, &requestAuth{env: env})
	endpoint := strings.TrimSuffix(target.BaseURL, "/") + "/u/" + instanceKey + stdioPath
	conn, err := dialStdio(ctx, endpoint, agentRouterTransport(target))
	return conn, routerFailure(err)
}

// StopInstance sends DELETE <target>/u/<instanceKey>: the router closes any
// open relay and stops the instance. An instance that is not there (404) is
// stopped already and counts as success.
func StopInstance(ctx context.Context, target RouterTarget, instanceKey string) error {
	endpoint := strings.TrimSuffix(target.BaseURL, "/") + "/u/" + instanceKey
	req, err := http.NewRequestWithContext(ctx, http.MethodDelete, endpoint, nil)
	if err != nil {
		return err
	}
	client := &http.Client{Transport: agentRouterTransport(target), CheckRedirect: noRedirects}
	res, err := client.Do(req)
	if err != nil {
		var re *routerError
		if errors.As(err, &re) && re.status == http.StatusNotFound {
			return nil
		}
		return routerFailure(err)
	}
	defer func() { _ = res.Body.Close() }()
	switch res.StatusCode {
	case http.StatusNoContent, http.StatusOK, http.StatusNotFound:
		return nil
	}
	return &routerError{status: res.StatusCode}
}

// routerFailure maps a router answer: 503 becomes an *UnavailableError with
// the router's reason (plainReason keeps only a short lowercase code), every
// other error is returned as it is.
func routerFailure(err error) error {
	var re *routerError
	if errors.As(err, &re) && re.status == http.StatusServiceUnavailable {
		return &UnavailableError{Reason: plainReason(re.reason)}
	}
	return err
}
