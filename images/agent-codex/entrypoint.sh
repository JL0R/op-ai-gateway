#!/bin/sh
# SPDX-License-Identifier: AGPL-3.0-only
# Copyright (C) 2026 OnPrem AI Gateway contributors
#
# Entrypoint of the Codex reference agent image (spec §2).
#
# The gateway's relay carries stdout only, so this script writes nothing to stdout except the
# single _op/startup failure line; every diagnostic goes to stderr. On success it exec's
# codex-acp, which then owns stdin/stdout.
#
# Environment (set by the gateway for every instance):
#   OP_GATEWAY_URL  public gateway URL; the run token is sent to this host only
#   OP_RUN_TOKEN    the session's run token
#   OP_GIT_URL      repository URL, normally a gateway git-broker URL (optional)
#   OP_GIT_REF      branch, tag or commit to check out (optional)
#   OP_GIT_DEPTH    clone depth, default 1; 0 clones the full history
#   AGENT_REPO_DIR  checkout directory, default /workspace/repo

repo_dir=${AGENT_REPO_DIR:-/workspace/repo}

# fail <reason>: the one stdout line the hub understands, then exit 3. Reasons are fixed
# strings built here, never a value taken from the environment.
fail() {
	printf '{"jsonrpc":"2.0","method":"_op/startup","params":{"phase":"clone","ok":false,"reason":"%s"}}\n' "$1"
	exit 3
}

# git_quiet runs git with its stdout folded into stderr.
git_quiet() { git "$@" >&2; }

# clone_repo <url> <ref> <depth> <dir>. The ref is bound to --branch= and the URL follows
# --end-of-options, so neither is ever parsed as an option.
clone_repo() {
	url=$1 ref=$2 depth=$3 dir=$4
	set -- clone
	[ "$depth" != 0 ] && set -- "$@" --depth "$depth"
	[ -n "$ref" ] && set -- "$@" "--branch=$ref"
	git_quiet "$@" --end-of-options "$url" "$dir"
}

# fetch_ref <url> <ref> <depth> <dir>: for refs `clone --branch` cannot take, such as a commit.
# The ref follows --end-of-options: a ref like --upload-pack=... stays a ref.
fetch_ref() {
	url=$1 ref=$2 depth=$3 dir=$4
	git_quiet init "$dir" || return 1
	git_quiet -C "$dir" remote add origin "$url" || return 1
	if [ "$depth" != 0 ]; then
		git_quiet -C "$dir" fetch --depth "$depth" --end-of-options origin "$ref" || return 1
	else
		git_quiet -C "$dir" fetch --end-of-options origin "$ref" || return 1
	fi
	git_quiet -C "$dir" checkout --detach FETCH_HEAD
}

# persist_header <dir>: stores the broker-scoped bearer in the repository's local config, so
# the agent's own later fetch, pull and push reach the git broker too (spec §2). The value is
# appended with the shell's printf builtin, never passed in argv, so ps cannot show it; an
# older value (a kept repository, a restarted instance) is removed first, so exactly one
# Authorization header goes out.
persist_header() {
	git -C "$1" config --local --unset-all "http.$gateway/.extraHeader" >/dev/null 2>&1
	printf '[http "%s/"]\n\textraHeader = Authorization: Bearer %s\n' "$gateway" "$OP_RUN_TOKEN" \
		>>"$1/.git/config" || fail "cannot store the git credentials"
}

gateway=${OP_GATEWAY_URL%/}

if [ -d "$repo_dir/.git" ]; then
	echo "entrypoint: keeping the existing repository in $repo_dir" >&2
	if [ -n "${OP_GIT_URL:-}" ] && [ -n "$gateway" ] && [ -n "${OP_RUN_TOKEN:-}" ]; then
		persist_header "$repo_dir"
	fi
