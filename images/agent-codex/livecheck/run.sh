#!/bin/sh
# SPDX-License-Identifier: AGPL-3.0-only
# Copyright (C) 2026 OnPrem AI Gateway contributors
#
# Live check of the Codex agent image against a stub gateway: the image's own entrypoint runs
# op-codex-setup, and real codex-acp must then offer exactly the stub's models and tools.
# Usage: run.sh <image>. Needs python3 and a Docker engine; the container reaches the stub on
# the host through host.docker.internal.
set -u

image=${1:?usage: run.sh <image>}
here=$(cd "$(dirname "$0")" && pwd)
work=$(mktemp -d)
name="op-agent-live-$$"
token=dummy-run-token-not-a-secret-4f2a
timeout_s=${LIVECHECK_TIMEOUT:-180}
stub_pid=""
drive_pid=""
dog_pid=""
status=1

cleanup() {
	[ -n "$dog_pid" ] && kill "$dog_pid" 2>/dev/null
	[ -n "$stub_pid" ] && kill "$stub_pid" 2>/dev/null
	docker rm -f "$name" >/dev/null 2>&1
	if [ "$status" != 0 ]; then
		echo "--- stub log ---" >&2
		cat "$work/stub.log" >&2 2>/dev/null
		echo "--- container stderr ---" >&2
		cat "$work/agent.err" >&2 2>/dev/null
	fi
	[ -n "${KEEP:-}" ] && echo "kept $work" >&2 || rm -rf "$work"
}
trap cleanup EXIT
trap 'exit 130' INT TERM

mkdir "$work/bodies"
: >"$work/stub.log"
python3 -I "$here/stub.py" "$work/port" "$work/stub.log" "$work/bodies" &
stub_pid=$!
n=0
while [ ! -s "$work/port" ]; do
	n=$((n + 1))
	if [ "$n" -gt 100 ] || ! kill -0 "$stub_pid" 2>/dev/null; then
		echo "run.sh: the stub did not start" >&2
		exit 1
	fi
	sleep 0.1
done
port=$(cat "$work/port")

python3 -I "$here/drive.py" "$image" "$name" "$port" "$work/bodies" "$work/agent.err" "$token" &
drive_pid=$!
# A hang fails the run instead of stalling CI.
(
	sleep "$timeout_s" &
	trap 'kill $!; exit 0' TERM
	wait $!
	echo "run.sh: live check timed out after ${timeout_s}s" >&2
	docker rm -f "$name" >/dev/null 2>&1
	kill "$drive_pid" 2>/dev/null
) >/dev/null &
dog_pid=$!
wait "$drive_pid"
status=$?
exit "$status"
