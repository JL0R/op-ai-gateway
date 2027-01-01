# #592 Instance Count Implementation Plan

> **For agentic workers:** REQUIRED SUB-SKILL: Use superpowers:subagent-driven-development (recommended) or superpowers:executing-plans to implement this plan task-by-task. Steps use checkbox (`- [ ]`) syntax for tracking.

**Goal:** Instanced workload definitions (agent, per-user MCP) show `ready` and their active instance count instead of `stopped`/`unknown`.

**Architecture:** The gateway composes the effective state. A shared helper counts active instances from the agent's existing report; one composition function turns an instanced definition's `stopped` (reason `""`/`idle`) into `ready`; the container DTO and the manager-view agent template DTO carry `instances_running`. The portal renders the new state and count.

**Tech Stack:** Go (gateway/backend, package `internal/portal`), React/TypeScript (gateway/frontend), OpenAPI YAML + Markdown docs.

**Spec:** `docs/superpowers/specs/2027-01-01-592-agent-instance-count-design.md`

## Global Constraints

- No ServerAgent change, no store migration.
- Keep the change additive: a parallel branch (#591) edits the same DTOs/views; add fields/keys, do not reorder or rename existing ones.
- Active instance states are exactly `pulling`, `starting`, `running`.
- `ready` only when: instanced, gateway precheck clear, agent reports `stopped` with reason `""` or `idle`. Every other report stays as reported.
- `UsableAgentTemplates` (and the non-manager `GetAgentTemplate` path) never carries `instances_running`.
- Translations: DE and EN together in `gateway/frontend/src/i18n.ts`.
- Commits: English, substantive body, no Claude attribution / co-author trailer.
- Go: must pass `golangci-lint fmt --diff` and `golangci-lint run` (gofumpt, gocritic) in `gateway/backend`.
- Frontend: `npm test`, `npm run build`, `npm run lint`, `npm run format:check`.

## Review Focus

1. A per-user MCP definition whose MCP server settings cannot be read or that has no MCP server yet → treated as not instanced (no count, plain `stopped`); unparsable settings give no error (a store read error still propagates, as elsewhere in the DTO). Test in Task 1.
2. An instanced definition under `force_stopped` / `manual` with instances still `stopping` → state stays `stopped`+reason, count 0 (stopping does not count). Test in Task 1.
3. An instanced definition the agent has not reported yet → `unknown`, `instances_running` = 0 (non-nil). Test in Task 1.
4. The non-manager template path never leaks a count (`UsableAgentTemplates`, `GetAgentTemplate` for a mere user) — JSON field absent. Test in Task 2.
5. A template whose gateway precheck fails (agent offline, agent_unsupported) keeps that state; the report is not layered on. Test in Task 2.

---

### Task 1: Instance helper, `ready` composition, container DTO

**Files:**
- Modify: `gateway/backend/internal/portal/service_workload_servers.go` (helper next to `parseWorkloadInstances`)
- Modify: `gateway/backend/internal/portal/service_workload_containers.go` (state const, DTO field, `applyContainerStatus`, `workloadContainerDTO`, new `workloadInstanced`)
- Test: `gateway/backend/internal/portal/service_workload_servers_test.go`, `gateway/backend/internal/portal/service_workload_containers_test.go`

**Interfaces:**
- Produces:
  - `func WorkloadInstancesRunning(st *WorkloadContainerStatus) int` — exported (so #591 and `internal/gateway` can reuse it); nil → 0; counts instances whose state is `pulling`/`starting`/`running`.
  - `const containerStateReady = "ready"`
  - `func (s *Service) workloadInstanced(ctx context.Context, c routing.WorkloadContainer) (bool, error)` — true for `routing.WorkloadTypeAgent`; for `mcp` delegates to `workloadPerUser`; else false.
  - `func applyContainerStatus(dto *WorkloadContainerDTO, st *WorkloadContainerStatus, instanced bool)` — existing behaviour plus: when instanced, `dto.InstancesRunning = ptr(WorkloadInstancesRunning(st))` (0 when st nil), and `stopped` with reason `""`/`idle` becomes `ready` with reason `""`.
  - `func instancedState(state, reason string) (string, string)` — the pure rule (`stopped`+`""`/`idle` → `ready`,`""`; else unchanged), reused by Task 2.
  - `WorkloadContainerDTO.InstancesRunning *int \`json:"instances_running,omitempty"\`` (add after `MemoryBytes`).

- [ ] **Step 1: Write failing tests**
  - `TestWorkloadInstancesRunning` (table): nil → 0; instances `[running, starting, pulling, stopping, stopped, crashed, backoff]` → 3; empty → 0.
  - `TestInstancedState` (table): `stopped/""`→`ready/""`; `stopped/idle`→`ready/""`; `stopped/force_stopped`, `stopped/manual`, `stopped/docker_not_usable`, `not_permitted/not_permitted`, `running/""` unchanged.
  - `TestWorkloadContainerDTOInstancedDefinition` (pattern of `TestWorkloadContainerDTOMergesAgentStatus`, or `newMcpContainerFixture` if simpler to get an agent-type and a per-user MCP container):
    - agent-type container, report `stopped`/"" with instances `[running, running, starting, stopping]` → `State=="ready"`, `Reason==""`, `*InstancesRunning==3`.
    - same, report `stopped`/`force_stopped`, instances `[stopping]` → `State=="stopped"`, `Reason=="force_stopped"`, `*InstancesRunning==0`.
    - same, unreported → `State=="unknown"`, `InstancesRunning` non-nil and `0`.
    - pinned generic container reported `stopped` → `State=="stopped"`, `InstancesRunning==nil`; JSON of the DTO has no `instances_running` key.
    - per-user MCP container (MCP server identity `per_user`) reported `stopped`/`idle` with one running instance → `ready`, `1`.
    - mcp container with no MCP server yet → not instanced: `stopped`, nil.

- [ ] **Step 2: Run, expect FAIL** — `cd gateway/backend && go test ./internal/portal -run 'TestWorkloadInstancesRunning|TestInstancedState|TestWorkloadContainerDTOInstancedDefinition' -count=1` → compile errors / failures.

- [ ] **Step 3: Implement** as in Interfaces. In `workloadContainerDTO` compute `instanced` once (only needed inside the `State == containerStateUnknown` branch, but the count must be `0`-non-nil even when unreported — so call it there). Update the doc comment of `containerStatusActive`'s neighbour is not needed; update `applyContainerStatus`'s doc comment and the `State` field comment on the DTO (mention `ready`). Existing callers of `applyContainerStatus` get `instanced`.

- [ ] **Step 4: Run, expect PASS** — same command, then `go test ./internal/portal -count=1`.

- [ ] **Step 5: Commit** — `feat(portal): count running instances and show instanced definitions as ready (#592)` with a body explaining the rule and naming `WorkloadInstancesRunning` as the reusable helper.

### Task 2: Agent template state and manager-view count

**Files:**
- Modify: `gateway/backend/internal/portal/service_agent_templates.go` (`AgentTemplateDTO`, `agentTemplateState`, `agentTemplateDTO`)
- Test: `gateway/backend/internal/portal/service_agent_templates_test.go`

**Interfaces:**
- Consumes: `WorkloadInstancesRunning`, `instancedState`, `reportedContainerStatus(caps, id)`, `containerStateUnknown`.
- Produces: `AgentTemplateDTO.InstancesRunning *int \`json:"instances_running,omitempty"\`` (after `Reason`); `agentTemplateState` returns `(state, reason string, running int, err error)` — after the precheck and the `agentWorkloadSupported` check leave `unknown`, it takes `reportedContainerStatus(s.workloadCapsOf(server.ID), c.ID)`: nil → `unknown`; else `instancedState(st.State, st.Reason)` and `running = WorkloadInstancesRunning(st)`. An agent container is always instanced. `agentTemplateDTO` sets `InstancesRunning = &running` only when `detail` is true (manager view).

- [ ] **Step 1: Write failing tests**
  - `TestAgentTemplateStateLayersAgentReport` (fixture `newAgentTemplateFixture`, features docker + workload_agent, agent present): create template; note caps with the template's container reported `stopped`/"" and instances `[running, running, stopped]` →
    - `GetAgentTemplate` as manager (`x.wlCM`): `State=="ready"`, `Reason==""`, `*InstancesRunning==2`.
    - `ListAgentTemplates` (manager list) entry: same count.
    - `UsableAgentTemplates(x.ctx, <a user principal that may only use it>)`: `State=="ready"`, `InstancesRunning==nil`; `json.Marshal` has no `instances_running`.
    - report `stopped`/`force_stopped` → manager sees `stopped`/`force_stopped`, count 0.
  - Extend `TestAgentTemplateStateReportsUnsupportedAgent`: no report → manager `GetAgentTemplate` still `unknown` and `*InstancesRunning==0`; offline agent with a report present → `agent_offline` (report ignored).

- [ ] **Step 2: Run, expect FAIL** — `go test ./internal/portal -run 'TestAgentTemplateState' -count=1`.

- [ ] **Step 3: Implement** as in Interfaces; update the doc comments of `agentTemplateState` and the `State` field.

- [ ] **Step 4: Run, expect PASS** — then `go test ./internal/portal ./internal/gateway -count=1`.

- [ ] **Step 5: Commit** — `feat(portal): agent templates read the agent's report and count active sessions (#592)`.

### Task 3: Portal UI

**Files:**
- Modify: `gateway/frontend/src/api/workloadContainers.ts` (`'ready'` in the agent-state union and in `WORKLOAD_CONTAINER_STATES`; `instances_running?: number` on the container type)
- Modify: `gateway/frontend/src/api/agents.ts` (`instances_running?: number` on `AgentTemplate`, with a comment: manager views only)
- Modify: `gateway/frontend/src/components/shared/workloadContainerLabels.ts` (`ready` entry)
- Modify: `gateway/frontend/src/i18n.ts` (DE + EN)
- Modify: `gateway/frontend/src/components/WorkloadContainersView.tsx`, `gateway/frontend/src/components/AgentsView.tsx` (badge `ready` → `'active'`; count beside the chip)
- Test: `gateway/frontend/src/components/WorkloadContainersView.test.tsx`, `gateway/frontend/src/components/AgentsView.test.tsx`

**Interfaces:**
- Consumes: JSON `state: 'ready'`, `instances_running` (absent for single-instance definitions / non-manager templates).
- Produces i18n keys: `workloadContainerStateReady` (DE `Bereit`, EN `Ready`), `workloadContainerStateHintReady` (DE `Die Definition startet pro Nutzer bzw. Session eine eigene Instanz; sie selbst läuft nie.`, EN `The definition starts one instance per user or session; it never runs itself.`), `workloadContainerInstancesRunning: (n: number) => string` (DE `1 Instanz` / `${n} Instanzen`, EN `1 instance` / `${n} instances`).

- [ ] **Step 1: Write failing tests**
  - WorkloadContainersView: a row with `state: 'ready', instances_running: 3` shows `Ready` and `3 instances`; a row with `state: 'stopped'` and no `instances_running` shows no instance text; a row `state: 'stopped', reason: 'force_stopped', instances_running: 0` shows no instance text (count shown only when the field is present and > 0, or when state is `ready`: `ready` with 0 shows `0 instances`).
  - AgentsView: template `state: 'ready', instances_running: 2` → state cell (`agent-state-<id>`) contains `Ready` and `2 instances`; without the field → no instance text.

- [ ] **Step 2: Run, expect FAIL** — `cd gateway/frontend && npx vitest run src/components/WorkloadContainersView.test.tsx src/components/AgentsView.test.tsx`.

- [ ] **Step 3: Implement.** Render the count as a small secondary `Typography`/caption next to the `StatusChip` in the existing state cell, same element type the cell already uses for the reason line. Rule: show when `instances_running !== undefined && (state === 'ready' || instances_running > 0)`.

- [ ] **Step 4: Run, expect PASS**, then `npm test`, `npm run build`, `npm run lint`, `npm run format:check`.

- [ ] **Step 5: Commit** — `feat(portal-ui): show ready and the instance count of instanced definitions (#592)`.

### Task 4: Canonical docs

**Files:**
- Modify: `docs/architecture/cross-cutting/workload-containers.md` (effective-state precedence table/section near line 190: the `ready` step for instanced definitions; §4.5 Status bullet: the gateway counts active instances → `instances_running`)
- Modify: `docs/architecture/cross-cutting/agent-workloads.md` (template state now layers the report; manager views carry `instances_running`; usable list does not)
- Modify: `docs/architecture/reference/api-surface.md` (workload container DTO + agent template DTO fields/state)
- Modify: `docs/architecture/reference/openapi.yaml` (state description at `/api/portal/workload-containers` ~line 7276 and the container/template schemas: `ready`, `instances_running`)

- [ ] **Step 1:** Edit the four files (name `WorkloadInstancesRunning` where the gateway mechanism is described; state that no agent change is involved).
- [ ] **Step 2:** `make lint-docs` from the repo root → passes.
- [ ] **Step 3: Commit** — `docs: instanced definitions read ready with their instance count (#592)`.
