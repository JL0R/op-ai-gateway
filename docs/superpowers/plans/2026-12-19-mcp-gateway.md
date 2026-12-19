# MCP Gateway Implementation Plan

> **For agentic workers:** REQUIRED SUB-SKILL: Use superpowers:subagent-driven-development (recommended) or superpowers:executing-plans to implement this plan task-by-task. Steps use checkbox (`- [ ]`) syntax for tracking.

**Goal:** Make the gateway an MCP gateway: a bearer-authenticated, aggregating `/mcp` endpoint with per-token server selection, two built-in servers (web search, images), hosted web search for local models, operator-defined MCP servers in containers, tool calling in the portal chat, and an OAuth browser login for MCP clients — in one pull request.

**Architecture:** A new package `internal/mcpgw` terminates MCP with the official Go SDK in one stateless handler and is the only importer of the SDK. It gets narrow interfaces from `internal/gateway` (auth, effective set, image relay, router access, JWT minting) and never imports `gateway` or `portal`. Built-ins live in `internal/mcpgw/websearch` and `internal/mcpgw/images`. Shared leaves are `internal/safefetch` (public-address dialer), `internal/mcpconf` (settings, domain filter, public base URL), `internal/imagewire` (image helpers moved out of `gateway`) and `internal/mcpjwt` (ES256 JWT/JWKS). Grants and token settings live in the existing store/portal layers. The chat tool loop and the hosted-search loop call `mcpgw` in-process.

**Tech Stack:** Go 1.25 backend (`github.com/modelcontextprotocol/go-sdk` v1.9.x, `golang.org/x/net/html`, `golang.org/x/net/idna`), SQLite + PostgreSQL stores plus MemoryStore, Go server-agent (Docker Engine API), React/TypeScript portal (vitest), nginx edge.

**Spec:** `docs/superpowers/specs/2026-12-19-mcp-gateway-core-design.md` (§1–§19). Executors read the spec section a task cites before starting it. The code map that seeded the anchors below is `.superpowers/mcp-recon.md`. BE = `gateway/backend/internal`, FE = `gateway/frontend/src`, AG = `server-agent/internal`.

## Global Constraints

