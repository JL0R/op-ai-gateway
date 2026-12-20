# Agent Workloads: ACP Session Hub, Run Tokens and the Credential Vault — Design

Issue #508, part of epic #504 (workload servers). One pull request (operator decision).

## Intent and why

The operator wants to **start an AI agent, watch it work and steer it from the portal chat**,
first with the Codex CLI, through the general **Agent Client Protocol (ACP)** rather than a
vendor protocol. The same agent sessions must be reachable **from external ACP clients**
(editors such as Zed or JetBrains, scripts) through the gateway, with access only to one's own
sessions or the sessions that belong to a token. Agents use models and MCP servers **through the
gateway** under a per-run token that inherits live from a parent API token, so routing, RBAC,
limits, usage and energy analytics apply unchanged. Agents get access to private resources (git
repositories first) through a **credential vault** in the gateway: brokered by default, released
to the agent only where the entry's owner explicitly allows it.

Success: an operator defines a Codex agent template once; a user picks it in the portal chat,
names a repo (or takes the template's), sends a task, watches text, thinking, tool calls and the
plan stream in, answers permission requests, stops or steers it; later continues the same session
from Zed through `op-acp`; sees the run's model usage, MCP calls, vault accesses and energy under
the parent token. The agent never sees a git credential unless that credential was explicitly
released.

## Decisions taken with the operator

- **Portal chat starts, shows and steers agents.** First agent: Codex CLI.
- **Protocol: ACP** (agentclientprotocol.com), not Codex's app-server protocol. Codex runs through
  the official adapter `@agentclientprotocol/codex-acp` (stdio ACP agent).
- **The gateway backend is the ACP client** (approach A below). The browser never speaks ACP and
  never reaches the container.
- **Session hub for external clients**: the gateway terminates ACP from external clients on
  `/acp/<agent>` and stays the only ACP client towards the agent; portal chat and external clients
  are frontends of the same session.
- **Security for external access**: only one's own sessions or the sessions that belong to a
  token.
- **Workspace: a git repo cloned at start**, from the template **or** named in the chat (both
  must be possible). Losing the working state when an instance stops is acceptable until #509
  (persistent volumes).
- **Credential vault**: brokered use by default; release to the agent only when explicitly
  allowed per entry; a released credential may be used by the agent itself to authenticate.
- **MCP approval applies to agents**: a server's `approval: required` is enforced by the gateway
  for tool calls under a run token, through the hub's permission cards (§5.1).
- **Run tokens are bound to the workload server's address** by default, with a per-template switch
  for setups whose containers leave through another address (§5.2).
- **Internet gateway later**: all agent internet traffic should in future go through an internet
  gateway that is part of the gateway, so traffic can be controlled and unwanted traffic blocked.
  Not in this PR (follow-up issue); this design must not block it.
- **One large PR** covering vault + git broker, agent templates, run tokens, ACP hub, portal chat,
  external `/acp` and the `op-acp` bridge.

## Goals

1. Agent templates: an operator-defined container definition of workload type `agent` plus agent
   settings, provisioned to users through resource groups.
2. Agent sessions: one container instance per session on a workload server (Docker kind), the
   repo cloned at start, ACP over the existing stdio relay, driven by the gateway's ACP hub.
3. Portal chat: pick an agent, start a session, stream updates, permission cards, cancel, config
   options (model, mode), session status, stop.
4. Run tokens: a short-lived opaque token per session, resolved live to its parent API token,
   valid on `/v1/*`, `/mcp*`, the vault and the git broker only.
5. External ACP: `/acp/<agent-slug>` (ACP remote transport RFD, WebSocket profile), bearer API
   token with the new token setting `agent_access`; `op-acp` stdio bridge command for editors.
6. Task runs: an API call that starts a session with a task and ends it when the turn ends.
7. Credential vault: personal and shared entries, grants to agent templates, git broker and HTTP
   broker (brokered use), explicit release (environment at start, on demand), access log.
8. Accounting: usage rows, MCP calls and vault accesses carry the session; per-session energy
   from per-instance CPU; drill-down from the parent token to its sessions.
9. Users' own agent software behind its own right (off by default).

## Non-goals

- Browser-side ACP or any browser path into an agent container (the container URL's bearer-only
  rule and the sandbox CSP concern from #506 stay untouched).
- Persistent workspaces (#509), QEMU (#510), native (#511).
- Git over SSH (HTTPS only; SSH keys can exist as releasable generic secrets only).
- The ACP Streamable HTTP profile (WebSocket profile only until the RFD is final).
- Agent sessions owned by service principals (chats are user-owned; service tokens get
  `agent_access` refused in this PR).
- Brokering vault entries into MCP servers' credential fields (follow-up).
- Egress filtering of agent containers. Planned as a follow-up: an **internet gateway** in the
  gateway through which every agent reaches the internet, with control and blocking of unwanted
  traffic. Until then egress is unrestricted (documented risk, see Constraints). This design keeps
  every agent-to-gateway path (models, `/mcp`, brokers, vault) on the gateway's public URL, so a
  later egress proxy only has to carry the remaining internet traffic.
- Multiple repos per session.

## Anti-goals (a failure even if it works)

- An external client reaching a session that is neither its user's nor its token's.
- A vault value in a log, a usage row, a chat document, an ACP message stored by the gateway, or
  plaintext in the database.
- The gateway executing a client-supplied MCP `command` inside the agent container, or the agent
  reading files on the client's machine through ACP `fs/*` / `terminal/*`.
- A run token that works on the portal API, `/acp`, or a container URL.
- A second limit system: the run's usage counts against the parent token's principal like any
  other request of that token.

## Approaches considered

**Who speaks ACP to the agent**
- **A — The gateway backend is the ACP client (chosen).** It opens the stdio relay, speaks ACP,
  writes updates into the chat document and streams them to the portal; approvals reuse the chat's
  approval UI; the run survives a closed browser; nothing enters the container from the browser.
- B — The browser speaks ACP over a WebSocket through the container URL. Needs browser
  authentication on container URLs and a sandbox CSP rework; the session dies with the tab; no
  server-side record. Rejected.
- C — Codex's own app-server protocol. Codex-only; against the choice of a general protocol.
  Rejected.

**External access**
- **Session hub (chosen).** The gateway is an ACP agent towards external clients and the single
  ACP client towards the container; sessions are shared between portal and external frontends;
  the gateway enforces policy because it parses the protocol.
- Raw tunnel per connection. Bytes relayed to a separate instance: no shared sessions, no
  history, no policy. Rejected.

**Vault use**
- **Brokered by default, explicit release (chosen).** Git and HTTP brokers on the gateway add the
  credential; release only for entries flagged by their owner.
- Release-only vault (Auth0 Token Vault style). Every credential reaches the agent and can leak
  through a prompt injection. Rejected as default.

## Constraints (from the repo)

- Containers: digest-pinned images in the agent's local allow list, own bridge network, memory and
  PID limits, no bind mounts, no privileges (Workload Containers §3.3). Egress is unrestricted:
  a released credential can be exfiltrated; the portal says so on release.
- The stdio relay (Workload Containers §4.6, ADR-170) is a raw newline-JSON-RPC relay; one relay
  per instance; a new relay restarts the process; stdio containers run with log driver `none`.
- Per-instance environment travels in `X-OP-Instance-Env` after `409 instance_env_required`,
  kept in agent RAM only; `OP_*` names are reserved for the gateway.
- Limits are keyed by principal (user/service), not by token (`principalFor`, `admitPrincipal`).
- Chats are user-owned, sealed (`chats` table, gzip + AES-GCM); every UI string in DE and EN.
- `enc:` sealing via `capture.SealSecret` / `OpenSecret` (`OP_AI_GATEWAY_CAPTURE_ENCRYPTION_KEY`);
  a disk store without the key refuses secrets.
- Next ADR 174, next migration 154, next agent version 0.38.0 with a new feature `workload_agent`.
- `OP_AI_GATEWAY_PUBLIC_URL` must be set: the agent container reaches the gateway by its public
  URL (models, `/mcp`, broker, vault).
- New streaming paths need nginx location rules (`gateway/deploy/nginx/locations.conf`).

## The design

### 1. Module and rights

- New system setting **`agents_enabled`** (default off), effective only while `workload_enabled`
  is on. Off: `/acp` answers `404`, agent portal routes `409 agents.module_disabled`, run tokens
  stop resolving (like an unknown bearer), sessions end. The vault is part of this module.
- Managing agent templates on a server needs the existing workload right on that server
  (`can_manage_workload_servers` / owners), exactly as container definitions.
- New user right **`can_create_own_agents`** (default off, admin-group grant like other rights):
  allows a user to create **personal** agent templates on a workload server whose owner opted in
  with the server setting **`user_agents_allowed`** (default off). Personal templates are visible
  and usable only by their creator; the server's local image allow list still applies.
- Shared vault entries are managed by system admins (system scope); personal entries by their
  owner.

### 2. Agent templates

An agent template is a container definition with `workload_type` **`agent`** plus a settings row
`agent_templates` (like `mcp_servers` for `mcp`):

| Field | Rule |
|---|---|
| `id` | `agt_` + 32 hex |
| `slug` | 2–63 `[a-z0-9-]`, unique; names `/acp/<slug>` |
| `name`, `description` | free text |
| `container_id` | unique FK to the `agent` container definition (cascade) |
| `owner_user_id` | null for operator templates; the creator for personal templates |
| `repo_url` | optional default repo (HTTPS) |
| `repo_ref` | optional default branch/tag/commit |
| `repo_user_editable` | bool, default true: the user may name another repo at start |
| `repo_hosts` | allowed git hosts for user-named repos (exact host names); empty = only `repo_url`'s host |
| `max_sessions` | concurrent instances, 1–200, default 10 (`max_instances`) |
| `idle_timeout_seconds` | instance stop after no prompt and no attached frontend, default 1800 |
| `max_session_seconds` | hard cap per session, default 86400 |
| `approval` | `agent` (default: pass the agent's permission requests and the gateway's MCP approvals to the user) or `auto_reject` (both refused without asking) |
| `bind_run_token_address` | bool, default true (§5.2) |
| `approval_wait_seconds` | how long a gateway MCP approval waits before `approval_timeout`, 60–3500, default 3300 (§5.1) |
| `initial_mode` | passed as `INITIAL_AGENT_MODE` for codex-acp, default `agent` |
| `default_model` | optional gateway model name passed as session config option `model` |

The container definition for an `agent` template is forced to **stdio** (no port, log driver
`none`, `OpenStdin`), mode `on_demand`, its `idle_timeout_seconds` follows the template's (the
instance idle clock that runs while no relay is open), and **per-session instances**: the router instance key is
`InstanceKey(container_id, user_id, "session:"+session_id, "")` so every session gets its own
instance `/c/<id>/u/<key>/stdio`. Templates are linked into resource groups
(`resource_group_agents`); a user may use an operator template when provisioned into a linked
group, or when managing its server.

**The reference image.** The repo ships `images/agent-codex/` (Dockerfile + entrypoint): node,
git, `@agentclientprotocol/codex-acp` pinned to an exact version. The entrypoint clones
`OP_GIT_URL` at `OP_GIT_REF` into `/workspace/repo` (shallow by default; an existing
`/workspace/repo` from an earlier process of the same instance is kept, not re-cloned), configures
git to send `Authorization: Bearer $OP_RUN_TOKEN` only to the gateway's broker URL, then `exec`s
codex-acp. **Startup result on stdout** *(builder-check call: the relay carries no stderr, and a
stopped instance loses its log)*: on failure the entrypoint writes one JSON-RPC notification
`{"jsonrpc":"2.0","method":"_op/startup","params":{"phase":"clone","ok":false,"reason":"<short
reason>"}}` and exits non-zero (ACP reserves `_`-prefixed methods for extensions); on success it
writes nothing. The hub reads it and ends the session `clone_failed` with that reason. Operators
build and push the image and pin its digest.

### 3. Agent sessions and the ACP hub

A new package `internal/acphub` owns every live session. **A session is a chat**: every agent
session has a chat document owned by the user (portal-started and externally started alike), so it
appears in the user's chat list with an agent badge.

**Session row** `agent_sessions`: `id` (`ags_`+32 hex), `chat_id` (FK chats cascade), `user_id`,
`template_id`, `parent_token_id` (FK api_tokens cascade), `origin` (`portal`|`acp`|`task`),
`repo_url`, `repo_ref`, `acp_session_id` (the agent's), `instance_key`, `state`, `end_reason`,
`created_at`, `started_at`, `ended_at`, `last_activity_at`, `vault_entry_ids` (selected entries).

**States:** `starting` → `ready` ⇄ `prompting` (⇄ `awaiting_permission`) → `ended`. `failed` is a
terminal state for a start that never reached `ready`. `end_reason`: `user_stopped`, `idle`,
`max_duration`, `instance_crashed`, `clone_failed`, `agent_error`, `module_disabled`,
`parent_locked`, `gateway_restart_unrecoverable`, `instance_lost`, `document_full`, `task_done`.

**Start** (portal, `/acp` `session/new` or the task API):
1. Check: module on, template usable by the user, user token as parent (`gateway:use`,
   `agent_access` covers the template, active), repo allowed, `max_sessions` free.
2. Mint the run token (§5), write the session row and the chat document (settings carry
   `agent_template_id`, `agent_session_id`).
3. Open the stdio relay to the per-session instance with instance env: `OP_GATEWAY_URL`,
   `OP_RUN_TOKEN`, `OP_GIT_URL` (the broker URL for the repo, §6.3), `OP_GIT_REF`, `OP_SESSION_ID`,
   plus released vault entries (§6.4), plus `INITIAL_AGENT_MODE`.
4. ACP `initialize` (protocol v1; client capabilities: **no `fs`, no `terminal`**, `auth._meta.gateway:
   true`), then `authenticate` with method `gateway` and `_meta.gateway = {baseUrl:
   "<public>/v1", headers: {Authorization: "Bearer <run token>"}, providerName: "op-ai-gateway"}`,
   then `session/new` with `cwd: "/workspace/repo"` and `mcpServers: [{type: "http", name:
   "gateway", url: "<public>/mcp", headers: [{name: "Authorization", value: "Bearer <run token>"}]}]`
   (only when the agent advertises `mcpCapabilities.http` and the parent token has MCP access).
5. Store the agent's `sessionId` as `acp_session_id`; state `ready`; apply `default_model` via
   `session/set_config_option` when the agent offers a `model` option.

**Prompt:** one turn at a time per session. `session/prompt` from any frontend while `prompting`
is refused (`portal.agent_session_busy` / ACP error `-32000` with `data.reason: "busy"`). The
user's prompt becomes a user message in the chat document; the hub records the frontend that sent
it.

**Updates:** every `session/update` from the agent is
- appended to the chat document (mapping in §4), checkpointed every 3 s and at turn end (existing
  checkpoint machinery);
- fanned out to every attached frontend: the portal SSE stream of that chat and every external
  ACP connection that loaded the session (forwarded verbatim except for `_meta` the hub strips).

**Permission requests:** `session/request_permission` from the agent goes to every attached
frontend; **the first answer wins**; the hub answers the agent and sends the other frontends a
`session/update` that the request was resolved (they drop their prompt card). With no frontend
attached the request waits (state `awaiting_permission`, chat flag `pending_approval`, the portal
notice as for MCP approvals) until answered, cancelled, or the idle/max timer ends the session.
With template `approval: auto_reject` the hub answers `reject_once` itself.

**Cancel:** `session/cancel` from any frontend is forwarded; pending permission requests are
answered `cancelled`.

**Config options:** the agent's session config options (model, reasoning effort, mode, …) are kept
in the session and shown in the portal; `session/set_config_option` from any frontend is forwarded.

**Agent → client requests the hub does not support** (`fs/*`, `terminal/*`, `elicitation/create`
other than form mode) are answered with JSON-RPC `-32601`. Form elicitations are shown in the
portal as a simple form (fields from the schema: string, number, boolean, enum) and forwarded to
external frontends that advertised elicitation.

**Stop and end:** "Stop session" (portal), the idle timer, `max_session_seconds`, the parent token
being disabled/expired/deleted (checked at every prompt and every 60 s), or the module going off
end the session: the hub cancels the turn, closes the relay, **stops the instance** through a new
router operation `DELETE /c/<id>/u/<key>` (agent 0.38.0, §10; *builder-check call: today an open
relay pins the instance and nothing can stop it*), revokes the run token, sets `ended` with the
reason. The chat stays readable. A new prompt in an
ended session's chat offers **"Start a new session"** (new instance, fresh clone; the chat shows a
divider; the agent does not get the old history).

**Gateway restart:** sessions are in memory. On start the hub **eagerly** re-establishes every
non-terminal session (bounded concurrency), within the instance's idle window *(builder-check
call: once the relay closes, the instance idle clock runs and a stopped instance loses its file
system)*: it reopens the relay (the router restarts the process in the same container, so the file
system and the agent's stored thread survive; the entrypoint keeps the existing repo), runs
`initialize`/`authenticate` with the **same provider name**, then `session/load` (or
`session/resume`) with the stored `acp_session_id`. The run token is unchanged: it is stored
**sealed** (§5) so the hub can present it again. If the instance is gone or the agent refuses, the
session ends `gateway_restart_unrecoverable`. **Accepted until #509:** a ServerAgent restart
(adoption force-removes instances) and any change of the container definition's spec hash (live
instances are dropped) end every session of that template with `instance_lost`; the portal warns
before saving a template change that would do so.

**Instance crash:** the relay's stdout ends and the instance exits → `ended` with
`instance_crashed` and the last stderr reason line.

**Chat document size** *(builder-check call)*: an agent chat is subject to the existing 4 MiB
cap (`MaxChatContentBytes`). The hub compacts the oldest agent tool content first (diffs, terminal
output and tool text beyond the last 20 tool calls are cut to a marker, as `ToolResultCompactAt`
does for MCP results); plan updates replace the previous plan instead of appending. If the document
still does not fit, the session ends `document_full` and the chat offers a new session. A
`session/load` replay is therefore faithful for messages and the recent tool calls, and marked
compacted for older ones.

### 4. Portal chat

- **Picker:** the chat's model selector gains a second tab "Agents" listing the usable templates.
  Choosing one turns the empty chat into an agent chat. Settings chosen before the first prompt:
  repo URL and ref (prefilled from the template; editable when `repo_user_editable`), parent token
  (the user's tokens with agent access to the template; required), vault entries (granted entries,
  §6.2; preselected from the parent token's `vault_entry_ids`).
- **Status bar** above the composer: state, elapsed time, repo@ref, the agent's config option
  selectors (model, mode, effort), "Stop session".
- **Rendering** (`chatDoc` additions, schema-free JSON as today):
  - `agent_message_chunk` → assistant `content`; `agent_thought_chunk` → `reasoning` (collapsed);
  - `tool_call` / `tool_call_update` → an **agent tool block** (`agent_tool_calls[{id, title,
    kind, status, content, locations}]`): title and kind visible, status chip, content (text, diff
    rendered as a unified diff, terminal output as preformatted text) collapsed;
  - `plan` → a checklist block that updates in place;
  - `user_message_chunk` from another frontend → a user message marked with its origin (`via
    ACP`);
  - `available_commands_update`, `current_mode_update`, `config_option_update`, `session_info_update`,
    `usage_update` → session state (status bar), not messages;
  - permission request → a card with the agent's options (allow once / allow always / reject once /
    reject always) under the tool block it concerns;
  - stop reason at turn end (`end_turn`, `max_tokens`, `refusal`, `cancelled`) → a small marker.
- **Downloads:** text and diffs of agent tool blocks can be saved like MCP tool results.
- **SSE:** the chat's run events stream gains event types `agent_update` (the ACP update, as
  stored), `agent_permission`, `agent_permission_resolved`, `agent_state`; `snapshot` covers the
  live turn as today.
