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
token=dummy-run-token-not-a-secret-4f2a
timeout_s=${LIVECHECK_TIMEOUT:-180}
stub_pid=""
drive_pid=""
dog_pid=""
name=""
status=1

cleanup() {
	[ -n "$dog_pid" ] && kill "$dog_pid" 2>/dev/null
	[ -n "$drive_pid" ] && kill "$drive_pid" 2>/dev/null
	[ -n "$stub_pid" ] && kill "$stub_pid" 2>/dev/null
	[ -n "$name" ] && docker rm -f "$name" "$name-b" >/dev/null 2>&1
	if [ "$status" != 0 ]; then
		echo "--- stub log ---" >&2
		cat "$work/stub.log" >&2 2>/dev/null
		echo "--- container stderr ---" >&2
		cat "$work/agent.err" >&2 2>/dev/null
		cat "$work/agent.err.b" >&2 2>/dev/null
	fi
	[ -n "${KEEP:-}" ] && echo "kept $work" >&2 || rm -rf "$work"
}
trap cleanup EXIT
trap 'exit 130' INT TERM

# run_case <case> <features-json>: one stub, one container, one drive.py run (the resume case:
# two containers, one resume.py run). The timeout covers
# each case, so a hang fails the run instead of stalling CI.
run_case() {
	case_name=$1 features=$2
	name="op-agent-live-$$-$case_name"
	rm -rf "$work/bodies" "$work/port" "$work/stub.log" "$work/agent.err" "$work/agent.err.b"
	mkdir "$work/bodies"
	: >"$work/stub.log"
	python3 -I "$here/stub.py" "$work/port" "$work/stub.log" "$work/bodies" "$features" &
	stub_pid=$!
	n=0
	while [ ! -s "$work/port" ]; do
		n=$((n + 1))
		if [ "$n" -gt 100 ] || ! kill -0 "$stub_pid" 2>/dev/null; then
			echo "run.sh: the stub did not start" >&2
			return 1
		fi
		sleep 0.1
	done
	port=$(cat "$work/port")

	if [ "$case_name" = resume ]; then
		python3 -I "$here/resume.py" "$image" "$name" "$port" "$work/bodies" "$work/agent.err" "$token" "$work/stub.log" &
	else
		python3 -I "$here/drive.py" "$image" "$name" "$port" "$work/bodies" "$work/agent.err" "$token" "$case_name" &
	fi
	drive_pid=$!
	(
		sleep "$timeout_s" 2>/dev/null &
		trap 'kill $!; exit 0' TERM
		wait $!
		echo "run.sh: live check timed out after ${timeout_s}s" >&2
		docker rm -f "$name" "$name-b" >/dev/null 2>&1
		kill "$drive_pid" 2>/dev/null
	) >/dev/null &
	dog_pid=$!
	wait "$drive_pid"
	rc=$?
	kill "$dog_pid" 2>/dev/null
	kill "$stub_pid" 2>/dev/null
	dog_pid="" stub_pid="" drive_pid=""
	docker rm -f "$name" "$name-b" >/dev/null 2>&1
	return "$rc"
}

run_case both '{"image_generation": true, "web_search": true}' || exit 1
run_case search '{"image_generation": false, "web_search": true}' || exit 1
run_case resume '{"image_generation": false, "web_search": false}' || exit 1
status=0
