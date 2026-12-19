// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package mcpgw

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"op-ai-gateway/internal/auth"
	"op-ai-gateway/internal/mcpconf"
	"op-ai-gateway/internal/routing"
	"strings"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// Container servers (spec §16.2, §16.3, §16.7). The gateway is the MCP client
// of a container server and reaches it only through the agent's workload
// router: Streamable HTTP for transport http, the op-mcp-stdio relay for
// transport stdio. Every request carries the router token as its
// Authorization; identity jwt adds the per-server JWT in mcpAuthHeader; a
// per-user instance is addressed as <base>/u/<key> and gets its environment
// only when the router asks for it. The client's own credential never leaves
// the gateway.

// The request headers the router handles itself (server-agent
// wlrt.HeaderMCPAuthorization, wlrt.HeaderInstanceEnv, wlrt.RouterErrorHeader).
const (
	mcpAuthHeader     = "X-OP-MCP-Authorization"
	instanceEnvHeader = "X-OP-Instance-Env"
	routerErrorHeader = "X-OP-Router-Error"
)

// The tool error codes of container servers.
const (
	codeRefused              = "refused"
	codeCredentialsMissing   = "credentials_missing"
	codeContainerUnavailable = "container_unavailable"
)

// credentialsMissingDetail names the portal page where a user enters the
// credentials of a per-user server.
const credentialsMissingDetail = "a required credential is not set; enter it under My MCP connections in the portal"

// The router's answers the gateway acts on.
const (
	routerCodeUnavailable   = "container.unavailable"
	routerCodeNotFound      = "container.not_found"
	routerCodeUnauthorized  = "router.unauthorized"
	codeInstanceEnvRequired = "instance_env_required"
	reasonInstanceStopping  = "instance_stopping"
	reasonAgentOffline      = "agent_offline"
	reasonNotFound          = "not_found"
)

const (
	defaultListTTL       = 10 * time.Minute
	defaultColdListEvery = 10 * time.Minute
	defaultSessionIdle   = 5 * time.Minute
	// remoteListTimeout bounds one tools/list refresh, a cold start included.
	remoteListTimeout = 5 * time.Minute
	// remoteListWait is how long a request that needs a refresh waits for it
	// before it answers with what the cache holds; the refresh goes on, and its
	// result reaches the open listen streams as a list change.
	remoteListWait = 10 * time.Second
	// instanceStoppingPause is the pause before the one retry of a request the
	// router refused with instance_stopping (an LRU eviction in progress).
	instanceStoppingPause = time.Second
	// maxRemoteTools caps the tools taken from one server's list.
	maxRemoteTools = 1000
	// stdioProtocolVersion is what the gateway offers a stdio server: the latest
	// initialize-era revision (a stdio process accepts exactly one initialize,
	// and the SDK negotiates down from it).
	stdioProtocolVersion = "2025-11-25"
)

// ErrCredentialsMissing is what an InstanceEnv returns for a required
// credential the user has not set; the call ends as the tool error
// credentials_missing.
var ErrCredentialsMissing = errors.New("credentials_missing")

// UnavailableError is a container the gateway cannot reach for a reason it can
// tell before asking the router; the call ends as the tool error
// "container_unavailable: <reason>".
type UnavailableError struct {
	Reason string
}

func (e *UnavailableError) Error() string { return "container unavailable: " + e.Reason }

// RouterTarget is where a container is reached: BaseURL is
// https://<agent>:<port>/c/<container id> (plaintext only where the portal
// allows it), Token the router's bearer token, and Client the client that
// verifies the agent's leaf. Client must speak HTTP/1.1 (the stdio relay is an
// upgrade) and should be the same value for the same transport, since a
// pooled session is reused only while its target is unchanged.
type RouterTarget struct {
	BaseURL string
	Token   string
	Client  *http.Client
}

// RouterAccess resolves a container to its router target. A container that
// cannot be reached for a known reason is an *UnavailableError.
type RouterAccess interface {
	Route(ctx context.Context, containerID string) (RouterTarget, error)
}

// TokenMinter mints the per-server JWT of identity jwt.
type TokenMinter interface {
	MintMcpJWT(ctx context.Context, p Principal, srv routing.McpServer) (string, error)
}