- **Admin views:** an "Agents" tab beside MCP servers for templates (create, edit, link to resource
  groups, sessions list with state, user, parent token, duration, usage, energy; force stop); a
  "Vault" page under My account (personal entries, grants, release flag, access log) and an admin
  page for shared entries.

### 5. Run tokens

- **Format:** opaque `opagt_` + 43 base64url characters; the SHA-256 hash is the lookup key in
  `agent_run_tokens(token_hash PK, session_id FK agent_sessions cascade unique, parent_token_id,
  token_sealed, created_at, expires_at, revoked)`. *(Builder-check call:)* the token itself is also
  stored **sealed** (`enc:`, `token_sealed`), because the hub must present it again to a restarted
  agent process after a gateway restart, and the container's git configuration keeps the original;
  exactly one token per session. A disk store without the capture key refuses agent sessions
  (`agents.key_required`), as for other secrets. Valid until the session ends (revoked then) and at most
  `max_session_seconds` + 5 min.
- **Resolution:** a bearer with prefix `opagt_` resolves to the **parent** `auth.Token` (read live:
  active, not expired, `gateway:use`, `agent_access` still covers the template, owner unchanged)
  plus a `RunContext{SessionID, TemplateID}`. Any failure is an unknown bearer (`401
  auth.invalid_token`).
