# MCP Gateway: Endpoint, Built-in and Container Servers, Portal Chat Tools and OAuth

The gateway is the single place through which tools reach AI. It offers **MCP servers** to
external harnesses (Claude Code, Codex, VS Code, Cursor), to the portal chat and to hosted web
search, under the gateway's own identities, rights and accounting. This chapter describes the
core every MCP use goes through: the endpoint, the two protocol eras it speaks, the aggregation
of several servers behind one endpoint, how rights decide what a caller sees, the call record,
and the behaviour on failure; then the servers and callers built on it: the built-in web search and
image servers, the built-in file server, hosted web search, container servers, tool calling in the portal chat and the OAuth
browser login for MCP clients.

Decision records:
[ADR-164](../09-architecture-decisions.md#adr-164--web-fetch-and-image-url-inputs-reach-only-public-addresses-pinned-against-rebinding)
(public addresses only for fetched URLs),
[ADR-165](../09-architecture-decisions.md#adr-165--per-token-mcp-access-defaults-to-none-the-effective-set-is-evaluated-live)
(per-token MCP access, the live effective set) and
[ADR-166](../09-architecture-decisions.md#adr-166--the-mcp-endpoint-is-protocol-terminating-on-the-official-sdk-aggregating-with-slug-prefixed-tool-names)
(the protocol-terminating endpoint on the official SDK) and
[ADR-167](../09-architecture-decisions.md#adr-167--built-in-image-tools-run-as-the-callers-image-request)
(the built-in image tools run as the caller's image request),
[ADR-168](../09-architecture-decisions.md#adr-168--the-gateway-executes-clients-hosted-web-search-for-non-vendor-targets-switched-per-token)
(hosted web search for non-vendor targets),
[ADR-169](../09-architecture-decisions.md#adr-169--container-mcp-servers-are-reached-through-the-router-with-a-moved-jwt-header-per-user-instances-are-keyed-by-credentials-version)
(container servers through the router, per-user instance keys),
[ADR-170](../09-architecture-decisions.md#adr-170--the-agent-bridges-stdio-mcp-servers-as-a-raw-message-relay-one-relay-per-instance)
(the stdio relay),
[ADR-171](../09-architecture-decisions.md#adr-171--es256-per-server-jwts-with-a-published-jwks-and-env-injected-keys)
(per-server JWTs),
[ADR-172](../09-architecture-decisions.md#adr-172--chat-tool-approval-is-set-per-server-with-a-per-chat-override-waiting-is-not-a-run)
(chat tool approval) and
[ADR-173](../09-architecture-decisions.md#adr-173--oauth-grants-inherit-live-from-a-parent-api-token-and-are-valid-only-on-mcp)
(OAuth grants inheriting from a parent token).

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
[Architecture Tests](architecture-tests.md)). It imports only `auth`, `mcpconf` and `routing` among the
gateway's packages and never `gateway` or `portal`: the gateway mounts the routes and hands it
narrow interfaces (`Directory` for the effective set, the granted set and the module switch, `CallStore` for the
record, one `Builtin` per built-in server kind, and `RemoteOptions` for the container servers,
[§14.5](#145-reaching-the-container)).

## 2. The endpoint

| Route | Offers | Tool names |
|---|---|---|
| `POST`/`GET`/`DELETE /mcp` | every server in the caller's effective set (the **aggregate endpoint**) | `<slug>_<tool>` |
| `POST`/`GET`/`DELETE /mcp/<slug>` | that one server | the server's own names |

- **Authentication** happens before `mcpgw`: the gateway's HTTP layer accepts only an API token or an
  OAuth access token ([§17](#17-oauth-browser-login-for-mcp-clients)) as `Authorization: Bearer` and puts the resulting principal (`mcpgw.Principal`: the token, whether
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
  switched-off module reveals nothing; `500` when unreadable), then the bearer of the
  `Authorization` header alone (no session cookie, no `x-api-key`): an `opmcp_at_` token through
  `Portal.ResolveOAuthAccessToken` for the request's resource (`500 mcp.internal_error` when that read
  fails), any other through `Tokens.LookupBearer`. A miss is `401` with `WWW-Authenticate: Bearer
  resource_metadata="<base>/.well-known/oauth-protected-resource[/mcp/<slug>]", scope="mcp"` when a
  public base URL is configured (a path that is no valid slug names the `/mcp` document), and with
  the plain `Bearer realm="op-ai-gateway"` without one, since the OAuth endpoints then answer `409`.
  Then a scope check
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
free, or the OAuth resolution with its live parent-token read; a failed read is treated as a
refusal), when the token lost its scope or has `mcp_access =
none`, when the module is off or unreadable, or when the effective set no longer holds: a
`/mcp/<slug>` stream ends when the slug left the set, an aggregate `/mcp` stream ends when the set
became empty. A merely changed, non-empty set keeps the aggregate stream and is signalled as
`tools/list_changed` through `NotifyChanged`; so is an aggregate stream whose set was empty from the
start (`mcp_access: all` before the first grant), which stays open and hears the change when its first
server is linked instead of being closed and reopened every minute. This backstops a missed in-process change hook within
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
  version (`dev` while the gateway carries no build version) and the capability `tools` with
  `listChanged: true`. Prompts, resources and completions
  are added only where a container server offers them ([§14.6](#146-prompts-resources-and-completions)),
  never subscriptions; there is no logging.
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
  set, `selected` is the granted set intersected with the token's stored selection; widening it (or
  adding to the selection) needs a portal session or an admin-scope bearer, never an inference-only
  bearer (`403 portal.principal_forbidden`);
- the portal chat session holds no token record and gets the full granted set
  (`Principal.FullGrant`);
- only enabled servers count (`mcpgw` drops a disabled one again, defensively).

There is no cache: disabling a server, unlinking a group or changing a token's selection applies to
the next request, and to open listen streams through a list change.

### Server instances and who manages them

These are deliberate design decisions; keep them when simplifying.

- **Server entries** (`mcp_servers`, [Data Model](../reference/data-model.md#mcp-gateway)): `id`,
  `slug`, `name`, `description`, `kind` (`builtin_web_search`, `builtin_images`, `builtin_files`, `container`),
  `enabled`, `settings` (a JSON document per kind whose secret values are stored in the `enc:` scheme
  and shown only as `<key>_set`) and timestamps. The **slug** is 2 to 32 characters of `[a-z0-9-]`
  (`400 mcp.slug_invalid`), unique (`409 mcp.slug_taken`) and **immutable** after creation
  (`400 mcp.slug_immutable`). It has no underscore, so a prefixed name `<slug>_<tool>` splits
  unambiguously at the first `_` ([§4](#4-aggregation-and-naming)). The kind cannot change either.
- **Several instances per kind** are supported on purpose: for example "Web search (intranet)" in
  allowlist mode linked to one group and "Web search (open)" in blocklist mode linked to another. Each
  instance has its own settings, rate limit, approval default and resource-group links; nothing in the
  code assumes one instance per kind.
- **`save_to` (web search and images).** The tools that produce a file (`web_fetch`, `generate_image`,
  `edit_image`) can write their result into the caller's file area (`filesrc.Saver`, implemented by the
  gateway's `fileSources.Save`), and `edit_image` can read its sources from it (`filesrc.Resolver`,
  `fileSources.Resolve`). The instance setting `save_to` (`mcpconf.SaveToOf`; `400 mcp.settings_invalid`
  for any other value) governs the instance's file-area access in **both directions**, saves and area-path
  sources alike:
  - `files_rules` (the default) holds that access to the rules of the files server: the caller needs an
    effective, enabled `builtin_files` server (`Directory.McpEffectiveServers`), else a save is refused
    `files.not_granted` ("saving needs access to a files server") and an area-path source likewise
    ("reading a file-area path needs access to a files server"); a directory error never allows. A save
    also waits for an approval when that server's `write` tool needs one ([§16.3](#163-approval); with the
    files default `required`, the approval card appears); a read asks nothing more than a files `read`
    would. So a principal deliberately given no files server (an API token narrowed to the images server,
    an agent template without the files server, a group with the files module on but no files server)
    reaches no area file through these tools. The image tools check the grant of a `save_to` before the
    image request ([§9.3](#93-generate_image)), so a save that cannot happen bills no generation.
  - `area_rights` lets the area's rights alone decide: no files server grant and no approval of its own
    (the tool's own `approval` still applies). An admin who picks it lets every caller of the instance
    write into each root it can write to and read from each root it can read, without a files server and
    without being asked; the roots, their read-only state and the area's rights are unchanged. The portal
    editor says so under the select.

  A chat reference (`blob_…`) and a `data:` URL are no area access and are never gated by the setting. The
  files tools' own `write` with a `source` resolves it under the files rules: its caller holds the files
  grant those rules ask for.

  Either way a save goes through `files.Create`, the write tool's own path for a new file: the same roots
  (with the call's chat), the same refusals (`files.read_only`, `files.invalid_path`, `files.not_found`, a
  root without an area gets one), the path taken as given, the writer named as the files tools name it,
  and **never an overwrite**: an existing path is `files.exists`, and the area write carries an empty base
  version, so a file that appears at the path between that check and the commit stays as it is while the
  save is stored as a conflict copy next to it (the save answers the copy's path). A save writes at most the
  chat blob cap (20 MiB, `files.too_large`). The grant is checked for the call's principal (in a chat, the
  run's principal, a run-as token when one is set), as the files server's own calls are. The portal editor
  shows the setting for the web search and images kinds.
- **Managing built-in instances** (create, edit, delete, enable or disable, link into resource
  groups) needs the **admin scope** (`requireMcpAdmin`; `403 portal.principal_forbidden`). Container
  servers are managed with the workload right on their workload server, as container definitions are
  ([§14.2](#142-who-manages-and-who-sees)). Calling is never a management right: it comes only from
  resource-group links (above), with no bypass for system scope.
- **The module switch `mcp_enabled` is independent of `workload_enabled`** (default off). The built-in
  servers run inside the gateway process and work on an installation without any workload server, so
  MCP must not depend on the workload module; only container servers need both switches on.

## 6. Rate limit and call record

- **Rate limit.** Each call is limited per server instance and per principal (`user:<id>` or
  `service:<id>`) over a sliding 60-second window. The limit is the instance setting
  `calls_per_minute` (default 30, range 1 to 600). Over the limit the call is answered with the tool
  error `rate_limited: retry after <n> s` and does not reach the server. Calls refused as unknown
  tool (no server) count per principal against a limit of their own (30 a minute, under the pseudo
  server id `""`, endpoint and in-process together); over it they get the same `rate_limited` tool
  error and **no call record and no log line**, so a caller looping random names cannot write
  unbounded rows.
- **Call record.** Every `tools/call` the gateway dispatches or refuses itself, on the endpoint or
  in-process, writes one `mcp_tool_calls` row ([Data Model](../reference/data-model.md#mcp-gateway)): `server_id`, `server_slug`, `tool`,
  the principal (`user_id` or `service_id`, `token_id`, `project_id`, the OAuth client), `endpoint`
  (`aggregate`, `server`, `chat`, `hosted_responses`, `hosted_messages`, `codex_alpha_search` ([§19](#19-codex-standalone-web-search): Codex's standalone search, recorded without a client name or version)), `duration_ms`, `outcome`
  and `error_code`, and the client's name and version (cut to 64 bytes).

  | Outcome | When | `error_code` |
  |---|---|---|
  | `ok` | the tool answered | empty |
  | `tool_error` | the tool answered with a tool error | the tool's code |
  | `refused` | unknown name, slug outside the set, module off; for hosted web search an instance outside the granted set | `unknown_tool` (with an empty `server_id`) |
  | `rate_limited` | over `calls_per_minute` | `rate_limited` |
  | `upstream_error` | the server implementation failed (and, defensively, a call that ended without an outcome, which no path produces today) | `upstream_error` |

  Client name and version come from each request's `_meta` on 2026-07-28; an initialize-era client
  names itself only in `initialize`, so its call records carry them empty. A `tools/call` the SDK
  refuses before dispatch (a `-32020` header mismatch, [§3](#3-protocol-eras), or a malformed
  request) never reaches the gateway's middleware, so it writes no call record; neither does an
  unknown-tool call over its limit (above).
- **No arguments and no results** are stored or logged (queries can be sensitive).
- Each call also produces an OTel span `mcp.tools/call` (attributes `mcp.server_slug`, `mcp.tool`,
  `mcp.outcome`) and the structured log line `mcp tool call`, both without arguments.
- A failure to store the record is logged and never fails the call.
- **Retention.** A sweeper in the gateway process (every store driver, the RAM dev store included) deletes `mcp_tool_calls` rows
  older than the system setting `mcp_call_retention_days` (default 90, range 1 to 3650; a write
  outside the range is `400 system.mcp_call_retention_days_invalid`, an unset or invalid stored value
  reads the default). It runs once a day, re-reads the setting on every pass, so a change applies at
  the next pass without a restart, and logs and swallows errors. A second sweeper deletes expired
  image ids every hour ([§9.5](#95-image-ids)). Both run whether or not the module is switched on, so
  rows from an earlier enabled period still age out.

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
| a container server cannot be reached (agent offline, start timeout, instance limit, force stop, …) | the tool error `container_unavailable: <reason>`; the list keeps the last known tools ([§14.5](#145-reaching-the-container)) |

## 8. The built-in web search server

Kind `builtin_web_search`, in `internal/mcpgw/websearch` (it implements `mcpgw.Builtin` and never
imports the MCP SDK). It serves two tools: `web_search` ([§8.2](#82-web_search-and-the-domain-filter)) and
`web_fetch` ([§8.5](#85-web_fetch)). The package imports only `mcpgw`, `mcpconf`, `routing`,
`safefetch`, `mcpgw/filesrc` (the `Saver` of `save_to`) and `mcpgw/files` (`ToolErrorOf`, to name a
refused save as the files tools do).

### 8.1 Providers

| Provider | Request | Credential |
|---|---|---|
| `searxng` | `GET <searxng_url>/search?q=…&format=json` (JSON output must be enabled on the instance) | optional `searxng_auth_header`, sent as `Authorization` |
| `brave` | `GET https://api.search.brave.com/res/v1/web/search?q=…&count=…` | `brave_api_key`, sent as `X-Subscription-Token` |
| `duckduckgo` | `GET https://duckduckgo.com/?q=…` and its results script `https://links.duckduckgo.com/d.js?…`; fallback `POST https://html.duckduckgo.com/html/` ([§8.4](#84-the-duckduckgo-provider)) | none |

- **Plain client, 15 s timeout per request** (a DuckDuckGo search also has one 15 s budget in total,
  [§8.4](#84-the-duckduckgo-provider)). Provider requests go through a plain `http.Client`, not the
  public-address client of ADR-164: the provider URL is operator-set, so a SearXNG on the mesh is
  reachable. The client keeps no cookies and follows a redirect only within the host it was sent to
  and never from `https` to `http`, so the key or auth header never reaches another host and is never resent in clear.
- **Freshness** (`day`, `week`, `month`, `year`) maps to SearXNG `time_range` (`day`, `week`,
  `month`, `year`), Brave `freshness` (`pd`, `pw`, `pm`, `py`) and DuckDuckGo `df` (`d`, `w`, `m`,
  `y`). Titles and snippets are stripped of markup.
- **Errors.** `401` and, for Brave, `403` are `provider_auth_failed`; a SearXNG `403` is `provider_unavailable` (it usually means the instance's JSON output format is disabled, and the gateway logs that hint); `429` is `provider_rate_limited`, any other
  failure (other status, network error, timeout, unreadable answer) is `provider_unavailable`; DuckDuckGo
  adds `provider_blocked`. They become a tool error carrying the code and nothing else: the provider
  body is neither returned nor logged, and no secret is ever logged.
- **Secrets** are opened per call (`mcpconf.OpenSecrets` with the capture cipher) and live only in
  that call.

### 8.2 `web_search` and the domain filter

- **Arguments:** `query` (1 to 400 characters), `count` (at least 1, capped at the instance's
  `max_results`, which is also the default), `freshness`. A value out of range or malformed
  arguments are the tool error `invalid_arguments`. An unknown field is ignored, and no built-in
  tool's schema sets `additionalProperties`: hosted search and the portal chat pass a model's
  arguments on as they are, and a stray field must not fail the call.
- **The provider is asked for up to twice the count** (at most 20), because filtering drops hits.
- **Narrowing.** In allowlist mode with 1 to 10 domains the query gets ` (site:a.com OR site:b.com)`
  appended (the host only, listed once, even for an entry with a path prefix: the post-filter enforces the path); with more than 10 it is left unchanged, and a blocklist never changes it. An empty
  allowlist reaches nothing, so no provider call is made.
- **Post-filtering is the guarantee.** Every hit whose scheme is not `http` or `https` is dropped, and every other hit is checked against the instance's filter and against
  `mcpconf.ExtraFilters(ctx)` (the client's extra narrowing, which can only add restrictions) through
  `mcpconf.AllowsAll`, in both modes, whatever the provider did with `site:`.
- **Host matching is robust, path prefixes are best effort.** A URL with userinfo is dropped; the host
  is case-folded, stripped of a trailing dot and compared in IDNA form, the port is ignored and the
  decoded path is cleaned (`%2e%2e` is resolved) before a prefix is compared. Blocklist path prefixes
  are best effort (case-sensitive, matched per path segment): a blocklisted path is not a security
  boundary against a server that serves the same content under another spelling of the path.
- **Result.** One text block with a numbered list (`1. Title`, the URL, the snippet cut to 300
  characters) and no `structuredContent` on the wire. For in-process callers `Result.Structured` holds
  the surviving `[]Hit`; hosted web search reads it through `CallServerTool`.

### 8.3 The test button

`POST /api/portal/mcp-servers/{id}/test` (admin) runs one search against the instance's provider with
the stored settings or, when the body `{"settings": {…}}` carries the unsaved form values, with those (a
secret key absent from the body keeps the stored value, `""` clears it). It answers `200 {"ok":true}`
or `200 {"ok":false,"error_code":"provider_…"}` (`503 mcp.test_unavailable` if the test is not wired, which a running gateway never is); a failed test does not block saving. The merged settings
exist in memory for the call only and nothing of them is stored or logged. A test of a DuckDuckGo
instance counts against the self-throttle below.

### 8.4 The DuckDuckGo provider

A keyless provider that reads DuckDuckGo's web pages, **unreliable by nature** and an opt-in the portal
marks as "no guarantee, may stop working at any time". Whether DuckDuckGo's terms allow this use is
for the operator to judge.

DuckDuckGo answers a client that names itself honestly with a bot challenge (HTTP `202` and the
`anomaly-modal` page), even on the bare HTML page, so the provider requests its pages the way the
open-websearch project does (`duckduckgo.go`, `duckduckgo_script.go`):

- **Primary path: the results script.** `GET https://duckduckgo.com/?q=…&t=h_&ia=web` (plus `df`) with
  a Chrome User-Agent and the request headers a browser sends with it (`Sec-Ch-Ua*`, `Sec-Fetch-*`,
  `Referer: https://duckduckgo.com/`, `Accept-Language: en-US`). The page names its preloaded results
  script (a `link rel="preload"`, the `deep_preload_script` element, or the URL in the markup). Only a
  URL on `https://links.duckduckgo.com` with the path `/d.js` and no userinfo is followed, so the page
  can never send the gateway elsewhere. The script answers JSONP
  (`DDG.pageLayout.load('d', [...])`); each entry's `t`, `u` and `a` become title, URL and snippet
  (markup stripped), the "next page" entry (`n`) is skipped and an entry without an absolute
  `http(s)` URL is no hit. A second page is read when the first did not bring the requested count,
  never more than two; its offset `s` counts the first page's entries, as DuckDuckGo does.
- **Fallback: the HTML page.** When the primary path fails or brings no hit, the query is posted as a
  form to `https://html.duckduckgo.com/html/`, as that page's own search form does, with the
  User-Agent `Apifox/1.0.0 (https://apifox.com)` that open-websearch sends there, and the result list
  is parsed.
- **No cookies, no solving.** No cookie is kept between requests, no proxy is rotated and no challenge
  is ever answered.
- **One time budget.** After its throttle slot a search has 15 s in total (the provider timeout), of
  which the primary path may use half, so a hanging result page still leaves the fallback time. A
  search makes at most three requests: the result page and one or two script pages, or the result
  page, one script page and the fallback.
- **Self-throttling**, shared by all instances in the process: at most one search per 2 s and 20 per
  minute. A search waits for its slot for up to 10 s, then fails with `provider_rate_limited`.
- **Blocks.** A challenge page (the `anomaly-modal` markup) or an HTTP `202`, `403` or `429` on the
  fallback is `provider_blocked`, never an empty result. A `202`, `403` or `429` on the primary path
  is a block too when the fallback then fails in any way; when the fallback brings hits, it is not.
  After a block the provider backs off for 10 minutes and every call fails fast with
  `provider_blocked` and without a request. A caller that goes away ends the search without the
  fallback and without a block. The time of the last block is shown
  on the instance (`provider_blocked_at`, read through `websearch.DuckDuckGoLastBlock`).
- **The parsers** are covered by recorded fixture pages (results, challenge, no container) and by a
  local stand-in for the result page, the results script and the HTML page. A fallback page with no
  result container at all is `provider_unavailable`, not "no results", so a layout change stays
  visible; a container with no result is an honest empty list. A search takes one slot of the
  self-throttle, whatever the number of its requests.

### 8.5 `web_fetch`

Fetches one page and returns its main content as text, or any other type as a file.

- **Arguments:** `url` (`http` or `https`, no userinfo, at most 2048 characters; anything else is
  `invalid_url`), `max_length` (characters returned, 500 to 50000, default 10000), `start_index`
  (default 0, not negative) and `save_to` (optional, a file-area path); a value out of range is
  `invalid_arguments`. A `save_to` that is not a string or not an absolute area path is
  `invalid_arguments`, and on a gateway without a saver (no file backend) every `save_to` is
  `files.module_disabled`; both are refused before anything is fetched. An empty `save_to` saves
  nothing.
- **Checks before every hop** (the first request and each of at most 5 redirects): the scheme, the
  instance's filter together with `mcpconf.ExtraFilters(ctx)`, and the public-address rule of
  ADR-164 (`internal/safefetch`: the dialer resolves once, refuses the hop if any answer is not
  public and connects to exactly the checked address; the gateway's own listen addresses are
  refused too). A refused hop is a tool error with the code `blocked_by_filter`,
  `address_not_public` or `too_many_redirects` and a fixed sentence; the resolved address never
  appears in the result or the log. Any other failure is `fetch_failed` with a short cause in the detail (`the server answered
  HTTP 404`, `timeout`, `the connection failed`, `could not decode the page`), never the error text,
  an address or a response body. A redirect to a URL that is not `http(s)` or carries userinfo is
  `invalid_url` with its own sentence. Any port is allowed on a public address.
- **Request:** `GET` with the User-Agent `op-ai-gateway-web-fetch/<version>`, a 20 s timeout for
  the whole call, no cookies, no `Authorization`, no proxy and no forwarded headers.
- **Download cap.** The body is read through `io.LimitReader` at the instance's `fetch_max_bytes`
  (64 KiB to 20 MiB, default 5 MiB). A larger text body is cut there, not refused, and the text ends
  with `[download truncated at the size limit]`; a larger binary body is refused `fetch_failed: the
  file is larger than fetch_max_bytes (N bytes)`, since a cut file is no file. safefetch's own
  `MaxBytes` stays 0.
- **Content.** `text/html` and `application/xhtml+xml` are converted to Markdown; `text/plain`,
  `text/markdown` and JSON (`application/json`, `+json`) pass through; a response without a
  Content-Type is sniffed. Anything else (PDF, images, archives, `text/csv`, SVG, ...) is binary and
  returned as a file (see Result). The
  charset comes from the `Content-Type` header, else a `<meta>` tag, else sniffing
  (`golang.org/x/net/html/charset`); invalid UTF-8 becomes U+FFFD, and control characters (C0 other than tab and line feed, DEL, and C1 such as the 8-bit CSI) are removed
  from every returned text.
- **HTML to Markdown** (`HTMLToMarkdown`, in-house on `golang.org/x/net/html`). The main content is
  the first `<main>`, else the first `<article>`, else the `<body>` without `header`, `footer` and
  `aside`; the search for `<main>`/`<article>` skips every dropped subtree (a `<main>` in a
  `<template>`, an `<article>` card in an `<aside>` or `<nav>`, a `hidden` element), so inert markup
  never replaces the page. A page the parser rejects (nested beyond its depth limit) falls back to
  its tag-stripped text. `script`, `style`, `noscript`, `template`, `svg`, `iframe`, `nav`, `form`, `aside`,
  buttons, inputs and `hidden` elements are always dropped. Headings become `#`, lists `- ` or
  `1. ` (nested by indentation), links `[text](absolute-url)` (only `http` and `https`; fragment,
  `mailto:` and `javascript:` links keep their text), `strong` and `em` `**` and `*`, inline code
  backticks, `pre` a fenced block (with the `language-` class as info string), a table a pipe table
  (first row as header, padded to the widest row; at most 64 cells per row; `|` escaped), a `<br>` a line break; images contribute nothing.
- **Bounded conversion.** One conversion costs bounded work whatever the page: at most 2 MiB of
  decoded HTML reach the parser, the Markdown stops at 1 MiB, and either cut ends the text with
  `[page truncated at the conversion size limit]` (paging then works on the cut text). Quote and
  list prefixes are passed down and each line is written once, so deep nesting costs its prefixes
  only; links, code and emphasis are marked up to 16 levels deep, deeper ones keep their text. A page
  on which the parser would clone more than about a million reopened formatting elements (a closed
  paragraph around hundreds of open `<b>`, repeated) is converted to its tag-stripped text instead.
  At most 2 conversions run at once in the process; a call waits for a slot within its own
  timeout.
- **Paging** counts characters (runes) of the converted text. When more follows, the result ends
  with `[content truncated: call web_fetch again with start_index=N to continue]`. A `start_index`
  beyond the end returns an empty page with the line `[no content at start_index=N; the text has M
  characters]` (and no continue trailer). Pages are not cached: each call fetches again.
- **Result:** for a text kind, one text block `URL: <final url>`, `Title: <title>`, a blank line,
  then the page. The title is the `<title>` of an HTML page and empty otherwise. For a binary type,
  one text block of lines `url: <final url>`, `content_type: <type>`, `bytes: <n>` (and `name:
  <file name>` when a `Content-Disposition` header names one: the decoded `filename*` when present
  (RFC 6266), else `filename`, cut to its base name and dropped unless `mcpgw.ValidFileName` accepts it),
  followed by an embedded `resource` block with the bytes, the type and the final URL as its URI. The
  block's `Name` (no wire form) is that file name, so the chat and an agent session keep a
  `/download?id=5` answered with `filename="report.pdf"` as `report.pdf`; without one the URI names it. The type is the response's media type without parameters, lower-case
  (`mcpgw.FileMediaType`; sniffed when the header is missing). An empty body has no resource block.
  The resource is what every caller receives: the portal chat keeps it as a file of the chat and
  gives the model a reference ([§15](#15-tool-calling-in-the-portal-chat-the-document-format)), an
  agent session in a chat gets the same ([§18](#18-run-tokens-on-mcp-and-approval-for-agents)), and
  an `/mcp` caller without a chat receives the bytes inline. Hosted web search (`open_page`, Codex
  standalone search) passes on the text blocks only, so its model sees the lines, never the bytes.
- **Annotations.** `web_fetch` is not marked read-only, since `save_to` writes into the file area and a
  plain `/mcp` caller gets no approval from the gateway, so the hint is all its client goes by. It
  carries `destructiveHint: false` (a save never overwrites) and `idempotentHint: false` (a repeated
  save writes again or is refused), through `mcpgw.Tool.Hints`; a tool without `Hints` keeps its
  annotations as before (`readOnlyHint: true` for a read-only one such as `web_search`, none otherwise).
- **`save_to`** saves the raw body as downloaded (for a text kind the body, not the extracted text,
  which the result keeps) through `Options.Saver` (`filesrc.Saver`, the gateway's `fileSources`),
  under the instance's `save_to` policy (`mcpconf.SaveToOf`, [§5](#server-instances-and-who-manages-them))
  and with the call's principal; the saved file's name is the base name of the path and its type the
  response's. The save never overwrites. The result gains the line `saved: <path>` with the path
  actually written (a conflict copy's when a file appeared at the path meanwhile), or `save_error:
  <code>: <detail>` when the save is refused (the files tools' answer, `files.ToolErrorOf`: for
  example `files.exists`, `files.not_granted`, `files.read_only`); any other failure is logged and
  named only `save_error: save_failed: the file could not be saved`. A refused save never fails the
  fetch: the content is returned either way. A text download cut at the cap is not saved (`save_error:
  files.too_large: ...`). For a text kind the line ends the text after a blank line; for a binary
  type it is the last line of the text block. Each call saves again: paging a text with `save_to`
  set saves once per call.
- **No `robots.txt`.** The fetch is user-initiated, so `robots.txt` is not consulted (the designer's
  call, as with the reference fetch server's default for tool calls).
- **Untrusted content.** The tool description says that fetched text is untrusted third-party
  content; the gateway interprets no part of it. Prompt injection through a fetched page is a risk
  for the client's model, which the gateway cannot remove.
- **Wiring.** `websearch.Options.Fetch` (`FetchOptions`) carries the resolver and the denied
  addresses; the gateway passes `safefetch.OwnAddrs` of the configured public and agent listen
  addresses (`ServerDeps.ListenAddrs`). `FetchOptions.Transform` is a test seam, nil in production.

## 9. The built-in image server

Kind `builtin_images`, in `internal/mcpgw/images` (it implements `mcpgw.Builtin` and never imports
the MCP SDK). It serves two tools, `generate_image` and `edit_image`. The package imports `auth`,
`mcpgw`, `mcpconf`, `routing`, `storeerr`, `safefetch`, `imagewire`, `mcpgw/filesrc` (the `Resolver`
of a file source and the `Saver` of `save_to`) and `mcpgw/files` (`ToolErrorOf`, to answer a refusal as
the files tools do), and nothing of `gateway` or `portal`: the gateway hands it a `Relay`, a `Models`
listing, a `Store`, a `Sealer` and its `fileSources` as `Files` and `Saver`; without a file backend both
stay nil ([ADR-167](../09-architecture-decisions.md#adr-167--built-in-image-tools-run-as-the-callers-image-request)).

### 9.1 Settings

| Setting | Values |
|---|---|
| `models` | the image models the instance may use; empty means every image model the caller may use |
| `default_model` | used when a call names no model; must be in `models` when that is set |
| `calls_per_minute`, `approval` | as for every instance: the rate limit in [§6](#6-rate-limit-and-call-record), the approval default (web search and images `auto`; containers and files `required`) in [§16.3](#163-approval) |
| `save_to` | `files_rules` (default) or `area_rights`: how a tool's save into the file area is checked ([§5](#server-instances-and-who-manages-them)) |

**Warnings.** Saving an image server checks `models` and `default_model` against the gateway's model
listing (the admin view, `ManageModels`) and returns `warnings: [{code, model}]` in the create and
update answers, `models` entries in stored order, then the default. A warning never blocks the save.
`mcp.image_model_unknown`: the id is not in the listing. `mcp.image_model_not_image`: it is listed
but cannot generate images. `mcp.default_model_no_edit`: `default_model` can generate but not edit
images. Each id is checked once. An empty listing (also a failed read) gives no warnings. GET and
the list never carry warnings. The portal editor offers the listing's image models (marked
"generate + edit" or "generate only") and shows the same warnings live while the admin edits.

### 9.2 A tool call is the caller's own image request

The server generates nothing. It sends an ordinary request to the gateway's own
`/v1/images/generations` or `/v1/images/edits` over the loopback (`mcpImageRelay`,
`internal/gateway/mcp_image_relay.go`), **as the calling principal**, so the model RBAC, routing,
provisioning, usage (`billing_unit = image`), budgets, limits and energy accounting of the caller
apply unchanged. Nothing about an image is decided in the MCP layer.

| Principal | Headers of the loopback request |
|---|---|
| user (an API token, an OAuth grant, a portal chat run) | the trusted loopback pair (`X-OP-Internal-Auth` secret, `X-OP-Internal-User` the user id) and `X-OP-Run-As-Token` naming the effective token, so that token's settings apply; the full grant of the portal chat has no token record and sends no run-as header |
| service (an API token on `/mcp`) | the caller's original `Authorization` bearer and the internal secret, and no user header: the same credential presented to the same gateway, never to a third party |
| every request | `X-OP-AI-Gateway-Session-ID: mcp:<slug>` and the marker `X-OP-MCP-Source: 1` |

- **Attribution.** `session_extract.go` sets the session source `mcp` when the explicit session
  header comes with the marker **and** the internal secret (checked before the `chat` rule). The
  gateway removes the marker from every request without the secret, so a client cannot claim it. The
  usage row therefore carries `session_source = "mcp"` and session id `mcp:<slug>`, and the activity
  view names the source "MCP".
- **No widening of the loopback.** The pair still names only users; a service principal
  authenticates by its own bearer. The relay refuses a request it cannot sign and fails closed: no self address, no
  secret, a service principal without a bearer, or a user principal that is neither the full grant nor
  carries a token to run as.
- **Models.** `Models.ImageModels` is the caller's own model listing (`Portal.Models`) filtered by the
  `Image` or `ImageEdit` flag, so the `model` enum of a tool lists only what this caller may use,
  intersected with the instance's `models`. A caller with no usable model still sees the tools and
  gets the tool error `model_not_allowed` when calling one. Without a `model` argument the instance
  default is used when the caller may use it, else the first usable model.
- **The helpers.** The stateless helpers around the image endpoints (`Response`, `PartsFrom`,
  `MediaType`, `UpstreamErrorCode`) live in the leaf `internal/imagewire`, shared by the chat's image
  runs and this server. `generateImageTurn` stays bound to chat runs.

### 9.3 `generate_image`

- **Arguments:** `prompt` (1 to 4000 characters), `model`, `size` (passed through, at most 32
  characters), `n` (1 to 4), `output_format` (`png`, `jpeg` or `webp`) and `save_to` (optional, a
  file-area path). The request carries `response_format: "b64_json"` and only the fields that were
  set (never `save_to`). Unknown arguments are ignored, like those of the other built-ins; a bad value
  is `invalid_arguments`.
- **Result:** one text block `model: …`, `count: N`, `image ids: img_…, img_…` (and the save lines
  below), then one `image` block per image (`mimeType` from the upstream's reported `output_format`,
  as the chat relay does). There is no `structuredContent`, because Codex drops `content` when it is
  present.
- **`save_to`** (both tools) saves every result image into the file area through `Options.Saver`
  (`filesrc.Saver`, the gateway's `fileSources`), under the instance's `save_to` policy
  (`mcpconf.SaveToOf`, [§5](#server-instances-and-who-manages-them)) and with the call's principal.
  The argument is decoded under the tag `mcpgw.SavesFile` reads, so the approval
  ([§16.3](#163-approval), [§18](#18-run-tokens-on-mcp-and-approval-for-agents)) and the tool agree
  on whether a call saves. Image 1 goes to the path itself, image k (k ≥ 2) to the path with `-k`
  before the last extension of its base name: `/me/a.png` gives `/me/a-2.png`, `/me/a` gives
  `/me/a-2`, `/me/a.tar.gz` gives `/me/a.tar-2.gz` (a base name such as `.hidden` takes the suffix at
  its end). Each file is saved with the generated image's type and the path's base name; an extension
  that disagrees with the type is kept as given, the file is not renamed. A save never overwrites. The
  text block gains the line `saved: <path>, <path>` with the paths actually written (a conflict copy's
  when a file appeared at a path meanwhile), then one line per image that was not saved, `save_error:
  <path>: <code>: <detail>`: a refusal is the files tools' answer (`files.ToolErrorOf`: for example
  `files.exists`, `files.not_granted`, `files.read_only`), any other failure is logged and named only
  `save_failed: the image could not be saved`. A failed save neither fails the call nor stops the
  images after it; the images and their ids are returned either way. A failed image request saves
  nothing. Refused before the image request (so nothing is generated or billed): a `save_to` that is
  not a string, not an absolute area path or names no file (its base name must pass
  `mcpgw.ValidFileName`, a trailing `/` names none) is `invalid_arguments`; on a gateway without a
  saver every `save_to` is `files.module_disabled`; under the files rules a caller without the files grant
  is `files.not_granted` (`filesrc.Saver.AreaAccess`, the check the save itself makes first). An empty
  `save_to` saves nothing. No in-gateway
  loop calls the image tools outside the approval paths: the portal chat and agent sessions reach them
  through the approval of [§16.3](#163-approval) and [§18](#18-run-tokens-on-mcp-and-approval-for-agents),
  hosted web search reaches only web search instances.
- **Failures** use the chat's wording: a non-2xx answer is a tool error whose text is the error code
  of the endpoint's envelope, else `upstream status <status line>` (`imagewire.UpstreamErrorCode`); a
  2xx without an image or with an unusable `output_format` carries the codes of `imagewire`. A relay
  that cannot reach the gateway is an upstream failure (`upstream_error`, the cause logged).

### 9.4 `edit_image`

- **Arguments:** `prompt`, `image`, `mask` (optional), `model`, `size`, `output_format` (`png` or
  `jpeg`; the edit endpoint has no `webp`) and `save_to` (optional, as for `generate_image`). The request is built locally as **multipart** (`model`,
  `prompt`, `response_format=b64_json`, optional `size` and `output_format`, the `image` and `mask`
  file parts), the only form `/v1/images/edits` accepts.
- **`image` and `mask`** are, checked in this order, an **image id** of this principal (`img_…`), a
  **chat file reference** (`blob_…`, a file of the call's chat as the model sees it in `[file blob_…
  …]`) or a **file-area path** (`/me/…` or another root, as the files tools show it), a `data:` URL
  (base64 png, jpeg or webp) or an `https` URL. A reference and a path are read through
  `Options.Files` (`filesrc.Resolver`, the gateway's `fileSources`) as the calling principal: a chat
  reference only inside its own chat (outside one `invalid_arguments: a chat reference only works
  inside its chat`; a blob of another chat is `files.not_found`, like an unknown one), an area path
  under the instance's `save_to` policy ([§5](#server-instances-and-who-manages-them): under the files
  rules the caller needs the files grant, else `files.not_granted`) and the same roots, rights and
  refusals as the files tools' `read` (their code and detail are kept, for example `files.not_found`,
  `files.not_granted`). A file whose type is not png, jpeg or
  webp, or whose bytes do not sniff as its type, is `invalid_arguments: the file is not a png, jpeg or
  webp image`; any other read failure is an upstream failure. Without a file backend a reference or a
  path is `files.module_disabled`. The bytes of every source are sniffed: the type must be png, jpeg
  or webp and a `data:` URL must hold the type it names. The sources of one call (image and mask, of
  any form) share one byte budget, the gateway's image upload limit (`imageEditBodyLimit`): the mask
  gets what the image left, passed to the resolver as its read limit; beyond it is
  `invalid_arguments`. Anything else (`file:` and plain `http` URLs, a relative path) is
  `invalid_arguments: an image is an image id, a chat file reference, a file-area path, a data: URL or
  an https URL`.
- **The `https` fetch** uses `internal/safefetch` under the public-address rule of
  [ADR-164](../09-architecture-decisions.md#adr-164--web-fetch-and-image-url-inputs-reach-only-public-addresses-pinned-against-rebinding):
  checked on every hop and pinned against rebinding, `https` on every hop (a redirect to plain `http` is `invalid_url`), never a private, loopback or mesh address or one
  of the gateway's own listeners (`safefetch.OwnAddrs`), 20 s, at most 5 redirects, the download capped
  at the upload limit. A refused hop is the tool error `address_not_public` (or `too_many_redirects`,
  `invalid_url`) without the address; any other failure is `fetch_failed` with a short cause.
- **Models without edit support** (`ImageEdit` false) give `edit_not_supported`; a model the caller
  may not use at all is `model_not_allowed`.
- The result has the shape of `generate_image`.

### 9.5 Image ids

- Each result image is kept for **24 hours** as a sealed blob in `mcp_images`, sealed like a chat blob
  (`SealMcpBlob`/`OpenMcpBlob` of the portal service: the capture cipher, key version 1; the plain
  bytes with key version 0 only on the volatile RAM store). An id is `img_` and 24 lowercase hex
  digits.
- An id is usable only by the **same principal** (`user:<id>` or `service:<id>`, any of its tokens).
  Another principal's id, an expired id and an unknown or malformed `img_…` all give the same tool
  error `image_not_found`.
- At most **200** live ids per principal; storing one more evicts the oldest (done by the store). A
  sweeper (hourly, every store driver) deletes expired rows (`PruneExpiredMcpImages`); expiry is also checked on every read.
- If keeping an id fails after the image was made (and billed), the images are still returned. The
  ids stored before the failure are all listed, so no stored row goes unreported; the text then says
  `(N of M images could not be kept)`, or `image ids: none (the images could not be kept)`; the cause
  is logged.
- An id is not a file: a result saved with `save_to` ([§9.3](#93-generate_image)) is a file of the area,
  kept under the area's rules after its id has expired, and an id never names an area file. To edit a
  saved image again after its id has expired, pass its area path.
- Linking out to a gateway-hosted image URL (`resource_link`) is not offered: it would need an
  authenticated blob URL for external clients. Inline images and ids serve both the harnesses and the
  portal chat.

## 10. Hosted web search: the token setting

Hosted web search (step 1b, for local models) is switched on per token by `hosted_web_search_server_id` ([migration 148](../reference/data-model.md#4-migration-history-169-migrations)):
the id of one built-in web search server, empty = off. It is stored without a foreign key and is independent of the
token's `mcp_access`. Saving a changed value requires an enabled, granted server of kind `builtin_web_search`
(`token.mcp_server_not_granted` / `token.hosted_web_search_kind_invalid`, both 400, on create and update of user and
service tokens); the stored value written back unchanged is accepted. The token DTO carries
`hosted_web_search_server_id` and `hosted_web_search_active` (false while the server is disabled, gone, ungranted or
not a web search server); the token dialog offers it as "Web search for local models" with a picker of the principal's
granted web search servers and marks a lapsed one. The loop that uses the setting is described in
[§11](#11-hosted-web-search-the-loop-codex). The rule is in [Security, Authentication & Authorization](security-auth-rbac.md#mcp-access-per-token).

## 11. Hosted web search: the loop (Codex)

Codex asks its provider to search with the hosted tool `{"type":"web_search"}` in `/v1/responses`. A local model
has no such tool, and the translate path drops every non-function tool, so a local model cannot search. With the
token setting of §10 in force, the gateway runs the search itself
([ADR-168](../09-architecture-decisions.md#adr-168--the-gateway-executes-clients-hosted-web-search-for-non-vendor-targets-switched-per-token)).
This section covers Codex on the **translate path**; Claude Code's `web_search_20250305` is [§12](#12-hosted-web-search-claude-code-messages), and the
same loop on **native passthrough** targets (where Codex and Claude Code reach most local applications) is
[§13](#13-hosted-web-search-native-passthrough-rounds).

### 11.1 When it runs

The handler reads the hosted tool (`compat.ParseOpenAIResponsesHosted`, in the same decode as the request: `tools[].type` `web_search` or
`web_search_preview`, with `filters.allowed_domains`) only for a token whose setting is set. After the translate path
resolved its target, `hostedSearchFor` decides; it runs only when **all** hold:

- the MCP module is on (`mcp_enabled`; a read error counts as off);
- the token names an instance, and that instance is in the principal's granted set, enabled and of kind
  `builtin_web_search`;
- the request carries the hosted tool;
- the target is not the vendor that serves the tool natively (`switchTargetClassOf(target)` is not the OpenAI vendor
  class): with an OpenAI target the vendor searches, unchanged.

A setting that is set but not in force (module off or unreadable, grant lapsed, instance disabled or gone, wrong
kind, grant unreadable) logs `hosted_web_search.inactive` with the reason. In every case where it does not run the
request is exactly today's: the client body, the upstream request and the answer are byte-identical (a golden test
pins this). On a target served by native passthrough the same decision is taken on the target `tryProxyNative`
resolved ([§13](#13-hosted-web-search-native-passthrough-rounds)); when it does not run, the body is passed through
exactly as before.

### 11.2 The loop

1. **Tools.** The hosted tool is replaced by two function tools: `web_search(query)` and `open_page(url)`. A name a
   client function tool already uses keeps the client's tool (log `hosted_web_search.name_collision`).
2. **Rounds.** Every round is an ordinary upstream call on the resolved target. The model's calls are split into
   injected and client calls:
   - injected calls run in order through `mcpgw.Gateway.CallServerTool` on the instance: `web_search` runs the
     instance's `web_search`, `open_page` its `web_fetch`, with the same provider, filter, public-address rule, rate
     limit and call record as on `/mcp` (endpoint `hosted_responses`; client name and version from the product
     token of the request's User-Agent, or the detected session source without one). The model's arguments are passed on as they
     are, so malformed ones come back as the instance's tool error. Only an `open_page` with a `save_to` argument (as
     `mcpgw.SavesFile` reads it) is refused here, `invalid_arguments: save_to is not available in hosted web search`,
     without reaching the instance: nothing in the loop approves a save into the file area. A refused call counts
     toward the cap. `web_search` has no `save_to`; there the argument is ignored like any unknown one ([§8.2](#82-web_search-and-the-domain-filter)). The call and its result are appended to the
     conversation and the model is asked again;
   - a round with client calls too runs its injected calls first, then goes to the client with only the client calls;
   - a round without injected calls ends the loop.
3. **Cap.** At most **5** executed calls per client request; `web_search` and `open_page` both count, so the cap also
   bounds outbound fetches, and so do calls with malformed arguments. A call past the cap is not executed: it gets
   the tool result `search_limit_reached`, so every call in the transcript keeps a result. Once the cap is reached
   the injected tools are withdrawn for the next round, so the model must answer. A model that keeps calling them
   anyway gets exactly **one** more round, counted from the withdrawal, whose calls are answered
   `search_limit_reached`; the round after that ends the loop and answers without the calls (never passed to the
   client). When that last round produced no text, the answer is the short text "The web search limit for this
   request was reached." instead of an empty message. So a request makes at most the cap's executing rounds plus
   one post-withdrawal round plus the ending round of upstream calls.
4. **Client domain lists narrow.** `filters.allowed_domains` becomes an extra allowlist put on the call context
   (`mcpconf.WithExtraFilters`), applied **in addition to** the instance's filter: it can drop results and refuse
   pages, never re-allow what the instance blocks. An entry may carry an `http(s)://` prefix or a trailing slash; an
   unparseable entry is left out, and a list whose entries all fail narrows to nothing.
5. **Usage and energy.** The rounds are recorded as **one** usage row for the client request with every round's
   tokens summed (vendor cost likewise); its time span covers all rounds, so the energy reconciler prices the whole
   request.
6. **Revocation in flight.** `CallServerTool` re-reads the module switch and the grant on every call: a module
   switched off or a grant lapsed while the request runs refuses the next call (`refused`, fed back to the model as
   the unknown-tool result).

**Streaming.** Each round streams through the session's resolved target (`streamSession.streamRound`); a
re-selection or vendor failover inside a round keeps the loop's request. The idle watchdog is held while the gateway
executes calls (they have their own timeouts: 15 s provider, 20 s fetch) and armed afresh at the start of every round,
so each round gets the whole first-byte budget and a slow search does not end the stream; the progress events below
re-arm the write deadline. A client that goes away cancels the loop: the round's remaining calls are not executed, and
the row is recorded once (status `error`, code `provider.client_disconnected`) with the tokens of the rounds so far.
**Buffered** requests get no total deadline of their own (the Responses handler lifts the connection deadlines, as for
every inference request): each round has the application's timeout, each call the instance's, the loop is bounded by
the cap plus the one post-withdrawal round, and a client disconnect cancels. A lost instance or a vendor group limit
re-selects only while the first round failed, before anything ran.

### 11.3 What Codex sees

- Each executed call becomes a `web_search_call` output item: `response.output_item.added` (`status: in_progress`,
  `action: {type: "search", query}` or `{type: "open_page", url}`), `response.web_search_call.in_progress`,
  `…searching` (both before the call runs, which keeps the stream alive), `…completed`, then
  `response.output_item.done` (`status: completed`). Calls past the cap produce no item.
- Results never reach the client, as with OpenAI.
- A round that searches closes its own reasoning and message items before the search items; the next round opens
  fresh ones (ids with the round number as suffix). `output_index` rises strictly across rounds, and the response has
  one `response.created` and one `response.completed`, whose `output` lists every item.
- The answer text streams as usual. Every result URL the text cites (the URL, or the URL without a trailing slash,
  found verbatim) gets a `url_citation` annotation (`url`, `title`, `start_index`, `end_index` in characters),
  announced with `response.output_text.annotation.added` and carried on the closed text part.
- A non-streaming response has the same items in `output`: a searching round's reasoning and text as its own
  `reasoning` and `message` items, the `web_search_call` items, then the final round's reasoning, message and
  function calls. The top-level `output_text` is the final round's text.

### 11.4 Earlier searches in the history

Codex replays earlier `web_search_call` items without their results. While the loop is active on a local target they
become short assistant notes for the model (`searched for: <query>`, `opened page: <url>`;
`compat.ParseOpenAIResponsesHosted`, which reads them in the same decode as the request and the hosted tool); the old searches are not re-run. With the setting off, or
when the loop does not run, they are dropped as before ([Compatibility §6](compatibility-and-inference.md#6-endpoint-modes-and-native-passthrough)).

## 12. Hosted web search: Claude Code (Messages)

Claude Code's WebSearch sends the server tool `{"type":"web_search_20250305","name":"web_search"}` (with optional
`allowed_domains`, `blocked_domains`, `max_uses`) to `/v1/messages`. The same loop as §11 runs on the Anthropic
Messages **translate path** with a Messages sink (`hosted_search_messages.go`); the activation rules of §11.1 apply
with the Anthropic vendor as the native class. The call record endpoint is `hosted_messages`.

- **Tool handling.** `compat` always drops `web_search_20250305` from the parsed request (it is no longer forwarded
  as a schema-less function) and reports it through `compat.AnthropicHostedWebSearch`. With the loop active the gateway
  injects exactly one function tool, `web_search(query)`; there is no `open_page` (Claude Code has its own WebFetch).
  **With the setting off, or the loop inactive, the tool is simply dropped**: the model has no search tool. This
  removes the broken schema-less forward and is the only behaviour change for Claude Code without the setting.
- **Cap.** `max_uses` lowers the cap of 5, never raises it; `allowed_domains` and `blocked_domains` narrow the
  instance's filter as in §11.2.
- **What Claude Code sees.** Each executed search is a `server_tool_use` block (`id` `srvtoolu_<request>_<n>`,
  `name: "web_search"`, `input: {query}`; streamed with the query on the start and on an `input_json_delta`), followed by
  a `web_search_tool_result` block of `web_search_result` entries (`url`, `title`, `page_age` when known,
  `encrypted_content`). A failed search is a `web_search_tool_result_error` with the vendor's code for the cause
  (`anthropicSearchErrorCode`): a rate limit (the instance's or the provider's) is `too_many_requests`, invalid
  arguments are `invalid_tool_input` (`query_too_long` for a query over 400 characters), anything else is `unavailable`.
  A call past the cap does not run and is a `server_tool_use` block with a `max_uses_exceeded` result, as the vendor
  answers it (it is not counted in `web_search_requests`). A searching round closes its
  thinking and text blocks first; block indexes rise strictly across rounds; the final `message_delta` carries
  `usage.server_tool_use.web_search_requests`, and its `stop_reason` is `end_turn` when the loop ended on calls of the
  withdrawn tool alone (no `tool_use` block is left). A non-streaming body has the same blocks in `content`, ahead of the
  final round's own.
- **Sealed results.** `encrypted_content` is per result: base64url of `{"v": key version, "s": base64(sealed)}`, where
  the sealed bytes are the JSON of the principal key and the hit, sealed like chat blobs (`SealMcpBlob`). The result
  snippets reach the client only inside it. `openSearchResult` returns the hit only for the same principal; another
  principal's value, a tampered seal, a malformed envelope and, while a cipher is configured, a forged plain (version 0)
  envelope yield nothing, never an error.
- **Earlier searches.** Claude Code sends earlier `server_tool_use` and `web_search_tool_result` blocks back. While the
  loop is active (decided on the resolved target, which is also when unsealing happens) they are unsealed for the token's principal (`compat.AnthropicReplayedSearches`,
  `ParseAnthropicMessagesReplaying`) and the local model sees an assistant `web_search` call and its result (the
  formatted hits; empty when nothing opens). A call without a result block still gets an empty result. With the loop
  inactive the blocks are dropped as before.
- **Forced tool choice.** A `tool_choice` that forces the dropped hosted tool is left out, so the model chooses freely
  (also after the injected tool is withdrawn at the cap).
- **Known gap.** On an Anthropic vendor target served in translate mode nobody runs the search: the neutral tool model
  has no server-tool form, so `web_search_20250305` cannot be carried to the vendor, and the gateway does not run it
  because the vendor is the native class. This was already broken before (a schema-less function). Native
  passthrough is the working path for that target: it forwards the server tool to the vendor unchanged and the vendor
  searches ([§13](#13-hosted-web-search-native-passthrough-rounds) applies only to targets that are not the vendor).
- **Known limitation: switching a session to a vendor after a hosted search.** The history then holds
  gateway-minted search items: Messages `server_tool_use` blocks (`srvtoolu_<request>_<n>`) with
  `web_search_tool_result` blocks whose `encrypted_content` the gateway sealed, and Responses `web_search_call` items
  with gateway ids. The provider-switch sanitizing leaves them unchanged for the vendor classes. Anthropic documents
  that it decrypts `encrypted_content` on replay and refuses a missing or modified value with a 400, so a
  gateway-sealed value is expected to be refused on every later turn of that session; how OpenAI treats a foreign
  `web_search_call` item is not known. Neither was verified against the vendor. Converting gateway-minted items to
  text for vendor targets would remove the risk; until then, a session that used hosted search should be continued
  on a non-vendor target or started afresh.

## 13. Hosted web search: native passthrough rounds

Codex and Claude Code reach most local applications through native passthrough (`tryProxyNative`), where the body is
relayed without the neutral parse (the translate path cannot represent a rich Codex body). The loop of §11/§12 runs
there too, with **raw rounds in the client's own flavor** (`hosted_search_native.go`,
`hosted_search_native_stream.go`); the activation rules of §11.1 are unchanged and decided on the target
`tryProxyNative` resolved. With the setting off, or the loop inactive, the relay is exactly today's (the upstream body
and the answer are byte-identical; a test pins both flavors).

- **Hand-over.** `relayPassthroughTarget`, for a target that passes the endpoint through, hands an active search to
  `relayHostedNative`. Round one is an ordinary `proxyNative` relay, so everything a passthrough does before the first
  byte (re-selection off a gone instance, vendor group failover, the one retry without foreign reasoning, rate limit
  headers) applies to it, and only to it; later rounds stay on the resolved target. A 2xx answer is handed to the
  round loop (`hostedNativeRun`) in the copier's place. Should the body's tools not be rewritable, nothing is written
  and the request is relayed as without the search.
- **Body edits.** Only a body of a token whose setting is set and that names `web_search` at all is examined. Before
  round one, `prepareHostedBody` (one decode) checks the injected names against the client's tools and
  `rewriteHostedTools` replaces the hosted tool in the raw `tools` array with the
  injected function tools (Responses `{"type":"function"}` tools `web_search` and `open_page`; Messages custom tools
  with an `input_schema`, `web_search` only); every other field keeps its value (the body is re-encoded like
  `rewriteModelField`'s edit, so key order may change). A `tool_choice` forcing the hosted or an injected tool is
  removed, and so is a `tools` array left empty. `stream` is set to `true`: every round streams upstream, also for a
  buffered client request. The usual passthrough edits (model name, effort, provider-switch sanitizing) follow.
- **History.** The provider-switch sanitizing (`sanitizeSwitchHistoryFor`) carries the hosted edits while the loop is
  active, before every round: a replayed Codex `web_search_call` becomes the assistant note `searched for: <query>` /
  `opened page: <url>` (`compat.WebSearchCallNote`, the translate path's text) instead of being dropped; Claude Code's
  earlier `server_tool_use` / `web_search_tool_result` blocks become a `web_search` `tool_use` in the assistant turn
  and a user `tool_result` with the unsealed hits (same principal only; another principal's, forged or tampered
  results and a missing result block give an empty result), the turn's remaining blocks continuing in a new assistant
  turn and the result merged into the following user turn. Unsealing happens only once the search is known to run.
- **Rounds.** `appendHostedTurn` appends an executed round in the flavor's shape: for Responses the round's own
  `reasoning` and `message` items as the upstream produced them, a `function_call` item per injected call and a
  `function_call_output` per result to `input` (a string `input` first becomes a user message item); for Messages an
  assistant message (the round's thinking and text blocks, then a `tool_use` block per call) and a user message with
  a `tool_result` per result. The tools are rewritten again before each round, which withdraws the injected ones at
  the cap. The loop itself (cap, the one post-withdrawal round, the limit answer, cancellation, client-call mixing) is
  `hostedSearch.run`, driven by this round primitive.
- **What the client sees.** Text and reasoning deltas are forwarded live. An injected `function_call` item /
  `tool_use` block is held back, together with any of its events that name it by `item_id` only (a client call is
  held only until it is complete, then forwarded). Any other Responses tool call item (`custom_tool_call`, ...) is
  the client's call and ends the loop like a client function call. A Responses upstream's echo of the request it was
  sent carries the client's own `tools` and `tool_choice` again in every response object the client gets, never the
  injected tools. The round's
  terminal event (`response.completed`, or `message_delta` + `message_stop`) is held until the loop decides; a later
  round's `response.created` / `response.in_progress` / `message_start` is dropped, and an upstream `[DONE]` is sent
  once, after the terminal event. `output_index` (Responses) and the
  content block index (Messages) are renumbered so they rise strictly across rounds and the search items, and
  Responses `sequence_number`s run consecutively. The search items are those of §11.3 and §12 (`web_search_call`
  items; `server_tool_use` + `web_search_tool_result` blocks); a message whose text cites a result URL gets its
  `url_citation` (`response.output_text.annotation.added`, the annotated text part and item). The client gets exactly
  **one** created and **one** terminal event: the last round's, with every round's items as `output` in
  `output_index` order and round one's response id (Responses; a later round's `response.failed` carries it too), or with the last round's `stop_reason` (`end_turn` when the loop ended on injected calls
  only) and `usage.server_tool_use.web_search_requests` (Messages); its usage is the rounds' usage objects summed
  member by member. A buffered request gets that response object, or round one's message with every round's blocks,
  as one JSON body.
- **Usage.** Each round has its own usage scanner (and an agent-managed or Copilot target's own stream filters) on the
  upstream bytes; the rounds' usage is summed into the relay's **one** usage row.
- **Deadlines.** Every upstream chunk re-arms the idle watchdog; it is held while the gateway runs the calls (the
  progress events then re-arm only the write deadline) and armed afresh when the next round is sent, so each round
  gets the whole first-byte budget. A buffered request's rounds run within the relay's total timeout. A later round
  the upstream refuses, or whose stream ends without its terminal event, ends a streaming answer with
  `response.failed` / an `error` event (an upstream failure event is relayed as it came) and a buffered one with the
  gateway's error; the row is an error with the tokens of the rounds so far. Its code is the round's, never a copy
  error: an agent-managed target's terminal error frame keeps the agent's `runtime.*` code (in any round), a later
  round's refusal is `upstream.<status>`, the total timeout `provider.timeout`, and an upstream failure event, a cut
  stream or a failed send the gateway's code for it (`provider.unavailable` and the like); only a failed client write
  is `provider.stream_copy_error`. A client that goes away cancels the loop (`provider.client_disconnected`).

## 14. Container servers

An MCP server can run in a container on a workload server ([Workload
Containers](workload-containers.md)). This chapter is the gateway's side of it: the definition, who
manages and sees it, the users' credentials, the per-server JWT and how the gateway reaches the
container as its MCP client. How the agent's router forwards to the container
(the moved JWT header, per-user instances, the stdio relay) is
[Workload Containers §4.5](workload-containers.md#45-mcp-containers-the-moved-jwt-and-per-user-instances)
and [§4.6](workload-containers.md#46-stdio-mcp-containers-the-relay).

### 14.1 The definition

A container server is an `mcp_servers` row with `kind = container` and a `container_id` that names a
definition of `workload_type = mcp`. The `container_id` is given on create and never changes
(`400 mcp.container_immutable`); it is unique, so one definition is one server
(`400 mcp.container_in_use`), and deleting the definition deletes the server (its token selections
are removed first, and the change hook tells the open sessions). Deleting the server leaves the
definition.

Create refuses in this order: the MCP module, the workload module (`409 workload.module_disabled`),
the definition (`404 container.not_found`, for an unknown id and for one the caller does not manage
alike), its type (`400 mcp.container_not_mcp`), the agent (`400 mcp.agent_unsupported` unless the
server's agent declares the feature `workload_mcp`; an unknown declaration counts as unsupported),
the one-server rule, then the settings.

Settings (`mcpconf.ContainerSettings`, defaults applied by `ParseSettings`, so the stored form is
canonical; there are no secret settings):

| Setting | Rule |
|---|---|
| `transport` | `http` (default; needs a definition with a port) or `stdio` (needs one without), else `400 mcp.settings_invalid` |
| `mcp_path` | Default `/mcp`; must start with `/`, at most 256 bytes, no `?`, `#`, `..`, blank or line break |
| `identity` | `none` (default: one shared instance, no user identity), `jwt` (one shared instance, a per-server JWT per request; `http` only, else `400 mcp.identity_transport_invalid`) or `per_user` (one instance per user; identity and the user's credentials as environment) |
| `user_credentials` | `per_user` only; at most 10 fields `{name, label, env, required}`. `name` matches `[a-z][a-z0-9_]{0,31}`, `env` matches `^[A-Z][A-Z0-9_]{0,63}$`, is not `OP_*`, is unique among the fields and collides with no env or secret name of the definition (`400 mcp.credentials_invalid`). The definition's own writes are held to the same rule |
| `max_instances` | `per_user` only; default 20, 1 to 200 |
| `approval` | `auto` or `required`; default `required` |
| `calls_per_minute` | As [§6](#6-rate-limit-and-call-record) |

A `per_user` server cannot run on a `pinned` definition (`400 mcp.per_user_not_pinnable`), and a
definition edit that would break its server's settings is refused with the same codes. The workload
document ([Workload Containers §2](workload-containers.md#2-the-workload-document-and-its-delivery))
carries, per `mcp` container, `workload_type`, `transport`, `per_user` and `max_instances` (from the
server's settings; a definition without a server reads transport `http`, not per-user). They are part
of `spec_hash` for an `mcp` container, so a transport or per-user change recreates the container;
for a `generic` container they are not, so no existing container is recreated by the upgrade. Every
write that changes them pushes the document.

### 14.2 Who manages and who sees

- **Managing** (create, edit, delete) a container server needs the workload right on the definition's
  server (`authorizeContainer`: owners and linked admin groups, and system scope), and the workload
  module on. The admin scope alone is not enough, and a holder needs no admin scope. Built-in
  servers keep the admin scope.
- **Reading** (`GET`, the list, the calls) is open to an admin (every server) and to a holder of the
  workload right (the container servers they manage). The answer follows the **right**, not the
  data: an admin or a holder of the workload right on at least one workload server gets `200` from
  the list (an empty list while they have no container server); anyone else gets
  `403 portal.principal_forbidden`. For a single server, a non-admin who holds the right somewhere
  gets `404 mcp.server_not_found` for an unknown and for an invisible id alike, and a caller with no
  right anywhere `403`, so existence does not leak. With the workload module off a holder has no
  read right. Writing a container server needs the workload module on
  (`409 workload.module_disabled` for everyone who holds the right; a caller without it stays `403`).
- **Moving or switching a definition.** A definition that becomes `mcp`, or an `mcp` definition that
  moves to another server, needs an agent that declares `workload_mcp` there
  (`400 mcp.agent_unsupported`), as creating the server does. An unrelated edit is not blocked
  while the declaration is unknown.
- **Calling** is unchanged: resource-group links of the server (admin scope on the server side,
  [§5](#5-rights-the-effective-set)); the server's edit form shows a non-admin holder the linked
  groups read-only, noting that an administrator links them. The definition's own container-URL
  grant is not used: a definition of type `mcp` is refused by the link routes
  (`400 container.mcp_not_linkable`), left out of the candidates and `404` on the container URL. The
  portal's container ↔ resource-group editors do not offer it either.

### 14.3 Users' credentials

A `per_user` server declares credential fields; each user stores their own values in
`mcp_user_credentials`. Every value is sealed (`enc:`); the API exposes `set` flags only, never a
value, and a decode error of the request is not echoed.

- `GET /api/portal/me/mcp-connections` lists the caller's granted `per_user` servers that declare
  fields (`McpConnectionDTO`: `server_id`, `slug`, `name`, `fields[{name, label, required, set}]`). A
  service principal has no credential store and gets an empty list.
- `PUT /api/portal/me/mcp-connections/{server_id}` with `{"values": {name: string|null}}`: `null`
  keeps the stored value, `""` clears it, anything else is sealed. A name the server does not declare
  or a value over 4096 bytes or with a control character other than tab (line breaks, NUL, escape,
  DEL; the agent refuses them in an instance environment) is `400 mcp.credentials_invalid`; a server that is
  not granted, not `per_user`, or has no fields is `404 mcp.server_not_found`; a service is `403`. The
  stored `version` grows by one on every change (also when the last value is cleared) and not on a
  write that changes nothing. The write is a compare-and-set on that version, redone on what is stored
  after a concurrent write; one still contended after five retries is `409 mcp.credentials_conflict`
  (retryable).
- `McpInstanceEnv(user, server)` builds what the gateway sends when the router asks for an
  instance's environment: `OP_USER_ID`, `OP_USER_EMAIL`, `OP_USER_NAME`, `OP_USER_GROUPS` (the
  sorted names of the user's user-tier and admin-tier groups, comma-separated) and the opened
  credentials under their `env` names, plus the credentials `version` and the identity hash
  `hex(sha256(email "\n" name "\n" groups))`; both feed the instance key. A required field without a
  value is `ErrMcpCredentialsMissing` (`credentials_missing`, the tool error that names the "My MCP
  connections" page). The result holds secrets and never reaches a log or a response.

### 14.4 The per-server JWT

A container server with `identity = jwt` receives an ES256 JWT on every call, minted by the gateway
for that server ([ADR-171](../09-architecture-decisions.md#adr-171--es256-per-server-jwts-with-a-published-jwks-and-env-injected-keys)).
The client's own credential (API token or OAuth token) never reaches the container.

- **Base URL.** `iss` and the audiences are built on the origin of `OP_AI_GATEWAY_PUBLIC_URL`
  (`mcpconf.PublicBaseURL`: empty, unparsable, not http(s) or the default `http://localhost:8080` all
  mean "not configured"). While it is not configured, creating a `jwt` server, switching a server to
  `jwt` and minting are refused with `409 mcp.public_url_required`; a server that already is `jwt`
  stays editable, and the workload document fails to derive rather than emit its container without
  the `OP_GATEWAY_*` environment.
- **Keys.** ES256 (P-256) keys in `mcp_signing_keys` ([migration
  150](../reference/data-model.md#4-migration-history-169-migrations)); the PKCS#8 PEM is sealed
  (`enc:`, [Security §13](security-auth-rbac.md#13-secrets-at-rest)), the public half is stored as JWK
  JSON, and the key id is the RFC 7638 thumbprint. `activate_at` is when a key starts signing; the first
  key is created when a `jwt` server first needs one. **Scheduled rotation** (a daily check,
  `RotateMcpSigningKeyIfDue`, also run at start): once the newest key has signed for 90 days the successor
  is stored and published at once, and the old key keeps signing for 24 hours (it is marked replaced at the
  switch time). The JWKS therefore changes when the successor appears and not at the switch, so the
  containers are recreated once, before any token carries the new `kid`. The old key leaves the JWKS 7 days
  after the switch and the daily check then deletes it. **Manual rotation**
  (`POST /api/portal/mcp-signing-keys/rotate`, admin) is the emergency path for a key that may be
  compromised and **revokes**: the new key signs at once (the gateway drops its cached tokens, see
  Minting below), and every key it replaces (the signing key, a pending successor, a key still in its
  overlap) is deleted at once, sealed private half included, so it
  leaves the JWKS and its tokens stop verifying; there is no overlap. A container that relies on
  `OP_GATEWAY_JWKS` rejects the new tokens, and still accepts the old key's, until the announced document
  recreates it. The new key is stored before the old ones are marked and deleted, a signing key exists at
  every moment, and the document change is announced whenever a key was stored, even if a later step (the
  mark, the delete, a container read) fails; the failure is returned (retry "rotate now"). The daily check
  also repairs a rotation whose mark failed after the successor was stored: every other key not yet
  replaced is marked replaced at the newest key's switch, so it leaves the JWKS and the store on the normal
  schedule.
- **Revocation latency after "rotate now".** The gateway's JWKS and every newly minted token change at
  once. A container that reads **`OP_GATEWAY_JWKS`** trusts the old key until the agent has applied the
  pushed workload document (the `workload_config` frame, at once for a connected agent; an agent that is
  not connected keeps its containers on the old environment until it reconnects) and recreated it (a stop
  with up to 10 s grace; an `on_demand` container starts again on the next call). A container that
  fetches **`OP_GATEWAY_JWKS_URL`** trusts it until its own JWKS cache expires: the endpoint sends
  `Cache-Control: max-age=300`, and a library may keep its copy longer, which the gateway cannot shorten.
  The per-server token cache is dropped only in the gateway process that handled the rotation; this
  relies on one gateway process per store ([Configuration §3](configuration.md#3-database-driver-selection)),
  and a second process on the same store would keep sending old-key tokens until they expire (at most
  about 4 minutes).
- **JWKS.** `GET /.well-known/jwks.json` on the public listener, unauthenticated, `Cache-Control:
  max-age=300` (and cached in the process for 5 s, dropped on every key change): the keys not yet replaced
  (the signing key and a pending successor) and those a scheduled rotation replaced less than 7 days ago, in
  a fixed order. The edge
  configurations carry an exact `location = /.well-known/jwks.json` for it
  (`deploy/nginx/locations.conf`, the ConfigMap and the Certificates-page generator).
  `GET /api/portal/mcp-signing-keys` (admin) lists kid, created, rotated, `active` and `published`,
  never key material.
- **Claims.** `iss` the base URL; `aud` `<base>/mcp/<slug>`; `sub` the user id or `service:<id>`;
  `email`, `name` and `groups` (names) for users only; `project`; `token_id`; `client_id` when the
  call came through OAuth; `iat`, `exp` = `iat` + 300 s and a random `jti`.
- **Minting** (`MintMcpJWT(principal, server)`) is cached per `(principal key, token id, OAuth client
  id, server id)`, every input that changes a claim except `iat`, `exp` and `jti`, until 60 s before
  `exp`. Two tokens of one user, or one token through two OAuth clients, therefore never share a JWT.
  "Rotate now" drops the whole cache (a mint that read the old key while the rotation ran does not
  store its token), so the next call to every container server is signed by the new key.
- **Environment.** Every `jwt` container gets `OP_GATEWAY_ISSUER`, `OP_GATEWAY_AUDIENCE`,
  `OP_GATEWAY_JWKS_URL` and `OP_GATEWAY_JWKS` (the JWKS JSON, for containers that cannot reach the
  gateway) in its workload document entry. The environment is part of `spec_hash`, so a rotation (and
  the end of an overlap) changes the hash and the agent recreates the container; the 7-day overlap
  keeps tokens signed before a scheduled switch valid. A rotation pushes the document for every server that
  hosts a `jwt` container. The `OP_` namespace is reserved: an `mcp` definition may declare no env or
  secret name starting with `OP_` (`400 container.env_invalid`), because the agent lets a secret win
  over env.

### 14.5 Reaching the container

The gateway is the container server's MCP **client** (the SDK's client side, in `internal/mcpgw`) and
reaches it only through the agent's workload router. `mcpgw.RemoteOptions` carries what it needs from
the gateway: `RouterAccess` (`gateway.mcpRouterAccess`), `TokenMinter` (the minter of
[§14.4](#144-the-per-server-jwt), built with the same `OP_AI_GATEWAY_PUBLIC_URL` value the portal
gets, so `iss`/`aud` and the containers' `OP_GATEWAY_ISSUER`/`OP_GATEWAY_AUDIENCE` agree),
`InstanceEnv` (`McpInstanceEnv`, [§14.3](#143-users-credentials)) and a server lookup for the list made
on a change. Built-in servers and container servers share everything above the call: the effective
set, naming, rate limit, approval and the call record.

- **The route.** `mcpRouterAccess` requires the workload module (`module_disabled`), reads the
  definition (`not_found`; a definition not of type `mcp` is an internal error) and runs
  `portal.ContainerRoute`, the container URL's runnable checks and router resolution
  ([Workload Containers §5](workload-containers.md#5-the-container-url)); an `mcp` definition without a
  port passes the port check, since a stdio server has none, and one whose agent no longer declares
  `workload_mcp` (downgraded after the server was set up) is refused as `agent_unsupported`, because
  that router would neither move the JWT nor know `/u/` or `/stdio`. The target is
  `<router>/c/<container id>` with the router token, over the container router transport (the agent's
  leaf verified, plaintext only to a mesh or loopback address, HTTP/1.1 only).
- **Every request** carries `Authorization: Bearer <router token>`; for `identity = jwt` also
  `X-OP-MCP-Authorization: Bearer <per-server JWT>`, minted per call. Whatever else a request held
  (`X-OP-*`, cookies, credentials) is dropped, a redirect is never followed, and the caller's own
  credential never reaches the router or the container.
- **Transports.** `http`: the SDK's Streamable HTTP client at `<target>[/u/<key>]<mcp_path>`, without
  the standalone SSE stream; the SDK negotiates the protocol revision. `stdio`: a custom SDK
  transport that opens the relay (`GET <target>[/u/<key>]/stdio`, `Connection: Upgrade`,
  `Upgrade: op-mcp-stdio`, always over HTTP/1.1), expects `101` and frames newline-delimited JSON-RPC
  on the upgraded connection; it initializes with the latest initialize-era revision. The client
  advertises no capability (no roots, sampling or elicitation), so a server sends no such request.
- **Sessions.** One client session per pool key, reused by every call: per stdio instance one
  long-lived session over its relay (calls multiplexed by JSON-RPC id), per HTTP instance one
  session, and for `jwt` one per principal (a server that binds its sessions to the authenticated
  user never sees one change hands). Opening is serialised per key, so one stdio instance never gets
  two relays at once (each would restart the process). A session whose relay or connection broke is
  replaced by the next call, which reopens the relay and initializes again (the agent restarts the
  process); an initialize-era HTTP session the server no longer knows (`404`) is replaced and the call
  retried once. Every session counts the calls running on it: one unused for 5 minutes with no call in
  flight is closed, and one that is replaced (a changed route: another agent, transport, token or
  budget) or broken takes no new call and is closed when its last call ends, so neither the idle
  sweep nor a route change cuts a call short. Opening and reaching the router are bounded by the
  definition's start budget (startup timeout plus 600 s, the same budget as the container URL's
  header timeout); an answer that misses it is `container_unavailable: start_timeout`.
- **Per-user instances.** The instance key is
  `hex(sha256(container id "|" user id "|" credentials version "|" identity hash))[:24]` (`mcpgw.InstanceKey`).
  A service principal sees no tools of a `per_user` server and a call is refused (`refused`, recorded
  as outcome `refused`, the router is not asked);
  a missing required credential is the tool error `credentials_missing`, which names "My MCP
  connections". The environment is computed per call but sent only when the router answers `409
  instance_env_required`: the request is retried once with `X-OP-Instance-Env` (base64 of the JSON,
  encoded without HTML escaping) and a
  second `409` ends the call as `container_unavailable: instance_env_required`. Instances do not survive
  an agent restart, so the `409` can meet a user whose instance existed before.
- **Router answers** (marked `X-OP-Router-Error`; the container's own answers pass to the SDK
  untouched):

| Answer | Tool result |
|---|---|
| `503 container.unavailable` / `instance_stopping` | retried three times after 1, 2 and 4 s (a stop outlasts a single pause), then `container_unavailable: instance_stopping` |
| `503 container.unavailable` / any other reason | `container_unavailable: <reason>` (a reason that is not a plain identifier is dropped) |
| `404 container.not_found` | `container_unavailable: not_found` |
| a per-user environment over the agent's 128 KiB limit (refused before it is sent), or a `431` without the router marker (the agent's HTTP server refused the headers) | `container_unavailable: instance_env_too_large` |
| `401 router.unauthorized` | `container_unavailable: agent_offline`, and a Warn (the agent has not applied the current router token) |
| a route refusal of the gateway (agent offline, no router token, force stopped, …) or a router that accepts no connection | `container_unavailable: <reason>` / `agent_offline` |
| `400 router.bad_instance_env`, `router.stdio_only`, `router.upgrade_required`, `505 router.http1_required`, anything else | `upstream_error` (logged with the code) |

- **The list cache** ([§7](#7-failure-behaviour)). A container server's tools come from a per-server
  cache, never from a `tools/list` on every request. A successful list is shown for 10 minutes and not
  refreshed meanwhile, so a router that fails in that time does not empty it. A stale or missing list is
  refreshed by the next request at most once per 10 minutes per `on_demand` server (a list can
  cold-start it); a `pinned` or force-running container keeps only a 30 s floor between attempts,
  except a `per_user` one, which runs only on-demand instances (a list can cold-start the lister's). A
  request never waits for the refresh of a server that has a last known list: that list is served,
  also while the refresh runs in the background, and a failed refresh leaves the server without tools
  until a later one succeeds. A server never reached contributes nothing; only the list calls
  (`tools/list`, `prompts/list`, `resources/list`, `resources/templates/list`) and a call to that very
  server (`tools/call`, `prompts/get`, `resources/read`, `completion/complete`) wait for such first lists, once for all of them with one overall 10 s
  deadline while their refreshes run concurrently. `initialize`, `ping` and calls to other servers
  never wait for a list, in-process callers neither. A refresh that never reached the router (missing
  credentials, a refusal) does not count against the throttle and keeps a due refresh due. A change of the server (`NotifyChanged`: enabling it, or changing a
  container server's settings such as `identity`, `transport` or `mcp_path`) makes one refresh due
  regardless of the throttle; for a server with `identity = none` the gateway lists it
  at once, one that needs a principal is listed by the next request. A `per_user` server lists from the
  instance of the first user whose request finds the list due (the template instance) and every user
  sees that tool list; a service never starts it. Only the tool list is shared that way (see
  [§14.6](#146-prompts-resources-and-completions) for the per-principal prompt and resource lists). A changed list is announced on the open listen streams.
  Remote tools pass the naming rule and the object-schema check of [§4](#4-aggregation-and-naming) like
  built-in ones (an omission is logged), and at most 1000 are taken from one server.

### 14.6 Prompts, resources and completions

Container servers' prompts, resources and resource templates are passed through; built-in servers
offer none.

- **Lists.** The same refresh that lists a container server's tools ([§14.5](#145-reaching-the-container),
  the list cache) also lists its prompts, resources and resource templates, where the container
  advertises the feature (or does not say), under the same TTL, throttle and first-list rules. A prompt,
  resource or template list that fails keeps the previous one and never fails the refresh; at most 1000
  items of each kind are taken. `prompts/list`, `resources/list` and `resources/templates/list` wait for
  first lists exactly like `tools/list`; `prompts/get`, `resources/read` and `completion/complete` wait for
  the first list of the server they address (the same peek of the request body as for `tools/call`). A
  request never lists a container for itself.
- **Per principal for `per_user` and `jwt`.** A `per_user` instance holds the user's own credentials
  and a `jwt` server knows who asks, so their prompts, resources and templates can be the principal's
  own data (repositories, mails, files). They are therefore cached per server **and principal**, never
  shared like the tool list: a refresh as a principal fills that principal's entry along with the tools,
  and a prompt or resource request (a list, or a get, read or complete on the server) refreshes and
  waits for the caller's own entry when it is due, under the same TTL and throttle. Until the caller's
  own lists are known, the capabilities the template instance advertised stand in for them and the lists
  are empty. A server with `identity = none` keeps one shared entry for everything.
- **Names and URIs.** On `/mcp` a prompt is `<slug>_<prompt>` (`PrefixName`; one that cannot be named is
  left out and logged). A resource URI becomes `mcp+gw://<slug>/<url.PathEscape(original)>`
  (`PrefixResourceURI`, inverted by `SplitResourceURI`): `file:///a b` is
  `mcp+gw://files/file:%2F%2F%2Fa%20b`. A resource template keeps its `{expressions}` and has only its
  literal parts escaped. A URI a client expands from it keeps the client's own escaping of the values
  (RFC 6570), so `resources/read` unescapes only the gateway's part: the tail after the slug is matched
  against the server's cached resources (exactly) and templates (their literals, in order), and the
  expanded values are forwarded exactly as sent, which is what the container's own expansion gives
  (`x%20y`, `a%2Fb` and `100%25` stay as they are). A tail the cache does not explain (a cold cache) is
  unescaped as a whole. Embedded resources and resource links inside prompt messages are rewritten the
  same way, and a read result's URIs are mapped to the exposed form (the requested URI is returned as
  asked). Tool results keep the container's URIs.
  `/mcp/<slug>` leaves names and URIs unchanged. Lists are ordered by slug, then name or URI.
- **Get, read, complete.** A receiving middleware answers `prompts/get`, `resources/read` and
  `completion/complete` itself, before the SDK looks the name up, so a prompt or URI that the cache does
  not know yet (a cold cache, a URI matching a template) still reaches the container, which decides. The
  call goes through the same pooled session and per-request authentication as a tool call (the caller's
  JWT, the per-user instance); `resources/read` maps the URIs of the contents back to the exposed form.
  `completion/complete` routes by the prefixed prompt name or resource URI of its `ref`. A slug outside
  the request's set, and a `per_user` server for a service principal, are an unknown prompt (`-32602`) or
  a resource not found, never a hint that the server exists. These calls count against the same per-server `calls_per_minute`
  limit as `tools/call` (over it: a JSON-RPC internal error `rate_limited: retry after N s`), get one
  structured log line (`mcp feature call`) and an OTel span (`mcp.<method>`), and are **not** written to
  the persisted call log (that records tool calls; no schema change).
- **Failures.** A container's own JSON-RPC error (an unknown prompt, a resource not found) passes
  through with its code and message. The router's answers use the vocabulary of the table in
  [§14.5](#145-reaching-the-container) as a JSON-RPC internal error (`-32603`) with the message
  `container_unavailable: <reason>`; missing credentials give `credentials_missing: ...`; anything else
  is `upstream_error` (logged).
- **Capabilities.** `prompts` and `resources` (without `subscribe`, and without `listChanged`: the
  gateway does not signal prompt or resource list changes) and `completions` are advertised when a
  usable container server in the request's scope has cached prompts or resources, or, for a `per_user`
  or `jwt` server whose lists for the caller are not known yet, advertised them (completions: when the
  container advertised them). Capabilities are decided at `initialize`, which never waits for a list, so
  a usable server that was **never listed** counts as possibly offering them, but only until its first
  refresh has reached the router: a connection made before that advertises them, and the first
  `prompts/list` or `resources/list` (which waits) then tells the truth. After a failed refresh nothing is
  advertised for it until a list succeeds, and a listed server's missing features are not advertised.
  A prompt, resource or template that cannot be exposed (name or URI invalid, refused by the SDK) is left
  out and logged (`mcp.prompt_name_invalid`, `mcp.resource_uri_invalid`, `mcp.resource_template_invalid`).
- **Not offered.** Resource subscriptions. The gateway's client side advertises no sampling or
  elicitation, so a container never asks for them.

## 15. Tool calling in the portal chat: the document format

The portal chat runs the tool loop in the backend; this section is the **document format** that loop
persists and replays. Code: `gateway/backend/internal/portal/service_chats_tools.go`, `writeAssistant`
and `buildAPIHistory` in `service_chats.go`; the UI side is `chatDoc.ts`.

- **Messages.** An assistant message gains `tool_calls` (`id`, `server_slug`, `tool`, `arguments`) and,
  while approvals are open, `pending_approval` (call ids). A new role `tool` holds one result:
  `tool_call_id`, `content` (an array of `text`, `image_url` and `file` parts; any other part is dropped when
  storing), `outcome`. A document without tool calls carries none of these keys and is written exactly
  as before.
- **Rounds keep their order.** Each tool round is stored as it happened: `assistant{content,
  tool_calls}`, its tool messages, the next `assistant{...}`, and so on, the final answer last.
  `AssistantTurn.Rounds` is that ordered list (`ToolRound`: the round's text, calls, results, pending
  ids); the turn's own fields are the final answer. A turn that ends on pending approvals
  (`awaiting_approval`) has no final message when it has no final text: the last round's assistant
  message, carrying `pending_approval`, is the last message and carries the status.
- **Writer.** `writeAssistant` replaces the trailing turn block: the last assistant message and, when
  tool rounds lead up to it, every earlier round back to the user's message. A checkpoint and the
  commit overwrite each other and never duplicate, a continuation after an approval rewrites the whole
  block, and the block keeps its first message id (rounds are `<id>`, `<id>_r1`, ..., the final answer
  `<id>_final`). A round whose calls are still running belongs to the block, so a checkpoint
  replaces it rather than adding a copy; stale copies of a round that older versions left behind (an
  assistant message whose call ids all recur in a later one, and a tool result whose call id recurs in a
  later result) are dropped whenever the document is read.
  The whole new block is vetted for blob references.
- **Stored cut.** A result's text is stored cut to 20 000 characters in total, marked
  `\n[truncated: N characters omitted]`; text parts after the cut are dropped. Images go through the
  chat blob mechanism at commit and are stored as references, never inline (MCP `image` content is
  turned into an `image_url` part first). An image the blob store would refuse (a type outside the
  allow-list such as SVG, an empty media type, bad base64, over the per-blob cap, a foreign blob
  reference, any other url) is replaced by a text note before storing, so a tool result can never fail
  a checkpoint or the final commit. The live round applies the same rule (`ToolRoundsHistory`), so such
  an image never reaches the model either. A textual embedded resource becomes text. Binary MCP
  content (`audio`, and a `resource` with bytes) becomes a **`file` part**
  `{"type":"file","file":{"url","name","mime_type","size"}}` (`url` a data url until the checkpoint,
  `name` from `mcpgw.FileName`: the content's own `Name` (a built-in's name for the file, which has no
  wire form; `web_fetch` sets the `Content-Disposition` name), else the URI's last path segment, else
  `file` plus the media type's extension; a name counts only when `mcpgw.ValidFileName` accepts it:
  valid UTF-8 of at most 255 bytes, not `.` or `..`, without `/`, `\`, `"`, C0/C1 controls, DEL,
  format characters (Unicode Cf: bidi overrides and isolates, LRM/RLM, zero-width) or U+2028/U+2029),
  and the same checkpoint moves its bytes into `chat_blobs` under its own media type and
  rewrites the `url` to the blob. A file over the per-blob cap (or of a malformed type, or a foreign
  blob) becomes the note `[file omitted: too large]` (or an `unsupported`/`unavailable` variant), so a
  result still never fails a commit. A textual resource without text is an empty text, not a file; a
  binary one without bytes is `[empty file omitted]`. A round's checkpoint that fails is logged
  (warn, `chat run: the round checkpoint failed`): its files stay data URLs, the model is told
  `[file omitted: unavailable]` for them, and a later write may still store them.
- **Run budget for binary bytes.** Each binary part (image, audio, binary resource) waits in the loop's
  rounds as a base64 data URL until the round's checkpoint stores it, and one answer may make 50 calls,
  mostly in one round. So the decoded binary bytes of one run's tool results are bounded by
  `chatRunBinaryBudget`, **64 MiB**: each part is counted against it before it is encoded, and one that
  no longer fits becomes `[file omitted: too large]` (an image `[image omitted: too large]`) instead; the
  run goes on, and the text of the result is kept. The per-blob cap (20 MiB) still bounds each file. A
  continuation after an approval is a run of its own with its own budget. Transcripts written before this carry the old text notes
  `[binary resource omitted]` and `[audio omitted]` literally and replay unchanged.
- **Compaction.** When the stored messages exceed 80 % of `MaxChatContentBytes` (settings included),
  the oldest tool results are cut to 2 000 characters each, oldest first, until the document fits, in
  the commit that writes the answer. If that is not enough they are cut further, oldest first, to the
  cut marker alone. Cutting an already cut text adds to its count, so it is idempotent. Only a document
  whose non-tool content alone is over the cap still fails with `portal.chat_too_large`.
- **Replay.** `buildAPIHistory` sends an assistant message's calls as OpenAI `tool_calls` with
  `function.name` `<server_slug>_<tool>` (the aggregate name; portal may not import `mcpgw`, so the
  helper is a local mirror of `mcpgw.PrefixName`) and `function.arguments` as a JSON string, and each
  `tool` message as `role: "tool"` with `tool_call_id`, in the stored order. A call with no stored
  result (an interrupted round, an approval still open) and a result without its call are left out,
  because an upstream refuses either; an assistant message left with neither text nor calls is left out.
  A `file` part outside a tool message (a client may post one in a user turn; it is stored as a blob like
  any file) is replaced by the text note `[file omitted]` (`withoutFileParts`): its url is a gateway path
  no upstream can fetch, and files reach the model only from tool results, as their reference line.
- **Images, files and the model.** A `role: "tool"` message always carries text only (Chat Completions
  accepts nothing else there). `ToolResultForModel` gives text as text (capped at 100 000 characters in
  the live round) and, for a model without image input, the note `[image omitted: model has no image
  input]` for each image. A stored file is never sent as media, to any model: it reads as the reference
  line `[file blob_<id> "<name>" <mime> <n> bytes]` (`portal.FileRefLine`), which a later tool call can
  name the file by. A stored image gets a reference line too, for every model: `[image blob_<id>]`
  (`portal.ImageRefLine`; an image part keeps no name, type or size, so the line carries none, the
  picture shows the rest), so the model can hand any tool image to `edit_image` or `files write`
  `source`, not only the built-in image server's `img_` ids; for a model without image input the
  omission note follows it. For a model with image input the images of a round's results follow that
  round's tool messages in **one synthetic `role: "user"` message** (`ToolImageParts`,
  `ToolImagesMessage`: the text `[images returned by <server_slug>_<tool>]` and the `image_url` parts),
  and a result that is only images reads its reference lines and `[image returned: see the next
  message]`. An agent session gets the same image line after the image block it keeps
  ([§18](#18-run-tokens-on-mcp-and-approval-for-agents)). The same rule applies live and on replay.
  `PrepareChatRun` takes the flag from the model listing (`ModelDTO.Vision`, through the run-as token
  when one is set; a model not listed counts as without vision), read only when the history holds a
  tool result. Stored image references are inlined by
  the existing blob resolution step.
- **UI.** `ChatUiMessage` reads the snake_case keys as `toolCalls` (`serverSlug`), `pendingApproval`
  and `toolCallId` and writes them back at the document boundary (`toUiMessage`, `toStoredMessage`,
  used by the save path and by `edited_history`); the backend renames camelCase tool keys of an edited
  history defensively. The status `awaiting_approval` is a new `ChatMessageStatus`. Title,
  first/last-user helpers, the empty-tail check and the image-attachment gate ignore tool messages, and
  the chat view does not render them as bubbles.

## 16. Tool calling in the portal chat: the loop and approval

The chat run executor runs the tool loop entirely in the backend, so it keeps going with no browser
connected; the frontend only displays. Code: `gateway/backend/internal/gateway/chat_runs_tools.go`
(the loop), `chat_approval_endpoints.go` (the approval answer and the server list),
`portal/service_chats_approval.go` (claims, denials, the server list). [ADR-172](../09-architecture-decisions.md#adr-172--chat-tool-approval-is-set-per-server-with-a-per-chat-override-waiting-is-not-a-run) records the approval
model.

### 16.1 Which servers a chat uses

- `settings.mcp_server_ids` is the chat's selection; empty or absent means **no tools**, and the run is
  the plain text run (`ListTools` is not even asked). `settings.tools_always_allow` is the chat's
  "always allow" (off by default). Both are omitted when unset, so a chat without tools keeps its bytes.
  The always-allow is **server-owned**: a send whose settings omit it keeps the stored value, and only
  an explicit value in the settings or an approval answer's `always_allow_chat` changes it. In a **project
  chat** it is each member's own: the chat keeps the members who allowed it in
  `settings.tools_always_allow_users`, a member's value adds or removes that member only (a submitted set is
  dropped, the chat-wide flag is never stored), and a turn auto-approves only for a member in the set
  ([File Areas §14](file-areas.md#14-file-projects)).
- **The token says which servers a caller may use.** The run's principal (`chatPrincipal`) depends on
  who started the run (or answered its approvals):

  | Caller | Run-as token | Principal | Servers it may use |
  |---|---|---|---|
  | interactive session (no token id) | none | the owner, full grant | the owner's granted servers |
  | interactive session | set | the run-as token | the run-as token's effective set |
  | bearer token | none | the bearer token | its own effective set (`mcp_access`, as on `/mcp`) |
  | bearer token | set | the run-as token | the run-as set intersected with the bearer's own set |

  A token with `mcp_access: none` therefore gets no tools through the chat either, as on `/mcp`. The
  selection is narrowed to these servers on every round (`mcpgw.ListTools(principal, ids)`, after the
  bearer bound; the wildcard `*` is never passed), so a server that stopped being usable drops out
  silently. A run-as token that no longer authorizes offers no tools.
- `GET /api/portal/chats/{id}/mcp-servers` lists what the chat's picker may offer to the caller asking,
  by the same table (`portal.ChatMcpServers`). It is empty, not an error, while the module is off or the
  run-as token is unusable.
- **Models without tool support.** When the run model's listing reports `tools: false`
  (`portal.ChatModelSupport`, run-as aware; a model the listing does not carry counts as capable), a
  selection is kept but ignored: the run is the plain text run and offers nothing. The picker is
  disabled for such a model, with a hint.

### 16.2 The loop

- Each round sends the history and the selection's tools as Chat Completions function tools
  (`{type:"function", function:{name:"<slug>_<tool>", description, parameters}}`) to the gateway's own
  `/v1/chat/completions`, as a plain run does, so every round is an ordinary usage row of the chat. The
  streamed `tool_calls` deltas are assembled by index.
- Calls get ids of the gateway's own (`call_<hex>`; an upstream's ids repeat across rounds) and run
  **in process** through `mcpgw.CallTool` with endpoint `chat`: the `/mcp` grant checks against the
  current effective set, the per-server rate limit and a call record. A name outside the offered set is
  answered `unknown_tool` (outcome `refused`), arguments that are not a JSON object
  `invalid_arguments` (outcome `tool_error`); neither reaches a server, and both leave a call record
  (`mcpgw.RecordLocalCall`) as `/mcp` would.
- Results go back to the model as described in section 15 (text capped at 100 000 characters in the
  live round, images by the model's vision), and the loop asks again until an answer has no calls.
- **Limits:** at most 20 tool rounds and 50 tool calls per assistant answer. Every answered call counts
  towards the 50, whether it ran or was answered by the loop itself (refused, invalid arguments,
  denied), in a fresh run and in a continuation alike. A call over the limit is answered
  `tool_call_limit`, also one that would need approval: a waiting call holds its place in the budget,
  so the user is never asked to approve a call that could only be refused. At either limit the tools
  are withdrawn for a final round.
- **Persistence:** every round is checkpointed into the chat document right after its calls are
  answered, and the periodic checkpoint writes the rounds plus the text of the round in progress
  (writes are serialized, so an older one never lands after a newer one). An image or file a tool returned is
  stored as a `chat_blobs` row by the first write that carries it; the loop then holds the reference
  (`CheckpointToolAssistant` returns the stored urls, `portal.StoredBlobRounds` swaps them in, for
  `file` parts as for images), so later
  checkpoints and the commit reuse the row instead of storing the image again. Runs stay in memory and
  nothing resumes after a restart: a pending last turn with no active run shows as interrupted.
- **Cancel and delete:** the tool calls run on the run's context. Stop or a chat delete cancels it and
  the loop ends `canceled`. Every call of the last round still without a result (the one in flight,
  the ones not reached, or calls a continuation claimed and did not run yet) is answered with the tool
  error `canceled` (outcome `canceled`), so nothing is silently lost and the answer replays as it
  reads. A deleted chat is not written back. A gateway restart answers nothing: calls a continuation
  claimed and had not run then have neither a result nor `pending_approval`, replay drops them
  (a call without a result is left out) and the turn shows as interrupted.

### 16.3 Approval

- A call needs approval when its server's `approval` is `required` and the chat's
  `tools_always_allow` is off, in a project chat when the turn's member is not in
  `tools_always_allow_users` (`needsApproval`). Built-in servers default to `auto`, container servers
  to `required`. The setting is read the same way here and for an agent session
  ([§18](#18-run-tokens-on-mcp-and-approval-for-agents)), for the tool and for the files `write` a save is
  judged against (`Gateway.approval`): settings that do not parse fall back to the stored `approval` with
  the kind's default (`mcpconf.ApprovalOf`), so a files server with unreadable settings asks.
- A call that **saves into the file area** (a `save_to` argument that is not empty, on a web search or
  images server) also needs approval when its server's `save_to` is `files_rules` and the `write` tool of a
  files server among the run's tools needs it (`mcpgw.SaveToApproval`; `required` if one of several
  does). With no files server among the run's tools (none granted, or none selected in the chat) it is
  `required`: a save never runs unasked because the files rules could not be judged; the save itself
  checks the grant. `area_rights` adds no approval. Whether a call saves is decided as the tools decode
  their arguments (a `save_to` key in any case, the last of several winning), so the check and the tool
  never disagree. The chat's always-allow (`tools_always_allow`, per chat or per project member) is not
  remembered per tool: it lets every call of the chat run unasked, a files `write` as much as a save, so a
  save under it is what a files write under it is.
- **Waiting is not a run.** A round with such calls first runs its `auto` calls, then stores the round
  with `pending_approval: [ids]`, and the run ends with the terminal status `awaiting_approval` (also
  the message status). The run slot and the per-user count are released; the chat's
  `chats.pending_approval` flag (the list's `pending_approval`, derived from the document on every
  write) is set.
- `POST /api/portal/chats/{id}/approvals` `{decisions:[{call_id, allow}], always_allow_chat?}` answers
  them. Under a per-chat lock it checks that the last answer waits (409 `chat.no_pending_approval`
  otherwise, also when a named id does not wait), reserves a run with the normal limits (409
  `portal.chat_run_active`, 429 `portal.chat_run_limit`) and claims the ids in one document write
  (the round loses `pending_approval`, its status turns `pending`; `always_allow_chat` stores
  `tools_always_allow`, in a project chat the answering member's entry). A waiting call without a decision counts as denied. Of two racing answers one
  gets `201 {run_id, chat_id, status}`, the other 409 `chat.no_pending_approval`.
- The **continuation run** runs the allowed calls, answers the denied ones with the tool error
  `denied_by_user` (outcome `tool_error`), and continues the loop with the answer's earlier calls
  counting towards the limits. It runs as the caller that answered (16.1): a bearer token's answer
  allows only calls on servers in its own set, and an allowed call outside it is refused
  `unknown_tool` with a call record. Pending approvals do not expire.
- A **new user message** (typed, edited history, or a spoken voice turn) answers every waiting call
  `denied_by_user`, stored before the new turn.

### 16.4 Run events

The run stream (`/api/portal/chats/{id}/runs/{runId}/events`) carries two more events while a tool run
is active:

- `event: tool_call`, data `{"type":"tool_call","call":{"id","server_slug","tool","arguments"}}`, when
  a round's calls are known;
- `event: tool_result`, data `{"type":"tool_result","call_id","outcome","content"}`, with the result's
  text cut to 2 000 characters (an image reads `[image]`).

The run's text buffers hold the round in progress: they start empty every round, so `delta` events
after a `tool_call` belong to the next round, and a snapshot carries the current round's text only.
Tool events are not replayed by a snapshot; the document, checkpointed after every round, holds the
calls and results. Calls answered in a continuation get a `tool_result` but no new `tool_call`. A run
ending `awaiting_approval` sends `done` with that status and no content.

### 16.5 The chat UI

The chat toolbar's server picker (`McpServerPicker`) lists `GET /chats/{id}/mcp-servers` and edits the
chat's selection, with the chat's "always allow" beside it and "save as default" (the preference
`mcp_default_server_ids`, which seeds new chats with the servers usable at the time). The selection is
stored and sent as the user made it: an id the list no longer offers (module off, server disabled or
no longer granted, run-as token unusable) stays in `mcp_server_ids`, shows ticked and marked "no longer
available", and counts only once it is offered again; unticking it drops it. Each call renders as a
collapsed block (server, tool, arguments, and the result collapsed inside it); a result's images show
inline below the block. Each of those images has a download button, and a result with text has one
inside its result block that saves the text as `.json` when it parses as a JSON object or array and as
`.txt` otherwise, named `tool-<server>-<tool>-<call id>[-<n>]`; a failed image download shows an inline
error under that image. A result's binary files (`file` parts: a PDF, a spreadsheet, a clip, any type)
show below the images as chips reading `name · media type · size` (each part only when the tool
reported it), with a download button that saves the file under the name the tool gave, as it is; a
failed file download shows an inline error under that chip. An audio file of a type the blob endpoint
serves inline (`audio/wav`, `audio/webm`, `audio/mpeg`, `audio/mp4`, `audio/ogg`) also gets a player
beside its chip (`AudioTurn`, which fetches a stored clip once and plays an object URL; the chip keeps
the one download); every other type gets the chip only. In an agent session's transcript, a tool call
whose text carries a reference line of a file kept for it (`[file blob_… "…" … … bytes]`, or `[image
blob_…]`, [§18](#18-run-tokens-on-mcp-and-approval-for-agents)) offers that file as the same chip below
the call's text (`agentToolFiles`, `AgentToolBlock`); the text itself stays as the agent read it. The
blob endpoint serves the file to whoever may read the chat. A turn that waits shows Allow and Deny per call, "always allow in this chat",
and a submit that answers `POST /approvals`. The chat list shows a badge for `pending_approval`, and a
run that ends `awaiting_approval` raises one notice per chat while the page is open; the notice goes
when the chat no longer waits (answered, a new message, a new run, or the list's flag cleared).

## 17. OAuth browser login for MCP clients

External clients first use an API token as the bearer. This chapter covers the second way in: an MCP
client that knows only the `/mcp` URL discovers the gateway's authorization server, registers, and
sends the user through a browser login. A client connected this way **inherits live from an API token
the user picks at consent** (its settings, limits, budgets, project and MCP access; a disabled parent
locks the connection). It covers the discovery documents, the two ways a client is identified
(migration 152), the authorization request and consent, the tokens, their resolution on `/mcp*` and
the portal view ([ADR-173](../09-architecture-decisions.md#adr-173--oauth-grants-inherit-live-from-a-parent-api-token-and-are-valid-only-on-mcp)).

**The module switch.** The authorization server belongs to the MCP module and reads the same cached
switch as `/mcp` (`Server.oauthModuleOn` in `internal/gateway/oauth_metadata_endpoints.go`). While
the module is off, or its switch cannot be read (`500`, fail closed), the discovery documents,
`POST /oauth/register`, `GET /oauth/authorize` (a static `404` page), `POST /oauth/token` (both
grants) and the consent routes `/api/portal/oauth/requests/*` (`409 mcp.module_disabled`, as every
portal MCP route) refuse before anything is read, counted, fetched or stored; the others answer
`404` (`mcp.not_found`, in the RFC error body for register and token). Nothing is revoked:
`POST /oauth/revoke`, the connected applications and Disconnect keep working so a user can still cut a
connection, and a grant works again (refresh included) once the module is back on, as long as its
refresh token has not expired meanwhile: refreshes are refused while the module is off, and a grant
left with no live token is removed by the daily sweep, which runs with the module off too
([§17.3](#173-tables)). Their access tokens are useless meanwhile, since `/mcp*` answers `404`.

### 17.1 Metadata

All of these answer `409 mcp.public_url_required` while `OP_AI_GATEWAY_PUBLIC_URL` is unset or the
default; the base is the origin only (`mcpconf.PublicBaseURL`, the same source the JWT minter uses).
They are public, CORS-open (`Access-Control-Allow-Origin: *`, preflight answered) and cached for 60 s.

- `GET /.well-known/oauth-protected-resource` (RFC 9728) for `/mcp` (also served path-inserted, at
  `/.well-known/oauth-protected-resource/mcp`), and
  `GET /.well-known/oauth-protected-resource/mcp/<slug>` for one server, answered for any
  well-formed slug without a lookup so the public metadata does not tell which servers exist (`404
  mcp.server_not_found` only for a malformed one: a slash, `?`, `#`, `%`, or a resource over 2048
  bytes): `resource` (`<base>/mcp` or `<base>/mcp/<slug>`), `authorization_servers:
  [<base>]`, `scopes_supported: ["mcp"]`, `bearer_methods_supported: ["header"]`.
- `GET /.well-known/oauth-authorization-server` (RFC 8414): `issuer`, `authorization_endpoint`
  (`/oauth/authorize`), `token_endpoint` (`/oauth/token`), `registration_endpoint`
  (`/oauth/register`), `revocation_endpoint` (`/oauth/revoke`), `response_types_supported: ["code"]`,
  `grant_types_supported: ["authorization_code", "refresh_token"]`, `code_challenge_methods_supported:
  ["S256"]`, `token_endpoint_auth_methods_supported: ["none"]`, `client_id_metadata_document_supported:
  true`, `authorization_response_iss_parameter_supported: true`, `scopes_supported: ["mcp"]`.

The bundled nginx (and the Certificates-page edge proxy configuration) forwards `/.well-known/oauth-*` and `/oauth/` to the gateway (`locations.conf`, the
ConfigMap and the Certificates-page edge configuration); the prefix does not touch the exact
`/.well-known/jwks.json` location or the ACME challenge prefix.

### 17.2 Clients

Pre-registration is not offered. Preferred are **client ID metadata documents**; dynamic
registration remains for clients that still use it.

- **Client ID metadata document (CIMD).** A `client_id` that is an https URL (with a path and no
  dot segments, query, credentials or fragment) is fetched through `safefetch` (public addresses only,
  5 s timeout, 64 KiB cap, no redirects, and the gateway's own listen addresses refused as for
  `web_fetch`, `Service.SetOAuthDenyAddrs`): a document over the cap is refused with
  `safefetch.ErrTooLarge`, never truncated. The response must be `application/json`, a JSON object
  whose `client_id` equals the URL, with `redirect_uris` (1 to 20, each valid) and, if present,
  `token_endpoint_auth_method` `none` and no `client_secret`. `client_name` is cleaned (control
  characters out, 120 bytes) and used for display, the host when empty. A failure is
  `invalid_client`. Fetching is bounded: the result is reused for 1 hour from a bounded in-memory
  cache (256 documents), concurrent resolves of one URL share one fetch, and each client IP may
  cause at most 30 real fetches per hour (`429 oauth.rate_limited` / `ErrOAuthRateLimited`; cache
  hits do not count). **Resolving writes no row**: the authorization endpoint persists the client
  (`Service.PersistOAuthClient`, `oauth_clients`, `kind = cimd`) only when it issues a code for it,
  after which the stored row is served for an hour and refreshed in place.
- **Dynamic registration** (`POST /oauth/register`, RFC 7591). Creates an `oauth_clients` row (`kind =
  dcr`, public, `token_endpoint_auth_method: none`) and answers `201`. `redirect_uris` are required
  and validated (`invalid_redirect_uri`); grant types other than `authorization_code` and
  `refresh_token`, response types other than `code`, other auth methods and scopes other than `mcp`
  are `invalid_client_metadata`. Every error of this endpoint has the RFC 7591 body
  `{"error","error_description"}`, including `429` (`error: oauth.rate_limited`) and `409`
  (`error: mcp.public_url_required`). Every attempt counts toward **20 per hour per client IP**
  (IPv6 per /64), and valid registrations from all addresses together toward **200 per hour**, so
  many networks cannot grow the table without bound; metadata-document clients do not register and
  are unaffected. The ceiling is a deliberate trade-off: about ten IPv6 /64s at 20 each use it up and
  refuse every new dynamic registration for the rest of the hour, repeatably, while existing clients,
  their grants and metadata-document clients keep working. The bounded table was preferred over an
  unbounded one. An operator notices a trip from the Warn log line `oauth: dynamic client
  registration ceiling reached`, logged at the first refusal and again only after a registration was
  accepted in between; clients see `429 oauth.rate_limited`. Clients unused for 30 days are swept daily unless they still have a grant (dead
  grants go first in the same pass, [§17.3](#173-tables)).
- **Client IP.** A public peer is the client. When the peer is loopback or private (the bundled
  nginx), the client is the `X-Forwarded-For` entry `OP_AI_GATEWAY_TRUSTED_PROXY_HOPS` positions
  from the right (default 1; fewer entries than hops: the leftmost; no usable entry: the peer). Count
  one per reverse proxy that appends to the header, the bundled nginx included: docker-compose as
  shipped is `1`; every proxy in front of the bundled nginx (the Certificates-page **edge proxy**, an
  operator's Traefik, Caddy or load balancer) adds one; the shipped Kubernetes manifests set `2`
  (Ingress controller, then the `op-gateway-web` nginx). Too low, every client behind the extra
  proxy shares one rate bucket.
- **Redirect URIs.** Allowed: `https`; loopback `http://127.0.0.1:<port>`, `http://[::1]:<port>`
  and, since some clients send it, `http://localhost:<port>`; private-use schemes `vscode`, `cursor`
  and reverse-domain schemes (`com.example.app`). No fragment, no credentials. Matching is exact,
  except that a loopback URI ignores the port (RFC 8252); the host literal, path and query must still
  be equal, so a registered `127.0.0.1` does not match `localhost`.

### 17.3 Tables

`oauth_clients`, `oauth_grants`, `oauth_codes` and `oauth_tokens` ([data model](../reference/data-model.md)).
Codes and tokens are stored as hashes only; a code cascades from the user and the parent token (it
exists before its grant), a token from its grant, a grant from the user and the parent token. The
store consumes a code with one conditional update, so exactly one caller wins, and rotates a refresh
token once (a second rotation reports reuse). Expired codes and tokens are swept hourly. Once a
day, before the unused clients, the gateway deletes every grant that was created over an hour ago
and has no access or refresh token left unexpired: such a grant can neither call `/mcp` nor be
refreshed (an expired refresh token is `invalid_grant`, [§17.5](#175-tokens)), so the dead
connection leaves the connected applications and stops holding its client. The hour spares a grant
whose code exchange is still storing its tokens.

### 17.4 Authorization and consent

`GET /oauth/authorize` (`internal/gateway/oauth_endpoints.go`, `Service.BeginOAuthAuthorization` in
`internal/portal/service_oauth.go`) is unauthenticated and GET only (`HEAD` is `405`: the request
holds state, counts the limit and may fetch a client document, which a HEAD must not do). Each
parameter may appear once (a repeat is a `400` page). Each client IP may start 120 requests per hour
(`429` page); with the hop count right ([§17.2](#172-clients)) that bucket is the client's own. It
validates, in this order:

1. the client (`ResolveOAuthClient`, with the request's client IP for the document fetch limit) and the
   `redirect_uri` against its registered URIs ([§17.2](#172-clients)). Either failing is answered
   with a small static `400` page and **never redirected** (RFC 6749 4.1.2.1);
2. then, as a `400` page with a **"Return to the application" link** to the redirect URI carrying
   `error`, `error_description`, `state` and `iss`, which the user clicks (anyone can register a
   client, so the gateway never navigates to a redirect URI on its own before the user has seen the
   consent page, RFC 9700 4.11.2; [ADR-173](../09-architecture-decisions.md#adr-173--oauth-grants-inherit-live-from-a-parent-api-token-and-are-valid-only-on-mcp)):
   `response_type=code` (`unsupported_response_type`), a non-empty `state` of at most 1024 bytes,
   `code_challenge_method=S256` with a 43-character base64url `code_challenge` (plain or missing PKCE:
   `invalid_request`), `scope` only `mcp` (absent means `mcp`; anything else `invalid_scope`), and
   `resource` exactly `<base>/mcp` or `<base>/mcp/<slug>` of an existing server (an unknown slug
   is told apart here, but only after a matching client and within the per-IP limit; anything else,
   absent included: `invalid_target`).

A valid request is held in memory for **10 minutes** (at most 10 000; when full, the expired go
first, then those expiring soonest, a request no user has opened yet before one a user has opened, so
a flood of unopened requests cannot push out a real login) under a random id, and the browser is sent (`302`) to the portal's consent route
`/portal/oauth/consent?request=<id>`. The portal shows its normal login (password plus TOTP when
enrolled) in place on any route while there is no session and stays on the route afterwards, so this
one redirect is the login with return.

The consent page (`OAuthConsent` in the portal frontend) refuses to be framed: the shipped nginx sends (the Vite dev server does not), from its location
`= /portal/oauth/consent` (the shared `locations.conf` and the k8s ConfigMap),
`Content-Security-Policy: frame-ancestors 'none'` and `X-Frame-Options: DENY`, and serves
`index.html` itself because a `try_files` URI fallback would redirect internally into `/portal/`
and lose the headers. The SPA is served by nginx, never by the gateway process, and an edge proxy
passes the upstream headers through. `nginx-config.test.sh` pins both headers in all three
configurations. The portal's connected-applications list, the connections on a token's detail and
the admin users' `oauth_grant_count` column are the frontend of the routes below.

The consent page reads `GET /api/portal/oauth/requests/{id}`: client id and name, the redirect host,
the resource (with the server's slug and name), the expiry and the **parent-token candidates**: the
user's own active, unexpired user tokens with `gateway:use` and `mcp_access` other than `none`, each
with `covers_resource`: whether its effective MCP set holds the requested server (any server for
`/mcp`). A token without it may still be chosen, but the connection meets `404` until its selection
changes. Only a
portal session of a user may read or decide (an API token or a service principal is `403
portal.principal_forbidden`); the first user who opens a request owns it, and for anyone else, as
for an unknown, expired or decided one, it is `404 oauth.request_not_found`.

`POST /api/portal/oauth/requests/{id}/decision` (session, `X-OP-CSRF: 1`) takes `{"allow": bool,
"parent_token_id": string}` and answers `{"redirect_url"}`, where the page sends the browser:

- **Allow** with a candidate (else `400 oauth.parent_token_invalid`, and the request stays open):
  the client is persisted (`PersistOAuthClient`) and a single-use authorization code (60 s, stored
  hashed with the user, parent token, client, redirect URI, resource and challenge) is issued; the
  redirect carries `code`, `state` and `iss` (RFC 9207).
- **Deny** redirects with `error=access_denied`, `state` and `iss`.

Either way the request is gone afterwards. These are the only redirects to the client: the user has
seen the consent page and chosen.

### 17.5 Tokens

`POST /oauth/token` takes a form body (`application/x-www-form-urlencoded`, at most 64 KiB, each
field once) and answers the RFC 6749 token response or `{"error","error_description"}`, always
`Cache-Control: no-store` and CORS-open. Clients are public: no client authentication.

- **`authorization_code`** needs `code`, `redirect_uri`, `client_id` and a `code_verifier` of 43 to 128
  unreserved characters (`invalid_request` otherwise). The code is consumed atomically first; then an
  expired code (60 s), another `client_id`, `redirect_uri` or `resource` (an absent `resource` is the
  code's), a verifier whose S256 hash is not the challenge, or a parent token that is no longer a
  candidate (read live) is `invalid_grant`, except that another `resource` is `invalid_target` (RFC
  8707 2.2). The exchange creates the grant (its id derived from the
  code's hash) and issues an **access token** (`opmcp_at_` plus 43 base64url characters, 1 hour) and a
  **refresh token** (`opmcp_rt_` plus 43, 30 days), both stored as SHA-256 hashes, bound to the
  client, the grant and the resource, with the code's hash as their family. A code presented a
  **second time** revokes that family and deletes the grant its first use created (RFC 6749 4.1.2).
  The second presentation also marks the code reused, and the first exchange checks that mark after
  storing its tokens: if the second ran before the grant existed, the first exchange revokes what it
  just stored and answers `invalid_grant`.
- **`refresh_token`** needs `refresh_token` and `client_id`. An unknown, revoked or expired token,
  another client's, one for another `resource`, a grant that is gone or a parent that is no longer a
  candidate (the exchange's rule, read live: disabled, expired, without `gateway:use` or with
  `mcp_access: none`) is `invalid_grant` (a deleted parent also deletes the grant); one for another
  `resource` is `invalid_target`. The token is
  **rotated**: a new access token and refresh token (30 days from now, so the lifetime slides) are
  stored first, then the presented one is spent, so a failure in between leaves the client its
  refresh token. Presenting a **spent refresh token** again, or losing the rotation to a concurrent
  refresh of the same token, revokes every token of the grant and deletes it (reuse detection); the
  loser answers `invalid_grant`.
- Any other `grant_type` is `unsupported_grant_type`; without a public base URL the endpoint answers
  `409 mcp.public_url_required`.
- **Lifetimes** are `OP_AI_GATEWAY_OAUTH_ACCESS_TTL` (default `1h`, 30 s to 24 h) and
  `OP_AI_GATEWAY_OAUTH_REFRESH_TTL` (default `720h`, 1 h to 2160 h); a value outside its bounds stops
  the gateway at startup ([config](../reference/config-env.md)).
- **Revocation** (`POST /oauth/revoke`, RFC 7009, form `token` and optional `client_id` and
  `token_type_hint`) answers `200` for any token, known or not (`400 invalid_request` only without
  `token`). Revoking an access or a refresh token disconnects its grant: every token of the grant
  stops working and the grant is deleted. A token issued to another client than the `client_id`
  given is left alone (still `200`, RFC 7009 2.1).
- **Last used.** The exchange, a refresh and a `/mcp` request write the grant's and the client's
  `last_used_at`, at most once per grant per 10 minutes (an in-memory throttle), which keeps a used
  client out of the 30-day sweep.

### 17.6 Resolution and locking

On `/mcp*` an `opmcp_at_` bearer resolves through `Service.ResolveOAuthAccessToken`, the **only**
caller being `handleMCP` (and its re-check): on `/v1/*`, the portal and every other route it is an
unknown bearer (`401`). The request's resource is `<base>/mcp` or `<base>/mcp/<slug>`; a token for
`/mcp/<slug>` is valid only there, a token for `/mcp` on `/mcp` and every `/mcp/<slug>`. The token
must be an unexpired, unrevoked access token whose grant exists; then the **parent token is read
live** and must belong to the grant's user and be an active, unexpired user token with `gateway:use`.
The principal is the parent token (so its scope, `mcp_access`, selection, limits, budgets and project
apply unchanged) plus `OAuthClientID` and `OAuthGrantID`; its bearer stays empty, so the OAuth token
is never forwarded (the image tools run as the parent token through the run-as header). Call records
carry `oauth_client_id`, and a container server's JWT carries `client_id` ([§14.4](#144-the-per-server-jwt)).

Locking follows the parent: disabled or expired, its grants answer `401` until it is active again;
deleted, its grants are deleted (the foreign key cascades, and `DeleteToken` deletes them too). An
open stream ends at its next re-check.

### 17.7 Portal

- `GET /api/portal/me/oauth-grants` lists the caller's **connected applications**: client name and
  id, redirect host (of the client's first registered redirect URI), resource, parent token id and
  name, created and last used. `DELETE /api/portal/me/oauth-grants/{id}` (**Disconnect**, `204`)
  deletes the grant and its tokens; another user's grant is `404 oauth.grant_not_found`.
- `GET /api/portal/tokens/{id}/oauth-grants` lists the connections inheriting from one of the
  caller's own tokens (`404` for any other).
- `GET /api/admin/users` carries `oauth_grant_count` per user. No admin reads another user's grants
  or tokens.

In the frontend, the consent route is `<base>oauth/consent?request=<id>` (`OAuthConsent`, shown after
the portal login on the same path). It names the client, redirect host and resource, preselects a
single candidate parent token (a choice the request no longer offers does not count), and after the
decision follows the returned redirect, saying the tab can be closed for a private-use scheme; a request
that is gone shows as such, without the buttons. The API Tokens page lists the caller's connected
applications with Disconnect (`ConnectedAppsSection`), and a token's edit dialog lists the connections
that inherit from it (`TokenOAuthConnections`). The Users table's connections column is hidden until
the admin shows it.

## 18. Run tokens on `/mcp` and approval for agents

An agent reaches `/mcp` with its **run token** (`opagt_…`, [Agent Workloads §6](agent-workloads.md#6-run-tokens),
[ADR-176](../09-architecture-decisions.md#adr-176--agents-use-the-gateway-under-per-session-run-tokens-bound-to-a-parent-token-and-the-workload-servers-address)).
`/mcp` is one of the five prefixes a run token is valid on (`/v1/`, `/mcp`, `/vault/v1/`, `/git/`, `/broker/`).

- **Principal.** The run token resolves to its **parent** API token, read live, so the effective set is the
  parent's (its `mcp_access` and server selection). The gateway offers the `gateway` MCP server to the agent
  only when the parent's `mcp_access` is not `none`. A refusal of any kind is the same `401` as an unknown
  bearer. The open streams are re-checked like any other (60 s), and a locked parent also cancels a waiting
  approval.
- **Accounting.** The call record carries `agent_session_id` (`mcp_tool_calls.agent_session_id`); no arguments or
  results are stored, as for every call.
- **Approval.** A `tools/call` under a run token to a server whose effective `approval` is `required`, or a
  call that saves into the file area under the files rules while a files server's `write` needs approval (as in
  the chat, [§16.3](#163-approval); judged against the parent's effective files servers, `required` when there
  is none or the set cannot be read), does not run at once. A call that saves (`mcpgw.SavesFile`) is asked as
  its own kind of call: its card's title ends in `(save_to)` and its allow always is remembered apart from the
  tool's plain calls, so allowing a tool's plain calls always never lets its saves run unasked, and allowing
  its saves always covers that tool's later saves only. `/mcp` asks the session hub, which raises a gateway permission request in the session (portal
  card and `session/request_permission` to external frontends, first answer wins; options allow once, allow
  always for this server and tool for the rest of the session, reject once). The tool arguments shown are
  limited to 16 KiB. Outcomes: allowed runs the call; rejected, `approval: auto_reject` on the template, or a
  task run with no frontend after `task_permission_wait_seconds` is the tool error `denied_by_user`; a cancelled
  turn, an ended session or a gone caller is `canceled`; no decision within the template's
  `approval_wait_seconds` (default 3300, 60 to 3500) is `approval_timeout`. A call that is never answered
  cannot outlive the agent's tool timeout, which the gateway raises to 3600 s for the Codex reference agent
  ([Agent Workloads §11](agent-workloads.md#11-codex-specifics)). The response is held open with no write
  deadline; if the agent drops the request, the card is withdrawn in every frontend.
- **Chat.** A run token's call runs inside its session's portal chat: `handleMCP` looks the session up
  (`Server.agentSessionChat`) and puts the chat id on the context (`mcpgw.WithChatID`), but only when the session
  belongs to the token's user and that user may read the chat. A session that is gone, another user's, or one
  whose chat is unreadable gives no chat id, and the call runs as an external client's (a failed lookup other
  than not-found is logged at debug level); the mapping never widens access.
- **Binary results.** In that chat, the binary blocks of a call's answer become chat files
  (`mcpgw.Options.KeepFile`, applied in the `tools/call` middleware after the call returns, so a built-in's
  answer and an aggregated container server's are treated alike). `KeepFile` (`Server.keepAgentToolFile`) stores
  each block with `portal.KeepToolFile`, which needs the write access posting a message needs, vets the media
  type like a `file` part's (normalised by `mcpgw.FileMediaType`, named by `mcpgw.FileName`; a built-in's
  `Content.Name`, which the wire result lacks, reaches it from the tool handler through the call state), seals the bytes
  and enforces the per-blob cap. `audio` and a `resource` with bytes are replaced by the reference line
  `[file blob_<id> "<name>" <mime> <n> bytes]`, the form a later tool call can name the file by; an `image`
  stays inline (agent models view images) and gets the line a chat run gives a stored tool image after it,
  `[image blob_<id>]` (`portal.ImageRefLine`, [§15](#15-tool-calling-in-the-portal-chat-the-document-format)). Over the cap, audio and a resource
  become `[file omitted: too large]` and an image keeps no line. Text, a textual resource, a resource link and
  an empty block are left alone, and a block that cannot be kept reaches the agent inline without failing
  the call: a store failure is logged as a warning, the expected refusal for a user who may only read the chat
  (`mcpgw.ErrKeepRefused`) at debug level. Every other caller, and an agent session without a chat, gets the bytes
  inline as before.
- **Kept files live with the chat.** A file kept for an agent session is a `chat_blobs` row of the chat that
  no transcript references (`PutChatBlob`, outside `SaveChatWithBlobs`). No run commit or audio prune deletes
  it: both delete only the ids of the parts they rewrote. It is deleted with the chat. The user downloads it
  from the agent session's transcript: a tool call whose text carries its reference line shows the file's
  chip ([§16.5](#165-the-chat-ui)), served by the blob endpoint to whoever may read the chat. A kept file
  whose line the agent does not report back in its tool update shows no chip.
- **Unchanged:** servers with `approval: auto`, every call outside an agent session, and the portal chat's own
  loop ([§16.3](#163-approval)).

## 19. Codex standalone web search

Codex's own `web.run` tool does not use the hosted Responses `web_search` of [§11](#11-hosted-web-search-the-loop-codex):
it posts a JSON body (`id`, `model`, `commands`) to `POST /v1/alpha/search` (alias `/openai/v1/alpha/search`) and
shows the answer's `output` text to its model. The gateway serves that endpoint itself, either by relaying it to the
OpenAI subscription backend or by answering it with the token's web search instance
([ADR-185](../09-architecture-decisions.md#adr-185--codex-image-generation-and-web-search-through-the-gateway-images-on-the-openai-subscription-by-passthrough) Part 3). It is a separate path from the hosted loop: no model is called, and
the `codex_search_mode` token setting ([Security §4](security-auth-rbac.md#codex-web-search-mode-per-token)) decides who
answers.

### 19.1 The endpoint

- **Auth.** A gateway token with scope `gateway:use` or `llm:invoke`. The body is read without a size cap, as on
  `/v1/responses` (a `web.run` body can carry an image), and the inference read/write deadlines are lifted.
- **Never a 4xx for the search itself.** The only error statuses are 401/403 (authentication, scope) and 400 for a body
  that is not JSON. Every other outcome is `200` with `{"output": "<text>", "results": [...]}` (`results` is empty on every refusal), because Codex shows a refusal to its model as
  an error of the tool call and a 4xx would break the turn. A body that is JSON but unreadable as a search request
  (gateway path) answers a 200 line saying so.
- **Mode `off`.** `200` "Web search is switched off for this token."; nothing else runs.
- **Admission.** For every request that is not `off`, before either path answers, the principal's rate limit, quota and budget are
  evaluated. A denial answers `200` "Web search is unavailable: this token's usage limit is reached." with
  " Try again in N s." appended when the limiter knows the wait. Like the other admission denials it writes no usage row.

### 19.2 Who answers

| Mode | Decision |
|---|---|
| `gateway` | The gateway's search. The model is never resolved. |
| `off` | The "switched off" line. |
| `auto` (default), `vendor` | The body's `model` is resolved with a decision-only resolve (`CheckOnly`: no queue wait, no scale-out demand, no dispatch mark) through the shared inference gate. Only a target that is an **OpenAI subscription** account the token may use goes to the vendor. Any resolution failure (no model, unknown, not allowed, no subscription) goes to the gateway search. |

`vendor` therefore differs from `auto` only in being stated: with no subscription it also falls to the gateway search
rather than failing. An API-key OpenAI account or a Copilot target, and every local model, are answered by the gateway
search too: the backend's search endpoint exists only on the subscription backend. This bounds ADR-168's "the vendor
searches for an OpenAI target" to the subscription.

### 19.3 The vendor path

The raw body is relayed to `https://chatgpt.com/backend-api/codex/alpha/search` with the subscription's bearer,
`chatgpt-account-id` and the gateway's static subscription headers only; no client header is forwarded (never
`Authorization`, `x-openai-actor-authorization` or cookies). The answer is **held** (capped at 8 MiB) and relayed
unchanged when it is a complete 2xx, `encrypted_output` included. A non-2xx answer, a transport error, a body cut off
mid-transfer or an oversize answer (`provider.response_too_large`) is discarded and the request **falls to the gateway
search**: Codex never sees a vendor error. There is no vendor failover and no reselect.

*Usage.* A successful vendor search writes one zero-token usage row on the vendor account: API flavor `openai_responses`,
`provider_path` `/alpha/search`, status `ok`, no token counts and no billing unit (the answer states no usage). It is a token-metered row (empty `billing_unit`) with zero counts, so it is counted as a request in Activity and in the
statistics' request totals and per-account counts (the usage aggregation counts every row), and adds zero to every token total and to cost. A failed vendor attempt writes the
same row as an `error` with the failure's code, then the gateway search answers. The account's rate-limit snapshot and
windows are never touched: the answer carries no Codex figures, and no `x-codex-*` header is forwarded.

### 19.4 The gateway path

It uses the token's hosted web search instance (`hosted_web_search_server_id`, an enabled `builtin_web_search` server
granted to the principal, [§10](#10-hosted-web-search-the-token-setting)), calling its `web_search` and `web_fetch` through
`mcpgw.Gateway.CallServerTool`, so the instance's provider, domain filter, public-address rule, rate limit and call record
apply. With none in force the answer is "Web search is not set up for this token." with an empty `results`.

- **Bounds.** At most 5 queries and 3 fetches per request; `open` and `find` share the fetch budget. Past a cap the
  output says how many were run; a request with no command at all gets a line saying so.
- **Mapping.** `search_query` becomes `web_search`: `recency` (days) becomes freshness `day` (up to 1), `week` (7),
  `month` (31) or `year` (366), none beyond; `domains` becomes an extra allowlist filter. `open` becomes `web_fetch` of the
  `ref_id`, which is the URL of an earlier result or a plain URL; `lineno` is ignored. `find` fetches the page (up to
  50,000 characters, the tool's maximum) and returns up to 20 lines that contain the pattern, case-insensitively, with a
  note when the page was cut. Any other command gets a "not supported" line.
- **Output.** `output` is text under `Search:`, `Page:` and `Find:` headings; `results` lists the search hits. Each is
  `{type: "text_result", domain, ref_id: <url>, title, url, snippet}`; the gateway sets no `encrypted_output`. A tool error
  (a refused address, a rate limit, a fetch failure) becomes a line of the output, never an HTTP error. All fetching goes
  through `web_fetch`'s guards.
- **Record.** Each call is an `mcp_tool_calls` row with endpoint `codex_alpha_search`, and without the client's name or
  version (the request carries no product header).
- **Untrusted text.** Fetched page text reaches the model unescaped, the same exposure as the hosted search loop
  ([§11.3](#113-what-codex-sees)).

## 20. The built-in files server

Kind `builtin_files` gives a model the encrypted file areas of [File Areas](file-areas.md) as nine tools: `list`,
`stat`, `read`, `search`, `write`, `edit`, `mkdir`, `move` and `delete`. It is in-process like the other built-in
kinds (`mcpgw/files`, built in `gateway/mcp_builtins.go`; the kind is left out when no file backend is configured).
The tool list is static: it needs no area and no root. The roots, the path rules and the root table are in
[File Areas §12](file-areas.md#12-roots-and-the-chat-file-tools); this section is the MCP side.

- **Setting it up.** Like the other built-ins, the file tools reach a chat only through an instance: an admin creates
  a server of kind **Files** on the portal's MCP servers page (it has only the common settings; the approval starts
  at `required`) and links it to the resource groups whose users get the tools ([§5](#5-rights-the-effective-set)).
  The chat's tool menu then lists it like any other granted server. The files module and the file panel do not
  create an instance on their own.

- **Runs as the caller.** Every call computes the caller's roots again and acts through the area client with the
  caller put into each operation, so the per-call caller check of [File Areas §6](file-areas.md#6-compare-and-swap-and-conflict-copies)
  applies; the model never sees an area id and a path outside every root is `files.not_found`. A root without an area
  reads as empty and the first write creates the area (`EnsureArea` re-derives the scope from the caller, never from
  the model, and retries the storage server's `401` for up to 5 s until it serves the new area,
  [File Areas §5](file-areas.md#5-the-wire-protocol)). A principal without a user, such as the service key, has no roots.
- **Which roots.** The portal chat loop passes the chat id (`mcpgw.WithChatID`), so the roots are the chat's own
  (`/me`, `/me/groups/*`, `/chat`, and in a file project chat `/project/<P>`, `/project/<P>/chat` and
  `/project/<P>/groups/<G>`). An agent session under its run token gets its session's chat the same way
  ([§18](#18-run-tokens-on-mcp-and-approval-for-agents)). A call with no chat id, from an external `/mcp` client or
  an agent session whose chat could not be established, sees `/me`, every `/me/groups/<name>` and for each project
  the user belongs to `/project/<name>` and its group roots, but no `/chat`.
- **Approval.** Settings are `calls_per_minute` (the usual range and default) and `approval`, which defaults to
  `required` for this kind (as for containers; the other built-ins default to `auto`). The setting decides the write
  tools only: `ToolApproval` returns `auto` for the read-only tools (`list`, `stat`, `read`, `search`) whatever the
  setting. The approval flow is [§16.3](#163-approval) in the portal chat and [§18](#18-run-tokens-on-mcp-and-approval-for-agents)
  for an agent.
- **Limits.** `read` returns at most 256 KiB of text (default 2000 lines); a write's `content` or the file an edit
  works on is at most 1 MiB, a write's `source` at most 20 MiB; `list` depth is at most 5 (default 1) and returns at
  most 1000 nodes; `search` returns 100 results by default (at most 200), opens files up to 1 MiB and reads 32 MiB in
  total; a matching line is cut at 300 bytes. `edit` of a binary file (a NUL in the first 8 KiB) is `files.binary`.
- **Binary files.** `read` decides text or binary as before, by a NUL in the first 8 KiB; a text file reads exactly
  as it did. A binary file of at most 20 MiB (`maxBinaryReadBytes`, the chat blob cap) answers with a text block of
  its metadata (`path`, `type`, `size`, `version`, `binary: true`) and the file as one embedded `resource` block:
  the bytes, the media type `mcpgw.AreaFileType` gives (the sniffed type, normalised by `mcpgw.FileMediaType`; a
  generic one, plain text, a zip or octet-stream, gives way to the type of the name's extension, so a `.docx` reads
  as a Word document, never to an image or audio type; the image tools' area sources are typed the same way), the URI
  `file://` plus the percent-encoded path (`url.URL{Scheme: "file"}`, so a space or `#` survives) and the base name
  as `Content.Name` when `mcpgw.ValidFileName` accepts it. The size and version are those of the bytes returned,
  read once more after the head. In a portal chat and an agent session the chat loop keeps that resource as a file
  of the chat, read by the model as `[file blob_<id> …]` ([§15](#15-tool-calling-in-the-portal-chat-the-document-format));
  the tool description tells the model to pass that reference as `write`'s `source` to copy the file. An external
  `/mcp` caller receives the bytes inline. A larger file, by the node's size or by what the read finds (a stale size
  reads at most one byte past the cap, and the answer then reports the size the read found), answers with the
  metadata, the portal's download path and a message that it is too large to read, and no bytes.
- **Writes from a source.** `write` takes exactly one of `content` (text, an empty string writes an empty file) and
  `source`; both or neither is `invalid_arguments`. A `source` is a chat file reference (`blob_…`), a file-area path
  or a base64 `data:` URL, resolved through `files.Options.Files` (`filesrc.Resolver`; the gateway passes in the same
  `fileSources` the image tools use) as the caller, inside the call's chat, under the files rules (the caller of a
  files tool holds the files grant they ask for, [§5](#server-instances-and-who-manages-them)), with a 20 MiB limit
  (`maxSourceWriteBytes`). The target is checked first: a write into a read-only root (or any other bad path) is
  refused before the source is read. The resolved bytes are written as they are; the version rules below are those
  of `content`, and a lost race stores the copied file as the conflict copy. A source over the limit is `files.too_large`, a chat reference outside a chat is `invalid_arguments: a
  chat reference only works inside its chat`, a reference of no known kind `invalid_arguments`, and a path or blob
  the caller cannot read the files tools' own refusal (`files.not_found`, a blob of another chat included). Without
  a resolver (a gateway that wires no file backend) every `source` is `files.module_disabled`
  (`filesrc.CodeUnavailable`), the code `web_fetch` and the image tools answer for a `save_to` or a file source
  there too. Approval covers `write` whatever its arguments.
- **Writes never replace silently.** `write` of an existing file needs the version the model last saw
  (`files.exists` without one); a lost race ends as a conflict copy the result names. `edit` and `delete` with a
  version that is no longer current are `files.stale`. `edit` replaces one exact string
  (`files.edit_no_match`, `files.edit_ambiguous`); `move` across roots is `files.cross_root`.
- **Errors** are tool errors carrying the `files.*` code and a hint, for example `files.read_only`, `files.leased`,
  `files.quota_exceeded`, `files.too_large`, `files.module_disabled`, `files.no_storage_server`,
  `files.storage_unavailable`. Anything else is an upstream failure.
- **Record.** A call is an `mcp_tool_calls` row like any other; no path or content is stored.