elif [ -n "${OP_GIT_URL:-}" ]; then
	[ -n "${OP_GATEWAY_URL:-}" ] || fail "OP_GATEWAY_URL is not set"
	[ -n "${OP_RUN_TOKEN:-}" ] || fail "OP_RUN_TOKEN is not set"
	depth=${OP_GIT_DEPTH:-1}
	case $depth in
	'' | *[!0-9]*) fail "OP_GIT_DEPTH is not a number" ;;
	esac
	# A directory that holds anything but no .git may be the user's work (an agent that ran
	# rm -rf .git, say): it is never cloned over or deleted. The start fails instead.
	if [ -d "$repo_dir" ] && [ -n "$(ls -A "$repo_dir" 2>/dev/null)" ]; then
		echo "entrypoint: $repo_dir is not empty and holds no git repository; leaving it alone" >&2
		fail "workspace directory is not empty and holds no git repository"
	fi
	if [ -e "$repo_dir" ] && [ ! -d "$repo_dir" ]; then
		echo "entrypoint: $repo_dir exists and is not a directory; leaving it alone" >&2
		fail "workspace path is not a directory"
	fi
	parent=$(dirname "$repo_dir")
	mkdir -p "$parent" 2>/dev/null
	# The bearer goes in git's environment config (never argv, so ps cannot show it) and is
	# scoped to the gateway URL: git sends it to no other host.
	GIT_CONFIG_COUNT=1
	GIT_CONFIG_KEY_0="http.$gateway/.extraHeader"
	GIT_CONFIG_VALUE_0="Authorization: Bearer $OP_RUN_TOKEN"
	GIT_TERMINAL_PROMPT=0
	export GIT_CONFIG_COUNT GIT_CONFIG_KEY_0 GIT_CONFIG_VALUE_0 GIT_TERMINAL_PROMPT
	# Every clone attempt goes into a fresh directory this script created beside the target;
	# only that directory is ever deleted, and a finished clone is moved into place.
	tmp=$(mktemp -d "$parent/.clone.XXXXXX") || fail "cannot create a clone directory"
	clone_repo "$OP_GIT_URL" "${OP_GIT_REF:-}" "$depth" "$tmp"
	status=$?
	if [ "$status" != 0 ] && [ -n "${OP_GIT_REF:-}" ]; then
		# The ref may be a commit: retry as an explicit fetch. The reported status stays
		# the clone's, the first and usually the telling failure.
		rm -rf "$tmp"
		tmp=$(mktemp -d "$parent/.clone.XXXXXX") || fail "cannot create a clone directory"
		if fetch_ref "$OP_GIT_URL" "$OP_GIT_REF" "$depth" "$tmp"; then status=0; fi
	fi
	if [ "$status" != 0 ]; then
		rm -rf "$tmp"
		fail "clone failed: git exited with status $status"
	fi
	# An empty target directory may already exist (an earlier mkdir, or a mount point that
	# cannot be replaced): the clone's entries move into it, and it is re-checked as still
	# empty first. Otherwise the whole clone directory is renamed into place.
	if [ -d "$repo_dir" ]; then
		if [ -n "$(ls -A "$repo_dir" 2>/dev/null)" ]; then
			rm -rf "$tmp"
			echo "entrypoint: $repo_dir changed during the clone; leaving it alone" >&2
			fail "workspace directory is not empty and holds no git repository"
		fi
		for entry in "$tmp"/* "$tmp"/.[!.]* "$tmp"/..?*; do
			[ -e "$entry" ] || [ -L "$entry" ] || continue
			mv "$entry" "$repo_dir/" || fail "cannot move the clone into the workspace directory"
		done
		rmdir "$tmp"
	elif ! mv "$tmp" "$repo_dir"; then
		rm -rf "$tmp"
		fail "cannot move the clone into the workspace directory"
	fi
	persist_header "$repo_dir"
	unset GIT_CONFIG_COUNT GIT_CONFIG_KEY_0 GIT_CONFIG_VALUE_0
else
	mkdir -p "$repo_dir" || fail "cannot create the workspace directory"
fi

cd "$repo_dir" || fail "cannot enter the workspace directory"
exec codex-acp
