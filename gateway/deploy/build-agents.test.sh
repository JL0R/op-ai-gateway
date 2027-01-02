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

# Case iv: reference images. A fake rootfs under IMAGE_ROOTFS_DIR is packed with
# op-image-pack into images/agent-codex/ and listed in images/manifest.json.
descs="$(mktemp -d)"; mkdir -p "$descs/agent-codex"
cp "$repo_root/images/agent-codex/image.json" "$descs/agent-codex/image.json"
run_images() { # <out> <rootfs dir> <meta dir>
  BUILD_AGENTS=true AGENT_TARGETS="linux/amd64" AGENT_BUILT_AT="2026-12-31T00:00:00Z" \
    AGENT_OUT_DIR="$1" AGENT_SRC_DIR="$repo_root/server-agent" CONNECT_SRC_DIR="$repo_root/gateway-connect" \
    VSIX_DIR="$1/no-such-vsix-dir" IMAGE_ROOTFS_DIR="$2" IMAGE_META_DIR="$3" IMAGE_DESCRIPTOR_DIR="$descs" \
    sh "$script" >/dev/null 2>&1
}
out4="$(mktemp -d)"; rootfs4="$(mktemp -d)"; meta4="$(mktemp -d)"
mkdir -p "$rootfs4/agent-codex/amd64/usr/local/bin"
mkdir -p "$rootfs4/agent-codex/none"
printf 'hello' > "$rootfs4/agent-codex/amd64/usr/local/bin/tool"
printf 'abc123\n' > "$meta4/git_revision"
run_images "$out4" "$rootfs4" "$meta4"
check "$(grep -c '"name":"agent-codex"' "$out4/images/manifest.json")" "1" "images: a fake rootfs gives images/manifest.json with agent-codex"
check "$(grep -Ec '"index_digest":"sha256:[0-9a-f]{64}"' "$out4/images/manifest.json")" "1" "images: the manifest entry has an index_digest"
check "$(grep -c '"git_revision":"abc123"' "$out4/images/manifest.json")" "1" "images: the git revision reaches the manifest"
check "$(grep -c '"built_at":"2026-12-31T00:00:00Z"' "$out4/images/manifest.json")" "1" "images: built_at reaches the manifest"
check "$([ -f "$out4/images/agent-codex/index.json" ] && echo yes || echo no)" "yes" "images: the OCI layout is written"
check "$(ls -A "$out4/images" | sort | tr '\n' ' ')" "agent-codex manifest.json " "images: no entry or temp files left behind"
check "$([ -f "$out4/server-agent-linux-amd64" ] && echo yes || echo no)" "yes" "images: the agents are built too"
# A second run over the same output replaces the layout instead of failing on it.
run_images "$out4" "$rootfs4" "$meta4"
check "$(grep -Ec '"index_digest":"sha256:[0-9a-f]{64}"' "$out4/images/manifest.json")" "1" "images: a rebuild over an existing layout succeeds"
check "$(ls -A "$out4/images" | sort | tr '\n' ' ')" ".previous agent-codex manifest.json " "images: a rebuild leaves no staging dir, only the previous generation"
check "$([ -f "$out4/images/.previous/agent-codex/index.json" ] && echo yes || echo no)" "yes" "images: the previous layout stays readable after the swap"
# A layout file opened before the rebuild is still readable after it (an upload streaming it).
exec 7< "$out4/images/agent-codex/index.json"
run_images "$out4" "$rootfs4" "$meta4"
check "$(cat <&7 | wc -c | tr -d ' ')" "$(wc -c < "$out4/images/agent-codex/index.json" | tr -d ' ')" "images: a layout held open across a rebuild is still readable"
exec 7<&-
# The gateway reads the layout as nonroot: every blob and index file must be world-readable
# (other-read bit, char 8), like the manifest.
unreadable="$(find "$out4/images/agent-codex" -type f ! -perm -004 | wc -l | tr -d ' ')"
check "$unreadable" "0" "images: every file of the layout is world-readable"
check "$(find "$out4/images/agent-codex" -type d ! -perm -005 | wc -l | tr -d ' ')" "0" "images: every directory of the layout is world-traversable"
check "$(ls -l "$out4/images/manifest.json" | awk '{print $1}' | cut -c8)" "r" "images: the images manifest is world-readable"
# A stale staging dir left by a crashed run is cleared by the next build.
mkdir -p "$out4/images/.staging/leftover"
run_images "$out4" "$rootfs4" "$meta4"
check "$(ls -A "$out4/images" | sort | tr '\n' ' ')" ".previous agent-codex manifest.json " "images: a stale staging dir of a crashed run is cleared"

# An unreadable rootfs gives an error entry; the script goes on and builds the agents.
out5="$(mktemp -d)"; rootfs5="$(mktemp -d)"
mkdir -p "$rootfs5/agent-codex/amd64"
printf 'secret' > "$rootfs5/agent-codex/amd64/file"
chmod 000 "$rootfs5/agent-codex/amd64/file"
if [ "$(id -u)" = "0" ]; then
  echo "skip: images: an unreadable rootfs (running as root, chmod does not bite)"
else
  run_images "$out5" "$rootfs5" "$meta4"
  check "$(grep -Ec '"name":"agent-codex".*"error":"[a-z_.]+"' "$out5/images/manifest.json")" "1" "images: an unreadable rootfs gives an error entry"
  check "$(grep -c 'index_digest' "$out5/images/manifest.json")" "0" "images: the error entry has no index_digest"
  check "$([ -f "$out5/server-agent-linux-amd64" ] && echo yes || echo no)" "yes" "images: an unreadable rootfs still builds the agents"
  chmod 644 "$rootfs5/agent-codex/amd64/file"
fi

# No rootfs: no images manifest.
out6="$(mktemp -d)"
run_images "$out6" "$out6/no-such-rootfs" "$meta4"
check "$([ -e "$out6/images/manifest.json" ] && echo yes || echo no)" "no" "images: no rootfs writes no images manifest"
check "$([ -f "$out6/server-agent-linux-amd64" ] && echo yes || echo no)" "yes" "images: no rootfs still builds the agents"

rm -rf "$out4" "$out5" "$out6" "$rootfs4" "$rootfs5" "$meta4" "$descs"
rm -rf "$out1" "$out2" "$out3" "$vsix3"
[ "$fail" = "0" ] && echo "ALL PASS" || { echo "FAILURES"; exit 1; }
