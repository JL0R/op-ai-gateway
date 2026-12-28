// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

// Package archtest holds ArchUnit-style dependency-rule tests for the
// op-ai-gateway module. It contains only _test.go files (see
// TestArchtestPackageIsTestOnly) -- it exists purely to be run by
// `go test ./...`, never imported.
//
// Two kinds of rule live here:
//
//  1. TestAllowlistFrozen compares the CURRENT internal->internal (and
//     internal->cmd) import graph against the checked-in allowedDeps
//     literal below. Any import edge that is not already in the allowlist
//     fails the test, with a message naming the exact new edge and the
//     allowedDeps entry to edit. This does not judge whether an edge is
//     good architecture -- it only forces every new edge to be a conscious,
//     reviewed change instead of an accidental one.
//
//  2. TestForbiddenEdges asserts specific import directions that must never
//     exist, independent of the allowlist above. These encode the parts of
//     the architecture considered load-bearing even if allowedDeps is
//     loosened later.
package archtest

import (
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"path/filepath"
	"strings"
	"testing"
)

// allowedDeps is the checked-in allowlist of op-ai-gateway internal/cmd
// import edges. Keys are package paths relative to the module root (e.g.
// "internal/routing", "cmd/gateway"); values are the OTHER internal/cmd
// packages that package's PRODUCTION (non-test) code is currently allowed
// to import.
//
// CONTRACT:
//   - This map must equal reality. TestAllowlistFrozen fails in both
//     directions: a new import not listed here, or a listed import that no
//     longer exists.
//   - To add a new internal->internal import edge: add the target to the
//     source package's slice below, in the SAME change that introduces the
//     import. That is the whole point of this test -- it forces a
//     reviewer's eye onto every new edge in the dependency graph.
//   - Do not add edges speculatively. Only list what a package actually
//     imports today.
//   - Leaf packages (no internal imports) are still listed with an empty
//     slice, so the map documents the full package universe.
//
// Generated from `go list -f '{{join .Imports "\n"}}' <pkg>` for every
// package under ./internal/... and ./cmd/..., filtered to op-ai-gateway/*,
// on 2026-08-21.
var allowedDeps = map[string][]string{
	// op-acp is the editor bridge: stdio ACP to the gateway's /acp WebSocket. It imports the
	// ACP wire layer for the line-length sentinel only and parses nothing else.
	"cmd/op-acp": {"internal/acp"},
	"cmd/gateway": {
		"internal/account",
		"internal/areas",
		"internal/auth",
		"internal/capture",
		"internal/certissue",
		"internal/config",
		"internal/gateway",
		"internal/logbuffer",
		"internal/netbird",
		"internal/portal",
		"internal/provider",
		"internal/routing",
		"internal/store",
		"internal/theme",
		"internal/tracing",
		"internal/usage",
	},
	"internal/account": {
		"internal/auth",
		"internal/capture",
		"internal/store",
		"internal/totp",
	},
	// acp is the Agent Client Protocol wire layer (JSON-RPC over newline-delimited
	// streams and the ACP v1 message types): a leaf of the standard library alone.
	"internal/acp": {},
	// acphub owns the live agent sessions: it speaks ACP (acp) to the agent instances and
	// persists sessions through the routing store interfaces. It reaches the relay, run
	// tokens, instance env and chat documents only through interfaces the gateway wires in,
	// so it never imports gateway or portal.
	"internal/acphub": {
		"internal/acp",
		"internal/routing",
		"internal/storeerr",
	},
	"internal/apierror":  {},
	"internal/archtest":  {},
	"internal/areacrypt": {},
	// areas is the gateway's client of the encrypted file areas: it seals with
	// areacrypt and speaks the storage listener's HTTP routes through an
	// injected client, so it imports no other internal package.
	"internal/areas": {"internal/areacrypt"},
	"internal/auth":  {},
	// benchaudio is the audio benchmark's bundled speech clip, embedded with go:embed.
	// A leaf of the standard library alone (TestForbiddenEdges holds it to that), so the
	// gateway's benchmark can import it without a cycle.
	"internal/benchaudio": {},
	"internal/capture":    {},
	"internal/certissue":  {},
	"internal/compat": {
		"internal/inference",
	},
	"internal/config": {},
	"internal/gateway": {
		"internal/account",
		"internal/acp",
		"internal/acphub",
		"internal/apierror",
		"internal/areas",
		"internal/auth",
		"internal/benchaudio",
		"internal/capture",
		"internal/certissue",
		"internal/compat",
		"internal/gateway/visionassets",
		"internal/imagewire",
		"internal/inference",
		"internal/logbuffer",
		"internal/mail",
		"internal/mcpconf",
		"internal/mcpgw",
		"internal/mcpgw/files",
		"internal/mcpgw/filesrc",
		"internal/mcpgw/images",
		"internal/mcpgw/websearch",
		"internal/mcpjwt",
		"internal/netbird",
		"internal/ping",
		"internal/portal",
		"internal/provider",
		"internal/routing",
		"internal/safefetch",
		"internal/store",
		"internal/totp",
		"internal/tracing",
		"internal/ttlcache",
		"internal/usage",
		"internal/vendorauth",
	},
	"internal/gateway/visionassets": {},
	// imagewire is the stateless image-endpoint helpers shared by the chat image
	// runs and the MCP image tools; a leaf apart from the error envelope type.
	"internal/imagewire": {
		"internal/apierror",
	},
	"internal/geminiwire": {
		"internal/inference",
	},
	"internal/inference": {},
	"internal/logbuffer": {},
	"internal/mail":      {},
	// mcpgw is the MCP gateway core, the only importer of the MCP Go SDK
	// (TestForbiddenEdges holds the confinement and keeps it below gateway
	// and portal).
	"internal/mcpgw": {
		"internal/auth",
		"internal/mcpconf",
		"internal/routing",
	},
	// files is the built-in file server of the chat file areas (kind
	// builtin_files); it works through the Backend and FS the gateway provides,
	// and the write tool takes a source through a filesrc.Resolver the gateway
	// passes in (the gateway's resolver uses files, never the other way), under
	// the files rules of mcpconf (its caller holds the files grant).
	"internal/mcpgw/files": {
		"internal/areas",
		"internal/mcpconf",
		"internal/mcpgw",
		"internal/mcpgw/filesrc",
		"internal/routing",
	},
	// filesrc is the file-source contract of the built-in tools (a chat
	// reference, an area path or a data: URL); the gateway implements it, the
	// tool servers consume it, so it sits below both and needs only mcpgw's
	// media type and name rules.
	"internal/mcpgw/filesrc": {
		"internal/mcpgw",
	},
	// images is the built-in image server; it implements mcpgw.Builtin, runs its
	// requests through a Relay the gateway provides, and never imports the MCP SDK.
	// edit_image reads chat files and area files through a filesrc.Resolver and
	// both tools save through a filesrc.Saver the gateway provides; a refusal is
	// answered as the files tools answer it (files.ToolErrorOf).
	"internal/mcpgw/images": {
		"internal/auth",
		"internal/imagewire",
		"internal/mcpconf",
		"internal/mcpgw",
		"internal/mcpgw/files",
		"internal/mcpgw/filesrc",
		"internal/routing",
		"internal/safefetch",
		"internal/storeerr",
	},
	// websearch is the built-in web search server; it implements mcpgw.Builtin
	// and, like every package but mcpgw, never imports the MCP SDK. web_fetch
	// saves through a filesrc.Saver the gateway provides and answers a refused
	// save as the files tools do (files.ToolErrorOf).
	"internal/mcpgw/websearch": {
		"internal/mcpconf",
		"internal/mcpgw",
		"internal/mcpgw/files",
		"internal/mcpgw/filesrc",
		"internal/routing",
		"internal/safefetch",
	},
	"internal/netbird": {},
	"internal/ping":    {},
	"internal/pricing": {},
	"internal/portal": {
		"internal/acphub",
		"internal/areacrypt",
		"internal/auth",
		"internal/capture",
		"internal/certissue",
		"internal/mcpconf",
		"internal/mcpjwt",
		"internal/netbird",
		"internal/pricing",
		"internal/provider",
		"internal/routing",
		"internal/safefetch",
		"internal/store",
		"internal/storeerr",
		"internal/theme",
		"internal/ttlcache",
		"internal/usage",
		"internal/vendorauth",
	},
	"internal/provider": {
		"internal/geminiwire",
		"internal/inference",
		"internal/routing",
		"internal/tracing",
	},
	// mcpconf is the shared vocabulary of MCP server instances (kinds, settings,
	// domain filter, secret handling); a leaf (stdlib and x/net/idna only).
	"internal/mcpconf": {},
	// mcpjwt signs and verifies the ES256 JWTs of container MCP servers and builds
	// the JWKS; a leaf (stdlib only). portal and gateway import it.
	"internal/mcpjwt": {},
	// safefetch is the public-address HTTP client (SSRF defence); a leaf, and
	// safefetchtest is its test-only loopback seam (no production importer).
	"internal/safefetch": {},
	"internal/safefetch/safefetchtest": {
		"internal/safefetch",
	},
	"internal/routing": {
		"internal/auth",
		"internal/inference",
		"internal/storeerr",
	},
	"internal/store": {
		"internal/auth",
		"internal/routing",
		"internal/storeerr",
		"internal/usage",
	},
	"internal/storeerr": {},
	"internal/theme":    {},
	"internal/totp":     {},
	"internal/tracing": {
		"internal/logbuffer",
		"internal/routing",
	},
	// ttlcache is the shared TTL memoizer (generation-guarded Invalidate) behind
	// the hot-path setting reads of both gateway and portal. A leaf, so either
	// can import it without a cycle.
	"internal/ttlcache": {},
	"internal/usage":    {},
	// vendorauth is the vendor-subscription OAuth library (reverse-engineered,
	// experimental). It reaches only into capture for the enc:/plain: secret
	// scheme, so portal and gateway can import it later without a cycle.
	"internal/vendorauth": {
		"internal/capture",
	},
}

