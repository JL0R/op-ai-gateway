#!/bin/sh
# SPDX-License-Identifier: AGPL-3.0-only
# Copyright (C) 2026 OnPrem AI Gateway contributors
#
# Entrypoint of the Codex reference agent image (spec §2).
#
# The gateway's relay carries stdout only, so this script writes nothing to stdout except the
# single _op/startup failure line; every diagnostic goes to stderr. On success it exec's
# codex-acp, which then owns stdin/stdout. Before that, agent_setup runs op-codex-setup (model
# catalog and features); its output goes to stderr and a failure never stops the start.
#
# Environment (set by the gateway for every instance):
#   OP_GATEWAY_URL  public gateway URL; the run token is sent to this host only
#   OP_RUN_TOKEN    the session's run token
#   OP_GIT_URL      repository URL, normally a gateway git-broker URL (optional)
#   OP_GIT_REF      branch, tag or commit to check out (optional)
#   OP_GIT_DEPTH    clone depth, default 1; 0 clones the full history
#   AGENT_REPO_DIR  checkout directory, default /workspace/repo
#   OP_WORKSPACE_DIR  set when the instance has synced areas; the agent starts there when the
#                   session has no repository
#   OP_REPO_DIR, OP_WORKTREE_DIR, OP_BRANCH  set (with OP_GIT_URL) when the repository lives in
#                   a shared area: it is cloned there once, and every session works in its own
#                   git worktree on its own branch. The broker bearer then stays in the
#                   process environment and is never written to the shared repository config.

repo_dir=${AGENT_REPO_DIR:-/workspace/repo}
shared_repo=0
if [ -n "${OP_REPO_DIR:-}" ] && [ -n "${OP_GIT_URL:-}" ]; then
	repo_dir=$OP_REPO_DIR
	shared_repo=1
fi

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

# export_git_auth: the scoped bearer in git's environment config (never argv, so ps cannot
# show it): git sends it to the gateway URL only.
export_git_auth() {
	GIT_CONFIG_COUNT=1
	GIT_CONFIG_KEY_0="http.$gateway/.extraHeader"
	GIT_CONFIG_VALUE_0="Authorization: Bearer $OP_RUN_TOKEN"
	GIT_TERMINAL_PROMPT=0
	export GIT_CONFIG_COUNT GIT_CONFIG_KEY_0 GIT_CONFIG_VALUE_0 GIT_TERMINAL_PROMPT
}

# git_config_retry <repo> <key> <value>: concurrent sessions may hold the config lock.
git_config_retry() {
	n=0
	while [ "$n" -lt 5 ]; do
		git -C "$1" config "$2" "$3" >&2 && return 0
		n=$((n + 1))
		sleep 0.2
	done
	return 1
}

# agent_setup: writes the Codex catalog and feature flags for this session (op-codex-setup).
# It needs the gateway URL and the run token, which it reads from the environment (never
# argv). Its stdout is folded into stderr, and a failure never stops the start: Codex then
# runs with the previous catalog or its bundled one.
agent_setup() {
	[ -n "${OP_GATEWAY_URL:-}" ] && [ -n "${OP_RUN_TOKEN:-}" ] || return 0
	op-codex-setup >&2
	setup_status=$?
	if [ "$setup_status" != 0 ]; then
		echo "entrypoint: op-codex-setup failed (status $setup_status); starting anyway" >&2
	fi
	return 0
}

if [ -d "$repo_dir/.git" ]; then
	echo "entrypoint: keeping the existing repository in $repo_dir" >&2
	kept_repo=1
	if [ -n "${OP_GIT_URL:-}" ] && [ -n "$gateway" ] && [ -n "${OP_RUN_TOKEN:-}" ]; then
		if [ "$shared_repo" = 1 ]; then export_git_auth; else persist_header "$repo_dir"; fi
	fi
elif [ -n "${OP_GIT_URL:-}" ]; then
	[ -n "${OP_GATEWAY_URL:-}" ] || fail "OP_GATEWAY_URL is not set"
	[ -n "${OP_RUN_TOKEN:-}" ] || fail "OP_RUN_TOKEN is not set"
	depth=${OP_GIT_DEPTH:-1}
	[ "$shared_repo" = 1 ] && depth=${OP_GIT_DEPTH:-0}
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
	export_git_auth
	# Every clone attempt goes into a fresh directory this script created beside the target;
	# only that directory is ever deleted, and a finished clone is moved into place.
	tmp=$(mktemp -d "$parent/.opclone-XXXXXX") || fail "cannot create a clone directory"
	clone_repo "$OP_GIT_URL" "${OP_GIT_REF:-}" "$depth" "$tmp"
	status=$?
	if [ "$status" != 0 ] && [ -n "${OP_GIT_REF:-}" ]; then
		# The ref may be a commit: retry as an explicit fetch. The reported status stays
		# the clone's, the first and usually the telling failure.
		rm -rf "$tmp"
		tmp=$(mktemp -d "$parent/.opclone-XXXXXX") || fail "cannot create a clone directory"
		if fetch_ref "$OP_GIT_URL" "$OP_GIT_REF" "$depth" "$tmp"; then status=0; fi
	fi
	if [ "$status" != 0 ]; then
		rm -rf "$tmp"
		fail "clone failed: git exited with status $status"
	fi
	# Another session may have cloned into the shared area while this clone ran: its
	# repository wins, this clone is discarded.
	if [ "$shared_repo" = 1 ] && [ -d "$repo_dir/.git" ]; then
		rm -rf "$tmp"
		echo "entrypoint: $repo_dir was cloned by another session; keeping it" >&2
		clone_lost=1
	fi
	# An empty target directory may already exist (an earlier mkdir, or a mount point that
	# cannot be replaced): the clone's entries move into it, and it is re-checked as still
	# empty first. Otherwise the whole clone directory is renamed into place.
	if [ "${clone_lost:-0}" = 1 ]; then
		:
	elif [ -d "$repo_dir" ]; then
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
	elif [ -e "$repo_dir/${tmp##*/}" ]; then
		# A concurrent session created the target between the check and the move: mv
		# put the clone inside it instead of replacing it. Discard our copy.
		rm -rf "${repo_dir:?}/${tmp##*/}"
		if [ -d "$repo_dir/.git" ]; then
			echo "entrypoint: $repo_dir was cloned by another session; keeping it" >&2
		else
			fail "workspace directory changed during the clone"
		fi
	fi
	if [ "$shared_repo" != 1 ]; then
		persist_header "$repo_dir"
		unset GIT_CONFIG_COUNT GIT_CONFIG_KEY_0 GIT_CONFIG_VALUE_0
	fi
