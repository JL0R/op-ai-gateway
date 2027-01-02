#!/bin/sh
# SPDX-License-Identifier: AGPL-3.0-only
# Copyright (C) 2026 OnPrem AI Gateway contributors
#
# Tests entrypoint.sh with a stub git and a stub codex-acp on PATH. POSIX sh, no GNU-only
# flags, so it runs on macOS and Linux. It never builds or starts the Docker image.

here=$(cd "$(dirname "$0")" && pwd)
entry="$here/entrypoint.sh"
root=$(mktemp -d "${TMPDIR:-/tmp}/entrypoint-test.XXXXXX") || exit 1
trap 'rm -rf "$root"' EXIT INT TERM

failures=0
fail() { echo "FAIL: $1" >&2; failures=$((failures + 1)); }
mark=0
pass() { if [ "$failures" = "$mark" ]; then echo "ok: $1"; fi; mark=$failures; }

# new_case <name>: a fresh sandbox with stubs; sets $case, $bin, $repo, $log.
new_case() {
	case=$root/$1
	bin=$case/bin
	repo=$case/workspace/repo
	log=$case/git.log
	mkdir -p "$bin" "$case/workspace"
	: >"$log"
	cat >"$bin/git" <<STUB
#!/bin/sh
echo "git \$*" >>"$log"
echo "config0 \${GIT_CONFIG_KEY_0:-} => \${GIT_CONFIG_VALUE_0:-}" >>"$log"
echo "count \${GIT_CONFIG_COUNT:-}" >>"$log"
echo "prompt \${GIT_TERMINAL_PROMPT:-}" >>"$log"
echo "git progress on stdout"
if [ "\$1" = clone ] && [ "\${FAKE_GIT_FAIL_CLONE:-0}" != 0 ]; then
	echo "fatal: simulated clone failure" >&2
	exit "\$FAKE_GIT_FAIL_CLONE"
fi
if [ "\${FAKE_GIT_FAIL:-0}" != 0 ]; then
	echo "fatal: simulated failure" >&2
	exit "\$FAKE_GIT_FAIL"
fi
if [ "\$1" = clone ]; then
	for last in "\$@"; do :; done
	mkdir -p "\$last/.git"
fi
exit 0
STUB
	cat >"$bin/codex-acp" <<STUB
#!/bin/sh
echo "codex-acp started"
echo "CODEX_CONFIG=\${CODEX_CONFIG:-}" >"$case/codex.env"
echo "args: \$*" >>"$case/codex.env"
STUB
	chmod +x "$bin/git" "$bin/codex-acp"
}

# run_entry <extra env assignments...>: runs the entrypoint, sets $out, $err, $code.
run_entry() {
	out=$case/stdout
	err=$case/stderr
	env -i PATH="$bin:/usr/bin:/bin" HOME="$case" \
		AGENT_REPO_DIR="$repo" \
		OP_GATEWAY_URL="https://gw.example/" OP_RUN_TOKEN="opagt_secret" \
		OP_GIT_URL="https://gw.example/git/github.com/acme/app.git" OP_GIT_REF="main" \
		CODEX_CONFIG='{"x":1}' \
		"$@" sh "$entry" >"$out" 2>"$err"
	code=$?
}

# 1. clone failure: stdout is exactly one _op/startup line, exit 3.
new_case failure
run_entry FAKE_GIT_FAIL=128
want='{"jsonrpc":"2.0","method":"_op/startup","params":{"phase":"clone","ok":false,"reason":"clone failed: git exited with status 128"}}'
[ "$code" = 3 ] || fail "clone failure exit code = $code, want 3"
[ "$(cat "$out")" = "$want" ] || fail "clone failure stdout = $(cat "$out")"
[ "$(wc -l <"$out" | tr -d ' ')" = 1 ] || fail "clone failure must write exactly one stdout line"
[ -f "$case/codex.env" ] && fail "codex-acp ran after a failed clone"
grep -q opagt_secret "$out" "$err" && fail "run token leaked into output"
[ ! -d "$repo" ] || [ ! -d "$repo/.git" ] || fail "partial clone left behind"
pass "clone failure emits one _op/startup line and exits 3"