// TestAllowlistFrozen freezes the current internal import graph. Any new
// internal->internal (or internal->cmd) import edge that is not already in
// allowedDeps fails the test until a developer consciously adds it.
func TestAllowlistFrozen(t *testing.T) {
	graph := loadInternalGraph(t)

	// Forward direction: every package that exists today must be listed, and every edge
	// it has must be allowed. A package with no internal imports has no edge to fail on,
	// so without the first check a new leaf package would sit outside the contract
	// unnoticed, free to grow its first internal import with no allowlist entry to compare
	// it against.
	for pkg, imports := range graph {
		if _, listed := allowedDeps[pkg]; !listed {
			t.Errorf(
				"package %s is not in the allowedDeps allowlist "+
					"(gateway/backend/internal/archtest/arch_test.go). "+
					"Add allowedDeps[%q] with the internal packages it imports (an empty slice for a leaf).",
				pkg, pkg,
			)
		}
		allowed := make(map[string]bool, len(allowedDeps[pkg]))
		for _, a := range allowedDeps[pkg] {
			allowed[a] = true
		}
		for _, imp := range imports {
			if !allowed[imp] {
				t.Errorf(
					"NEW import edge %s -> %s is not in the allowedDeps allowlist "+
						"(gateway/backend/internal/archtest/arch_test.go). "+
						"If this edge is intentional, add %q to allowedDeps[%q]; "+
						"otherwise remove the import from %s.",
					pkg, imp, imp, pkg, pkg,
				)
			}
		}
	}

	// Reverse direction: every allowlist entry must still reflect reality,
	// so removed imports (or renamed/removed packages) don't linger.
	for pkg, allowed := range allowedDeps {
		actual, ok := graph[pkg]
		if !ok {
			t.Errorf("allowedDeps[%q] refers to a package that no longer exists; remove the entry", pkg)
			continue
		}
		actualSet := make(map[string]bool, len(actual))
		for _, a := range actual {
			actualSet[a] = true
		}
		for _, a := range allowed {
			if !actualSet[a] {
				t.Errorf(
					"allowedDeps[%q] lists %q but %s no longer imports it in production code; "+
						"remove it from the allowlist so it stays accurate",
					pkg, a, pkg,
				)
			}
		}
	}
}