// InstanceEnv builds a per-user instance's environment, the user's credentials
// version and identity hash (both feed the instance key). A missing required
// credential is ErrCredentialsMissing. The environment holds secrets and never
// reaches a log.
type InstanceEnv interface {
	McpInstanceEnv(ctx context.Context, user auth.Token, srv routing.McpServer) (map[string]string, int, string, error)
}

// RemoteOptions turn on container servers. Router is required; Minter serves
// identity jwt and Env identity per_user. Lookup reads a server by id for the
// list the gateway makes when a server changes (nil: the list waits for the
// first client). ListTTL is how long a list is kept (10 min), ColdListEvery
// how often a stale list may be refreshed, which can cold-start an on_demand
// server (10 min), SessionIdle when an unused client session is closed (5 min).
type RemoteOptions struct {
	Router        RouterAccess
	Minter        TokenMinter
	Env           InstanceEnv
	Lookup        func(ctx context.Context, serverID string) (routing.McpServer, error)
	ListTTL       time.Duration
	ColdListEvery time.Duration
	SessionIdle   time.Duration
}

// remote is the implementation of every container server: a Builtin whose
// Tools answers from the list cache and whose Call goes to the container.
type remote struct {
	g     *Gateway
	o     RemoteOptions
	lists *listCache
	pool  *sessionPool
	// stoppingPause and listWait replace instanceStoppingPause and
	// remoteListWait in tests.
	stoppingPause time.Duration
	listWait      time.Duration
}

func newRemote(g *Gateway, o RemoteOptions) (*remote, error) {
	if o.Router == nil {
		return nil, errors.New("mcpgw: RemoteOptions.Router is required")
	}
	if o.ListTTL <= 0 {
		o.ListTTL = defaultListTTL
	}
	if o.ColdListEvery <= 0 {
		o.ColdListEvery = defaultColdListEvery
	}
	if o.SessionIdle <= 0 {
		o.SessionIdle = defaultSessionIdle
	}
	return &remote{
		g: g, o: o, lists: newListCache(), pool: newSessionPool(g.now, o.SessionIdle),
		stoppingPause: instanceStoppingPause, listWait: remoteListWait,
	}, nil
}

// containerSettings parses srv's settings; a server without a container or
// with settings that do not parse is an error (it offers nothing).
func containerSettings(srv routing.McpServer) (mcpconf.ContainerSettings, error) {
	if srv.ContainerID == "" {
		return mcpconf.ContainerSettings{}, errors.New("mcpgw: the container server has no container")
	}
	v, err := mcpconf.ParseSettings(mcpconf.KindContainer, srv.Settings)
	if err != nil {
		return mcpconf.ContainerSettings{}, err
	}
	cs, ok := v.(mcpconf.ContainerSettings)
	if !ok {
		return mcpconf.ContainerSettings{}, mcpconf.ErrSettingsInvalid
	}
	return cs, nil
}

// Call runs tool on the container server srv for p.
func (r *remote) Call(ctx context.Context, p Principal, srv routing.McpServer, tool string, args json.RawMessage) (Result, error) {
	cs, err := containerSettings(srv)
	if err != nil {
		return Result{}, err
	}
	inst, refusal, err := r.instance(ctx, p, srv, cs)
	if err != nil {
		return Result{}, err
	}
	if refusal != nil {
		return *refusal, nil
	}
	params := &mcp.CallToolParams{Name: tool}
	if len(bytes.TrimSpace(args)) > 0 {
		params.Arguments = args
	}
	var out *mcp.CallToolResult
	err = r.withSession(ctx, srv, cs, inst, func(ctx context.Context, s *mcp.ClientSession) error {
		var err error
		out, err = s.CallTool(ctx, params)
		return err
	})
	if err != nil {
		return r.failure(ctx, srv, err)
	}
	return fromSDKResult(out), nil
}

