#!/bin/sh
# SPDX-License-Identifier: AGPL-3.0-only
# Copyright (C) 2026 OnPrem AI Gateway contributors
#
# The agent-codex stages exist twice: in images/agent-codex/Dockerfile (standalone build)
# and in gateway/deploy/Dockerfile.agent-builder (the builder's rootfs). The block between
# "# BEGIN agent-codex stages" and "# END agent-codex stages" must be byte-identical.
# POSIX sh; it never builds an image.

here=$(cd "$(dirname "$0")" && pwd)
a="$here/Dockerfile"
b="$here/../../gateway/deploy/Dockerfile.agent-builder"

block() {
	awk '/^# BEGIN agent-codex stages$/ {on=1} on {print} /^# END agent-codex stages$/ {on=0}' "$1"
}

ta=$(mktemp "${TMPDIR:-/tmp}/dsync.XXXXXX") || exit 1
tb=$(mktemp "${TMPDIR:-/tmp}/dsync.XXXXXX") || exit 1
trap 'rm -f "$ta" "$tb"' EXIT INT TERM
block "$a" > "$ta"
block "$b" > "$tb"

if [ ! -s "$ta" ] || [ ! -s "$tb" ]; then
	echo "FAIL: a Dockerfile lacks the BEGIN/END agent-codex stages markers" >&2
	exit 1
fi
if [ "$(grep -c '^# BEGIN agent-codex stages$' "$a" "$b" | tr '\n' ' ')" != "$a:1 $b:1 " ]; then
	echo "FAIL: each Dockerfile must have exactly one BEGIN marker" >&2
	exit 1
fi
if ! cmp -s "$ta" "$tb"; then
	echo "FAIL: the agent-codex stages differ between the two Dockerfiles:" >&2
	diff "$ta" "$tb" >&2
	exit 1
fi
echo "ok: the agent-codex stages are identical in both Dockerfiles"

# The other-architecture stages in the builder repeat the agent-codex stage (a stage cannot
# be rebased onto another platform), so their shared steps must not drift from the block.
# The codex package selection differs on purpose (fixed per stage) and the base image
# digest, the setup-build stage name and the platform are compared separately.
steps='apt-get|rm -rf /var/lib/apt|npm install|npm cache|ENV CODEX_PATH|mkdir -p /workspace|entrypoint.sh|^USER|^WORKDIR /workspace|^ENTRYPOINT|^LABEL|^ARG CODEX_ACP_VERSION|node:[0-9.]+-slim@sha256'
stage() { # <file> <stage name>: that stage's lines, with the stage-specific names removed
	awk -v s="$2" '/^FROM /{on=($0 ~ (" AS " s "$"))} on {print}' "$1" \
		| grep -E "$steps" | sed -e 's/ AS .*//' -e 's/--platform=[^ ]* //'
}
want=$(stage "$b" agent-codex)
[ -n "$want" ] || { echo "FAIL: found no agent-codex stage steps to compare" >&2; exit 1; }
for arch in amd64 arm64; do
	got=$(stage "$b" "agent-codex-other-$arch")
	if [ "$got" != "$want" ]; then
		echo "FAIL: agent-codex-other-$arch drifted from the agent-codex stage:" >&2
		printf '%s\n' "$want" > "$ta"; printf '%s\n' "$got" > "$tb"
		diff "$ta" "$tb" >&2
		exit 1
	fi
done
echo "ok: the other-architecture stages repeat the agent-codex steps"