# 2. success: clone happens, nothing on stdout before codex-acp, which is exec'd.
new_case success
run_entry
[ "$code" = 0 ] || fail "success exit code = $code"
[ "$(cat "$out")" = "codex-acp started" ] || fail "success stdout = $(cat "$out")"
grep -q "^git clone .*--depth 1" "$log" || fail "clone without --depth 1: $(cat "$log")"
grep -q -- "--branch=main" "$log" || fail "clone without the ref: $(cat "$log")"
grep -q "https://gw.example/git/github.com/acme/app.git" "$log" || fail "clone without the url"
grep -q 'CODEX_CONFIG={"x":1}' "$case/codex.env" || fail "CODEX_CONFIG not passed through"
pass "success runs codex-acp with a silent stdout"

# 3. extra header only for the gateway URL, token not in argv.
grep -q "config0 http.https://gw.example/.extraHeader => Authorization: Bearer opagt_secret" "$log" \
	|| fail "extra header not scoped to the gateway url: $(cat "$log")"
grep -q "^count 1$" "$log" || fail "GIT_CONFIG_COUNT is not 1"
grep -q "^prompt 0$" "$log" || fail "GIT_TERMINAL_PROMPT is not 0"
grep "^git " "$log" | grep -q opagt_secret && fail "run token in git argv"
pass "extra header is scoped to the gateway url"

# 4. an existing repo is kept: no clone.
new_case existing
mkdir -p "$repo/.git"
run_entry
[ "$code" = 0 ] || fail "existing repo exit code = $code"
grep -q -E "^git (clone|init|fetch)" "$log" && fail "git cloned over an existing repo: $(cat "$log")"
[ "$(cat "$out")" = "codex-acp started" ] || fail "existing repo stdout = $(cat "$out")"
pass "an existing repo is kept"

# 5. OP_GIT_DEPTH=0 clones in full.
new_case fulldepth
run_entry OP_GIT_DEPTH=0
grep -q "^git clone" "$log" || fail "no clone"
grep -q -- "--depth" "$log" && fail "--depth passed with OP_GIT_DEPTH=0"
pass "OP_GIT_DEPTH=0 clones full history"

# 6. no repository: no git call, the workspace directory exists, codex-acp runs.
new_case norepo
run_entry OP_GIT_URL=
[ "$code" = 0 ] || fail "no repo exit code = $code"
grep -q "^git " "$log" && fail "git called without OP_GIT_URL"
[ -d "$repo" ] || fail "workspace directory missing"
pass "no repository: workspace created, no git"

# 7. a missing gateway url or token is a startup failure, not a hang.
new_case notoken
run_entry OP_RUN_TOKEN=
[ "$code" = 3 ] || fail "missing token exit code = $code"
grep -q '"ok":false' "$out" || fail "missing token stdout = $(cat "$out")"
pass "missing run token is a startup failure"

# 8. a non-empty workspace directory without .git is never touched: the start fails instead.
new_case nonempty
mkdir -p "$repo/work"
echo "precious" >"$repo/work/notes.txt"
run_entry
[ "$code" = 3 ] || fail "non-empty non-git dir exit code = $code, want 3"
[ "$(cat "$repo/work/notes.txt" 2>/dev/null)" = precious ] || fail "non-empty non-git dir was modified or deleted"
grep -q -E "^git (clone|init|fetch)" "$log" && fail "git ran over a non-empty non-git dir: $(cat "$log")"
grep -q "not empty" "$err" || fail "no clear stderr line for a non-empty dir: $(cat "$err")"
[ -f "$case/codex.env" ] && fail "codex-acp ran over a non-empty non-git dir"
pass "a non-empty directory without .git survives and the start fails"

# 9. the clone works in a fresh temp dir beside the target and leaves none behind.
new_case tempdir
mkdir -p "$repo"
run_entry
[ "$code" = 0 ] || fail "empty target dir exit code = $code"
[ -d "$repo/.git" ] || fail "clone did not land in the target dir"
grep "^git clone" "$log" | grep -q "/\.opclone-[A-Za-z0-9]*\$" || fail "clone temp dir is not named .opclone-*: $(cat "$log")"
grep "^git clone" "$log" | grep -q "$repo\$" && fail "clone wrote straight into the target: $(cat "$log")"
[ "$(ls -A "$case/workspace" | grep -v '^repo$')" = "" ] || fail "temp dir left behind: $(ls -A "$case/workspace")"
new_case tempdirfail
run_entry FAKE_GIT_FAIL=128
[ "$(ls -A "$case/workspace")" = "" ] || fail "failed clone left files: $(ls -A "$case/workspace")"
pass "clone goes through a temp dir beside the target"

