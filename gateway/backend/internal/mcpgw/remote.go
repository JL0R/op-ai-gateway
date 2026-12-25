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
	"reflect"
	"strings"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// Container servers (MCP Gateway §14.5). The gateway is the MCP client
// of a container server and reaches it only through the agent's workload
// router: Streamable HTTP for transport http, the op-mcp-stdio relay for
// transport stdio. Every request carries the router token as its
// Authorization; identity jwt adds the per-server JWT in mcpAuthHeader; a
// per-user instance is addressed as <base>/u/<key> and gets its environment
// only when the router asks for it. The client's own credential never leaves
// the gateway.

// The request headers the router handles itself (server-agent
// wlrt.HeaderMCPAuthorization, wlrt.HeaderInstanceEnv,
// wlrt.HeaderInstanceAreas, wlrt.RouterErrorHeader).
const (
	mcpAuthHeader       = "X-OP-MCP-Authorization"
	instanceEnvHeader   = "X-OP-Instance-Env"
	instanceAreasHeader = "X-OP-Instance-Areas"
	routerErrorHeader   = "X-OP-Router-Error"
)

// maxInstanceAreasBytes bounds the decoded areas document (server-agent
// wlrt.maxInstanceAreasBytes).
const maxInstanceAreasBytes = 256 << 10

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
	// reasonInstanceEnvTooLarge: the instance environment exceeds what the
	// router accepts.
	reasonInstanceEnvTooLarge = "instance_env_too_large"
)

