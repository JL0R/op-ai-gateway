#!/usr/bin/env bash
# SPDX-License-Identifier: AGPL-3.0-only
# Copyright (C) 2026 OnPrem AI Gateway contributors

set -euo pipefail
here="$(cd "$(dirname "$0")" && pwd)"
repo_root="$(cd "$here/../.." && pwd)"
script="$here/build-agents.sh"
fail=0
check() { if [ "$1" != "$2" ]; then echo "FAIL: $3 (got '$1' want '$2')"; fail=1; else echo "ok: $3"; fi; }

# Case i: BUILD_AGENTS unset → no-op, no files written.
out1="$(mktemp -d)"
AGENT_OUT_DIR="$out1" AGENT_SRC_DIR="$repo_root/server-agent" sh "$script" >/dev/null
check "$(ls -A "$out1" | wc -l | tr -d ' ')" "0" "BUILD_AGENTS unset writes nothing"

# Case ii: BUILD_AGENTS=true with a 2-target subset (fast) → files + .exe + manifest.
out2="$(mktemp -d)"
BUILD_AGENTS=true AGENT_TARGETS="linux/amd64 windows/amd64" AGENT_BUILT_AT="2026-08-07T00:00:00Z" \
  AGENT_OUT_DIR="$out2" AGENT_SRC_DIR="$repo_root/server-agent" CONNECT_SRC_DIR="$repo_root/gateway-connect" \
  VSIX_DIR="$out2/no-such-vsix-dir" sh "$script" >/dev/null
check "$([ -e "$out2/vscode" ] && echo yes || echo no)" "no" "no VSIX in the image: vscode output skipped, build still succeeds"
check "$([ -f "$out2/server-agent-linux-amd64" ] && echo yes || echo no)" "yes" "linux binary present"
check "$([ -f "$out2/server-agent-windows-amd64.exe" ] && echo yes || echo no)" "yes" "windows binary has .exe"
check "$(grep -c '"filename":"server-agent-windows-amd64.exe"' "$out2/manifest.json")" "1" "manifest lists .exe filename"
check "$(grep -c '"agent_version":"' "$out2/manifest.json")" "1" "manifest has agent_version"
check "$(grep -o '"sha256":"' "$out2/manifest.json" | wc -l | tr -d ' ')" "2" "manifest has a sha256 per binary"
# manifest.json must be world-readable (the nonroot backend serving the volume reads it);
# mktemp defaults to 0600, so the script must chmod it. Char 8 of the ls perm string is
# the other-read bit ('r' for 0644, '-' for 0600).
check "$(ls -l "$out2/manifest.json" | awk '{print $1}' | cut -c8)" "r" "manifest is world-readable (not mktemp 0600)"

# Case iii: a VSIX baked into the image is published with a manifest (schema, version
# from the build, stored filename, size, sha256, built_at), world-readable, atomically.
out3="$(mktemp -d)"; vsix3="$(mktemp -d)"
printf 'fake-vsix-bytes' > "$vsix3/op-ai-gateway.vsix"
printf '1.2.3\n' > "$vsix3/version"
BUILD_AGENTS=true AGENT_TARGETS="linux/amd64" AGENT_BUILT_AT="2026-12-14T00:00:00Z" \
  AGENT_OUT_DIR="$out3" AGENT_SRC_DIR="$repo_root/server-agent" CONNECT_SRC_DIR="$repo_root/gateway-connect" \
  VSIX_DIR="$vsix3" sh "$script" >/dev/null
want_sha="$(printf 'fake-vsix-bytes' | sha256sum | awk '{print $1}')"
check "$(cmp -s "$vsix3/op-ai-gateway.vsix" "$out3/vscode/op-ai-gateway.vsix" && echo same || echo differ)" "same" "VSIX copied byte for byte"
check "$(cat "$out3/vscode/manifest.json")" \
  "{\"schema\":1,\"version\":\"1.2.3\",\"filename\":\"op-ai-gateway.vsix\",\"size\":15,\"sha256\":\"$want_sha\",\"built_at\":\"2026-12-14T00:00:00Z\"}" "vscode manifest fields"
check "$(ls -l "$out3/vscode/manifest.json" | awk '{print $1}' | cut -c8)" "r" "vscode manifest is world-readable"
check "$(ls -l "$out3/vscode/op-ai-gateway.vsix" | awk '{print $1}' | cut -c8)" "r" "VSIX is world-readable"
check "$(ls -A "$out3/vscode" | wc -l | tr -d ' ')" "2" "no temp files left in vscode/"

rm -rf "$out1" "$out2" "$out3" "$vsix3"
[ "$fail" = "0" ] && echo "ALL PASS" || { echo "FAILURES"; exit 1; }
