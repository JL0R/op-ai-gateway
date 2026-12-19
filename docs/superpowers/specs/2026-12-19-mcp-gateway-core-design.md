# MCP Gateway: Core, Built-in Servers, Container Servers, Portal Chat Tools and OAuth

Issue #507 (MCP gateway), part of epic #504 (workload servers). Branch
`feat/workload-mcp-gateway`. This document designs **all steps of the MCP gateway, delivered in
one pull request** (operator decision):

- step 1, core and built-ins (§1–§11);
- step 1b, hosted web search for local models (§15);
- step 2, MCP servers in containers (§16);
- step 3, portal chat tool calling (§17);
- step 4, OAuth browser login (§18).

The steps remain the order of construction inside the branch.

Marking: decisions the operator made in the design conversation are stated plainly.
Calls the designer made are marked **(designer's call)** and can be corrected.

## 1. Intent

The gateway already owns models, identities, rights and accounting. It should also become
the single place through which tools reach AI: an **MCP gateway**. MCP servers are offered to:

- external harnesses (Claude Code, Codex, VS Code, Cursor);
- later the gateway's own workload agents (#508);
- and the portal chat (step 3).

They are offered under the gateway's identities, rights and analytics. The operator wants the
caller's token to decide which MCP servers may be used. A caller must be able to find out which
servers it has. Two **built-in** servers must work as a fallback **without any workload server**:

- **web search**, filtering sites by an allowlist or a blocklist;
- **image generation and editing** on the gateway's image models, so that text models can make
  and edit images.

Step 1 delivers the core that every later step builds on: the MCP endpoint, the aggregation, the
grants and the token setting, plus the two built-ins as the first real servers. MCP servers in
containers (step 2), tool calling in the portal chat (step 3) and an OAuth browser login (step 4)
build on it without changing it.

## 2. Goals, non-goals, anti-goals

**Goals**
- An MCP endpoint on the gateway that speaks **both the current spec (2026-07-28, stateless) and
  the older initialize/session revisions** (2024-11-05, 2025-03-26, 2025-06-18, 2025-11-25) to
  clients.
- One **aggregating endpoint** that offers every MCP server the token may use, with server-
  prefixed tool names, plus **one endpoint per server**.
- **Per-token selection** of MCP servers on top of the resource-group grant.
- **Discovery:** the endpoint's own `tools/list` shows exactly what the token may use, and the
  portal shows ready-made client configurations per token.
- A built-in **web search** server: `web_search` + `web_fetch`, with a configurable search
  provider and an allowlist or blocklist that is also enforced on fetch.
- A built-in **image** server: `generate_image` + `edit_image` on the gateway's image models,
  billed like any image request of the caller.
- Every tool call recorded: who, which token, which server and tool, duration, outcome.

**Non-goals (later issues)**
- MCP servers defined by users themselves (only operators define container MCP servers; user-owned
  servers belong with #508's question of users' own software).
- OAuth for the model APIs (`/v1/*`): the OAuth login of §18 is for the MCP endpoint only.
- An own search index (for example of allowlisted intranet domains), and web search through a
  vendor account's built-in search tool. Both are possible later providers.
- Publishing the server list in MCP Registry or Server Card format. No harness consumes these
  today (see §4.6).
- Cost prices for web-search provider calls, and budgets per MCP server.
- Executing the clients' own hosted web-search tools for local models (Codex's Responses
  `web_search`, Claude Code's Anthropic `web_search_20250305`). That is **step 1b** (§15), its own
  PR right after step 1, built on step 1's web-search instances.

**Anti-goals: the design treats these as failures**
- A token that has never been given MCP access suddenly offering tools (§3.3, default `none`).
- A portal session cookie reaching the MCP endpoint (it is bearer-only, like container URLs).
- `web_fetch`, or an `edit_image` input URL, reaching a non-public address. That includes the
  NetBird mesh, loopback, private ranges and the gateway itself, directly or by a redirect or
  DNS rebinding.
- A blocklisted or non-allowlisted site reachable through `web_fetch`, a redirect, or a search
  result passed on.
- The model widening the web-search filter: tool arguments cannot override the instance's lists.
- An image produced through MCP that bypasses the caller's image RBAC, routing, usage, budget or
  energy accounting.
- A provider secret (Brave key, SearXNG auth header) in plaintext in the store, a log or the
  portal API.
- Any gateway credential forwarded to a third party. The built-ins run in-process; step 2 adds
  the JWT exchange for remote servers.

## 3. Rights, grants and the token setting

### 3.1 MCP server entries

A new table `mcp_servers` holds every MCP server the gateway offers:

- `id`, `slug`, `name`, `description`, `kind`, `enabled`, `settings` (JSON; secret values in the
  `enc:` scheme), timestamps.
- `kind` in step 1 is `builtin_web_search` or `builtin_images`. Step 2 adds `container`.
- **Several instances per kind** are allowed **(designer's call)**. For example, "Web search
  (intranet)" in allowlist mode for one group and "Web search (open)" in blocklist mode for
  another. Each instance has its own settings and grants.
- **Slug:** 2 to 32 characters of `[a-z0-9-]`, unique, immutable after creation. The slug has no
  underscore, so a prefixed tool name `<slug>_<tool>` splits unambiguously at the first `_`
  (the Cloudflare rule).

### 3.2 Who manages, who may call

- **Managing** built-in instances (create, edit, delete, enable, link into resource groups) needs
  the **`admin` scope** **(designer's call)**. Step 2's container-backed servers will be managed
  with the workload right on their server, as container definitions are.
- **Calling** is granted only through **resource-group links**: a new table
  `resource_group_mcp_servers`, the twin of `resource_group_containers`. A principal provisioned
  into a linked group may use the server: a user directly or through a group, a service only
  directly. This is the same rule as `provisionedRGsForPrincipal` for containers.
  - System scope gets **no bypass**, as with containers. An admin who wants to test links a
    group they belong to. **(designer's call.)**
  - `resource_provisioning_enforce` is not read: a link always grants (as for containers).
- RG links are edited from both sides, each a full replace, with the same gates as container
  links: the admin scope for the server side; the group right plus the admin scope to add a
  server on the group side.

### 3.3 The token setting

API tokens (user and service) get an **MCP access** setting:

| `mcp_access` | Effective servers |
|---|---|
| `none` (**default**, also for every existing token) | none; the MCP endpoint answers 403 |
| `all` | every server the token's principal is granted, now and in future |
| `selected` | the intersection of the grant and the token's list (`token_mcp_servers`) |

- The effective set is evaluated **live on every request**. It is never cached in the client
  session, so revoking a grant, a selection or an instance takes effect on the next request.
- A selected server that is later un-granted silently drops out. The portal marks it as
  "no longer granted".
- Editing the setting follows the token's normal edit rights. Selecting a server needs the
  token's principal to be granted it; otherwise `400 token.mcp_server_not_granted`.
- Step 3's portal chat runs as the user. It uses the run-as token mechanism where one is set, and
  otherwise the user's full grant (decided in step 3).

## 4. The MCP endpoint

### 4.1 Routes and authentication

- `POST|GET|DELETE /mcp`: the aggregating endpoint.
- `POST|GET|DELETE /mcp/<slug>`: one server, tool names unprefixed.
- **Bearer only:** an API token in `Authorization: Bearer`, with `gateway:use` (users) or
  `llm:invoke` (services). No session cookie and no `x-api-key`.
  - Missing or invalid token: `401`, `WWW-Authenticate: Bearer realm="op-ai-gateway"`. No
    `resource_metadata` until step 4 provides an authorization server.
  - Insufficient scope or `mcp_access = none`: `403`.
- **Module switch:** a new system setting `mcp_enabled` (default **off**), independent of
  `workload_enabled` **(designer's call)**, because the built-ins work without workload servers.
  With the switch off, `/mcp*` answers `404` and the portal hides MCP.
- `/mcp/<slug>` with an unknown, disabled or ungranted slug answers `404` (the same answer for
  all three, as with container slugs).
- nginx gets a `/mcp` location (and for §18 the `/.well-known/oauth-*` and `/oauth/` locations):
  `deploy` `locations.conf`, the k8s configmap and the nginx test. It must blank the new internal
  MCP marker header from outside requests, as it does for the other `X-OP-*` internal headers.
- The routes are on the public listener. The main listener's 30 s write deadline is lifted for
  them, since SSE responses and `subscriptions/listen` streams last long; an idle timeout applies
  instead. Each long-lived stream re-checks the token and grant every 60 s (as container URLs do)
  and ends on failure.

### 4.2 Protocol handling with the official Go SDK

- The gateway uses **`github.com/modelcontextprotocol/go-sdk` (v1.9.x)**. Its license is MIT
  moving to Apache-2.0, and its dependencies are permissive. Its server side terminates the
  client connection; step 2 uses its client side towards remote MCP servers.
- **One stateless SDK handler serves every revision (designer's call).** The SDK's
  `StreamableHTTPOptions.Stateless` is a per-handler switch, and the SDK accepts 2026-07-28 only
  in stateless mode (`docs/protocol.md`, "Stateless Mode"). So:
  - A 2026-07-28 client gets the native stateless protocol, including `subscriptions/listen`.
  - An initialize-era client (2025-03-26, 2025-06-18, 2025-11-25, and the version string
    2024-11-05 over Streamable HTTP) gets `initialize` answered **without** an `Mcp-Session-Id`,
    and `405` on GET and DELETE. The older spec makes sessions and the GET stream optional for a
    server, so this is compliant. Listing and calling tools work fully.
  - The cost is that initialize-era clients get **no live `tools/list_changed`**. They see changes
    on their next `tools/list`. Two handlers plus a dispatcher would buy live list changes for
    them, but the dispatcher would have to parse bodies ahead of the SDK. The SDK can also only
    broadcast list changes to all old sessions of a `Server`, so targeted changes would need one
    `Server` per session. Rejected as not worth it.
  - The old two-endpoint **HTTP+SSE transport** of 2024-11-05 (the SDK's separate `SSEHandler`)
    is **not** offered (designer's call). It was superseded in March 2025, and current harnesses
    speak Streamable HTTP.
  - Client name and version are taken from each request's `_meta` (2026-07-28). For
    initialize-era clients they come from the `initialize` request only, so their later call
    records carry them as empty.
- The gateway rejects revisions the SDK does not know.
- SDK options the gateway must set: `DisableLocalhostProtection` (the gateway runs behind a
  loopback reverse proxy; the SDK would otherwise answer 403), and `MaxRequestBodyBytes` raised
  to the image-edit upload limit (`maxImageEditBodyBytes`), since `edit_image` `data:` inputs
  exceed the 4 MiB default. Authentication composes through the SDK's `auth.RequireBearerToken`
  with the gateway's own verifier, or through the gateway's wrapper. That is the builder's
  choice.
- The gateway wraps the SDK's HTTP handler. Authentication, the module switch, the effective
  server set, rate limits and the call record happen in the gateway, before and around the SDK.
  The SDK only speaks the protocol.
- For the 2026-07-28 revision the SDK checks the mirrored headers (`Mcp-Method`, `Mcp-Name`)
  against the body; the gateway authorizes on the body's values.
- The import of the SDK is confined to the new package (§10, archtest).

### 4.3 Aggregation and naming

- On `/mcp` each tool is named `<slug>_<tool>`. Example: `websearch_web_search`,
  `images_generate_image`.
  - Tool names keep to the spec's set `[A-Za-z0-9_.-]`, at most 128 characters.
  - A tool whose prefixed name would exceed 128 characters is left out and logged
    (`mcp.tool_name_too_long`). For the built-ins this cannot happen.
- `tools/list` returns the effective servers' tools in a **deterministic order**: by slug, then
  by tool name. The spec allows the list to vary with the authorization presented.
- `tools/call` splits the name at the first `_`, checks the slug against the **current**
  effective set, and dispatches. An unknown name or a slug outside the set gives the spec's
  unknown-tool error; it never reveals whether the server exists.
- `/mcp/<slug>` offers only that server's tools, unprefixed.
- **List changes:** when an instance is enabled, disabled, linked or unlinked, or a token's
  selection changes, the gateway signals `tools/list_changed` to affected open streams
  through `ServerSession.NotifyToolListChanged` on 2026-07-28 `subscriptions/listen` streams.
  Initialize-era clients get none (§4.2). The list is correct on the next `tools/list` either way.
- `initialize` (old revisions) and the server-info metadata advertise `tools` with
  `listChanged: true` and no resources or prompts in step 1. The server info names the gateway
  (`op-ai-gateway-mcp`) and its version.

### 4.4 Rate limits and the call record

- Each `tools/call` is rate-limited per instance and per principal. The setting is
  `calls_per_minute`, default 30, range 1 to 600. Over the limit the call returns a tool error
  `rate_limited` with a retry hint.
- Every `tools/call` writes one row to a new table `mcp_tool_calls` **(designer's call)**:
  - columns: `id`, `at`, `server_id`, `server_slug`, `tool`, `user_id`, `service_id`,
    `token_id`, `project_id`, `endpoint` (`aggregate`, or a single server), `duration_ms`,
    `outcome` (`ok`, `tool_error`, `refused`, `rate_limited`, `upstream_error`),
    `error_code`, `client_name` and `client_version` from the request metadata (truncated to
    64 bytes);
  - **no arguments and no results** (privacy; queries can be sensitive);
  - retention: a new system setting `mcp_call_retention_days` (default 90, range 1 to 3650),
    enforced by a daily sweeper (designer's call). The access log has no stored table to borrow
    a retention from.
- The portal shows the most recent calls in the token detail, and per instance in the MCP admin
  page. Aggregated analytics come later.
- An OTel span per call (`mcp.tools/call`, attributes slug, tool, outcome) and a structured log
  line, with no arguments.

### 4.5 Discovery for clients

What a client may use, it sees in `tools/list`. No harness auto-configures from a server listing
today, so the portal shows, per token, **ready-made configurations to copy**:

- Claude Code, as a CLI line and as `.mcp.json`:
  `{"mcpServers":{"op-gateway":{"type":"http","url":"https://<gw>/mcp","headers":{"Authorization":"Bearer ${OP_GATEWAY_TOKEN}"}}}}`
- Codex, as `config.toml`: `[mcp_servers.op-gateway]` with `url = "https://<gw>/mcp"` and
  `bearer_token_env_var = "OP_GATEWAY_TOKEN"`.
- VS Code, as `.vscode/mcp.json` with a `promptString` input (`password: true`) feeding the
  header.
- Cursor, as `.cursor/mcp.json` with `${env:OP_GATEWAY_TOKEN}`. Marked "unverified" in code
  comments until checked against a real Cursor.

The snippets never embed the token secret. They reference an environment variable or an input
prompt, because the portal cannot show a token's secret after creation anyway. Variants per
endpoint: the aggregate is the default; a dropdown offers single-server URLs. The snippets come
from the frontend, built from the token DTO's effective server list and the gateway's public
base URL.

### 4.6 What step 1 deliberately does not do for discovery

Two discovery formats exist and are left out:

- an MCP-Registry-compatible sub-registry (`GET /v0.1/servers`);
- a Server Card (`<mcp-url>/server-card`).

Neither is consumed by Claude Code, Codex or Cursor today, and VS Code only reads its own
gallery. They can be added later without changing anything here.

## 5. The built-in web search server

Kind `builtin_web_search`. Tools are `web_search` and `web_fetch`.

### 5.1 Settings per instance

| Setting | Values |
|---|---|
| `provider` | `searxng`, `brave` or `duckduckgo` (marked unreliable, see §5.5) |
| `searxng_url` | base URL of the operator's SearXNG (JSON format must be enabled there) |
| `searxng_auth_header` | optional header value for a protected SearXNG instance (`enc:`) |
| `brave_api_key` | `enc:`; never returned by the API (only "set"/"not set") |
| `filter_mode` | `allowlist` or `blocklist` |
| `domains` | up to 200 entries; a bare host (`example.com`) matches the host and its subdomains, an optional path prefix (`example.com/docs`) narrows it; no scheme, no port, no other wildcards; lower-cased and IDNA-normalised on save; invalid entries refused `400 mcp.domain_invalid` |
| `max_results` | default 8, range 1 to 20 |
| `fetch_max_bytes` | default 5 MiB, range 64 KiB to 20 MiB (download cap) |
| `calls_per_minute` | see §4.4 |

- In `allowlist` mode an empty list means nothing is reachable. The portal warns about this.
- In `blocklist` mode an empty list means every public site.
- Changing the provider settings is validated with a test search (`POST …/test`), which the
  portal offers; a failed test does not block saving.

### 5.2 `web_search`

- **Arguments:** `query` (string, 1 to 400 characters), `count` (optional, capped at
  `max_results`), `freshness` (optional: `day`, `week`, `month`, `year`).
- The provider is asked for more than `count` results (up to 2×, at most 20), because filtering
  can drop some.
- **Filtering:**
  - In allowlist mode the provider query is narrowed where the provider supports it (Brave and
    SearXNG accept `site:` operators; at most 10 domains are put in the query, more than that
    leaves the query unchanged).
  - Results are **always** post-filtered by the gateway against the lists, in both modes,
    whatever the provider did.
- **Result:** one text content block with a numbered list of title, URL and snippet (snippets
  trimmed to 300 characters). No `structuredContent`.
- Provider errors become a tool error (`provider_unavailable`, `provider_auth_failed`,
  `provider_rate_limited`) with no provider body echoed.
- Requests to the provider go through the gateway's normal outbound HTTP client with a 15 s
  timeout. The provider URL itself is operator-set and therefore **exempt** from the public-
  address rule of §5.4; it may well be a SearXNG on the mesh.

### 5.3 `web_fetch`

- **Arguments:** `url` (http or https, at most 2048 characters), `max_length` (characters
  returned, default 10000, range 500 to 50000), `start_index` (default 0).
- **Checks before every hop** (the first request and each redirect, at most 5 redirects):
  1. scheme `http` or `https`;
  2. the filter (allowlist or blocklist) on host and path;
  3. the public-address rule (§5.4).
  A refused hop is a tool error that names the reason (`blocked_by_filter`,
  `address_not_public`, `too_many_redirects`), never the resolved address.
- **Content:**
  - `text/html` is converted to Markdown by a readability-style extraction of the main content,
    implemented in-house on `golang.org/x/net/html` (already a dependency): headings, paragraphs,
    lists, links, code and tables become Markdown; scripts, styles, navigation and forms are
    dropped.
  - `text/plain`, `text/markdown` and `application/json` are passed through.
  - Anything else (PDF, images, binaries) is a tool error `unsupported_content_type` in step 1.
  - Charset is decoded via the response header or meta tag (`golang.org/x/net/html/charset`).
- **Paging:** the converted text is cut at `start_index` and `max_length`. When there is more,
  the result ends with a line naming the next `start_index`. The converted page is not cached in
  step 1.
- **Request:** a fixed, honest User-Agent (`op-ai-gateway-web-fetch/<version>`), 20 s total
  timeout, download capped at `fetch_max_bytes`, no cookies, no gateway credentials, no proxy
  headers. `robots.txt` is not consulted, since this is a user-initiated fetch, as the reference
  fetch server's default does for tool calls **(designer's call)**.
- **Result:** one text block, starting with the final URL and title, then the content. Fetched
  content is untrusted third-party text: the tool description says so, and no part of it is
  interpreted by the gateway.

### 5.4 The public-address rule

Used by `web_fetch` and by `edit_image` URL inputs. A destination is allowed only if **every**
address it resolves to is public. The dialer **connects to exactly the checked address**:
resolve once, check, dial that IP with the original host as SNI and Host header. This defeats
DNS rebinding.

Refused:
- loopback, unspecified, link-local, multicast and broadcast;
- RFC 1918 and ULA (`fc00::/7`);
- CGNAT `100.64.0.0/10`, which covers the NetBird mesh;
- documentation and benchmark ranges, IPv4-mapped forms of all of these, and NAT64 to them;
- the gateway's own listener addresses.

Ports: any port is allowed on a public address **(designer's call)**.

### 5.5 The DuckDuckGo provider (unreliable)

A keyless provider that reads `https://html.duckduckgo.com/html/?q=…` and parses the result list.
Added at the operator's request.

- **Opt-in:** the portal marks it "no guarantee, may stop working at any time" and shows the note
  on the instance and in the provider choice.
- **Honest requests:** the same fixed User-Agent as `web_fetch`, no cookies kept between searches,
  no browser impersonation, no proxy rotation, no CAPTCHA solving. A block or challenge page is
  detected and becomes the tool error `provider_blocked`, never an empty result.
- **Self-throttling** across the whole gateway: at most 1 search per 2 s and 20 per minute
  (designer's call), queued up to 10 s, otherwise `provider_rate_limited`.
- After a `provider_blocked`, the provider backs off for 10 minutes, during which calls fail fast
  with `provider_blocked`. The instance's admin page shows the last block time.
- **Narrowing:** `site:` operators in allowlist mode as for the other providers; `freshness` maps
  to DuckDuckGo's `df` parameter (`d`, `w`, `m`, `y`).
- **Parser:** the parser is covered by recorded fixture pages. A parse that finds no result
  container at all is reported as `provider_unavailable`, not as "no results". This keeps a
  layout change visible.
- Whether DuckDuckGo's terms allow this use is for the operator to judge. The chapter says so.

## 6. The built-in image server

Kind `builtin_images`. Tools are `generate_image` and `edit_image`.

### 6.1 Settings per instance

| Setting | Values |
|---|---|
| `models` | the image models this instance may use (empty = every image model the caller may use) |
| `default_model` | used when the call names none; must be in `models` when that is set |
| `calls_per_minute` | see §4.4 |

### 6.2 Running the image request as the caller

The tool call becomes an ordinary gateway image request **as the calling token's principal**
(designer's call):
- The image built-in sends a loopback request to the gateway's own `/v1/images/generations` or
  `/v1/images/edits`, authenticated by principal kind:
  - **User principals** (an API token on `/mcp`, an OAuth grant, a portal chat run) use the
    existing trusted loopback pair naming the user (`X-OP-Internal-User`, as chat runs do).
    They also send the run-as header naming the effective token: the API token itself, the OAuth
    grant's parent token, or the chat's run-as token when one is set. `AuthorizeRunAsToken`
    already accepts any active token of that user, so the token's settings apply. This needs no
    widening of the loopback auth, because the pair still names only users.
  - **Service principals** (only via an API token on `/mcp`) forward the caller's original
    bearer: the same credential, presented to the same gateway, never to a third party.
- The stateless helpers of `chat_runs_images.go` (`imagePartsFrom`, `imageMediaType`,
  `upstreamErrorCode`) are unexported in package `gateway`. They move to a small shared package
  (for example `internal/imagewire`) that both `gateway` and `mcpgw` import.
  `generateImageTurn` stays bound to chat runs. RBAC on the model, routing, provisioning, usage
(`billing_unit = image`), budgets, limits and energy apply unchanged. The usage row is
marked through the existing session attribution: `session_source = "mcp"` and session id
`mcp:<slug>`. The loopback request carries an internal marker the gateway accepts only from
loopback, alongside the bearer. The builder fits it into `session_extract.go`; the activity
filter gains the `mcp` value. Analytics can then tell MCP images apart (designer's call). A caller without
access to an image model gets a tool error `model_not_allowed`; the model list never reveals
models the caller may not use.

### 6.3 `generate_image`

- **Arguments:**
  - `prompt` (1 to 4000 characters);
  - `model` (optional; an enum of the models usable by this caller on this instance, built per
    request);
  - `size` (optional; passed through when the model's capabilities allow it);
  - `n` (1 to 4, default 1);
  - `output_format` (`png`, `jpeg` or `webp`, default `png`).
- **Result:**
  - one text block: model, count, and an **image id** per image;
  - then one `image` content block per image (base64, `mimeType` from the upstream's reported
    format, as the chat relay already does);
  - no `structuredContent`, because Codex drops `content` when it is present.

### 6.4 `edit_image`

- **Arguments:** `prompt`; `image`; `mask` (optional, same forms as `image`); `model`; `size`;
  `output_format` (`png` or `jpeg` only; the edit endpoint offers no `webp`). The loopback request
  to `/v1/images/edits` is built as **multipart**, the only form that endpoint accepts. `image` is
  one of:
  - an **image id** from an earlier `generate_image`/`edit_image` result (`img_…`);
  - a `data:` URL (png, jpeg or webp);
  - an `https` URL, fetched under the public-address rule (§5.4), with a size cap equal to the
    gateway's existing image-upload limit.
- File paths are meaningless to a remote server and are not accepted. That is why image ids
  exist: a harness model can chain generate → edit without moving bytes.
- Models without edit support give a tool error `edit_not_supported`.
- The result has the same shape as §6.3.

### 6.5 Image ids

- Results of both tools are kept as sealed blobs for **24 hours** **(designer's call)**. They use
  the chat blob sealing, in a new table `mcp_images` (`id`, `principal`, `token_id`,
  `created_at`, `expires_at`, `mime_type`, `bytes` sealed).
- An id is usable only by the **same principal** (user or service). Another principal gets the
  same error as an unknown id.
- A sweeper deletes expired rows.
- At most 200 live ids per principal; the oldest are evicted first.
- Linking out to a gateway-hosted image URL (`resource_link`) is left out of step 1. It would need
  an authenticated blob URL for external clients. Inline images plus ids cover both the harnesses
  and the portal chat.

## 7. Portal

- **Admin → MCP servers** (visible with the admin scope while `mcp_enabled` is on):
  - list instances, then create, edit, delete, enable or disable them;
  - kind-specific settings forms (§5.1, §6.1), with the web-search test button;
  - resource-group links;
  - recent calls (§4.4).
  - Deleting an instance removes its links, its token selections and its live image ids; the
    call records keep the slug.
- **Resource groups:** an "MCP servers" section (both-sided editing, §3.2).
- **Tokens:**
  - the MCP access setting (`none`, `all`, `selected` plus a picker of granted servers);
  - the effective server list;
  - a **Connect** panel with the client snippets (§4.5);
  - recent MCP calls.
- **System settings:** the `mcp_enabled` switch.
- All new texts in DE and EN with typed parity; error codes get labels.

## 8. API (portal)

- `GET/POST /api/portal/mcp-servers`
- `GET/PATCH/DELETE /api/portal/mcp-servers/{id}`
- `POST /api/portal/mcp-servers/{id}/test` (web search only)
- `PUT /api/portal/mcp-servers/{id}/resource-groups`
- `PUT /api/portal/resource-groups/{id}/mcp-servers`
- `GET /api/portal/resource-groups/{id}/mcp-server-candidates`
- `GET /api/portal/mcp-servers/{id}/calls`
- `GET /api/portal/tokens/{id}/mcp-calls`

Token DTO gains `mcp_access`, `mcp_server_ids` and `mcp_effective_servers` (id, slug, name).
Secrets in DTOs appear only as `*_set: true/false`. All of it goes into api-surface and openapi.

## 9. Data model

One migration (the next free number after 146; check the latest number on `main` before
writing):

- `mcp_servers` (§3.1);
- `resource_group_mcp_servers` (both foreign keys cascade);
- `api_tokens.mcp_access` (`none` by default for existing rows) and `token_mcp_servers`
  (cascades with the token and the server);
- `mcp_tool_calls` (§4.4);
- `mcp_images` (§6.5);
- the system setting `mcp_enabled`.

Both SQL stores (sqlite and postgres) plus the MemoryStore. The postgres leg is mandatory in
verification.

## 10. Code structure and quality gates

- A new package `internal/mcpgw`:
  - the HTTP wrapper around the SDK server;
  - the effective-set resolution;
  - aggregation and naming;
  - the call record;
  - a `Builtin` interface (`Tools()`, `Call(ctx, principal, tool, args)`).
- Sub-packages:
  - `internal/mcpgw/websearch` (providers, filter, fetch, HTML→Markdown);
  - `internal/mcpgw/images`;
  - `internal/safefetch` for the public-address dialer, used by both. It is a separate leaf so
    step 2 and others can reuse it.
- The SDK may be imported only by `internal/mcpgw` (archtest allowlist).
- `internal/gateway` mounts the routes and hands `mcpgw` the narrow interfaces it needs (token
  check, grant lookup, image relay). `mcpgw` does not import `internal/gateway`.
- New ADRs (next free numbers after 163):
  - the MCP endpoint is protocol-terminating on the official SDK, aggregating with
    `<slug>_<tool>`;
  - per-token MCP access defaults to `none`, and the effective set is evaluated live;
  - web fetch and image URL inputs reach only public addresses, pinned against rebinding;
  - built-in image tools run as the caller's image request.
- Docs:
  - a new cross-cutting chapter `mcp-gateway.md`;
  - glossary, data model, api-surface, openapi, config (system setting), security chapter
    (threats and defences), licensing (new dependency), architecture tests.
- **Real-client verification before the PR** (not only unit tests):
  - Claude Code and Codex CLI against a local gateway, using the isolated-config stub pattern
    already used in this repo;
  - one client on 2026-07-28 and one forced to an initialize-era revision (the SDK client with
    an older protocol version counts);
  - list, call and a refused call on both, and a live list change on the 2026-07-28 client.
- Unit tests:
  - naming, the effective set, the filter (incl. IDNA, path prefixes, redirects), every refused
    address class including rebinding (a resolver stub), HTML→Markdown fixtures, image id
    ownership and expiry, the `none` default for existing tokens, and both spec eras through
    the SDK.
- The usual gates: golangci-lint per module, go test incl. postgres, archtest, frontend
  build/lint/format/vitest, lint-docs, local Sonar branch findings.

## 11. Failure behaviour

- **Store error** while resolving the effective set: `500`, never "allow".
- **Provider down:** a tool error; the MCP request itself succeeds, as the spec intends for tool
  failures.
- **Image backend unavailable:** a tool error with the same wording the chat uses for image-run
  failures.
- **Module switched off** mid-stream: the 60 s re-check ends open streams.
- **Instance disabled or deleted** mid-stream: the next call is unknown-tool, and a list change
  is signalled.
- **Gateway restart:** no MCP session state exists (§4.2), so clients of every revision continue;
  only open `subscriptions/listen` streams drop and are reopened by the client.

## 12. The steps (all in this pull request)

1. **This document.**
   - **1b. Hosted web search for local models** (§15): Codex and Claude Code get the web search
     they already ask for, executed by the gateway, switchable per token.
2. **MCP servers in containers (§16):**
   - `kind = container`, backed by #506's container definitions with a workload type `mcp`;
   - the stdio adapter;
   - one instance per user for servers that know no users, with identity and per-user
     credentials injected as environment;
   - the gateway as authorization server minting a short-lived JWT per target server
     (`aud` = that server, `sub` = gateway user, JWKS published), never passing the client's
     token through;
   - aggregation of resources and prompts;
   - the SDK's client side towards the containers through the workload router.
3. **Portal chat tool calling (§17):** the tool loop runs entirely in the backend run executor and
   keeps running with no browser connected; the frontend only displays.
4. **OAuth 2.1 browser login (§18)** for MCP clients: protected-resource metadata,
   authorization-server metadata, Client ID Metadata Documents, PKCE, refresh tokens.

## 13. Approaches considered

- **A. Official Go SDK, protocol-terminating gateway (chosen by the operator).** Spec fidelity
  across five revisions, maintained upstream. The cost is one dependency and less control over
  HTTP details; the gateway wraps it for auth and accounting.
- **B. Own implementation of the needed protocol subset.** Full control and no dependency, but
  much more code, every spec change to track, and interop risk carried alone.
- **C. Transparent proxy with per-server endpoints only.** Dropped: it cannot aggregate, prefix,
  filter per token or translate between spec eras, and could not later swap the client token for
  a per-server JWT.
- **Web search source:** a configurable provider (operator's choice), SearXNG and Brave first.
  The provider is a pluggable interface; Tavily or a SERP API (SerpApi, Serper) are small
  additions later. Google and Bing were checked and are not offered directly: the Bing Search
  APIs were retired on 2025-08-11 (their successor returns no raw results), and Google's Custom
  Search JSON API is closed to new customers and ends on 2027-01-01. DuckDuckGo has no official
  web-results API. Google, Bing and DuckDuckGo remain usable as engines of the operator's SearXNG.
  Scraping search engines' result pages was rejected as fragile and against their terms. An own
  index for allowlisted domains and a vendor-account search are possible later providers.
  DuckDuckGo's HTML result page was added at the operator's request as an explicitly unreliable,
  keyless provider (§5.5). Google's result pages were checked and rejected: since January 2025
  they require JavaScript, and Google's robots.txt disallows `/search`. Reaching them would need a
  headless browser and evasion of bot detection, which this design refuses.
  `web_fetch` is built in-house (operator agreed), so the filter and the public-address rule are
  enforced where they matter.

## 14. Left to the builder

- Exact package-internal types, file layout inside `internal/mcpgw`, and how the SDK's handler is
  composed with the gateway middleware.
- The HTML→Markdown extraction heuristics, within the fixtures' expectations.
- Exact JSON schemas of the tool inputs, keeping the names, ranges and enums above.
- Portal layout details within the existing admin and token page patterns.
- Error code names not fixed above follow the repo's `area.reason` convention.

## 15. Step 1b: hosted web search for local models

Its own PR after step 1, designed here because it reuses step 1's web-search instances. Operator
decisions: the gateway executes the clients' built-in web search for local models; it is
switched on per token; it covers **both** Codex (Responses API) and Claude Code (Anthropic
Messages API).

### 15.1 The problem today

Both harnesses ask the provider to search:

- **Codex** sends a hosted tool `{"type":"web_search", …}` in `/v1/responses`. For local targets
  the gateway drops every non-function tool (`internal/compat/openai.go`), so the model has no
  search.
- **Claude Code's** WebSearch tool sends a server tool `{"type":"web_search_20250305",
  "name":"web_search", …}` to `/v1/messages`. The Anthropic compat path forwards it as a plain
  function tool without a schema (`internal/compat/anthropic.go`), so a local model that calls it
  produces a `tool_use` the client does not own. This is broken today.

Both harnesses reach most local apps through **native passthrough** (`tryProxyNative`), not only
the compat translate path. The emulation covers both paths: on passthrough targets it runs its
rounds in the target's own wire flavour.

**With the setting off**, Codex behaves exactly as today. Claude Code's `web_search_20250305`
tool is **dropped** instead of being forwarded as a schema-less function, the broken behaviour
described above, so the model simply has no search tool.

With OpenAI or Anthropic as the target, the vendor searches. That stays unchanged: the emulation
applies **only** when the resolved target is not the vendor that natively serves the tool.

### 15.2 The token setting

- A new token field `hosted_web_search_server_id`: empty (**default**, off), or the id of a
  `builtin_web_search` instance granted to the token's principal. Saving an ungranted instance
  is `400 token.mcp_server_not_granted`.
- It is independent of `mcp_access`.
- If the grant later lapses, or the instance is disabled or deleted, the setting behaves as off.
  The request then behaves exactly as today (tool dropped), and a structured log line is written.
  The portal marks the setting.
- Shown in the token dialog as "Web search for local models", with the instance picker.

### 15.3 The loop

1. Before the first upstream call, the gateway replaces the hosted tool with function tools the
   local model understands:
   - `web_search(query)`;
   - for Codex also `open_page(url)`, mapped to the instance's `web_fetch`, matching the Responses
     tool's `open_page` action;
   - Claude Code's server tool gets only `web_search`, because Claude Code has its own WebFetch.
   Tool names that collide with a client function tool keep the client's tool and log
   `hosted_web_search.name_collision`.
2. The upstream response is inspected per round.
   - If the model calls only injected tools: the gateway executes them through the instance
     (same provider, filter, public-address rule, rate limit and call record as step 1; call
     record endpoint `hosted_responses` or `hosted_messages`). It appends the call and its
     result to the conversation, then asks the model again.
   - If the response contains client tool calls too: the injected calls are executed first, then
     the response goes to the client with the client calls intact.
   - A response with no injected call ends the loop.
3. At most **5 searches** per client request (designer's call). Anthropic's `max_uses` in the
   tool definition lowers it, never raises it. When the limit is reached the injected tools are
   removed for the remaining rounds, so the model must answer.
4. **Client domain lists narrow, never widen.** The request's own allowed or blocked domains
   (Anthropic `allowed_domains`/`blocked_domains`, OpenAI `filters`) are applied **in addition**
   to the instance's filter.
5. **Usage:** every upstream round is an ordinary upstream call. Its tokens count on the one
   client request (one usage row, tokens summed), so budgets and limits see the real cost. Energy
   likewise.
6. While it searches, the loop keeps a streaming response alive by emitting the progress events
   of §15.4. The builder checks how the existing deadlines and idle watchdogs of the two
   streaming paths treat the extra rounds. For non-streaming requests the rounds run within
   those paths' existing total deadline.

### 15.4 What the client sees

- **Codex (Responses SSE):** each search becomes a `web_search_call` output item:
  - `response.output_item.added` with `status: "in_progress"`, then `…searching`,
    `…completed`, then `response.output_item.done`, carrying `action: {type: "search",
    query}` (or `open_page` with the URL);
  - results are not sent to the client, as with OpenAI;
  - the final text streams as usual, with `url_citation` annotations for URLs the model cites
    from the results, where they can be matched.
  - Non-streaming responses contain the same items in `output`.
- **Claude Code (Messages SSE):** each search becomes a `server_tool_use` block (`id`
  `srvtoolu_…`, `name: "web_search"`, `input: {query}`) followed by a `web_search_tool_result`
  block:
  - the block holds `web_search_result` entries (`url`, `title`, `page_age` when known, and
    `encrypted_content`);
  - `encrypted_content` is a gateway-sealed blob of the result snippets (chat blob sealing),
    bound to the principal;
  - `usage.server_tool_use.web_search_requests` reports the count.

### 15.5 Earlier searches in the history

- **Claude Code** sends earlier `server_tool_use` and `web_search_tool_result` blocks back. The
  gateway unseals `encrypted_content` (same principal only; otherwise the block is treated as
  empty) and gives the local model the old results as a function call and its result. The model
  keeps its context across turns.
- **Codex** sends earlier `web_search_call` items without results. They become a short note for
  the local model ("searched for: <query>"); the old results are not re-run. This replaces the
  current drop of these items for local targets (#466).

### 15.6 Quality gates (in addition to §10)

- Verify against real clients with the repo's stub pattern:
  - Codex with a local model: a search appears as "Searched …" in the TUI, and the answer uses
    the results;
  - Claude Code's WebSearch tool with a local model returns results;
  - both with the setting off behave exactly as before.
- Unit tests:
  - round limit, client-call mixing, narrowing of client domain lists, sealed-result ownership,
    vendor targets untouched, usage summation.

## 16. Step 2: MCP servers in containers

Operator decisions:
- MCP servers in containers are defined **only by operators**.
- They start on demand, stop when idle, or are pinned.
- Identity-aware servers get a per-server JWT. Servers that know no users run **one instance per
  user**, with identity and the user's own credentials injected as environment.
- No gateway token is ever passed through.

### 16.1 Definition

- A container MCP server is an `mcp_servers` row with `kind = container` and a
  `container_id` pointing at a #506 container definition. The definition gets a new field
  `workload_type`: `generic` is the default, and every existing row becomes `generic`.
- Creating a container MCP server needs the workload right on the container's server, as
  editing its definition does. Grants still go through `resource_group_mcp_servers`. The
  definition's own container-URL grant (`resource_group_containers`) is **not** used for MCP and
  is refused for `workload_type = mcp` (`400 container.mcp_not_linkable`): MCP is reached only
  through `/mcp`.
- Settings on the `mcp_servers` row:

| Setting | Values |
|---|---|
| `transport` | `http` (the image serves Streamable HTTP on the definition's `port`) or `stdio` (the image speaks MCP over stdin/stdout; the definition has no port) |
| `mcp_path` | for `http`: the path of the MCP endpoint in the container, default `/mcp` |
| `identity` | `jwt` (one shared instance; each request carries a gateway JWT; **`http` only**), `per_user` (one instance per user; identity and credentials as environment) or `none` (one shared instance without user identity, for servers that need none) (`400 mcp.identity_transport_invalid` for `jwt` with `stdio`) |
| `user_credentials` | for `per_user`: up to 10 declared credential fields `{name, label, env, required}`; `env` must match `^[A-Z][A-Z0-9_]{0,63}$` and must not collide with the definition's env or the `OP_*` names below |
| `max_instances` | for `per_user`: default 20, range 1 to 200; at the limit, the least recently used idle instance is stopped, or the call fails with `instance_limit` when none is idle |
| `approval` | `auto` or `required` (§17.3); default `required` for container servers and `auto` for the built-ins |
| `calls_per_minute` | as §4.4 |

- `on_demand` and `pinned` behave as in #506. A `per_user` server cannot be `pinned`
  (`400 mcp.per_user_not_pinnable`): instances start on first use and stop when idle.

### 16.2 How the gateway reaches the container

- The gateway is the MCP **client** (the SDK's client side) towards the container, through the
  agent's workload router: `https://<agent>:<router_port>/c/<container id>/…`, authenticated with
  the router token, as in #506.
- The router deletes `Authorization` before forwarding (it carries the router token). For
  `workload_type = mcp` the gateway sends the per-server JWT in `X-OP-MCP-Authorization`. The
  router moves it into `Authorization` for the container and deletes `X-OP-MCP-Authorization`
  for every other container.
- **Per-user instances** are addressed as `/c/<container id>/u/<instance key>/…`.
  - The instance key is `hex(sha256(container id | user id | credentials version | identity
    hash))[:24]`. The identity hash covers email, name and groups, so changing credentials or
    identity yields a new instance and the old one idles out.
  - The gateway sends the instance environment **only when the agent asks for it**. A request to
    an instance that does not exist and carries no `X-OP-Instance-Env` header is answered
    `409 instance_env_required` by the router. The gateway then retries once with the header:
    base64 JSON of `{name: value}`, the identity variables plus the decrypted user credentials.
    So credentials travel only when an instance is created.
  - The agent uses the header **only to create** the instance. It never logs or caches the
    header, never writes it to its disk cache, and deletes it before forwarding.
  - The header travels only on the router's existing transport: TLS with the agent's leaf, or
    plaintext on loopback or the WireGuard-encrypted mesh, as #506 allows.
  - An existing instance ignores the header.
- **Identity variables** for `per_user`:
  - `OP_USER_ID`, `OP_USER_EMAIL`, `OP_USER_NAME`;
  - `OP_USER_GROUPS` (comma-separated group names).
  - No project variable: the project belongs to a token, while an instance belongs to a user.
- The workload document carries, per MCP container: `workload_type`, `transport`,
  `per_user`, `max_instances`. Per-user instances are **not** listed in the document; the agent
  creates them on demand from the definition plus the header, and reports them in its status
  sample (instance key, state, last used).
- Admission (#506 §3.5) counts every instance against the server's limits.
- The definition's limits apply per instance.

### 16.3 The stdio bridge in the agent

For `transport = stdio`:

- The agent creates the container with `OpenStdin`, `AttachStdin`, `AttachStdout` and
  `StdinOnce = false`, and no published port.
- The Docker client gains `Attach` (hijacked `POST /containers/{id}/attach?stream=1&stdin=1&stdout=1`,
  demultiplexing the stdout stream; stderr goes to the log hub as today).
- The bridge is a **raw message relay, not an MCP server** (designer's call). The SDK's server
  transport cannot serve both protocol eras on one connection, and a stdio process accepts only
  one `initialize`.
- **Opening the relay:** the gateway opens `GET /c/<id>[/u/<key>]/stdio` on the router with
  `Connection: Upgrade` and `Upgrade: op-mcp-stdio`. After `101 Switching Protocols` both
  directions carry newline-delimited JSON-RPC: what the gateway writes goes to stdin, and what
  stdout produces comes back. The agent uses no MCP library.
- **One relay per instance at a time.** A new relay to the same instance closes the old one
  and **restarts the process**, so a fresh `initialize` always meets a fresh process.
- **The gateway's side:** one long-lived SDK client session per stdio instance, over a custom
  `mcp.Transport` on that relay. It negotiates whatever initialize-era revision the stdio server
  speaks. Calls for that instance are multiplexed over the session by JSON-RPC ids. The session
  is reopened (and the process restarted) after a relay break or a gateway restart.
- A stdio server that exits ends its instance; the next request starts a new one (on_demand).
- The agent declares the feature flag `workload_mcp` and bumps its minor version. The gateway
  refuses **every** container MCP server on agents without the flag
  (`400 mcp.agent_unsupported`), because even `http` + `jwt` needs the router's header move.

### 16.4 The per-server JWT

The gateway is the authorization server for its container MCP servers.

- **Base URL:** JWTs (and OAuth, §18) need a fixed public base URL: `OP_AI_GATEWAY_PUBLIC_URL`.
  While it is unset or still the default `http://localhost:8080` (the existing code treats that
  as "not configured"), creating a `jwt` container server and the OAuth endpoints are refused
  with `409 mcp.public_url_required`, and the portal shows the hint. One host name only; a
  gateway reachable under several names uses its configured one for `iss`, `aud` and the
  resource.
- **Keys:** ES256. One active signing key, stored sealed (`enc:`). It is rotated every 90 days;
  the old key stays in the JWKS for 7 days after rotation. Rotation is automatic, and there is a
  manual "rotate now" admin action.
- **JWKS:** published at `GET /.well-known/jwks.json` on the public listener, unauthenticated.
- **Claims:**
  - `iss` = the gateway's public base URL;
  - `aud` = the server's canonical URI `<base>/mcp/<slug>`;
  - `sub` = the gateway user id, or `service:<id>`;
  - `email`, `name` and `groups` (names) for users;
  - `project`;
  - `token_id`;
  - `client_id` when the call came through OAuth (§18);
  - `iat`, `exp` = `iat` + 300 s, `jti`.
- **Minting:** per (principal, server), cached until 60 s before expiry.
- **Injected into every `jwt` container** as environment:
  - `OP_GATEWAY_ISSUER`, `OP_GATEWAY_AUDIENCE`, `OP_GATEWAY_JWKS_URL` (the public JWKS URL);
  - `OP_GATEWAY_JWKS`: the JWKS JSON itself, for containers that cannot reach the gateway. A
    rotation re-renders the document, so these containers are recreated. Rotation is rare, and
    the 7-day overlap keeps tokens valid across it.
- The client's credential (API token or OAuth token) **never** reaches the container (anti-goal).

### 16.5 Aggregating resources and prompts

- `prompts/list` is aggregated like tools, with names `<slug>_<prompt>`.
- `resources/list` and `resources/templates/list` are aggregated with URIs rewritten to
  `mcp+gw://<slug>/<url-escaped original URI>`. `resources/read` maps them back. The
  single-server endpoints leave URIs unchanged.
- Resource subscriptions are not offered in this pull request.
- Completions (`completion/complete`) route by the prefixed prompt or resource reference.
- Sampling and elicitation requests from servers (older revisions) are not forwarded. The
  gateway's client side does not advertise those capabilities.

### 16.6 Users' credentials

- Per user and per `per_user` server, a new table `mcp_user_credentials` (`user_id`,
  `server_id`, `values` JSON with every value `enc:`, `version`, `updated_at`).
- Users enter them in the portal under "My MCP connections". The page lists servers granted to
  them that declare credential fields. Values are write-only in the API, which reports
  `*_set` only.
- A call to a server with a missing required credential is a tool error
  `credentials_missing`, which names the portal page.
- Service principals cannot use `per_user` servers (`refused`), because they have no credential
  store.

### 16.7 Failure behaviour

- Agent unreachable, container failed or start timeout: `tools/call` returns a tool error with
  #506's unavailable reasons (`container_unavailable: <reason>`).
- On `/mcp`, the list keeps the server's last known tool list, cached per server for 10 minutes,
  so a cold start does not empty the list.
- A server never reached yet contributes no tools until its first successful `tools/list`. The
  gateway triggers that list once on enable. Cold-starting on a list request is avoided:
  `on_demand` servers are started for listing at most once per 10 minutes.
- `per_user` servers list their tools from a **template instance** call made with the first
  user who uses them. Their tool list is assumed identical across users, as for an off-the-shelf
  server, and cached as above.

## 17. Step 3: tool calling in the portal chat

Operator decisions:
- The tool loop runs **entirely in the backend** and keeps running with no browser connected; the
  frontend only displays.
- Approval is set **per server** (operator) and can be overridden **per chat** with "always
  allow", which also covers servers that require approval.

### 17.1 Which servers a chat uses

- A chat has `mcp_server_ids`, chosen from the user's effective servers. The user's effective set
  is their full grant, or a run-as token's MCP setting when a run-as token is set.
- New chats start from a per-user default selection (user preference `mcp_default_server_ids`,
  empty by default).
- The chat toolbar shows a server picker. Ungranted servers drop out silently, as for tokens.
- **Tool support of the model:** today only llama.cpp and Ollama probes report it, per server
  mapping; vendor models report nothing. The user-facing model DTO gains `tools`:
  - `false` only when every known mapping of the model reports no tool support;
  - otherwise `true`, so unknown counts as capable.
  For a `false` model the picker is disabled with a hint. A model that turns out not to handle
  tools simply answers without calling them.

### 17.2 The loop

- The chat run executor (`chat_runs.go`) gets a tool loop. It sends the selected servers' tools as
  function tools (prefixed names as on `/mcp`) with the request.
- When the model answers with tool calls, the executor calls the servers **in-process** through
  `mcpgw` (no HTTP hop). The principal is the chat's user, or the run-as token, with the same
  grant checks, rate limits and call records (endpoint `chat`) as `/mcp`. Results go back to
  the model, and the executor asks again.
- **Limits:** at most 20 tool rounds and 50 tool calls per assistant answer (designer's call).
  At the limit the tools are withdrawn for a final round.
- Each round's model usage is an ordinary usage row of the chat run, as today.
- **Persistence:** every round is checkpointed to the chat document as it happens: the
  assistant turn's tool calls and each tool result. Runs themselves stay in memory, as today, and
  nothing resumes mid-tool after a restart. The frontend's existing rule then applies: a pending
  last turn with no active run shows as interrupted, and the user can retry.
- **Chat document format:**
  - an assistant message gains `tool_calls` (`id`, `server_slug`, `tool`, `arguments`);
  - a new message role `tool` (`tool_call_id`, `content` parts, `outcome`);
  - an assistant message may also carry `pending_approval: [call ids]` (§17.3).
  - The writer (`writeAssistant`) writes the assistant message **and** the tool messages that
    follow it. `ChatAPIMessage` and `buildAPIHistory` carry tool calls and tool results to the
    model. The UI document (`chatDoc.ts`) learns the `tool` role.
- **Storage and replay of results** (designer's call):
  - a result is given to the model in the live round up to 100 000 characters;
  - it is **stored** cut to 20 000 characters, with the cut marked;
  - image parts are stored as chat blobs, never inline;
  - later user turns replay earlier tool calls and their stored results, so the model keeps its
    context.
  - When storing a round would push the document over 80 % of `MaxChatContentBytes`, the oldest
    stored results of the chat are cut to 2 000 characters first. The answer is never lost to
    `portal.chat_too_large` because of tool results.
- **Tool results to the model:**
  - text as text;
  - `image` content as image parts when the model accepts images, otherwise a text note
    `[image omitted: model has no image input]`;
  - embedded resources as text when textual;
  - results are capped at 100 000 characters per call, with the cut marked.
- **Images in results** (for example from `generate_image`) are stored as chat blobs, like images
  of image runs, and displayed inline.

### 17.3 Approval

- A tool call needs approval when its server's `approval` is `required` **and** the chat's
  `tools_always_allow` is off. The chat setting defaults to off and the user toggles it in the
  chat.
- **Waiting is not a run** (designer's call). When a round contains calls needing approval:
  1. the executor first runs that round's `auto` calls;
  2. it stores the assistant message with its tool calls, the finished results and
     `pending_approval: [call ids]` in the chat document;
  3. it **ends the run** with the new terminal status `awaiting_approval`.
  So no run slot is held, the per-user run limit is not touched, the chat stays editable, and a
  gateway restart loses nothing.
- `POST /api/portal/chats/{id}/approvals` takes `{decisions: [{call_id, allow: bool}],
  always_allow_chat?: bool}`.
  - It starts a **continuation run** with the normal run limits: allowed calls execute, denied
    ones get the tool error `denied_by_user`, and the loop continues.
  - Answering is allowed only while the chat's last assistant message has those pending ids
    (`409 chat.no_pending_approval` otherwise).
- Pending approvals do not expire. A new user message in the chat answers every pending call
  `denied_by_user` (stored as such) before the new turn.
- The frontend shows pending approvals in the chat, in the chat list (badge), and as a
  notification when the browser is open.

### 17.4 Display

- Tool calls appear in the assistant turn as collapsible blocks: server, tool and arguments; the
  result collapsed by default; images inline.
- While the run is active, the existing run stream (SSE or poll, whichever chat runs use today)
  carries tool-call events. A run ending `awaiting_approval` shows the approval controls.
  Reloading the page renders the stored history, pending approvals included.

## 18. Step 4: OAuth browser login for MCP clients

Operator decision: a client connected through OAuth **inherits live from an API token the user
picks at consent**: its settings, limits, budgets, project and MCP access. A disabled parent
locks the connection. This is the same model #508 uses for agent run tokens.

### 18.1 Endpoints and metadata

- **Protected-resource metadata (RFC 9728):**
  - `GET /.well-known/oauth-protected-resource` (for `/mcp`);
  - `GET /.well-known/oauth-protected-resource/mcp/<slug>` (per server);
  - contents: `resource`, `authorization_servers: [<base>]`, `scopes_supported: ["mcp"]`,
    `bearer_methods_supported: ["header"]`.
- **401 answers** on `/mcp*` now carry
  `WWW-Authenticate: Bearer resource_metadata="<url>", scope="mcp"`.
- **Authorization-server metadata (RFC 8414)** at `GET /.well-known/oauth-authorization-server`:
  - `issuer`;
  - `authorization_endpoint` (`/oauth/authorize`), `token_endpoint` (`/oauth/token`),
    `registration_endpoint` (`/oauth/register`), `revocation_endpoint` (`/oauth/revoke`);
  - `response_types_supported: ["code"]`;
  - `grant_types_supported: ["authorization_code", "refresh_token"]`;
  - `code_challenge_methods_supported: ["S256"]`;
  - `token_endpoint_auth_methods_supported: ["none"]`;
  - `client_id_metadata_document_supported: true`;
  - `authorization_response_iss_parameter_supported: true`;
  - `scopes_supported: ["mcp"]`.

### 18.2 Clients

- **Client ID Metadata Documents** are preferred.
  - A `client_id` that is an https URL is fetched through `safefetch` (§5.4: public addresses
    only, 5 s timeout, 64 KiB cap), cached for 1 hour.
  - The document is validated: `client_id` equals the URL, `redirect_uris` present,
    `client_name` taken for display.
- **Dynamic Client Registration (RFC 7591)** is supported for clients that still use it. It
  creates an `oauth_clients` row (public client, `token_endpoint_auth_method: none`). Rate
  limit: 20 per hour per IP. Rows unused for 30 days are swept.
- Pre-registration is not offered.
- **Redirect URIs** allowed:
  - `https` URIs;
  - loopback `http://127.0.0.1:<any port>/…` and `http://[::1]:<any port>/…`, with the port
    ignored in matching (RFC 8252);
  - private-use schemes (`vscode://…`, `cursor://…`) with a reverse-domain or known-app scheme.
- `localhost` by name is accepted as loopback too, since some clients send it.
- Exact match otherwise.

### 18.3 Authorization and consent

- `GET /oauth/authorize` validates the client, `redirect_uri`, `response_type=code`, PKCE
  `S256`, `scope` (only `mcp`), `state` and `resource`.
  - `resource` must be `<base>/mcp` or `<base>/mcp/<slug>` of an existing server. Anything else
    redirects with `invalid_target`.
  - Without a valid portal session, it sends the user to the normal portal login (password plus
    TOTP when enrolled) and back.
- The **consent page** is a portal route:
  - client name and the redirect host;
  - the resource;
  - a **parent token** picker: the user's own active user tokens with `gateway:use` and
    `mcp_access ≠ none`. When none exists, the page links to creating one;
  - Allow and Deny buttons. The form is CSRF-protected like other portal forms.
- Allow issues a single-use authorization code (60 s). The redirect carries `code`, `state` and
  `iss` (RFC 9207). Deny redirects with `access_denied`.
- Only users can authorize. Service principals have no portal login.

### 18.4 Tokens

- `POST /oauth/token`:
  - `authorization_code`, with `code_verifier` checked against the challenge, the same
    `redirect_uri`, `client_id` and `resource`;
  - `refresh_token`.
- **Access token:** opaque, 1 hour, stored hashed in `oauth_tokens`, bound to `client_id`,
  `resource` and the grant.
- **Refresh token:** opaque, 30 days sliding, rotated on every use. Reuse of a rotated refresh
  token **revokes the whole grant** (reuse detection).
- **Resolution:** on `/mcp*` an OAuth access token resolves to the parent token's `auth.Token`,
  read live, plus the OAuth `client_id` and grant id. Everything that applies to the parent
  applies to it: active state, scopes, limits, budgets, project, `mcp_access` and selection.
  - A token whose `resource` is `/mcp/<slug>` is valid only there; one for `/mcp` is valid on
    both.
  - The token is accepted **only** on `/mcp*`, never on `/v1/*` or the portal.
- **Locking:** parent token disabled or deleted → its grants stop working. Deleted parent →
  grants are deleted.
- `POST /oauth/revoke` (RFC 7009) revokes an access or refresh token.

### 18.5 Data model and portal

- Tables:
  - `oauth_clients` (DCR clients, and cached CIMD client display data);
  - `oauth_grants` (`id`, `user_id`, `parent_token_id`, `client_id`, `client_name`, `resource`,
    `created_at`, `last_used_at`);
  - `oauth_codes` (hashed, short-lived);
  - `oauth_tokens` (hashed access and refresh tokens, family id for reuse detection, expiry).
- **Portal "Connected applications"** (per user): client name, redirect host, parent token,
  resource, created and last used, and **Disconnect** (deletes the grant and its tokens).
- The token detail lists the OAuth connections that inherit from it.
- Admins see a count per user. No admin can read another user's tokens.
- Call records (§4.4) carry the OAuth `client_id`.
- Sweepers delete expired codes and tokens hourly.

### 18.6 Quality gates (in addition to §10)

- Real clients connect with **only the URL**: Claude Code (`claude mcp add --transport http`
  without a header) and VS Code. Each goes through discovery, browser login, consent, list and
  call, then refreshes after expiry; this is tested with a shortened lifetime in a test config.
- Unit tests:
  - PKCE failures, redirect-URI matching (loopback port), CIMD validation and the fetch
    guard;
  - `resource` binding, refresh reuse detection, parent-token locking;
  - the token never accepted on `/v1/*`.

## 19. Additional ADRs and docs for steps 2 to 4

- ADRs:
  - container MCP servers reached through the router with a moved JWT header, and per-user
    instances keyed by credentials version;
  - the agent's stdio bridge;
  - ES256 per-server JWTs with a published JWKS and env-injected keys;
  - chat tool approval per server with a per-chat override;
  - OAuth grants inheriting live from a parent API token, valid only on `/mcp*`.
- Docs:
  - the `mcp-gateway.md` chapter covers all steps;
  - `workload-containers.md` gains `workload_type` and the router's MCP header;
  - the security chapter gains §16 OIDC readiness → an "OAuth authorization server (MCP only)"
    section;
  - the data model gains every new table;
  - the agent runtime chapter gains the feature flag and version.
