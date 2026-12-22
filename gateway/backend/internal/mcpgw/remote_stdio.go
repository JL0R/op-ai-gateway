// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package mcpgw

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// The stdio relay (MCP Gateway §14.5, Workload Containers §4.6): GET <base>[/u/<key>]/stdio with the
// op-mcp-stdio upgrade; after 101 the connection carries newline-delimited
// JSON-RPC both ways. A new relay to an instance restarts its process, so a
// reopened session always meets a fresh process and initializes again. The
// router answers only once the instance runs; the router transport's header
// budget (the definition's startup timeout plus grace) bounds that wait.
const (
	stdioPath         = "/stdio"
	stdioUpgradeToken = "op-mcp-stdio"
)

// stdioTransport is the SDK Transport over one relay. Connect dials the
// upgrade through the router transport (router token, the environment on the
// router's ask) and hands the upgraded connection to the SDK's
// newline-delimited JSON framing; the session then multiplexes every call of
// the instance over it by JSON-RPC id.
type stdioTransport struct {
	endpoint string
	rt       *routerTransport
}

func (t *stdioTransport) Connect(ctx context.Context) (mcp.Connection, error) {
	conn, _, err := dialStdio(ctx, t.endpoint, t.rt)
	if err != nil {
		return nil, err
	}
	// The upgraded connection belongs to the caller once the 101 arrived: the
	// end of the opening call's context no longer touches it.
	return (&mcp.IOTransport{Reader: conn, Writer: writeOnly{conn}}).Connect(ctx)
}

// dialStdio opens the stdio relay at endpoint through rt (router token, the
// environment on the router's ask, HTTP/1.1 only) and returns the raw
// connection after the 101.
func dialStdio(ctx context.Context, endpoint string, rt *routerTransport) (conn io.ReadWriteCloser, bootID string, err error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return nil, "", err
	}
	req.Header.Set("Connection", "Upgrade")
	req.Header.Set("Upgrade", stdioUpgradeToken)
	cp := *rt
	if clone, ok := http1Only(cp.base); ok {
		// The clone's idle pool only ever holds the connection of a refused
		// attempt (a 409 before the retry); the upgraded one is not pooled.
		cp.base = clone
		defer clone.CloseIdleConnections()
	}
	client := &http.Client{Transport: &cp, CheckRedirect: noRedirects}
	res, err := client.Do(req)
	if err != nil {
		return nil, "", err
	}
	if res.StatusCode != http.StatusSwitchingProtocols {
		_ = res.Body.Close()
		return nil, "", fmt.Errorf("mcpgw: the stdio relay answered %d", res.StatusCode)
	}
	conn, ok := res.Body.(io.ReadWriteCloser)
	if !ok {
		_ = res.Body.Close()
		return nil, "", errors.New("mcpgw: the stdio relay is not a connection")
	}
	return conn, bootIDFrom(res.Header), nil
}

// writeOnly is the write side of the relay; closing the read side closes the
// connection, so its own Close does nothing.
type writeOnly struct{ io.Writer }

func (writeOnly) Close() error { return nil }

// http1Only makes sure the relay upgrade goes out over HTTP/1.1: an HTTP/2
// stream cannot be taken over, and the router answers it 505
// router.http1_required. It clones an *http.Transport restricted to HTTP/1.1;
// false for a transport of another kind, which is used as it is.
func http1Only(base http.RoundTripper) (*http.Transport, bool) {
	tr, ok := base.(*http.Transport)
	if !ok {
		return nil, false
	}
	tr = tr.Clone()
	var p http.Protocols
	p.SetHTTP1(true)
	tr.Protocols = &p
	tr.ForceAttemptHTTP2 = false
	return tr, true
}
