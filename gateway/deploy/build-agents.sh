#!/usr/bin/env sh
# SPDX-License-Identifier: AGPL-3.0-only
# Copyright (C) 2026 OnPrem AI Gateway contributors

# Cross-compile the server-agent for all supported targets into $AGENT_OUT_DIR and
# write manifest.json; do the same for gateway-connect (the second Go module) into
# $AGENT_OUT_DIR/connect. Gated by BUILD_AGENTS: unless true/1/yes this is a no-op
# (exit 0) so a deploy that does not need a rebuild stays fast and keeps the
# existing volume contents.
set -eu

OUT="${AGENT_OUT_DIR:-/agents}"
SRC="${AGENT_SRC_DIR:-/src}"
CONNECT_SRC="${CONNECT_SRC_DIR:-/src-connect}"
# The VS Code extension is built at IMAGE build time (node stage of the Dockerfile) and
# baked in here as <VSIX_DIR>/op-ai-gateway.vsix + <VSIX_DIR>/version.
VSIX_DIR="${VSIX_DIR:-/vsix}"
TARGETS="${AGENT_TARGETS:-linux/amd64 linux/arm64 darwin/amd64 darwin/arm64 windows/amd64 windows/arm64}"

case "${BUILD_AGENTS:-false}" in
  true|TRUE|True|1|yes|YES) ;;
  *) echo "build-agents: BUILD_AGENTS not enabled — skipping build, keeping existing $OUT"; exit 0 ;;
esac

GOVER="$(go version | awk '{print $3}')"
BUILT_AT="${AGENT_BUILT_AT:-$(date -u +%Y-%m-%dT%H:%M:%SZ)}"

# build_set <label> <src_dir> <out_dir> <binary_prefix> <version_file> <version_json_key>
# Cross-compiles the module in <src_dir> for every target into <out_dir> as
# <binary_prefix>-<os>-<arch>[.exe] and writes <out_dir>/manifest.json, whose
# version field is named <version_json_key>.
build_set() {
  label="$1"; src="$2"; out="$3"; prefix="$4"; vfile="$5"; vkey="$6"

  mkdir -p "$out"
  chmod 0755 "$out"
  cd "$src"

  # Single-source the version from the code (it is compiled into the binary too).
  version="$(sed -n 's/.*Version = "\(.*\)".*/\1/p' "$vfile" | head -n1)"

  entries=""
  for t in $TARGETS; do
    os="${t%/*}"; arch="${t#*/}"
    name="${prefix}-${os}-${arch}"
    [ "$os" = "windows" ] && name="${name}.exe"
    echo "build-agents: [$label] building $name"
    CGO_ENABLED=0 GOOS="$os" GOARCH="$arch" go build -trimpath -ldflags="-s -w" -o "$out/$name" .
    size="$(wc -c < "$out/$name" | tr -d ' ')"
    sha="$(sha256sum "$out/$name" | awk '{print $1}')"
    entry="{\"os\":\"$os\",\"arch\":\"$arch\",\"filename\":\"$name\",\"size\":$size,\"sha256\":\"$sha\"}"
    if [ -z "$entries" ]; then entries="$entry"; else entries="$entries,$entry"; fi
  done

  # Write atomically (temp in the same dir, then rename) so a reader never sees a
  # half-written manifest. NOTE: mktemp creates the temp 0600; chmod it to 0644 BEFORE
  # the rename so the nonroot backend (UID 65532) that serves this volume read-only can
  # actually read the manifest — otherwise loadAgentManifest gets permission-denied and
  # the download list shows as unavailable. (The go-build binaries are already 0755.)
  tmp="$(mktemp "$out/.manifest.XXXXXX")"
  printf '{"schema":1,"%s":"%s","go_version":"%s","built_at":"%s","binaries":[%s]}\n' \
    "$vkey" "$version" "$GOVER" "$BUILT_AT" "$entries" > "$tmp"
  chmod 0644 "$tmp"
  mv -f "$tmp" "$out/manifest.json"
  echo "build-agents: [$label] wrote $out/manifest.json (version=$version)"
}

build_set agent "$SRC" "$OUT" server-agent internal/agent/agent.go agent_version
build_set connect "$CONNECT_SRC" "$OUT/connect" gateway-connect internal/version/version.go version

# publish_vsix copies the baked-in VSIX to <out>/vscode/ and writes its manifest. The
# version is the one the build read from the extension's package.json (the file the VSIX
# was packaged from). A missing VSIX is not an error: log it and keep the agent build.
publish_vsix() {
  src="$VSIX_DIR/op-ai-gateway.vsix"
  if [ ! -f "$src" ] || [ ! -f "$VSIX_DIR/version" ]; then
    echo "build-agents: [vscode] no VSIX in $VSIX_DIR — skipping the VS Code extension"
    return 0
  fi
  out="$OUT/vscode"
  version="$(tr -d ' \r\n' < "$VSIX_DIR/version")"
  mkdir -p "$out"
  chmod 0755 "$out"
  # Same atomic, world-readable write as the manifests above (mktemp creates 0600).
  vtmp="$(mktemp "$out/.vsix.XXXXXX")"
  cp "$src" "$vtmp"
  chmod 0644 "$vtmp"
  size="$(wc -c < "$vtmp" | tr -d ' ')"
  sha="$(sha256sum "$vtmp" | awk '{print $1}')"
  # A reader between these two renames can see a new VSIX with the old manifest; that is
  # fail-closed: the extension rejects a download whose checksum differs from the manifest.
  mv -f "$vtmp" "$out/op-ai-gateway.vsix"
  tmp="$(mktemp "$out/.manifest.XXXXXX")"
  printf '{"schema":1,"version":"%s","filename":"op-ai-gateway.vsix","size":%s,"sha256":"%s","built_at":"%s"}\n' \
    "$version" "$size" "$sha" "$BUILT_AT" > "$tmp"
  chmod 0644 "$tmp"
  mv -f "$tmp" "$out/manifest.json"
  echo "build-agents: [vscode] wrote $out/manifest.json (version=$version)"
}

publish_vsix