// TestForbiddenEdges asserts explicit forbidden import directions that
// encode load-bearing architectural decisions in op-ai-gateway. Unlike
// TestAllowlistFrozen, these rules are not meant to move just because the
// allowlist above is edited -- they are the invariants the allowlist is not
// allowed to erode.
func TestForbiddenEdges(t *testing.T) {
	graph, fullImports := loadModuleImports(t)

	// forbid fails if any package in from imports any package in to.
	forbid := func(t *testing.T, from, to []string, reason string) {
		t.Helper()
		toSet := make(map[string]bool, len(to))
		for _, p := range to {
			toSet[p] = true
		}
		for _, f := range from {
			for _, e := range graph[f] {
				if toSet[e] {
					t.Errorf("forbidden edge %s -> %s: %s", f, e, reason)
				}
			}
		}
	}

	// allowOnlyAmongInternal fails if pkg imports any op-ai-gateway
	// internal/cmd package other than those listed in allowed.
	allowOnlyAmongInternal := func(t *testing.T, pkg string, allowed []string, reason string) {
		t.Helper()
		allowedSet := make(map[string]bool, len(allowed))
		for _, p := range allowed {
			allowedSet[p] = true
		}
		for _, e := range graph[pkg] {
			if !allowedSet[e] {
				t.Errorf("forbidden edge %s -> %s: %s (only %v allowed among internal packages)", pkg, e, reason, allowed)
			}
		}
	}

	t.Run("nothing under internal imports cmd", func(t *testing.T) {
		// The composition root (cmd/gateway) wires the whole application
		// together at the top of the graph; it must stay a pure consumer.
		// If anything under internal/ imported cmd/gateway, main() could no
		// longer be assumed to be the single place assembling the app.
		var internalPkgs []string
		for pkg := range graph {
			if pkg == "internal/archtest" {
				continue // this test package, obviously fine either way
			}
			if len(pkg) >= len("internal/") && pkg[:len("internal/")] == "internal/" {
				internalPkgs = append(internalPkgs, pkg)
			}
		}
		forbid(t, internalPkgs, []string{"cmd/gateway"},
			"cmd/gateway is the composition root; nothing under internal/ may depend on it")
	})

	t.Run("routing is domain-core", func(t *testing.T) {
		// internal/store depends on internal/routing (routing types flow
		// into persistence), never the reverse. internal/portal, gateway
		// and compat sit above routing in the graph and must not be
		// depended on by it either.
		forbid(t, []string{"internal/routing"},
			[]string{"internal/store", "internal/portal", "internal/gateway", "internal/compat"},
			"internal/routing is domain-core; store/portal/gateway/compat depend on routing, never the reverse")
	})

	t.Run("store does not import the http-facing layers", func(t *testing.T) {
		// internal/store is a persistence layer. internal/portal (admin
		// API) and internal/gateway (proxy/serving path) are consumers of
		// store, not dependencies of it.
		forbid(t, []string{"internal/store"},
			[]string{"internal/portal", "internal/gateway"},
			"internal/store is a persistence layer; portal and gateway consume it, they are not consumed by it")
	})

	t.Run("portal does not import gateway or compat", func(t *testing.T) {
		// internal/portal (admin API) must not reach into internal/gateway
		// (the serving/proxy path) or internal/compat (flavor translation)
		// -- those are gateway's concerns, not portal's.
		forbid(t, []string{"internal/portal"},
			[]string{"internal/gateway", "internal/compat"},
			"internal/portal must not depend on internal/gateway or internal/compat; those are the serving path's concerns")
	})

	t.Run("compat stays contained to inference", func(t *testing.T) {
		// internal/compat performs cross-flavor request/response
		// translation and must stay contained: among internal packages it
		// may depend only on internal/inference's shared types, never reach
		// into store/portal/gateway/routing/etc.
		allowOnlyAmongInternal(t, "internal/compat", []string{"internal/inference"},
			"internal/compat (flavor translation) must depend on nothing internal except internal/inference")
	})

	t.Run("geminiwire stays contained to inference", func(t *testing.T) {
		// internal/geminiwire holds the Gemini wire types and the
		// Gemini<->neutral converters shared by the outbound client and the
		// future inbound endpoint. Like internal/compat it must stay
		// contained: among internal packages it may depend only on
		// internal/inference's shared types.
		allowOnlyAmongInternal(t, "internal/geminiwire", []string{"internal/inference"},
			"internal/geminiwire (Gemini translation) must depend on nothing internal except internal/inference")
	})

	t.Run("tracing does not import its own decorated packages", func(t *testing.T) {
		// Documented cycle-dodge: internal/portal, internal/account and
		// internal/provider each have their OTel tracing decorators living
		// IN those packages (via the OTel global), specifically so
		// internal/tracing never needs to import them back.
		forbid(t, []string{"internal/tracing"},
			[]string{"internal/portal", "internal/account", "internal/provider"},
			"tracing decorators for portal/account/provider live in those packages via the OTel global; internal/tracing must not import them back")
	})

	t.Run("leaf packages import nothing internal", func(t *testing.T) {
		// Verified against `go list -f '{{join .Imports "\n"}}'` for each of
		// these before encoding: none of them has a legit internal edge
		// today, so all seven are held to the strict leaf rule rather than
		// added to an exception list.
		leaves := []string{
			"internal/inference",
			"internal/usage",
			"internal/apierror",
			"internal/storeerr",
			"internal/theme",
			"internal/auth",
			"internal/benchaudio",
		}
		for _, leaf := range leaves {
			if edges := graph[leaf]; len(edges) != 0 {
				t.Errorf("%s is documented as a leaf package (no internal imports) but imports %v", leaf, edges)
			}
		}
	})

	t.Run("benchaudio imports the standard library alone", func(t *testing.T) {
		// internal/benchaudio is data: the bundled clip and the reading of its WAV
		// header. It needs nothing but the standard library (embed included), and a
		// third-party import would put a dependency into every gateway binary for a
		// header parse; the internal side is the leaf rule above.
		for _, imp := range loadProductionImports(t, "internal/benchaudio") {
			if !isStdlibPkg(imp) {
				t.Errorf("forbidden import internal/benchaudio -> %s: benchaudio may import only the standard library", imp)
			}
		}
	})

	t.Run("the MCP SDK is imported only by internal/mcpgw", func(t *testing.T) {
		// One package owns the SDK so a major bump or a swap touches one place and
		// no other package grows a hidden dependency on its types.
		for pkg, imports := range fullImports {
			for _, imp := range imports {
				if strings.HasPrefix(imp, "github.com/modelcontextprotocol/go-sdk") && pkg != "internal/mcpgw" {
					t.Errorf("forbidden import %s -> %s: only internal/mcpgw may import the MCP SDK", pkg, imp)
				}
			}
		}
	})

	t.Run("mcpgw does not import gateway or portal", func(t *testing.T) {
		// internal/gateway mounts the MCP routes and hands mcpgw narrow
		// interfaces (Directory, CallStore, Builtin); *portal.Service satisfies
		// Directory without mcpgw naming it. An edge back would make the SDK
		// package depend on the whole serving path.
		forbid(t, []string{"internal/mcpgw", "internal/mcpgw/websearch", "internal/mcpgw/images", "internal/mcpgw/files", "internal/mcpgw/filesrc"},
			[]string{"internal/gateway", "internal/portal"},
			"internal/mcpgw receives narrow interfaces from gateway and portal; it must not import them")
	})

	t.Run("safefetchtest has no production importer", func(t *testing.T) {
		// safefetchtest relaxes the public-address rule to loopback for tests; a
		// production import would let that relaxation reach a shipped binary.
		for pkg, edges := range graph {
			if pkg == "internal/safefetch/safefetchtest" {
				continue
			}
			for _, e := range edges {
				if e == "internal/safefetch/safefetchtest" {
					t.Errorf("forbidden import %s -> %s: safefetchtest is test-only", pkg, e)
				}
			}
		}
	})

	t.Run("nothing outside safefetchtest calls safefetch.RelaxToLoopback", func(t *testing.T) {
		// RelaxToLoopback is exported so safefetchtest can reach it; a production
		// reference would relax the public-address rule in a shipped binary.
		root := filepath.Join("..", "..")
		for _, top := range []string{"cmd", "internal"} {
			err := filepath.WalkDir(filepath.Join(root, top), func(path string, d fs.DirEntry, err error) error {
				if err != nil || d.IsDir() || !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") {
					return err
				}
				dir := filepath.ToSlash(filepath.Dir(path))
				if strings.HasSuffix(dir, "internal/safefetch") || strings.HasSuffix(dir, "internal/safefetch/safefetchtest") {
					return nil
				}
				f, err := parser.ParseFile(token.NewFileSet(), path, nil, 0)
				if err != nil {
					return err
				}
				ast.Inspect(f, func(n ast.Node) bool {
					if sel, ok := n.(*ast.SelectorExpr); ok && sel.Sel.Name == "RelaxToLoopback" {
						t.Errorf("forbidden reference in %s: only safefetchtest may call safefetch.RelaxToLoopback", path)
					}
					return true
				})
				return nil
			})
			if err != nil {
				t.Fatal(err)
			}
		}
	})

	t.Run("safefetch is a leaf", func(t *testing.T) {
		allowOnlyAmongInternal(t, "internal/safefetch", nil,
			"the public-address dialer is a leaf: it imports nothing internal")
	})

	t.Run("acphub reaches the gateway only through interfaces", func(t *testing.T) {
		// The ACP session hub is wired by the gateway (relay, run tokens, instance env,
		// chat documents) through interfaces; importing gateway or portal would invert
		// that and drag the HTTP layers into the session core.
		allowOnlyAmongInternal(t, "internal/acphub",
			[]string{"internal/acp", "internal/routing", "internal/auth", "internal/storeerr"},
			"internal/acphub may depend only on the ACP wire layer and the domain core")
	})
}

// TestArchtestPackageIsTestOnly asserts that internal/archtest contains no
// non-test Go files. It exists purely to run architecture tests and must
// never itself be an importable production package.
func TestArchtestPackageIsTestOnly(t *testing.T) {
	assertPackageIsTestOnly(t)
}
