# OnPrem AI Gateway — Architecture Documentation

This is the canonical, self-contained architecture documentation for **OnPrem AI
Gateway** (short form: **OP AI Gateway**). It follows the
[arc42](https://arc42.org) template and is the single source of truth for how the
system is built and why.

OnPrem AI Gateway is a Linux-first, cross-platform, self-hostable **AI gateway
portal**. It routes AI client requests — OpenAI-compatible, Anthropic-compatible,
Codex, Claude Code, and a built-in portal chat — by public model name and API
flavor through operator-managed model mappings to AI servers running Ollama,
llama.cpp, or vLLM, scoring candidates by live host telemetry. Around that core it
provides authentication and RBAC, usage/cost/energy analytics, an optional
encrypted payload capture, a multi-platform reporting agent, a NetBird mesh
integration with gateway-managed mTLS, and a themable bilingual portal. It is free
software licensed under **AGPL-3.0-only**.

## How to read this

```mermaid
flowchart TD
    A["01 Introduction & Goals"] --> B["02 Constraints"]
    B --> C["03 Context & Scope"]
    C --> D["04 Solution Strategy"]
    D --> E["05 Building Block View"]
    E --> F["06 Runtime View"]
    F --> G["07 Deployment View"]
    G --> H["08 Cross-cutting Concepts"]
    H --> I["09 Architecture Decisions"]
    I --> J["10-12 Quality · Risks · Glossary"]
    H --> K["Reference: Config · API · Data Model"]
```

## Contents

### Core (arc42)
1. [Introduction & Goals](01-introduction-and-goals.md) — purpose, quality goals, stakeholders
2. [Constraints](02-constraints.md) — technical and organizational constraints
3. [Context & Scope](03-context-and-scope.md) — system context and external interfaces
4. [Solution Strategy](04-solution-strategy.md) — the load-bearing strategic decisions
5. [Building Block View](05-building-block-view.md) — containers and components (C4)
6. [Runtime View](06-runtime-view.md) — key runtime scenarios (sequence diagrams)
7. [Deployment View](07-deployment-view.md) — how it is deployed and operated

### 8. Cross-cutting Concepts
- [Security, Authentication & Authorization](cross-cutting/security-auth-rbac.md)
- [Persistence](cross-cutting/persistence.md)
- [Routing & Model Selection](cross-cutting/routing-and-model-selection.md)
- [External Vendor Accounts ("Anbieter")](cross-cutting/external-vendor-accounts.md)
- [Agent-Managed Model Runtime](cross-cutting/agent-runtime-manager.md)
- [Telemetry, Usage Analytics & Observability](cross-cutting/telemetry-usage-observability.md)
- [Networking & Mesh (NetBird)](cross-cutting/networking-mesh.md)
- [Certificates & TLS](cross-cutting/certificates-tls.md)
- [API Compatibility & Inference](cross-cutting/compatibility-and-inference.md)
- [Theming & Internationalization](cross-cutting/theming-and-i18n.md)
- [Licensing & Third-Party Notices](cross-cutting/licensing.md)
- [Configuration](cross-cutting/configuration.md)
- [Storage Servers (roles, rights, catalog, transfer document, uploads, Hugging Face import, copy jobs, install ledger, installed binaries and packages, drift)](cross-cutting/storage-servers.md)
- [Storage Mirror (pull-through cache for pypi, Hugging Face, plain files, apt archives, OCI registries, npm registries, Maven repositories and conda channels on storage servers, keys, forwarder, client configuration, prefill, `mirror-setup`, cache browser, sync between storage servers)](cross-cutting/storage-mirror.md)
- [Workload Servers (the `workload` role and its right, module switch, kinds, the agent's local opt-ins and host detection, effective state per kind, the isolation policy)](cross-cutting/workload-servers.md)
- [Workload Containers (container definitions and rights, the workload document, the agent's workload runtime and image policy, the workload router, container URLs, logs, container energy, persistent volumes, VM isolation)](cross-cutting/workload-containers.md)
- [MCP Gateway (the `/mcp` endpoint on the official MCP SDK, both protocol eras, aggregation with `<slug>_<tool>`, the effective server set, rate limit, call record, list changes on listen streams, in-process tools, the built-in web search server, container servers and the users' credentials)](cross-cutting/mcp-gateway.md)
- [Agent Workloads (agent templates, the ACP session hub and its portal chat, run tokens with address binding, MCP approval for agents, the credential vault with git and HTTP brokers and explicit release, the external `/acp` endpoint and `op-acp`, task runs, per-session usage and energy)](cross-cutting/agent-workloads.md)
- [File Areas (encrypted chunk store and compare-and-swap journal on storage servers, per-area keys and what storage sees, conflict copies, compaction, retention and garbage collection, placement and quotas, the module switch, deletion and purge, portal chats never captured)](cross-cutting/file-areas.md)
- [Workload Images (container images as storage packages: the reserved reference host `op-images.invalid`, the storage kind `image` as a canonical OCI layout, archive upload and verification, the catalog and its latest, retention, the rollout onto workload servers with predicted refusals, the copy of the host's platform and its local import into Docker or the VM backend, held images and collection, the per-server states and the matrix, switching definitions between versions with a preview, rollback, auto-update behind an idle gate and auto-rollback, the reference build packed by the agent-builder, its automatic import onto the image storage servers and the pre-copy, the API and the portal view)](cross-cutting/workload-images.md)
- [Architecture Tests](cross-cutting/architecture-tests.md)
- [Development Tooling & Quality Gates](cross-cutting/development-and-quality.md)

### 9-12
- [Architecture Decisions (ADR log)](09-architecture-decisions.md)
- [Quality Requirements](10-quality-requirements.md)
- [Risks & Technical Debt](11-risks-and-technical-debt.md)
- [Glossary](12-glossary.md)

### Reference
- [Configuration & Environment Variables](reference/config-env.md)
- [HTTP API Surface](reference/api-surface.md) (machine-readable: [openapi.yaml](reference/openapi.yaml))
- [Data Model](reference/data-model.md)

## Repository shape (orientation)

- `gateway/backend/` — the Go module `op-ai-gateway` (`cmd/gateway` entry point,
  `internal/*` packages).
- `gateway/frontend/` — the React + TypeScript + Vite portal (served under
  `/portal/`).
- `gateway/e2e/` — Playwright end-to-end suites.
- `gateway/deploy/` — Dockerfiles, `docker-compose*.yml`, `k8s/`, `nginx/`,
  and the deployable `themes/` directory.
- `server-agent/` — the standalone reporting agent (Go module
  `op-ai-server-agent`), which imports nothing from the gateway.