# 10. a ref beginning with "-" is never parsed as an option.
new_case dashref
run_entry OP_GIT_REF="--upload-pack=touch $case/pwned" FAKE_GIT_FAIL_CLONE=128
grep "^git clone" "$log" | grep -q -- "--branch=--upload-pack" || fail "clone ref not bound to --branch: $(cat "$log")"
grep "^git clone" "$log" | grep -q -- "--end-of-options https://" || fail "clone without --end-of-options: $(cat "$log")"
grep "^git .*fetch" "$log" | grep -q -- "--end-of-options origin --upload-pack" \
	|| fail "fetch ref not after --end-of-options: $(cat "$log")"
pass "a ref beginning with - is not taken as an option"

# 11. the scoped header is persisted in the repo's config for the agent's later git calls,
# and the old one is unset before a kept repo gets the new one (stub git: case 12 checks the
# real config).
new_case persist
run_entry
grep -q '^\[http "https://gw.example/"\]' "$repo/.git/config" || fail "header section not persisted: $(cat "$repo/.git/config" 2>/dev/null)"
grep -q "extraHeader = Authorization: Bearer opagt_secret" "$repo/.git/config" || fail "header not persisted"
grep "^git " "$log" | grep -q opagt_secret && fail "run token in git argv while persisting"
run_entry OP_RUN_TOKEN=opagt_second
grep -q -- "config --local --unset-all http.https://gw.example/.extraHeader" "$log" || fail "old header not unset on a kept repo: $(cat "$log")"
pass "the scoped header is persisted in the repo config"

# 12. with real git: a fetch the agent runs after the start sends the header to the broker.
realgit=$(command -v git 2>/dev/null)
if [ -z "$realgit" ] || ! command -v python3 >/dev/null 2>&1; then
	# REQUIRE_REAL_GIT=1 (CI's host step) turns the skip into a failure, so a runner
	# without git or python3 cannot leave the case unrun.
	[ "${REQUIRE_REAL_GIT:-}" = 1 ] && fail "real-git fetch check needs git and python3 (REQUIRE_REAL_GIT=1)"
	echo "skip: real-git fetch check needs git and python3 on the host"
else
	new_case realfetch
	hdrlog=$case/headers.log
	portfile=$case/port
	python3 -I -c '
import http.server, sys
class H(http.server.BaseHTTPRequestHandler):
    def do_GET(self):
        with open(sys.argv[1], "a") as f:
            f.write("%s %s\n" % (self.path, self.headers.get("Authorization", "-")))
        self.send_response(404)
        self.end_headers()
    def log_message(self, *a):
        pass
s = http.server.HTTPServer(("127.0.0.1", 0), H)
with open(sys.argv[2] + ".tmp", "w") as f:
    f.write(str(s.server_port))
import os
os.rename(sys.argv[2] + ".tmp", sys.argv[2])
s.serve_forever()
' "$hdrlog" "$portfile" &
	srv=$!
	i=0
	while [ ! -s "$portfile" ] && [ "$i" -lt 50 ]; do sleep 0.1; i=$((i + 1)); done
	port=$(cat "$portfile" 2>/dev/null)
	# clone is simulated (a real init with origin set to the broker URL); everything else is real git.
	cat >"$bin/git" <<STUB
#!/bin/sh
if [ "\$1" = clone ]; then
	prev= last=
	for a in "\$@"; do prev=\$last; last=\$a; done
	"$realgit" init -q "\$last" >&2 && "$realgit" -C "\$last" remote add origin "\$prev"
	exit \$?
fi
exec "$realgit" "\$@"
STUB
	cat >"$bin/codex-acp" <<STUB