// failure classifies a failed call: the unavailable reasons become the tool
// error container_unavailable, everything else is an upstream failure (the
// caller logs it).
func (r *remote) failure(ctx context.Context, srv routing.McpServer, err error) (Result, error) {
	unavailable := func(reason string) (Result, error) {
		return ToolError(codeContainerUnavailable, reason), nil
	}
	var un *UnavailableError
	var re *routerError
	switch {
	case errors.As(err, &un):
		return unavailable(plainReason(un.Reason))
	case errors.As(err, &re):
		switch re.code {
		case routerCodeUnavailable:
			return unavailable(plainReason(re.reason))
		case codeInstanceEnvRequired:
			return unavailable(codeInstanceEnvRequired)
		case routerCodeNotFound:
			return unavailable(reasonNotFound)
		case routerCodeUnauthorized:
			r.g.logger().WarnContext(ctx, "mcp: the workload router refused the gateway's router token; the agent has not applied the current workload document",
				"server_id", srv.ID, "container_id", srv.ContainerID)
			return unavailable(reasonAgentOffline)
		}
		return Result{}, err
	case ctx.Err() == nil && isDialError(err):
		return unavailable(reasonAgentOffline)
	}
	return Result{}, err
}

// isDialError reports a router that accepted no connection.
func isDialError(err error) bool {
	var op *net.OpError
	return errors.As(err, &op) && op.Op == "dial"
}

// plainReason keeps a reason of lowercase letters, digits and underscores (at
// most 64; the router is semi-trusted), else "".
func plainReason(reason string) string {
	if reason == "" || len(reason) > 64 {
		return ""
	}
	for _, ch := range reason {
		if (ch < 'a' || ch > 'z') && (ch < '0' || ch > '9') && ch != '_' {
			return ""
		}
	}
	return reason
}

// fromSDKResult is a container's tool result in the gateway's form. Structured
// content is kept for in-process callers only, as for the built-ins.
func fromSDKResult(r *mcp.CallToolResult) Result {
	out := Result{IsError: r.IsError, Structured: r.StructuredContent}
	for _, c := range r.Content {
		switch c := c.(type) {
		case *mcp.TextContent:
			out.Content = append(out.Content, Content{Type: "text", Text: c.Text})
		case *mcp.ImageContent:
			out.Content = append(out.Content, Content{Type: "image", Data: c.Data, MimeType: c.MIMEType})
		case *mcp.AudioContent:
			out.Content = append(out.Content, Content{Type: "audio", Data: c.Data, MimeType: c.MIMEType})
		case *mcp.ResourceLink:
			out.Content = append(out.Content, Content{Type: "resource_link", URI: c.URI, Text: c.Name, MimeType: c.MIMEType})
		case *mcp.EmbeddedResource:
			if c.Resource != nil {
				out.Content = append(out.Content, Content{Type: "resource", URI: c.Resource.URI, MimeType: c.Resource.MIMEType, Text: c.Resource.Text, Data: c.Resource.Blob})
			}
		}
	}
	return out
}

// toolFromSDK is a container's tool in the gateway's form.
func toolFromSDK(t *mcp.Tool) Tool {
	out := Tool{Name: t.Name, Title: t.Title, Description: t.Description}
	if t.InputSchema != nil {
		if raw, err := json.Marshal(t.InputSchema); err == nil {
			out.InputSchema = raw
		}
	}
	if t.Annotations != nil {
		out.ReadOnly = t.Annotations.ReadOnlyHint
	}
	return out
}

// newClient is the gateway's MCP client toward one container: it advertises
// no capability (no roots, sampling or elicitation, spec §16.5).
func (r *remote) newClient() *mcp.Client {
	return mcp.NewClient(&mcp.Implementation{Name: ServerName, Version: r.g.o.Version},
		&mcp.ClientOptions{Capabilities: &mcp.ClientCapabilities{}})
}

// sessionSpec is what a pooled session was opened for; a session is reused
// only for an equal spec.
type sessionSpec struct {
	endpoint string
	token    string
	client   *http.Client
	stdio    bool
}

// specFor is the session spec of inst on target.
func specFor(target RouterTarget, cs mcpconf.ContainerSettings, inst instance) sessionSpec {
	base := strings.TrimSuffix(target.BaseURL, "/")
	if inst.key != "" {
		base += "/u/" + inst.key
	}
	if cs.Transport == mcpconf.TransportStdio {
		return sessionSpec{endpoint: base + stdioPath, token: target.Token, client: target.Client, stdio: true}
	}
	return sessionSpec{endpoint: base + cs.McpPath, token: target.Token, client: target.Client}
}

