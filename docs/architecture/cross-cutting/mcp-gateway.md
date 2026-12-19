# MCP Gateway: Endpoint, Protocol Eras, Aggregation and the Call Record

The gateway is the single place through which tools reach AI. It offers **MCP servers** to
external harnesses (Claude Code, Codex, VS Code, Cursor), to the portal chat and to hosted web
search, under the gateway's own identities, rights and accounting. This chapter describes the
core every MCP use goes through: the endpoint, the two protocol eras it speaks, the aggregation
of several servers behind one endpoint, how rights decide what a caller sees, the call record,
and the behaviour on failure.

Decision records:
[ADR-164](../09-architecture-decisions.md#adr-164--web-fetch-and-image-url-inputs-reach-only-public-addresses-pinned-against-rebinding)
(public addresses only for fetched URLs),
[ADR-165](../09-architecture-decisions.md#adr-165--per-token-mcp-access-defaults-to-none-the-effective-set-is-evaluated-live)
(per-token MCP access, the live effective set) and
[ADR-166](../09-architecture-decisions.md#adr-166--the-mcp-endpoint-is-protocol-terminating-on-the-official-sdk-aggregating-with-slug-prefixed-tool-names)
(the protocol-terminating endpoint on the official SDK).

## 1. Intent

- **One identity model for tools.** A caller reaches an MCP server with the same API token it uses
  for models, and the token decides which servers it may use. No MCP server sees the caller's
  token.
- **Discovery through the protocol.** What a caller may use is exactly what its `tools/list`
  shows; there is no separate catalogue to keep in sync.
- **Built-ins without workload servers.** The first servers (web search, image generation and
  editing) run inside the gateway process, so MCP works on an installation without any workload
  server.
- **Every call accounted.** Each `tools/call` leaves one row naming who called which tool on which
  server, how long it took and how it ended, and nothing of its content.

The core lives in one package, `internal/mcpgw`, the only importer of the MCP Go SDK
(`github.com/modelcontextprotocol/go-sdk`, pinned in `go.mod`;
[Architecture Tests](architecture-tests.md)). It imports only `auth` and `routing` among the
gateway's packages and never `gateway` or `portal`: the gateway mounts the routes and hands it
narrow interfaces (`Directory` for the effective set and the module switch, `CallStore` for the
record, one `Builtin` per server kind).

## 2. The endpoint

| Route | Offers | Tool names |
|---|---|---|
| `POST`/`GET`/`DELETE /mcp` | every server in the caller's effective set (the **aggregate endpoint**) | `<slug>_<tool>` |
| `POST`/`GET`/`DELETE /mcp/<slug>` | that one server | the server's own names |

- **Authentication** happens before `mcpgw`: the gateway's HTTP layer accepts only an API token as
  `Authorization: Bearer` and puts the resulting principal (`mcpgw.Principal`: the token, whether
  it holds the full grant, the OAuth client it came through) into the request context.
  `mcpgw.Handler` answers `500` if no principal is there (a wiring fault, never an open door).
  The principal's bearer is never logged (`Principal.LogValue` leaves it out).
- **Module switch.** With the system setting `mcp_enabled` off, every route answers `404
  mcp.not_found`; if the switch cannot be read, `500`.
- **One answer for every absent slug.** `/mcp/<slug>` with an unknown, disabled or ungranted slug
  answers the same `404 mcp.not_found` body, so the endpoint never reveals whether a server exists.
- **The effective set is resolved before the SDK** on every request: a store error answers `500`
  and never falls back to "allow" ([§5](#5-rights-the-effective-set)).
- **Mounting** (`internal/gateway/mcp_endpoints.go`): `/mcp` and `/mcp/` are registered on the public
  mux only (the agent listener has no route), and `handleMCP` hands `mcpgw.Handler` the full path.
  Order of checks: the module switch (`404 mcp.not_found`, answered **before** authentication, so a
  switched-off module reveals nothing; `500` when unreadable), then `Tokens.LookupBearer` on the
  `Authorization` header alone (no session cookie, no `x-api-key`; a miss is `401` with
  `WWW-Authenticate: Bearer realm="op-ai-gateway"` and no `resource_metadata`), then a scope check
  (`gateway:use` for users, `llm:invoke` for services, as for container URLs; `403
  auth.insufficient_scope`), then `mcp_access = none` (`403 mcp.access_none`).
- **Deadlines.** The main listener's 30 s read and write deadlines are lifted for these routes and
  every write (and flush) re-arms a write deadline of `mcpStreamIdleTimeout` (5 min), so a stalled
  reader ends a stream while an idle but healthy one is not cut.
- The SDK runs with `DisableLocalhostProtection` (the gateway sits behind a loopback reverse proxy,
  whose `Host` header would otherwise be refused) and a request-body limit the gateway sets to the
  image-edit upload limit, since `edit_image` accepts `data:` inputs above the SDK's 4 MiB default.

### Re-check of open streams

An open request (an SSE response, a `subscriptions/listen` stream) re-checks every
`mcpRecheckEvery` (60 s), the same shape as a container session. It ends, by cancelling the request
context, when the bearer no longer resolves to the admitted token (`RecheckBearer`, side-effect
free, with a failed read treated as a refusal), when the token lost its scope or has `mcp_access =
none`, when the module is off or unreadable, or when the effective set no longer holds: a
`/mcp/<slug>` stream ends when the slug left the set, an aggregate `/mcp` stream ends when the set
is empty. A merely changed, non-empty set keeps the aggregate stream and is signalled as
`tools/list_changed` through `NotifyChanged`. This backstops a missed in-process change hook within
a minute; after a hooked change it can add one duplicate notification, which only costs the client a
re-list. The module switch itself is read through the portal's 5 s cache.

The portal's change hook (`SetMcpChangedHook`) is wired by `cmd/gateway` to `Server.NotifyMcpChanged`,
which forwards to `mcpgw.NotifyChanged`.

**Marker header.** `X-OP-MCP-Source` marks a request an in-process caller sends on the loopback.
`serveWith` removes it from every request that does not carry the internal secret, and nginx blanks
it like the other internal `X-OP-*` headers.

## 3. Protocol eras

One **stateless** SDK handler (`StreamableHTTPOptions.Stateless`) serves every revision. The SDK
accepts 2026-07-28 only in stateless mode, and stateless mode is a per-handler switch, so one
handler for both eras is the only way to serve both without a dispatcher that parses bodies ahead
of the SDK ([ADR-166](../09-architecture-decisions.md#adr-166--the-mcp-endpoint-is-protocol-terminating-on-the-official-sdk-aggregating-with-slug-prefixed-tool-names)).

| Client revision | What it gets |
|---|---|
| 2026-07-28 | the native stateless protocol: `server/discover`, per-request `_meta` (protocol version, client info, capabilities), and `subscriptions/listen` with live `notifications/tools/list_changed` |
| 2025-11-25, 2025-06-18, 2025-03-26, and 2024-11-05 over Streamable HTTP | `initialize` answered **without** an `Mcp-Session-Id`, `405` on `GET` and `DELETE` (those revisions make sessions and the GET stream optional for a server); `tools/list` and `tools/call` work fully, but there are no live list changes: a client sees a change on its next `tools/list` |
| any other revision | refused by the SDK: an older unknown `Mcp-Protocol-Version` with `400`, a newer one with JSON-RPC `-32022` and the supported list, from which a client negotiates down |

- The old two-endpoint HTTP+SSE transport of 2024-11-05 is not offered; it was superseded in March
  2025 and current harnesses speak Streamable HTTP.
- `initialize` and `server/discover` report the server info `op-ai-gateway-mcp` with the gateway's
  version and the capability `tools` with `listChanged: true`, and nothing else (no prompts,
  resources or logging).
- For 2026-07-28 the SDK checks that the mirrored headers (`Mcp-Method`, `Mcp-Name`) match the body
  and refuses a mismatch (`-32020`) before dispatch. The gateway names and authorizes a call from
  the body only.
- Each request builds its own `*mcp.Server` holding only the request's effective tools, so a name
  outside the set gets the SDK's own unknown-tool error.
- **Listen streams.** A receiving middleware registers the `ServerSession` of every
  `subscriptions/listen` request with its principal and the server ids its endpoint reached, for as
  long as the stream is open. `Gateway.NotifyChanged(Change)` (asynchronous, never blocking its
  caller on a slow stream) signals `tools/list_changed` through `ServerSession.NotifyToolListChanged`
  to the streams a change affects: a change for all, one naming the stream's token, or one naming
  a server in the stream's effective set **before or after** the change (the set is re-read, so a
  newly linked server reaches the streams that gain it). A failed re-read counts as affected: a
  spurious list change costs the client one `tools/list`.

## 4. Aggregation and naming

- On `/mcp` a tool is named `<slug>_<tool>` (`websearch_web_search`, `images_generate_image`).
  `PrefixName` keeps names in the spec's set `[A-Za-z0-9_.-]` and at most 128 characters; a tool
  whose prefixed name would break either rule is left out of the list and logged
  (`mcp.tool_name_too_long`). A tool whose input schema is not an object schema is left out too
  (`mcp.tool_schema_invalid`). Portal slugs (`[a-z0-9-]{2,32}`) never contain `_`, so
  `SplitName` (at the first `_`) inverts the prefix.
- `tools/list` is in a deterministic order: by slug, then by tool name. The list varies with the
  authorization presented, as the spec allows.
- `tools/call` dispatches against the **current** effective set: a name that does not split, a
  slug outside the set and a tool the server does not offer all get the same unknown-tool error.
- `/mcp/<slug>` offers the server's tools unprefixed.
- **In-process use.** The portal chat and hosted web search use the same catalogue without HTTP:
  `Gateway.ListTools(ctx, principal, serverIDs)` (the effective set intersected with `serverIDs`;
  nil or empty means no tools, `AllServers` means every effective server; each tool with its
  server's approval setting) and `Gateway.CallTool(ctx, principal, endpoint, name, args)`, with the
  same rate limit and call record. With the MCP module off, or its switch unreadable, `ListTools`
  is empty and every call is refused with the unknown-tool result.

## 5. Rights: the effective set

What a principal may call is its **effective server set**, read live on every request and every
call from the portal (`McpEffectiveServers`;
[Security: MCP access per token](security-auth-rbac.md#mcp-access-per-token)):

- a server is **granted** to a principal through a resource group linked to the server that the
  principal is provisioned into; system scope has no bypass;
- the token's `mcp_access` narrows the grant: `none` (the default) is empty, `all` is the granted
  set, `selected` is the granted set intersected with the token's stored selection;
- the portal chat session holds no token record and gets the full granted set
  (`Principal.FullGrant`);
- only enabled servers count (`mcpgw` drops a disabled one again, defensively).

There is no cache: disabling a server, unlinking a group or changing a token's selection applies to
the next request, and to open listen streams through a list change.

## 6. Rate limit and call record

- **Rate limit.** Each call is limited per server instance and per principal (`user:<id>` or
  `service:<id>`) over a sliding 60-second window. The limit is the instance setting
  `calls_per_minute` (default 30, range 1 to 600). Over the limit the call is answered with the tool
  error `rate_limited: retry after <n> s` and does not reach the server.
- **Call record.** Every `tools/call`, on the endpoint or in-process, writes one `mcp_tool_calls`
  row ([Data Model](../reference/data-model.md#mcp-gateway)): `server_id`, `server_slug`, `tool`,
  the principal (`user_id` or `service_id`, `token_id`, `project_id`, the OAuth client), `endpoint`
  (`aggregate`, `server`, `chat`, `hosted_responses`, `hosted_messages`), `duration_ms`, `outcome`
  and `error_code`, and the client's name and version (cut to 64 bytes).

  | Outcome | When | `error_code` |
  |---|---|---|
  | `ok` | the tool answered | empty |
  | `tool_error` | the tool answered with a tool error | the tool's code |
  | `refused` | unknown name, slug outside the set, module off | `unknown_tool` (with an empty `server_id`) |
  | `rate_limited` | over `calls_per_minute` | `rate_limited` |
  | `upstream_error` | the server implementation failed (and, defensively, a call that ended without an outcome, which no path produces today) | `upstream_error` |

  Client name and version come from each request's `_meta` on 2026-07-28; an initialize-era client
  names itself only in `initialize`, so its call records carry them empty.
- **No arguments and no results** are stored or logged (queries can be sensitive).
- Each call also produces an OTel span `mcp.tools/call` (attributes `mcp.server_slug`, `mcp.tool`,
  `mcp.outcome`) and the structured log line `mcp tool call`, both without arguments.
- A failure to store the record is logged and never fails the call.

## 7. Failure behaviour

| Failure | Behaviour |
|---|---|
| store error while resolving the effective set | `500` on the endpoint, an error to an in-process caller; never "allow" |
| `mcp_enabled` unreadable | `500` on the endpoint; off (empty list, refused calls) in-process |
| a server implementation fails (provider down) | the tool error `upstream_error`; the MCP request itself succeeds, as the spec intends for tool failures; the cause is logged, not sent |
| a server's tool listing fails | that server offers no tools on this request; logged (`mcp.tools_unavailable`) |
| a server is disabled, deleted or unlinked between list and call | the next call is unknown-tool (`refused`); open listen streams get a list change |
| the module is switched off, a token is disabled or loses MCP access, the grant is unlinked, or a read fails while a stream is open | the 60 s re-check ends the stream; the client reconnects and meets the normal refusal |
| gateway restart | no MCP session state exists, so clients of every revision continue; only open `subscriptions/listen` streams drop, and clients reopen them |