#!/bin/sh
env | grep -q -E '^GIT_CONFIG_(COUNT|KEY|VALUE)' && echo "GIT_CONFIG still set" >"$case/leak"
git fetch origin >"$case/fetch.out" 2>&1
echo "codex-acp started"
STUB
	chmod +x "$bin/git" "$bin/codex-acp"
	gw="http://127.0.0.1:$port"
	run_entry GIT_CONFIG_NOSYSTEM=1 OP_GATEWAY_URL="$gw/" OP_GIT_URL="$gw/git/github.com/acme/app.git"
	kill "$srv" 2>/dev/null
	wait "$srv" 2>/dev/null
	[ "$code" = 0 ] || fail "real-git start exit code = $code: $(cat "$err")"
	grep -q "^/git/github.com/acme/app.git/info/refs.* Bearer opagt_secret$" "$hdrlog" 2>/dev/null \
		|| fail "post-start fetch did not send the header: $(cat "$hdrlog" 2>/dev/null) / $(cat "$case/fetch.out" 2>/dev/null)"
	[ -f "$case/leak" ] && fail "GIT_CONFIG_* still in codex-acp's environment"
	pass "a post-start git fetch sends the scoped header"
	# A restart keeps the repo and replaces the header: exactly one value, the new token.
	[ "$("$realgit" -C "$repo" config --local --get-all "http.$gw/.extraHeader" | wc -l | tr -d ' ')" = 1 ] \
		|| fail "first start stored more than one header"
	run_entry GIT_CONFIG_NOSYSTEM=1 OP_GATEWAY_URL="$gw/" OP_GIT_URL="$gw/git/github.com/acme/app.git" \
		OP_RUN_TOKEN=opagt_second
	[ "$code" = 0 ] || fail "real-git restart exit code = $code: $(cat "$err")"
	[ "$("$realgit" -C "$repo" config --local --get-all "http.$gw/.extraHeader")" = "Authorization: Bearer opagt_second" ] \
		|| fail "kept repo header not replaced: $("$realgit" -C "$repo" config --local --get-all "http.$gw/.extraHeader")"
	pass "a kept repository gets exactly one, current header"
fi

# 13. repository inside a shared area (real git, a local bare repository): every session gets
# its own worktree and branch, the repository is cloned once, gc is off, and a clone that loses
# the race against another session is discarded.
if [ -n "$realgit" ]; then
	new_case shared
	src=$case/src
	bare=$case/origin.git
	"$realgit" init -q -b main "$src" && "$realgit" -C "$src" -c user.name=t -c user.email=t@t commit -q --allow-empty -m init \
		&& "$realgit" clone -q --bare "$src" "$bare" || fail "cannot prepare the local repository"
	rm -f "$bin/git" && ln -s "$realgit" "$bin/git"
	area=$case/area
	shared_repo=$area/me/repos/app
	run_shared() { # <session id> <extra env...>
		sid=$1
		shift
		out=$case/stdout.$sid
		err=$case/stderr.$sid
		env -i PATH="$bin:/usr/bin:/bin" HOME="$case" GIT_CONFIG_NOSYSTEM=1 \
			OP_GATEWAY_URL="https://gw.example/" OP_RUN_TOKEN="opagt_secret" \
			OP_GIT_URL="$bare" OP_GIT_REF=main OP_WORKSPACE_DIR="$area" \
			OP_REPO_DIR="$shared_repo" OP_WORKTREE_DIR="$shared_repo/.worktrees/$sid" OP_BRANCH="op/$sid" \
			"$@" sh "$entry" >"$out" 2>"$err"
		code=$?
	}
	cat >"$bin/codex-acp" <<STUB
