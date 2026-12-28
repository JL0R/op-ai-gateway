#!/bin/sh
# SPDX-License-Identifier: AGPL-3.0-only
# Copyright (C) 2026 OnPrem AI Gateway contributors

# fetch.sh <goarch> <out dir>
#
# Prepares the inputs of the VM guest bundle for one architecture (amd64 or
# arm64) from the pinned upstream sources in kernel.lock and e2fsprogs.lock:
#
#   <out dir>/linux-virt.apk  the Alpine linux-virt kernel package
#   <out dir>/mke2fs          a static mke2fs, built from the e2fsprogs tarball
#   <out dir>/SOURCES         where the GPL sources of both come from
#
# Every download must match its pinned sha256; anything else is refused and
# deleted. Run it in the Alpine image e2fsprogs.lock pins (the agent-builder
# image's guest stage, `make guest-bundle`): it cross-builds mke2fs for both
# architectures with Alpine's zig and installs zig, make and binutils when
# they are missing. op-guest-bundle (cmd/op-guest-bundle) turns the inputs
# into the bundle.
set -eu

die() { echo "fetch.sh: $*" >&2; exit 1; }

[ $# -eq 2 ] || { echo "usage: fetch.sh <amd64|arm64> <out dir>" >&2; exit 2; }
goarch="$1"
out="$2"
case "$goarch" in
  amd64) arch=x86_64 ;;
  arm64) arch=aarch64 ;;
  *) echo "fetch.sh: unknown arch $goarch (want amd64 or arm64)" >&2; exit 2 ;;
esac

here="$(cd "$(dirname "$0")" && pwd)"

# lock_lines <file>: the file without comments and blank lines.
lock_lines() { sed -e 's/#.*//' -e '/^[[:space:]]*$/d' "$1"; }

kline="$(lock_lines "$here/kernel.lock" | awk -v a="$arch" '$1 == a')"
[ "$(printf '%s\n' "$kline" | awk 'NF == 7' | wc -l)" -eq 1 ] ||
  die "kernel.lock: want exactly one 7-field line for $arch"
# Split the lock line into its fields, with globbing off so a field can never
# expand to file names.
set -f
# shellcheck disable=SC2086
set -- $kline
set +f
apk_url="$2" apk_sha="$3" kernel_pkgver="$4" src_url="$5" src_sha="$6" aports="$7"

e2fs_line="$(lock_lines "$here/e2fsprogs.lock" | awk 'NF == 2')"
[ "$(printf '%s\n' "$e2fs_line" | wc -l)" -eq 1 ] || die "e2fsprogs.lock: want exactly one <url> <sha256> line"
set -f
# shellcheck disable=SC2086
set -- $e2fs_line
set +f
e2fs_url="$1" e2fs_sha="$2"
image="$(lock_lines "$here/e2fsprogs.lock" | awk 'NF == 1 && /@sha256:[0-9a-f]+$/')"
[ -n "$image" ] || die "e2fsprogs.lock: no <image>@sha256:<digest> line"

e2fs_tar="${e2fs_url##*/}"
e2fs_dir="${e2fs_tar%.tar.gz}"
e2fs_ver="${e2fs_dir#e2fsprogs-}"
kernel_ver="${kernel_pkgver%-r*}"

for v in "$apk_sha" "$src_sha" "$e2fs_sha"; do
  printf '%s\n' "$v" | grep -Eqx '[0-9a-f]{64}' || die "malformed sha256 in a lock file: $v"
done
printf '%s\n' "$aports" | grep -Eqx '[0-9a-f]{40}' || die "kernel.lock: malformed aports commit: $aports"

[ -f /etc/alpine-release ] || die "run me in $image (the static mke2fs build needs Alpine's zig)"
if ! command -v zig >/dev/null || ! command -v make >/dev/null || ! command -v readelf >/dev/null; then
  apk add --no-cache zig make binutils
fi

work="$(mktemp -d)"
trap 'rm -rf "$work"' EXIT INT TERM

# fetch <url> <sha256> <dest>: download and verify; a mismatch is fatal and
# leaves nothing behind. Only https URLs are fetched (curl also refuses a
# redirect to anything else; the pinned sha256 covers the bytes either way).
fetch() {
  case "$1" in
    https://*) ;;
    *) die "$1: not an https URL — refusing it" ;;
  esac
  echo "fetch.sh: [$goarch] downloading $1"
  if command -v curl >/dev/null; then
    curl -fsSL --proto '=https' -o "$3" "$1"
  else
    wget -q -O "$3" "$1"
  fi
  got="$(sha256sum "$3" | awk '{print $1}')"
  if [ "$got" != "$2" ]; then
    rm -f "$3"
    die "$1: sha256 $got, pinned $2 — refusing it"
  fi
}