- **Where it is valid:** `/v1/*` inference routes, `/mcp*` (the parent token's MCP set), the vault
  endpoints and the git/HTTP brokers. **Nowhere else**: not `/api/portal/*`, not `/acp`, not
  `/containers/*`.
- **Limits:** the run token acts as the parent token, so the parent's principal limits apply
  jointly with every other use of that principal (no new limiter). Per-session caps are
  `max_session_seconds` and `max_sessions`.
- **Usage attribution:** new column `agent_session_id` on `usage_events`, `mcp_tool_calls` and the
  vault access log; requests under a run token set it and use the session id as the session id
  (`session_source = "agent"`). The token's usage view groups by session; a session's view shows
  LLM usage, MCP calls, vault accesses and energy.

### 5.1 MCP approval under a run token

The portal chat enforces a server's `approval: required` in its own tool loop; an agent calls
`/mcp` directly, so the gateway enforces it there:
- A `tools/call` under a run token to a server whose effective approval is `required` **waits**:
  `/mcp` asks the hub, which raises a **gateway permission request** in the session, shown and
  answered exactly like the agent's own (portal card, `session/request_permission` towards every
  attached external frontend, first answer wins). Options: allow once, allow always (this server
  and tool, for the rest of the session), reject once.
- Allowed → the call runs; rejected → the MCP tool error `denied_by_user`; cancelled turn or ended
  session → `canceled`. Template `approval: auto_reject` → `denied_by_user` without asking. Task
  runs with no frontend attached → `denied_by_user` after `task_permission_wait_seconds`.