#!/bin/sh
pwd >"$case/cwd.\$OP_BRANCH_TAG"
STUB
	chmod +x "$bin/codex-acp"
	run_shared s1 OP_BRANCH_TAG=s1
	[ "$code" = 0 ] || fail "shared start s1 exit = $code: $(cat "$err")"
	run_shared s2 OP_BRANCH_TAG=s2
	[ "$code" = 0 ] || fail "shared start s2 exit = $code: $(cat "$err")"
	[ "$(cd "$(cat "$case/cwd.s1")" && pwd -P)" = "$(cd "$shared_repo/.worktrees/s1" && pwd -P)" ] || fail "s1 did not start in its worktree: $(cat "$case/cwd.s1")"
	[ "$(cd "$(cat "$case/cwd.s2")" && pwd -P)" = "$(cd "$shared_repo/.worktrees/s2" && pwd -P)" ] || fail "s2 did not start in its worktree"
	[ "$("$realgit" -C "$shared_repo/.worktrees/s1" branch --show-current)" = op/s1 ] || fail "s1 branch wrong"
	[ "$("$realgit" -C "$shared_repo/.worktrees/s2" branch --show-current)" = op/s2 ] || fail "s2 branch wrong"
	[ "$("$realgit" -C "$shared_repo" worktree list | wc -l | tr -d ' ')" = 3 ] || fail "want main + two worktrees: $("$realgit" -C "$shared_repo" worktree list)"
	[ "$("$realgit" -C "$shared_repo" config gc.auto)" = 0 ] || fail "gc.auto is not 0"
	[ "$("$realgit" -C "$shared_repo" config maintenance.auto)" = false ] || fail "maintenance.auto is not false"
	[ "$("$realgit" -C "$shared_repo" config core.fsmonitor)" = false ] || fail "core.fsmonitor is not false"
	grep -q opagt_secret "$shared_repo/.git/config" && fail "run token written into the shared repository config"
	[ -z "$("$realgit" -C "$shared_repo" status --porcelain)" ] || fail "session worktrees show up in the main checkout status"
	: >"$case/marker"
	"$realgit" -C "$shared_repo" config entrypoint.test keep
	run_shared s2 OP_BRANCH_TAG=s2
	[ "$code" = 0 ] || fail "restart exit = $code: $(cat "$err")"
	[ "$("$realgit" -C "$shared_repo" config entrypoint.test)" = keep ] || fail "restart re-cloned the shared repository"
	grep -q "keeping the existing repository" "$err" || fail "restart did not keep the repository"
	pass "shared repository: one clone, a worktree and branch per session, gc off"

	# A kept repository is fetched before a new session's worktree, so it starts from the
	# current origin; a stale registered worktree does not block a restart.
	"$realgit" -C "$src" -c user.name=t -c user.email=t@t commit -q --allow-empty -m second \
		&& "$realgit" -C "$src" push -q "$bare" main || fail "cannot advance the origin"
	run_shared s4 OP_BRANCH_TAG=s4
	[ "$code" = 0 ] || fail "s4 exit = $code: $(cat "$err")"
	[ "$("$realgit" -C "$shared_repo/.worktrees/s4" rev-parse HEAD)" = "$("$realgit" -C "$bare" rev-parse main)" ] \
		|| fail "s4 did not start from the fetched origin"
	rm -rf "$shared_repo/.worktrees/s4"
	run_shared s4 OP_BRANCH_TAG=s4
	[ "$code" = 0 ] || fail "restart with a stale worktree registration exit = $code: $(cat "$err")"
	[ -d "$shared_repo/.worktrees/s4" ] || fail "s4 worktree not recreated"
	# A foreign session's registration whose directory is absent here (not synced yet) survives.
	mkdir -p "$shared_repo/.git/worktrees/foreign"
	printf '%s\n' "$shared_repo/.worktrees/foreign/.git" >"$shared_repo/.git/worktrees/foreign/gitdir"
	rm -rf "$shared_repo/.worktrees/s4"
	run_shared s4 OP_BRANCH_TAG=s4
	[ "$code" = 0 ] || fail "restart with a foreign registration exit = $code: $(cat "$err")"
	[ -f "$shared_repo/.git/worktrees/foreign/gitdir" ] || fail "a foreign worktree registration was pruned"
	[ -d "$shared_repo/.worktrees/s4" ] || fail "own worktree not replaced"
	# An ended session's branch survives its worktree directory: a restart checks the branch
	# out again instead of resetting it to the start point.
	run_shared s6 OP_BRANCH_TAG=s6
	[ "$code" = 0 ] || fail "s6 exit = $code: $(cat "$err")"
	"$realgit" -C "$shared_repo/.worktrees/s6" -c user.name=t -c user.email=t@t commit -q --allow-empty -m "session work" \
		|| fail "cannot commit in the s6 worktree"
	kept=$("$realgit" -C "$shared_repo/.worktrees/s6" rev-parse HEAD)
	rm -rf "$shared_repo/.worktrees/s6"
	run_shared s6 OP_BRANCH_TAG=s6
	[ "$code" = 0 ] || fail "restart of s6 exit = $code: $(cat "$err")"
	[ "$("$realgit" -C "$shared_repo/.worktrees/s6" rev-parse HEAD)" = "$kept" ] \
		|| fail "existing branch, missing worktree dir lost the branch's commits"
	[ "$("$realgit" -C "$shared_repo/.worktrees/s6" branch --show-current)" = op/s6 ] || fail "s6 branch wrong after restart"
	# A ref beginning with "-" is refused, not taken as an option.
	run_shared s5 OP_GIT_REF="--detach"
	[ "$code" = 3 ] || fail "dash ref exit = $code, want 3"
	[ ! -e "$shared_repo/.worktrees/s5" ] || fail "worktree created for a dash ref"
	pass "a kept shared repository is fetched, stale worktrees are pruned, an existing branch is kept, a dash ref is refused"

	# Race: another session finishes its clone between this clone and the move.
	new_case sharedrace
	src=$case/src
	bare=$case/origin.git
	"$realgit" init -q -b main "$src" && "$realgit" -C "$src" -c user.name=t -c user.email=t@t commit -q --allow-empty -m init \
		&& "$realgit" clone -q --bare "$src" "$bare" || fail "cannot prepare the local repository"
	area=$case/area
	shared_repo=$area/me/repos/app
	cat >"$bin/git" <<STUB