- Never commit to or merge into `main`. All work stays on `feat/workload-mcp-gateway`. One squash-merged PR.
- Commit messages and all repo-facing text (PR, issues, code comments, docs) are in English. No Claude or co-author mention in commits or the PR. Before every push, check with `git log --format=%B origin/main..HEAD | grep -i claude`, which must print nothing.
- No plaintext secrets at rest, in logs or in API responses. Secret values in `settings` JSON, user credentials and signing keys are stored with `capture.SealSecret` (`enc:`) and opened only at use time. DTOs expose `*_set: bool` only. Decode errors of bodies that may carry secrets are never echoed (copy `decodeWorkloadContainerBody`, `BE/gateway/portal_workload_container_endpoints.go:52`).
- Every new portal text has DE and EN entries in `FE/i18n.ts` (typed parity via `PortalMessages`). Every new error code gets a label in `errorLabelByCode` (`FE/components/shared/format.ts:7`).
- Go gates, run per touched module (`gateway/backend`, `server-agent`, `gateway-connect` if touched): `golangci-lint fmt --diff` (empty output) and `golangci-lint run` (0 issues), `go vet ./...`, `go test ./...`.
- Store or migration tasks also run the postgres leg: `OP_AI_GATEWAY_TEST_POSTGRES_DSN=postgres://postgres:postgres@127.0.0.1:55432/wl_test?sslmode=disable go test ./internal/store/... ./internal/portal/...`. The local container `op-test-pg` serves that DSN; never start or stop containers yourself, and ask the controller if it is unreachable. The leg skips silently without the DSN.
- Run archtest explicitly after any new package or import: `cd gateway/backend && go test ./internal/archtest/ -run 'TestAllowlistFrozen|TestForbiddenEdges' -v`, and in `server-agent` too for agent tasks. Add exactly the edges the task introduces; the allowlist is frozen both ways.
- After any change to `routing.Store` or `portal.API`: `cd gateway/backend && go generate ./internal/tracing/... ./internal/portal/...`, then `git status --short` must show no diff beyond the regenerated files, and a second run must produce no diff.
- Frontend gates (`cd gateway/frontend`): `npm run build`, `npm run lint`, `npm run format:check`, `npm test`. The TS lib predates ES2023: no `findLast`, `toSorted`, `toReversed` or `Array.prototype.with`.
- Docs: `make lint-docs` passes. Never cite `docs/superpowers` paths in code or `docs/architecture`. Every new doc is reachable from `docs/architecture/README.md`.
- Agent changes bump `const Version` in `AG/agent/agent.go` once for the branch: `0.36.1` → `0.37.0` (MINOR, for the new feature flag `workload_mcp`, `Since: "0.37.0"`).
- Migrations are appended to `BE/store/migrate.go` from **147** upward, one per task that needs schema (147, 148, 149, 150, 151, 152, in task order). Before the final push, **merge** origin/main (never rebase or force-push) and renumber if `main` gained migrations. ADRs are appended to `docs/architecture/09-architecture-decisions.md` from **ADR-164** upward, in task order. Check the highest number on origin/main before finalizing.
- `docs/superpowers/**` and `docs/implementation-status.md` never reach `main`. Task 30 folds durable content into `docs/architecture/` and deletes them.
- Spec-wide values: SDK `github.com/modelcontextprotocol/go-sdk` v1.9.x, pinned to an exact version in `go.mod`. `mcp_access` defaults to `none` for every token, existing ones included. `mcp_enabled` defaults to off. `/mcp*` is bearer-only (no cookie, no `x-api-key`). Server info name is `op-ai-gateway-mcp`.
- `mcp_enabled = off` disables every MCP use: the `/mcp*` endpoint, the in-process `ListTools`/`CallTool`/`CallServerTool` (chat tools) and hosted web search (decision D1). Pinned by tests in Task 5 and Task 13.
- Every new error sentinel gets a row in `BE/gateway/error_map.go` (or the endpoint's own error table) in the task that introduces it.
- `safefetch` reaches loopback only through the test-only package `safefetchtest` (Task 1). No production package imports it (archtest).

## Review Focus

1. **URL edge forms in the filter and fetch:** userinfo URLs (`https://allowed.example@evil.example/`), a trailing-dot host (`EXAMPLE.com.`), mixed-case or punycode/Unicode hosts, `%2e%2e` path segments against a path-prefix entry, and a port on an allowlisted host. A reasonable person expects these to be normalised before matching: userinfo is refused (`invalid_url`), a trailing dot is stripped, the case is folded, the host is matched in IDNA form, and the path is matched after cleaning. Pinned in Task 1 (`TestSafefetchRefusesUserinfo`) and Task 7 (`TestFilterEdgeForms`).
2. **Revocation while a stream is open:** a token is disabled, its `mcp_access` is set to `none`, its grant is unlinked, or `mcp_enabled` is switched off while a 2026-07-28 `subscriptions/listen` stream or a long SSE response is open. The stream should end within one re-check interval. Pinned in Task 6 (`TestMCPStreamEndsOnRevocation`, five sub-cases).
3. **Concurrent first use of a per-user instance:** two parallel tool calls by the same user to a `per_user` server whose instance does not exist yet. Both should succeed, the agent should create exactly one instance, and the gateway should retry only once on `409 instance_env_required`. Pinned in Task 16 (`TestRouterConcurrentInstanceCreateOnce`) and Task 20 (`TestPerUserRetryOnceOnEnvRequired`).
4. **A misbehaving model in the hosted-search loop:** the local model calls `web_search` with empty or invalid JSON arguments, repeats the same query, or the client disconnects mid-loop. The model should get the tool error back as the tool result. The loop stays bounded by the 5-search cap. Exactly one usage row is written, with the summed tokens, and the status is `canceled` on disconnect. Pinned in Task 13 (`TestHostedSearchBadArgumentsAndDisconnect`).
5. **Racing chat mutations around approvals:** approvals are posted twice (a double click), a new user message is sent while an approval is pending, or the chat is deleted while a tool round runs. Exactly one continuation run should start (the second POST gets `409 chat.no_pending_approval`). Pending calls are stored as `denied_by_user`. A deleted chat ends the run without a resurrected document. Pinned in Task 25 (`TestApprovalRaces`).

## File Structure

| Unit | Responsibility |
|---|---|
| `BE/safefetch/` | resolve-once/check/dial-pinned HTTP client, per-hop URL hook, redirect cap (leaf) |
| `BE/mcpconf/` | kinds, settings structs + validation + defaults, domain normalisation and filter, secret merge, `PublicBaseURL` (leaf) |
| `BE/imagewire/` | image response parsing helpers shared by `gateway` and `mcpgw/images` (leaf) |
| `BE/mcpjwt/` | ES256 key generation, JWT signing and verification, JWKS rendering (leaf) |
| `BE/mcpgw/` | SDK handler, principal, naming, effective-set dispatch, rate limits, call record, list-change fan-out, in-process API, remote (container) client |
| `BE/mcpgw/websearch/` | providers (SearXNG, Brave, DuckDuckGo), `web_search`, `web_fetch`, HTML→Markdown |
| `BE/mcpgw/images/` | `generate_image`, `edit_image`, image ids, multipart builder |
| `BE/routing/mcp_servers.go`, `BE/store/sqlite_mcp*.go`, `BE/routing/memory_store_mcp_servers.go` | persistence |
| `BE/portal/service_mcp_*.go` | management, grants, effective set, token access, credentials, signing keys, OAuth |
| `BE/gateway/mcp_*.go`, `hosted_search*.go`, `chat_runs_tools.go`, `oauth_*.go` | HTTP mounting, adapters, loops, OAuth endpoints |
| `AG/wlrt/` | router header move, per-user instances, stdio relay; `AG/wlrt/docker/` Attach |
| `FE/api/mcp*.ts`, `FE/components/Mcp*.tsx`, `FE/components/chat/*` | portal |
| `docs/architecture/cross-cutting/mcp-gateway.md` | new chapter (created in Task 5, extended by every later task) |

---

## Phase A — Step 1: core and built-ins (spec §1–§11)

### Task 1: SDK dependency, `safefetch`, SDK confinement

Spec: §4.2 (SDK), §5.4, §10. ADR-164.

**Files:**
- Modify: `gateway/backend/go.mod`, `gateway/backend/go.sum`, `THIRD-PARTY-NOTICES.md` (regenerate only)
- Create: `BE/safefetch/safefetch.go`, `BE/safefetch/addr.go`, `BE/safefetch/safefetch_test.go`, `BE/safefetch/addr_test.go`, `BE/safefetch/safefetchtest/safefetchtest.go`
- Modify: `BE/archtest/arch_test.go` (`allowedDeps` L49, `TestForbiddenEdges` L238)
- Docs: `docs/architecture/cross-cutting/licensing.md` §3 (name the SDK under Permissive, MIT→Apache-2.0), `docs/architecture/cross-cutting/architecture-tests.md` (SDK confinement row, `safefetch` leaf row), `docs/architecture/09-architecture-decisions.md` (ADR-164 "Web fetch and image URL inputs reach only public addresses, pinned against rebinding")

**Interfaces:**
- Produces (`package safefetch`):
  - `type Resolver interface { LookupNetIP(ctx context.Context, network, host string) ([]netip.Addr, error) }` (`net.DefaultResolver` satisfies it)
  - `type Options struct { Resolver Resolver; DenyAddrs []netip.Addr; Timeout time.Duration; MaxRedirects int; MaxBytes int64; UserAgent string; CheckURL func(*url.URL) error; RootCAs *x509.CertPool }`. `MaxBytes > 0` wraps the response body in `LimitBody` (reads fail with `ErrTooLarge`); `0` means no cap (callers that want truncation, such as `web_fetch`, read with their own `io.LimitReader`). `RootCAs` replaces the system roots for the TLS handshake (nil in production; the CIMD test needs it).
  - `func NewClient(o Options) *http.Client`: no cookie jar, no proxy (`Proxy: nil`), a custom `DialContext` that dials only checked addresses, and a `RoundTripper` wrapper that runs the scheme, userinfo and `CheckURL` checks on every request, including the first hop. `CheckRedirect` only enforces the hop count (`MaxRedirects`); the address rule runs in the dialer on each hop.
  - `func CheckAddr(a netip.Addr, deny []netip.Addr) error`
  - `func OwnAddrs(listenAddrs []string) []netip.Addr`: unspecified binds expand via `net.InterfaceAddrs()`.
  - `func LimitBody(r io.Reader, max int64) io.Reader` returns `ErrTooLarge` past `max`.
  - Errors: `ErrAddressNotPublic` (`"address_not_public"`), `ErrTooManyRedirects` (`"too_many_redirects"`), `ErrSchemeNotAllowed` (`"invalid_url"`), `ErrInvalidURL` (`"invalid_url"`), `ErrTooLarge` (`"too_large"`). `CheckURL` errors are wrapped (`%w`) so the caller can match them with `errors.Is`.
  - `package safefetchtest` (test-only seam): `func LoopbackOptions(o safefetch.Options, rootCAs *x509.CertPool) safefetch.Options` returns `o` with the address rule relaxed to loopback and `RootCAs` set, through an exported but documented-internal hook in `safefetch`. Production callers never see it; spec §5.4 ("connects to exactly the checked address") holds for every production caller. Websearch, images and CIMD tests use it.

- [ ] **Step 1: Write the failing tests**

```go
func TestCheckAddrRefusesEveryNonPublicClass(t *testing.T) {
	for _, s := range []string{"127.0.0.1", "::1", "0.0.0.0", "::", "169.254.1.1", "fe80::1",
		"224.0.0.1", "ff02::1", "255.255.255.255", "10.1.2.3", "172.16.0.1", "192.168.1.1",
		"fc00::1", "fd12::1", "100.64.0.1", "100.127.255.254", "192.0.2.1", "198.51.100.1",
		"203.0.113.1", "2001:db8::1", "198.18.0.1", "::ffff:10.0.0.1", "::ffff:127.0.0.1",
		"64:ff9b::a00:1" /* NAT64 → 10.0.0.1 */, "64:ff9b::7f00:1", "2001:2::1" /* IPv6 benchmarking */, "3fff::1" /* IPv6 documentation, RFC 9637 */} {
		if !errors.Is(CheckAddr(netip.MustParseAddr(s), nil), ErrAddressNotPublic) { t.Errorf("%s allowed", s) }
	}
	if CheckAddr(netip.MustParseAddr("93.184.216.34"), nil) != nil { t.Fatal("public refused") }
	own := netip.MustParseAddr("93.184.216.35")
	if !errors.Is(CheckAddr(own, []netip.Addr{own}), ErrAddressNotPublic) { t.Fatal("own listener allowed") }
}
func TestSafefetchDialsExactlyTheCheckedAddress(t *testing.T) // stub resolver answers public then (2nd call) 127.0.0.1; assert resolver called once per hop and the dialed IP == the first answer (rebinding defeated); Host header and TLS SNI == original host
func TestSafefetchRefusesIfAnyAddressIsPrivate(t *testing.T) // resolver returns [public, 10.0.0.1] → ErrAddressNotPublic
func TestSafefetchRedirectHopsAreChecked(t *testing.T) // hop 2 → http://127.0.0.1/ → ErrAddressNotPublic; 6 redirects with MaxRedirects 5 → ErrTooManyRedirects; ftp:// → ErrSchemeNotAllowed; CheckURL error is errors.Is-matchable
func TestSafefetchRefusesUserinfo(t *testing.T) // https://a.example@b.example/ → ErrInvalidURL on the first hop (RoundTripper wrapper) and on a redirect hop
func TestSafefetchSendsNoCookiesOrProxyHeaders(t *testing.T) // server asserts no Cookie, no Forwarded/X-Forwarded-*, UA == Options.UserAgent
func TestSafefetchMaxBytes(t *testing.T) // MaxBytes 10 and an 11-byte body → reading the body yields ErrTooLarge; MaxBytes 0 → no cap
func TestSafefetchtestLoopbackAndRootCAs(t *testing.T) // an httptest TLS server on loopback is reachable only through safefetchtest.LoopbackOptions(o, pool) (with RootCAs the handshake succeeds); the same Options without it → ErrAddressNotPublic
```

The tests talk to an `httptest.Server` on loopback, which the address rule would refuse. They build their client through `safefetchtest.LoopbackOptions` (stub resolver maps test host names to the loopback server). Production code has no way to relax the rule: the hook is reachable only through `safefetchtest`, and archtest forbids any production import of it (Step 4).

- [ ] **Step 2: Run and see them fail.** Run `cd gateway/backend && go test ./internal/safefetch/`. Expected: FAIL (package missing).
- [ ] **Step 3: Implement `safefetch`.** Deny prefixes: `0.0.0.0/8`, `127.0.0.0/8`, `169.254.0.0/16`, `224.0.0.0/4`, `240.0.0.0/4` (covers broadcast), `10.0.0.0/8`, `172.16.0.0/12`, `192.168.0.0/16`, `100.64.0.0/10`, `192.0.0.0/24`, `192.0.2.0/24`, `198.18.0.0/15`, `198.51.100.0/24`, `203.0.113.0/24`, `::/128`, `::1/128`, `fe80::/10`, `ff00::/8`, `fc00::/7`, `2001:db8::/32`, `2001:2::/48`, `3fff::/20`. For `::ffff:0:0/96`, unmap and re-check. For `64:ff9b::/96` and `64:ff9b:1::/48`, re-check the embedded IPv4. The dialer resolves once per hop, checks all answers, then dials the first checked IP. TLS keeps `ServerName` = URL host. Add `net.Dialer.Control` as a second line that re-checks the connected IP. The `RoundTripper` wrapper checks scheme (`ErrSchemeNotAllowed`), userinfo (`ErrInvalidURL`) and `CheckURL` before each request.
- [ ] **Step 4: Add the SDK and confine it.** Run `go get github.com/modelcontextprotocol/go-sdk@v1.9.<latest patch>`, pinned exactly, then `go mod tidy`. Add an archtest subtest in `TestForbiddenEdges`:

```go
t.Run("the MCP SDK is imported only by internal/mcpgw", func(t *testing.T) {
	for pkg := range graph { // module-relative keys
		for _, imp := range loadProductionImports(t, pkg) {
			if strings.HasPrefix(imp, "github.com/modelcontextprotocol/go-sdk") && pkg != "internal/mcpgw" {
				t.Errorf("%s imports %s", pkg, imp)
			}
		}
	}
})
```

Add `"internal/safefetch": {}` and `"internal/safefetch/safefetchtest": {"internal/safefetch"}` to `allowedDeps`, and a `TestForbiddenEdges` subtest: no production package imports `internal/safefetch/safefetchtest`. Add `allowOnlyAmongInternal(t, "internal/safefetch", nil, "public-address dialer is a leaf")`. Without an importer, `go mod tidy` would drop the SDK again. So create `internal/mcpgw/doc.go` (`package mcpgw` plus a package comment and `import _ "github.com/modelcontextprotocol/go-sdk/mcp"`) and register `"internal/mcpgw": {}`. Task 5 replaces the blank import with real use.
- [ ] **Step 5: Regenerate notices and verify.** Run `scripts/gen-third-party-notices.sh` and check that `THIRD-PARTY-NOTICES.md` lists the SDK. Run `go test ./internal/safefetch/ ./internal/archtest/` (PASS) and the Go gates.
- [ ] **Step 6: Write the docs and ADR-164.**
- [ ] **Step 7: Commit.** Run `git add gateway/backend/go.mod gateway/backend/go.sum gateway/backend/internal/safefetch gateway/backend/internal/mcpgw/doc.go gateway/backend/internal/archtest THIRD-PARTY-NOTICES.md docs/architecture` and `git commit -m "feat(mcp): add the MCP Go SDK and a public-address fetch client"`.

### Task 2: Schema and store for MCP servers, grants, token access, calls and images

Spec: §3.1, §3.2, §3.3, §4.4, §6.5, §9. Migration **147**.

**Files:**
- Modify: `BE/store/migrate.go` (append `{version: 147, name: "mcp_gateway_core", up: migration147Up}` after L182; function after `migration146Up` L6296)
- Create: `BE/store/migration147_mcp_gateway_core_test.go`, `BE/routing/mcp_servers.go`, `BE/store/sqlite_mcp_servers.go`, `BE/store/sqlite_mcp_calls.go`, `BE/routing/memory_store_mcp_servers.go`, `BE/store/mcp_servers_conformance_test.go`
- Modify: `BE/routing/store.go` (embed `McpServerStore` in `type Store interface` ~L3996), `BE/routing/memory_store.go` (maps, RG-delete cleanup), `BE/store/schema_column_coverage_test.go` (add `TestMcpSchemaColumnsAllCovered`), `BE/store/models.go` (`TokenRecord.McpAccess` ~L225), `BE/store/sqlite_token.go` (insert L56, select L126, update L238, `scanToken` L481, `resolveBearer` literal ~L407), `BE/auth/token_store.go` (`Token.McpAccess`), `BE/portal/service.go` (`TokenRepository` L428 + `AuthorizeRunAsToken` literal L6572), `BE/portal/memory_directory.go`, `BE/tracing/routingstore_gen.go` (regenerated)
- Docs: `docs/architecture/reference/data-model.md` (migration 147, five tables, `api_tokens.mcp_access`, the decided corrections incl. `mcp_images.blob` vs spec `bytes`), `docs/architecture/cross-cutting/persistence.md` (new tables and their cascades)

**Interfaces:**
- Produces (`package routing`):
  - `type McpServer struct { ID, Slug, Name, Description, Kind string; Enabled bool; Settings json.RawMessage; ContainerID string; CreatedAt, UpdatedAt time.Time }`. `ContainerID` stays empty until Task 18.
  - `type McpToolCall struct { ID string; At time.Time; ServerID, ServerSlug, Tool, UserID, ServiceID, TokenID, ProjectID, Endpoint string; DurationMs int64; Outcome, ErrorCode, ClientName, ClientVersion, OAuthClientID string }`
  - `type McpImage struct { ID, ServerID, Principal, TokenID, MimeType string; CreatedAt, ExpiresAt time.Time; KeyVersion int; Blob []byte }`
  - `type McpServerStore interface`:
    - `CreateMcpServer(ctx, McpServer) (McpServer, error)`, `UpdateMcpServer(ctx, McpServer) (McpServer, error)`, `DeleteMcpServer(ctx, id string) error`
    - `McpServer(ctx, id string) (McpServer, error)`, `McpServerBySlug(ctx, slug string) (McpServer, error)`, `McpServers(ctx) ([]McpServer, error)`
    - `SetResourceGroupMcpServer(ctx, rgID, serverID string) error`, `RemoveResourceGroupMcpServer(ctx, rgID, serverID string) error`
    - `ResourceGroupMcpServers(ctx, rgID string) ([]string, error)`, `ResourceGroupsByMcpServer(ctx, serverID string) ([]string, error)`, `McpServerIDsInResourceGroups(ctx, rgIDs []string) ([]string, error)`
    - `InsertMcpToolCall(ctx, McpToolCall) error`, `McpToolCallsByServer(ctx, serverID string, limit int) ([]McpToolCall, error)`, `McpToolCallsByToken(ctx, tokenID string, limit int) ([]McpToolCall, error)`, `PruneMcpToolCalls(ctx, before time.Time) (int64, error)`
    - `InsertMcpImage(ctx, McpImage, maxPerPrincipal int) error` (evicts the principal's oldest beyond the max in the same transaction), `McpImage(ctx, id string) (McpImage, error)`, `PruneExpiredMcpImages(ctx, now time.Time) (int64, error)`
  - Errors: `storeerr.ErrNotFound`, and `storeerr.ErrConflict` for a duplicate slug.
- Produces (`package portal`, `TokenRepository`): `TokenMcpServers(ctx, tokenID string) ([]string, error)`, `ReplaceTokenMcpServers(ctx, tokenID string, serverIDs []string) error`, `RemoveMcpServerFromTokens(ctx, serverID string) error` (a no-op on the SQL repository, where the FK cascades; `MemoryDirectory` removes the id from every token selection).
- Produces (`package auth`): `Token.McpAccess string`; consts `McpAccessNone = "none"`, `McpAccessAll = "all"`, `McpAccessSelected = "selected"`. An empty value is read as `none` (`func (t Token) EffectiveMcpAccess() string`).

- [ ] **Step 1: Write the failing migration and conformance tests**

```go
func TestMigration147McpGatewayCore(t *testing.T) {
	forEachDialectMigratedTo(t, 146, func(t *testing.T, s *SQLStore) {
		// seed one api_tokens row (plain insert, as migration146's test seeds its rows) — an existing token before 147
		if err := s.migrateTo(ctx, 147); err != nil { t.Fatal(err) } // exactly 147, not the latest: "exactly these columns" describes migration 147 (Task 18 adds mcp_servers.container_id later)
		// existing token reads mcp_access = 'none'
		// tables exist with exactly these columns:
		// mcp_servers{id,slug,name,description,kind,enabled,settings,created_at,updated_at}
		// resource_group_mcp_servers{resource_group_id,mcp_server_id,created_at}
		// token_mcp_servers{token_id,mcp_server_id}
		// mcp_tool_calls{id,at,server_id,server_slug,tool,user_id,service_id,token_id,project_id,endpoint,duration_ms,outcome,error_code,client_name,client_version,oauth_client_id}
		// mcp_images{id,server_id,principal,token_id,created_at,expires_at,mime_type,key_version,blob}
		// re-running migration147Up in a tx is a no-op (idempotent)
		// deleting the mcp_servers row cascades resource_group_mcp_servers, token_mcp_servers, mcp_images; mcp_tool_calls rows stay
		// deleting the api_tokens row cascades token_mcp_servers; deleting the resource group cascades its links
	})
}
func TestMcpServerStoreConformance(t *testing.T) { forEachRoutingStore(t, func(t *testing.T, s routing.Store) {
	// duplicate slug → ErrConflict; McpServerBySlug unknown → ErrNotFound
	// SetResourceGroupMcpServer twice is idempotent; unknown rg/server → ErrNotFound
	// McpServerIDsInResourceGroups(["rg1","rg2"]) returns distinct ids, sorted
	// InsertMcpImage with max 2 for one principal keeps the newest 2; another principal untouched
	// PruneExpiredMcpImages(now) deletes only expires_at < now; PruneMcpToolCalls(before) returns the count deleted
	// McpToolCallsByToken returns newest first, capped at limit
})}
```

Add `TestMcpSchemaColumnsAllCovered` (map every new table, plus `api_tokens.mcp_access`, to `columnCoverage`).

- [ ] **Step 2: Run and see them fail.** Run `cd gateway/backend && go test ./internal/store/ -run 'Migration147|McpServerStore|McpSchema'`. Expected: FAIL.
- [ ] **Step 3: Write `migration147Up(ctx, tx *sql.Tx, dl dialect) error`.** Use `create table if not exists` and `create index if not exists`. Use `dl.timestampType()`, and `dl.blobType()` for `mcp_images.blob`. `enabled integer not null default 0`. `settings text not null default '{}'`. Slug is `unique`. `resource_group_mcp_servers` and `token_mcp_servers` have composite unique keys and FKs `on delete cascade` on both sides. `mcp_images.server_id` references `mcp_servers(id)` `on delete cascade`. `mcp_tool_calls` has no FKs (records outlive servers and tokens) and gets indexes `(server_id, at)`, `(token_id, at)`, `(at)`. Add the column with `addColumnIfMissing(ctx, tx, dl, "api_tokens", "mcp_access text not null default 'none'")`. No `system_settings` rows: an absent `mcp_enabled` means off, and an absent `mcp_call_retention_days` means 90. Corrections to spec §6.5/§9, decided here: `mcp_images` gains `server_id` (needed for "deleting an instance removes its live image ids", §7) and `key_version`. `mcp_tool_calls` gains `oauth_client_id` now (§18.5), so Task 27 needs no second migration for it. `mcp_images` names its payload column `blob` (spec §6.5 says `bytes`): the blob→bytes naming correction is decided here and recorded in the data-model doc.
- [ ] **Step 4: Implement the SQL store, MemoryStore and token wiring.** The SQL store goes in `sqlite_mcp_servers.go` and `sqlite_mcp_calls.go`, following `sqlite_workload_containers.go` (`isForeignKeyViolation`→`ErrNotFound`, `isUniqueViolation`→`ErrConflict`). The MemoryStore copies `memory_store_workload_containers.go`. A server delete cascades links and images, and an RG delete cascades links. Token selections in memory mode live in `portal.MemoryDirectory`, not in `routing.MemoryStore`, so `MemoryStore` cannot cascade them: `portal.DeleteMcpServer` (Task 3) calls `RemoveMcpServerFromTokens`, which keeps spec §7 true in all three stores. Carry `McpAccess` through `TokenRecord`, all token SQL and every `auth.Token` literal (`resolveBearer`, `AuthorizeRunAsToken`, `MemoryDirectory`). Then run `go generate ./internal/tracing/...`.
- [ ] **Step 5: Run the tests and gates, including postgres and archtest.** Expected: PASS, and a second `go generate` shows no diff.
- [ ] **Step 6: Write the docs.**
- [ ] **Step 7: Commit.** Run `git add gateway/backend/internal/{store,routing,auth,portal,tracing} docs/architecture` and `git commit -m "feat(mcp): store MCP servers, grants, token access, call records and image ids"`.

### Task 3: Portal service and API for MCP server instances

Spec: §3.1, §3.2, §4.1 (module switch), §5.1, §6.1, §7, §8.

**Files:**
- Create: `BE/mcpconf/kinds.go`, `BE/mcpconf/settings.go`, `BE/mcpconf/domain.go`, `BE/mcpconf/secrets.go`, `BE/mcpconf/*_test.go`
- Create: `BE/portal/service_mcp_servers.go`, `BE/portal/service_mcp_access.go` (grant resolution, RG links, candidates), `BE/portal/service_mcp_module.go`, `BE/portal/service_mcp_servers_test.go`
- Create: `BE/gateway/portal_mcp_server_endpoints.go`, `BE/gateway/portal_mcp_server_endpoints_test.go`
- Modify: `BE/portal/api.go` (methods), `BE/portal/api_tracing_gen.go` (regen), `BE/portal/service.go` (sentinels ~L227, `mcpModule ttlcache` field next to `workloadModule` L1132), `BE/portal/service_resource_groups.go` (`ResourceGroupDTO.McpServerIDs` near L148, filled in `resourceGroupDTO` L216), `BE/gateway/resource_group_endpoints.go` (sub-routes `mcp-servers`, `mcp-server-candidates` next to L126), `BE/gateway/error_map.go`, `BE/gateway/server.go` (`routes()` L1858), `BE/archtest/arch_test.go`
- Docs: `docs/architecture/reference/api-surface.md`, `docs/architecture/reference/openapi.yaml` (every route this task ships, including `/mcp-servers/{id}/calls`, `/me/mcp-servers` and `/mcp/enabled`; `/test` is documented in Task 7, token calls in Task 4)

**Interfaces:**
- Produces (`package mcpconf`, a leaf with stdlib + `golang.org/x/net/idna` only):
  - Kinds: `KindWebSearch = "builtin_web_search"`, `KindImages = "builtin_images"`, `KindContainer = "container"`. Approval values: `ApprovalAuto = "auto"`, `ApprovalRequired = "required"`.
  - `type WebSearchSettings struct { Provider string `json:"provider"`; SearxngURL string `json:"searxng_url"`; SearxngAuthHeader string `json:"searxng_auth_header,omitempty"`; BraveAPIKey string `json:"brave_api_key,omitempty"`; FilterMode string `json:"filter_mode"`; Domains []string `json:"domains"`; MaxResults int `json:"max_results"`; FetchMaxBytes int64 `json:"fetch_max_bytes"`; CallsPerMinute int `json:"calls_per_minute"`; Approval string `json:"approval"` }`
  - `type ImagesSettings struct { Models []string `json:"models"`; DefaultModel string `json:"default_model"`; CallsPerMinute int `json:"calls_per_minute"`; Approval string `json:"approval"` }`
  - `func ParseSettings(kind string, raw json.RawMessage) (any, error)` applies defaults and validates ranges.
  - Defaults and ranges: `max_results` 8 (1..20); `fetch_max_bytes` 5 MiB (64 KiB..20 MiB); `calls_per_minute` 30 (1..600); `domains` ≤ 200; `provider` ∈ {searxng, brave, duckduckgo}; `filter_mode` ∈ {allowlist, blocklist}; `approval` defaults `auto` for built-ins and `required` for containers. `searxng_url` must be an http(s) URL when `provider = searxng`. `default_model` must be in `models` when `models` is set.
  - `type Domain struct { Host, PathPrefix string }`; `func NormalizeDomain(raw string) (Domain, error)` (lower-case, IDNA `idna.Lookup.ToASCII`, strip a trailing dot, refuse scheme/port/`*`/userinfo/query; the path prefix is cleaned with `path.Clean`); `func (d Domain) String() string`
  - `type Filter struct { Mode string; Domains []Domain }`; `func (f Filter) Allows(u *url.URL) bool`; `func AllowsAll(u *url.URL, fs ...Filter) bool`. `Allows` normalises the URL side before matching: userinfo → false, trailing dot stripped, case folded, host in IDNA form, path matched after `path.Clean` of the decoded path (`%2e%2e` resolved), port ignored.
  - `func WithExtraFilters(ctx context.Context, fs ...Filter) context.Context` and `func ExtraFilters(ctx context.Context) []Filter`: the client's domain narrowing (hosted search) travels in the context to `web_search`/`web_fetch`, which pass it to `AllowsAll`.
  - `func SecretFields(kind string) []string` returns `searxng_auth_header`, `brave_api_key` for web search.
  - `func MergeSecrets(kind string, current, req json.RawMessage, seal func(string) (string, error)) (json.RawMessage, error)`: a secret key absent in the request keeps its value, `""` clears it, and any other value is sealed.
  - `func MaskSecrets(kind string, stored json.RawMessage) json.RawMessage` removes the secret keys and adds `<key>_set: bool`.
  - `func OpenSecrets(kind string, stored json.RawMessage, open func(string) (string, error)) (json.RawMessage, error)`
  - Errors (text = code): `ErrDomainInvalid = errors.New("mcp.domain_invalid")`, `ErrSettingsInvalid = errors.New("mcp.settings_invalid")`
- Produces (`package portal`):
  - `type McpServerDTO struct { ID, Slug, Name, Description, Kind string; Enabled bool; Settings json.RawMessage; ResourceGroupIDs []string `json:"resource_group_ids"`; ProviderBlockedAt *time.Time `json:"provider_blocked_at,omitempty"`; CreatedAt, UpdatedAt time.Time }` (snake_case JSON tags)
  - `type McpServerRequest struct { Slug, Name, Description *string; Kind string; Enabled *bool; Settings json.RawMessage }`
  - `type McpServerRefDTO struct { ID, Slug, Name, Kind, Approval string }`
  - `type McpToolCallDTO struct` mirrors `routing.McpToolCall` with snake_case JSON tags; `McpServerCalls(ctx, p auth.Token, id string, limit int) ([]McpToolCallDTO, error)` (admin; limit default 50, max 200)
  - Methods: `ListMcpServers(ctx, p auth.Token) ([]McpServerDTO, error)`, `GetMcpServer(ctx, p, id string) (McpServerDTO, error)`, `CreateMcpServer(ctx, p, req McpServerRequest) (McpServerDTO, error)`, `UpdateMcpServer(ctx, p, id string, req McpServerRequest) (McpServerDTO, error)`, `DeleteMcpServer(ctx, p, id string) error`, `SetMcpServerResourceGroups(ctx, p, id string, rgIDs []string) error`, `SetResourceGroupMcpServers(ctx, p, rgID string, serverIDs []string) error`, `ResourceGroupMcpServerCandidates(ctx, p, rgID string) ([]McpServerRefDTO, error)`, `McpGrantedServers(ctx, principal auth.Token) ([]routing.McpServer, error)` (enabled servers linked to a provisioned RG; no system bypass; enforce flag not read), `MyMcpServers(ctx, p auth.Token) ([]McpServerRefDTO, error)`
  - Module: `McpModuleEnabled(ctx) bool` (5 s ttlcache, like `WorkloadModuleEnabled`), `RequireMcpModule(ctx) error`, `invalidateMcpModule()`. The key is `mcpEnabledKey = "mcp_enabled"`.
  - Change hook: `type McpChange struct { ServerIDs, TokenIDs []string; All bool }`; `SetMcpChangedHook(fn func(McpChange))`. Fire it after enable/disable/delete/link changes (ServerIDs) and after token selection changes (TokenIDs, in Task 4).
  - `SetMcpProviderBlockedAt(fn func() time.Time)` lets Task 7 inject the DuckDuckGo block time.
  - Sentinels: `ErrMcpModuleDisabled` (`mcp.module_disabled`, 409), `ErrMcpServerNotFound` (`mcp.server_not_found`, 404), `ErrMcpSlugInvalid` (`mcp.slug_invalid`, 400), `ErrMcpSlugTaken` (`mcp.slug_taken`, 409), `ErrMcpSlugImmutable` (`mcp.slug_immutable`, 400), `ErrMcpKindInvalid` (`mcp.kind_invalid`, 400). `mcpconf.ErrDomainInvalid` and `ErrSettingsInvalid` map to 400.
- HTTP: `GET/POST /api/portal/mcp-servers`, `GET/PATCH/DELETE /api/portal/mcp-servers/{id}`, `PUT /api/portal/mcp-servers/{id}/resource-groups` `{resource_group_ids}`, `PUT /api/portal/resource-groups/{id}/mcp-servers` `{mcp_server_ids}`, `GET /api/portal/resource-groups/{id}/mcp-server-candidates`, `GET /api/portal/mcp-servers/{id}/calls?limit=`, `GET /api/portal/mcp/enabled` `{enabled}`, `GET /api/portal/me/mcp-servers` (the caller's granted servers; an addition to spec §8 that the token picker and the chat picker need).

- [ ] **Step 1: Write the failing tests**

```go
func TestNormalizeDomain(t *testing.T) {
	ok := map[string]string{"Example.COM": "example.com", "example.com.": "example.com",
		"bücher.de": "xn--bcher-kva.de", "example.com/docs/": "example.com/docs", "example.com/a/../b": "example.com/b"}
	bad := []string{"https://example.com", "example.com:8443", "*.example.com", "u@example.com", "", "exa mple.com", "example.com?q=1"}
	// ok → String() equals value; bad → errors.Is(err, ErrDomainInvalid)
}
func TestFilterAllows(t *testing.T) // allowlist [example.com/docs]: docs.example.com/x false, example.com/docs/a true, sub.example.com/docs true, example.com/doc false; empty allowlist allows nothing; empty blocklist allows all; blocklist [evil.com] blocks a.evil.com; URL-side forms: `https://example.com@evil.com/` and any userinfo URL → false in both modes; `https://EXAMPLE.com./x` matches allowlist example.com; `https://example.com/docs/%2e%2e/admin` is not under example.com/docs; `https://example.com:8443/docs/a` matches example.com/docs (port ignored); `https://bücher.de/` matches allowlist `bücher.de` and `xn--bcher-kva.de`
func TestExtraFiltersContext(t *testing.T) // WithExtraFilters/ExtraFilters round-trip; no filters → nil; AllowsAll(u, instance, extra...) requires every filter to allow
func TestParseSettingsDefaultsAndRanges(t *testing.T) // max_results 0→8, 21→ErrSettingsInvalid; fetch_max_bytes 65535→invalid; calls_per_minute 601→invalid; 201 domains→invalid; images default_model not in models→invalid; approval default auto
func TestMergeAndMaskSecrets(t *testing.T) // absent=keep, ""=clear, value=sealed "enc:"; Mask output has brave_api_key_set:true and no brave_api_key key
func TestMcpServerCRUDNeedsAdminScope(t *testing.T) // non-admin → ErrForbidden; module off → ErrMcpModuleDisabled
func TestMcpServerSlugRules(t *testing.T) // "a"→slug_invalid, "has_underscore"→slug_invalid, 33 chars→slug_invalid, dup→slug_taken, PATCH slug→slug_immutable
func TestMcpGrantedServersNoSystemBypass(t *testing.T) // system-scope user not provisioned → empty; user via group → granted; service only direct; disabled server excluded
func TestMcpResourceGroupLinksBothSides(t *testing.T) // full replace from each side, adds then removes; group side needs group right + admin; change hook fired with the server ids
func TestMcpServerDTOMasksSecrets(t *testing.T) // stored "enc:..." never appears in DTO JSON
func TestDeleteMcpServerRemovesTokenSelections(t *testing.T) // run on MemoryDirectory and SQL: delete a server selected by two tokens → TokenMcpServers no longer lists it (RemoveMcpServerFromTokens called)
```

Add an HTTP test, `TestPortalMcpServerRoutes`: status codes per sentinel, the probe's JSON, and a decode error that does not echo the body.

- [ ] **Step 2: Run and see them fail.** Run `go test ./internal/mcpconf/ ./internal/portal/ -run Mcp ./internal/gateway/ -run PortalMcp`.
- [ ] **Step 3: Implement `mcpconf`, the portal service and the HTTP handlers.** Use `idSetDelta` and `trimmedUniqueIDs` (`service_resource_groups.go` L982/L962) for the replaces, following `service_workload_container_access.go` L24–L99. A delete relies on the store cascade, calls `TokenRepository.RemoveMcpServerFromTokens` (memory-mode token selections), and fires the change hook. Add archtest edges: `internal/mcpconf` (leaf), `internal/portal` → `internal/mcpconf`, and `internal/gateway` → `internal/mcpconf` (introduced by `error_map.go` mapping `ErrDomainInvalid`/`ErrSettingsInvalid`).
- [ ] **Step 4: Regenerate the tracing wrappers, then run the tests and Go gates.** Expected: PASS.
- [ ] **Step 5: Write the docs.**
- [ ] **Step 6: Commit.** Run `git commit -m "feat(mcp): manage MCP server instances and their resource-group grants"` (stage the files listed).

### Task 4: Token MCP access for user and service tokens

Spec: §3.3, §8 (token DTO, token calls). ADR-165.

**Files:**
- Modify: `BE/portal/service.go` (`TokenDTO` L1411, `CreateTokenRequest` ~L1556, `UpdateTokenRequest` ~L1600, `CreateToken` L2289, `UpdateToken` L2385, `tokenDTO` L6603, sentinels), `BE/portal/service_services.go` (`ServiceTokenDTO` ~L166, requests ~L209/~L253, `CreateServiceToken` L772, `UpdateServiceToken` L938, `serviceTokenDTO` L1329)
- Create: `BE/portal/service_mcp_effective.go`, `BE/portal/service_mcp_effective_test.go`
- Modify: `BE/gateway/portal_token_endpoints.go` (`portalTokenErrRows` ~L225 and the route `GET /api/portal/tokens/{id}/mcp-calls`), service-token error mapping, plus the route `GET /api/portal/services/{id}/mcp-servers` (granted to that service, for the service-token picker)
- Docs: `docs/architecture/cross-cutting/security-auth-rbac.md` §4 (MCP access per token), api-surface and openapi (document `GET /api/portal/tokens/{id}/mcp-calls` and `GET /api/portal/services/{id}/mcp-servers`), ADR-165 "Per-token MCP access defaults to none; the effective set is evaluated live"

**Interfaces:**
- Consumes: `TokenRepository.TokenMcpServers/ReplaceTokenMcpServers` (Task 2), `McpGrantedServers` (Task 3).
- Produces (`package portal`):
  - DTO fields (user and service): `McpAccess string `json:"mcp_access"``, `McpServerIDs []string `json:"mcp_server_ids"``, `McpEffectiveServers []McpServerRefDTO `json:"mcp_effective_servers"``
  - Request fields: `McpAccess *string `json:"mcp_access"``, `McpServerIDs *[]string `json:"mcp_server_ids"`` (nil keeps the value)
  - `func (s *Service) McpEffectiveServers(ctx context.Context, principal auth.Token, fullGrant bool) ([]routing.McpServer, error)`. With `fullGrant` it returns the granted set. Otherwise it returns `none`→empty, `all`→granted, and `selected`→granted ∩ `TokenMcpServers(principal.ID)`. The result is sorted by slug. A store error is returned, never an allow.
  - `TokenMcpCalls(ctx, p auth.Token, tokenID string, limit int) ([]McpToolCallDTO, error)` (`McpToolCallDTO` from Task 3) follows the token's view rights. The default limit is 50 and the maximum 200.
  - Sentinels: `ErrTokenMcpServerNotGranted = errors.New("token.mcp_server_not_granted")` (400), `ErrTokenMcpAccessInvalid = errors.New("token.mcp_access_invalid")` (400)
  - Selection changes fire `McpChange{TokenIDs: [id]}`.

- [ ] **Step 1: Write the failing tests**

```go
func TestTokenMcpAccessDefaultsToNone(t *testing.T) // created token without the field → DTO mcp_access "none", effective []; migrated existing token (seeded pre-147 in store test) → "none"
func TestTokenMcpSelectedIntersectsGrant(t *testing.T) // grant {a,b}; selected [b] → effective [b]; unlink b's RG → effective [] and DTO still lists b in mcp_server_ids
func TestTokenMcpSelectingUngrantedIsRefused(t *testing.T) // selected [c] not granted → ErrTokenMcpServerNotGranted; mcp_access "some" → ErrTokenMcpAccessInvalid
func TestServiceTokenMcpAccess(t *testing.T) // same rules; a service granted only through a direct service provision
func TestMcpEffectiveServersStoreErrorFailsClosed(t *testing.T) // failing store → error, nil slice
func TestMcpEffectiveServersIsLive(t *testing.T) // disable server between two calls → second call excludes it (no cache)
func TestTokenMcpCallsRoute(t *testing.T) // 200 with rows newest first; foreign token → 404
```

- [ ] **Step 2: Run and see them fail.** Run `go test ./internal/portal/ -run 'TokenMcp|McpEffective|ServiceTokenMcp' ./internal/gateway/ -run TokenMcpCalls`.
- [ ] **Step 3: Implement.** Validation runs against `McpGrantedServers(tokenPrincipal)`, where the token's principal is the owner user or the service. Persist the selection through `ReplaceTokenMcpServers` in the same request as the metadata update. Map the errors in `portalTokenErrRows` and in the service mapper.
- [ ] **Step 4: Run the tests, regenerate, run the gates.** Expected: PASS.
- [ ] **Step 5: Write the docs and ADR-165.**
- [ ] **Step 6: Commit.** Run `git commit -m "feat(mcp): per-token MCP access for user and service tokens"`.

### Task 5: `mcpgw` core: protocol handler, naming, dispatch, rate limits, call record

Spec: §4.2, §4.3, §4.4, §10, §11. ADR-166. Creates the chapter.

**Files:**
- Create (replacing `doc.go`): `BE/mcpgw/gateway.go`, `principal.go`, `types.go`, `naming.go`, `ratelimit.go`, `record.go`, `handler.go`, `listen.go`, `inprocess.go`, plus `naming_test.go`, `ratelimit_test.go`, `handler_test.go` (end to end through SDK clients), `inprocess_test.go`
- Modify: `BE/archtest/arch_test.go` (`internal/mcpgw`: {`internal/auth`, `internal/routing`}; forbid `internal/mcpgw` → `internal/gateway`, `internal/portal`)
- Create: `docs/architecture/cross-cutting/mcp-gateway.md` (sections: intent, endpoint, protocol eras, aggregation, rights, call record, failure behaviour). Modify `docs/architecture/README.md` (index link), `docs/architecture/05-building-block-view.md`, `docs/architecture/12-glossary.md` (MCP gateway, MCP server instance, effective server set, aggregate endpoint), ADR-166 "The MCP endpoint is protocol-terminating on the official SDK, aggregating with `<slug>_<tool>`"

**Interfaces:**
- Consumes: `routing.McpServer`, `routing.McpToolCall` (Task 2), `auth.Token` (Task 2).
- Produces (`package mcpgw`):
  - `type Principal struct { Token auth.Token; FullGrant bool; Bearer string; OAuthClientID, OAuthGrantID string; ClientName, ClientVersion string }`. `func (p Principal) Key() string` returns `"user:<id>"` or `"service:<id>"`. `Bearer` is never logged.
  - `func WithPrincipal(ctx context.Context, p Principal) context.Context`; `func PrincipalFrom(ctx context.Context) (Principal, bool)`
  - `type Tool struct { Name, Title, Description string; InputSchema json.RawMessage; ReadOnly bool }`
  - `type Content struct { Type string /* "text"|"image"|"resource" */; Text string; Data []byte; MimeType, URI string }`
  - `type Result struct { Content []Content; IsError bool; ErrorCode string; Structured any /* non-wire: built-ins may fill it, web search puts []Hit there; the SDK adapter never serialises it, so there is no structuredContent (spec §5.2) */ }`; `func ToolError(code, detail string) Result` (text block `"<code>"` or `"<code>: <detail>"`)
  - `type Builtin interface { Tools(ctx context.Context, p Principal, srv routing.McpServer) ([]Tool, error); Call(ctx context.Context, p Principal, srv routing.McpServer, tool string, args json.RawMessage) (Result, error) }`. A returned `error` is an upstream failure: outcome `upstream_error`, tool error `upstream_error`.
  - `type Directory interface { McpEffectiveServers(ctx context.Context, principal auth.Token, fullGrant bool) ([]routing.McpServer, error); McpModuleEnabled(ctx context.Context) bool }` (`*portal.Service` satisfies it)
  - `type CallStore interface { InsertMcpToolCall(ctx context.Context, c routing.McpToolCall) error }`
  - `type Options struct { Directory Directory; Calls CallStore; Builtins map[string]Builtin; Version string; MaxRequestBodyBytes int64; Now func() time.Time; Settings func(routing.McpServer) (callsPerMinute int, approval string) }`
  - `func New(o Options) (*Gateway, error)`; `func (g *Gateway) Handler() http.Handler`. It serves `/mcp` and `/mcp/<slug>`, expects a principal in the context, and answers 500 on a Directory error and 404 `mcp.not_found` for an unknown, disabled or ungranted slug (one body for all three).
  - In-process: `type NamedTool struct { Name string /* prefixed */; ServerID, ServerSlug, Approval string; Tool Tool }`; `func (g *Gateway) ListTools(ctx context.Context, p Principal, serverIDs []string) ([]NamedTool, error)` (∩ effective set; nil or empty = no tools; a slice containing the sentinel `AllServers` = every effective server); `func (g *Gateway) CallTool(ctx context.Context, p Principal, endpoint, name string, args json.RawMessage) (Result, error)`
  - `const AllServers = "*"` (pass `[]string{AllServers}` to `ListTools` for everything)
  - Module switch (D1): when `Directory.McpModuleEnabled(ctx)` is false, `ListTools` returns an empty list and `CallTool` and `CallServerTool` (Task 13) return `OutcomeRefused` with the unknown-tool result.
  - `type Change struct { ServerIDs, TokenIDs []string; All bool }`; `func (g *Gateway) NotifyChanged(c Change)`
  - Consts: `EndpointAggregate = "aggregate"`, `EndpointServer = "server"`, `EndpointHostedResponses = "hosted_responses"`, `EndpointHostedMessages = "hosted_messages"`, `EndpointChat = "chat"`; `OutcomeOK = "ok"`, `OutcomeToolError = "tool_error"`, `OutcomeRefused = "refused"`, `OutcomeRateLimited = "rate_limited"`, `OutcomeUpstreamError = "upstream_error"`; `ServerName = "op-ai-gateway-mcp"`
  - `func PrefixName(slug, tool string) (string, bool)` (false when the result exceeds 128 characters or leaves `[A-Za-z0-9_.-]`); `func SplitName(name string) (slug, tool string, ok bool)` splits at the first `_`.

- [ ] **Step 1: Write the failing tests**

```go
func TestPrefixAndSplit(t *testing.T) // ("websearch","web_search")→"websearch_web_search"; Split→("websearch","web_search"); 129-char result→false; tool "a b"→false
func TestRateLimitPerInstanceAndPrincipal(t *testing.T) // 30/min: 30 allowed, 31st refused with retryAfter>0; other principal or other server unaffected; window slides after 60 s (fake clock)
func TestHandlerBothEras(t *testing.T) {
	// SDK client pinned to protocol "2026-07-28": tools/list deterministic order by slug then tool; tools/call ok
	// SDK client pinned to "2025-06-18": initialize answered WITHOUT Mcp-Session-Id; GET → 405; DELETE → 405; list + call work
	// "2024-11-05" over Streamable HTTP initializes; an unknown revision is rejected
	// initialize result: serverInfo.name == "op-ai-gateway-mcp", capabilities.tools.listChanged == true, no prompts/resources
}
func TestAggregateNamingAndSingleServer(t *testing.T) // /mcp lists "ws_web_search"; /mcp/ws lists "web_search"; call "zz_x" (slug not effective) → JSON-RPC unknown-tool error, identical to a nonexistent name
func TestCallRecordWrittenPerCall(t *testing.T) // one row per tools/call with endpoint, outcome ok|tool_error|refused|rate_limited|upstream_error, duration_ms>=0, client_name/version from _meta (2026-07-28) or initialize (old era → empty on later calls), truncated to 64 bytes; no args/results stored
func TestDirectoryErrorIs500(t *testing.T)
func TestListChangedReachesOnlyAffectedListenStreams(t *testing.T) // two 2026-07-28 listen streams (tokens A,B); NotifyChanged{TokenIDs:[A]} → only A gets notifications/tools/list_changed; NotifyChanged{ServerIDs:[s]} → streams whose effective set contains s
func TestToolNameTooLongIsSkippedAndLogged(t *testing.T) // log line contains "mcp.tool_name_too_long"
func TestInProcessCallUsesCurrentEffectiveSet(t *testing.T) // CallTool after the server left the set → OutcomeRefused, unknown-tool result
func TestListToolsNilMeansNone(t *testing.T) // nil and []string{} → empty; []string{AllServers} → every effective server; [a] → a's tools only
func TestInProcessModuleOffDisablesEverything(t *testing.T) // D1: fake Directory with McpModuleEnabled false → ListTools empty, CallTool and CallServerTool OutcomeRefused (record written); module on again → works
```

- [ ] **Step 2: Run and see them fail.** Run `go test ./internal/mcpgw/`.
- [ ] **Step 3: Implement the handler.** Use `mcp.NewStreamableHTTPHandler(getServer, &mcp.StreamableHTTPOptions{Stateless: true, DisableLocalhostProtection: true, MaxRequestBodyBytes: o.MaxRequestBodyBytes})`. `getServer` builds a fresh `*mcp.Server` per request with `Implementation{Name: ServerName, Version: o.Version}` and registers only the request's effective tools, so the SDK's own unknown-tool error covers names outside the set. `Handler()` resolves the effective set before the SDK and answers 500/404 itself. A receiving middleware on `tools/call` handles the rate limit, the call record and the OTel span `mcp.tools/call` (attributes `mcp.server_slug`, `mcp.tool`, `mcp.outcome`). It also writes the structured log line `mcp tool call` with no arguments. It records unknown names as `refused`/`unknown_tool` with an empty `server_id`. `listen.go` registers each `ServerSession` serving a 2026-07-28 `subscriptions/listen` stream, keyed by token id with its effective server ids, and calls `NotifyToolListChanged` on match. Use the SDK's session hook at the pinned version; read the SDK's `docs/protocol.md` "Stateless Mode" first. The authorization reads the body's values, never the mirrored `Mcp-Method`/`Mcp-Name` headers.
- [ ] **Step 4: Run the tests, archtest and gates.** Expected: PASS, and the confinement subtest is still green.
- [ ] **Step 5: Create the chapter, glossary entries and ADR-166.**
- [ ] **Step 6: Commit.** Run `git commit -m "feat(mcp): protocol-terminating MCP core on the official SDK"`.

### Task 6: Mount `/mcp` in the gateway: auth, module switch, deadlines, re-check, nginx

Spec: §4.1, §11.

**Files:**
- Create: `BE/gateway/mcp_endpoints.go`, `BE/gateway/mcp_endpoints_test.go`
- Modify: `BE/gateway/server.go` (`ServerDeps`/`Server` fields; build `mcpgw.New` in the constructor; `routes()` L1858 registers `s.mux.Handle("/mcp", …)` and `"/mcp/"` on the public mux only; `serveWith` L1647 deletes `X-OP-MCP-Source` unless `s.presentsInternalSecret(r)`), `BE/cmd/gateway/main.go` (portal `SetMcpChangedHook` → `srv.NotifyMcpChanged`), `BE/archtest/arch_test.go` (`internal/gateway` → `internal/mcpgw`)
- Modify: `gateway/deploy/nginx/locations.conf`, `gateway/deploy/k8s/nginx-configmap.yaml`, `gateway/deploy/nginx-config.test.sh`
- Docs: chapter §endpoint/auth/streams, `docs/architecture/07-deployment-view.md` (nginx `/mcp`), api-surface, openapi (`/mcp`, `/mcp/{slug}`), `docs/architecture/cross-cutting/security-auth-rbac.md` §7 (decision flow: bearer-only `/mcp`)

**Interfaces:**
- Consumes: `mcpgw.New`, `Handler`, `WithPrincipal`, `NotifyChanged`; `portal.McpModuleEnabled`, `McpEffectiveServers`.
- Produces (`package gateway`): `func (s *Server) handleMCP(w http.ResponseWriter, r *http.Request)`, `func (s *Server) NotifyMcpChanged(c portal.McpChange)`, consts `mcpSourceHeaderName = "X-OP-MCP-Source"`, `mcpRecheckEvery = 60 * time.Second`, `mcpStreamIdleTimeout = 5 * time.Minute`, and the field `s.mcpRecheckInterval` (a test override).

- [ ] **Step 1: Write the failing tests**

```go
func TestMCPModuleOffIs404(t *testing.T)            // mcp_enabled off → 404 on /mcp and /mcp/x, any method
func TestMCPBearerOnly(t *testing.T) {
	// no header → 401 + WWW-Authenticate: Bearer realm="op-ai-gateway" (no resource_metadata)
	// valid session cookie only → 401; x-api-key only → 401
	// user token without gateway:use → 403 auth.insufficient_scope; service token with llm:invoke → passes auth
	// token with mcp_access none → 403 mcp.access_none
}
func TestMCPUnknownDisabledUngrantedSlugSame404(t *testing.T) // bodies byte-identical
func TestMCPWriteDeadlineLifted(t *testing.T)       // a 2026-07-28 listen stream outlives the 30 s main write deadline (test server with 50 ms deadline)
func TestMCPStreamEndsOnRevocation(t *testing.T) {  // recheck interval 20 ms; five sub-cases each end the open stream within 100 ms; module state comes from a fake `Directory` (the `mcpgw.Directory` field `handleMCP` reads) that the test flips, so no 5 s cache wait; production keeps the 5 s cache (spec §11):
	// token disabled; mcp_access → none; grant unlinked (the effective set loses the server); module switched off; RecheckBearer resolves a different token id
}
func TestMCPMarkerHeaderStrippedWithoutSecret(t *testing.T) // inbound X-OP-MCP-Source without X-OP-Internal-Auth is removed before handlers
func TestMCPRecheckEffectiveSet(t *testing.T) // /mcp/<slug> stream ends when the slug leaves the effective set; /mcp stream ends only when the effective set becomes empty, and receives notifications/tools/list_changed when it merely changes
func TestMCPAcceptsImageEditSizedBody(t *testing.T) // a 5 MiB tools/call body is accepted (MaxRequestBodyBytes = imageEditBodyLimit), not 413
```

In `nginx-config.test.sh`, assert the following for `location = /mcp` and `location /mcp/`: `proxy_buffering off`, `proxy_request_buffering off`, `proxy_http_version 1.1`, `client_max_body_size 0`, 86400s read/send timeouts, and blanking of every internal `X-OP-*` header including `X-OP-MCP-Source`. Do this in both `locations.conf` and the configmap.

- [ ] **Step 2: Run and see them fail.** Run `go test ./internal/gateway/ -run MCP` and `bash gateway/deploy/nginx-config.test.sh`.
- [ ] **Step 3: Implement `handleMCP`.** Order of checks: the module (404), then `s.Tokens.LookupBearer(r.Header.Get("Authorization"))`, which never reads cookies or `x-api-key` (401 + realm). Then the scope check `hasAnyScope(token, containerProxyScopes)` (403). Then `token.EffectiveMcpAccess() == none` (403 `mcp.access_none`). Then `liftInferenceDeadlines(w)` and a deadline-extending writer (idle `mcpStreamIdleTimeout`). Start a re-check goroutine, shaped like `containerBearerRecheck` (`container_proxy.go` ~L502), that cancels the request context on refusal or when the module is off, and also re-evaluates the effective set through `McpEffectiveServers` (spec §4.1: token and grant): `/mcp/<slug>` ends when the slug is no longer effective; `/mcp` ends when the effective set is empty and otherwise gets `list_changed`. `handleMCP` reads module state and the effective set through the `mcpgw.Directory` field (production: `*portal.Service`). Build `mcpgw.New` with `MaxRequestBodyBytes: s.imageEditBodyLimit()` (spec §4.2), `Calls: store` and `Settings` backed by `mcpconf.ParseSettings` (calls_per_minute, approval). Finally hand over to `mcpgw.Handler()` with `WithPrincipal(ctx, Principal{Token: token, Bearer: header})`. The nginx locations repeat the server-level blanking because they set their own `proxy_set_header`.
- [ ] **Step 4: Run the tests, archtest, gates and the nginx test.** Expected: PASS.
- [ ] **Step 5: Write the docs.**
- [ ] **Step 6: Commit.** Run `git commit -m "feat(mcp): serve /mcp bearer-only on the public listener"`.

### Task 7: Built-in web search: providers, filter, `web_search`

Spec: §5.1, §5.2, §5.5, §7 (test button).

**Files:**
- Create: `BE/mcpgw/websearch/server.go`, `provider.go`, `searxng.go`, `brave.go`, `duckduckgo.go`, `ddg_gate.go`, `search.go`, `*_test.go`, `testdata/ddg_results.html`, `testdata/ddg_challenge.html`, `testdata/ddg_no_container.html`, `testdata/searxng.json`, `testdata/brave.json`
- Create: `BE/gateway/mcp_builtins.go` (registers the kind → Builtin), plus the HTTP route `POST /api/portal/mcp-servers/{id}/test` in `portal_mcp_server_endpoints.go`
- Modify: `BE/portal/service_mcp_servers.go` (`McpWebSearchSettingsForTest`), `BE/archtest/arch_test.go`
- Docs: chapter §web search (providers, filter, DuckDuckGo caveat: "whether DuckDuckGo's terms allow this use is for the operator to judge"), api-surface, openapi

**Interfaces:**
- Consumes: `mcpgw.Builtin`, `Principal`, `Result`, `ToolError` (Task 5); `mcpconf.WebSearchSettings`, `Filter`, `AllowsAll`, `OpenSecrets` (Task 3).
- Produces (`package websearch`):
  - `type Query struct { Text string; Count int; Freshness string; Sites []string }`; `type Hit struct { Title, URL, Snippet, PageAge string }`
  - `type Provider interface { Search(ctx context.Context, q Query) ([]Hit, error) }`
  - Errors: `ErrProviderUnavailable` (`provider_unavailable`), `ErrProviderAuthFailed` (`provider_auth_failed`), `ErrProviderRateLimited` (`provider_rate_limited`), `ErrProviderBlocked` (`provider_blocked`)
  - `type Options struct { ProviderClient *http.Client /* 15 s timeout */; Open func(string) (string, error); Version string; Now func() time.Time }` (Task 8 adds `Fetch FetchOptions` together with its type); `func New(o Options) *Server` (implements `mcpgw.Builtin`)
  - `func (s *Server) Search(ctx context.Context, srv routing.McpServer, query string, count int, freshness string, extra ...mcpconf.Filter) ([]Hit, error)` (used by the `/test` route only; the `web_search` tool fills `Result.Structured` with `[]Hit` and applies `mcpconf.ExtraFilters(ctx)` through `AllowsAll`, so Task 13 goes through `CallServerTool`)
  - `func FormatHits(hits []Hit) string`
  - `func Test(ctx context.Context, client *http.Client, set mcpconf.WebSearchSettings) error`
  - `func DuckDuckGoLastBlock() time.Time`
- Produces (`package portal`): `McpWebSearchSettingsForTest(ctx, p auth.Token, id string, override json.RawMessage) (mcpconf.WebSearchSettings, error)` (admin; opened secrets merged with unsaved form values; in memory only)

- [ ] **Step 1: Write the failing tests**

```go
func TestWebSearchArgs(t *testing.T) // query "" or 401 chars → ToolError invalid_arguments; count 50 with max_results 8 → provider asked for 16, result ≤ 8; freshness "hour" → invalid_arguments
func TestWebSearchPostFiltersAlways(t *testing.T) // provider returns blocked + allowed hits in both modes → only allowed returned, even when provider ignored site:
func TestWebSearchSiteNarrowing(t *testing.T) // allowlist 3 domains → query ends " (site:a.com OR site:b.com OR site:c.com)"; 11 domains → query unchanged; blocklist → unchanged
func TestFormatHits(t *testing.T) // "1. Title\n   https://u\n   snippet" ; snippet cut to 300 chars; no structuredContent
func TestProviderErrorsBecomeToolErrors(t *testing.T) // 401→provider_auth_failed, 429→provider_rate_limited, 500/timeout→provider_unavailable; provider body never in result text
func TestFreshnessMapping(t *testing.T) // searxng time_range=day|week|month|year; brave freshness=pd|pw|pm|py; ddg df=d|w|m|y
func TestDuckDuckGoParser(t *testing.T) // ddg_results.html → ≥5 hits with absolute URLs (uddg redirect unwrapped); ddg_challenge.html → ErrProviderBlocked; ddg_no_container.html → ErrProviderUnavailable (never empty success)
func TestDuckDuckGoGate(t *testing.T) // fake clock: 2nd search within 2 s waits; 21st within a minute queues; wait > 10 s → ErrProviderRateLimited; after a block, calls fail fast with ErrProviderBlocked for 10 min; UA "op-ai-gateway-web-fetch/<version>", no cookie jar
func TestFilterEdgeForms(t *testing.T) // Review Focus 1: hits with URL userinfo dropped; "EXAMPLE.com." matches allowlist example.com; "https://example.com/docs/%2e%2e/admin" not under example.com/docs; port form `example.com:8443/docs/x` matches example.com/docs; Unicode host `https://bücher.de/` matches allowlist `bücher.de`. End-to-end check on provider hits: the normalisation itself lives in `mcpconf.Filter.Allows` (Task 3, `TestFilterAllows`)
func TestWebSearchAppliesExtraFiltersFromContext(t *testing.T) // ctx with mcpconf.WithExtraFilters(allowlist [a.com]) → hits outside a.com dropped; Result.Structured holds the surviving []Hit
func TestSecretsNeverLogged(t *testing.T) // capture slog output during a brave call with key "sk-test": no "sk-test"
```

- [ ] **Step 2: Run and see them fail.** Run `go test ./internal/mcpgw/websearch/`.
- [ ] **Step 3: Implement the providers and the tool.** SearXNG: `GET <searxng_url>/search?q=…&format=json`, plus an optional `Authorization: <searxng_auth_header>` (opened). Brave: `GET https://api.search.brave.com/res/v1/web/search?q=…&count=…`, header `X-Subscription-Token`. DuckDuckGo: `GET https://html.duckduckgo.com/html/?q=…`. The provider client is a plain `http.Client{Timeout: 15 * time.Second}`, exempt from §5.4. The tool's input schema keeps spec names, ranges and enums. Wire the builtin and the `/test` route; a failed test answers `200 {"ok":false,"error_code":…}`, which does not block saving. Inject `DuckDuckGoLastBlock` into portal via `SetMcpProviderBlockedAt`. Add archtest edges `internal/mcpgw/websearch` → {`internal/mcpgw`, `internal/mcpconf`, `internal/routing`}, and `internal/gateway` → `internal/mcpgw/websearch` (`internal/gateway` → `internal/mcpconf` was added in Task 3).
- [ ] **Step 4: Run the tests and gates.** Expected: PASS.
- [ ] **Step 5: Write the docs.**
- [ ] **Step 6: Commit.** Run `git commit -m "feat(mcp): built-in web search with SearXNG, Brave and DuckDuckGo"`.

### Task 8: `web_fetch` with HTML→Markdown

Spec: §5.3, §5.4.

**Files:**
- Create: `BE/mcpgw/websearch/fetch.go`, `markdown.go`, `fetch_test.go`, `markdown_test.go`, `testdata/article.html` + `article.md`, `testdata/table.html` + `table.md`, `testdata/latin1.html` (served with `charset=iso-8859-1`) + `latin1.md`, `testdata/meta_charset.html`, `testdata/nav_heavy.html` + `nav_heavy.md`
- Modify: `BE/mcpgw/websearch/server.go` (adds `Options.Fetch FetchOptions`), `BE/archtest/arch_test.go` (`internal/mcpgw/websearch` → `internal/safefetch`, and `internal/gateway` → `internal/safefetch`), `BE/gateway/mcp_builtins.go` (passes `safefetch.OwnAddrs(listenAddrs)`), `BE/gateway/server.go` and `BE/cmd/gateway/main.go` (carry the listen addresses `config.Addr`/`AgentAddr` into `ServerDeps` as strings)
- Docs: chapter §web_fetch (content rules, paging, no robots.txt (designer's call), untrusted content)

**Interfaces:**
- Consumes: `safefetch.NewClient`, `Options`, errors (Task 1).
- Produces: `type FetchOptions struct { Resolver safefetch.Resolver; DenyAddrs []netip.Addr; Transform func(safefetch.Options) safefetch.Options /* test seam, nil in production; tests pass safefetchtest.LoopbackOptions */ }` (the field `Options.Fetch FetchOptions` is added to `websearch.Options` here); `func HTMLToMarkdown(r io.Reader, contentType string, base *url.URL) (title, markdown string, err error)`; `func pageText(text string, start, max int) (page string, next int, more bool)`

- [ ] **Step 1: Write the failing tests**

```go
func TestHTMLToMarkdownFixtures(t *testing.T) // each fixture == its .md; scripts/styles/nav/forms dropped; headings "#", lists "- ", links "[t](abs)", code fences, pipe tables
func TestCharsetDecoding(t *testing.T) // latin1 header and <meta charset> both decode "Größe"
func TestWebFetchArgs(t *testing.T) // url "file:///x"/"ftp://x"/2049 chars → invalid_url; max_length 499 or 50001 → invalid_arguments; defaults max_length 10000, start_index 0
func TestWebFetchRefusals(t *testing.T) // filter refuses → "blocked_by_filter"; resolver → 10.0.0.1 → "address_not_public"; redirect to a blocklisted host → blocked_by_filter; 6 redirects → too_many_redirects; result text never contains the resolved IP
func TestWebFetchContentTypes(t *testing.T) // text/plain, text/markdown, application/json passed through; application/pdf → unsupported_content_type
func TestWebFetchPaging(t *testing.T) // 25000-char page, max_length 10000 → ends "\n\n[content truncated: call web_fetch again with start_index=10000 to continue]"; start_index 20000 → last 5000 chars, no trailer
func TestWebFetchCapAndHeaders(t *testing.T) // body > fetch_max_bytes → truncated at cap by web_fetch's own `io.LimitReader` (no error, marked; safefetch `MaxBytes` stays 0); UA "op-ai-gateway-web-fetch/<version>"; no Cookie/Authorization; 20 s timeout set
func TestWebFetchResultHead(t *testing.T) // text starts "URL: <final url>\nTitle: <title>\n\n"
```

- [ ] **Step 2: Run and see them fail.** Run `go test ./internal/mcpgw/websearch/ -run 'Fetch|Markdown|Charset'`.
- [ ] **Step 3: Implement.** Build `safefetch.NewClient(Options{Timeout: 20 * time.Second, MaxRedirects: 5, UserAgent: "op-ai-gateway-web-fetch/" + version, CheckURL: filter, …})`. Read the body with `io.LimitReader(body, fetch_max_bytes)` and mark truncation (spec §5.3: download capped, not refused). Apply `FetchOptions.Transform` when set (tests use loopback `httptest` servers through it) and `mcpconf.ExtraFilters(ctx)` together with the instance filter. Decode the charset with `charset.NewReader(body, contentType)`. The main-content extraction prefers `<main>`/`<article>` and otherwise the body minus `nav, header, footer, aside, form, script, style, noscript`. Paging counts runes.
- [ ] **Step 4: Run the tests, archtest and gates.** Expected: PASS.
- [ ] **Step 5: Write the docs.**
- [ ] **Step 6: Commit.** Run `git commit -m "feat(mcp): web_fetch with a public-address guard and HTML to Markdown"`.

### Task 9: Built-in images: shared helpers, loopback as the caller, image ids

Spec: §6.1–§6.5, §2 anti-goals (image RBAC). ADR-167.

**Files:**
- Create: `BE/imagewire/imagewire.go`, `BE/imagewire/imagewire_test.go` (move the tests of the three helpers from `BE/gateway/chat_runs_images_test.go`)
- Modify: `BE/gateway/chat_runs_images.go` (delete `imagePartsFrom` L779, `imageMediaType` L813, `upstreamErrorCode` L344, `imagesResponse` and the part types L64–L91; callers use `imagewire`), and every other caller (`grep -rn "imagePartsFrom\|imageMediaType\|upstreamErrorCode\|imagesResponse" BE/gateway`)
- Create: `BE/mcpgw/images/server.go`, `ids.go`, `multipart.go`, `sources.go`, `*_test.go`
- Create: `BE/gateway/mcp_image_relay.go`, `BE/gateway/mcp_image_relay_test.go`
- Modify: `BE/gateway/mcp_builtins.go` (registers `images.New(...)` with `ImageModels`, the relay, the store and the sealer)
- Modify: `BE/gateway/session_extract.go` (L61–L80: `Source = "mcp"` when `X-OP-MCP-Source` is present and `X-OP-Internal-Auth` is present; checked before the `chat` rule), `BE/portal/service_chats_blobs.go` (exported `SealMcpBlob`/`OpenMcpBlob` next to `sealChatBlob` L395), `BE/archtest/arch_test.go`, `FE/api/usage.ts` (source filter value `mcp`), the activity filter options component, `FE/i18n.ts` (`activitySourceMcp`)
- Docs: chapter §images, `docs/architecture/cross-cutting/telemetry-usage-observability.md` (`session_source = "mcp"`, session id `mcp:<slug>`), `docs/architecture/cross-cutting/compatibility-and-inference.md` (images via MCP), ADR-167 "Built-in image tools run as the caller's image request"

**Interfaces:**
- Produces (`package imagewire`, a leaf): `type Response struct` (was `imagesResponse`, same JSON), `func PartsFrom(resp Response) (json.RawMessage, error)`, `func MediaType(outputFormat string) (string, error)`, `func UpstreamErrorCode(body []byte, status string) string`
- Produces (`package images`):
  - `type Relay interface { Generate(ctx context.Context, p mcpgw.Principal, slug string, jsonBody []byte) (status int, body []byte, err error); Edit(ctx context.Context, p mcpgw.Principal, slug, contentType string, body []byte) (status int, body []byte, err error) }`
  - `type Models interface { ImageModels(ctx context.Context, token auth.Token, edit bool) ([]string, error) }`
  - `type Store interface { InsertMcpImage(ctx context.Context, img routing.McpImage, max int) error; McpImage(ctx context.Context, id string) (routing.McpImage, error) }`
  - `type Sealer interface { SealMcpBlob(raw []byte) (keyVersion int, sealed []byte); OpenMcpBlob(keyVersion int, sealed []byte) ([]byte, error) }`
  - `type Options struct { Relay Relay; Models Models; Store Store; Sealer Sealer; Fetch FetchSource; MaxSourceBytes int64; Now func() time.Time }`; `type FetchSource struct { Resolver safefetch.Resolver; DenyAddrs []netip.Addr }`; `func New(o Options) *Server` (implements `mcpgw.Builtin`)
  - Consts: `imageIDTTL = 24 * time.Hour`, `maxImageIDsPerPrincipal = 200`, id format `"img_" + 24 lowercase hex`
- Produces (`package gateway`): `type mcpImageRelay struct{ s *Server }` implementing `images.Relay`, and `func (s *Server) ImageModels(ctx, token auth.Token, edit bool) ([]string, error)` (`Portal.Models(ctx, token).Data` filtered by `Image` or `ImageEdit`)

- [ ] **Step 1: Write the failing tests**

```go
func TestRelayHeadersByPrincipalKind(t *testing.T) {
	// user: X-OP-Internal-Auth=<secret>, X-OP-Internal-User=<user id>, X-OP-Run-As-Token=<token id>, no Authorization
	// user with FullGrant (chat without run-as): no X-OP-Run-As-Token
	// service: Authorization=<original bearer>, X-OP-Internal-Auth=<secret>, no X-OP-Internal-User
	// all: X-OP-AI-Gateway-Session-ID="mcp:<slug>", X-OP-MCP-Source="1", target s.selfBaseURL
}
func TestMCPImageUsageIsAttributed(t *testing.T) // end-to-end through handleOpenAIImages with a stub image app: usage row session_source "mcp", session id "mcp:images", billing_unit image, principal = the caller
func TestGenerateImage(t *testing.T) // prompt ""/4001 → invalid_arguments; n 5 → invalid_arguments; model not usable → model_not_allowed and the enum lists only usable ∩ instance models; result: text "model: …\ncount: 2\nimage ids: img_…, img_…" then 2 image blocks with mimeType from output_format; no structuredContent
func TestEditImage(t *testing.T) // multipart parts model/prompt/image[/mask]/response_format=b64_json; output_format webp → invalid_arguments; model without edit → edit_not_supported; https source via safefetch (private address → address_not_public); data: gif → invalid_arguments; file path → invalid_arguments
func TestImageIDOwnershipAndExpiry(t *testing.T) // other principal → same "image_not_found" as unknown; after 24 h (fake clock) → image_not_found; 201st id evicts oldest; blob stored sealed (key_version 1 with cipher)
func TestImageBackendFailureWording(t *testing.T) // relay 503 → tool error text equals the chat image-run failure wording for that code
func TestSessionSourceMcpNeedsInternalSecret(t *testing.T) // marker without internal auth → source "header"/""
```

- [ ] **Step 2: Run and see them fail.** Run `go test ./internal/imagewire/ ./internal/mcpgw/images/ ./internal/gateway/ -run 'Relay|MCPImage|SessionSourceMcp'`.
- [ ] **Step 3: Implement.** Move the helpers unchanged, with exported names. Generate sends JSON `{model, prompt, response_format:"b64_json", n, size, output_format}`, with fields only when set. Edit builds multipart locally; the source type allow-list is png/jpeg/webp and the output formats are png/jpeg. `MaxSourceBytes` = `s.imageEditBodyLimit()`. Add archtest edges: `internal/imagewire` (leaf); `internal/mcpgw/images` → {`internal/mcpgw`, `internal/mcpconf`, `internal/routing`, `internal/auth`, `internal/safefetch`, `internal/imagewire`}; `internal/gateway` → `internal/imagewire`, `internal/mcpgw/images`.
- [ ] **Step 4: Run the tests, the existing image and chat-image suites, archtest and the gates.** Expected: PASS.
- [ ] **Step 5: Write the docs and ADR-167.** Then run the frontend gates.
- [ ] **Step 6: Commit.** Run `git commit -m "feat(mcp): built-in image tools that run as the caller's image request"`.

### Task 10: Sweepers and MCP system settings

Spec: §4.4 (retention), §6.5 (expiry), §7 (switch).

**Files:**
- Modify: `BE/portal/service_system_settings.go` (DTO ~L1011, request ~L1222, read ~L1786, validate+write ~L1979, `defer s.invalidateMcpModule()` next to L1909), `BE/portal/service_system_settings_touches_test.go` (`nonReconcileFields` L29 += `"McpEnabled"`, `"McpCallRetentionDays"`), `BE/portal/service_system_settings_test.go`
- Modify: `BE/cmd/gateway/prune.go`, `BE/cmd/gateway/main.go` (~L1316), `BE/cmd/gateway/prune_test.go`
- Modify: `FE/api/system.ts`, `FE/components/SystemSettings.tsx` (MCP panel next to the workload panel L639), `FE/components/SystemSettings.test.tsx`, `FE/i18n.ts`, `FE/components/shared/format.ts` (`errorLabelByCode` entry)
- Docs: `docs/architecture/reference/config-env.md` (rows `mcp_enabled` default off, `mcp_call_retention_days` 90, range 1–3650, near L260), chapter §retention

**Interfaces:**
- Produces (`package portal`): `SystemSettingsDTO.McpEnabled bool `json:"mcp_enabled"``, `McpCallRetentionDays int `json:"mcp_call_retention_days"``; request pointers of both; `const DefaultMcpCallRetentionDays = 90`, `MinMcpCallRetentionDays = 1`, `MaxMcpCallRetentionDays = 3650`; `func McpCallRetentionDays(values map[string]string) int`; `ErrMcpCallRetentionDaysInvalid = errors.New("system.mcp_call_retention_days_invalid")`
- Produces (`package main`): `mcpCallPruneInterval = 24 * time.Hour`, `mcpImagePruneInterval = time.Hour`, `type mcpPruner interface { SystemSettings(ctx) (map[string]string, error); PruneMcpToolCalls(ctx, before time.Time) (int64, error); PruneExpiredMcpImages(ctx, now time.Time) (int64, error) }`, `var startMcpPruneLoops = func(p mcpPruner) context.CancelFunc`, `func pruneMcpCallsOnce(ctx, p mcpPruner, now time.Time)`, `func pruneMcpImagesOnce(ctx, p mcpPruner, now time.Time)`

- [ ] **Step 1: Write the failing tests**

```go
func TestSystemSettingsMcpFields(t *testing.T) // defaults false/90; set 0 or 3651 → ErrMcpCallRetentionDaysInvalid; toggling mcp_enabled invalidates the 5 s module cache (McpModuleEnabled reflects it at once)
func TestPruneMcpCallsUsesCurrentRetention(t *testing.T) // retention 7 → PruneMcpToolCalls(now-7d); settings change picked up next pass
func TestPruneMcpImagesPassesNow(t *testing.T)
func TestMcpPruneErrorsAreLoggedAndSwallowed(t *testing.T)
```

Frontend test, `SystemSettings.test.tsx`: the MCP panel toggles `mcp_enabled` and saves `mcp_call_retention_days`, and an out-of-range value shows the label for `system.mcp_call_retention_days_invalid`.

- [ ] **Step 2: Run and see them fail.**
- [ ] **Step 3: Implement.** Follow the `CaptureRetentionDays` shape (L264–L272), `runLoop`/`loopOpts`, and the registration next to `startCapturePruneLoop` (SQL only). Add the `errorLabelByCode` entry and the i18n DE/EN keys.
- [ ] **Step 4: Run the tests plus the Go and frontend gates.** Expected: PASS.
- [ ] **Step 5: Write the docs.**
- [ ] **Step 6: Commit.** Run `git commit -m "feat(mcp): MCP system settings and retention sweepers"`.

### Task 11: Portal frontend for step 1

Spec: §4.5, §7.

**Files:**
- Create: `FE/api/mcpServers.ts` (+ `.test.ts`), `FE/api/mcpModule.ts`, `FE/components/McpServersView.tsx`, `McpServerEditor.tsx`, `McpServerResourceGroupsSection.tsx`, `ResourceGroupMcpServersPanel.tsx`, `McpCallsTable.tsx`, `TokenMcpAccessField.tsx`, `McpConnectPanel.tsx`, `FE/components/shared/mcpSnippets.ts` (+ `.test.ts`), `FE/components/shared/mcpLabels.ts`, and colocated `*.test.tsx` for each component
- Modify: `FE/api.ts`, `FE/api/tokens.ts`, `FE/api/services.ts`, `FE/api/resourceGroups.ts` (`mcp_server_ids: string[]`, `setResourceGroupMcpServers`), `FE/components/shared/types.ts` (`View` += `'mcpServers'`), `FE/components/views.tsx` (entry `href: '/mcp-servers'`, gate `ctx.mcpEnabled && ctx.isAdmin`; `ViewGateCtx.mcpEnabled`), `FE/components/NavSidebar.tsx`, `FE/App.tsx` (probe like L355–L369), `FE/components/TokenList.tsx`, `FE/components/ServiceTokensSection.tsx`, `FE/components/ResourceGroupsView.tsx` (section like L966), `FE/i18n.ts`, `FE/i18n.test.ts`, `FE/components/shared/format.ts`, and fixtures in `App.test.tsx`, `NavSidebar.test.tsx`, `ResourceGroupsView.test.tsx`

**Interfaces:**
- Consumes: the HTTP API of Tasks 3, 4, 7 and 10.
- Produces (TS):
  - `type McpServer = { id: string; slug: string; name: string; description: string; kind: 'builtin_web_search' | 'builtin_images' | 'container'; enabled: boolean; settings: Record<string, unknown>; resource_group_ids: string[]; provider_blocked_at?: string; created_at: string; updated_at: string }`
  - `type McpServerRef = { id: string; slug: string; name: string; kind: string; approval: string }`
  - `mcpServersApi(fetcher: Fetcher)` → `listMcpServers`, `createMcpServer`, `updateMcpServer`, `deleteMcpServer`, `testMcpServer`, `setMcpServerResourceGroups`, `mcpServerCalls`, `tokenMcpCalls`, `myMcpServers`, `serviceMcpServers`
  - `mcpModuleEnabled(fetcher): Promise<boolean>`
  - `mcpSnippets(base: string, slug?: string): { claudeCli: string; claudeJson: string; codexToml: string; vscodeJson: string; cursorJson: string }`

- [ ] **Step 1: Write the failing tests**

```ts
it('builds exact client snippets without a secret', () => {
  const s = mcpSnippets('https://gw.example');
  expect(s.claudeJson).toBe('{"mcpServers":{"op-gateway":{"type":"http","url":"https://gw.example/mcp","headers":{"Authorization":"Bearer ${OP_GATEWAY_TOKEN}"}}}}');
  expect(s.claudeCli).toBe('claude mcp add --transport http op-gateway https://gw.example/mcp --header "Authorization: Bearer ${OP_GATEWAY_TOKEN}"');
  expect(s.codexToml).toBe('[mcp_servers.op-gateway]\nurl = "https://gw.example/mcp"\nbearer_token_env_var = "OP_GATEWAY_TOKEN"\n');
  expect(JSON.parse(s.vscodeJson).inputs[0]).toEqual({ type: 'promptString', id: 'op-gateway-token', description: 'OnPrem AI Gateway token', password: true });
  expect(JSON.parse(s.vscodeJson).servers['op-gateway'].headers.Authorization).toBe('Bearer ${input:op-gateway-token}');
  expect(JSON.parse(s.cursorJson).mcpServers['op-gateway'].headers.Authorization).toBe('Bearer ${env:OP_GATEWAY_TOKEN}');
  expect(mcpSnippets('https://gw.example', 'websearch').claudeJson).toContain('"op-gateway-websearch":{"type":"http","url":"https://gw.example/mcp/websearch"');
});
```

Component tests:
- `McpServersView`: list, create web search (DDG warning "no guarantee" visible when `duckduckgo` is chosen; an empty-allowlist warning), the test button result, delete confirm, secret fields show "set"/"not set" and send `""` only on clear.
- `TokenMcpAccessField`: `none`/`all`/`selected` + picker from `myMcpServers`; a selected id missing from `mcp_effective_servers` is marked "no longer granted".
- `McpConnectPanel`: base = `connectBinaries().gateway_url || window.location.origin`, and the endpoint dropdown switches the URLs.
- `NavSidebar`: hidden while `mcpEnabled` is false.
- `i18n.test.ts`: a DE/EN parity test for every `mcp*` key.

- [ ] **Step 2: Run and see them fail.** Run `cd gateway/frontend && npx vitest run src/components/shared/mcpSnippets.test.ts src/components/Mcp*`.
- [ ] **Step 3: Implement** the components following `WorkloadContainersView.tsx`/`WorkloadContainerEditor.tsx`, the token dialog state (`TokenList.tsx` L352–L431), and `ResourceGroupContainersPanel.tsx`. The Cursor snippet builder carries the code comment `// unverified against a real Cursor`. Error labels: `mcp.domain_invalid`, `mcp.slug_invalid`, `mcp.slug_taken`, `mcp.slug_immutable`, `mcp.kind_invalid`, `mcp.settings_invalid`, `mcp.module_disabled`, `mcp.server_not_found`, `token.mcp_server_not_granted`, `token.mcp_access_invalid`, `system.mcp_call_retention_days_invalid`.
- [ ] **Step 4: Run the frontend gates.** Expected: all green.
- [ ] **Step 5: Commit.** Run `git commit -m "feat(mcp): portal pages for MCP servers, token access and client snippets"`.

---

## Phase B — Step 1b: hosted web search for local models (spec §15)

### Task 12: Token setting `hosted_web_search_server_id`

Spec: §15.2. Migration **148**.

**Files:**
- Modify: `BE/store/migrate.go` (`{version: 148, name: "token_hosted_web_search", up: migration148Up}`), create `BE/store/migration148_token_hosted_web_search_test.go`, modify `schema_column_coverage_test.go`, `models.go`, `sqlite_token.go`, `auth/token_store.go`, `portal/service.go`, `portal/service_services.go`, `portal/memory_directory.go`, `gateway/portal_token_endpoints.go`
- Modify: `FE/api/tokens.ts`, `FE/api/services.ts`, `FE/components/TokenList.tsx`, `FE/components/ServiceTokensSection.tsx`, `FE/i18n.ts`, `FE/components/shared/format.ts` (label for `token.hosted_web_search_kind_invalid`), and the related tests
- Docs: data-model (migration 148), security-auth-rbac §4, chapter §hosted web search (token setting)

**Interfaces:**
- Produces: `auth.Token.HostedWebSearchServerID string`; `TokenRecord.HostedWebSearchServerID`. DTOs gain `HostedWebSearchServerID string `json:"hosted_web_search_server_id"`` and `HostedWebSearchActive bool `json:"hosted_web_search_active"`` (false when set but lapsed). Requests gain `*string`. New sentinel `ErrTokenHostedWebSearchKindInvalid = errors.New("token.hosted_web_search_kind_invalid")`, which maps to 400. `portal.Service.McpGrantedServer(ctx, principal auth.Token, serverID string) (routing.McpServer, error)` returns the server when it is enabled and granted, and `ErrMcpServerNotFound` otherwise.

- [ ] **Step 1: Write the failing tests.** `TestMigration148` (the column `hosted_web_search_server_id text not null default ''`, no FK, idempotent). `TestTokenHostedWebSearchValidation`: an ungranted id → `token.mcp_server_not_granted`; an images instance → `token.hosted_web_search_kind_invalid`; `""` clears. `TestTokenHostedWebSearchIndependentOfMcpAccess`: `mcp_access none` + setting → accepted. `TestHostedWebSearchActiveFlag`: the server is disabled after saving → DTO `hosted_web_search_active false`, and the id is kept. Frontend test: the token dialog shows "Web search for local models" with a picker of granted `builtin_web_search` servers, and a lapsed setting is marked; `token.hosted_web_search_kind_invalid` resolves to its label.
- [ ] **Step 2: Run and see them fail**, including the postgres leg.
- [ ] **Step 3: Implement** end to end, following the `DecisionsEmulation` precedent (migration120Up, recon §3).
- [ ] **Step 4: Run the Go gates incl. postgres, archtest, regeneration and the frontend gates.**
- [ ] **Step 5: Write the docs and commit.** Run `git commit -m "feat(mcp): per-token hosted web search setting"`.

### Task 13: Hosted-search loop core and the Responses (Codex) translate path

Spec: §15.1, §15.3, §15.4 (Codex), §15.5 (Codex). ADR-168.

**Files:**
- Create: `BE/compat/hosted_search.go` (+ test): parse the hosted tools from Responses bodies
- Create: `BE/gateway/hosted_search.go` (activation, tool injection, executor, limits), `BE/gateway/hosted_search_responses.go` (Responses item emitters), `BE/gateway/hosted_search_test.go`, `BE/gateway/hosted_search_responses_test.go`
- Modify: `BE/gateway/inference_handlers.go` (`handleOpenAIResponses` L80–L159), `BE/gateway/inference_complete.go` (`completeOn` and `completeStreamResponses` L331 get a round primitive), `BE/gateway/stream_session.go` (`streamRound`), `BE/gateway/switch_history.go` (L79–L95 and L260: `web_search_call` → a note when active), `BE/mcpgw/inprocess.go` (`CallServerTool`)
- Docs: chapter §hosted web search (loop, limits, what Codex sees), glossary (hosted web search), `compatibility-and-inference.md` (`web_search` emulation for non-OpenAI targets), ADR-168 "The gateway executes clients' hosted web search for non-vendor targets, switched per token" (the spec lists no ADR for 1b; added because it changes the compat contract)

**Interfaces:**
- Consumes: `mcpgw.Gateway.CallServerTool` (rate limit and call record apply, spec §15.3.2; hits come back in `Result.Structured`; `websearch.Server.Search` is not used here), `mcpconf.WithExtraFilters` (Task 3), the `web_fetch` builtin (Task 8), `auth.Token.HostedWebSearchServerID` and `portal.McpGrantedServer` (Task 12).
- Produces (`package compat`): `type HostedWebSearch struct { Present bool; AllowedDomains, BlockedDomains []string; MaxUses int }`; `func ResponsesHostedWebSearch(raw []byte) HostedWebSearch` (`tools[].type == "web_search"` or `"web_search_preview"`; `filters.allowed_domains`)
- Produces (`package mcpgw`): `func (g *Gateway) CallServerTool(ctx context.Context, p Principal, endpoint, serverID, tool string, args json.RawMessage) (Result, error)` (rate limit and call record as on `/mcp`; the grant is checked by the caller; refused when the MCP module is off, D1)
- Produces (`package gateway`):
  - `type hostedSearch struct { server routing.McpServer; spec compat.HostedWebSearch; maxSearches int; used int; extra mcpconf.Filter /* client domain narrowing, put on the call context with mcpconf.WithExtraFilters */; flavor string }`
  - `func (s *Server) hostedSearchFor(ctx context.Context, token auth.Token, target routing.Target, flavor string, spec compat.HostedWebSearch) (*hostedSearch, bool)`. It is active only when all hold: the MCP module is on (`mcp_enabled`, D1), the token setting is set, `McpGrantedServer` succeeds and the kind is `builtin_web_search`, `spec.Present`, and the target is not the native vendor (Responses: `switchTargetClassOf(t) != switchClassOpenAIVendor`; Messages: `!= switchClassAnthropicVendor`). A lapsed setting logs `hosted_web_search.inactive` (reason) and returns false.
  - `func (h *hostedSearch) injectTools(req *inference.Request)`: `web_search(query)` and, for Responses only, `open_page(url)`. A name already used by a client function tool is skipped, with the log `hosted_web_search.name_collision`.
  - `func (h *hostedSearch) execute(ctx context.Context, s *Server, p mcpgw.Principal, call inference.ToolCall) (hostedOutcome, error)`; `type hostedOutcome struct { Query, URL string; Hits []websearch.Hit; Text string; IsError bool }`. `execute` calls `CallServerTool` only (never `websearch.Server.Search`) and takes `Hits` from `Result.Structured`.
  - Consts: `hostedMaxSearches = 5`; `hostedLimitReachedCode = "search_limit_reached"`; tool names `hostedToolSearch = "web_search"`, `hostedToolOpenPage = "open_page"`

Loop algorithm (shared by the translate and native paths; the signatures do not determine it):

```text
rounds: for {
  resp := upstream(req)                         // ordinary upstream call; usage += resp.Usage
  injected, client := split(resp.ToolCalls)     // by injected tool names
  if len(injected) == 0 { emit final; break }
  cap := min(5, spec.MaxUses>0 ? spec.MaxUses : 5)   // web_search and open_page both count (the cap bounds outbound fetches too)
  for c in injected {
    if used >= cap { append call + tool result "search_limit_reached" (not executed, no progress item); continue }
    emit progress(c); out := execute(c); used++; append call+result to req.Messages
  }
  if len(client) > 0 { emit resp with client calls only; break }   // client calls stay intact
  if used >= cap { remove injected tools from req }   // withdrawn for the next round (spec §15.3.3)
}
record ONE usage row with the summed usage (and energy) for the client request
```

- [ ] **Step 1: Write the failing tests**

```go
func TestHostedSearchActivation(t *testing.T) // setting off → inactive and body/tools exactly as before (golden compare with today's translate output); OpenAI vendor target → inactive; local target + granted instance → active; lapsed grant → inactive + log "hosted_web_search.inactive"; module off → inactive
func TestHostedSearchRoundLimit(t *testing.T) // stub model always calls web_search → exactly 5 executions, 6th round has no injected tools; MaxUses 2 → 2
func TestHostedSearchOverBudgetCallsNotExecuted(t *testing.T) // one round with 7 web_search calls → 5 executed, calls 6 and 7 get tool result search_limit_reached and no search runs; transcript stays valid (every call has a result); injected tools withdrawn next round
func TestHostedSearchOpenPageCountsTowardCap(t *testing.T) // 3 web_search + 3 open_page in one round → 5 executed, the 6th gets search_limit_reached
func TestHostedSearchInactiveWhenMcpModuleOff(t *testing.T) // D1: token setting set and granted instance, mcp_enabled off → hostedSearchFor inactive (request untouched, golden); switching it on activates; an in-flight CallServerTool after switch-off is refused
func TestHostedSearchClientCallMixing(t *testing.T) // round with web_search + client "shell" → search executed first, response to client contains only the shell call, no injected call leaks
func TestHostedSearchNarrowsWithClientDomains(t *testing.T) // instance blocklist [] + client filters.allowed_domains [a.com] → hits outside a.com dropped; client list cannot re-allow an instance-blocked domain
func TestHostedSearchUsageSummed(t *testing.T) // 3 rounds with usage 10/20/30 input → one usage row input_tokens 60; call records endpoint "hosted_responses"
func TestResponsesStreamWebSearchItems(t *testing.T) {
	// SSE order per search: response.output_item.added {type:"web_search_call",status:"in_progress",action:{type:"search",query}},
	// response.web_search_call.in_progress, response.web_search_call.searching, response.web_search_call.completed,
	// response.output_item.done {status:"completed"}; open_page → action {type:"open_page",url}
	// results never appear in client frames; final message text streams; url_citation annotations for cited result URLs
	// output_index strictly increasing across rounds; exactly one response.created and one response.completed
}
func TestResponsesNonStreamingContainsItems(t *testing.T) // output[] has web_search_call items before the message
func TestCodexHistoryNoteWhenActive(t *testing.T) // input web_search_call {action:{query:"x"}} → user-visible note "searched for: x" for the local model; with the setting off → dropped as today (#466 behaviour unchanged)
func TestHostedSearchBadArgumentsAndDisconnect(t *testing.T) // Review Focus 4: args "" / "{" → tool error fed back as the result, counts toward the cap; client cancels mid-round → status canceled, one usage row
```

- [ ] **Step 2: Run and see them fail.** Run `go test ./internal/compat/ ./internal/gateway/ -run 'HostedSearch|ResponsesStreamWebSearch|CodexHistoryNote'`.
- [ ] **Step 3: Implement.** Add `func (ss *streamSession) streamRound(req inference.Request, handler func(inference.StreamEvent) error) (inference.Usage, error)`, which reuses the resolved target, and a buffered twin in `completeOn`. Both record usage once at the end (`ss.finish`/`recordUsage`) with the summed usage. In `handleOpenAIResponses`, run `hostedSearchFor` after `pf` is known. When it is active and the resolved target is translate-mode, take the translate path. Native passthrough is Task 15. Progress SSE events keep the stream alive between rounds. Non-streaming rounds stay within the path's existing deadline (`runDeadlineFor` is not involved). Check the idle watchdog of `completeStreamResponses`: it must reset per upstream round, not per client frame only.
- [ ] **Step 4: Run the tests, the full `internal/gateway` and `internal/compat` suites, and the gates.** Expected: PASS.
- [ ] **Step 5: Write the docs and ADR-168.**
- [ ] **Step 6: Commit.** Run `git commit -m "feat(mcp): execute Codex hosted web search for local models"`.

### Task 14: Anthropic (Claude Code) translate path, sealed results and replay

Spec: §15.1, §15.3, §15.4 (Claude Code), §15.5 (Claude Code).

**Files:**
- Modify: `BE/compat/hosted_search.go` (+ test), `BE/compat/anthropic.go` (L164: a `web_search_20250305` tool is no longer forwarded as a schema-less function; `compat` always drops it and reports it through `AnthropicHostedWebSearch`; the gateway's `injectTools` adds the `web_search` function when active)
- Create: `BE/gateway/hosted_search_messages.go`, `BE/gateway/hosted_search_messages_test.go`, `BE/gateway/hosted_search_seal.go` (+ test)
- Modify: `BE/gateway/inference_handlers.go` (`handleAnthropicMessages` L161), `BE/gateway/inference_complete.go` (`completeStreamAnthropic` L553)
- Docs: chapter §hosted web search (Claude Code blocks, sealing), security chapter (sealed `encrypted_content` bound to the principal)

**Interfaces:**
- Produces (`package compat`): `func AnthropicHostedWebSearch(raw []byte) HostedWebSearch` (`tools[].type == "web_search_20250305"`; `allowed_domains`, `blocked_domains`, `max_uses`); `type ReplayedSearch struct { ToolUseID, Query string; Sealed []string }`; `func AnthropicReplayedSearches(raw []byte) []ReplayedSearch`
- Produces (`package gateway`): `func (s *Server) sealSearchResult(p mcpgw.Principal, hit websearch.Hit) (string, error)` and `func (s *Server) openSearchResult(p mcpgw.Principal, encrypted string) (websearch.Hit, bool)`. Sealing is per result: each `web_search_result` entry carries its own `encrypted_content` (spec §15.4) and `ReplayedSearch.Sealed []string` holds one string per result. `encrypted_content` = base64url of `{"v": keyVersion, "s": base64(sealed)}` where `keyVersion, sealed = SealMcpBlob(json{principal, hit})`; `OpenMcpBlob(v, s)` reads it back. A wrong principal, a bad seal or a malformed envelope returns `(Hit{}, false)`.

Behaviour change, stated: with the setting off, a `web_search_20250305` tool is **dropped** (no longer forwarded as a schema-less function). This fixes the broken state described in spec §15.1. Spec §15.6 "behave exactly as before" therefore holds for Codex. For Claude Code, the only difference is that the broken forward is removed; the ADR-168 consequence notes this.

- [ ] **Step 1: Write the failing tests**

```go
func TestMessagesStreamServerToolBlocks(t *testing.T) {
	// per search: content_block_start {type:"server_tool_use", id:"srvtoolu_…", name:"web_search", input:{query}}
	// then content_block_start {type:"web_search_tool_result", tool_use_id, content:[{type:"web_search_result", url, title, page_age?, encrypted_content}]}
	// final message_delta usage.server_tool_use.web_search_requests == number of searches
	// only web_search injected (no open_page); block indexes strictly increasing across rounds
}
func TestSealedResultsBoundToPrincipal(t *testing.T) // seal one hit as user A, open as A → the hit; open as B → (Hit{},false); tampered or key version stripped → (Hit{},false); the encoded form decodes to {v,s}
func TestAnthropicCompatAlwaysDropsHostedTool(t *testing.T) // compat output never contains a web_search_20250305 function, active or not; with the gateway active the upstream request carries exactly one injected web_search function (from injectTools)
func TestMessagesReplayUnsealsEarlierSearches(t *testing.T) // history with server_tool_use + web_search_tool_result → local model sees assistant tool call web_search{query} + tool result text (FormatHits); foreign principal → empty result text
func TestAnthropicMaxUsesLowersNeverRaises(t *testing.T) // max_uses 2 → 2; max_uses 9 → 5
func TestAnthropicHostedToolDroppedWhenInactive(t *testing.T) // setting off → upstream request has no "web_search" function tool
```

- [ ] **Step 2: Run and see them fail.**
- [ ] **Step 3: Implement** on the Task 13 primitives. The call record endpoint is `hosted_messages`.
- [ ] **Step 4: Run the tests and gates.**
- [ ] **Step 5: Write the docs and commit.** Run `git commit -m "feat(mcp): execute Claude Code web search for local models with sealed results"`.

### Task 15: Hosted search on native-passthrough targets

Spec: §15.3 applies to every non-vendor target. The spec names only the compat path, but Codex and Claude Code reach most local apps through native passthrough (`tryProxyNative`, `inference_handlers.go` L124/L189; the translate path cannot parse rich Codex bodies). Without this task, step 1b would not reach its main users. Plan decision: cover passthrough with raw rounds in the client's own flavor.

**Files:**
- Create: `BE/gateway/hosted_search_native.go`, `BE/gateway/hosted_search_native_test.go`
- Modify: `BE/gateway/native_passthrough.go` (`tryProxyNative` L413 / `relayPassthroughTarget` L502: when `hostedSearchFor` is active, hand over to `s.relayHostedNative`), `BE/gateway/switch_history.go` (sanitize before each round)
- Docs: chapter §hosted web search (passthrough rounds)

**Interfaces:**
- Consumes: `hostedSearch` (Task 13), the emitters of Tasks 13 and 14, `parsePassthroughUsage`/`mergePassthroughUsage` (`native_passthrough.go` L2104/L2125).
- Produces: `func (s *Server) relayHostedNative(w http.ResponseWriter, r *http.Request, pr passthroughRequest, target routing.Target, h *hostedSearch) bool`, with the same meaning as `relayPassthroughTarget` (true = handled, false = fail over to the next target when the first round fails); `func rewriteHostedTools(raw []byte, flavor string, h *hostedSearch) ([]byte, error)`, which replaces the hosted tool in the raw `tools` array with function tools, keeps every other field byte-for-byte, and removes them when the cap is reached; `func appendHostedTurn(raw []byte, flavor string, calls []inference.ToolCall, outs []hostedOutcome) ([]byte, error)`. For Responses it appends `function_call` + `function_call_output` items to `input`. For Messages it appends an assistant `tool_use` message and a user `tool_result` message.

Each round is sent upstream streaming. Text and reasoning deltas are forwarded live. Injected `function_call` items / `tool_use` blocks are held back. The upstream's terminal event (`response.completed` / `message_stop`) is held until the round's decision. Output indexes are renumbered across rounds. The client sees exactly one created and one completed event.

- [ ] **Step 1: Write the failing tests.** `TestNativeHostedResponsesRounds` (stub llama.cpp `/v1/responses` SSE: round 1 calls `web_search`, round 2 answers; client frames as in `TestResponsesStreamWebSearchItems`; the upstream 2nd request body contains the `function_call_output`; unknown body fields survive byte-identical). `TestNativeHostedMessagesRounds` (same for `/v1/messages`). `TestNativeHostedUsageOneRow` (one usage row, the sum of both rounds). `TestNativeHostedInactiveIsUntouched` (setting off → upstream body byte-identical to today).
- [ ] **Step 2: Run and see them fail.**
- [ ] **Step 3: Implement.** Reuse `nativeCopier`'s usage scanner per round and the failover/admission handling of `relayPassthroughTarget` for the first round only. Later rounds stay on the resolved target.
- [ ] **Step 4: Run the tests and the full gateway suite.**
- [ ] **Step 5: Write the docs and commit.** Run `git commit -m "feat(mcp): hosted web search on native passthrough targets"`.

---

## Phase C — Step 2: MCP servers in containers (spec §16)

### Task 16: Agent router: MCP header move, per-user instances, document fields, feature flag

Spec: §16.2, §16.3 (flag). ADR-169.

**Files:**
- Modify: `AG/wlrt/router.go` (`ServeHTTP` L128, `splitPath` L219, Rewrite L157–L170), `AG/wlrt/policy.go` (`ContainerSpec` L27), `AG/wlrt/runtime.go`, `AG/wlrt/lifecycle.go`, `AG/wlrt/admit.go`, `AG/wlrt/status.go`, `AG/sample/sample.go` (L229), `AG/agent/features.go` (flag + `sinceWorkloadMCP = "0.37.0"`), `AG/agent/agent.go` (L686 `Version = "0.37.0"`)
- Create: `AG/wlrt/instances.go`, `AG/wlrt/instances_test.go`. Modify `AG/wlrt/router_test.go`.
- Docs: `docs/architecture/cross-cutting/workload-containers.md` (the router's MCP header, per-user instances), `docs/architecture/cross-cutting/agent-runtime-manager.md` (flag `workload_mcp`, version 0.37.0), `docs/architecture/reference/config-env.md` (agent flag row; `check-docs` checks agent flags), `docs/architecture/12-glossary.md` (per-user instance, instance key), ADR-169 "Container MCP servers are reached through the router with a moved JWT header; per-user instances are keyed by credentials version"

**Interfaces:**
- Produces (agent):
  - `ContainerSpec` gains `WorkloadType string `json:"workload_type"``, `Transport string `json:"transport"``, `PerUser bool `json:"per_user"``, `MaxInstances int `json:"max_instances"``. They are part of the spec hash.
  - `sample.WorkloadContainerStatus.Instances []WorkloadInstanceStatus `json:"instances,omitempty"``; `type WorkloadInstanceStatus struct { Key, State string; LastUsed time.Time `json:"last_used"` }`
  - The router ensurer interface gains `EnsureInstance(ctx context.Context, id, key string, env map[string]string) (addr string, release func(), err error)` and `WorkloadType(id string) string`. Errors: `ErrInstanceEnvRequired`, which answers `409 {"code":"instance_env_required"}`, and `ErrUnavailable{Reason: "instance_limit"}`.
  - Headers: `X-OP-MCP-Authorization` (moved to `Authorization` only when `WorkloadType(id) == "mcp"`, deleted always), `X-OP-Instance-Env` (base64 JSON map, used only to create, deleted before forwarding, never logged or cached)
  - `FeatureWorkloadMCP = "workload_mcp"`
  - The instance key matches `^[0-9a-f]{24}$`. The Docker name is `<container name>-u-<key>`.

- [ ] **Step 1: Write the failing tests**

```go
func TestRouterMovesMcpAuthorizationOnlyForMcp(t *testing.T) // mcp container: upstream Authorization == X-OP-MCP-Authorization value, header gone; generic container: header deleted, no Authorization
func TestRouterPerUserInstancePath(t *testing.T) // /c/<id>/u/<key>/mcp → instance addr, path "/mcp"; bad key → 404 container.not_found
func TestRouterInstanceEnvRequired(t *testing.T) // missing instance, no header → 409 instance_env_required; with header → created, header not forwarded, not in logs (capture), not in disk cache dir
func TestExistingInstanceIgnoresEnvHeader(t *testing.T)
func TestInstanceLimitLRU(t *testing.T) // max 2: 3rd user stops least-recently-used idle instance; none idle → 503 reason instance_limit
func TestRouterConcurrentInstanceCreateOnce(t *testing.T) // Review Focus 3: 10 parallel requests with env for the same key → one EnsureInstance create, all 200
func TestHeaderEnvCannotOverrideDefinitionEnv(t *testing.T) // colliding names dropped
func TestStatusSampleListsInstances(t *testing.T)
func TestFeatureRegistryHasWorkloadMCP(t *testing.T) // existing guard test passes with Since "0.37.0" <= Version
```

- [ ] **Step 2: Run and see them fail.** Run `cd server-agent && go test ./internal/wlrt/ ./internal/agent/`.
- [ ] **Step 3: Implement.** Admission counts every instance. The definition's limits apply per instance. Per-user instances are never pinned and idle out like on-demand containers.
- [ ] **Step 4: Run the agent gates** (`golangci-lint fmt --diff` + `run`, `go test ./...`, archtest), plus the linux-tagged tests in the container per repo practice when Docker code changes.
- [ ] **Step 5: Write the docs and ADR-169.**
- [ ] **Step 6: Commit.** Run `git commit -m "feat(agent): route MCP containers with a moved JWT header and per-user instances"`.

### Task 17: Agent stdio relay

Spec: §16.3. ADR-170.

**Files:**
- Modify: `AG/wlrt/docker/client.go` (`Logs` follower gets a stdout switch; `CreateConfig` L115 gains `OpenStdin`, `AttachStdin`, `AttachStdout`, `AttachStderr`, `StdinOnce`, `Tty`; new `Attach`, `Restart`), `AG/wlrt/router.go`, `AG/wlrt/lifecycle.go` (stdio containers get no published port)
- Create: `AG/wlrt/stdio_relay.go`, `AG/wlrt/stdio_relay_test.go`, `AG/wlrt/docker/attach_test.go`
- Docs: `workload-containers.md` (stdio relay), ADR-170 "The agent bridges stdio MCP servers as a raw message relay, one relay per instance"

**Interfaces:**
- Produces: `type AttachedStream struct { Stdin io.WriteCloser; Stdout io.Reader; Close func() error }`; `func (c *Client) Attach(ctx context.Context, id string) (*AttachedStream, error)` (hijacked `POST /containers/{id}/attach?stream=1&stdin=1&stdout=1&stderr=0`, spec §16.3: stdout only; the frame demux reuses `docker.Demux` (`client.go:713`) instead of a second 8-byte parser). For stdio containers the log follower requests `stdout=0`, so the JSON-RPC stream (tool arguments, results, per-user credentials) never reaches the log hub (spec §4.4); stderr still goes to the log hub as today.; `func (c *Client) Restart(ctx context.Context, id string, grace time.Duration) error`
- Router: `GET /c/<id>[/u/<key>]/stdio` with `Connection: Upgrade`, `Upgrade: op-mcp-stdio` → `101 Switching Protocols`, then newline-delimited bytes both ways. Without the upgrade it answers `400 router.upgrade_required`. An HTTP path on a stdio container answers `400 router.stdio_only`.

- [ ] **Step 1: Write the failing tests.** `TestAttachDemux` (uses `docker.Demux`; stdout frames split across chunk boundaries arrive on `Stdout`; the attach request has `stdout=1` and `stderr=0`). `TestStdioLogFollowerSkipsStdout` (the follower of a stdio container requests `stdout=0`, so stdout bytes never reach the log hub; a generic container still follows both). `TestStdioRelayRoundTrip` (a fake attach echoes a JSON-RPC line). `TestNewRelayClosesOldAndRestarts` (a second relay → the first conn is closed and `Restart` is called once before the bridge). `TestStdioRelayNeedsUpgrade`. `TestStdioExitEndsInstance` (the process exits → the instance is removed and the next request starts a new one). `TestStdioCreateConfig` (`OpenStdin`, `AttachStdin`, `AttachStdout` true, `StdinOnce` false, `Tty` false (the demux depends on it), no `PortBindings`).
- [ ] **Step 2: Run and see them fail.**
- [ ] **Step 3: Implement.** The relay holds `rt.Open(id)` for its lifetime, as upgrade requests already do (L154).
- [ ] **Step 4: Run the agent gates**, including the linux-tagged tests in the container.
- [ ] **Step 5: Write the docs and ADR-170, then commit.** Run `git commit -m "feat(agent): stdio relay for MCP servers in containers"`.

### Task 18: Gateway: container MCP servers, workload type, user credentials

Spec: §16.1, §16.2 (document), §16.6. Migration **149**.

**Files:**
- Modify: `BE/store/migrate.go` (`{version: 149, name: "mcp_container_servers", up: migration149Up}`), create `BE/store/migration149_mcp_container_servers_test.go`, modify `schema_column_coverage_test.go`, `routing/workload_containers.go` (`WorkloadContainer.WorkloadType` L32), `store/sqlite_workload_containers.go`, `routing/memory_store_workload_containers.go`, `routing/mcp_servers.go` (+ credentials store methods), `store/sqlite_mcp_servers.go`, `routing/memory_store_mcp_servers.go`
- Modify: `BE/mcpconf/settings.go` (`ContainerSettings`), `BE/portal/service_mcp_servers.go` (container kind), `BE/portal/service_workload_containers.go` (DTO/request `workload_type`), `BE/portal/service_workload_container_access.go` (L24/L60: refuse `mcp`), `BE/portal/service_workload_document.go` (`AgentWorkloadContainerDTO` L37 + `agentWorkloadContainer` L334 + `workloadSpecHash` L316)
- Create: `BE/portal/service_mcp_credentials.go` (+ test), `BE/gateway/portal_mcp_connection_endpoints.go` (+ test)
- Modify: `BE/gateway/error_map.go` (rows for every new sentinel below)
- Docs: data-model (migration 149, `mcp_user_credentials`), `workload-containers.md` (`workload_type`), chapter §container servers, api-surface, openapi

**Interfaces:**
- Produces:
  - `routing.WorkloadContainer.WorkloadType string` (`"generic"`|`"mcp"`)
  - `routing.McpUserCredentials{UserID, ServerID string; Values json.RawMessage /* every value enc: */; Version int; UpdatedAt time.Time}`; store methods `McpUserCredentials(ctx, userID, serverID string) (McpUserCredentials, error)`, `PutMcpUserCredentials(ctx, c McpUserCredentials) (McpUserCredentials, error)` (version incremented), `DeleteMcpUserCredentials(ctx, userID, serverID string) error`
  - `mcpconf.ContainerSettings{Transport, McpPath, Identity string; UserCredentials []CredentialField; MaxInstances, CallsPerMinute int; Approval string}`; `CredentialField{Name, Label, Env string; Required bool}`. Defaults: `mcp_path` `/mcp`, `max_instances` 20 (1..200), `approval` `required`, at most 10 fields. `env` matches `^[A-Z][A-Z0-9_]{0,63}$`, does not collide with the definition env, and is not `OP_*`.
  - Portal sentinels: `ErrContainerMcpNotLinkable` (`container.mcp_not_linkable`, 400), `ErrMcpAgentUnsupported` (`mcp.agent_unsupported`, 400), `ErrMcpContainerNotMcp` (`mcp.container_not_mcp`, 400), `ErrMcpIdentityTransportInvalid` (`mcp.identity_transport_invalid`, 400), `ErrMcpPerUserNotPinnable` (`mcp.per_user_not_pinnable`, 400), `ErrMcpCredentialsInvalid` (`mcp.credentials_invalid`, 400), `ErrMcpContainerInUse` (`mcp.container_in_use`, 400: one container definition is one MCP server)
  - `McpServerRequest` gains `ContainerID *string `json:"container_id"``; `McpServerDTO` gains `ContainerID string `json:"container_id,omitempty"``. It is set on create and immutable afterwards, like the slug (`ErrMcpContainerImmutable`, `mcp.container_immutable`, 400).
  - `AgentWorkloadContainerDTO` gains `WorkloadType`, `Transport`, `PerUser`, `MaxInstances` (JSON as in Task 16)
  - `type McpConnectionDTO struct { ServerID string `json:"server_id"`; Slug, Name string; Fields []McpCredentialFieldDTO `json:"fields"` }` (snake_case tags throughout); `McpCredentialFieldDTO{Name, Label string; Required, Set bool}`; `MyMcpConnections(ctx, p auth.Token) ([]McpConnectionDTO, error)`; `SetMyMcpCredentials(ctx, p auth.Token, serverID string, values map[string]*string) (McpConnectionDTO, error)` (nil keeps, `""` clears, a value seals)
  - Instance environment for Task 20: `McpInstanceEnv(ctx, user auth.Token, srv routing.McpServer) (env map[string]string, credVersion int, identityHash string, err error)`. It returns `OP_USER_ID`, `OP_USER_EMAIL`, `OP_USER_NAME`, `OP_USER_GROUPS` (comma-separated names) plus the opened credentials. A missing required field gives `ErrMcpCredentialsMissing` (`credentials_missing`). `identityHash = hex(sha256(email + "\n" + name + "\n" + strings.Join(sortedGroups, ",")))`.
  - HTTP: `GET /api/portal/me/mcp-connections`, `PUT /api/portal/me/mcp-connections/{server_id}` `{values: {name: string|null}}`

- [ ] **Step 1: Write the failing tests.**
  - `TestMigration149`: `workload_containers.workload_type text not null default 'generic'` and existing rows read `generic`; `mcp_servers.container_id` nullable with a unique index (nullable unique: one container, at most one MCP server), references `workload_containers(id)` on delete cascade; `mcp_user_credentials(user_id fk users cascade, server_id fk mcp_servers cascade, credential_values text, version integer, updated_at, primary key(user_id, server_id))`. The column is named `credential_values` because `values` is an SQL keyword (spec §16.6 says `values`).
  - `TestContainerMcpServerCreateRules`: the workload right on the container's server is needed, admin alone is not enough; an agent without `workload_mcp` → `mcp.agent_unsupported`; a generic container → `mcp.container_not_mcp`; `jwt` + `stdio` → `identity_transport_invalid`; `per_user` + pinned → `per_user_not_pinnable`; a duplicate env → `credentials_invalid`; workload module off → `workload.module_disabled`; a container already behind another MCP server → `mcp.container_in_use`.
  - `TestMcpContainerNotLinkable` (both RG link sides → `container.mcp_not_linkable`).
  - `TestMcpContainerIDImmutable` (PATCH with another `container_id` → `mcp.container_immutable`; DTO carries `container_id`).
  - `TestMcpServerListVisibility` (admin sees built-ins and container servers; a non-admin holding the workload right on a container's server sees only that container server in `ListMcpServers`/`GetMcpServer`; a user without the right sees none).
  - `TestDocumentCarriesMcpFields` (spec hash changes when `transport` changes).
  - `TestMyMcpConnections` (lists only granted `per_user` servers with fields; values write-only; `version` increments on change).
  - `TestMcpInstanceEnv` (the exact variable names; a missing required → `ErrMcpCredentialsMissing`).
- [ ] **Step 2: Run and see them fail**, including postgres.
- [ ] **Step 3: Implement.** Container-kind management authorises with `authorizeWorkloadServer(container.ServerID)`; built-ins keep the admin scope. `ListMcpServers`/`GetMcpServer` return built-ins to admins and container servers to holders of the workload right on the container's server (spec §3.2). Register every new sentinel in `gateway/error_map.go`.
- [ ] **Step 4: Run the gates incl. postgres, regeneration and archtest.**
- [ ] **Step 5: Write the docs and commit.** Run `git commit -m "feat(mcp): container-backed MCP servers and per-user credentials"`.

### Task 19: Per-server JWT: keys, JWKS, minting, rotation, public URL

Spec: §16.4. Migration **150**. ADR-171.

**Files:**
- Create: `BE/mcpjwt/mcpjwt.go`, `BE/mcpjwt/mcpjwt_test.go` (leaf, stdlib only)
- Modify: `BE/mcpconf/settings.go` (`PublicBaseURL`)
- Modify: `BE/store/migrate.go` (`{version: 150, name: "mcp_signing_keys", up: migration150Up}`), create `BE/store/migration150_mcp_signing_keys_test.go`, plus store methods in `routing/mcp_servers.go`, `store/sqlite_mcp_servers.go` and memory
- Create: `BE/portal/service_mcp_signing_keys.go` (+ test), `BE/gateway/mcp_jwt.go` (+ test; minter + cache + JWKS route + admin routes)
- Modify: `BE/portal/service_mcp_servers.go` (jwt create → `mcp.public_url_required`), `BE/portal/service_workload_document.go` (`OP_GATEWAY_*` env for `jwt` containers), `BE/cmd/gateway/prune.go` (daily rotation check), `gateway/deploy/nginx/locations.conf` + configmap + test (`location = /.well-known/jwks.json`), `BE/gateway/error_map.go` (`ErrMcpPublicURLRequired` → 409), `BE/archtest/arch_test.go`
- Docs: chapter §JWT, `docs/architecture/cross-cutting/security-auth-rbac.md` §13 (sealed signing key), config-env (`OP_AI_GATEWAY_PUBLIC_URL` now required for jwt servers and OAuth), ADR-171 "ES256 per-server JWTs with a published JWKS and env-injected keys"

**Interfaces:**
- Produces (`package mcpjwt`): `type Key struct { KID string; Private *ecdsa.PrivateKey }`; `func GenerateKey() (Key, error)`; `func MarshalPrivate(k Key) (string, error)` / `func ParsePrivate(kid, pem string) (Key, error)`; `type Claims struct { Iss, Aud, Sub, Email, Name string; Groups []string; Project, TokenID, ClientID string; Iat, Exp int64; Jti string }` (JSON names `iss aud sub email name groups project token_id client_id iat exp jti`, `omitempty` for user-only fields); `func Sign(k Key, c Claims) (string, error)`; `func JWKS(keys []*ecdsa.PublicKey, kids []string) ([]byte, error)`; `func Verify(token string, jwks []byte, iss, aud string, now time.Time) (Claims, error)`
- Produces (`package mcpconf`): `func PublicBaseURL(raw string) (string, bool)` returns the origin of `raw`, and false when it is empty, unparsable or equals `http://localhost:8080` (the existing "not configured" default, `gateway/connect_binaries.go:34`).
- Store: `routing.McpSigningKey{KID, PrivateKey /* enc: */, PublicJWK string; CreatedAt time.Time; RotatedAt *time.Time}`; `McpSigningKeys(ctx) ([]McpSigningKey, error)`, `InsertMcpSigningKey(ctx, k) error`, `MarkMcpSigningKeyRotated(ctx, kid string, at time.Time) error`, `DeleteMcpSigningKeysRotatedBefore(ctx, t time.Time) (int64, error)`
- Produces (`package portal`): `CurrentMcpSigningKey(ctx) (mcpjwt.Key, error)` (creates one when none exists), `RotateMcpSigningKey(ctx, p auth.Token) error` (admin; triggers `workloadDocumentChanged` for every server hosting a `jwt` container), `McpJWKS(ctx) ([]byte, error)` (active key + keys rotated less than 7 days ago), `RotateMcpSigningKeyIfDue(ctx, now time.Time) error` (age ≥ 90 days), `SetMcpPublicURL(raw string)`, `ErrMcpPublicURLRequired = errors.New("mcp.public_url_required")` (409)
- Produces (`package gateway`): `type mcpMinter struct` with the method below. Task 20 declares `mcpgw.TokenMinter` with exactly this signature and passes the minter in. `MintMcpJWT(ctx context.Context, p mcpgw.Principal, srv routing.McpServer) (string, error)`. It caches per `(p.Key(), p.Token.ID, p.OAuthClientID, srv.ID)` (every input that changes a claim except `iat/exp/jti`, spec §16.4) until 60 s before `exp`; `exp = iat + 300`. HTTP: `GET /.well-known/jwks.json` (public, unauthenticated, `Cache-Control: max-age=300`), `GET /api/portal/mcp-signing-keys`, `POST /api/portal/mcp-signing-keys/rotate` (admin)

- [ ] **Step 1: Write the failing tests**

```go
func TestSignVerifyRoundTrip(t *testing.T) // ES256 header alg/kid; Verify with wrong aud/iss/expired → error; JWKS has kty EC, crv P-256, use sig
func TestPublicBaseURL(t *testing.T) // "" / "http://localhost:8080" / "http://localhost:8080/portal" → false; "https://gw.example/portal" → "https://gw.example"
func TestMintClaims(t *testing.T) // iss = base; aud = base+"/mcp/<slug>"; sub = user id or "service:<id>"; email/name/groups only for users; project; token_id; client_id when OAuth; exp-iat == 300; jti unique
func TestMintCacheUntil60sBeforeExpiry(t *testing.T) // same token at t+200 s; new token at t+241 s
func TestMintCacheKeyedByTokenAndClient(t *testing.T) // two tokens of one user get different token_id claims; the same token via OAuth client X and client Y gets different client_id claims
func TestJWKSOverlapSevenDays(t *testing.T) // after rotation both kids for 7 days, then old gone
func TestRotationDueAt90Days(t *testing.T)
func TestJwtCreateNeedsPublicURL(t *testing.T) // default public URL → 409 mcp.public_url_required
func TestJwtContainerEnv(t *testing.T) // document env has OP_GATEWAY_ISSUER, OP_GATEWAY_AUDIENCE, OP_GATEWAY_JWKS_URL (= base+"/.well-known/jwks.json"), OP_GATEWAY_JWKS (JSON); rotation changes the spec hash
func TestSigningKeyStoredSealed(t *testing.T) // stored private_key starts "enc:" (disk store)
```

- [ ] **Step 2: Run and see them fail**, including postgres.
- [ ] **Step 3: Implement.** The JWT is the `base64url(header).base64url(claims).base64url(r||s)` form with 32-byte big-endian `r` and `s`. Archtest: `internal/mcpjwt` is a leaf; `internal/portal` → `internal/mcpjwt`; `internal/gateway` → `internal/mcpjwt`.
- [ ] **Step 4: Run the gates and the nginx test.**
- [ ] **Step 5: Write the docs and ADR-171, then commit.** Run `git commit -m "feat(mcp): ES256 per-server JWTs with a published JWKS"`.

### Task 20: `mcpgw` client side: router transports, per-user routing, list caching

Spec: §16.2, §16.3 (gateway side), §16.6 (refusals), §16.7.

**Files:**
- Create: `BE/mcpgw/remote.go`, `remote_http.go`, `remote_stdio.go`, `remote_cache.go`, `instance.go`, plus `remote_test.go`, `remote_stdio_test.go`, `instance_test.go`
- Create: `BE/gateway/mcp_router_access.go` (+ test)
- Modify: `BE/mcpgw/gateway.go` (`Options.Remote`), `BE/mcpgw/handler.go` (container servers in `tools/list` and `tools/call`), `BE/archtest/arch_test.go` (`internal/mcpgw` → `internal/mcpconf`)
- Docs: chapter §container servers (reaching the container, failure behaviour, list cache)

**Interfaces:**
- Consumes: `mcpconf.ContainerSettings` (Task 18), `portal.McpInstanceEnv` (Task 18), `mcpMinter` (Task 19), the router contract (Tasks 16 and 17).
- Produces (`package mcpgw`):
  - `type RouterTarget struct { BaseURL string /* https://<agent>:<port>/c/<container id> */; Token string; Client *http.Client }`
  - `type RouterAccess interface { Route(ctx context.Context, containerID string) (RouterTarget, error) }`
  - `type TokenMinter interface { MintMcpJWT(ctx context.Context, p Principal, srv routing.McpServer) (string, error) }`
  - `type InstanceEnv interface { McpInstanceEnv(ctx context.Context, user auth.Token, srv routing.McpServer) (map[string]string, int, string, error) }`
  - `type RemoteOptions struct { Router RouterAccess; Minter TokenMinter; Env InstanceEnv; ListTTL time.Duration /* 10 min */; ColdListEvery time.Duration /* 10 min */; SessionIdle time.Duration /* 5 min */ }`; `Options.Remote *RemoteOptions`
  - `func InstanceKey(containerID, userID string, credVersion int, identityHash string) string` = `hex(sha256(containerID + "|" + userID + "|" + strconv.Itoa(credVersion) + "|" + identityHash))[:24]`
  - Headers: `mcpAuthHeader = "X-OP-MCP-Authorization"`, `instanceEnvHeader = "X-OP-Instance-Env"`
- Produces (`package gateway`): `type mcpRouterAccess struct{ s *Server }`. It resolves container → server → router address + `workloadRouterToken`, using `containerRouterClient()` (`container_proxy.go` L96) for TLS.

- [ ] **Step 1: Write the failing tests**

```go
func TestRemoteHTTPSendsRouterTokenAndJWT(t *testing.T) // stub router: Authorization "Bearer <router token>", X-OP-MCP-Authorization "Bearer <jwt>" only for identity jwt; never the client's bearer (anti-goal) — assert the client token string absent from all headers
func TestPerUserRetryOnceOnEnvRequired(t *testing.T) // Review Focus 3: 409 instance_env_required → one retry with base64 JSON env; second 409 → tool error container_unavailable: instance_env_required; path /c/<id>/u/<key>/mcp
func TestInstanceKey(t *testing.T) // fixed vector; credVersion or identity change → different key
func TestServicePrincipalRefusedOnPerUser(t *testing.T) // outcome refused, tool error "refused"
func TestCredentialsMissingToolError(t *testing.T) // text names the portal page "My MCP connections"
func TestStdioRelayTransportSession(t *testing.T) // fake upgraded conn: SDK client initializes once, two concurrent tools/call multiplexed by id; conn break → session reopened on next call
func TestListCacheKeepsLastKnownTools(t *testing.T) // first list ok → cached; router 503 → list still shows tools for 10 min; never-reached server contributes none; on_demand cold list attempted at most once per 10 min
func TestPerUserTemplateInstanceList(t *testing.T) // first user's call lists tools; second user sees the cached list without a call
func TestContainerUnavailableReasons(t *testing.T) // router {code:"container.unavailable",reason:"start_timeout"} → tool error "container_unavailable: start_timeout"
func TestRemoteToolNamesOutsideCharsetSkipped(t *testing.T) // remote tool "bad name" left out + log mcp.tool_name_too_long|invalid
func TestEnableTriggersOneList(t *testing.T) // NotifyChanged for an enabled container server → one tools/list attempt
```

- [ ] **Step 2: Run and see them fail.** Run `go test ./internal/mcpgw/ -run 'Remote|PerUser|Instance|Stdio|ListCache|Container'`.
- [ ] **Step 3: Implement.** The HTTP transport is the SDK's Streamable HTTP client with `HTTPClient` whose `RoundTripper` adds the headers. The stdio transport is a custom SDK `Transport` whose `Connect` dials `GET <base>[/u/<key>]/stdio` with `Connection: Upgrade`, `Upgrade: op-mcp-stdio`, expects 101, and frames newline-delimited JSON-RPC. The client side advertises no sampling or elicitation capabilities. Keep one long-lived session per stdio instance and a pool keyed by instance key for http.
- [ ] **Step 4: Run the tests, archtest (the confinement subtest still green, since all SDK use stays in `internal/mcpgw`) and the gates.**
- [ ] **Step 5: Write the docs and commit.** Run `git commit -m "feat(mcp): reach container MCP servers through the workload router"`.

### Task 21: Aggregating prompts, resources and completions

Spec: §16.5, §4.3 (capabilities).

**Files:**
- Create: `BE/mcpgw/aggregate_prompts.go`, `aggregate_resources.go`, `aggregate_test.go`
- Modify: `BE/mcpgw/handler.go` (register prompts/resources per request; capabilities), `BE/mcpgw/remote.go` (list/get/read/complete passthrough)
- Docs: chapter §prompts and resources

**Interfaces:**
- Produces: `func PrefixResourceURI(slug, uri string) string` = `"mcp+gw://" + slug + "/" + url.PathEscape(uri)`; `func SplitResourceURI(u string) (slug, uri string, ok bool)`. Prompts are named `PrefixName(slug, prompt)`.

- [ ] **Step 1: Write the failing tests.** `TestPromptsAggregated` (`/mcp` lists `slug_prompt` sorted; `prompts/get slug_prompt` reaches the server with the bare name; `/mcp/slug` is unprefixed). `TestResourcesURIRewrite` (`file:///a b` ↔ `mcp+gw://slug/file:%2F%2F%2Fa%20b` (`url.PathEscape` leaves `:` unescaped); `resources/read` maps back; single-server URIs unchanged; templates rewritten the same way). `TestCompletionRoutesByPrefixedRef`. `TestNoSubscribeCapability` (`resources.subscribe` false/absent). `TestCapabilitiesAdvertiseOnlyWhenPresent` (built-ins only → no prompts/resources capability; with a container server that has prompts → `prompts` present).
- [ ] **Step 2: Run and see them fail.**
- [ ] **Step 3: Implement.**
- [ ] **Step 4: Run the tests and gates.**
- [ ] **Step 5: Write the docs and commit.** Run `git commit -m "feat(mcp): aggregate prompts, resources and completions"`.

### Task 22: Portal frontend for step 2

Spec: §16.1, §16.4 (hint, rotate), §16.6.

**Files:**
- Modify: `FE/api/workloadContainers.ts` (`workload_type`), `FE/components/WorkloadContainerEditor.tsx` (workload type select; port optional for `mcp`), `FE/api/mcpServers.ts` (container settings, signing keys, connections), `FE/components/McpServerEditor.tsx` (container kind form: container picker filtered to `workload_type === 'mcp'`, transport, `mcp_path`, identity, credential fields editor (≤ 10), `max_instances`, approval), `FE/components/McpServersView.tsx` (signing key panel: kids, created, "Rotate now"; the public-URL hint on `mcp.public_url_required`)
- Create: `FE/components/McpConnectionsView.tsx` (+ test), with view `'mcpConnections'` (`href: '/mcp-connections'`, gate `ctx.mcpEnabled`)
- Modify: `FE/components/shared/types.ts`, `views.tsx`, `NavSidebar.tsx`, `FE/i18n.ts`, `FE/components/shared/format.ts`, the related tests

**Interfaces:**
- Consumes: the HTTP API of Tasks 18 and 19.
- TS `McpServer` (Task 11) gains `container_id?: string` (sent on create, read-only afterwards). The `mcpServers` view gate widens to `ctx.mcpEnabled && (ctx.isAdmin || ctx.hasWorkloadRight)` in `views.tsx` (add `hasWorkloadRight` to `ViewGateCtx` if absent), so workload-right holders reach their container servers; built-in forms stay admin-only.
- Produces (TS): `type McpConnection = { server_id: string; slug: string; name: string; fields: { name: string; label: string; required: boolean; set: boolean }[] }`; `myMcpConnections()`, `setMyMcpCredentials(serverId: string, values: Record<string, string | null>)`, `mcpSigningKeys()`, `rotateMcpSigningKey()`

- [ ] **Step 1: Write the failing tests.**
  - The editor hides `identity: jwt` when transport is `stdio`.
  - The per_user + pinned combination shows the mapped error.
  - The connections view never shows values, sends `null` for unchanged and `''` for clear, and shows required-missing state.
  - The rotate button calls the API after confirm.
  - A non-admin with the workload right sees the `mcpServers` view with container servers only; a user with neither does not.
  - The editor shows the container picker read-only after create and sends `container_id` only on create.
  - Error labels for `container.mcp_not_linkable`, `mcp.agent_unsupported`, `mcp.container_not_mcp`, `mcp.identity_transport_invalid`, `mcp.per_user_not_pinnable`, `mcp.credentials_invalid`, `mcp.public_url_required`, `mcp.container_in_use`, `mcp.container_immutable`.
  - i18n parity.
- [ ] **Step 2: Run and see them fail.**
- [ ] **Step 3: Implement.**
- [ ] **Step 4: Run the frontend gates.**
- [ ] **Step 5: Commit.** Run `git commit -m "feat(mcp): portal pages for container MCP servers and user connections"`.

---

## Phase D — Step 3: tool calling in the portal chat (spec §17)

### Task 23: Model DTO `tools`

Spec: §17.1 (tool support).

**Files:**
- Modify: `BE/portal/service.go` (`ModelDTO` L1707: `Tools bool `json:"tools"``), `BE/portal/service_model_offering.go` (new fold next to `capabilityFlagsByName` L511), `FE/api/models.ts`
- Test: `BE/portal/service_model_offering_test.go`

**Interfaces:**
- Produces: `func toolsFlagsByName(views []mappingView, capsByMapping map[string][]routing.CapabilityRow) map[string]bool`. It is false only when every known mapping of the name has a `routing.CapabilityTools` row with verdict no. Unknown, missing or mixed → true.

- [ ] **Step 1: Write the failing test.** `TestModelToolsFlag`: all mappings no → false; one yes + one no → true; one no + one unknown → true; a vendor model without rows → true; a group follows its members by the same rule.
- [ ] **Step 2: Run and see it fail.**
- [ ] **Step 3: Implement** and add `tools: boolean` to the TS model type.
- [ ] **Step 4: Run the gates and commit.** Run `git commit -m "feat(chat): report model tool support in the model list"`.

### Task 24: Chat document format for tool calls

Spec: §17.2 (document format, storage and replay, tool results to the model).

**Files:**
- Modify: `BE/portal/service_chats.go` (`ChatAPIMessage` L381, `buildAPIHistory` L910, `AssistantTurn` L1087, `writeAssistant` L1172), `BE/portal/service_chats_blobs.go` (image parts of tool results → chat blobs)
- Create: `BE/portal/service_chats_tools.go`, `BE/portal/service_chats_tools_test.go`
- Modify: `FE/components/chat/chatDoc.ts` (+ `chatDoc.test.ts`)
- Docs: chapter §chat tool calling (document format)

**Interfaces:**
- Produces (`package portal`):
  - `ChatAPIMessage` gains `ToolCalls []ChatAPIToolCall `json:"tool_calls,omitempty"`` and `ToolCallID string `json:"tool_call_id,omitempty"``; `type ChatAPIToolCall struct { ID string `json:"id"`; Type string `json:"type"` /* "function" */; Function ChatAPIToolFunction `json:"function"` }`; `type ChatAPIToolFunction struct { Name string `json:"name"`; Arguments string `json:"arguments"` }`
  - Stored shapes: `type StoredToolCall struct { ID string `json:"id"`; ServerSlug string `json:"server_slug"`; Tool string `json:"tool"`; Arguments json.RawMessage `json:"arguments"` }`; `type StoredToolResult struct { ToolCallID string `json:"tool_call_id"`; Content json.RawMessage `json:"content"`; Outcome string `json:"outcome"` }`
  - `AssistantTurn` gains `ToolCalls []StoredToolCall`, `ToolResults []StoredToolResult`, `PendingApproval []string`
  - Consts: `ToolResultLiveMaxChars = 100_000`, `ToolResultStoredMaxChars = 20_000`, `ToolResultCompactedChars = 2_000`, `ToolResultCompactAt = 0.8` (of `MaxChatContentBytes`); the cut marker is `"\n[truncated: %d characters omitted]"`
  - `func CutToolText(s string, max int) string`; `func compactOldToolResults(messages []json.RawMessage, budget int) []json.RawMessage` (oldest first, down to 2 000 characters each until under 80 %)
  - `func ToolResultForModel(res StoredToolResult, modelHasVision bool) json.RawMessage`: text as text; images as `image_url` parts, or the text `[image omitted: model has no image input]`; textual embedded resources as text
- Produces (TS, `chatDoc.ts`): `ChatUiMessage.role: 'user' | 'assistant' | 'tool'`; `toolCalls?: { id: string; serverSlug: string; tool: string; arguments: unknown }[]`; `pendingApproval?: string[]`; `toolCallId?: string`; `outcome?: string`; `ChatMessageStatus` += `'awaiting_approval'`

- [ ] **Step 1: Write the failing tests**

```go
func TestWriteAssistantWritesToolMessages(t *testing.T) // doc after write: assistant{tool_calls:[…], pending_approval:[…]} followed by one {role:"tool",tool_call_id,content,outcome} per result, order preserved
func TestBuildAPIHistoryReplaysToolCalls(t *testing.T) // assistant → tool_calls with function.name "<server_slug>_<tool>", arguments as JSON string; tool → role "tool" + tool_call_id; the marshalled JSON has the keys `name` and `arguments` (not `Name`/`Arguments`)
func TestStoredResultCut(t *testing.T) // 30 000-char text stored as 20 000 + marker "[truncated: 10000 characters omitted]"
func TestCompactionKeepsAnswer(t *testing.T) // doc near 80 % of MaxChatContentBytes → oldest results cut to 2 000 first; write never fails with portal.chat_too_large because of tool results
func TestToolImagesStoredAsBlobs(t *testing.T) // image content in a result → chat blob ref, not inline base64
func TestToolResultForModel(t *testing.T) // non-vision model → "[image omitted: model has no image input]"
```

Frontend test: `chatDoc` round-trips `tool` messages and `pendingApproval`. The helpers `firstUser`, the title derivation and the "last assistant is empty" check ignore `tool` messages.

- [ ] **Step 2: Run and see them fail.**
- [ ] **Step 3: Implement.** Existing documents without these fields stay byte-identical on write.
- [ ] **Step 4: Run the Go and frontend gates.**
- [ ] **Step 5: Write the docs and commit.** Run `git commit -m "feat(chat): store tool calls and tool results in the chat document"`.

### Task 25: Chat run tool loop and approvals

Spec: §17.1, §17.2 (loop, limits), §17.3, §17.4 (run events). Migration **151**. ADR-172.

**Files:**
- Modify: `BE/store/migrate.go` (`{version: 151, name: "chat_pending_approval", up: migration151Up}`), create `BE/store/migration151_chat_pending_approval_test.go`, modify `store/sqlite_chats.go` and `memory_chats.go`, `schema_column_coverage_test.go`
- Modify: `BE/portal/service_chats.go` (`ChatRunSettings` L386: `McpServerIDs []string `json:"mcp_server_ids,omitempty"``, `ToolsAlwaysAllow bool `json:"tools_always_allow,omitempty"``; `ChatSummaryDTO.PendingApproval bool `json:"pending_approval"``; `PrepareChatRun` denies pending calls on a new user message)
- Create: `BE/gateway/chat_runs_tools.go`, `BE/gateway/chat_runs_tools_test.go`, `BE/gateway/chat_approval_endpoints.go` (+ test)
- Modify: `BE/gateway/chat_runs.go` (`PrepareRunResult` L841 gains `Tools []mcpgw.NamedTool`; `executeRun` L910 dispatches to `executeToolRun` when tools are present; `parseChatSSELine` L62 accumulates `delta.tool_calls`; the run status `awaiting_approval` persists as message status `awaiting_approval`, next to L1357), `BE/gateway/chat_run_endpoints.go`, `BE/gateway/portal_chat_endpoints.go` (routes `POST /api/portal/chats/{id}/approvals` and `GET /api/portal/chats/{id}/mcp-servers`), `BE/gateway/error_map.go` (`chat.no_pending_approval` → 409)
- Docs: chapter §chat tool calling (loop, limits, approval), api-surface, openapi, ADR-172 "Chat tool approval is set per server with a per-chat override; waiting is not a run"

**Interfaces:**
- Consumes: `mcpgw.ListTools/CallTool` (Task 5), stored shapes (Task 24), `ModelDTO.Tools`/`Vision` (Task 23), `AuthorizeRunAsToken`.
- Produces (`package gateway`):
  - consts `chatMaxToolRounds = 20`, `chatMaxToolCalls = 50`, `runStatusAwaitingApproval = "awaiting_approval"`
  - `func (s *Server) chatPrincipal(ctx context.Context, owner auth.Token, settings portal.ChatRunSettings) (mcpgw.Principal, error)`: the run-as token → `Principal{Token: runAs}`; otherwise `Principal{Token: owner, FullGrant: true}`
  - `func (s *Server) executeToolRun(ctx context.Context, owner auth.Token, run *ChatRun, prep PrepareRunResult)`
  - `func needsApproval(t mcpgw.NamedTool, alwaysAllow bool) bool` (`t.Approval == "required" && !alwaysAllow`)
  - Run events on the existing run stream: `{"type":"tool_call","call":{id,server_slug,tool,arguments}}` and `{"type":"tool_result","call_id","outcome","content"}` (content cut to 2 000 characters for the event)
  - HTTP: `POST /api/portal/chats/{id}/approvals` body `{decisions:[{call_id, allow}], always_allow_chat?: bool}` → `201 {run_id}`. Errors: `409 chat.no_pending_approval`, `409 portal.chat_run_active`, `429` per-user cap (existing rows).
  - `GET /api/portal/chats/{id}/mcp-servers` → `[]McpServerRefDTO` via `portal.ChatMcpServers(ctx, owner, chatID)`: the run-as token's effective set (`McpEffectiveServers(runAs, false)`) when the chat has a run-as token, otherwise the owner's full grant (spec §17.1). The chat picker uses it.
  - Selection rule: an empty or absent `McpServerIDs` means no tools (spec §17.1 default). `executeToolRun` returns to a plain run without calling `ListTools`; a non-empty selection is passed as an explicit id list, never nil.
  - Sentinel `portal.ErrChatNoPendingApproval = errors.New("chat.no_pending_approval")`. Tool error text for a denied call: `denied_by_user`.

- [ ] **Step 1: Write the failing tests**

```go
func TestChatToolLoopRunsInProcess(t *testing.T) // stub model asks ws_web_search then answers; mcpgw called in-process (no HTTP); call record endpoint "chat"; each round checkpointed to the doc; one usage row per round
func TestChatToolLimits(t *testing.T) // model always calls tools → stops after 20 rounds or 50 calls, final round without tools
func TestChatEffectiveSet(t *testing.T) // mcp_server_ids [a,b], user granted only a → only a's tools sent; run-as token with mcp_access none → no tools
func TestChatEmptySelectionMeansNoTools(t *testing.T) // settings without mcp_server_ids (nil after JSON round-trip) → plain run, no tools in the upstream request, ListTools not called with nil; explicit [a] → only a
func TestChatMcpServersFollowsRunAsToken(t *testing.T) // chat with run-as token (mcp_access selected [ws]) → [ws]; run-as mcp_access none → []; no run-as token → full grant
func TestChatApprovalEndsRun(t *testing.T) // round with auto call + required call: auto executed, doc has pending_approval [required id], run status awaiting_approval, run slot released (per-user count back), chats.pending_approval = 1
func TestChatApprovalContinuation(t *testing.T) // POST approvals allow → continuation run executes call, loop continues; deny → tool result denied_by_user; always_allow_chat true → settings.tools_always_allow persisted
func TestNewMessageDeniesPending(t *testing.T) // new user turn → pending ids stored as denied_by_user before the new turn
func TestApprovalRaces(t *testing.T) // Review Focus 5: two concurrent POSTs → one 201, one 409 chat.no_pending_approval; chat deleted mid-round → run ends, no doc written back
func TestMigration151(t *testing.T) // chats.pending_approval integer not null default 0
```

- [ ] **Step 2: Run and see them fail.**
- [ ] **Step 3: Implement.** Tools go to `/v1/chat/completions` as `tools: [{type:"function", function:{name: NamedTool.Name, description, parameters: InputSchema}}]`. Live results use `CutToolText(…, ToolResultLiveMaxChars)`. Nothing resumes after a restart: an interrupted pending turn shows as interrupted, as today.
- [ ] **Step 4: Run the gates incl. postgres and the full chat suites.**
- [ ] **Step 5: Write the docs and ADR-172, then commit.** Run `git commit -m "feat(chat): backend tool loop with per-server approval"`.

### Task 26: Chat frontend for tools

Spec: §17.1 (picker, default), §17.3 (badge, notification), §17.4.

**Files:**
- Modify: `FE/components/Chat.tsx` (toolbar picker, always-allow toggle), `FE/components/ChatMessage.tsx` (collapsible tool blocks, images inline, approval controls), `FE/components/chat/ChatSidebar.tsx` (badge from `pending_approval`), `FE/components/chat/useChatRuns.ts` (tool events; the `awaiting_approval` end), `FE/api/chat.ts` (`ChatRunStatus` += `'awaiting_approval'`, `postApprovals`, `chatMcpServers(chatId)`), `FE/components/chat/chatDoc.ts` (settings `mcp_server_ids`, `tools_always_allow`), `FE/i18n.ts`, `format.ts`, and the related tests
- New chats seed `mcp_server_ids` from the UI preference `mcp_default_server_ids` (existing `SetUserPreference` API). A "set as default" action in the picker writes it.

**Interfaces:**
- Consumes: `myMcpServers()` (Task 11; for a chat not yet saved), `chatMcpServers(chatId)` (Task 25), run events and approvals (Task 25), `ModelDTO.tools` (Task 23).

- [ ] **Step 1: Write the failing tests.**
  - The picker lists the servers returned by `chatMcpServers(chatId)` (the run-as token's effective set when one is set, else the full grant), is disabled with the hint for a `tools: false` model, and silently drops ungranted ids.
  - Tool blocks render server, tool and arguments, and the result is collapsed by default.
  - `awaiting_approval` shows Allow/Deny per call plus "always allow in this chat", and posts the decisions.
  - The sidebar badge shows for `pending_approval: true`.
  - A toast notification appears when a run ends `awaiting_approval` while the page is open.
  - Reloading a document with `pendingApproval` shows the controls.
  - New chats take the default selection from the preference.
  - The label for `chat.no_pending_approval`; i18n parity.
- [ ] **Step 2: Run and see them fail.**
- [ ] **Step 3: Implement.**
- [ ] **Step 4: Run the frontend gates.**
- [ ] **Step 5: Commit.** Run `git commit -m "feat(chat): tool picker, tool blocks and approvals in the portal chat"`.

---

## Phase E — Step 4: OAuth browser login (spec §18)

### Task 27: OAuth tables, metadata, DCR and CIMD

Spec: §18.1, §18.2, §18.5 (tables). Migration **152**.

**Files:**
- Modify: `BE/store/migrate.go` (`{version: 152, name: "mcp_oauth", up: migration152Up}`), create `BE/store/migration152_mcp_oauth_test.go`, `BE/routing/oauth.go` (types + `OAuthStore`, embedded in `Store`), `BE/store/sqlite_oauth.go`, `BE/routing/memory_store_oauth.go`, `schema_column_coverage_test.go`
- Create: `BE/portal/service_oauth_clients.go` (+ test), `BE/gateway/oauth_metadata_endpoints.go` (+ test)
- Modify: `BE/gateway/server.go` (routes), `BE/gateway/error_map.go` (`ErrOAuthRateLimited` → 429), nginx `locations.conf` + configmap + test (`location /.well-known/oauth-`, `location /oauth/`), `BE/archtest/arch_test.go` (`internal/portal` → `internal/safefetch`), `BE/cmd/gateway/prune.go` (daily `PruneOAuthClients(now-30d)` sweeps DCR clients unused for 30 days)
- Docs: data-model (migration 152), chapter §OAuth (metadata, clients), security chapter §16 renamed "OAuth authorization server (MCP only)"

**Interfaces:**
- Produces (`package routing`): `OAuthClient{ID, ClientID, Kind /* "dcr"|"cimd" */, ClientName string; RedirectURIs []string; CreatedAt, LastUsedAt, FetchedAt time.Time}`, `OAuthGrant{ID, UserID, ParentTokenID, ClientID, ClientName, Resource string; CreatedAt, LastUsedAt time.Time}`, `OAuthCode{CodeHash, UserID, ParentTokenID, ClientID, ClientName, RedirectURI, Resource, CodeChallenge string; ExpiresAt time.Time; Used bool}`, `OAuthToken{TokenHash, Kind /* "access"|"refresh" */, GrantID, FamilyID, ClientID, Resource string; ExpiresAt time.Time; RotatedAt *time.Time; Revoked bool}`, and `OAuthStore` CRUD covering these (Task 28 relies on: `CreateOAuthGrant`, `OAuthGrant(id)`, `OAuthGrantsByUser`, `OAuthGrantsByParentToken`, `DeleteOAuthGrant`, `InsertOAuthCode`, `ConsumeOAuthCode(hash) (OAuthCode, error)` (atomic single use), `InsertOAuthToken`, `OAuthTokenByHash`, `RotateOAuthToken(hash, at)`, `RevokeOAuthFamily(familyID)`, `PruneOAuth(now) (int64, error)`, `PruneOAuthClients(ctx, unusedBefore time.Time) (int64, error)`, `TouchOAuthClient(ctx, clientID string, at time.Time) error`, `TouchOAuthGrant(ctx, id string, at time.Time) error`). FKs: grants → users and api_tokens on delete cascade; codes/tokens → grants on delete cascade.
- Produces (`package portal`): `RegisterOAuthClient(ctx, req OAuthRegisterRequest, ip string) (OAuthClientDTO, error)` (20 per hour per IP → `ErrOAuthRateLimited`); `ResolveOAuthClient(ctx, clientID string) (routing.OAuthClient, error)`. An https `client_id` is fetched through `safefetch` (`Options{Timeout: 5 * time.Second, MaxBytes: 64 << 10}`: an oversize document is refused with `ErrTooLarge`, spec §18.2), cached for 1 h, with a test seam `SetOAuthFetchOptions(func(safefetch.Options) safefetch.Options)` (nil in production; tests pass `safefetchtest.LoopbackOptions` with `RootCAs`), and validated: `client_id` equals the URL, `redirect_uris` are present, `client_name` is used for display. `func RedirectURIAllowed(registered []string, presented string) bool`. `func ValidRedirectURI(u string) bool` accepts https, loopback `http://127.0.0.1:*`, `http://[::1]:*` and `http://localhost:*` (port ignored when matching), and private-use schemes with a reverse-domain form or the known schemes `vscode`, `cursor`. Everything else must match exactly.
- HTTP: `GET /.well-known/oauth-protected-resource`, `GET /.well-known/oauth-protected-resource/mcp/{slug}` (404 for an unknown slug), `GET /.well-known/oauth-authorization-server`, `POST /oauth/register`. All of them answer `409 mcp.public_url_required` without a public base URL.

- [ ] **Step 1: Write the failing tests**

```go
func TestProtectedResourceMetadata(t *testing.T) // {resource: base+"/mcp", authorization_servers:[base], scopes_supported:["mcp"], bearer_methods_supported:["header"]}; per-slug resource base+"/mcp/<slug>"
func TestAuthorizationServerMetadata(t *testing.T) // exact fields of spec §18.1 incl. code_challenge_methods_supported ["S256"], token_endpoint_auth_methods_supported ["none"], client_id_metadata_document_supported true, authorization_response_iss_parameter_supported true
func TestDCR(t *testing.T) // public client, token_endpoint_auth_method none; invalid redirect → invalid_redirect_uri; 21st from one IP within an hour → 429
func TestCIMD(t *testing.T) // valid doc accepted and cached 1 h (second resolve no fetch); client_id mismatch → invalid_client; private address → refused via safefetch; >64 KiB → refused with ErrTooLarge (not truncated); 5 s timeout; the positive cases run against a loopback TLS server through safefetchtest.LoopbackOptions with its RootCAs
func TestRedirectURIMatching(t *testing.T) // registered http://127.0.0.1:1234/cb matches http://127.0.0.1:5555/cb; does NOT match http://localhost:5555/cb or http://127.0.0.1:5555/other; http://[::1]:1/cb matches http://[::1]:9/cb; https exact only; vscode://x/cb exact; http://example.com/cb refused at registration
func TestMigration152(t *testing.T) // four tables, cascades from users and api_tokens
func TestPublicURLRequiredForOAuth(t *testing.T)
```

`TestRedirectURIMatching` pins this decision: the port is ignored, but the host literal must be the same (`127.0.0.1`, `[::1]` or `localhost`), because RFC 8252 matches the host exactly.

- [ ] **Step 2: Run and see them fail**, including postgres.
- [ ] **Step 3: Implement.**
- [ ] **Step 4: Run the gates and the nginx test.**
- [ ] **Step 5: Write the docs and commit.** Run `git commit -m "feat(mcp): OAuth metadata, client registration and client metadata documents"`.

### Task 28: Authorization, consent, tokens, refresh, revoke and resolution on `/mcp`

Spec: §18.1 (401), §18.3, §18.4, §18.5 (portal data). ADR-173.

**Files:**
- Create: `BE/portal/service_oauth.go` (+ test), `BE/gateway/oauth_endpoints.go` (+ test), `BE/gateway/portal_oauth_endpoints.go` (+ test)
- Modify: `BE/gateway/mcp_endpoints.go` and `BE/gateway/mcp_endpoints_test.go` (resolve OAuth tokens on `/mcp*` only; the 401 header; update `TestMCPBearerOnly`), `BE/mcpgw/record.go` (`OAuthClientID` into the call record), `BE/gateway/mcp_jwt.go` (`client_id` claim), the service method behind `GET /api/admin/users` and `handleAdminUsers` (`gateway/server.go:1977`) for `oauth_grant_count` in the admin user DTO, `BE/cmd/gateway/prune.go` (hourly `PruneOAuth`), `BE/config/config.go` and `BE/cmd/gateway/main.go` (TTL env knobs)
- Docs: chapter §OAuth (authorization, tokens, locking), security chapter §16, api-surface, openapi, glossary (OAuth grant, parent token), `reference/config-env.md` (`OP_AI_GATEWAY_OAUTH_ACCESS_TTL`, `OP_AI_GATEWAY_OAUTH_REFRESH_TTL`), ADR-173 "OAuth grants inherit live from a parent API token and are valid only on /mcp*"

**Interfaces:**
- Produces (`package portal`):
  - `BeginOAuthAuthorization(ctx, q OAuthAuthorizeQuery) (requestID string, err error)`. It validates the client, `redirect_uri`, `response_type=code`, `code_challenge_method=S256`, `scope=mcp`, `state` and `resource` ∈ {`<base>/mcp`, `<base>/mcp/<slug>` of an existing server}. A bad resource redirects with `invalid_target`. The pending request is held in an in-memory TTL map for 10 min.
  - `OAuthConsentRequest(ctx, user auth.Token, requestID string) (OAuthConsentDTO, error)`. The DTO carries client name, redirect host, resource, and the parent-token candidates: the user's own active user tokens with `gateway:use` and `mcp_access ≠ none`.
  - `DecideOAuthConsent(ctx, user auth.Token, requestID string, allow bool, parentTokenID string) (redirectURL string, err error)`. Allow redirects with `code`, `state` and `iss`; the code is single-use with a 60 s TTL. Deny redirects with `error=access_denied`, `state` and `iss`.
  - `ExchangeOAuthCode(ctx, req OAuthTokenRequest) (OAuthTokenResponse, error)` and `RefreshOAuthToken(ctx, req OAuthTokenRequest) (OAuthTokenResponse, error)`. The access token lasts 1 h, the refresh token 30 days (sliding) and is rotated on every use. Reusing a rotated refresh token calls `RevokeOAuthFamily` and deletes the grant.
  - `RevokeOAuthToken(ctx, token, hint string) error` (RFC 7009; always 200)
  - `ResolveOAuthAccessToken(ctx, raw, requestResource string) (auth.Token, OAuthContext, error)`. The parent token is read live; a disabled or expired parent → `auth.ErrBearerRefused`. A `/mcp/<slug>` token is valid only there; a `/mcp` token is valid on both. `type OAuthContext struct { ClientID, GrantID string }`.
  - `MyOAuthGrants(ctx, user) ([]OAuthGrantDTO, error)`, `DeleteMyOAuthGrant(ctx, user, id) error`, `TokenOAuthGrants(ctx, p, tokenID) ([]OAuthGrantDTO, error)`
  - Token formats: `"opmcp_at_" + 43 base64url chars` and `"opmcp_rt_" + 43`, stored as SHA-256 hashes. The lifetimes are configurable through the env knobs `OP_AI_GATEWAY_OAUTH_ACCESS_TTL` (Go duration, default 1h, bounds 30s..24h) and `OP_AI_GATEWAY_OAUTH_REFRESH_TTL` (default 720h, bounds 1h..2160h), out-of-range values are rejected at startup; they feed the deps fields `OAuthAccessTTL`/`OAuthRefreshTTL`. Last-used (spec §18.5): code exchange, refresh and `/mcp` use call `TouchOAuthGrant`/`TouchOAuthClient`, throttled to once per grant per 10 min.
- HTTP: `GET /oauth/authorize` (no session → 302 to the portal login with return, then to `/portal/oauth/consent?request=<id>`), `POST /oauth/token` (form-encoded; OAuth error JSON `{error, error_description}`), `POST /oauth/revoke`, `GET /api/portal/oauth/requests/{id}`, `POST /api/portal/oauth/requests/{id}/decision` (session + CSRF header `X-OP-CSRF`), `GET /api/portal/me/oauth-grants`, `DELETE /api/portal/me/oauth-grants/{id}`, `GET /api/portal/tokens/{id}/oauth-grants`
- `/mcp` 401 now carries `WWW-Authenticate: Bearer resource_metadata="<base>/.well-known/oauth-protected-resource[/mcp/<slug>]", scope="mcp"` when a public base URL is configured. Without one it keeps the Task 6 `Bearer realm="op-ai-gateway"` form, because the OAuth endpoints answer 409 then (spec §16.4) and a `resource_metadata` URL would point at nothing.

- [ ] **Step 1: Write the failing tests**

```go
func TestAuthorizeValidation(t *testing.T) // plain/no PKCE → invalid_request; scope "openid" → invalid_scope; resource elsewhere → redirect error=invalid_target; unknown redirect_uri → 400 page, no redirect
func TestConsentFlow(t *testing.T) // candidates exclude tokens with mcp_access none, service tokens, other users' tokens; allow → redirect has code,state,iss; deny → access_denied; CSRF header missing → 403
func TestPKCEAndCodeRules(t *testing.T) // wrong verifier → invalid_grant; code reuse → invalid_grant; >60 s → invalid_grant; different redirect_uri/client_id/resource → invalid_grant
func TestRefreshRotationAndReuseDetection(t *testing.T) // refresh rotates; reusing old refresh → invalid_grant AND all tokens of the grant fail AND grant deleted
func TestParentTokenLocking(t *testing.T) // parent disabled → /mcp 401; parent re-enabled → works; parent deleted → grant gone
func TestOAuthTokenOnlyOnMcp(t *testing.T) // access token on /v1/chat/completions, /v1/responses, /v1/messages, /api/portal/me → 401; on /mcp → ok
func TestResourceBinding(t *testing.T) // token for /mcp/ws works on /mcp/ws, 401 on /mcp and /mcp/img; token for /mcp works on /mcp and /mcp/ws
func TestOAuthInheritsParentSettings(t *testing.T) // parent mcp_access selected [ws] → OAuth tools/list shows only ws; call record oauth_client_id set; JWT client_id claim set (Task 19 minter)
func TestMcp401CarriesResourceMetadata(t *testing.T) // with a public base URL; updates TestMCPBearerOnly accordingly
func TestMcp401KeepsRealmWithoutPublicURL(t *testing.T) // default public URL → the Task 6 realm form, no resource_metadata
func TestOAuthLastUsedTouched(t *testing.T) // exchange, refresh and an /mcp call set grant and client last_used_at; a second call within 10 min does not write again
func TestOAuthTTLEnvBounds(t *testing.T) // OP_AI_GATEWAY_OAUTH_ACCESS_TTL=60s accepted; 10s and 48h rejected at config load; defaults 1h / 720h
func TestRevoke(t *testing.T) // revoke access → 401; unknown token → 200
```

- [ ] **Step 2: Run and see them fail.**
- [ ] **Step 3: Implement.** In `handleMCP`, a bearer starting with `opmcp_at_` goes to `ResolveOAuthAccessToken(…, resourceOf(r))`, and its result becomes the principal: the parent `auth.Token` plus `OAuthClientID`/`OAuthGrantID`. The re-check of Task 6 re-resolves the same way. Nothing outside `handleMCP` calls `ResolveOAuthAccessToken`.
- [ ] **Step 4: Run the gates incl. postgres.**
- [ ] **Step 5: Write the docs and ADR-173, then commit.** Run `git commit -m "feat(mcp): OAuth 2.1 login for MCP clients inheriting from a parent token"`.

### Task 29: Frontend: consent page, connected applications, token connections

Spec: §18.3 (consent page), §18.5 (portal).

**Files:**
- Create: `FE/components/OAuthConsent.tsx` (+ test), with a standalone route on `${BASE_URL}oauth/consent` like `set-password` (`FE/App.tsx` ~L124); `FE/components/ConnectedAppsSection.tsx` (+ test); `FE/api/oauth.ts` (+ test)
- Modify: `FE/App.tsx`, `FE/components/TokenList.tsx` (token detail: inheriting connections), the admin users list (`oauth_grant_count`), `FE/i18n.ts`, `format.ts`, the related tests

**Interfaces:**
- Consumes: the Task 28 portal routes.
- Produces (TS): `oauthConsentRequest(id)`, `decideOAuthConsent(id, {allow, parent_token_id})` → `{redirect_url}`, `myOAuthGrants()`, `deleteMyOAuthGrant(id)`, `tokenOAuthGrants(tokenId)`

- [ ] **Step 1: Write the failing tests.**
  - The consent page shows client name, redirect host, resource and the token picker.
  - With no candidate it links to token creation.
  - Allow navigates to `redirect_url`; Deny too.
  - Without a session it shows the login and returns afterwards.
  - Connected apps list and Disconnect (confirm → DELETE).
  - The token detail lists inheriting connections.
  - The admin users table shows the count only.
  - i18n parity.
- [ ] **Step 2: Run and see them fail.**
- [ ] **Step 3: Implement.**
- [ ] **Step 4: Run the frontend gates.**
- [ ] **Step 5: Commit.** Run `git commit -m "feat(mcp): OAuth consent page and connected applications"`.

---

## Phase F — Verification against real clients

### Task 30: Real-client verification, fixes, final gates and branch cleanup

Spec: §10 (real-client verification), §15.6, §18.6.

**Files:**
- Scripts live outside the repo, in `/tmp/mcp-verify/` (a stub upstream model, tmux drivers). Nothing from there is committed.
- Fixes go to whichever files they touch, with a regression test per fix.
- Modify at the end: fold the durable content into `docs/architecture/`, then delete `docs/superpowers/` and `docs/implementation-status.md` if present.

Setup (SQLite gateway, because memory mode zeroes the usage aggregates):

```bash
cd gateway/backend && go build -o /tmp/mcp-verify/gw ./cmd/gateway
export OP_AI_GATEWAY_BOOTSTRAP_API_TOKEN="$(openssl rand -hex 32)"
OP_AI_GATEWAY_DB_DRIVER=sqlite OP_AI_GATEWAY_SQLITE_PATH=/tmp/mcp-verify/gw.db \
OP_AI_GATEWAY_BOOTSTRAP_ADMIN_EMAIL=admin@example.test OP_AI_GATEWAY_BOOTSTRAP_ADMIN_NAME="Admin User" \
OP_AI_GATEWAY_PUBLIC_URL=http://127.0.0.1:8080 /tmp/mcp-verify/gw
```

Through the portal API: enable `mcp_enabled`; create web search `ws` (searxng or brave against a reachable instance, or a loopback stub provider registered as the SearXNG URL) and images `img`; link both into a resource group the admin is provisioned to; create a token with `mcp_access all`. For 1b, register a loopback stub as a self-hosted `vllm` app: it answers `/v1/chat/completions` with a `web_search` tool call on the first round and text on the second, and serves `/v1/responses` and `/v1/messages` natively for the passthrough leg. Set the token's `hosted_web_search_server_id` to `ws`.

- [ ] **Step 1: Claude Code on 2026-07-28 (or the newest era it speaks).** Run `env -i HOME=/tmp/mcp-verify/home PATH=$PATH CLAUDE_CONFIG_DIR=/tmp/mcp-verify/claude claude mcp add --transport http op-gateway http://127.0.0.1:8080/mcp --header "Authorization: Bearer $TOKEN"`, then `claude -p "use the op-gateway web search to find X" --output-format stream-json --verbose --max-turns 3 < /dev/null`. Expected:
  - the frames show `mcp__op-gateway__ws_web_search` in the tool list and a successful tool result;
  - `/api/portal/tokens/{id}/mcp-calls` shows an `ok` row. `client_name` is set only if the client negotiated 2026-07-28 and is empty for an initialize-era client (spec §4.2); record which era this client used.

  Refused call: unlink `ws` and rerun. Expected: an unknown-tool error and a `refused` row.
- [ ] **Step 2: Codex CLI.** Use an isolated `CODEX_HOME` with `[mcp_servers.op-gateway] url = "http://127.0.0.1:8080/mcp"`, `bearer_token_env_var = "OP_GATEWAY_TOKEN"`, `check_for_update_on_startup = false`, `[analytics] enabled = false`, and the project trusted. Run the TUI in tmux (`tmux new -d -s cx 'env -i HOME=… CODEX_HOME=… OP_GATEWAY_TOKEN=… codex'`) and read it with `tmux capture-pane -p`. Expected:
  - `/mcp` in the TUI lists `ws_web_search`, `ws_web_fetch`, `img_generate_image`, `img_edit_image`;
  - a prompt that triggers `ws_web_fetch` on a blocklisted URL yields a tool error `blocked_by_filter`.
- [ ] **Step 3: An initialize-era client and a live list change.** With a Go program using the SDK client pinned to `2025-06-18`, run list + call + a refused call. Expected: no `Mcp-Session-Id` header, 405 on GET. With a 2026-07-28 SDK client holding `subscriptions/listen` open, disable `img` in the portal. Expected: `notifications/tools/list_changed` arrives within 1 s, and the next `tools/list` lacks `img_*`. If Step 1 or 2 already negotiated 2026-07-28, record which client used which era.
- [ ] **Step 4: Hosted web search (§15.6).** Codex with a custom provider (`wire_api = "responses"`, `base_url = "http://127.0.0.1:8080/v1"`) and the stub model, in both translate and native passthrough modes of the stub app. Expected: the TUI shows "Searched …", and the answer quotes the stub result. Claude Code with `ANTHROPIC_BASE_URL=http://127.0.0.1:8080` and the stub, run with `-p "search the web for X" --output-format stream-json`. Expected: a `server_tool_use` + `web_search_tool_result` pair in the frames, and results used. Both again with the token setting cleared. Expected: request bodies upstream identical to a run on the commit before Task 13 (diff the stub's logged bodies), with the noted Claude Code exception (Task 14).
- [ ] **Step 5: Container servers (step 2).** On a host with Docker and agent 0.37.0, run one `http` + `jwt` server (a small reference server that verifies the JWT against `OP_GATEWAY_JWKS`) and one `stdio` + `per_user` server (for example the reference filesystem or time server). Expected:
  - both list and call through `/mcp`;
  - the container logs show no gateway bearer;
  - a second user gets a second instance (`docker ps` shows `-u-<key>`);
  - changing that user's credentials yields a new key.
- [ ] **Step 6: Portal chat (step 3).** In a browser via the Browser pane against `make dev` or the SQLite gateway, check:
  - a chat with `ws` selected answers with a tool block;
  - with a `required` container server, an approval appears, the run ends, the sidebar badge shows, and Allow continues;
  - closing the tab mid-loop does not stop the run (reopen and see the finished answer).
- [ ] **Step 7: OAuth (§18.6).** Run `claude mcp add --transport http op-oauth http://127.0.0.1:8080/mcp` with no header. Expected: discovery, browser login, consent with a parent token, then list and call work. Restart the gateway with `OP_AI_GATEWAY_OAUTH_ACCESS_TTL=60s` and wait 70 s. Expected: the client refreshes and continues. VS Code with an isolated `--user-data-dir`: add the server by URL only and go through the same flow. Expected: the same result. Disable the parent token. Expected: both clients get 401 and prompt for login again.
- [ ] **Step 8: Fix what the steps found.** Each fix gets a failing test first, in the owning package. Rerun the affected step.
- [ ] **Step 9: Run the full gates.**
  - `make lint`, `make test-go`, the postgres leg for `./internal/store/... ./internal/portal/...`, archtest in both modules, and `go generate ./internal/tracing/... ./internal/portal/...` with no diff.
  - The frontend `npm run build && npm run lint && npm run format:check && npm test`.
  - `bash gateway/deploy/nginx-config.test.sh`, `make lint-docs`, and `make sonar-gate` with branch findings (judge new-code findings only).
- [ ] **Step 10: Clean up the branch.**
  - Fold anything durable from the spec and plan into `docs/architecture/` (the chapter, ADRs and references already carry the content; check that the spec's "designer's call" decisions appear in the chapter).
  - Run `git rm -r docs/superpowers` (and `docs/implementation-status.md` if present).
  - `git diff --name-only origin/main...HEAD | grep -E 'docs/superpowers|implementation-status'` must print nothing.
  - Merge origin/main (never rebase or force-push); renumber migrations and ADRs if `main` moved; then rerun Step 9.
- [ ] **Step 11: Commit.** Run `git commit -m "test(mcp): verify against real clients and fold working notes into the architecture docs"`.