- Servers with `approval: auto` and calls outside agent sessions are unchanged.
- **Timeouts.** A waiting approval holds the agent's MCP `tools/call` open, and Codex gives up on
  a tool after `tool_timeout_sec` (default **60 s**). So:
  - the hub raises the tool timeout of the `gateway` MCP server to **3600 s** (for Codex through
    `CODEX_CONFIG`, `mcp_servers.gateway.tool_timeout_sec`; the builder verifies that the key also
    applies to a server passed in ACP `session/new`, and otherwise finds the equivalent);
  - the gateway answers **before** the agent would give up: after the template's
    `approval_wait_seconds` (default **3300**, must stay below the tool timeout) the call ends with
    the MCP tool error `approval_timeout` ("no decision in time; ask again"), and the card is
    withdrawn in every frontend (resolved notice). The agent sees a clear tool error instead of a
    client timeout and can try again;
  - the `/mcp` response is held open by the gateway with no write deadline while it waits (nginx
    already allows long `/mcp` reads); if the agent still drops the request, the gateway withdraws
    the card the same way.

### 5.2 Address binding

A leaked run token must not be usable from elsewhere. With the template's
`bind_run_token_address` on (default), a run token is accepted only when the request's client
address (resolved the same way as for the access log, trusted proxies included) is one of the
addresses the session's workload server's ServerAgent connects from (its current stream connection
and any seen in the last 10 minutes). Otherwise the request is an unknown bearer (`401
auth.invalid_token`) and the access log records `run_token_address_mismatch`. The switch exists for
setups whose containers reach the gateway through another address than their ServerAgent (NAT,
separate egress); the portal shows a warning when it is off.