#!/bin/sh
"$realgit" "\$@" || exit \$?
if [ "\$1" = clone ] && [ ! -e "$shared_repo/.git" ]; then
	mkdir -p "$(dirname "$shared_repo")"
	"$realgit" clone -q "$bare" "$shared_repo" >&2
	echo winner >"$shared_repo/winner"
fi
STUB
	cat >"$bin/codex-acp" <<STUB
#!/bin/sh
exit 0
STUB
	chmod +x "$bin/git" "$bin/codex-acp"
	run_shared s3
	[ "$code" = 0 ] || fail "race start exit = $code: $(cat "$err")"
	[ -f "$shared_repo/winner" ] || fail "the other session's repository was replaced"
	[ -z "$(ls -A "$(dirname "$shared_repo")" | grep '^\.opclone-')" ] || fail "own clone left behind"
	[ -d "$shared_repo/.worktrees/s3" ] || fail "no worktree after losing the clone race"
	grep -q "cloned by another session" "$err" || fail "race not reported: $(cat "$err")"
	pass "a clone that loses the race is discarded and the existing repository is used"
else
	[ "${REQUIRE_REAL_GIT:-}" = 1 ] && fail "shared repository checks need git (REQUIRE_REAL_GIT=1)"
	echo "skip: shared repository checks need git on the host"
fi

# 14. areas without a repository: the agent starts in the workspace directory, no git call.
new_case areasnorepo
run_entry OP_GIT_URL= OP_WORKSPACE_DIR="$case/workspace"
[ "$code" = 0 ] || fail "areas without repo exit code = $code"
grep -q "^git " "$log" && fail "git called without OP_GIT_URL"
pass "areas without a repository start in the workspace directory"

