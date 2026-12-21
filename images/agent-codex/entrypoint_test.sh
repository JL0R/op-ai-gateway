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
grep -q -- "--branch main" "$log" || fail "clone without the ref: $(cat "$log")"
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
grep -q "^git " "$log" && fail "git was called for an existing repo: $(cat "$log")"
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

if [ "$failures" -ne 0 ]; then
	echo "$failures check(s) failed" >&2
	exit 1
fi
echo "entrypoint tests passed"