elif [ -n "${OP_WORKSPACE_DIR:-}" ]; then
	# Areas but no repository: the agent starts at the top of its areas (spec §6.5).
	cd "$OP_WORKSPACE_DIR" || fail "cannot enter the workspace directory"
	agent_setup
	exec codex-acp
else
	mkdir -p "$repo_dir" || fail "cannot create the workspace directory"
fi

if [ "$shared_repo" = 1 ]; then
	[ -n "${OP_WORKTREE_DIR:-}" ] && [ -n "${OP_BRANCH:-}" ] || fail "OP_WORKTREE_DIR or OP_BRANCH is not set"
	# Several sessions share this repository through the sync: no background gc, maintenance
	# or fsmonitor (they would rewrite objects other copies are syncing), and the session
	# worktrees stay out of the main checkout's status.
	git_config_retry "$repo_dir" gc.auto 0 || fail "cannot configure the shared repository"
	git_config_retry "$repo_dir" maintenance.auto false || fail "cannot configure the shared repository"
	git_config_retry "$repo_dir" core.fsmonitor false || fail "cannot configure the shared repository"
	if [ -d "$repo_dir/.git/info" ] && ! grep -qx '/.worktrees/' "$repo_dir/.git/info/exclude" 2>/dev/null; then
		echo '/.worktrees/' >>"$repo_dir/.git/info/exclude"
	fi
	if [ ! -e "$OP_WORKTREE_DIR" ]; then
		# A kept repository may be behind the origin (another session cloned it earlier):
		# fetch first; a failure is logged and the start goes on from the local state.
		if [ "${kept_repo:-0}" = 1 ]; then
			git_quiet -C "$repo_dir" fetch origin || echo "entrypoint: fetch failed; starting from the local repository" >&2
		fi
		# This session's own registration may outlive its directory and would block the add.
		# Only that one is removed, found by the gitdir it points at: a global prune would
		# also delete the registration of another host's session whose directory has not
		# synced here yet.
		# git records the physical path, so the parent is resolved before comparing.
		mkdir -p "${OP_WORKTREE_DIR%/*}" 2>/dev/null
		own_gitdir="$(cd "${OP_WORKTREE_DIR%/*}" 2>/dev/null && pwd -P)/${OP_WORKTREE_DIR##*/}/.git"
		for reg in "$repo_dir"/.git/worktrees/*/gitdir; do
			[ -f "$reg" ] || continue
			recorded=$(cat "$reg" 2>/dev/null)
			if [ "$recorded" = "$OP_WORKTREE_DIR/.git" ] || [ "$recorded" = "$own_gitdir" ]; then
				rm -rf "${reg%/gitdir}"
			fi
		done
		if git -C "$repo_dir" show-ref --verify --quiet "refs/heads/$OP_BRANCH"; then
			# An ended session's branch outlives its worktree directory: it is checked out
			# again as it is, so a resumed session finds its commits.
			git_quiet -C "$repo_dir" worktree add "$OP_WORKTREE_DIR" "$OP_BRANCH" \
				|| fail "cannot create the session worktree"
		else
			# The start point is resolved to a commit first, so a ref beginning with "-" is
			# never parsed as an option; the fetched origin branch is preferred over the clone's.
			ref=${OP_GIT_REF:-HEAD}
			start=$(git -C "$repo_dir" rev-parse --verify --quiet "refs/remotes/origin/$ref^{commit}" 2>/dev/null) \
				|| start=$(git -C "$repo_dir" rev-parse --verify --quiet --end-of-options "$ref^{commit}" 2>/dev/null) \
				|| fail "cannot resolve the repository ref"
			git_quiet -C "$repo_dir" worktree add -B "$OP_BRANCH" "$OP_WORKTREE_DIR" "$start" \
				|| fail "cannot create the session worktree"
		fi
	fi
	cd "$OP_WORKTREE_DIR" || fail "cannot enter the session worktree"
	agent_setup
	exec codex-acp
fi

cd "$repo_dir" || fail "cannot enter the workspace directory"
agent_setup
exec codex-acp
