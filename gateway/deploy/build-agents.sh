#!/usr/bin/env sh
# SPDX-License-Identifier: AGPL-3.0-only
# Copyright (C) 2026 OnPrem AI Gateway contributors

# Cross-compile the server-agent for all supported targets into $AGENT_OUT_DIR and
# write manifest.json; do the same for gateway-connect (the second Go module) into
# $AGENT_OUT_DIR/connect. Before the agents it builds the VM guest bundle into
# $AGENT_OUT_DIR/guest and compiles its hashes into the Linux agents (build_guest), and
# packs the reference workload images from their root filesystems into
# $AGENT_OUT_DIR/images (build_images, with op-image-pack).
# Gated by BUILD_AGENTS: unless true/1/yes this is a no-op
# (exit 0) so a deploy that does not need a rebuild stays fast and keeps the
# existing volume contents.
set -eu

OUT="${AGENT_OUT_DIR:-/agents}"
SRC="${AGENT_SRC_DIR:-/src}"
CONNECT_SRC="${CONNECT_SRC_DIR:-/src-connect}"
# The VS Code extension is built at IMAGE build time (node stage of the Dockerfile) and
# baked in here as <VSIX_DIR>/op-ai-gateway.vsix + <VSIX_DIR>/version.
VSIX_DIR="${VSIX_DIR:-/vsix}"
# The VM guest bundle's upstream inputs (<GUEST_INPUTS_DIR>/<goarch>/{linux-virt.apk,
# mke2fs,SOURCES}), fetched and verified at IMAGE build time by the Dockerfile's guest
# stage (server-agent/guest/fetch.sh). Unset or absent: no bundle is built.
GUEST_INPUTS_DIR="${GUEST_INPUTS_DIR:-}"
# The reference workload images' inputs, baked in at IMAGE build time by the Dockerfile:
# <IMAGE_ROOTFS_DIR>/<image>/<goarch>/ (a root filesystem per architecture),
# <IMAGE_DESCRIPTOR_DIR>/<image>/image.json and <IMAGE_META_DIR>/git_revision (may be
# absent or empty). No rootfs: no images are packed.
IMAGE_ROOTFS_DIR="${IMAGE_ROOTFS_DIR:-/image-rootfs}"
IMAGE_DESCRIPTOR_DIR="${IMAGE_DESCRIPTOR_DIR:-/image-descriptors}"
IMAGE_META_DIR="${IMAGE_META_DIR:-/image-meta}"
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
    ldflags="-s -w"
    # A Linux agent carries the hashes of the guest bundle build_guest built for its
    # arch in this run, so it accepts exactly the bundle served next to it.
    hashes="$OUT/guest/hashes-$arch.txt"
    if [ "$label" = "agent" ] && [ "$os" = "linux" ] && [ -s "$hashes" ]; then
      h="$(cat "$hashes")"
      printf '%s\n' "$h" | grep -Eqx '[0-9a-f]{64}:[0-9a-f]{64}:[0-9a-f]{64}' || {
        echo "build-agents: [$label] malformed $hashes" >&2; exit 1; }
      ldflags="$ldflags -X op-ai-server-agent/internal/vmguest.expectedHashes=$h"
    fi
    echo "build-agents: [$label] building $name"
    CGO_ENABLED=0 GOOS="$os" GOARCH="$arch" go build -trimpath -ldflags="$ldflags" -o "$out/$name" .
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

# build_guest builds the VM guest bundle (cmd/op-guest-bundle) for every Linux target
# into $OUT/guest: op-guest-linux-<arch>.tar.gz, the unpacked files under <arch>/,
# hashes-<arch>.txt (the value build_set compiles into that arch's agent) and
# manifest.json. It runs before the agents are built, so an agent and the bundle served
# next to it always come from the same run. Missing inputs are not an error: it logs a
# skip, and the Linux agents are built without hashes (they report guest_mismatch).
build_guest() {
  out="$OUT/guest"
  mkdir -p "$out"
  chmod 0755 "$out"
  # Hashes and bundles of an earlier run must not reach this run's agents or downloads:
  # the manifest lists exactly what this run built (none → no manifest).
  rm -f "$out"/hashes-*.txt "$out/manifest.json"
  if [ -z "$GUEST_INPUTS_DIR" ] || [ ! -d "$GUEST_INPUTS_DIR" ]; then
    echo "build-agents: [guest] no guest inputs (GUEST_INPUTS_DIR='$GUEST_INPUTS_DIR') — skipping the VM guest bundle; the Linux agents carry no bundle hashes"
    return 0
  fi
  cd "$SRC"
  version="$(sed -n 's/.*Version = "\(.*\)".*/\1/p' internal/agent/agent.go | head -n1)"
  work="$(mktemp -d)"
  # A failed build (set -e) must not leave the work dir behind.
  trap 'rm -rf "$work"' EXIT
  entries=""
  for t in $TARGETS; do
    os="${t%/*}"; arch="${t#*/}"
    [ "$os" = "linux" ] || continue
    if [ ! -d "$GUEST_INPUTS_DIR/$arch" ]; then
      echo "build-agents: [guest] no guest inputs for $arch — skipping its bundle"
      continue
    fi
    name="op-guest-linux-${arch}.tar.gz"
    echo "build-agents: [guest] building $name"
    CGO_ENABLED=0 GOOS=linux GOARCH="$arch" go build -trimpath -ldflags="-s -w" -o "$work/op-guest-$arch" ./cmd/op-guest
    go run ./cmd/op-guest-bundle -arch "$arch" -version "$version" -inputs "$GUEST_INPUTS_DIR/$arch" \
      -out "$out" -opguest "$work/op-guest-$arch" > "$work/hashes-$arch.txt"
    chmod 0644 "$work/hashes-$arch.txt"
    mv -f "$work/hashes-$arch.txt" "$out/hashes-$arch.txt"
    size="$(wc -c < "$out/$name" | tr -d ' ')"
    sha="$(sha256sum "$out/$name" | awk '{print $1}')"
    entry="{\"arch\":\"$arch\",\"filename\":\"$name\",\"size\":$size,\"sha256\":\"$sha\"}"
    if [ -z "$entries" ]; then entries="$entry"; else entries="$entries,$entry"; fi
  done
  rm -rf "$work"
  trap - EXIT
  if [ -z "$entries" ]; then
    echo "build-agents: [guest] no Linux target with guest inputs — no VM guest bundle"
    return 0
  fi
  # Same atomic, world-readable write as build_set's manifest (mktemp creates 0600).
  tmp="$(mktemp "$out/.manifest.XXXXXX")"
  printf '{"schema":1,"version":"%s","built_at":"%s","bundles":[%s]}\n' \
    "$version" "$BUILT_AT" "$entries" > "$tmp"
  chmod 0644 "$tmp"
  mv -f "$tmp" "$out/manifest.json"
  echo "build-agents: [guest] wrote $out/manifest.json (version=$version)"
}