# 15. op-codex-setup runs exactly once before codex-acp on every start path; a failing or
# chatty setup never stops the start or reaches stdout; without a token it is not called.
# with_setup <status> [stdout text]: stubs op-codex-setup and a codex-acp that share one
# sequence log ($case/seq), so the order is visible.
with_setup() {
	cat >"$bin/op-codex-setup" <<STUB
#!/bin/sh
echo setup >>"$case/seq"
echo "args: \$*" >>"$case/setup.args"
echo "token \${OP_RUN_TOKEN:-}" >>"$case/setup.env"
[ -n "$2" ] && echo "$2"
echo "setup note on stderr" >&2
exit $1
STUB
	cat >"$bin/codex-acp" <<STUB
#!/bin/sh
echo acp >>"$case/seq"
echo "codex-acp started"
STUB
	chmod +x "$bin/op-codex-setup" "$bin/codex-acp"
}
# want_once: exactly "setup" then "acp", stdout holds only codex-acp's line.
want_once() { # <label>
	[ "$code" = 0 ] || fail "$1: exit code = $code: $(cat "$err")"
	[ "$(cat "$case/seq" 2>/dev/null)" = "setup
acp" ] || fail "$1: want setup once, then codex-acp; got: $(cat "$case/seq" 2>/dev/null)"
	[ "$(cat "$out")" = "codex-acp started" ] || fail "$1: stdout = $(cat "$out")"
	grep -q "setup note on stderr" "$err" || fail "$1: setup's stderr not forwarded"
	grep -q opagt_secret "$case/setup.args" && fail "$1: run token in the setup's argv"
}

new_case setupfresh
with_setup 0
run_entry
want_once "fresh clone"
grep -q "token opagt_secret" "$case/setup.env" || fail "setup did not see OP_RUN_TOKEN in its environment"
pass "setup runs once before codex-acp after a fresh clone"

new_case setupkept
with_setup 0
mkdir -p "$repo/.git"
run_entry
want_once "kept repo"
pass "setup runs once before codex-acp on a kept repository"

new_case setupareas
with_setup 0
run_entry OP_GIT_URL= OP_WORKSPACE_DIR="$case/workspace"
want_once "workspace dir"
pass "setup runs once before codex-acp in the workspace directory"

new_case setupnorepo
with_setup 0
run_entry OP_GIT_URL=
want_once "no repository"
pass "setup runs once before codex-acp without a repository"

if [ -n "$realgit" ]; then
	new_case setupshared
	src=$case/src
	bare=$case/origin.git
	"$realgit" init -q -b main "$src" && "$realgit" -C "$src" -c user.name=t -c user.email=t@t commit -q --allow-empty -m init \
		&& "$realgit" clone -q --bare "$src" "$bare" || fail "cannot prepare the local repository"
	rm -f "$bin/git" && ln -s "$realgit" "$bin/git"
	with_setup 0
	area=$case/area
	out=$case/stdout
	err=$case/stderr
	env -i PATH="$bin:/usr/bin:/bin" HOME="$case" GIT_CONFIG_NOSYSTEM=1 \
		OP_GATEWAY_URL="https://gw.example/" OP_RUN_TOKEN="opagt_secret" \
		OP_GIT_URL="$bare" OP_GIT_REF=main OP_WORKSPACE_DIR="$area" \
		OP_REPO_DIR="$area/me/repos/app" OP_WORKTREE_DIR="$area/me/repos/app/.worktrees/s1" OP_BRANCH="op/s1" \
		sh "$entry" >"$out" 2>"$err"
	code=$?
	want_once "shared worktree"
	pass "setup runs once before codex-acp in a shared worktree"
fi

new_case setupfails
with_setup 1
run_entry
want_once "failing setup"
grep -q "entrypoint: op-codex-setup failed (status 1); starting anyway" "$err" || fail "no failure line on stderr: $(cat "$err")"
pass "a failing setup still starts codex-acp and says why on stderr"

new_case setupstdout
with_setup 0 "stray stdout from setup"
run_entry
want_once "setup writing to stdout"
grep -q "stray stdout from setup" "$err" || fail "setup's stdout not folded into stderr"
pass "setup's stdout never reaches the entrypoint's stdout"

new_case setupnotoken
with_setup 0
run_entry OP_RUN_TOKEN= OP_GIT_URL=
[ "$code" = 0 ] || fail "no token exit code = $code"
[ -f "$case/seq" ] && [ "$(cat "$case/seq")" = acp ] || fail "no token: want only codex-acp, got: $(cat "$case/seq" 2>/dev/null)"
pass "without OP_RUN_TOKEN setup is not called"

new_case setupnourl
with_setup 0
run_entry OP_GATEWAY_URL= OP_GIT_URL=
[ "$(cat "$case/seq" 2>/dev/null)" = acp ] || fail "no gateway url: want only codex-acp, got: $(cat "$case/seq" 2>/dev/null)"
pass "without OP_GATEWAY_URL setup is not called"

if [ "$failures" -ne 0 ]; then
	echo "$failures check(s) failed" >&2
	exit 1
fi
echo "entrypoint tests passed"
