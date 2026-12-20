# Agent Workloads Implementation Plan

> **For agentic workers:** REQUIRED SUB-SKILL: Use superpowers:subagent-driven-development (recommended) or superpowers:executing-plans to implement this plan task-by-task. Steps use checkbox (`- [ ]`) syntax for tracking.

**Goal:** Agents (Codex CLI through `codex-acp`) run in per-session workload containers. They are driven by a gateway-side ACP session hub, which the portal chat and external ACP clients attach to. Run tokens inherit from a parent API token, and a credential vault brokers git and HTTP access.

**Architecture:**
- The gateway is the only ACP client of each agent instance. It reaches the instance over the existing stdio relay: one container instance per session, `/c/<id>/u/<key>/stdio`.
- A new hub (`internal/acphub`) owns sessions. It maps ACP updates into the session's chat document and fans them out to frontends:
  - the portal SSE stream;
  - external `/acp/<slug>` WebSockets.
- Run tokens (`opagt_…`) resolve live to their parent token. They are valid only on `/v1/*`, `/mcp*`, the vault release endpoint and the git/HTTP brokers.

**Tech Stack:** Go 1.26 (gateway `gateway/backend`, module `op-ai-gateway`; ServerAgent `server-agent`, module `op-ai-server-agent`), SQLite/Postgres/memory stores, React + TypeScript + MUI portal (`gateway/frontend`, vitest), Docker workload runtime, ACP v1 (JSON-RPC 2.0, newline-delimited).