const (
	defaultListTTL       = 10 * time.Minute
	defaultColdListEvery = 10 * time.Minute
	defaultSessionIdle   = 5 * time.Minute
	// remoteListTimeout bounds one tools/list refresh, a cold start included.
	remoteListTimeout = 5 * time.Minute
	// remoteListWait is how long a tools/list request (or a call to a server
	// never listed) waits, overall, for the first lists of servers that have
	// none; the refreshes go on, and their result reaches the open listen
	// streams as a list change.
	remoteListWait = 10 * time.Second
	// pinnedListRetry is the floor between two list attempts of an always-on
	// container, which the cold-list throttle does not cover.
	pinnedListRetry = 30 * time.Second
	// defaultStartBudget is the header budget when the target names none.
	defaultStartBudget = 10 * time.Minute
	// instanceStoppingPause is the first pause before retrying a request the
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
// allows it), Token the router's bearer token, and Client the client whose
// transport verifies the agent's leaf (the relay upgrade is forced to
// HTTP/1.1). A pooled session is reused while the base URL, token, transport
// and budget are unchanged. StartBudget bounds the wait for each answer's
// headers, a cold start included (0: defaultStartBudget). AlwaysOn says the
// container runs regardless of requests (pinned), so listing it cannot
// cold-start it and the cold-list throttle does not apply.
type RouterTarget struct {
	BaseURL     string
	Token       string
	Client      *http.Client
	StartBudget time.Duration
	AlwaysOn    bool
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

// InstanceVolumes makes the X-OP-Instance-Areas value of a per-user
// instance's volumes ("" for none): asked only when the router creates the
// instance. The volumes are the user's (userID), the same under every
// instance key the user gets; the key names the instance holding them. The
// value holds secrets and never reaches a log.
type InstanceVolumes interface {
	WorkloadInstanceVolumes(ctx context.Context, containerID, userID, instanceKey string) (string, error)
}

// RemoteOptions turn on container servers. Router is required; Minter serves
// identity jwt and Env identity per_user; Volumes (optional) gives a
// per-user instance its volumes. Lookup reads a server by id for the
// list the gateway makes when a server changes (nil: the list waits for the
// first client). ListTTL is how long a list is kept (10 min), ColdListEvery
// how often a stale list may be refreshed, which can cold-start an on_demand
// server (10 min), SessionIdle when an unused client session is closed (5 min).
type RemoteOptions struct {
	Router        RouterAccess
	Minter        TokenMinter
	Env           InstanceEnv
	Volumes       InstanceVolumes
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
// no capability (no roots, sampling or elicitation, MCP Gateway §14.6).
func (r *remote) newClient() *mcp.Client {
	return mcp.NewClient(&mcp.Implementation{Name: ServerName, Version: r.g.o.Version},
		&mcp.ClientOptions{Capabilities: &mcp.ClientCapabilities{}})
}

// sessionSpec is what a pooled session was opened for; a session is reused
// only for an equal spec. The transport, not the client wrapping it, is the
// stable identity of the connection.
type sessionSpec struct {
	endpoint  string
	token     string
	transport http.RoundTripper
	budget    time.Duration
	stdio     bool
}

func (a sessionSpec) equal(b sessionSpec) bool {
	return a.endpoint == b.endpoint && a.token == b.token && a.budget == b.budget && a.stdio == b.stdio &&
		sameRoundTripper(a.transport, b.transport)
}

// sameRoundTripper compares two transports by identity; a transport of an
// incomparable type never equals another (the session is reopened rather than
// the comparison panicking).
func sameRoundTripper(a, b http.RoundTripper) bool {
	if a == nil || b == nil {
		return a == nil && b == nil
	}
	ta := reflect.TypeOf(a)
	if ta != reflect.TypeOf(b) || !ta.Comparable() {
		return false
	}
	return a == b
}

// specFor is the session spec of inst on target.
func specFor(target RouterTarget, cs mcpconf.ContainerSettings, inst instance) sessionSpec {
	base := strings.TrimSuffix(target.BaseURL, "/")
	if inst.key != "" {
		base += "/u/" + inst.key
	}
	budget := target.StartBudget
	if budget <= 0 {
		budget = defaultStartBudget
	}
	spec := sessionSpec{token: target.Token, transport: baseTransport(target.Client), budget: budget}
	if cs.Transport == mcpconf.TransportStdio {
		spec.endpoint, spec.stdio = base+stdioPath, true
		return spec
	}
	spec.endpoint = base + cs.McpPath
	return spec
}

// open connects a new client session for spec.
func (r *remote) open(ctx context.Context, spec sessionSpec) (*mcp.ClientSession, error) {
	rt := &routerTransport{base: spec.transport, token: spec.token, pause: r.stoppingPause, headerBudget: spec.budget}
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
	r.lists.setAlwaysOn(srv.ID, target.AlwaysOn)
	ctx = withRequestAuth(ctx, inst.auth)
	spec := specFor(target, cs, inst)
	open := func(ctx context.Context) (*mcp.ClientSession, error) { return r.open(ctx, spec) }
	for attempt := 0; ; attempt++ {
		s, err := r.pool.get(ctx, inst.poolKey, spec, open)
		if err != nil {
			return err
		}
		err = fn(ctx, s.cs)
		retry := false
		switch {
		case err == nil:
		case errors.Is(err, mcp.ErrSessionMissing) && attempt == 0:
			r.pool.drop(inst.poolKey, s)
			retry = true
		case errors.Is(err, mcp.ErrConnectionClosed) || errors.Is(err, mcp.ErrSessionMissing) || !s.alive():
			r.pool.drop(inst.poolKey, s)
		}
		r.pool.release(s)
		if !retry {
			return err
		}
	}
}

// close ends the container client: the idle sweep stops and every session is
// closed.
func (r *remote) close() { r.pool.close() }

// Tools answers srv's tools from the list cache (remote_cache.go) and never
// waits: a due refresh starts in the background (awaitFirstLists does the one
// bounded wait a tools/list makes for servers without any list). A per-user
// server shows nothing to a principal that can never use it (a service).
func (r *remote) Tools(ctx context.Context, p Principal, srv routing.McpServer) ([]Tool, error) {
	cs, err := containerSettings(srv)
	if err != nil {
		return nil, err
	}
	if !usableBy(p, cs) {
		return nil, nil
	}
	r.maybeRefresh(ctx, p, srv, cs, false)
	return r.lists.tools(srv.ID, r.g.now(), r.o.ListTTL), nil
}

// awaitFirstLists starts the due refreshes of every container server among
// servers at once and then waits, with one overall deadline (listWait), for
// those that wait selects and that have no list yet: their tool list, and,
// when the request wants prompts, resources or templates, the principal's own
// lists of a per_user or jwt server. A server with a last known list is never
// waited for: its list is served and refreshed in the background.
func (r *remote) awaitFirstLists(ctx context.Context, p Principal, servers []routing.McpServer, wait listWait) {
	var waits []chan struct{}
	for _, srv := range servers {
		waits = append(waits, r.firstListWaits(ctx, p, srv, wait)...)
	}
	if len(waits) == 0 {
		return
	}
	t := time.NewTimer(r.listWait)
	defer t.Stop()
	for _, ch := range waits {
		select {
		case <-ch:
		case <-t.C:
			return
		case <-ctx.Done():
			return
		}
	}
}

// firstListWaits starts srv's due refresh and returns what awaitFirstLists
// waits for on its behalf: the pending first tool list of a selected server
// without one and, when the request wants features, the pending first own
// lists of p for a per_user or jwt server. A server that is no usable
// container server gives nothing.
func (r *remote) firstListWaits(ctx context.Context, p Principal, srv routing.McpServer, wait listWait) []chan struct{} {
	if srv.Kind != mcpconf.KindContainer {
		return nil
	}
	cs, err := containerSettings(srv)
	if err != nil || !usableBy(p, cs) {
		return nil
	}
	want := wait.wants(srv)
	features := want && wait.features
	r.maybeRefresh(ctx, p, srv, cs, features)
	if !want {
		return nil
	}
	var waits []chan struct{}
	if ch := r.pendingFirst(srv.ID); ch != nil {
		waits = append(waits, ch)
	}
	if key := featureKey(p, srv, cs); features && key != srv.ID {
		if ch := r.pendingFirst(key); ch != nil {
			waits = append(waits, ch)
		}
	}
	return waits
}

// pendingFirst is the pending refresh of key when no list of it is known yet,
// nil otherwise.
func (r *remote) pendingFirst(key string) chan struct{} {
	if r.lists.known(key) {
		return nil
	}
	return r.lists.pending(key)
}

// list asks the container for its tools, prompts, resources and resource
// templates as p; previous is what the cache holds, kept for a prompt,
// resource or template list that cannot be made. contacted is false when the
// call never got as far as the router (a refusal or missing credentials), so
// the attempt does not count against the cold-list throttle. Only the tool
// list decides success: the other lists are asked for where the container
// advertises the feature (or does not say) and a failure of one keeps the
// previous list.
func (r *remote) list(ctx context.Context, p Principal, srv routing.McpServer, cs mcpconf.ContainerSettings, previous remoteLists) (lists remoteLists, contacted bool, err error) {
	inst, refusal, err := r.instance(ctx, p, srv, cs)
	if err != nil {
		return remoteLists{}, false, err
	}
	if refusal != nil {
		return remoteLists{}, false, errors.New(resultTextOf(*refusal))
	}
	err = r.withSession(ctx, srv, cs, inst, func(ctx context.Context, s *mcp.ClientSession) error {
		var err error
		lists, err = r.collectLists(ctx, srv, s, previous)
		return err
	})
	if err != nil {
		return remoteLists{}, true, err
	}
	return lists, true, nil
}

// collectLists reads the lists of the container behind s (see list): the tools
// where it offers them (an error fails the whole list), and the prompts,
// resources and templates where it offers them, each keeping its previous
// list when it cannot be read. A feature it does not offer has no list.
func (r *remote) collectLists(ctx context.Context, srv routing.McpServer, s *mcp.ClientSession, previous remoteLists) (remoteLists, error) {
	caps := serverCaps(s)
	lists := remoteLists{
		completions:     caps == nil || caps.Completions != nil,
		offersPrompts:   caps == nil || caps.Prompts != nil,
		offersResources: caps == nil || caps.Resources != nil,
	}
	if caps == nil || caps.Tools != nil {
		tools, err := r.collectTools(ctx, srv, s)
		if err != nil {
			return remoteLists{}, err
		}
		lists.tools = tools
	}
	if lists.offersPrompts {
		lists.prompts = collectList(ctx, r, srv, "prompts", s.Prompts(ctx, nil), previous.prompts)
	}
	if lists.offersResources {
		lists.resources = collectList(ctx, r, srv, "resources", s.Resources(ctx, nil), previous.resources)
		lists.templates = collectList(ctx, r, srv, "resource templates", s.ResourceTemplates(ctx, nil), previous.templates)
	}
	return lists, nil
}

// collectTools drains the container's tool list, at most maxRemoteTools tools.
func (r *remote) collectTools(ctx context.Context, srv routing.McpServer, s *mcp.ClientSession) ([]Tool, error) {
	var tools []Tool
	for t, err := range s.Tools(ctx, nil) {
		if err != nil {
			return nil, err
		}
		if len(tools) >= maxRemoteTools {
			r.g.logger().WarnContext(ctx, "mcp: a container server lists too many tools; the rest are left out", "code", "mcp.tools_truncated", "server_id", srv.ID, "limit", maxRemoteTools)
			break
		}
		tools = append(tools, toolFromSDK(t))
	}
	return tools, nil
}

// serverCaps is the capabilities the container advertised, nil when the
// session does not say.
func serverCaps(s *mcp.ClientSession) *mcp.ServerCapabilities {
	if res := s.InitializeResult(); res != nil {
		return res.Capabilities
	}
	return nil
}

// maxRemoteItems caps the prompts, resources or templates taken from one
// server's list.
const maxRemoteItems = 1000

// collectList drains a paginated list of at most maxRemoteItems items. When
// the container could not list it (the failure is logged) the result is
// previous, the list the cache holds.
func collectList[T any](ctx context.Context, r *remote, srv routing.McpServer, what string, seq func(yield func(*T, error) bool), previous []*T) []*T {
	var out []*T
	for item, err := range seq {
		if err != nil {
			r.g.logger().WarnContext(ctx, "mcp: listing a container server's "+what+" failed", "code", "mcp.list_unavailable", "server_id", srv.ID, "error", err)
			return previous
		}
		if len(out) >= maxRemoteItems {
			r.g.logger().WarnContext(ctx, "mcp: a container server lists too many "+what+"; the rest are left out", "code", "mcp.list_truncated", "server_id", srv.ID, "limit", maxRemoteItems)
			break
		}
		out = append(out, item)
	}
	return out
}

func resultTextOf(r Result) string {
	var b strings.Builder
	for _, c := range r.Content {
		b.WriteString(c.Text)
	}
	return b.String()
}