### 6. The credential vault

#### 6.1 Entries

`vault_entries`: `id` (`vlt_`+32 hex), `owner_user_id` (null = shared), `name` (unique per owner,
`[a-z][a-z0-9_-]{0,63}`), `kind`, `value` (sealed `enc:`; write-only, the API shows `set` only),
`version`, kind-specific settings, `release_allowed` (bool, default false), `release_env` (env name
for release at start, `^[A-Z][A-Z0-9_]{0,63}$`, not `OP_*`), timestamps.

Kinds:
- **`git`**: an HTTPS credential for `host` (exact host) and optional `path_prefix`
  (`owner/` or `owner/repo`); `username` (default `x-access-token`) and the token as value;
  `allow_push` (default false); `allow_private_address` (admin-only, default false).
- **`http`**: a credential for an HTTP API: `base_url` (HTTPS), `header_name` (default
  `Authorization`), `header_prefix` (default `Bearer `), the secret as value;
  `allow_private_address` as above.
- **`secret`**: an opaque value usable only by release (`release_allowed` must be true).

Shared entries are linked into resource groups (`resource_group_vault_entries`); a user can grant a
shared entry to an agent only when provisioned into a linked group.

#### 6.2 Grants

- An entry's **owner** grants it to agent templates (`vault_entry_agents(entry_id, template_id)`).
  Shared entries are granted by admins.