**Spec:** `docs/superpowers/specs/2026-12-20-agent-workloads-design.md` (read it before every task; section numbers below are the spec's).

## Global Constraints

**Repo rules**
- Never commit to `main`. Every commit goes on `feat/agent-workloads`.
- No commit names Claude, and no `Co-Authored-By` trailer.
- Commit messages are English with substantive bodies.

**Gates (run per module)**
- Go: `golangci-lint fmt --diff` and `golangci-lint run ./...` (gofumpt, gocritic), `go test ./...`.
- `internal/archtest` must stay green after any new package or import; update its allow list deliberately.
- Frontend: `npm run build`, `npm run lint`, `npm run format:check`, `npx vitest run --retry=2`.
- Frontend code may use no ES2023 lib methods: no `findLast`, `toSorted`, etc.

**Strings and docs**
- Every UI string exists in German and English in `src/i18n.ts`, and parity tests must pass.
- Docs, code comments, ADRs and error messages are English.
- Error codes follow `<area>.<reason>`, e.g. `agents.not_found`, `vault.not_found`, `agents.module_disabled`.
- Error messages never quote a request value or a secret.

**Store and migrations**
- Migrations start at **154**. SQL in `store/migrate.go` is lowercase.
- Every new table and column is wired through the memory, SQLite and Postgres stores, with conformance tests.
- The Postgres leg runs on a dedicated test DB (`OP_AI_GATEWAY_TEST_POSTGRES_DSN`).

**Versions and features**
- ADR numbers **174–177**.
- ServerAgent version **0.38.0** with new feature **`workload_agent`**. Append-only feature list; `TestFeatureRegistry`.

**Secrets**
- Every secret is sealed with `capture.SealSecret` (`enc:`).
- A disk store without `OP_AI_GATEWAY_CAPTURE_ENCRYPTION_KEY` refuses vault entries and agent sessions (`vault.key_required`, `agents.key_required`).
- No secret value ever appears in logs, chat documents, usage rows, access-log rows or API responses (except the explicit release endpoint).

**Prefixes, defaults and modes**
- ID prefixes: templates `agt_`, sessions `ags_`, vault entries `vlt_` (each + 32 lowercase hex). Run token `opagt_` + 43 base64url chars.
- Template defaults: `max_sessions` 10 (1–200), `idle_timeout_seconds` 1800, `max_session_seconds` 86400, `approval` `agent`, `initial_mode` `agent`, `repo_user_editable` true, `bind_run_token_address` true, `task_permission_wait_seconds` 600, `approval_wait_seconds` 3300 (60–3500).
- Module switch `agents_enabled` (default false, effective only with `workload_enabled`). User right `can_create_own_agents` (default false). Server setting `user_agents_allowed` (default false).
- Token setting `agent_access` ∈ `none` (default) | `all` | `selected`.

**Session vocabulary**
- Session states: `starting`, `ready`, `prompting`, `awaiting_permission`, `ended`, `failed`.
- End reasons: `user_stopped`, `idle`, `max_duration`, `instance_crashed`, `clone_failed`, `agent_error`, `module_disabled`, `parent_locked`, `gateway_restart_unrecoverable`, `instance_lost`, `document_full`, `task_done`.

**Instance environment** (all `OP_*`, gateway-owned): `OP_GATEWAY_URL`, `OP_RUN_TOKEN`, `OP_GIT_URL`, `OP_GIT_REF`, `OP_SESSION_ID`, plus `INITIAL_AGENT_MODE` and released entries under their `release_env` names.

**ACP client side**
- Protocol version 1.
- Client capabilities: no `fs`, no `terminal`, `auth._meta.gateway: true`.
- Auth method `gateway` with `_meta.gateway = {baseUrl: "<public>/v1", headers: {"Authorization": "Bearer <run token>"}, providerName: "op-ai-gateway"}`.
- `session/new` with `cwd: "/workspace/repo"`.
- One `mcpServers` entry `{type:"http", name:"gateway", url:"<public>/mcp", headers:[{name:"Authorization", value:"Bearer <run token>"}]}`, sent only if the agent advertises `mcpCapabilities.http` and the parent token's `mcp_access` ≠ `none`.

**Run token reach**
- Valid only on `/v1/*`, `/mcp*`, `/vault/v1/*`, `/git/*`, `/broker/*`.
- Everywhere else it is an unknown bearer (`401 auth.invalid_token`).

**Chat documents**
- Agent chats obey `MaxChatContentBytes` (4 MiB).
- Compaction keeps the last 20 agent tool calls' content and cuts older content to a marker.

## Review Focus

1. Two frontends (portal and an external ACP client) answer the same permission request at once. Exactly one answer reaches the agent. The other frontend gets a resolved notice, and its card disappears. Pinned in Task 11.
2. The parent token is disabled or expired during a running session. The run token is refused on the very next request, and the hub ends the session `parent_locked` within one 60 s check. It never keeps prompting. Pinned in Tasks 8 and 11.
3. The agent process exits or the relay hits EOF mid-turn, including during a pending permission request. Every attached frontend receives a terminal state (`ended`/`instance_crashed`) and no request hangs. Pinned in Task 11.
4. The agent sends garbage: a line over 16 MiB, non-JSON, an unknown method, a response to an unknown id, or a request the hub does not support (`fs/read_text_file`). The hub drops or answers it (`-32601`) and keeps the session alive. Only an oversized line ends the session (`agent_error`). Pinned in Tasks 3 and 11.
5. A token not its parent asks for a session through `/acp` (`session/load`, `session/prompt`, `session/list`). Unknown and foreign sessions are indistinguishable (`-32002` "session not found"), and `session/list` never shows them. Pinned in Task 14.

---

## File Structure

**Backend `gateway/backend/internal`**
- `routing/agents.go`: types `AgentTemplate`, `AgentSession`, `AgentRunToken`, `VaultEntry`, `VaultAccess`, consts, and the `AgentStore` / `VaultStore` interfaces.
- `routing/memory_store_agents.go`, `store/sqlite_agents.go` (shared SQL for postgres), `store/migrate.go` (migrations 154–157).
- `acp/` (new, leaf): JSON-RPC framing (`conn.go`), ACP message types for the subset used (`types.go`).
- `acphub/` (new): `hub.go` (registry, start/stop, timers), `session.go` (per-session goroutine, ACP client), `fanout.go` (frontends, permission arbitration), `chatmap.go` (update → chat document mapping, compaction), `recover.go`.
- `portal/service_agent_templates.go`, `service_agent_sessions.go`, `service_agent_run_tokens.go`, `service_vault.go`, `service_vault_release.go`, `service_agent_access.go`.
- `gateway/agent_relay.go` (raw stdio relay dial + instance stop), `gateway/agent_endpoints.go` (portal agent and task APIs), `gateway/acp_endpoint.go` (external `/acp`), `gateway/vault_endpoints.go`, `gateway/git_broker.go`, `gateway/http_broker.go`, `gateway/run_token_auth.go`.
- `cmd/op-acp/main.go` (new command in the gateway module).

**ServerAgent `server-agent/internal`**
- `wlrt/instances.go`, `wlrt/router.go` (instance DELETE), `wlrt/status.go` and `sample/sample.go` (instance CPU and memory), `agent/features.go`, `agent/agent.go`.

**Frontend `gateway/frontend/src`**
- `api/agents.ts`, `api/vault.ts`.
- `components/AgentsView.tsx`, `components/AgentTemplateEditor.tsx`, `components/AgentSessionsTable.tsx`.
- `components/VaultView.tsx`, `components/VaultEntryEditor.tsx`.
- `components/TokenAgentAccessField.tsx`.
- `components/chat/agentDoc.ts`, `components/chat/AgentBlocks.tsx`, `components/chat/AgentStartPanel.tsx`, `components/chat/AgentStatusBar.tsx`.
- Changes in `Chat.tsx`, `chat/useChatRuns.ts`, `chat/chatDoc.ts`, `TokenList.tsx`, `SystemSettings.tsx`, `i18n.ts`.

**Other**
- `images/agent-codex/Dockerfile`, `images/agent-codex/entrypoint.sh`, `images/agent-codex/entrypoint_test.sh`.
- `gateway/deploy/nginx/locations.conf`.
- Docs: `docs/architecture/cross-cutting/agent-workloads.md` (new), ADRs, reference docs.

---

### Task 1: Store schema and types

**Files:**
- Create: `gateway/backend/internal/routing/agents.go`, `routing/memory_store_agents.go`, `store/sqlite_agents.go`, `store/migration154_agents_test.go`, `store/agents_conformance_test.go`
- Modify: `store/migrate.go` (append migrations 154–157), `store/postgres.go` (wire), `store/schema_column_coverage_test.go`

**Interfaces:**
- Produces, in package `routing`:
  - Types `AgentTemplate`, `AgentSession`, `AgentRunToken`, `VaultEntry`, `VaultAccess`, with fields exactly as the spec's tables (§2, §3, §5, §6.1). Pointer types for nullable `OwnerUserID`, `StartedAt`, `EndedAt`.
  - Consts:
    - `WorkloadTypeAgent = "agent"`;
    - `AgentOrigin{Portal,ACP,Task}`;
    - `AgentState*` and `AgentEnd*`, matching the Global Constraints;
    - `VaultKind{Git,HTTP,Secret}`;
    - `VaultAccess{GitFetch,GitPush,HTTP,ReleaseEnv,ReleaseOnDemand}` = `git_fetch`, `git_push`, `http`, `release_env`, `release_on_demand`.
  - `type AgentStore interface`:
    - templates: `CreateAgentTemplate`, `UpdateAgentTemplate`, `DeleteAgentTemplate`, `AgentTemplateByID`, `AgentTemplateBySlug`, `AgentTemplates(ctx) ([]AgentTemplate, error)`;
    - resource groups: `SetAgentTemplateResourceGroups(ctx, id string, rgIDs []string) error`, `AgentTemplateIDsInResourceGroups(ctx, rgIDs []string) ([]string, error)`;
    - sessions: `CreateAgentSession`, `UpdateAgentSession(ctx, s AgentSession) error`, `AgentSessionByID`, `AgentSessionsByUser(ctx, userID string) ([]AgentSession, error)`, `AgentSessionsByParentToken(ctx, tokenID, templateID string) ([]AgentSession, error)`, `ActiveAgentSessions(ctx) ([]AgentSession, error)` (state not in `ended`, `failed`);
    - run tokens: `PutAgentRunToken(ctx, t AgentRunToken) error`, `AgentRunTokenByHash(ctx, hash string) (AgentRunToken, error)`, `AgentRunTokenBySession(ctx, sessionID string) (AgentRunToken, error)`, `RevokeAgentRunToken(ctx, sessionID string) error`;
    - token settings: `SetTokenAgents(ctx, tokenID string, templateIDs []string) error`, `TokenAgents(ctx, tokenID string) ([]string, error)`, `SetTokenVaultEntries`, `TokenVaultEntries`.
  - `type VaultStore interface`:
    - entries: `CreateVaultEntry`, `UpdateVaultEntry`, `DeleteVaultEntry`, `VaultEntryByID`, `VaultEntriesByOwner(ctx, ownerUserID *string) ([]VaultEntry, error)`;
    - grants: `SetVaultEntryAgents(ctx, entryID string, templateIDs []string) error`, `VaultEntryAgents(ctx, entryID string) ([]string, error)`;
    - resource groups: `SetVaultEntryResourceGroups`, `VaultEntryIDsInResourceGroups`;
    - access log: `AppendVaultAccess(ctx, a VaultAccess) error`, `VaultAccessByEntry(ctx, entryID string, limit int) ([]VaultAccess, error)`.
  - Both stores return `routing.ErrNotFound` for missing rows.
- Migrations:
  - 154 `agent_templates`, `resource_group_agents`, `agent_sessions`, `agent_run_tokens` (token_hash PK, session_id unique FK cascade, token_sealed text);
  - 155 `vault_entries`, `vault_entry_agents`, `resource_group_vault_entries`, `vault_access_log`;
  - 156 `token_agents`, `token_vault_entries`, `api_tokens.agent_access text not null default 'none'`, `ai_servers.user_agents_allowed integer not null default 0`;
  - 157 `usage_events.agent_session_id text not null default ''`, `mcp_tool_calls.agent_session_id text not null default ''`, `workload_container_energy.instance_key text not null default ''`, with the unique key changed to (container_id, instance_key, bucket_start).

- [ ] **Step 1: Write failing tests**
  - `TestMigration154To157/{sqlite,postgres}`: tables and columns exist; defaults hold (`agent_access`=`none`, `instance_key`=`''`); old `workload_container_energy` rows keep their value with `instance_key` `''`; the new unique key allows two buckets with equal `(container_id, bucket_start)` but different `instance_key`.
  - `TestAgentStoreConformance/{memory,sqlite,postgres}`:
    - template create/get by slug, plus a duplicate slug → `ErrSlugTaken`;
    - deleting the container definition cascades the template, the sessions and the run token;
    - `ActiveAgentSessions` excludes `ended`/`failed`;
    - `RevokeAgentRunToken` sets `Revoked`;
    - `AgentSessionsByParentToken` filters by token and template.
  - `TestVaultStoreConformance/{memory,sqlite,postgres}`: entries per owner (nil = shared); grants round-trip; deleting a template removes its grants; the access log is newest first with a limit.
  - Schema column coverage passes for every new column.
- [ ] **Step 2: Run** `go test ./internal/store/ ./internal/routing/ -run 'Migration15[4-7]|AgentStore|VaultStore|ColumnCoverage'`. Expected: FAIL (undefined).
- [ ] **Step 3: Implement** the types, migrations, memory store and SQL stores (shared SQL through the dialect, as existing stores do).
- [ ] **Step 4: Run** the same command with `OP_AI_GATEWAY_TEST_POSTGRES_DSN` set to a dedicated DB. Expected: PASS for all three backends.
- [ ] **Step 5: Commit** `feat(store): agent templates, sessions, run tokens and vault schema`

### Task 2: Module switch, right and server opt-in

**Files:**
- Modify: `portal/service_system_settings.go`, the groups-rights service (where `can_manage_workload_servers` lives), the servers service (workload settings), `gateway/server.go` (settings DTOs), `frontend/src/components/SystemSettings.tsx`, the group-rights editor and the server workload editor (`WorkloadKindsEditor.tsx`), `frontend/src/api/system.ts`, `i18n.ts`
- Test: `portal/service_agents_module_test.go`, `SystemSettings.test.tsx`

**Interfaces:**
- Produces:
  - `func (s *Service) AgentsEnabled(ctx context.Context) bool`: true only when both `agents_enabled` and `workload_enabled` are on.
  - `func (s *Service) CanCreateOwnAgents(ctx context.Context, userID string) (bool, error)`.
  - `ai_servers.user_agents_allowed`, exposed as `user_agents_allowed` on the server workload DTO and writable with the workload right.
  - Error `409 agents.module_disabled` (portal agent routes).

- [ ] **Step 1: Write failing tests**
  - `TestAgentsEnabledNeedsWorkloadModule`: (agents on, workload off) → false; (on, on) → true.
  - `TestCanCreateOwnAgentsFollowsGroupRight`: a user in a group with the right → true, otherwise false, admins included (no implicit grant).
  - `TestUserAgentsAllowedNeedsWorkloadRight`: setting it without the workload right → `404 server.not_found`.
  - vitest:
    - `SystemSettings` shows an "Agents" switch, disabled with a hint while workload is off;
    - the group editor lists the right `can_create_own_agents`;
    - DE and EN labels exist.
- [ ] **Step 2: Run** `go test ./internal/portal/ -run 'AgentsEnabled|CanCreateOwnAgents|UserAgentsAllowed'` and `npx vitest run src/components/SystemSettings.test.tsx`. Expected: FAIL.
- [ ] **Step 3: Implement** following the `mcp_enabled` and `can_manage_workload_servers` patterns.
- [ ] **Step 4: Run** the same commands. Expected: PASS.
- [ ] **Step 5: Commit** `feat: agents module switch, own-agents right and server opt-in`

### Task 3: ACP wire package

**Files:**
- Create: `gateway/backend/internal/acp/conn.go`, `acp/types.go`, `acp/conn_test.go`, `acp/types_test.go`
- Modify: `internal/archtest` allow list (new leaf package `acp`, std lib only)

**Interfaces:**
- Produces:
  - `type Conn struct`
  - `func NewConn(rwc io.ReadWriteCloser, h Handler, opts Options) *Conn`, with `Options{MaxLineBytes int /* default 16 MiB */, Logger *slog.Logger}`.
  - `func (c *Conn) Call(ctx context.Context, method string, params, result any) error`: returns `*RPCError` on a JSON-RPC error.
  - `func (c *Conn) Notify(ctx context.Context, method string, params any) error`
  - `func (c *Conn) Done() <-chan struct{}`, `func (c *Conn) Err() error`, `func (c *Conn) Close() error`
  - `type Handler interface { HandleRequest(ctx context.Context, method string, params json.RawMessage) (any, *RPCError); HandleNotification(ctx context.Context, method string, params json.RawMessage) }`
  - `type RPCError struct{ Code int; Message string; Data json.RawMessage }`, with consts `CodeMethodNotFound = -32601`, `CodeInvalidRequest = -32600`, `CodeInternal = -32603`, `CodeSessionNotFound = -32002`, `CodeBusy = -32000`.
  - `ErrLineTooLong`.
  - ACP v1 types for the subset in spec §3 and §7: `InitializeRequest/Response` (with `AgentCapabilities.LoadSession`, `MCPCapabilities{HTTP,SSE}`, `SessionCapabilities`, `AuthMethods`, `ClientCapabilities` with `Meta`), `AuthenticateRequest`, `NewSessionRequest/Response`, `LoadSessionRequest`, `PromptRequest/Response{StopReason}`, `CancelNotification`, `SessionNotification{SessionID, Update json.RawMessage}` with `UpdateKind(raw) string` reading `sessionUpdate`, `RequestPermissionRequest/Response{Outcome}` (`{"outcome":"selected","optionId":…}` | `{"outcome":"cancelled"}`), `PermissionOption{OptionID, Name, Kind}`, `SetConfigOptionRequest`, `ListSessionsResponse`, `ContentBlock` (text, resource_link; others kept raw), `McpServerHTTP{Type,Name,URL,Headers []NameValue}`.
  - Unknown fields are preserved where the hub forwards verbatim, via `json.RawMessage`.
- Framing: one JSON value per `\n`-terminated line; outgoing messages never contain raw newlines (`json.Marshal` guarantees it).
- Requests in both directions: responses are correlated by id; ids the conn issues are integers.

- [ ] **Step 1: Write failing tests** (net.Pipe pairs)
  - `TestCallRoundTrip`: A calls B's `session/new`; B's handler returns a result; A's `Call` decodes it.
  - `TestBidirectionalRequests`: while A's `session/prompt` is pending, B sends a `session/request_permission` request to A and gets A's answer; then B answers the prompt.
  - `TestUnknownMethodAnswersMethodNotFound`: a handler returning `CodeMethodNotFound` gives the caller `*RPCError{Code:-32601}`.
  - `TestGarbageLinesAreSkipped`: non-JSON, a response for an unknown id, a notification with an unknown method → the conn stays open and the next valid call succeeds.
  - `TestOversizedLineEndsConn`: a 16 MiB + 1 byte line → `Done()` closes and `Err()` is `ErrLineTooLong`.
  - `TestCallCancelledByContext`: ctx cancel → `Call` returns `ctx.Err()`, and a late response is dropped.
  - `TestPeerCloseFailsPendingCalls`: the peer closes → a pending `Call` returns an error wrapping `io.EOF`.
  - `TestUpdateKind`: `{"sessionUpdate":"agent_message_chunk",…}` → `"agent_message_chunk"`.
- [ ] **Step 2: Run** `go test ./internal/acp/`. Expected: FAIL.
- [ ] **Step 3: Implement**: a reader goroutine with `bufio.Reader` and an explicit line-length check, a writer mutex, and a pending map keyed by id. Handler calls run in their own goroutine so a blocking handler (permission waits) never stalls the reader.
- [ ] **Step 4: Run** `go test -race ./internal/acp/ && go test ./internal/archtest/`. Expected: PASS.
- [ ] **Step 5: Commit** `feat(acp): JSON-RPC connection and ACP v1 types`

### Task 4: ServerAgent 0.38.0 `workload_agent`

**Files:**
- Modify: `server-agent/internal/agent/features.go`, `agent/agent.go` (`Version = "0.38.0"`), `wlrt/document.go` (accept `workload_type: agent`: stdio and per-session instances like per-user stdio MCP), `wlrt/router.go` (`DELETE /c/<id>/u/<key>`), `wlrt/instances.go` (stop and remove one instance on request), `wlrt/status.go`, `sample/sample.go` (instance `cpu_nanos`, `memory_bytes`), `wlrt/cpu.go`
- Test: `wlrt/router_test.go`, `wlrt/instances_test.go`, `wlrt/status_test.go`, `agent/features_test.go`

**Interfaces:**
- Produces:
  - Feature `FeatureWorkloadAgent = "workload_agent"`, `Since "0.38.0"`.
  - Router `DELETE /c/<id>/u/<key>` with the router bearer. It closes any open relay of that instance, stops and removes it, and answers `204` once it is gone. An unknown instance answers `404` with router marker reason `instance_not_found`. Any other method on that exact path answers `405`.
  - Sample: each instance entry `{key, state, last_used, cpu_nanos, memory_bytes}` (cumulative CPU from the same Docker stats source as containers).
  - A document definition with `workload_type: "agent"` gets the same create config as a stdio MCP container: `OpenStdin`, log driver `none`, no port. It is always per-instance (`per_user` semantics; key from the path).

- [ ] **Step 1: Write failing tests**
  - `TestRouterDeleteInstanceStopsAndRemoves`: an open relay is closed, the fake docker records stop + remove, and the answer is `204`. A second DELETE → `404 instance_not_found`.
  - `TestRouterDeleteInstanceNeedsRouterToken`: missing or wrong bearer → `401` (the router's existing answer).
  - `TestAgentWorkloadTypeBuildsStdioInstance`: an `agent` definition → create config with `OpenStdin=true`, `LogConfig.Type="none"`, no `ExposedPorts`.
  - `TestInstanceStatusCarriesCPU`: after one stats read, the instance entry has `cpu_nanos > 0` and `memory_bytes > 0`.
  - `TestFeatureRegistry` passes with 0.38.0, and `workload_agent` is listed last.
- [ ] **Step 2: Run** `cd server-agent && go test ./internal/wlrt/ ./internal/agent/ -run 'DeleteInstance|AgentWorkloadType|InstanceStatusCarriesCPU|FeatureRegistry'`. Expected: FAIL.
- [ ] **Step 3: Implement**, reusing the per-user instance machinery. The DELETE handler runs before the generic proxy dispatch.
- [ ] **Step 4: Run** `go test ./...` in `server-agent`, plus `golangci-lint` for the module. For linux-tagged tests, use the local golang:1.26 container with GOPROXY=off. Expected: PASS.
- [ ] **Step 5: Commit** `feat(agent): workload_agent — agent workload type, instance stop and instance CPU (0.38.0)`

### Task 5: Gateway workload plumbing for agent containers

**Files:**
- Modify: `routing/workload_containers.go` (`NormalizeWorkloadType` accepts `agent`), `portal/service_workload_containers.go` (validation: `agent` forces `mode=on_demand`, `port=null`; refused on pinned/manual with `container.agent_mode_invalid`), `portal/service_workload_document.go` (DTO carries `workload_type: agent`; the spec hash includes it), `portal/service_workload_container_access.go` (`agent` containers are refused on the container URL like `mcp`, `404 container.not_found`), `gateway/workload_energy.go` (per-instance buckets with `instance_key`)
- Create: `gateway/agent_relay.go`, `gateway/agent_relay_test.go`

**Interfaces:**
- Consumes: Task 1 (`WorkloadTypeAgent`, energy `instance_key`), Task 4 (router DELETE, instance CPU).
- Produces, in `package gateway`:
  - `type agentRelay struct{ s *Server }`
  - `func (a agentRelay) Dial(ctx context.Context, containerID, instanceKey string, env map[string]string) (io.ReadWriteCloser, error)`: opens `GET <router>/c/<id>/u/<key>/stdio` with `Upgrade: op-mcp-stdio` through the existing router transport. It retries `409 instance_env_required` once with `X-OP-Instance-Env` and returns the raw connection after `101`.
  - Errors: `ErrAgentUnavailable{Reason string}` for 503 answers (reason passed through), and `ErrAgentUnsupported` when the server's agent does not declare `workload_agent`.
  - `func (a agentRelay) StopInstance(ctx context.Context, containerID, instanceKey string) error`: `DELETE`. A `404` counts as success.
  - `func AgentInstanceKey(containerID, userID, sessionID string) string` = `mcpgw.InstanceKey(containerID, userID, "session:"+sessionID, "")`.

- [ ] **Step 1: Write failing tests**
  - `TestAgentContainerValidation`: `agent` with a port → `400 container.agent_mode_invalid`; with `pinned` → same; `on_demand` without a port → ok.
  - `TestAgentContainerRefusedOnContainerURL` → `404 container.not_found`.
  - `TestAgentRelayDialSendsInstanceEnvAfter409` (httptest router stub): first answer 409 `instance_env_required`, second has the header with base64 JSON env and gets 101; bytes written reach the stub and stub bytes are read back.
  - `TestAgentRelayDialUnsupportedAgent`: the server's agent lacks `workload_agent` → `ErrAgentUnsupported`.
  - `TestAgentRelayStopInstance404IsSuccess`.
  - `TestWorkloadEnergyPerInstanceBuckets`: a sample with two instances writes two buckets with their keys, and the container total equals the sum.
- [ ] **Step 2: Run** `go test ./internal/gateway/ ./internal/portal/ -run 'AgentContainer|AgentRelay|WorkloadEnergyPerInstance'`. Expected: FAIL.
- [ ] **Step 3: Implement**. Factor the upgrade dance out of `mcpgw/remote_stdio.go` only if that is needed to share it; otherwise call the same `routerTransport` helpers.
- [ ] **Step 4: Run** the same command plus `go test ./internal/mcpgw/`. Expected: PASS.
- [ ] **Step 5: Commit** `feat(gateway): agent workload type, raw agent relay, instance stop and per-instance energy`

### Task 6: Agent templates service and API

**Files:**
- Create: `portal/service_agent_templates.go`, `portal/service_agent_access.go`, `gateway/agent_endpoints.go` (template routes), tests `portal/service_agent_templates_test.go`, `gateway/agent_endpoints_test.go`
- Modify: `gateway/server.go` (routes)

**Interfaces:**
- Consumes: Tasks 1, 2 and 5.
- Produces:
  - `type AgentTemplateInput struct` (all spec §2 fields plus the embedded container definition fields: `server_id`, `image`, `args`, `env`, `memory_mb`, `cpu_millis`, `startup_timeout_seconds`, `registry_auth`).
  - `CreateAgentTemplate(ctx, principal auth.Token, in AgentTemplateInput) (AgentTemplateDTO, error)` creates the `agent` container definition and the template in one transaction. Its `idle_timeout_seconds` is copied to the container definition.
  - `UpdateAgentTemplate`, `DeleteAgentTemplate`, `AgentTemplatesForManager`.
  - `func (s *Service) UsableAgentTemplates(ctx context.Context, principal auth.Token) ([]AgentTemplateDTO, error)`: operator templates provisioned to the principal's resource groups or on servers it manages, plus its own personal templates. A token principal is narrowed by `agent_access` (Task 7). Disabled module → empty.
  - `func (s *Service) AgentTemplateUsable(ctx context.Context, principal auth.Token, templateID string) (routing.AgentTemplate, error)`: `ErrAgentNotFound` on refusal.
  - Personal templates need `CanCreateOwnAgents` and a server with `user_agents_allowed`; otherwise `403 agents.own_not_allowed`.
  - Validation codes:
    - `agents.slug_invalid`, `agents.slug_taken`;
    - `agents.repo_url_invalid` (not https, has credentials, query or fragment);
    - `agents.repo_hosts_invalid`;
    - `agents.max_sessions_invalid` (outside 1–200);
    - `agents.timeout_invalid`;
    - `agents.approval_invalid`.
  - Routes: `GET|POST /api/portal/agents`, `GET|PATCH|DELETE /api/portal/agents/{id}`, `PUT /api/portal/agents/{id}/resource-groups`. The usable list for the chat picker is `GET /api/portal/agents?usable=1`.

- [ ] **Step 1: Write failing tests**
  - `TestApprovalWaitSecondsRange`: 59 and 3501 → `agents.timeout_invalid`; 0 → the default 3300.
  - `TestCreateAgentTemplateCreatesAgentContainer`: the container has `workload_type=agent`, `on_demand`, no port, the copied idle timeout, and the template defaults from Global Constraints.
  - `TestAgentTemplateValidation`: table of each code above.
  - `TestUsableAgentTemplates`:
    - provisioned through an RG → listed;
    - not provisioned → not listed;
    - another user's personal template → not listed;
    - module off → empty.
  - `TestPersonalTemplateNeedsRightAndServerOptIn`: each missing key → `403 agents.own_not_allowed`.
  - `TestAgentTemplateDeleteRemovesContainer`.
  - Endpoint tests for the status codes (session and bearer), and module off → `409 agents.module_disabled`.
- [ ] **Step 2: Run** `go test ./internal/portal/ ./internal/gateway/ -run 'AgentTemplate|UsableAgentTemplates|PersonalTemplate'`. Expected: FAIL.
- [ ] **Step 3: Implement** following `service_workload_containers.go` and `service_mcp_access.go`.
- [ ] **Step 4: Run** the same command. Expected: PASS.
- [ ] **Step 5: Commit** `feat(portal): agent templates with resource-group access`

### Task 7: Token settings `agent_access` and vault selection

**Files:**
- Modify: `portal/service.go` (`CreateTokenRequest`, update and DTO), `auth/token_store.go` (`Token.AgentAccess`, `EffectiveAgentAccess`), `portal/service_agent_access.go`, `frontend/src/api/tokens.ts`, `components/TokenList.tsx`
- Create: `components/TokenAgentAccessField.tsx`, `TokenAgentAccessField.test.tsx`, `portal/service_agent_token_settings_test.go`

**Interfaces:**
- Produces:
  - Token DTO fields `agent_access` (`none|all|selected`), `agent_template_ids []string` (used when `selected`), `vault_entry_ids []string`.
  - Service tokens: `agent_access` other than `none` → `400 agents.service_not_supported`.
  - Widening needs a session or an admin-scope bearer (`403 portal.principal_forbidden`), as with `mcp_access`.
  - `func (s *Service) TokenCoversTemplate(ctx context.Context, tok auth.Token, templateID string) bool`.

- [ ] **Step 1: Write failing tests**
  - `TestAgentAccessNarrowsGrant`: `none` → nothing; `all` → the user's usable set; `selected` → usable ∩ selection.
  - `TestServiceTokenAgentAccessRefused`.
  - `TestAgentAccessWideningNeedsSession`.
  - `TestTokenVaultEntriesOnlyOwnOrGranted`: selecting an entry the user may not use → `400 vault.entry_not_usable`.
  - vitest `TokenAgentAccessField`:
    - three options, with the template multi-select shown for `selected`;
    - the vault entry multi-select lists only the user's usable entries;
    - DE and EN labels.
- [ ] **Step 2: Run** `go test ./internal/portal/ -run 'AgentAccess|TokenVaultEntries'` and `npx vitest run src/components/TokenAgentAccessField.test.tsx`. Expected: FAIL.
- [ ] **Step 3: Implement** following `TokenMcpAccessField.tsx` and the `mcp_access` service code.
- [ ] **Step 4: Run** the same commands. Expected: PASS.
- [ ] **Step 5: Commit** `feat(tokens): agent access and vault entry selection`

### Task 8: Run tokens

**Files:**
- Create: `portal/service_agent_run_tokens.go`, `gateway/run_token_auth.go`, tests `portal/service_agent_run_tokens_test.go`, `gateway/run_token_auth_test.go`
- Modify: `gateway/server.go` (`authenticateCredential` path for `/v1/*`), `gateway/mcp_endpoints.go` (`resolveMCPBearer`), usage recording (`usage_events.agent_session_id`, `session_id`, `session_source="agent"`), `mcpgw` call recording (`mcp_tool_calls.agent_session_id`), `gateway/agent_stream_registry.go` (remember the agent connection addresses per server: current plus the last 10 minutes)

**Interfaces:**
- Produces:
  - `const RunTokenPrefix = "opagt_"`
  - `func (s *Service) MintRunToken(ctx context.Context, sess routing.AgentSession, ttl time.Duration) (string, error)`: one token per session; stores the hash and the sealed plain token.
  - `func (s *Service) RunTokenPlain(ctx context.Context, sessionID string) (string, error)` (for re-authentication after a restart).
  - `func (s *Service) ResolveRunToken(ctx context.Context, bearer string) (auth.Token, RunContext, error)`
  - `type RunContext struct{ SessionID, TemplateID, ServerID string; BindAddress bool }`
  - `func (s *Service) RevokeRunToken(ctx context.Context, sessionID string) error`
  - `func (s *Server) runTokenAllowed(r *http.Request, rc portal.RunContext) bool`: address binding (spec §5.2) against `agentStreamRegistry.RecentAddrs(serverID) []netip.Addr`, with the client address resolved by the existing `clientIP(r, hops)`.
  - Resolution refuses when: the token is revoked or expired; the session is not active; the parent is inactive, expired, lacks `gateway:use`, or its owner changed; `agent_access` no longer covers the template; or the module is off. Every refusal → unknown bearer.
  - Path gate: run tokens resolve only for `/v1/`, `/mcp`, `/vault/v1/`, `/git/`, `/broker/`. On any other path `LookupBearer` must not resolve them.

- [ ] **Step 1: Write failing tests**
  - `TestRunTokenResolvesToParent`: the principal and token id are the parent's, and `RunContext.SessionID` is set.
  - `TestRunTokenRefusedAfterParentDisabled`: disabling the parent → the next resolve fails (no cache).
  - `TestRunTokenRefusedAfterRevoke` and `TestRunTokenRefusedWhenSessionEnded`.
  - `TestRunTokenOnlyOnAllowedPaths`: `/api/portal/chats`, `/acp/x` and `/containers/x/` → `401 auth.invalid_token`; `/v1/models` → 200.
  - `TestRunTokenAddressBinding`:
    - a request from the agent's address → ok;
    - from another address → `401`, and the access log reason is `run_token_address_mismatch`;
    - template switch off → ok from anywhere.
  - `TestRunTokenUsageAttribution`: a `/v1/chat/completions` call under a run token writes `usage_events` with `agent_session_id`, `session_id` = the session id and `session_source="agent"`; an MCP call writes `mcp_tool_calls.agent_session_id`.
  - `TestRunTokenSharesParentLimits`: the parent principal's request quota is already used → `429` under the run token.
  - `TestRunTokenStoredSealed`: `token_sealed` starts with `enc:`; `RunTokenPlain` returns the minted value; a disk store without a key → `agents.key_required`.
- [ ] **Step 2: Run** `go test ./internal/portal/ ./internal/gateway/ -run 'RunToken'`. Expected: FAIL.
- [ ] **Step 3: Implement**. Generate a random 32-byte secret, base64url-encode it, prefix it, and store it as the SHA-256 hex hash (`auth.HashSecret`).
- [ ] **Step 4: Run** the same command plus the full `go test ./internal/gateway/ ./internal/portal/`. Expected: PASS.
- [ ] **Step 5: Commit** `feat(gateway): per-session run tokens bound to the parent token and the workload server`

### Task 9: Vault entries, grants, release and access log

**Files:**
- Create: `portal/service_vault.go`, `portal/service_vault_release.go`, `gateway/vault_endpoints.go`, tests
- Modify: `gateway/server.go` (routes)

**Interfaces:**
- Consumes: Tasks 1 and 8.
- Produces:
  - `VaultEntryInput` and `VaultEntryDTO` (spec §6.1; the DTO carries `value_set bool`, never the value).
  - Personal routes `GET|POST /api/portal/me/vault`, `GET|PATCH|DELETE /api/portal/me/vault/{id}`, `PUT /api/portal/me/vault/{id}/agents`, `GET /api/portal/me/vault/{id}/log?limit=` (default 100, max 500).
  - Shared routes `/api/portal/vault/...` with the same shapes plus `PUT /api/portal/vault/{id}/resource-groups` (system scope).
  - `func (s *Service) SessionVaultEntries(ctx context.Context, sess routing.AgentSession) ([]routing.VaultEntry, error)`: the selection ∩ granted to the template ∩ usable by the user (own, or shared via RG).
  - `func (s *Service) ReleaseEnv(ctx context.Context, sess routing.AgentSession) (map[string]string, error)`: released entries that have `release_env`; logs `release_env` per entry.
  - `func (s *Service) ReleaseOnDemand(ctx context.Context, rc RunContext, name string) (VaultReleaseDTO, error)` → `{name, kind, value, version}`; `vault.not_found` for unknown, not granted, not selected or not released alike.
  - Route `GET /vault/v1/entries/{name}` (run token only; a portal session or a normal token gets `401`).
  - Validation codes:
    - `vault.name_invalid`, `vault.name_taken`;
    - `vault.kind_invalid`;
    - `vault.host_invalid`, `vault.base_url_invalid`;
    - `vault.release_env_invalid` (also covers `OP_*`);
    - `vault.release_required` (kind `secret` without `release_allowed`);
    - `vault.private_address_admin_only`;
    - `vault.value_too_large` (> 16 KiB).
  - Every change of `value` increments `version`.

- [ ] **Step 1: Write failing tests**
  - `TestVaultEntryValueNeverReturned`: create → the DTO has `value_set: true`, and the JSON contains no value field.
  - `TestVaultEntrySealed`: the stored value starts with `enc:`; without a key on disk → `vault.key_required`.
  - `TestVaultValidation`: table of the codes above.
  - `TestSessionVaultEntriesIntersection`: selected-but-not-granted, granted-but-not-selected, and a shared entry without RG provisioning are all excluded.
  - `TestReleaseOnDemand`:
    - a released + granted + selected entry → value, plus an access log row `release_on_demand`;
    - each failing condition → `404 vault.not_found`, with no value in the body and no log row.
  - `TestReleaseEndpointRefusesNonRunToken` → `401`.
  - `TestReleaseEnvSkipsNonReleased`.
  - `TestVaultLogNeverHoldsValue`: scan the log rows' JSON for the secret string.
- [ ] **Step 2: Run** `go test ./internal/portal/ ./internal/gateway/ -run 'Vault|Release'`. Expected: FAIL.
- [ ] **Step 3: Implement**.
- [ ] **Step 4: Run** the same command. Expected: PASS.
- [ ] **Step 5: Commit** `feat(vault): credential vault entries, grants, release and access log`

### Task 10: Git broker and HTTP broker

**Files:**
- Create: `gateway/git_broker.go`, `gateway/http_broker.go`, tests `gateway/git_broker_test.go`, `gateway/http_broker_test.go`
- Modify: `gateway/server.go`, `internal/safefetch` (an `AllowPrivate bool` option, if not present), `gateway/deploy/nginx/locations.conf` (`/git/`, `/broker/`: no buffering, large bodies)

**Interfaces:**
- Consumes: Tasks 8 and 9.
- Produces:
  - Git route `/git/{host}/{path…}`, run token only.
    - Allowed requests: `GET …/info/refs?service=git-upload-pack|git-receive-pack`, `POST …/git-upload-pack`, `POST …/git-receive-pack`. Anything else → `404 broker.not_found`.
    - Entry match: kind `git`, `host` equal, longest `path_prefix` that the path starts with at a segment boundary.
    - The upstream URL is `https://{host}/{path}` with the original query.
    - Headers: `Authorization: Basic base64(username:value)` is added; the inbound `Authorization`, `Cookie` and `X-OP-*` are stripped.
    - Without a matching entry, the request is forwarded without a credential, but only to the template repo's host or a `repo_hosts` host; otherwise `404 broker.not_found`.
    - `receive-pack` without `allow_push` → `403 broker.push_not_allowed` (also for the `info/refs?service=git-receive-pack` probe).
    - Bodies are streamed both ways, capped by `OP_AI_GATEWAY_BROKER_MAX_BYTES` (default 2 GiB; over the cap → `413 broker.too_large`).
    - Redirects are not followed (a 3xx is passed back).
    - The upstream client is `safefetch` (public addresses only unless the entry's `allow_private_address`).
  - HTTP route `ANY /broker/{name}/{path…}`, run token only. The entry is kind `http`, selected and granted. The request goes to `base_url` + `/` + `path` + query, with the header `header_name: header_prefix+value`; the same header stripping applies.
  - Both brokers write one `VaultAccess` row per request (`git_fetch`/`git_push`/`http`, outcome `ok|refused|upstream_error`, bytes).
  - Path safety: `{path}` is taken verbatim. A path with `..` segments, `%2e%2e`, a backslash or an empty segment → `400 broker.bad_path`.

- [ ] **Step 1: Write failing tests** (TLS httptest upstream; safefetch allow-private in tests)
  - `TestGitBrokerAddsCredentialForMatchingEntry`: the upstream sees the Basic header with `x-access-token:<value>`, and not the run token.
  - `TestGitBrokerLongestPrefixWins`: entries `owner/` and `owner/repo` → the repo entry is used.
  - `TestGitBrokerPushNeedsAllowPush`: receive-pack and its info/refs probe → `403 broker.push_not_allowed`.
  - `TestGitBrokerPublicRepoWithoutEntryOnlyForAllowedHosts`: a template host → forwarded without auth; another host → `404 broker.not_found`.
  - `TestGitBrokerRejectsOtherPaths`: `GET /git/h/o/r.git/HEAD` → `404`.
  - `TestBrokerBadPaths`: `..`, `%2e%2e`, `\` → `400 broker.bad_path`.
  - `TestBrokerDoesNotFollowRedirect`.
  - `TestHTTPBrokerInjectsHeaderAndStripsInbound`.
  - `TestBrokerLogsAccessWithoutValue`.
  - `TestBrokerRefusesPortalSession` → `401`.
- [ ] **Step 2: Run** `go test ./internal/gateway/ -run 'Broker'`. Expected: FAIL.
- [ ] **Step 3: Implement** with `httputil.ReverseProxy` (custom `Rewrite`, `Transport` = safefetch, `FlushInterval: -1`) or an equivalent streaming copy.
- [ ] **Step 4: Run** the same command. Expected: PASS.
- [ ] **Step 5: Commit** `feat(vault): git and HTTP brokers that add vault credentials server-side`

### Task 11: ACP hub core (lifecycle, fan-out, permissions)

**Files:**
- Create: `internal/acphub/hub.go`, `session.go`, `fanout.go`, `recover.go`, `fakeagent_test.go` (an in-process fake ACP agent on `net.Pipe`), `hub_test.go`
- Modify: archtest allow list (`acphub` may import `acp`, `routing`, `auth`, std lib)

**Interfaces:**
- Consumes: Task 3 (`acp.Conn`), Task 1 types.
- Produces, in `package acphub`:
  - `type Deps struct`:
    - `Store routing.AgentStore`;
    - `Relay interface{ Dial(ctx, containerID, instanceKey string, env map[string]string) (io.ReadWriteCloser, error); StopInstance(ctx, containerID, instanceKey string) error }`;
    - `Tokens interface{ Mint(ctx, routing.AgentSession) (string, error); Plain(ctx, sessionID string) (string, error); Revoke(ctx, sessionID string) error; ParentUsable(ctx, routing.AgentSession) bool }`;
    - `Env interface{ InstanceEnv(ctx, routing.AgentSession, runToken string) (map[string]string, error) }`;
    - `Chat ChatSink` (Task 12);
    - `PublicURL string`;
    - `MCPForSession func(ctx, routing.AgentSession) bool`;
    - `Now func() time.Time`;
    - `Logger *slog.Logger`.
  - `func New(d Deps) *Hub`, `func (h *Hub) Run(ctx context.Context)` (timers: idle, max duration, parent check every 60 s, recovery at start).
  - `type StartRequest struct{ UserID, TemplateID, ParentTokenID, Origin, ChatID string; Repo RepoSpec; VaultEntryIDs []string; Template routing.AgentTemplate; ContainerID string }`, `type RepoSpec struct{ URL, Ref string }`.
  - `func (h *Hub) Start(ctx context.Context, req StartRequest) (routing.AgentSession, error)`: returns once the session is `ready` or `failed`. `ErrMaxSessions` when `max_sessions` is reached.
  - `func (h *Hub) Prompt(ctx context.Context, sessionID string, from FrontendID, blocks []acp.ContentBlock) error`: returns when the turn is accepted (not finished). `ErrBusy` while prompting, `ErrSessionEnded` after the end.
  - `func (h *Hub) Cancel(sessionID string) error`, `func (h *Hub) SetConfigOption(ctx, sessionID, configID, value string) error`.
  - `func (h *Hub) AnswerPermission(sessionID, requestID, optionID string, from FrontendID) error`: the first answer wins; later answers get `ErrPermissionResolved`.
  - `type GatewayPermission struct{ ServerSlug, Tool string; Arguments json.RawMessage }`, `type Decision int` (`DecisionAllow`, `DecisionDeny`, `DecisionCanceled`), and `func (h *Hub) RequestGatewayPermission(ctx context.Context, sessionID string, req GatewayPermission) (Decision, error)`. This task declares them and Task 13 implements them; until then the method returns `DecisionDeny`.
  - `type ChatSink interface{ AppendTurn(ctx context.Context, chatID string, msg ChatMessage) error; Checkpoint(ctx context.Context, chatID string, live ChatMessage) error; Commit(ctx context.Context, chatID string, final ChatMessage) error }`, with `ChatMessage` as the hub's view of one chat message. This task declares it, its tests use an in-memory sink, and Task 12 implements it over the portal.
  - `func (h *Hub) Stop(ctx context.Context, sessionID, reason string) error`.
  - `func (h *Hub) Attach(sessionID string, f Frontend) (Snapshot, func(), error)`.
  - `type Frontend interface{ ID() FrontendID; Deliver(Event) }`: a slow frontend is dropped after a 256-event buffer, never blocking the hub.
  - `type Event struct{ Kind string /* agent_update | agent_permission | agent_permission_resolved | agent_state | turn_end */; Raw json.RawMessage; State string; EndReason string; RequestID string }`.
  - `Snapshot` (state, config options, pending permission requests, live turn).
- Behaviour:
  - Start, auth, `session/new` and the MCP server entry exactly as Global Constraints. `default_model` → `session/set_config_option` when offered.
  - The startup notification `_op/startup` with `ok:false` → end `clone_failed` with the reason.
  - Agent requests `fs/*` and `terminal/*` → `-32601`; form elicitation → forwarded as an event; other elicitation → `-32601`.
  - `approval: auto_reject` → answer the agent's permission requests with the first option whose kind is `reject_once`, or `cancelled`.
  - End handling stops the instance, revokes the token and updates the row. A relay EOF while not ending → `instance_crashed`.
  - Recovery: for each `ActiveAgentSessions` row, re-dial, `initialize`, authenticate with `RunTokenPlain` and the same provider name, then `session/load` (or `session/resume` if only that is advertised). Failure → `gateway_restart_unrecoverable`.

- [ ] **Step 1: Write failing tests** (fake agent; fake relay returns a pipe; fake clock)
  - `TestStartSendsGatewayAuthAndMCPServer`: the fake records `initialize` (no fs/terminal, gateway meta), `authenticate` (`methodId: "gateway"`, baseUrl `<public>/v1`, the run token header) and `session/new` (`cwd /workspace/repo`, one http MCP server). With MCP access `none` → no server.
  - `TestStartCloneFailed`: the fake writes `_op/startup ok:false reason:"auth failed"` and exits → state `failed`, end `clone_failed`, reason kept.
  - `TestPromptFanOutToAllFrontends`: two frontends each receive every `agent_update` in order.
  - `TestPromptWhileBusyRefused` → `ErrBusy`.
  - `TestPermissionFirstAnswerWins` (Review Focus 1): two concurrent `AnswerPermission` → the fake receives exactly one response with the winner's option; the loser gets `ErrPermissionResolved`; both frontends get `agent_permission_resolved`.
  - `TestPermissionWaitsWithoutFrontend`: state `awaiting_permission`; a later attach sees the pending request in the snapshot.
  - `TestAutoRejectAnswersRejectOnce`.
  - `TestUnsupportedAgentRequestsAnswered` (Review Focus 4): `fs/read_text_file` → `-32601`; the session stays `prompting`; garbage lines are ignored; an oversized line → end `agent_error`.
  - `TestRelayEOFMidTurnEndsSession` (Review Focus 3): EOF during a pending permission → all frontends get `agent_state ended/instance_crashed`; pending `AnswerPermission` → `ErrSessionEnded`.
  - `TestParentLockedEndsSession` (Review Focus 2): `ParentUsable` turns false → within one 60 s tick, end `parent_locked`; the instance is stopped and the token revoked.
  - `TestIdleAndMaxDurationTimers`: no prompt and no frontend for `idle_timeout_seconds` → `idle`; `max_session_seconds` → `max_duration`, even with frontends attached.
  - `TestStopStopsInstanceAndRevokes`.
  - `TestRecoverReloadsSession`: the persisted active session plus a new fake process → `session/load` with the stored acp id and the same token; the fake refuses → `gateway_restart_unrecoverable`.
  - `TestMaxSessionsPerTemplate`.
- [ ] **Step 2: Run** `go test -race ./internal/acphub/`. Expected: FAIL.
- [ ] **Step 3: Implement**. Each session runs one goroutine that owns its state (commands over channels); the fan-out works per frontend with bounded buffers.
- [ ] **Step 4: Run** `go test -race ./internal/acphub/ && go test ./internal/archtest/`. Expected: PASS.
- [ ] **Step 5: Commit** `feat(acphub): ACP session hub with fan-out, permission arbitration and recovery`

### Task 12: Chat document mapping, compaction and portal session APIs

**Files:**
- Create: `internal/acphub/chatmap.go`, `chatmap_test.go`, `portal/service_agent_sessions.go`, tests
- Modify: `portal/service_chats.go` (agent settings fields `agent_template_id`, `agent_session_id`; agent message fields), `gateway/chat_run_endpoints.go` and `chat_approval_endpoints.go` (agent chats route prompts, cancel and approvals to the hub), `gateway/chat_runs.go` (SSE event kinds), `gateway/agent_endpoints.go` (sessions and tasks), wiring of the `Hub` in the server start

**Interfaces:**
- Consumes: Task 11 (`Hub`, `Event`, `ChatSink`).
- Produces:
  - The portal implementation of `acphub.ChatSink` (declared in Task 11) over the sealed chat blob, with the existing 3 s checkpoint cadence.
  - `func MapUpdate(doc *AgentTurn, raw json.RawMessage) (changed bool)`: the update → message mapping of spec §4.
    - `agent_message_chunk` → `content`;
    - `agent_thought_chunk` → `reasoning`;
    - `tool_call` and `tool_call_update` → `agent_tool_calls[{id,title,kind,status,content,locations}]`, updated in place by id;
    - `plan` → `plan` (replaced);
    - `user_message_chunk` → a user message with `origin: "acp"`;
    - the other kinds → session state only.
  - `func Compact(doc *ChatDoc, keep int /*20*/, maxBytes int /*MaxChatContentBytes*/) (fits bool)`: cuts the oldest agent tool content to `"[compacted]"`. Not fitting → the hub ends the session `document_full`.
  - Agent chat messages carry `stop_reason`.
  - Session routes:
    - `GET /api/portal/agents/sessions` (own; with `?all=1` for admins, metadata only);
    - `GET /api/portal/agents/sessions/{id}` (state, end reason, repo, template, parent token name, created, ended, usage summary from Task 16);
    - `POST /api/portal/agents/sessions/{id}/stop` (owner, or a template manager for a force stop).
  - Chat runs: `POST /api/portal/chats/{id}/runs` on an agent chat.
    - The first time, it needs `settings.agent_template_id`, `repo`, `run_as_token_id` (= the parent) and `vault_entry_ids`, and starts the session. Later, it prompts.
    - It answers `201 {run_id, chat_id, status:"running", kind:"agent"}`.
    - `ErrBusy` → `409 portal.agent_session_busy`; an ended session → `409 portal.agent_session_ended`.
  - `POST /api/portal/chats/{id}/approvals` accepts `{decisions:[{call_id, option_id}]}` for agent chats. `call_id` is the permission request id. Already resolved → `409 chat.no_pending_approval`.
  - SSE `GET …/events` for agent chats streams `agent_update`, `agent_permission`, `agent_permission_resolved`, `agent_state`, and `done` at turn end (with the stop reason), plus the initial `snapshot`.
  - Tasks: `POST /api/portal/agents/{slug}/tasks` (spec §8) → `201 {session_id, chat_id}`. The session ends `task_done` when the turn ends. With no frontend attached, a pending permission → rejected after `task_permission_wait_seconds`, and the session ends.

- [ ] **Step 1: Write failing tests**
  - `TestMapUpdateKinds`: table, one case per kind (golden JSON of the resulting turn).
  - `TestToolCallUpdateMergesById`.
  - `TestPlanReplaces`.
  - `TestCompactKeepsLast20`: 30 tool calls with large content → the first 10 become `[compacted]`, and the messages stay intact.
  - `TestCompactDocumentFullEndsSession`: one huge message → `fits=false` → the hub ends `document_full`.
  - `TestAgentChatFirstRunStartsSession`: the endpoint creates the session with the parent token; a missing parent → `400 portal.run_as_token_required`; a parent without agent access → `403 agents.access_none`.
  - `TestAgentChatSecondRunPrompts`.
  - `TestAgentChatBusy409`.
  - `TestAgentApprovalWithOptionID`.
  - `TestAgentChatSSEEvents`.
  - `TestTaskRunEndsAfterTurn`.
  - `TestTaskRunPermissionTimeout`.
  - `TestSessionsListOwnOnly`: another user's sessions never appear; an admin with `?all=1` sees metadata only (no chat id).
  - `TestChatDocNeverHoldsRunTokenOrVaultValue`: scan the stored document for the token and a released value.
- [ ] **Step 2: Run** `go test ./internal/acphub/ ./internal/portal/ ./internal/gateway/ -run 'MapUpdate|ToolCallUpdate|Plan|Compact|AgentChat|AgentApproval|TaskRun|SessionsList|ChatDocNever'`. Expected: FAIL.
- [ ] **Step 3: Implement**.
- [ ] **Step 4: Run** the same command plus the full `go test ./internal/gateway/`. Expected: PASS.
- [ ] **Step 5: Commit** `feat(chat): agent sessions in the portal chat, task runs and session APIs`

### Task 13: MCP approval under run tokens

**Files:**
- Modify: `gateway/mcp_endpoints.go` / `mcpgw` call path (where `tools/call` dispatches), `mcpconf.ApprovalOf` use
- Create: `gateway/mcp_agent_approval_test.go`

**Interfaces:**
- Consumes: Task 8 (`RunContext`), Task 11 (`Hub.RequestGatewayPermission`).
- Produces:
  - The implementation of `Hub.RequestGatewayPermission` (types declared in Task 11).
  - The hub shows it as a permission request with options `allow_once` / `allow_always` / `reject_once`. Its tool-call title is `"<server>: <tool>"`, and the request is tagged `_meta["op-ai-gateway"].source = "mcp"`.
  - `allow_always` remembers (server, tool) for the rest of the session.
  - In `tools/call` under a run token with effective approval `required`, the call blocks on the decision:
    - deny → MCP tool error `denied_by_user`;
    - canceled or session ended → `canceled`;
    - template `auto_reject` → `denied_by_user` at once.
  - Calls without a run token are unchanged.
  - The instance env gains `CODEX_CONFIG={"mcp_servers":{"gateway":{"tool_timeout_sec":3600}}}` (Codex's default is 60 s). The implementer verifies against the pinned codex-acp version that the key applies to a server passed in ACP `session/new`, uses the equivalent if not, and records the result in the agent-workloads doc.
  - The wait is capped by the template's `approval_wait_seconds` (default 3300, valid 60–3500; the column comes from Task 1 and the validation from Task 6). On expiry the call ends with the MCP tool error `approval_timeout`, and the hub withdraws the request in every frontend with `agent_permission_resolved`. The `/mcp` response has no write deadline while it waits.
  - If the agent drops the HTTP request while it waits (request context done), the hub withdraws the request the same way.

- [ ] **Step 1: Write failing tests**
  - `TestRunTokenToolCallWaitsForApproval`: a call blocks until `AnswerPermission(allow_once)` → the tool runs; `reject_once` → `denied_by_user`.
  - `TestAllowAlwaysRemembersServerTool`: the second call runs without a request.
  - `TestAutoApprovalServerUnaffected`.
  - `TestNonRunTokenUnaffected`.
  - `TestSessionEndCancelsPendingApproval` → `canceled`.
  - `TestApprovalWaitTimesOut` (fake clock): no answer within `approval_wait_seconds` → tool error `approval_timeout`; both frontends get `agent_permission_resolved`.
  - `TestClientDisconnectWithdrawsApproval`: the request context is cancelled → the card is withdrawn and no tool runs.
- [ ] **Step 2: Run** `go test ./internal/gateway/ ./internal/acphub/ -run 'RunTokenToolCall|AllowAlways|AutoApprovalServer|NonRunToken|SessionEndCancels'`. Expected: FAIL.
- [ ] **Step 3: Implement**.
- [ ] **Step 4: Run** the same command. Expected: PASS.
- [ ] **Step 5: Commit** `feat(mcp): enforce server approval for agent tool calls through the session hub`

### Task 14: External `/acp/{slug}` endpoint

**Files:**
- Create: `gateway/acp_endpoint.go`, `gateway/acp_endpoint_test.go`
- Modify: `gateway/server.go`, `gateway/deploy/nginx/locations.conf` (`/acp/`: WebSocket upgrade, long timeouts like `/mcp`)

**Interfaces:**
- Consumes: Tasks 3, 7, 11 and 12.
- Produces:
  - `GET /acp/{slug}`. It upgrades with the WebSocket library the gateway already uses for realtime (no new dependency); text frames carry one JSON-RPC message each.
  - Bearer only: a user API token with `gateway:use` and `agent_access` covering the template. Run tokens and OAuth tokens are refused.
  - Answers before the upgrade: `401 auth.invalid_token`, `403 auth.insufficient_scope`, `403 agents.access_none`, `404 agents.not_found`, `409 agents.module_disabled`.
  - It is re-checked every 60 s with `RecheckBearer`; a failure closes with code 1008.
  - It implements the agent side as in spec §7 (`initialize`, `session/new` with `_meta["op-ai-gateway"].repo`, `session/list`, `session/load`, `session/resume`, `session/prompt`, `session/cancel`, `session/set_config_option`, `session/set_mode`, `session/close`), and answers `authenticate` with `{}`. Client `mcpServers` are dropped and its `cwd` is ignored.
  - Visibility: a token sees only sessions with `parent_token_id` = the token id and `template_id` = the slug's template. Anything else → `-32002` "session not found", the same as unknown.
  - Each connection is a `Frontend` on the hub. On close it detaches; the session keeps running.

- [ ] **Step 1: Write failing tests** (gorilla-or-equivalent client in the test)
  - `TestACPUpgradeRefusals`: the table of pre-upgrade answers above, run-token and OAuth bearers included.
  - `TestACPNewSessionUsesTokenAsParent`.
  - `TestACPDropsClientMCPServers`: the fake agent receives only the gateway MCP server.
  - `TestACPListOnlyTokenSessions` (Review Focus 5): sessions of another token of the same user, and of another user, are not listed.
  - `TestACPLoadForeignSessionNotFound` (Review Focus 5) → `-32002`, the same as a random id.
  - `TestACPLoadReplaysThenStreamsLive`.
  - `TestACPPermissionFromExternalClient`: the external client answers and the portal frontend gets resolved.
  - `TestACPRecheckClosesOnDisabledToken`.
  - `TestACPCloseKeepsSession`.
- [ ] **Step 2: Run** `go test ./internal/gateway/ -run 'ACP'`. Expected: FAIL.
- [ ] **Step 3: Implement**.
- [ ] **Step 4: Run** the same command. Expected: PASS.
- [ ] **Step 5: Commit** `feat(acp): external ACP endpoint on the session hub`

### Task 15: `op-acp` bridge and reference image

**Files:**
- Create: `gateway/backend/cmd/op-acp/main.go`, `cmd/op-acp/main_test.go`, `images/agent-codex/Dockerfile`, `images/agent-codex/entrypoint.sh`, `images/agent-codex/entrypoint_test.sh`, `images/agent-codex/README.md`
- Modify: archtest (cmd may import `acp` for framing only), Makefile (a `make op-acp` build target, plus `make test-agent-image-entrypoint` running `entrypoint_test.sh`)

**Interfaces:**
- Produces:
  - `op-acp <wss-or-https-url-to-/acp/slug>`, token from `OP_ACP_TOKEN` (missing → exit 2 with the message `OP_ACP_TOKEN is not set`). It pumps stdin lines to WebSocket text frames and frames to stdout lines; a closed socket → exit 1 with a reason on stderr; stdin EOF → close the socket and exit 0.
  - Entrypoint contract (spec §2):
    - it clones `OP_GIT_URL`@`OP_GIT_REF` into `/workspace/repo` (`--depth 1` unless `OP_GIT_DEPTH=0`);
    - an existing repo is kept;
    - git's extra header is scoped to `OP_GATEWAY_URL` (`http.<OP_GATEWAY_URL>/.extraHeader`);
    - on failure it writes exactly one `_op/startup` line on stdout and exits 3;
    - on success it `exec`s `codex-acp` with nothing written to stdout.
  - The Dockerfile pins a node base image by digest and an exact `@agentclientprotocol/codex-acp` version, and runs as a non-root user.

- [ ] **Step 1: Write failing tests**
  - `TestBridgePumpsBothWays` (httptest WebSocket echo server).
  - `TestBridgeMissingToken` (exit code 2).
  - `TestBridgeStdinEOFClosesCleanly`.
  - `entrypoint_test.sh`, with a stub `git` and a stub `codex-acp` on PATH:
    - clone failure → stdout is exactly the `_op/startup` JSON line, exit 3;
    - success → stub codex-acp runs and stdout is empty before it;
    - an existing `/workspace/repo` → no clone call;
    - the extra header is configured only for the gateway URL.
- [ ] **Step 2: Run** `go test ./cmd/op-acp/` and `sh images/agent-codex/entrypoint_test.sh`. Expected: FAIL.
- [ ] **Step 3: Implement**.
- [ ] **Step 4: Run** the same commands plus `go test ./internal/archtest/`. Expected: PASS.
- [ ] **Step 5: Commit** `feat: op-acp editor bridge and the Codex reference agent image`

### Task 16: Usage and energy drill-down

**Files:**
- Modify: usage aggregation in the portal (token usage view: group by `agent_session_id`), `portal/service_agent_sessions.go` (usage summary: requests, tokens, cost from `usage_events`; MCP calls count; vault accesses; energy from instance buckets of `instance_key` between start and end), `frontend/src/components/TokenList.tsx` (per-token sessions section), `components/AgentSessionsTable.tsx`
- Test: `portal/service_agent_usage_test.go`, `AgentSessionsTable.test.tsx`

**Interfaces:**
- Produces:
  - `type AgentSessionUsage struct{ Requests, PromptTokens, CompletionTokens int64; CostEUR float64; McpCalls, VaultAccesses int64; EnergyWh float64 }` on the session DTO.
  - `GET /api/portal/tokens/{id}/agent-sessions` → the sessions of that parent token with usage.

- [ ] **Step 1: Write failing tests**
  - `TestAgentSessionUsageSums`: seeded `usage_events`, `mcp_tool_calls`, `vault_access_log` and energy buckets for two sessions → per-session sums, with no cross-talk.
  - `TestTokenAgentSessionsOwnerOnly`.
  - vitest: the table shows the columns (state, duration, tokens, cost, energy) and the DE/EN headers.
- [ ] **Step 2: Run** `go test ./internal/portal/ -run 'AgentSessionUsage|TokenAgentSessions'` and `npx vitest run src/components/AgentSessionsTable.test.tsx`. Expected: FAIL.
- [ ] **Step 3: Implement**.
- [ ] **Step 4: Run** the same commands. Expected: PASS.
- [ ] **Step 5: Commit** `feat: per-session usage, MCP, vault and energy drill-down from the parent token`

### Task 17: Portal — agents admin and vault pages

**Files:**
- Create: `api/agents.ts`, `api/vault.ts`, `components/AgentsView.tsx`, `AgentTemplateEditor.tsx`, `VaultView.tsx`, `VaultEntryEditor.tsx`, with tests
- Modify: navigation (an "Agents" tab beside MCP servers; "Vault" under My account; a shared vault page for admins), `i18n.ts`

**Interfaces:**
- Consumes: the Task 6, 9, 12 and 16 routes.
- Produces:
  - **Template editor:** every field of spec §2. It reuses the container fields (`WorkloadContainerEditor` parts), the resource-group section and the sessions table with force stop. Before saving a change that alters the container spec, it warns that live sessions will end (`instance_lost`).
  - **Personal templates:** users with `can_create_own_agents` see "My agents" with the same editor, restricted to servers with `user_agents_allowed`.
  - **Vault editor:** a kind-specific form. The value is write-only (shows "set", has a replace button); the agent grants are a multi-select. The release switch shows a warning text when turned on; `release_env` is shown only when release is on. Admin-only fields are hidden for non-admins. The access log is a table.

- [ ] **Step 1: Write failing tests** (vitest)
  - `AgentTemplateEditor` posts exactly the expected payload and shows the server's error code message.
  - `VaultEntryEditor` never renders a stored value; turning release on shows the warning; a `secret` kind without release cannot be saved (client message + `vault.release_required` from the server).
  - The `AgentsView` list shows the module-disabled hint on `409 agents.module_disabled`.
  - DE/EN parity holds.
- [ ] **Step 2: Run** `npx vitest run src/components/Agent* src/components/Vault*`. Expected: FAIL.
- [ ] **Step 3: Implement**.
- [ ] **Step 4: Run** the same command plus `npm run build && npm run lint && npm run format:check`. Expected: PASS.
- [ ] **Step 5: Commit** `feat(portal): agent templates and credential vault pages`

### Task 18: Portal chat — agent mode

**Files:**
- Create: `components/chat/agentDoc.ts`, `AgentBlocks.tsx`, `AgentStartPanel.tsx`, `AgentStatusBar.tsx`, tests
- Modify: `components/Chat.tsx` (model picker gains an "Agents" tab), `chat/useChatRuns.ts` (the new SSE event kinds), `chat/chatDoc.ts` (agent fields), `ToolCallBlocks.tsx` (reuse the download helpers for agent tool content), `i18n.ts`

**Interfaces:**
- Consumes: Task 12 (document fields, SSE events, routes).
- Produces:
  - **Start panel:** repo URL + ref (prefilled; locked when `repo_user_editable` is false), parent token (required; only tokens with agent access to the template), and vault entries (granted ∩ usable; preselected from the token's `vault_entry_ids`).
  - **Status bar:** state chip, elapsed time, repo@ref, the agent's config option selects, and a Stop button.
  - **Blocks:**
    - agent text and collapsed thinking;
    - agent tool blocks (title, kind, status chip; content collapsed; a diff rendered as unified diff text; terminal output as preformatted text; download per block);
    - the plan as a checklist updated in place;
    - an `origin: "acp"` badge on user messages from external clients;
    - permission cards with the agent's options (`allow_once`, `allow_always`, `reject_once`, `reject_always` labels in DE/EN; unknown kinds show the agent's `name`);
    - a stop-reason marker;
    - a form elicitation from the agent as a simple form (string, number, boolean and enum fields from its schema), with submit and cancel.
  - **Ended session:** a banner with the end reason and a "Start a new session" button that starts a fresh session in the same chat with a divider.

- [ ] **Step 1: Write failing tests** (vitest)
  - `agentDoc` applies `agent_update` events identically to the backend mapping: shared golden JSON fixtures from Task 12, copied into `src/components/chat/__fixtures__/agentUpdates.json`.
  - A permission card posts `{decisions:[{call_id, option_id}]}`; on `agent_permission_resolved` the card disappears without posting.
  - The Stop button posts to `/api/portal/agents/sessions/{id}/stop`.
  - The start panel refuses to start without a parent token.
  - An ended session shows the banner and the new-session button.
  - DE/EN parity holds.
- [ ] **Step 2: Run** `npx vitest run src/components/chat/agent* src/components/chat/Agent* src/components/Chat.test.tsx`. Expected: FAIL.
- [ ] **Step 3: Implement**.
- [ ] **Step 4: Run** the full `npx vitest run --retry=2`, `npm run build`, `npm run lint`, `npm run format:check`. Expected: PASS.
- [ ] **Step 5: Commit** `feat(chat): start, watch and steer agents in the portal chat`

### Task 19: Architecture docs and ADRs

**Files:**
- Create: `docs/architecture/cross-cutting/agent-workloads.md`
- Modify:
  - `docs/architecture/09-architecture-decisions.md` (ADR-174 the backend as ACP client and session hub; ADR-175 run tokens with address binding; ADR-176 the vault, brokered by default with explicit release; ADR-177 per-session instances, instance stop and per-instance energy);
  - `cross-cutting/workload-containers.md` (workload type `agent`);
  - `mcp-gateway.md` (run tokens on `/mcp`, approval under run tokens);
  - `security-auth-rbac.md` (run tokens, `agent_access`, vault rights, risks);
  - `telemetry-usage-observability.md` (`agent_session_id`, `session_source=agent`, per-instance energy);
  - `agent-runtime-manager.md` (feature list, 0.38.0);
  - `reference/data-model.md`, `reference/api-surface.md`, `reference/openapi.yaml`, `reference/config-env.md` (`OP_AI_GATEWAY_BROKER_MAX_BYTES`);
  - `11-risks-and-technical-debt.md` (unrestricted egress until #528; released secrets; instance loss until #509);
  - `12-glossary.md` (ACP, session hub, run token, vault entry, broker, release);
  - the masking of on-demand released values in the container's stderr log: implement it if the router can take a per-session mask update, otherwise record it as a known gap in `11-risks-and-technical-debt.md`;
  - `docs/architecture/README.md` index.

- [ ] **Step 1: Write** the chapter from the spec and the as-built code. Every value in the docs must match the code (defaults, codes, routes). Note the verified Codex tool-timeout key from Task 13.
- [ ] **Step 2: Run** `bash scripts/check-docs.sh`. Expected: only the known `docs/superpowers` reference failure.
- [ ] **Step 3: Commit** `docs: agent workloads architecture, ADR-174 to ADR-177`

### Task 20: End-to-end verification with a real process

**Files:**
- Create: `gateway/backend/internal/gateway/agent_e2e_test.go` (build tag `e2e_agent`, or a `-run` guarded test), `internal/acphub/testdata/stub-acp-agent/main.go` (a stub ACP agent binary: echoes the prompt as agent chunks, issues one permission request, makes one `/v1/chat/completions` call and one `/mcp` call with the run token, and clones through the git broker against a local git http-backend)

**Interfaces:**
- Consumes: everything above.

- [ ] **Step 1: Write the test.** Bring up:
  - the gateway (memory store) with the module on, a workload server whose ServerAgent (0.38.0) runs the stub as an agent instance (use the existing real-process test harness the MCP e2e used, or a fake router that execs the stub on `/stdio`);
  - a template with a repo on a local `git http-backend`, and a vault `git` entry with `allow_private_address`.

  Assert:
  1. The portal chat starts a session (state `ready`, the clone reached the http-backend with the Basic credential, the stub never saw it).
  2. A prompt streams chunks over SSE, and the permission card answered through the API reaches the stub.
  3. The stub's `/v1` and `/mcp` calls appear in `usage_events` / `mcp_tool_calls` with `agent_session_id`.
  4. An external `/acp` client (`op-acp` built from Task 15, driven by the test) `session/load`s the same session, sees the replay, and its prompt reaches the stub.
  5. Stop → the instance DELETE reached the router and the run token is refused.
- [ ] **Step 2: Run** `go test ./internal/gateway/ -run TestAgentEndToEnd -tags e2e_agent -count=1`. Expected: PASS.
- [ ] **Step 3: Commit** `test: end-to-end agent session through the hub, brokers and external ACP`