// open connects a new client session for spec.
func (r *remote) open(ctx context.Context, spec sessionSpec) (*mcp.ClientSession, error) {
	rt := &routerTransport{base: baseTransport(spec.client), token: spec.token, pause: r.stoppingPause}
	if spec.stdio {
		return r.newClient().Connect(ctx, &stdioTransport{endpoint: spec.endpoint, rt: rt},
			&mcp.ClientSessionOptions{ProtocolVersion: stdioProtocolVersion})
	}
	return r.newClient().Connect(ctx, &mcp.StreamableClientTransport{
		Endpoint:             spec.endpoint,
		HTTPClient:           &http.Client{Transport: rt, CheckRedirect: noRedirects},
		MaxRetries:           -1,
		DisableStandaloneSSE: true,
	}, nil)
}

// withSession runs fn on the pooled session of inst, opening one as needed.
// A session the server no longer knows (an initialize-era session of a
// restarted container) is replaced once; a broken one is dropped, so the next
// call opens a fresh one.
func (r *remote) withSession(ctx context.Context, srv routing.McpServer, cs mcpconf.ContainerSettings, inst instance, fn func(context.Context, *mcp.ClientSession) error) error {
	target, err := r.o.Router.Route(ctx, srv.ContainerID)
	if err != nil {
		return err
	}
	if target.BaseURL == "" {
		return &UnavailableError{Reason: reasonAgentOffline}
	}
	ctx = withRequestAuth(ctx, inst.auth)
	spec := specFor(target, cs, inst)
	open := func(ctx context.Context) (*mcp.ClientSession, error) { return r.open(ctx, spec) }
	for attempt := 0; ; attempt++ {
		s, err := r.pool.get(ctx, inst.poolKey, spec, open)
		if err != nil {
			return err
		}
		err = fn(ctx, s.cs)
		switch {
		case err == nil:
			return nil
		case errors.Is(err, mcp.ErrSessionMissing) && attempt == 0:
			r.pool.drop(inst.poolKey, s)
			continue
		case errors.Is(err, mcp.ErrConnectionClosed) || errors.Is(err, mcp.ErrSessionMissing) || !s.alive():
			r.pool.drop(inst.poolKey, s)
		}
		return err
	}
}

// Tools answers srv's tools from the list cache (remote_cache.go); it never
// lists the server on the request's behalf beyond the throttled refresh.
func (r *remote) Tools(ctx context.Context, p Principal, srv routing.McpServer) ([]Tool, error) {
	cs, err := containerSettings(srv)
	if err != nil {
		return nil, err
	}
	if wait := r.maybeRefresh(ctx, p, srv, cs); wait != nil {
		t := time.NewTimer(r.listWait)
		defer t.Stop()
		select {
		case <-wait:
		case <-t.C:
		case <-ctx.Done():
		}
	}
	return r.lists.tools(srv.ID, r.g.now(), r.o.ListTTL), nil
}

// list asks the container for its tools as p. contacted is false when the
// call never got as far as the router (a refusal or missing credentials), so
// the attempt does not count against the cold-list throttle.
func (r *remote) list(ctx context.Context, p Principal, srv routing.McpServer, cs mcpconf.ContainerSettings) (tools []Tool, contacted bool, err error) {
	inst, refusal, err := r.instance(ctx, p, srv, cs)
	if err != nil {
		return nil, false, err
	}
	if refusal != nil {
		return nil, false, errors.New(resultTextOf(*refusal))
	}
	err = r.withSession(ctx, srv, cs, inst, func(ctx context.Context, s *mcp.ClientSession) error {
		tools = tools[:0]
		for t, err := range s.Tools(ctx, nil) {
			if err != nil {
				return err
			}
			if len(tools) >= maxRemoteTools {
				r.g.logger().WarnContext(ctx, "mcp: a container server lists too many tools; the rest are left out", "code", "mcp.tools_truncated", "server_id", srv.ID, "limit", maxRemoteTools)
				break
			}
			tools = append(tools, toolFromSDK(t))
		}
		return nil
	})
	if err != nil {
		return nil, true, err
	}
	return tools, true, nil
}

func resultTextOf(r Result) string {
	var b strings.Builder
	for _, c := range r.Content {
		b.WriteString(c.Text)
	}
	return b.String()
}