- A session gets the entries **selected at start** (portal picker or, for `/acp` and task runs,
  the parent token's `vault_entry_ids` setting) ∩ entries granted to the session's template ∩
  entries the user may use. The selection is stored on the session and fixed for its life.
- New token setting `vault_entry_ids` (selected entries for sessions started with this token).

#### 6.3 Brokered use

- **Git broker** `GET|POST <public>/git/<host>/<path>` with the run token: the gateway finds the
  session's `git` entry whose host and path prefix match (longest prefix), and relays the git smart
  HTTP protocol (`info/refs?service=git-upload-pack|git-receive-pack`, `git-upload-pack`,
  `git-receive-pack`) to `https://<host>/<path>` with `Authorization: Basic
  base64(username:token)`. `git-receive-pack` needs `allow_push`. A host without a matching entry
  is relayed **without** a credential (public repos), only if the host is in the template's
  `repo_hosts` or is the template repo's host. Outbound requests use `safefetch` (public addresses
  only unless `allow_private_address`); no redirect following; streaming bodies, no size cap beyond
  a configurable per-request maximum (default 2 GiB).
- **HTTP broker** `ANY <public>/broker/<entry-name>/<path>` with the run token: forwards to
  `base_url + path` with the entry's header; the run token and gateway headers are stripped;
  response streamed back.