fetch "$apk_url" "$apk_sha" "$work/linux-virt.apk"
# Defense in depth on top of the pinned hash: Alpine's own signature check
# against the keys the image ships for that architecture.
if command -v apk >/dev/null && [ -d "/usr/share/apk/keys/$arch" ]; then
  apk verify --keys-dir "/usr/share/apk/keys/$arch" "$work/linux-virt.apk" >/dev/null ||
    die "$apk_url: bad Alpine signature"
fi
fetch "$e2fs_url" "$e2fs_sha" "$work/$e2fs_tar"

echo "fetch.sh: [$goarch] building a static mke2fs $e2fs_ver for $arch"
mkdir "$work/src" "$work/build"
tar -xzf "$work/$e2fs_tar" -C "$work/src"
target="$arch-linux-musl"
# The build machine is named explicitly: without --build, configure decides
# "not cross" whenever its test program runs (an arm64 kernel, or a binfmt
# handler on an amd64 runner), sets BUILD_CC to the target compiler and then
# runs target binaries (util/subst) during the build. Cross mode leaves
# BUILD_CFLAGS empty, so the host tools get the flags configure would give them.
build="$(uname -m)-linux-musl"
export ZIG_GLOBAL_CACHE_DIR="$work/zig-cache" ZIG_LOCAL_CACHE_DIR="$work/zig-cache"
(
  cd "$work/build"
  "$work/src/$e2fs_dir/configure" --build="$build" --host="$target" \
    CC="zig cc -target $target" AR="zig ar" RANLIB="zig ranlib" BUILD_CC="zig cc -target $build" \
    BUILD_CFLAGS="-O2 -DHAVE_CONFIG_H -I$work/build/lib -I$work/build/util -I$work/src/$e2fs_dir/lib" \
    BUILD_LDFLAGS="-static -s" \
    LDFLAGS="-static -s" \
    --disable-nls --disable-fuse2fs --disable-defrag --disable-imager --disable-resizer \
    --disable-debugfs --disable-e2initrd-helper --disable-uuidd --disable-tdb \
    --disable-backtrace --without-libarchive --disable-elf-shlibs --disable-bsd-shlibs \
    --disable-testio-debug --disable-fsck >"$work/configure.log" 2>&1 ||
    { tail -n 40 "$work/configure.log" >&2; exit 1; }
  make -j"$(nproc)" libs >"$work/make.log" 2>&1 && make -C misc mke2fs >>"$work/make.log" 2>&1 ||
    { tail -n 40 "$work/make.log" >&2; exit 1; }
) || die "mke2fs build failed"
mke2fs="$work/build/misc/mke2fs"
case "$arch" in
  x86_64) machine="X86-64" ;;
  aarch64) machine="AArch64" ;;
esac
readelf -h "$mke2fs" | grep -Eq "Machine:[[:space:]]+(Advanced Micro Devices )?$machine" ||
  die "mke2fs is not a $arch binary"
if readelf -l "$mke2fs" | grep -q INTERP; then die "mke2fs is not static"; fi

mkdir -p "$out"
cp "$work/linux-virt.apk" "$out/linux-virt.apk"
cp "$mke2fs" "$out/mke2fs"
chmod 0644 "$out/linux-virt.apk"
chmod 0755 "$out/mke2fs"
cat >"$out/SOURCES" <<EOF
# The bundle's vmlinuz and kernel modules (Linux, GPL-2.0-only) and its
# /sbin/mke2fs (e2fsprogs, GPL-2.0) are built from these upstream sources.
# <component> <version> <url> <checksum>
linux $kernel_ver $src_url sha256:$src_sha
linux-alpine-build $kernel_pkgver https://gitlab.alpinelinux.org/alpine/aports/-/tree/$aports/main/linux-lts git:$aports
linux-virt-apk $kernel_pkgver $apk_url sha256:$apk_sha
e2fsprogs $e2fs_ver $e2fs_url sha256:$e2fs_sha
alpine-build-image ${image%@*} https://hub.docker.com/_/alpine ${image#*@}
EOF
chmod 0644 "$out/SOURCES"
echo "fetch.sh: [$goarch] wrote $out (linux-virt $kernel_pkgver, mke2fs $e2fs_ver)"
