# Agent Workloads: the ACP Session Hub, Run Tokens and the Credential Vault

An **agent workload** is an AI agent (first the Codex CLI) that runs in a container on a workload server,
is started, watched and steered from the portal chat or from an external ACP client, and reaches models,
MCP servers and private resources only through the gateway. This chapter describes the whole path: the
module and its rights, the agent template, the session hub that speaks the Agent Client Protocol (ACP) to
the container, the portal chat, the per-session run token, the credential vault with its git and HTTP
brokers, the external `/acp` endpoint and the `op-acp` bridge, task runs, and the accounting of a session.

Decision records:
[ADR-175](../09-architecture-decisions.md#adr-175--the-gateway-backend-is-the-acp-client-and-a-session-hub-for-portal-and-external-frontends)
(the backend as ACP client and session hub),
[ADR-176](../09-architecture-decisions.md#adr-176--agents-use-the-gateway-under-per-session-run-tokens-bound-to-a-parent-token-and-the-workload-servers-address)
(run tokens with address binding),
[ADR-177](../09-architecture-decisions.md#adr-177--the-vault-is-brokered-by-default-and-releases-a-credential-only-where-its-owner-allows-it)
(the vault: brokered by default, explicit release) and
[ADR-178](../09-architecture-decisions.md#adr-178--every-session-gets-its-own-instance-instance-stop-is-a-router-operation-and-energy-is-kept-per-instance)
(per-session instances, instance stop and per-instance energy; amended by
[ADR-190](../09-architecture-decisions.md#adr-190--agent-sessions-survive-a-serveragent-restart-through-a-state-area-and-session-load),
sessions surviving a ServerAgent restart, and by
[ADR-204](../09-architecture-decisions.md#adr-204--an-ended-agent-session-resumes-by-handing-its-state-area-to-the-next-session),
an ended portal chat resuming through a hand-over of the state area). The files an agent works on are
[File Areas §16 and §17](file-areas.md#16-agent-working-copies), under
[ADR-186](../09-architecture-decisions.md#adr-186--the-mount-policy-allows-one-bind-mount-a-directory-the-serveragent-created-itself)
(the one bind mount) and
[ADR-187](../09-architecture-decisions.md#adr-187--agent-working-copies-sync-in-four-modes-and-auto-picks-the-path-by-round-trip-time)
(sync modes). The container side is
[Workload Containers](workload-containers.md), the tool side [MCP Gateway](mcp-gateway.md), the
identities [Security, Authentication & Authorization](security-auth-rbac.md).

## 1. Intent

- **Start, watch and steer an agent from the portal chat**, through a general protocol (ACP) rather than a
  vendor protocol. The browser never speaks ACP and never reaches the container; the gateway backend is
  the only ACP client.
- **The same sessions from outside.** An editor or a script reaches a session through `/acp/<slug>`; the
  portal chat and any number of external clients are frontends of one session.
- **Agents use the gateway like any other client.** Models, MCP servers and brokers are reached under a
  per-run token that inherits live from a parent API token, so routing, RBAC, limits, usage and energy
  apply unchanged. There is no second limit system.
- **Private resources without handing out credentials.** A git repository (or any HTTP API) is reached
  through a broker that adds the credential on the gateway; a credential reaches the agent only where its
  owner explicitly released it.
- **Everything is accounted to the session.** Usage rows, MCP calls and vault accesses carry the session,
  and the session's instance carries its own energy.

Anti-goals, each pinned by tests: an external client reaching a session that is neither its user's nor its
token's; a vault value in a log, a usage row, a chat document, an API response (except the explicit release
endpoint) or in plaintext in the database; the gateway executing a client-supplied MCP `command` in the
container or the agent reading files on a client's machine (the hub advertises no `fs` and no `terminal`
capability); a run token that works on the portal API, on `/acp` or on a container URL.

## 2. The module, the rights and the switches

| Setting | Where | Default | Effect |
|---|---|---|---|
| `agents_enabled` | system setting | **off** | The module switch. Effective only while `workload_enabled` is on too (`readAgentsModule` reads both from one snapshot; an unreadable switch counts as off). Off: every portal agent and vault route answers `409 agents.module_disabled`, `/acp` answers the same, run tokens stop resolving, live sessions end |
| `user_agents_allowed` | per workload server (`ai_servers.user_agents_allowed`) | **off** | The server's opt-in for **personal** agent templates. Set with `PUT /api/portal/servers/{id}/user-agents` `{"allowed":bool}` by the workload right on the server; needs only the workload module |
| `can_create_own_agents` | user right on `user_group_managers` | **off** | Lets a user create personal templates on a server with `user_agents_allowed`. Granted through a group like the workload right, but with no implicit holder: owners, admins and system admins get nothing from their role |
| `agent_access` | per API token | `none` | `none`, `all` or `selected` (with `agent_template_ids`); also `vault_entry_ids` for the entries sessions started with the token may use. Narrows every bearer principal ([Security §17](security-auth-rbac.md#17-agent-run-tokens-and-the-agent-access-setting)) |

**Module off.** The portal answers `409 agents.module_disabled` at once (the switch is a 5 s cached read that
every settings write invalidates). Run tokens stop resolving within that cache. Live sessions end at the
next parent check (the sweep runs every 60 s), reason `module_disabled`.

**Who manages what.** Operator templates are managed with the existing workload right on the template's
server (owners, admins with the right, system scope); the portal probe says whether the caller can
(`can_manage_agent_templates`). Personal templates are visible and usable by their creator only and stay
subject to the server's local image allow list. Shared vault entries need system scope; personal entries
belong to their owner.

**The probe.** `GET /api/portal/agents/enabled` (any `gateway:use` caller, answers while the module is off)
returns `enabled`, `can_create_own_agents` and `can_manage_agent_templates`; the last is independent of the
MCP module. `GET /api/portal/me/agent-servers` lists the workload servers with `user_agents_allowed` a
personal template can be created on (empty without the right).

Personal templates stop being usable when either the right or the server's opt-in is withdrawn; they stay
and can be deleted.

## 3. Agent templates

An agent template is a container definition of `workload_type` **`agent`** plus a settings row
(`agent_templates`, like `mcp_servers` for MCP). The definition is always `on_demand`, has no port and is
reached only through the stdio relay; `container.agent_mode_invalid` (400) refuses any other mode or a port.
A definition of type `agent` is provisioned through its template, never linked into a resource group
directly (`container.agent_not_linkable`, 400).

| Field | Rule |
|---|---|
| `id` | `agt_` + 32 lowercase hex |
| `slug` | 2 to 63 of `[a-z0-9-]`, unique (`agents.slug_invalid`, `409 agents.slug_taken`); it names `/acp/<slug>` and `POST /api/portal/agents/{slug}/tasks`. The slug **`sessions`** is reserved (it is the session API's path segment) |
| `name`, `description` | free text, at most 120 and 2000 bytes (`agents.field_invalid`) |
| `container_id` | unique, cascades with the definition |
| `owner_user_id` | null for an operator template; the creator for a personal one |
| `repo_url`, `repo_ref` | optional default repository (HTTPS, no port, credentials, query or fragment: `agents.repo_url_invalid`; the git broker is host-only, so a port is refused rather than dropped) and ref (no whitespace, not beginning with `-`: `agents.field_invalid`) |
| `repo_user_editable` | default **true**: the user may name another repository at start |
| `repo_hosts` | at most 50 exact host names a user-named repository may use; empty means only the host of `repo_url` (`agents.repo_hosts_invalid`) |
| `max_sessions` | concurrent sessions, 1 to 200, default **10** (`agents.max_sessions_invalid`) |
| `idle_timeout_seconds` | default **1800**, 1 to 7 days |
| `max_session_seconds` | default **86400**, 60 s to 30 days |
| `approval` | `agent` (default) passes the agent's permission requests and the gateway's MCP approvals to the user; `auto_reject` refuses both without asking (`agents.approval_invalid`) |
| `bind_run_token_address` | default **true** ([§6.3](#63-address-binding)) |
| `approval_wait_seconds` | default **3300**, 60 to 3500 ([§7](#7-mcp-approval-under-a-run-token)) |
| `task_permission_wait_seconds` | default **600**, 1 to 86400 |
| `initial_mode` | default `agent`, passed as `INITIAL_AGENT_MODE` |
| `default_model` | optional gateway model name applied as the session config option `model`, only if the agent's `model` option lists it ([§4.1](#41-start)); validated for length only |
| `catalog_allow_http` | default **false**; with it the image's catalog step may fetch the model list over plain `http` from a non-loopback gateway URL ([§3.1](#31-the-reference-image)). Set at create or edit; an update that omits the key keeps the stored value, a create that omits it means false. It reaches the container as `OP_CATALOG_ALLOW_HTTP=1`, only when on |
| `sync_mode` | how the session's file areas sync ([File Areas §16](file-areas.md#16-agent-working-copies)): `auto` (default), `live`, `interval` or `start_end` |
| `sync_interval_seconds` | the `interval` mode's period, 5 to 86400, default **30** |
| `workspace_uid`, `workspace_gid` | the owner of the working trees in the container, 0 to 2^31-1, default **1000** (0 is allowed) |
| `state_dir` | the absolute container path of the agent's own state (Codex: `/home/node/.codex`), empty (the default) for none; it turns on the hidden state area and survival ([§10.2](#102-the-state-area-and-surviving-a-serveragent-restart)); not `/`, not `/workspace`, `/proc`, `/sys` or `/dev` |

A bad sync setting (a mode that is not `auto`, `live`, `interval` or `start_end`, an interval outside 5 to 86400, a
negative uid or gid, a `state_dir` that is not an absolute clean path or lies in one of the refused places) is
`400 agents.sync_invalid`. A range violation of any timeout is `400 agents.timeout_invalid`; a personal template from a caller without
the right or on a server without the opt-in is `403 agents.own_not_allowed`; a personal template linked into a
resource group is `400 agents.personal_not_linkable`.

The template carries the container fields (server, image pinned by digest, args, env, memory, CPU, startup
timeout, registry credential, and the `isolation`, `container` or `vm`, with the `effective_isolation` in the
answer). On a server whose isolation policy is `vm only` every session runs in a VM, the personal templates'
included, whatever the template says; the portal then locks the choice to VM with a hint
([Workload Containers §14.1](workload-containers.md#141-the-isolation-setting-and-the-effective-isolation)).
A change of the effective isolation, by the template or by the server's policy, drops the definition's live
sessions like any other change that recreates its instances. `OP_*` env names are reserved for the gateway on an agent definition
(`container.env_invalid`). The definition's own idle timeout follows the template's, so the instance idle
clock that runs while no relay is open matches the session's.

**The image and its switches.** A template's image can be a catalog image
(`op-images.invalid/<name>@sha256:…`, [Workload Images](workload-images.md)); a new template created without
an image gets the latest `agent-codex` of the catalog, and `image_auto_update` (on by default for a template
on a catalog image, kept on update when omitted) moves it to newer versions automatically. The template's
`container` in the DTO carries `image_auto_update`, `image_update` (the "new version" hint), `image_move`
(the "move to the catalog image" offer) and `latest_applied_switch` (the switch a rollback reverses). A
switch confirmed by a person whose target is ready on the server applies at once and ends the live
sessions like any definition change (the preview counts them). Every switch the rollout loop applies
later (an automatic one, one that waited for its copy, a queued rollback) goes through the hub's **idle
gate** (`SwitchWhenIdle`): it applies only while no session is live on the definition, and otherwise waits
as `waiting_idle` and is tried again every minute, or applied by "switch now". The auto-rollback of a
failing auto switch applies at once when its image is on the server
([Workload Images §17.3](workload-images.md#173-who-waits-the-idle-rules-per-kind),
[§17.6](workload-images.md#176-auto-rollback)).

**Effective state.** A template shows the container's effective state; a server whose ServerAgent does not
declare `workload_agent` shows `agent_unsupported` with the reason `agents.agent_unsupported`. This is a
state, not an HTTP error: creating the template is not refused for it, starting a session is not possible.
Where that precheck leaves `unknown`, the template's `state` and `reason` take the agent's report for the container, so a healthy template reads `ready` (an idle agent definition is waiting for a session, unless an instance is `start_failed`, `crashed` or `backoff`, which then is the state, [Workload Containers §1.6](workload-containers.md#16-the-effective-state)); an offline agent, `agent_unsupported` and every other gateway-side state keep precedence. The manager views (the operator and personal template lists and details, and the create and update answers) also carry `instances_running`, the number of the template's active session instances (`WorkloadInstancesRunning`; present only while the state comes from the agent, `0` when none runs or nothing is reported, and omitted under a gateway-side state such as `agent_offline` or `agent_unsupported`, like for a container); the usable list (`GET /api/portal/agents?usable=1`, for users who may start) and a non-manager read omit it.

**Visibility.** An operator template is usable by a user provisioned into a resource group it is linked into
(`resource_group_agents`) or by a manager of its server. `GET /api/portal/agents?usable=1` lists what the
caller may start (the picker; neither image nor environment appear there); without `usable` it lists what the
caller manages. The portal warns before saving a change of the container definition that would restart or
drop live instances ([§12](#12-failure-behaviour)).

### 3.1 The reference image

`images/agent-codex/` ships the Codex reference agent: `node:24.24.0-slim` pinned by digest, git, and
`@agentclientprotocol/codex-acp` **2.16.1** (which pulls Codex **0.178.0**), running as the non-root `node`
user, started by `entrypoint.sh`. The build context is the repository root
(`docker build -f images/agent-codex/Dockerfile -t <tag> .`); `Dockerfile.dockerignore` is an allowlist that
admits only `gateway-connect/` and `images/agent-codex/`. A `golang:1.26` build stage, pinned by digest, builds
`op-codex-setup` from `gateway-connect/`, and `CODEX_PATH` points at the vendored Codex binary through a
symlink so codex-acp uses the same Codex the setup program talks to. The entrypoint clones `OP_GIT_URL` at `OP_GIT_REF` into `/workspace/repo` (shallow, depth 1 by default); an
existing `/workspace/repo` checkout (with `.git`) from an earlier process of the same instance is kept. It sends
`Authorization: Bearer $OP_RUN_TOKEN` only to the gateway's own URL (through git's environment config during the
clone, never argv), runs `op-codex-setup` ([the catalog step](#the-catalog-step)), then `exec`s codex-acp.

- **The header stays for the agent.** After the clone the same broker-scoped `http.<gateway>/.extraHeader` is
  stored in the repository's local config (written with the shell's `printf` builtin, not argv; a kept
  repository gets the current token in place of the old one). So the agent's own `git fetch`, `pull` and
  `push` reach the git broker, which is what makes `allow_push` usable with the reference image. The run token
  therefore also sits on the container's disk; it is session-bound, address-bound and already in the process
  environment.
- **Safe clone.** Every clone attempt goes into a fresh `mktemp -d` directory beside the target and is moved
  into place on success; only that temporary directory is ever deleted. A `/workspace/repo` that holds files
  but no `.git` (for example after the agent ran `rm -rf .git` and the instance restarted) is never cloned over
  or deleted: the start fails `clone_failed` with a stderr line.
- **Refs are never options.** The ref is bound to `--branch=` or follows `--end-of-options`, and the gateway
  refuses a ref beginning with `-` at template and start validation (`400 agents.field_invalid`).
- **An existing branch is kept.** In the shared repository ([§10.1](#101-area-working-copies)) the entrypoint
  enters an existing `OP_WORKTREE_DIR`. When that directory is missing but `refs/heads/$OP_BRANCH` exists (an
  ended session's branch outlives its worktree directory), it checks the branch out as it is
  (`git worktree add "$OP_WORKTREE_DIR" "$OP_BRANCH"`, no `-B`), so a resumed session finds its commits
  ([§4.9](#49-resume-after-an-end)); only a missing branch is created with `-B` from the resolved start point.

The relay carries stdout only. On a failed clone the entrypoint writes one JSON-RPC notification
`{"jsonrpc":"2.0","method":"_op/startup","params":{"phase":"clone","ok":false,"reason":"…"}}` (ACP reserves
`_`-prefixed methods for extensions; the reasons are fixed strings, never a value from the environment) and
exits non-zero; the hub ends the session `clone_failed` with that reason. On success it writes nothing to
stdout. Operators build and push the image and pin its digest in the local allow list. CI builds the image and
runs a live check against it ([Development and Quality](development-and-quality.md)). Its `resume` case
(`livecheck/resume.py`) runs a first container with a host directory as `CODEX_HOME`, one session and a prompt
carrying a marker, then a second, new container with only that directory and another run token: it must advertise
`loadSession`, load the first session's id, replay the marker, send the marker in the input of its next model
request, and carry only the second token.

#### The catalog step

With `OP_GATEWAY_URL` and `OP_RUN_TOKEN` set, the entrypoint runs `op-codex-setup` before codex-acp. It reads
the token's model list (`/v1/models`) and its features (image generation, web search) from the gateway, and
makes the agent offer exactly those models:

- It writes `$CODEX_HOME/op-gateway-models.json` (mode `0600`): the bundled Codex catalog narrowed to the
  gateway's models, plus a plain tool-mode entry for each local `/v1/models` row (the entry gateway-connect
  builds). Models Codex bundles and the gateway serves keep their code-mode entries.
- Through Codex's app-server (`config/read`, then `config/batchWrite` with `expectedVersion`) it sets
  `model_catalog_json`, a `[model_providers.custom-gateway]` table that always has `name = "op-ai-gateway"` (Codex
  rejects a provider table without a name), `http_headers.x-openai-actor-authorization = "op-ai-gateway"` only
  when image generation is granted, and `supports_standalone_web_search = true` only when web search is
  granted. A key set before and no longer granted is removed. Codex answers the `model_catalog_json` write with
  `okOverridden` because codex-acp passes the bootstrap `-c` flag; the program accepts that status only when
  it names its own bootstrap path.
- codex-acp supplies the rest of the `custom-gateway` definition (`base_url`, the bearer header) when it starts
  the app-server, and the keys merge. On a codex-acp or Codex bump, re-check that the provider is still named
  `custom-gateway` and that the keys still merge (the live check does).
- Local rows send a `web_search` tool when search is granted but no `image_gen`, as gateway-connect does;
  code-mode bundled models (for example `gpt-6.3-astra`) get `image_gen` and `web.run` when the keys are
  written.

The step never fails a start; its budget is 20 s. When nothing is installed (gateway down, a slow or empty
`/v1/models`), the warning on stderr ends "the agent starts with its previous model list": the last good catalog
in the state area, or Codex's bundled one. A failure to read the features alone installs the catalog and leaves
the provider keys as before. A `config.toml` failure after the catalog is on disk gets its own warning. The
token is read from the environment and never reaches argv, stdout or a file.

**The HTTP rule.** An `https` gateway URL is never downgraded; `http` is allowed on a loopback host; any other
`http` needs `OP_CATALOG_ALLOW_HTTP=1`, which comes from the template field `catalog_allow_http` (default
false). The `OP_` prefix is reserved, so a vault release cannot set it.

## 4. Sessions and the hub

The package `internal/acphub` owns every live session. A **session is a chat**: every session has a chat
document owned by the user, whether the portal, an external client or a task started it, so it appears in the
chat list with an agent badge. Each session runs one goroutine that owns all of its state; ACP handlers, API
calls and timers hand it closures, and it never waits on the agent connection.

**Session row** (`agent_sessions`): `id` (`ags_` + 32 hex), `chat_id`, `user_id`, `template_id`,
`parent_token_id`, `origin` (`portal`, `acp` or `task`), `repo_url`, `repo_ref`, `acp_session_id` (the agent's
own id), `instance_key`, `state`, `end_reason`, `created_at`, `started_at`, `ended_at`, `last_activity_at`,
`vault_entry_ids` (the selection at start, fixed for the session's life), and the resume fields
([§4.9](#49-resume-after-an-end)): `resumed_from` (the ended session this one continues, `''` for a fresh one),
`resume_mode` (`''`, `state`, `transcript`, `none` or `load_failed`), `worktree_key` (the worktree and branch the
session works in, `''` meaning its own id), `state_dir` (the template's `state_dir` at start) and `state_clean`
(the instance stop confirmed that the agent's state was saved).

**States:** `starting`, `ready`, `prompting`, `awaiting_permission`, `ended`, `failed` (a start that never
reached `ready`). **End reasons:** `user_stopped`, `idle`, `max_duration`, `instance_crashed`,
`clone_failed`, `agent_error`, `module_disabled`, `parent_locked`, `gateway_restart_unrecoverable`,
`instance_lost`, `document_full`, `task_done`, `member_removed` (the session's owner left a file project, was
removed from it, or the project was deleted) and `role_changed` (their role in the project changed, an heir of a
leaving owner included: the session's area keys were minted with the old access); the hub sweep re-checks both every 60 s. `instance_crashed` and `instance_lost` both mean the instance
is gone: `instance_lost` when the gateway dropped it (a definition change) or its ServerAgent was lost (a
restart, unless the session has a live state area, [§10.2](#102-the-state-area-and-surviving-a-serveragent-restart)), `instance_crashed` for anything else, see [§12](#12-failure-behaviour).

### 4.1 Start

A start (portal first run, `/acp` `session/new`, or a task) checks, in `PrepareAgentStart`: the module; that
the caller is a user (`400 agents.service_not_supported` for a service); the parent token (a portal session
names one of its own tokens, `400 portal.run_as_token_required` otherwise; a bearer is its own parent); the
template is usable by the user (`404 agents.not_found`); the parent covers it (`403 agents.access_none`:
not the caller's, inactive, no `gateway:use`, or `agent_access` does not cover the template); the repository
(`400 agents.repo_not_allowed`); the vault selection (`400 vault.entry_not_usable`,
`400 vault.name_ambiguous`); that sessions can be sealed at all (`409 agents.key_required`); and, in the hub,
`max_sessions` (`409 agents.max_sessions`). Before that count the hub **waits while an image switch of the
template's container is being applied** through the idle gate, so the session starts on the new instance; the
start's context ending meanwhile is its error. Then:

1. The run token is minted ([§6](#6-run-tokens)), the session row and the chat settings are written.
2. The stdio relay to the per-session instance opens with the instance environment: `OP_GATEWAY_URL`
   (the origin of `OP_AI_GATEWAY_PUBLIC_URL`, which must be set: the container reaches the gateway by its
   public URL; a path such as the portal's `/portal` is dropped, since the agent routes are served at the
   origin; this origin is `<public>` throughout this document),
   `OP_RUN_TOKEN`, `OP_SESSION_ID`, `OP_GIT_URL` (the git broker URL `<public>/git/<host>/<path>` of the
   repository) and `OP_GIT_REF` when the session has a repository, `INITIAL_AGENT_MODE`, `CODEX_CONFIG`
   (with MCP access, [§11](#11-codex-specifics)), `OP_WORKSPACE_DIR=/workspace` and, with a repository in a
   writable owner root, `OP_REPO_DIR`, `OP_WORKTREE_DIR` and `OP_BRANCH`
   ([§10.1](#101-area-working-copies)), and the released vault entries under their `release_env` names. The
   gateway-owned names win over a released entry's.
3. ACP `initialize` (protocol version 1; client capabilities: **no `fs`, no `terminal`**,
   `auth._meta.gateway: true`), then `authenticate` with method `gateway` and
   `_meta.gateway = {baseUrl: "<public>/v1", headers: {Authorization: "Bearer <run token>"}, providerName:
   "op-ai-gateway"}`, then `session/new` with `cwd: "/workspace/repo"` and one `mcpServers` entry
   `{type:"http", name:"gateway", url:"<public>/mcp", headers:[{name:"Authorization", value:"Bearer <run
   token>"}]}`, sent only if the agent advertises `mcpCapabilities.http` and the parent token's `mcp_access`
   is not `none`.
   A portal start that resumes an ended chat from the agent's state sends `session/load` with the previous
   thread instead, and may fall back to `session/new` ([§4.9](#49-resume-after-an-end)); the checks above run
   unchanged for it.
4. The agent's `sessionId` is stored as `acp_session_id` and the state becomes `ready`. The model is applied
   through `session/set_config_option` when the agent offers a `model` option. The start model (`settings.model`,
   below, or the chat's stored one) is sent only if the option lists it, flat or grouped; otherwise it is skipped
   with a Warn log `agents: start model not offered by the agent; skipped` (`template_id`, `session_id`,
   `model`) and the session starts on the agent's own default. A skipped start model does not fall back to the
   template's `default_model`: the agent's own default is the honest outcome when the user picked something the
   agent cannot serve, and a stored model the agent stopped offering no longer wedges the chat. A listed model
   the agent then refuses fails the start (`agent_error` with the agent's message). With no start model, the
   template's `default_model` is applied only if the option lists it; otherwise it is skipped with an Info log, so
   a default the catalog hides never fails a start. A start model is ignored, with an Info log, when the agent
   has no `model` option.

**The start model.** A portal first run and a `new_session` run accept `settings.model`. The check is in
`PrepareAgentStart`, before any container starts: a model the parent token does not reach is
`400 agents.model_not_allowed`. The agent's model list is the token's `/v1/models` rows of the OpenAI flavor
without `gpt-image-2` ([§5](#5-the-portal-chat)). An omitted model reuses the chat's stored one while the token
still reaches it; otherwise that start uses the agent default, with an Info log, and the stored value stays.
Task and ACP starts take no model.

A start that does not reach `ready` within 10 minutes fails; the end reason names why (`clone_failed`,
`agent_error`, `instance_crashed`).

### 4.2 Prompt, updates and fan-out

One turn at a time per session. A `session/prompt` from any frontend while the state is `prompting` is
refused: `409 portal.agent_session_busy` in the portal, JSON-RPC `-32000` with `data.reason` `busy` over ACP
(`not_ready` and `max_sessions` are the other two reasons). The prompt becomes a user message of the chat
document, marked with the frontend that sent it (`origin: "acp"` for an external client).

Every `session/update` from the agent is appended to the chat document (checkpointed every 3 s and at turn
end) and fanned out to every attached frontend: the portal's SSE stream and every external connection that
loaded the session, verbatim except for the `_meta` the hub strips. A frontend more than 256 events behind is
dropped; the portal reconnects.

The prompt itself is echoed to every other frontend as `user_message_chunk` updates, marked as an echo with the
frontend that sent it (`Event.Echo`, `Event.From`). External ACP clients show it as the user's message. Portal
streams drop it: every portal tab reloads the stored prompt, origin included, when the live turn starts, so the
echo would show the prompt twice, the copy wrongly badged "via ACP". A tab starts the live turn of a prompt sent
elsewhere (an editor, another tab, a task) at the session's `agent_state` `prompting`, so the prompt, the clock
and the waiting composer show before the agent's first update.

### 4.3 Permission requests

`session/request_permission` goes to every attached frontend and **the first answer wins**: the hub answers
the agent and tells the others the request is resolved, so their card disappears (the portal gets
`agent_permission_resolved`, an external client the ACP notification `$/cancel_request`; a late response is
ignored). Exactly one answer reaches the agent. A second answer in the portal is `409
chat.no_pending_approval`. With no frontend attached the request waits (state `awaiting_permission`, the
chat's `pending_approval` flag) until answered, cancelled, or the idle or max timer ends the session. With the
template's `approval: auto_reject` the hub answers `reject_once` itself.

Form **elicitations** (`elicitation/create`) are shown in the portal as a simple form and answered through
the same approvals route as `decisions[].response`. They are **not forwarded to external ACP clients**: ACP v1
has no stable elicitation capability, so only the portal answers them.

### 4.4 Cancel, config options and unsupported requests

`session/cancel` from any frontend is forwarded and pending permission requests are answered `cancelled`. The
agent's session config options (model, mode, reasoning effort, …) are kept in the session and shown in the
portal; `session/set_config_option` and `session/set_mode` from any frontend are forwarded, and the portal
sets an option with `POST /api/portal/agents/sessions/{id}/config` `{config_id, value}`
(`400 agents.config_option_invalid` when the agent refuses the option or value).

The hub does not support the agent's requests `fs/*`, `terminal/*` and non-form `elicitation/create`: it
answers `-32601` and keeps the session. An unknown method, a response to an unknown id and non-JSON lines
are dropped; **only a line over 16 MiB ends the session** (`agent_error`).

### 4.5 Stop and end

"Stop session" (portal), the idle timer, `max_session_seconds`, the parent token being disabled, expired or
deleted, or the module going off end a session: the hub cancels the turn, closes the relay, **stops the
instance** (`DELETE /c/<id>/u/<key>`, [§10](#10-the-serveragent)), revokes the run token, and sets `ended`
with the reason. The chat stays readable. A new prompt in an ended session's chat offers **a new session**
(the run body field `new_session`): a fresh instance, a divider in the chat, and, in the portal, the
conversation **resumed**: from the agent's own state when it can be handed over, else from the chat text
([§4.9](#49-resume-after-an-end)). The divider says which.

- **Idle** means no running turn, no attached frontend and no activity for `idle_timeout_seconds`. A running
  turn is never idle, even one long tool call with no update and no frontend (a task, a closed tab);
  `max_session_seconds` caps a runaway turn, and the idle clock restarts at the turn's end. **Max duration**
  counts from creation.
- **The parent check** runs in the 60 s sweep and at every prompt, with a context detached from the caller's
  and bounded to 10 s. A read that fails skips the tick; only a definite "not usable" ends the session
  `parent_locked`. The run token itself is refused on the very next request ([§6](#6-run-tokens)); the hub
  ends the session within one check.
- Stopping a session during an in-flight dial can leave a late instance to idle out; its run token is
  revoked.

`POST /api/portal/agents/sessions/{id}/stop` stops a session: the owner, a manager of the template, or a
system admin (force stop); anyone else gets `404 agents.session_not_found`. A plain API bearer (no admin
scope) stops only the sessions it is the parent of; another session of its user is `403
portal.principal_forbidden`. A session that has ended is `409 portal.agent_session_ended`.

### 4.6 Gateway restart

Sessions are persisted and the hub re-establishes every non-terminal one **eagerly** on start, with at most 4
at a time: it reopens the relay (the router restarts the process in the same container, so the file system
and the agent's stored thread survive and the entrypoint keeps the repository), runs `initialize` and
`authenticate` with the stored run token and the **same provider name**, then `session/load` (or
`session/resume`) with the stored `acp_session_id`. The relay dial retries with backoff (2 s doubling to 60 s,
since the ServerAgent stream may not have reconnected yet) until `min(idle_timeout_seconds, 10 min)`; then
the session ends `gateway_restart_unrecoverable`, as it does when the agent refuses the load.

A turn that was running at the restart is lost and marked in the chat with stop reason `interrupted`; the
session comes back `ready`. `allow_always` decisions for gateway MCP approvals live in memory per session
and are lost with the restart.

### 4.7 Chat document size

An agent chat is subject to `MaxChatContentBytes` (4 MiB). The hub compacts the oldest agent tool content
first: only the content of the **last 20** agent tool calls is kept, older content is cut to the marker
`[compacted]`; plan updates replace the previous plan. If the document still does not fit, the session ends
`document_full` and the chat offers a new session (`409 portal.agent_document_full` on a prompt). A
`session/load` replay is faithful for messages and recent tool calls and marked for older ones.

### 4.8 The end of a relay

When the relay to the agent process ends on its own, the hub decides why ([ADR-179](../09-architecture-decisions.md#adr-179--the-workload-routers-boot-id-classifies-a-lost-agent-relay)).
No prompt starts meanwhile: it is refused as not ready (`409 portal.agent_session_busy`, ACP `not_ready`).

**The boot id.** The workload router sets `X-OP-Agent-Boot-Id` (32 lowercase hex characters, drawn per
ServerAgent process) on every response it writes. The stdio dial records the id of its `101` as **the relay's boot
id**; an id that is missing or not 32 lowercase hex characters counts as none. The `last-stderr`
and `mask` probes return the id of the process that answered.

**With a boot id** (the `101` carried one, as every 0.39.0 ServerAgent's does), the hub probes
`GET /c/<id>/u/<key>/last-stderr` through the gateway's route to the ServerAgent, with a 2 s deadline per probe:

| Answer | Ending |
|---|---|
| Same boot id, `live: false` (the removed instance's retained tail), or a 404 | `instance_crashed`. The detail is the last non-empty line of the tail, trimmed and cut to 300 characters on a rune boundary; empty on a 404 |
| Same boot id, `live: true` (the instance still runs, or the router has not finished removing it) | The hub probes once more after 250 ms. `live: false` or a 404 then is `instance_crashed` with that answer's detail; another boot id is `instance_lost`. `live: true` again (or no answer) means the relay was lost and not the process: a `ready` session **recovers**, and the recovery's probes decide (a live instance is redialed, a removed one ends `instance_crashed` with its retained tail's line). A session that never reached `ready` ends `instance_crashed` with the re-probe's line (no answer: the first one's) |
| Another boot id | `instance_lost`: the ServerAgent restarted and its adoption removed the instance, unless the session has a live state area ([§10.2](#102-the-state-area-and-surviving-a-serveragent-restart)), which is re-dialled and resumed |
| No answer (connection refused, a timeout, `503 agent_offline` from the gateway's own route checks, no boot id, or a refusal other than 404 from the same boot id) | The session **recovers** |

Any answer with another boot id, a refusal included, is a restart.

The same boot id with the instance still live after the re-probe is not a crash. The ServerAgent itself closes
every relay while the instances keep running when an admin rotates the router token or the router listener is
rebound or stopped, and a short network drop that is over by the probe looks the same. Agent containers keep
their stdin open (`StdinOnce` false) and the router keeps an instance whose relay ended, so the process survives.
The cost of recovering instead: a real crash whose removal is slower than 250 ms ends only at the recovery's
first probe, about 2 s later, with its turn marked `interrupted`, and only if the removal has finished by then.
If the instance still reads as live at that probe, the recovery redials it: the redial either reaches the dying
process, whose relay then ends again and is classified anew, or, once the removal is done, starts a fresh process
that `session/load` resumes. In that case the crash line is lost and the session carries on.

**Recovery of a live session.** The session is reported and stored as `starting` (there is no separate wire
state: it is what a session shows after a gateway restart), the run token and the session slot are kept, and the
frontends stay attached. The turn in flight is lost with the relay: its pending requests are answered cancelled,
it is committed to the chat with stop reason `interrupted`, and every frontend gets its turn end (an ACP client
sees stop reason `cancelled`, since `interrupted` is not an ACP stop reason). The hub then waits with the
restart backoff (2 s doubling to 60 s) and probes again, for `min(idle_timeout_seconds, 10 min)` from the first EOF
(a relay that ends again during the reattach does not extend it):

- another boot id: `instance_lost`;
- the same boot id and the instance removed (`live: false` or a 404): `instance_crashed` with the tail's last
  line;
- the same boot id and the instance live: the relay is dialed again (a dial that reaches another boot id is
  `instance_lost`), then `initialize`, `authenticate` and `session/load` run as in [§4.6](#46-gateway-restart); a
  failed handshake or load ends `agent_error`; the session becomes `ready` and the idle clock keeps the time it
  had;
- no answer: another attempt. When the window passes the session ends `instance_lost` with the detail "the
  workload server did not come back".

A session that never reached `ready` has nothing to reload: an unreachable ServerAgent at a start-time EOF ends it
`instance_lost` ("the workload server became unreachable during the start"), and an instance still live after the
re-probe ends it `instance_crashed`. A stop, `max_session_seconds` or a gateway shutdown during recovery wins; a
shutdown leaves the session for the next process to recover.

Edges of the recovery:

- An instance that the ServerAgent stops while the relay is gone reads as `instance_crashed`, although nothing
  crashed: the instance's idle clock runs once the relay is gone (the template's idle timeout), and
  `max_instances` eviction picks relay-less instances first. An outage close to `idle_timeout_seconds` long, or
  one during instance pressure, therefore ends `instance_crashed` with the last stderr line, or with an empty
  detail once the retained tail expired (60 s). The ServerAgent does not tell an idle stop or an eviction from an
  exit in the tail.

**Without a boot id** (a ServerAgent before 0.39.0, or a relay whose `101` carried none) the old rule stays: after
2 s the hub asks whether the instance's ServerAgent has no stream connection or its newest one was opened after a
point 5 s before the EOF (`instance_lost`), else `instance_crashed`. For a crash it reads the tail for the detail
when the server declares `instance_last_stderr`, best effort with a 2 s deadline.

The other end paths keep their reasons (a stop, the idle timer, `max_session_seconds`, parent locked, module off,
the spec-change `instance_lost`).

### 4.9 Resume after an end

A new prompt in an ended portal agent chat continues the agent's conversation instead of starting an agent that
knows nothing while the chat shows the whole old conversation above it
([ADR-204](../09-architecture-decisions.md#adr-204--an-ended-agent-session-resumes-by-handing-its-state-area-to-the-next-session)).
Only the portal's `new_session` run on a chat bound to the caller's own session resumes; `/acp` `session/new` and
task runs start fresh, and `session/load` over `/acp` of an ended session is not offered.

**The plan.** `startAgentChatRun` runs `PrepareAgentStart` unchanged (a resume never gets a right the fresh start
would not have), then `PlanAgentResume` decides from the chat's bound session (the previous one), the new start
plan and the chat document:

| Mode | When |
|---|---|
| `state` | Every condition holds for the **resume source**: it has an `acp_session_id`; its stop was **clean** (`state_clean`, below); the new start uses the same template, the same repository URL and ref, and a vault selection that contains every entry of the source's (the thread may hold tool output from them; `PrepareAgentStart` still checks each one is usable); the current template's `state_dir` is set and equals the one stored on the source at its start; the files and storage modules are on and the template's workload server declares `area_sync`; and the source owns a live state area |
| `transcript` | Not `state`, and the chat holds at least one user or agent message with text |
| `none` | Neither (an empty chat) |

**The resume source** is the bound session when it ended `idle`, `max_duration` or `user_stopped`
(`AgentEndResumable`), or when it is a `failed` start of a state resume (`resume_mode` `state`, it never reached
`ready`): a resume that failed for a transient reason (a refused handshake, `area_leased` after its retries, a
gateway restart during its start) does not cost the memory. A failure where the instance exited on its own (a clone
failure, say: the ServerAgent drops the instance, and the gateway's stop then gets a `404`, `StopNotFound`) may read
as unclean, and the next prompt falls back to the chat text. The live state area is looked for at the source and,
for such a failed resume, at the session it resumed (it may have failed before the hand-over). Every other end
(`agent_error`, `instance_crashed`, `instance_lost`, `parent_locked`, …), a session whose load failed
(`load_failed`) and a fresh start's failure are no source and get the chat-text fallback. Token and model may change
between the two sessions; a change of template or repository rules out `state`.

**A clean stop.** `state_clean` is set at the end when the instance stop was answered `204` (the router answers
it only once the final push of the instance's working copies succeeded, [§10.1](#101-area-working-copies)), or
when a state resume never dialed its instance, so the state it was handed stayed untouched (a dial refused as
`area_leased` happens before the instance exists and does not count; a session recovered after a gateway restart
counts as dialed). A stop that was not confirmed, a `404`, a `503 final_push_failed` or keys revoked only at the
75-minute deadline leave it false: the storage may hold a state up to 30 s old whose SQLite and WAL files were
copied at different moments, so such a session resumes from the chat text. The plan does not wait for a later
confirmation.

**The working tree.** In every mode the new session inherits the previous session's effective worktree key
(`worktree_key`, or its id when empty) when both use the same repository URL and ref and the previous session
holds no area keys any more (no instance of it can still sync into the shared owner root, which has no lease);
otherwise it uses its own id. `OP_WORKTREE_DIR` is `<repo>/.worktrees/<key>` and `OP_BRANCH` `op/<key>`
([§10.1](#101-area-working-copies)), and the reference image checks an existing branch out as it is
([§3.1](#31-the-reference-image)), so even a transcript resume finds its working tree and commits.

**The hand-over.** The new row carries `resumed_from` (the session whose state area it takes over, else the
previous session), `resume_mode`, `worktree_key`, `state_dir` and, for `state`, the source's `acp_session_id`
**from the launch on**: a resume that fails before `ready` still names the thread, and a gateway restart during its
start recovers it through `session/load` like any session with an `acp_session_id` ([§4.6](#46-gateway-restart)).
When the instance's areas are built for a session in mode `state`, the gateway first moves the source's live state
area to the new session in one conditional store update (`ReassignLiveFileAreaOwner`: `owner_id` from the source
to the new session, where the owner kind is `session`, the scope `state` and the area live). It is idempotent: on
a retry the area is already the new session's; when nothing moved (the area vanished meanwhile) the session goes
on without state and the load falls back. Everything else is the existing machinery: the lease holder becomes
`<workload server id>/<new session id>`, the new session's area secret is minted (the source's were revoked with
its confirmed stop), and the sweep judges the area by the new session
([File Areas §17](file-areas.md#17-the-agent-state-area-and-surviving-a-serveragent-restart)). Two instances never
write one state area: the old holder released the lease after its final push, or the lease runs out within its
30 s TTL. A state resume's dial refused with `503 area_leased` is retried with the recovery backoff for up to
**45 s** (the TTL plus margin) before the start ends `agent_error` like any leased start.

**The load.** After `initialize` and `authenticate` a state resume sends `session/load` (or `session/resume`, as a
recovery picks) with the source's `acp_session_id`, `cwd` and the MCP servers. The replay is suppressed exactly
as in a recovery (config option updates are still taken): the chat already shows the history, so nothing of it is
written or fanned out. The start model follows as on a fresh start ([§4.1](#41-start)).

| Outcome | Result |
|---|---|
| The load succeeds | The session is `ready` on the loaded thread; `resume_mode` stays `state` |
| The agent refuses it (an error answer, no load capability, no id to load) | A Warn log `agents: resume load refused; resuming from the chat text` with the agent's message, then `session/new` on the same connection; `resume_mode` becomes `transcript` (`none` without chat text) before the fallback runs, so a fallback that fails too is no state source either. The start does not fail |
| The agent process or the relay ends during the load, or the load times out | `resume_mode` becomes `load_failed` and the session ends `agent_error` ("the agent could not load its earlier conversation"): a corrupt state can crash the agent, and a new session on the same state would likely crash again. No second instance is started within one start; the session is no resume source, so the next prompt resumes from the chat text in a fresh state area and the broken one goes to the sweep |

The outcome is stored on the row with `ready`. A resumed session is a normal session from then on: it idles,
stops, survives a ServerAgent restart through its state area
([§10.2](#102-the-state-area-and-surviving-a-serveragent-restart)) and can itself be resumed; `s1 → s2 → s3` is a
chain of hand-overs.

**The transcript.** For `transcript`, and for `state` as the fallback of a refused load, the plan renders the
chat's text (`AgentTranscript`): every user and agent message with non-empty text, oldest first, as `User:` and
`Agent:` paragraphs between an English framing sentence (the agent reads it, the user never sees it) and an end
line. Thoughts, tool calls, plans, error-only messages and dividers are left out; there is no LLM summary. The
block is capped at **32768 bytes**: messages are taken newest first until the next one would not fit, and the line
`(earlier messages omitted)` marks what was left out; a newest message that alone does not fit is cut at a rune
boundary and ends `[…]`. The block goes **to the agent only**, as one text block before the user's own blocks of
the first prompt: the chat document stores the user's message as typed, and the echo to other frontends carries
the user's blocks only. It is forgotten once the agent took a turn carrying it (a turn that succeeded or was
cancelled, or one that ended with an error or was interrupted after the agent sent an update for it); only a turn
the agent refused before any update keeps it for the next prompt, so the thread never holds it twice. Any outcome
other than `transcript` drops it at `ready`.

**The divider.** `BindAgentChat` writes the divider `{"agent_session_divider": "<new id>"}` when the chat
switches sessions, as before. Once the session is ready, the first-turn path (`agentFirstTurn`) sets
`"agent_resume"` (`state`, `transcript` or `none`) on that divider (`MarkAgentResume`) **before** it sends the
prompt, so no later write races the mark; a failed start leaves the divider as it is. The portal's texts are in
[§5](#5-the-portal-chat).

**How long kept state lives.** A state area stays as long as its chat keeps the session as its resume point: the
file-area sweep keeps it while the chat binds the session and the session is a resume source with an
`acp_session_id`, or while the chat binds a session that resumes it in mode `state` (the gap between binding and
the hand-over, and a resume that failed before it) ([File Areas §10](file-areas.md#10-deletion-and-purge)). A
deleted chat, a deleted session row (a deleted template, or a deleted parent token, whose deletion cascades to its
sessions) or a new session that did not take the area over (a template switch, a transcript resume) releases it
to the sweep, and the 7-day purge follows. There is no template setting for this: kept state counts against the
user's area quota for as long as the chat exists, and there is no chat archiving yet.

**Limits** ([Risks §11.1](../11-risks-and-technical-debt.md#111-operational-risks)):

- The area-sync path of a resume (the interval sync and final push of `CODEX_HOME`, then the pull into a new
  instance) has **not run on real hardware**. Unit tests cover every layer, and the image's live check resumes a
  thread in a new container with only the same `CODEX_HOME` (a bind mount, not an area) and a new run token
  ([§3.1](#31-the-reference-image)).
- **Deleting the parent token deletes the memory.** `agent_sessions.parent_token_id` cascades (a property of run
  tokens, unchanged): the source's row goes, the sweep then takes its state area, and the chat resumes from the
  text only.
- **The transcript lives in gateway memory.** A gateway restart before the agent took the first prompt of a
  transcript resume loses it; a recovered session carries on without the earlier conversation.
- **A crash after a refused load** but before the row was rewritten recovers the row still in mode `state`, so the
  recovery tries the load once more; its refusal then ends the session as any refused recovery load does
  ([§4.6](#46-gateway-restart)).
- **A state-resume start that a gateway restart recovers** ends `ready` without sending the prompt that started it
  or marking the divider: both belong to the first-turn path of the gateway that went away.

## 5. The portal chat

An agent chat is a chat whose settings carry `agent_template_id`. The model selector gains an "Agents" tab
listing the usable templates; the first run picks the repository (prefilled from the template, editable when
`repo_user_editable`), the parent token (required), the model (a select after the token, "Agent default" sends
no model; a `server_override` token offers only that) and the vault entries (preselected from the parent's
`vault_entry_ids`). The select's list comes from `GET /api/portal/models?agent=1` with the `X-OP-Run-As-Token`
header: the token's agent models ([§4.1](#41-start)). Only `agent=1` selects this list (`agent=true` returns
the normal one), and without the header the answer is `400 portal.models_agent_requires_run_as`. `agent_session_id` and a bound `agent_template_id` are **server-owned**: a chat `PUT` while
the session is `prompting` answers `409 portal.chat_run_active`.

| Route | Purpose |
|---|---|
| `POST /api/portal/chats/{id}/runs` | The first run starts the session, later runs prompt it; body field `new_session` starts a new one after the old ended. `201 {run_id, chat_id, status, kind:"agent"}`. A turn in flight is `409 portal.agent_session_busy`, an ended session `409 portal.agent_session_ended` |
| `GET /api/portal/chats/{id}/runs/{runId}/events` | The run's SSE stream: a `snapshot` (state, config options, pending requests, the live turn), then `agent_update`, `agent_permission`, `agent_elicitation`, `agent_permission_resolved` and `agent_state`, and `done` with the stop reason |
| `GET /api/portal/chats/{id}/events` | Attaches to the chat's **live session even without a portal run** (a task run, an ACP session, another tab). Same events; a turn's end is `agent_turn_end` and the stream goes on, `done` comes when the session ends. While open, a frontend is attached, so a task's permission request waits for an answer |
| `POST /api/portal/chats/{id}/runs/{runId}/cancel` | Cancels the turn (ACP `session/cancel`); the session, its instance and working tree stay. Only a portal run can be cancelled: a turn a task or an editor prompted has no run (`404 portal.chat_run_not_found`) |
| `POST /api/portal/chats/{id}/approvals` | Answers pending requests: `decisions[{call_id, option_id}]` or, for a form elicitation, `decisions[].response` (`{action, content}`) |

Every agent operation on a chat goes through one check: the session must belong to the caller and be bound to
exactly this chat, so a chat document can never point an operation at another session. The chat renders the
agent's text as Markdown (the normal chat's renderer, no raw HTML; user messages stay plain text), thoughts
(collapsed), tool calls as agent tool blocks (title, kind, status, content, locations;
diffs as unified diffs), the plan as an in-place checklist, permission cards under the tool block they concern
(allow once, allow always, reject once, reject always), and the stop reason of each turn. The status bar shows
state, elapsed time, repository and ref, the config option selectors, "Stop turn" while a turn runs and
"Stop session". "Stop turn" cancels through the run id the tab's own start returned or, for a turn another tab
started, the active runs list; a turn without a portal run gets a notice that only stopping the session ends
it.

**An ended session.** The ended banner names the end reason and says that a new session continues the
conversation; its button "Start a new session" opens the composer, whose prompt is sent with `new_session`
([§4.9](#49-resume-after-an-end)). The divider between two sessions reads after its `agent_resume` mark:
"New session · resumed with its memory" (`state`), "New session · resumed from the chat text, without its own
memory" (`transcript`) or "New session · started without memory" (`none`); a divider without the mark (an older
chat, a start in flight, a failed start) keeps the plain "New session". German and English are kept together in `i18n.ts`.

## 6. Run tokens

### 6.1 Format and storage

A run token is `opagt_` + 43 base64url characters (32 random bytes). The SHA-256 hash is the lookup key in
`agent_run_tokens(token_hash, session_id, parent_token_id, token_sealed, created_at, expires_at, revoked)`.
The token is also kept **sealed** (`enc:`, `capture.SealSecret`) because the hub must present it again to a
restarted agent process after a gateway restart; exactly one token per session. A disk store without
`OP_AI_GATEWAY_CAPTURE_ENCRYPTION_KEY` refuses agent sessions (`409 agents.key_required`). The token is valid
until the session ends (revoked then) and at most `max_session_seconds` + 5 minutes.

### 6.2 Resolution and reach

A bearer with the prefix `opagt_` resolves to the **parent** token, read live, plus a run context (session,
template, workload server, address binding). Every refusal (wrong shape, unknown hash, revoked, expired,
ended session, parent disabled, expired, deleted or changed owner, `agent_access` no longer covering the
template, the module off, the address) is an unknown bearer: `401 auth.invalid_token`. Nothing is cached.

A run token is valid on exactly five path prefixes: **`/v1/`, `/mcp`, `/vault/v1/`, `/git/`, `/broker/`**. The
`/openai/` and `/anthropic/` twins do not accept it, and it never works on `/acp/`, `/api/portal/*` or
`/containers/*`. The path is cleaned first, so no spelling of a forbidden route reaches an allowed prefix, and
the path gate comes before any read, so a run token on a forbidden route costs what an unknown bearer costs.

**Limits and attribution.** The run token acts as its parent: the parent's principal limits apply jointly with
every other use of that principal (no new limiter), and the per-session caps are `max_session_seconds` and
`max_sessions`. A request under a run token is recorded with `agent_session_id`, the session id as its
session id and `session_source = "agent"`; a session id the client sent is replaced.

### 6.3 Address binding

With the template's `bind_run_token_address` on (default), a run token is accepted only when the request's
client address is one of the addresses the workload server's ServerAgent connects from (its current stream
connection and any seen in the last 10 minutes). The client address is resolved the way the access log
resolves it (trusted proxy hops, `OP_AI_GATEWAY_TRUSTED_PROXY_HOPS`). A mismatch is an unknown bearer; the
gateway logs a throttled warning (`reason=run_token_address_mismatch`, session id and path, never the token),
at most one per session per minute. This is **defense in depth on top of the secret token**: it assumes the
backend is reachable only through the trusted proxy chain, since a private host that reaches the backend port
directly can forge `X-Forwarded-For`. It **fails closed after a gateway restart** until the ServerAgent
stream reconnects (the address set is in memory). The switch exists for setups whose containers leave through
another address than their ServerAgent (NAT, separate egress); the portal warns when it is off.

A session that runs **in a VM** leaves through the VM's passt, as a connection of the host, so its address is
the host's as for a container. The guest has **IPv4 only**
([Workload Containers §14.7](workload-containers.md#147-networking)): when the ServerAgent reaches the gateway
over IPv6 but the VM's requests arrive over IPv4, their address is not in the set and the run token is refused;
let the ServerAgent connect over IPv4 too, or turn the binding off for that template.

## 7. MCP approval under a run token

The portal chat enforces a server's `approval: required` in its own tool loop; an agent calls `/mcp`
directly, so the gateway enforces it there. A `tools/call` under a run token to a server whose effective
approval is `required` **waits**: `/mcp` asks the hub, which raises a *gateway permission request* in the
session, shown and answered exactly like the agent's own (portal card, `session/request_permission` to every
attached external frontend, first answer wins). Options: allow once, allow always (this server and tool, for
the rest of the session, in memory; a call that saves into the file area is remembered apart from the tool's
plain calls, [MCP Gateway](mcp-gateway.md#server-instances-and-who-manages-them)), reject once. The card shows the tool arguments up to 16 KiB (over that
`{"arguments_omitted":true}`).

| Outcome | MCP tool error |
|---|---|
| rejected, or template `approval: auto_reject`, or a task run with no frontend after `task_permission_wait_seconds` | `denied_by_user` |
| turn cancelled, session ended, caller gone | `canceled` |
| no decision within `approval_wait_seconds` | `approval_timeout` ("no decision in time; ask again") |

Servers with `approval: auto` and every call outside an agent session are unchanged. A waiting approval holds
the agent's `tools/call` open, and Codex gives up on a tool after `tool_timeout_sec` (default 60 s), so the
gateway raises that timeout to **3600 s** for the `gateway` server ([§11](#11-codex-specifics)) and answers
**before** the agent would give up: `approval_wait_seconds` (default 3300, at most 3500) stays below it. The
`/mcp` response is held open with no write deadline while it waits; if the agent drops the request anyway, the
gateway withdraws the card (resolved notice in every frontend). The `/mcp` handler re-checks the run token while
it waits, so a locked parent also cancels the wait.

## 8. The credential vault

### 8.1 Entries

`vault_entries`: `id` (`vlt_` + 32 hex), `owner_user_id` (null = shared), `name`, `kind`, `value` (sealed,
write-only, never read back; at most 16 KiB, `vault.value_too_large`, `vault.value_required`), `version`,
kind-specific settings, `release_allowed` (default false), `release_env`, timestamps. A disk store without the
capture key refuses entries (`409 vault.key_required`).

- **Who writes.** Every write (create, update, delete, the template grants and, for shared entries, the
  resource-group links) needs a portal session or an admin-scope bearer, the rule that gates widening a
  token's `agent_access`; a plain `gateway:use` bearer may only read (`403 portal.principal_forbidden`).
  Otherwise such a bearer, the editor token handed to `op-acp` for one, could turn release on for its owner's
  entry, grant it, open a session and read the value back, which defeats brokered-by-default.

- **Names** match `[a-z][a-z0-9_-]{0,63}` (`vault.name_invalid`) and are unique per owner (`409
  vault.name_taken`). A personal entry **wins over a shared one with the same name**, in release, in the
  environment and in the brokers; the name resolution runs **before** the grant filter, and a token selection
  holding two entries with the same name is refused (`400 vault.name_ambiguous`).
- **Kinds:** `git` (an HTTPS credential for a bare `host` and an optional `path_prefix` `owner/` or
  `owner/repo`; `username` default `x-access-token`; `allow_push` default false; `allow_private_address`),
  `http` (`base_url` HTTPS, `header_name` default `Authorization`, `header_prefix` default `Bearer `,
  `allow_private_address`) and `secret` (an opaque value usable only by release, so `release_allowed` is
  required: `vault.release_required`). An unknown kind is `vault.kind_invalid`, a bad host `vault.host_invalid`,
  a bad URL `vault.base_url_invalid`, a bad username or header `vault.field_invalid`.
- **`release_env`** matches `^[A-Z][A-Z0-9_]{0,63}$`, is not in the `OP_` namespace and not one of the names
  that change how the agent starts (`PATH`, `HOME`, `USER`, `SHELL`, `PWD`, `TMPDIR`, `LD_PRELOAD`,
  `LD_LIBRARY_PATH`, `INITIAL_AGENT_MODE`, `CODEX_CONFIG`, `GIT_CONFIG_GLOBAL`, `GIT_CONFIG_SYSTEM`,
  `GIT_CONFIG_COUNT`): `vault.release_env_invalid`.
- **Private addresses.** Write-time checks catch private IP literals and local names (`localhost`, a
  dotless name, `.local`, `.internal`, `.lan`, `.home.arpa`, `.intranet`); only a system admin may set
  `allow_private_address` or a private target (`403 vault.private_address_admin_only`). Names that resolve to
  a private address are refused at dial time by the brokers (`safefetch`) unless the entry has
  `allow_private_address`.

Shared entries are linked into resource groups (`resource_group_vault_entries`) and managed with system scope;
the shared routes are module-gated like the personal ones.

### 8.2 Grants and the session's set

An entry's owner grants it to agent templates (`vault_entry_agents`); shared entries are granted by admins. A
session gets the entries **selected at start** (the portal picker or, for `/acp` and task runs, the parent
token's `vault_entry_ids`) ∩ the entries granted to the session's template ∩ the entries the user may use
right now (own personal entry, or a shared entry provisioned through one of the user's resource groups). The
selection is stored on the session and fixed for its life.

### 8.3 Brokered use

Brokering needs no `release_allowed`. Both brokers authenticate a **run token only** (a portal session, an
ordinary API token, an unknown run token and no credential are the same `401 auth.invalid_token`), take their
entries only from the session's set, never follow a redirect, strip the caller's `Authorization`, cookies,
`Proxy-Authorization` and `X-OP-*` headers and the upstream's `Set-Cookie` and `X-OP-*`, stream bodies in both
directions with no deadline of their own, and refuse non-public addresses unless the entry allows them.

- **Git broker** `GET|POST <public>/git/<host>/<path>`: the host is a bare host name (port 443 only); the
  request must be git smart HTTP (`GET info/refs?service=git-upload-pack|git-receive-pack`, `POST
  git-upload-pack`, `POST git-receive-pack`), anything else is `404 broker.not_found`. The session's `git`
  entry with that host and the **longest** path-prefix match at a segment boundary supplies
  `Authorization: Basic base64(username:token)`. `git-receive-pack` needs `allow_push`
  (`403 broker.push_not_allowed`). A host with no matching entry is relayed **without** a credential (public
  repositories) only if it is the template repository's host or in `repo_hosts`; anything else is `404`.
- **HTTP broker** `ANY <public>/broker/<entry-name>/<path>`: forwards to `base_url` + path with the entry's
  header and prefix. A path with an empty segment (a trailing slash included), `.`, `..`, a backslash, an
  encoded slash, a control character or a malformed escape is `400 broker.bad_path`; only the root path
  `/broker/<name>/` is accepted with its trailing slash. An unknown entry, another kind, or an entry the
  session may not use is `404 broker.not_found`.
- **Size.** `OP_AI_GATEWAY_BROKER_MAX_BYTES` (default 2 GiB) caps one request body and one response body:
  `413 broker.too_large`. A transport failure upstream is `502 broker.upstream_error` (the message never
  names the target); any other failure `500 broker.request_failed`.

### 8.4 Release

Only an entry with `release_allowed` (set by its owner; the portal warns that a released value can leave the
container) can be released, in two forms:

- **At start:** entries with a `release_env` are added to the instance environment under that name. Two
  entries naming the same variable: the first by name wins.
- **On demand:** `GET <public>/vault/v1/entries/<name>` with the run token returns `{name, kind, value,
  version}` with `Cache-Control: no-store`. Unknown, not selected, not granted, no longer usable and not
  released are **one** answer, `404 vault.not_found`, with no log row, running the same reads in the same
  order so the cases cannot be told apart by timing. After a positive decision and **before the value is
  returned**, the gateway adds it to the log masker of the session's instance
  ([Workload Containers §12](workload-containers.md#12-workload-type-agent)), so output the process writes
  afterwards shows `${secret:vault:<name>}` in its place. The push has a 5 s deadline. It is made only when the
  session is `ready`, `prompting` or `awaiting_permission` (the instance is live, a paused turn included) and the
  server's agent declares `instance_mask`; every failure except "the agent lacks `instance_mask`" (a router 404,
  an unreachable router, a full masker, a deadline, a session in another state) refuses the release as
  **`503 vault.mask_failed`** with no value, and appends an access row with outcome `mask_failed` and no bytes. A
  successful release appends `ok`. Without `instance_mask` the release proceeds unmasked, but only from a `ready`,
  `prompting` or `awaiting_permission` session: the state check runs first, so a session in any other state is
  refused with `503 vault.mask_failed` on such a ServerAgent too. A value shorter than 8 bytes is released but
  cannot be masked.

### 8.5 The access log

`vault_access_log` has no foreign keys, so the record outlives a deleted entry or session; the entry name is
copied into each row; it never holds a value. A row carries the entry, the session (`agent_session_id`), the
user, the kind (`git_fetch`, `git_push`, `http`, `release_env`, `release_on_demand`), the outcome (`ok`,
`refused`, `upstream_error`, `mask_failed`) and the bytes. **Access rows are written per entry:** a
credential-less relay and a refusal that happens before an entry was picked have no row. A failed release log
refuses the whole release: nothing leaves unrecorded. The owner reads an entry's log with `GET …/{id}/log?limit=`
(default 100, at most 500).

**Masking.** The log masking the ServerAgent applies covers the instance environment (values released at start)
and, since 0.39.0, every value pushed before an on-demand release. Edges that remain (values under 8 bytes, a
value split across the swap, output written before the release, a ServerAgent before 0.39.0) are listed in
[Risks and Technical Debt](../11-risks-and-technical-debt.md).

## 9. External ACP

`GET <public>/acp/<slug>` with `Upgrade: websocket` (the ACP remote transport, WebSocket profile; one JSON-RPC
message per text frame, 16 MiB limit). The bearer is a **user** API token with `gateway:use` and `agent_access`
covering the template. Order of answers: `405`, `503 agents.hub_unavailable`, `401 auth.invalid_token` (no
bearer, a run token, an OAuth access token, an unknown token, a service token), `403 auth.insufficient_scope`,
`409 agents.module_disabled`, `404 agents.not_found` (unknown slug, or a template the user cannot use),
`403 agents.access_none` (the token's `agent_access` does not cover it), then the upgrade. The connection
re-resolves its token and template every 60 s; a refusal closes the socket with 1008 and the reason
(`token_revoked`, `module_disabled`, `access_none`, `agent_not_found`, `agent_changed`).

The gateway is the ACP **agent** towards the client:

- `initialize`: protocol version 1; `loadSession: true`; `sessionCapabilities` `list`, `resume` and `close`;
  no `mcpCapabilities`; `authMethods: []`. The prompt capabilities are the template's agent's own, **cached
  per template from its last `initialize`**; until one has happened they are text-only.
- `session/new` starts a session (parent = the connecting token, origin `acp`). `cwd` and the client's
  `mcpServers` are dropped (the gateway's `/mcp` is used). The repository comes from
  `_meta["op-ai-gateway"].repo` `{url, ref}` when the template allows it, else the template's.
- `session/list`: the sessions of this template **whose parent token is the connecting token** (portal sessions
  started with that parent included), at most **100**.
- `session/load` and `session/resume` attach to such a session; `load` replays the chat document as
  `session/update` notifications. `session/prompt`, `session/cancel`, `session/set_config_option` and
  `session/set_mode` are forwarded. `session/close` detaches this connection; the session keeps running.

**Ownership.** A token reaches exactly the sessions whose parent token it is, and only of this template. A
session of another token, another user, or an unknown id are indistinguishable: `-32002` "session not found",
and `session/list` never shows them. Admins cannot reach a session over `/acp`; they can only force-stop it in
the portal.

**Errors.** `-32000` with `data.reason` `busy`, `not_ready`, `max_sessions` or `rate_limited`; `-32001` the
session has ended; `-32002` session not found; `-32601` method not found; `-32602` invalid params. At most
**32 requests in flight** per connection: over the cap the server answers `-32000`/`rate_limited` and closes
with 1008.

**`op-acp`** (`gateway/backend/cmd/op-acp`) is the stdio bridge for editors: stdio ACP towards the editor, the
WebSocket endpoint towards the gateway; `OP_ACP_TOKEN=<api token> op-acp <wss-or-https-url-to-/acp/slug>`. It
does no parsing beyond framing (one line is one frame). Exit codes: 0 stdin ended and the socket closed
cleanly, 1 the socket closed or failed, 2 usage or configuration error. `http://` and `ws://` would send
`OP_ACP_TOKEN` in clear, so they are accepted only for a loopback host (`localhost`, `127.0.0.0/8`, `::1`; no
name is resolved for the check); every other host needs `https://` or `wss://` (exit 2 otherwise).

## 10. The ServerAgent

Feature **`workload_agent`**, agent version **0.38.0** ([Agent-Managed Model Runtime
§7](agent-runtime-manager.md#7-feature-negotiation)): the workload router accepts `workload_type: agent`
definitions (stdio, always per-instance at `/c/<id>/u/<key>/stdio`, created on demand from
`X-OP-Instance-Env`), stops and removes one instance on `DELETE /c/<id>/u/<key>` (answered `204` once it is
gone, `404 container.not_found` with reason `instance_not_found` for an unknown instance, `405` for other
methods), and the sample's instance entries carry cumulative `cpu_nanos` and `memory_bytes`. A new relay to an
instance restarts its process (the file system survives); an open relay used to pin the instance, which is why
the stop operation exists. The router instance key is `SessionInstanceKey(container_id, user_id, session_id)`,
the per-user key hash with `session:<id>` in the credentials-version position, so a session never shares an
instance with a per-user MCP server or another session.

Agent version **0.39.0** adds three features, declared unconditionally and used only for agent containers
([Workload Containers §12](workload-containers.md#12-workload-type-agent)):

- **`router_boot_id`**: every router response carries `X-OP-Agent-Boot-Id`.
- **`instance_last_stderr`**: `GET /c/<id>/u/<key>/last-stderr` answers the instance's masked stderr tail, live
  or for 60 s after its removal.
- **`instance_mask`**: `POST /c/<id>/u/<key>/mask` adds vault values to the instance's log masker.

A ServerAgent without a flag degrades instead of being refused: the hub falls back to the stream rule
([§4.8](#48-the-end-of-a-relay)), and without `instance_mask` an on-demand release proceeds unmasked from a
`ready`, `prompting` or `awaiting_permission` session. A release from any other state is refused with
`503 vault.mask_failed`, on every ServerAgent ([§8.4](#84-release)).

Agent version **0.41.0** adds two features, both declared only when `workload_areas_dir` is set and never on
Windows: **`area_sync`** (capabilities-template value 16, bit 4: the router reads `X-OP-Instance-Areas`) and **`workload_volumes`** (value 32, bit 5, which also needs the value-16 areas directory;
[Workload Containers §13](workload-containers.md#13-persistent-volumes)). `workload_volumes` is also withheld
when the agent runs without root or `CAP_CHOWN`, `CAP_DAC_READ_SEARCH`, `CAP_DAC_OVERRIDE` and `CAP_FOWNER`.

Agent version **0.42.0** adds **`workload_vm`**, declared unconditionally: the runtime runs entries the
document marks `isolation: "vm"` in microVMs ([Workload Containers §14](workload-containers.md#14-vm-isolation)).
An agent definition runs there unchanged: the stdio relay, the instance stop, the stderr tail, the mask, the area
working copies and the state area work over the VM's vsock and virtiofs shares instead of Docker's attach and
bind mounts.

### 10.1 Area working copies

A session started from a chat gets the **areas** of that chat's roots as working copies in its container
([File Areas §16](file-areas.md#16-agent-working-copies) has the model; this section is the container side).

- **The header.** The gateway sends the areas as `X-OP-Instance-Areas`, at most **256 KiB** (the listener allows
  640 KiB), together with `X-OP-Instance-Env` and **only on the `instance_env_required` retry**, so an instance that
  already exists never receives keys again. A malformed header is `400 router.bad_instance_areas`. The combined
  size of env and areas over the cap fails the start.
- **Where the copies live.** `<workload_areas_dir>/<instance id>/<area id>/work`, bind-mounted at
  `/workspace<root>` (so `/me` is `/workspace/me`), read-only for a read-only grant, owned by the template's
  `workspace_uid` and `workspace_gid` (the agent chowns the tree when it can; without root it logs
  `sync.chown_failed` once). A root nested in another root is excluded from the parent copy. `OP_WORKSPACE_DIR` is
  `/workspace`; the agent starts there when the session has no repository.
- **Start.** The first pull runs **before** the container is created and retries for up to 30 s on an unavailable
  storage server, because the gateway mints the session's key just before the start and the storage server learns
  it with its next document; a pull that still fails fails the start (`area_sync_failed`); a mount that does not pass
  the policy is `mount_refused` ([ADR-186](../09-architecture-decisions.md#adr-186--the-mount-policy-allows-one-bind-mount-a-directory-the-serveragent-created-itself)).
- **Stop.** The order is **stop the container (a failed stop is killed), then push, then remove**; the gateway
  revokes the session's area keys only after a **confirmed** stop and a sweep of the hub (a stop answered `404`
  without `instance_not_found` counts as unconfirmed, and keys are revoked at the latest 75 minutes after the end).
  A failed final push is answered `503 final_push_failed`, the copy is kept and the push is retried with backoff
  (5 s doubling to 5 min) within `workload_area_grace_seconds` (default 3600); the instance's status then carries
  the sync code `sync.final_push_failed`. A final push still pending when the ServerAgent restarts **cannot be
  retried** (the keys are in memory only); the shutdown try, made after the containers stopped, is the last chance.
  The agent's own shutdown stops containers that hold copies before pushing.
- **After a restart.** A recovery redial builds env and areas lazily, only when the router answers
  `instance_env_required`. A stopped instance's copy stays for the grace period and a returning instance reuses
  it; leftover instance directories below the areas directory are removed once they hold nothing but area
  directories (the same sweep matches real `ctr_…` ids for volumes).
- **Sharing.** In a shared project chat the session is the creator's: it mounts **the creator's `/me`**, and its
  tool output reaches the shared transcript, so members read what the agent read from there; only the creator
  prompts it.
- **The repository.** With a repository and a writable owner root the entrypoint clones `OP_GIT_URL` once into
  `OP_REPO_DIR` (`<owner root>/repos/<name>`) and works in `OP_WORKTREE_DIR` (`<repo>/.worktrees/<key>`) on
  branch `OP_BRANCH` (`op/<key>`), where the key is the session's worktree key: its own id, or the one a resumed
  session inherited ([§4.9](#49-resume-after-an-end)); the broker bearer is exported to codex-acp through
  `GIT_CONFIG_*`, never written into the shared `.git/config`, and `gc.auto` stays off (`sync.repo_gc_enabled`
  reports a dropped setting). Without it, or for a reader, the old ephemeral clone at `/workspace/repo` is used.
- **Reported state.** `GET /c/<id>/u/<key>/areas` answers the instance's copies as sync states (`404
  container.not_found` for an unknown container, with reason `instance_not_found` for an unknown instance); the
  gateway turns it into `GET /api/portal/chats/{id}/sync`.

### 10.2 The state area and surviving a ServerAgent restart

With `state_dir` set the session has a **hidden state area** ([File Areas §17](file-areas.md#17-the-agent-state-area-and-surviving-a-serveragent-restart),
[ADR-190](../09-architecture-decisions.md#adr-190--agent-sessions-survive-a-serveragent-restart-through-a-state-area-and-session-load)).
Its entry in `X-OP-Instance-Areas` has `kind: "state"`, `mount_path` (the `state_dir`), `lease_holder`
(`<workload server id>/<agent session id>`), mode `interval` at 30 s; there is at most one. The router answers
`503` with reason `area_leased` when the area's lease is held by another live holder.

**Survival.** A session whose template has `state_dir` and which has a live state area (owner `session`, scope
`state`, mode `exclusive`) is not ended when its instances are dropped:

- after a **ServerAgent restart** (a new boot id) or a **change of the definition's spec hash** the hub re-dials the
  instance with the same environment and areas (the portal's drop hook now passes `deleted`: a changed definition
  *marks* its sessions for 5 minutes, a deleted one still ends them `instance_lost`) and the agent starts fresh,
  reads its thread from the state directory and the hub runs ACP `session/load`;
- it needs the current template's `state_dir` to equal the start's, file areas on and `area_sync` on the server's
  agent, else `instance_lost`;
- a session whose template has no `state_dir` (or whose state area is gone) ends `instance_lost` as before.

The ServerAgent's lease keeper renews every 10 s with a TTL of 30 s, regains a lease that merely ran out and gives
up when the epoch moved; the sync state then reads `lease_lost`. The portal shows an **"Agent state"** chip when the
state area has an error or is paused ([File Areas §17](file-areas.md#17-the-agent-state-area-and-surviving-a-serveragent-restart)).

## 11. Codex specifics

codex-acp 2.16.1 drops a `session/new` MCP server whose name `CODEX_CONFIG` already defines, and has no
per-server timeout for `session/new` servers, so the tool timeout cannot be raised by a partial entry. The
gateway therefore defines the **whole** `gateway` MCP server in `CODEX_CONFIG`, written only with MCP access:

`{"mcp_servers":{"gateway":{"url":"<public>/mcp","bearer_token_env_var":"OP_RUN_TOKEN","tool_timeout_sec":3600}}}`

The config entry wins over the `session/new` entry (that one is skipped as a duplicate), and the run token is
read from `OP_RUN_TOKEN` in the process environment, so no secret is written into the config. Dotted
`mcp_servers.gateway*` keys already in an existing `CODEX_CONFIG` are removed so they cannot mix with ours.
codex-acp prints a harmless "not started, because the Codex config already defines an MCP server with this
name" notice. This configures Codex-based agents only; other agent software keeps its own tool timeout.
`CODEX_CONFIG` is a reserved env name a vault entry cannot release. The reference image is
[§3.1](#31-the-reference-image); its `config.toml` keys, the `custom-gateway` provider and the re-check on a
bump are in [The catalog step](#the-catalog-step).

## 12. Failure behaviour

| Event | Result |
|---|---|
| Parent token disabled, expired or deleted | The run token is refused on the very next request; the hub ends the session `parent_locked` within one 60 s check |
| Agent process exits or the relay hits EOF mid-turn, including during a pending permission request | Every attached frontend receives a terminal state (`ended`, `instance_crashed`) and no request hangs, unless the session recovers. The hub probes the router and compares boot ids ([§4.8](#48-the-end-of-a-relay)): the same process with the instance gone is `instance_crashed` and its detail is the last stderr line; the same process with the instance still running (a router token rotation, a listener rebind, a short network drop) starts a recovery of a `ready` session; another process is `instance_lost`; no answer starts a recovery. A prompt meanwhile is refused as not ready (`409 portal.agent_session_busy`, ACP `not_ready`). A ServerAgent before 0.39.0 keeps the stream rule: `instance_lost` when its stream is gone or reconnected within 5 s before the EOF, else `instance_crashed`, decided 2 s after the EOF |
| The workload server is unreachable at the EOF (a network outage) | The session is reported as `starting` while it recovers, the turn in flight ends `interrupted`, and the hub re-probes and re-dials for `min(idle_timeout_seconds, 10 min)`. It comes back `ready` when the same ServerAgent process answers with the instance live; otherwise it ends as in [§4.8](#48-the-end-of-a-relay), `instance_lost` ("the workload server did not come back") when the window passes |
| Agent sends garbage | Unknown methods and responses to unknown ids are dropped or answered `-32601`; the session stays alive. A line over 16 MiB ends it `agent_error` |
| Two frontends answer one permission request | Exactly one answer reaches the agent; the other frontend gets the resolved notice |
| Gateway restart | [§4.6](#46-gateway-restart) |
| ServerAgent restart, or a change of the container definition's spec hash | The instances are dropped. A session of a template **with `state_dir`** and a live state area is re-dialled and resumed with `session/load` ([§10.2](#102-the-state-area-and-surviving-a-serveragent-restart)); the sessions of a template without one end `instance_lost`, and the portal warns before saving such a change. A definition write that changes the spec hash or moves the definition to another server (through the template or the generic container routes, secrets included) queues the end of every session on it (`Hub.StopContainer`) after the store write and before the new workload document goes out, so the relay EOF that follows finds the session ending; a session that can survive ([§10.2](#102-the-state-area-and-surviving-a-serveragent-restart)) is marked for re-dial instead, and a deleted definition still ends it. A ServerAgent restart is not announced by the protocol: the relay EOF it causes reads as `instance_lost` (because the probe answers with another boot id; on a ServerAgent before 0.39.0, by the stream rule) unless the session survives |
| Chat document full | `document_full` |
| Template deleted | The sessions end `instance_lost` (queued after the delete, before the document push); their rows and tokens cascade away with the template |
| A member leaves, is removed from or changes role in a file project, or the project is deleted | The member's agent sessions in that project end `member_removed` or `role_changed` (every member's, for a deleted project), so the area keys minted with the old access are revoked by the normal stop; the hub re-checks every 60 s, so a session the change missed (a failed lookup, a gateway restart) ends at the next sweep ([File Areas §14](file-areas.md#14-file-projects)) |
| The agent state area's lease is lost | The copy shows `lease_lost`; the keeper regains a lease that only ran out, gives up when the epoch moved; the final push then fails and the copy is kept for the grace period ([§10.2](#102-the-state-area-and-surviving-a-serveragent-restart)) |
| A state resume's agent cannot load the handed-over thread | A refused load falls back to `session/new` with the chat text; an agent or relay that ends during the load, or a load that times out, ends the session `agent_error` with `resume_mode` `load_failed`, and the next prompt resumes from the chat text ([§4.9](#49-resume-after-an-end)) |
| Module turned off | Run tokens stop within the 5 s cache; sessions end `module_disabled` at the next parent check, at most 60 s later |

Egress from an agent container is **unrestricted** until the planned internet gateway (#528): a released
credential can be exfiltrated, and the portal says so on release. Every agent-to-gateway path (models,
`/mcp`, brokers, vault) uses the gateway's public URL, so a later egress proxy only has to carry the
remaining internet traffic.

## 13. Task runs

`POST /api/portal/agents/{slug}/tasks` (a portal session or a bearer with `agent_access`): body `{prompt,
repo?: {url, ref}, parent_token_id? (a session only; a bearer is its own parent), vault_entry_ids?}` (at most
1 MiB) answers `201 {session_id, chat_id}`. The hub starts the session with its own chat, sends the prompt and
**ends the session when the turn ends** (`task_done`). A permission request with no frontend attached waits
`task_permission_wait_seconds` (default 600) and is then denied. `GET /api/portal/agents/sessions/{id}` returns
state, end reason, stop reason and the usage summary. A failure to start or prompt is written into the chat
and ends the session.

## 14. Accounting and energy

- **Usage rows** (`usage_events.agent_session_id`), **MCP calls** (`mcp_tool_calls.agent_session_id`) and
  **vault accesses** carry the session; usage rows have `session_source = "agent"`
  ([Telemetry §8.4.1](telemetry-usage-observability.md#841-the-usage-event)).
- **Energy.** The ServerAgent reports CPU per instance; `workload_container_energy` gains `instance_key`
  (empty for the container itself) and the accumulator writes per-instance minute buckets, priced as for
  containers. An agent or per-user parent runs no container of its own, so its instances are the series,
  counted once. A session's energy is the sum of its instance key's buckets; container totals include
  instances.
- **The drill-down.** The session DTO's `usage` (`requests`, `prompt_tokens`, `completion_tokens`, `cost_eur`,
  `mcp_calls`, `vault_accesses`, `energy_wh`) appears only on the **owner's** item endpoint
  (`GET /api/portal/agents/sessions/{id}`) and on `GET /api/portal/tokens/{id}/agent-sessions` (newest first,
  at most 200, owner only; a foreign token, a service token and an unknown id are the same 404). It is `null`
  in the plain lists and in a manager's metadata view. `cost_eur` includes the energy cost of LLM inference at
  the server prices plus the vendor cost; `energy_wh` counts **priced buckets only**, so the latest minutes
  can read low, and LLM inference energy is inside the cost figure, not in `energy_wh`.

### 14.1 Session listing and scope

`GET /api/portal/agents/sessions` lists the caller's own sessions, newest first. With `?all=1` it lists the
sessions of every template the caller manages as **metadata only** (no chat id, no stop reason, no usage); a
system admin sees all sessions, personal templates included. They may force-stop any session; template
managers may force-stop their own templates' sessions.

## 15. API, errors and deployment

Routes and the full error tables are in [HTTP API Surface](../reference/api-surface.md#agent-workloads-and-the-vault)
and [openapi.yaml](../reference/openapi.yaml); the tables are in [Data Model](../reference/data-model.md).
Migrations 154 to 158 add the schema; migration 178 adds the resume columns of `agent_sessions`
([§4.9](#49-resume-after-an-end)). The bundled nginx and the k8s edge carry `^~` locations for `/acp/`
(WebSocket upgrade), `/git/` and `/broker/` (unbuffered, no body cap, day-long timeouts), and a plain
`location /vault/v1/` for the on-demand release. A gateway test reads both configs and checks that every
run-token prefix reaches the backend, so a prefix added without an edge location fails it. The only new
environment variable is `OP_AI_GATEWAY_BROKER_MAX_BYTES` ([Configuration](../reference/config-env.md)).

Error codes introduced here: `agents.*` (`module_disabled` 409, `module_check_failed` 500, `not_found` 404,
`session_not_found` 404, `own_not_allowed` 403, `personal_not_linkable` 400, `slug_invalid`/`slug_taken`,
`repo_url_invalid`, `repo_hosts_invalid`, `repo_not_allowed`, `max_sessions_invalid`, `timeout_invalid`,
`approval_invalid`, `sync_invalid` 400, `field_invalid`, `access_none` 403, `template_not_usable` 400 (token setting),
`service_not_supported` 400, `key_required` 409, `max_sessions` 409, `parent_unknown` 503, `prompt_invalid`
400, `config_option_invalid` 400, `hub_unavailable` 503, `request_failed` 500, `token_sessions_failed` 500),
`vault.*` (`vault.mask_failed` 503 is new: an on-demand release whose value could not be masked on the
instance), `broker.*`, `container.agent_mode_invalid`, `container.agent_not_linkable`,
`portal.agent_session_busy`, `portal.agent_session_ended`, `portal.agent_document_full`,
`portal.run_as_token_required` and `token.agent_access_invalid`.