# build_images packs every reference image that has a root filesystem under
# $IMAGE_ROOTFS_DIR/<image>/<goarch>/ into the OCI layout $OUT/images/<image>/ and lists
# them in $OUT/images/manifest.json (op-image-pack). A pack that fails leaves an error entry
# in the manifest and the script goes on, so the agent binaries are still built. Without
# any rootfs no manifest is written (and an earlier one is removed).
# The volume may be read by a running gateway, so an update never rewrites a layout in
# place: each image is packed into $out/.staging/<name> and swapped in by renames (the previous
# layout is kept in $out/.previous/<name> until the next build), and the
# manifest is replaced last (atomically, by op-image-pack).
build_images() {
  out="$OUT/images"
  found=""
  for imgdir in "$IMAGE_ROOTFS_DIR"/*/; do
    [ -d "$imgdir" ] || continue
    name="$(basename "$imgdir")"
    rootfs_args=""
    for archdir in "${imgdir}"*/; do
      [ -d "$archdir" ] || continue
      arch="$(basename "$archdir")"
      case "$arch" in
        amd64|arm64) ;;
        *) continue ;;
      esac
      # An empty directory is a placeholder (no other architecture was built).
      [ -n "$(ls -A "$archdir")" ] || continue
      rootfs_args="$rootfs_args -rootfs linux/$arch=${archdir%/}"
    done
    [ -n "$rootfs_args" ] || continue
    if [ ! -f "$IMAGE_DESCRIPTOR_DIR/$name/image.json" ]; then
      echo "build-agents: [images] no descriptor for $name in $IMAGE_DESCRIPTOR_DIR — skipping it"
      continue
    fi
    if [ -z "$found" ]; then
      mkdir -p "$out"
      chmod 0755 "$out"
      entries="$(mktemp -d)"
      # A failed build (set -e) must not leave the entries dir or the staging area behind.
      trap 'rm -rf "$entries" "$out/.staging"' EXIT
      rm -rf "$out/.staging"
      found=1
    fi
    echo "build-agents: [images] packing $name"
    # The staging layout keeps the final directory name (the manifest entry records it).
    mkdir -p "$out/.staging"
    cd "$SRC"
    # shellcheck disable=SC2086 # rootfs_args is a word list on purpose
    go run ./cmd/op-image-pack pack -descriptor "$IMAGE_DESCRIPTOR_DIR/$name/image.json" \
      $rootfs_args -out "$out/.staging/$name" -entry "$entries/$name.json"
    # Swap the new layout in: two renames on the same filesystem, so the layout is absent
    # only between them. A failed pack (an error entry, nothing staged) drops the earlier
    # layout, because the manifest then reports the error.
    # The previous generation stays in $out/.previous/<name> until the next build replaces it,
    # so an upload still streaming the old layout (the gateway holds it open) finishes.
    rm -rf "$out/.previous/$name"
    if [ -e "$out/$name" ]; then
      mkdir -p "$out/.previous"
      mv "$out/$name" "$out/.previous/$name"
    fi
    if [ -d "$out/.staging/$name" ]; then
      mv "$out/.staging/$name" "$out/$name"
    fi
  done
  if [ -z "$found" ]; then
    rm -f "$out/manifest.json"
    echo "build-agents: [images] no image root filesystem in $IMAGE_ROOTFS_DIR — no images manifest"
    return 0
  fi
  revision=""
  if [ -f "$IMAGE_META_DIR/git_revision" ]; then
    revision="$(tr -d ' \r\n' < "$IMAGE_META_DIR/git_revision")"
  fi
  cd "$SRC"
  go run ./cmd/op-image-pack manifest -entries "$entries" -built-at "$BUILT_AT" \
    -git-revision "$revision" -out "$out/manifest.json"
  rm -rf "$entries" "$out/.staging"
  trap - EXIT
  echo "build-agents: [images] wrote $out/manifest.json"
}

build_guest
build_images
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