- Every brokered request writes an access log row (entry, session, user, kind `git_fetch` /
  `git_push` / `http`, outcome, bytes, time) — never the value.

#### 6.4 Release

Only entries with `release_allowed` (set by their owner; the portal shows a warning that a released
value can leave the container). Two forms:
- **At start:** entries with `release_env` are added to the instance environment under that name.
- **On demand:** `GET <public>/vault/v1/entries/<name>` with the run token returns
  `{name, kind, value, version}` for a released entry of the session; `404 vault.not_found` for
  everything else (unknown, not granted, not selected, not released).
Every release writes an access log row (`release_env`, `release_on_demand`). Values are masked in
the container's stderr log (the agent's log masking already masks instance env values; on-demand
values are added to the session's mask set by the hub through the router — or, if that is not
feasible, documented as a gap).

### 7. External ACP

- **Endpoint** `GET <public>/acp/<agent-slug>` with `Upgrade: websocket` (ACP remote transport
  RFD, WebSocket profile; text frames carry one JSON-RPC message each). Bearer only: a **user** API
  token with `gateway:use` and `agent_access` covering the template (`401`, `403
  auth.insufficient_scope`, `403 agents.access_none`, unknown/unusable template `404
  agents.not_found`). Re-checked every 60 s (`RecheckBearer`); failure closes the socket.
- **New token setting `agent_access`**: `none` (default) | `all` | `selected` (with
  `token_agents(token_id, template_id)`), narrowing the user's grant like `mcp_access`.
- **The gateway as ACP agent** towards the client:
  - `initialize`: protocol v1; agent capabilities `loadSession: true`, `sessionCapabilities.list`,
    `mcpCapabilities` none, prompt capabilities as the template's agent reports (cached from its
    last `initialize`, else text only); `authMethods: []`.
  - `session/new`: starts a session (§3) with parent = the connecting token, `origin: "acp"`;
    `cwd` is ignored; **`mcpServers` from the client are dropped** (the gateway's `/mcp` is used).
    The repo comes from `_meta["op-ai-gateway"].repo` `{url, ref}` when the template allows it, else
    the template's.
  - `session/list`: the sessions of this template **whose parent token is the connecting token**
    (portal sessions started with that parent token included).
  - `session/load` / `session/resume`: attach to such a session; `load` replays the chat document
    as `session/update` notifications, then the connection receives live updates.
  - `session/prompt`, `session/cancel`, `session/set_config_option`, `session/set_mode`: forwarded
    (§3).
  - `session/close`: detaches this connection; the session keeps running (idle timer).
- **Ownership rule**: a token reaches exactly the sessions whose parent token it is; a user in the
  portal sees all of their own sessions. Nobody reaches another user's session (admins included;
  admins can only force-stop).
- **`op-acp` bridge**: a small Go command (`gateway/backend/cmd/op-acp`): stdio ACP towards the
  editor, the WebSocket endpoint towards the gateway; URL as argument, token from `OP_ACP_TOKEN`;
  no parsing beyond framing; documented for Zed and JetBrains "custom agent" settings.

### 8. Task runs

`POST /api/portal/agents/<slug>/tasks` (session or bearer with `agent_access`): body
`{prompt, repo?: {url, ref}, parent_token_id? (session only; a bearer is its own parent),
vault_entry_ids?}` → `201 {session_id, chat_id}`. The hub starts the session, sends the prompt, and
**ends the session when the turn ends** (`task_done`), or on a permission request with no
frontend attached after `task_permission_wait_seconds` (template, default 600) → `ended`. The chat
holds the transcript; `GET /api/portal/agents/sessions/<id>` returns state, end reason, stop
reason, usage summary.

### 9. Energy per session

- The agent reports CPU per **instance** (today instances carry no CPU): the sample's instance
  entries gain cumulative `cpu_nanos` and `memory_bytes`.
- `workload_container_energy` gains `instance_key` (empty for the container itself); the
  accumulator writes per-instance buckets; pricing unchanged. A session's energy is the sum of its
  instance key's buckets between start and end. Container energy totals include instances.

### 10. ServerAgent

Feature **`workload_agent`**, version **0.38.0**:
- accept `workload_type: agent` definitions (stdio, per-session instances keyed like per-user
  instances);
- a router operation to stop and remove one instance (`DELETE /c/<id>/u/<key>`, router token),
  answered after the instance is gone; an unknown instance is `404`;
- per-instance CPU and memory in the sample;
- otherwise reuse the stdio relay, instance env and log masking unchanged.
A gateway sees `agents.agent_unsupported` for a template on a server whose agent does not declare
the feature.

### 11. API summary (new)

- Templates: `GET|POST /api/portal/agents`, `GET|PATCH|DELETE /api/portal/agents/{id}`,
  `PUT /api/portal/agents/{id}/resource-groups`.
- Sessions: `GET /api/portal/agents/sessions` (own; admins: all, metadata only),
  `GET /api/portal/agents/sessions/{id}`, `POST .../{id}/stop`; the chat run endpoints carry
  prompts, cancel and permission answers for agent chats (`POST /api/portal/chats/{id}/runs` with
  the prompt; `POST /api/portal/chats/{id}/approvals` with `{decisions:[{call_id, option_id}]}`).
- Tasks: `POST /api/portal/agents/{slug}/tasks`.
- Vault: `GET|POST /api/portal/me/vault`, `GET|PATCH|DELETE /api/portal/me/vault/{id}`,
  `PUT /api/portal/me/vault/{id}/agents`, `GET /api/portal/me/vault/{id}/log`; shared:
  `/api/portal/vault/...` (system scope).
- Agent-facing (run token): `/vault/v1/entries/{name}`, `/git/{host}/{path…}`,
  `/broker/{name}/{path…}`.
- External: `GET /acp/{slug}` (WebSocket).
- Token DTOs: `agent_access`, `agent_template_ids`, `vault_entry_ids`.

### 12. Docs and records

- New cross-cutting chapter `docs/architecture/cross-cutting/agent-workloads.md` (hub, sessions,
  run tokens, vault, brokers, external ACP, task runs, energy).
- ADRs 174–177: the backend as ACP client and session hub; run tokens; the vault with brokered
  default and explicit release; per-session instances and energy.
- Updates: workload-containers (workload type `agent`), mcp-gateway (run tokens on `/mcp`),
  security-auth-rbac (run tokens, `agent_access`, vault rights), telemetry (`agent_session_id`,
  `session_source = agent`, per-instance energy), data-model, api-surface, openapi, config-env,
  agent-runtime-manager (feature list, 0.38.0), nginx locations for `/acp`, `/git`, `/broker`,
  risks (egress unrestricted; released secrets).

## Left to the builder

- Package layout inside the backend (beyond `internal/acphub` and `cmd/op-acp`), Go ACP types
  (hand-written structs for the subset used, or an SDK if a maintained Go SDK fits the archtest
  allow list).
- Exact error code strings not named here, following the repo's `<area>.<reason>` style.
- Exact UI layout of the agent tool block, plan checklist and status bar within the existing chat
  components.
- How the chat run registry and the hub share code (the hub may reuse checkpoints and SSE
  scaffolding or wrap them).
- The reference image's base image and the codex-acp version to pin.
- Migration split (one or several, starting at 154).
