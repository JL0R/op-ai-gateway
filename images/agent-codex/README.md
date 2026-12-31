# Codex reference agent image

The reference image for gateway agent workloads: `codex-acp` (ACP over stdio) with `git`,
started by `entrypoint.sh`. The gateway runs it as a workload instance and talks ACP to it
through the relay.

## Pins

- Base image: `node:24.24.0-slim` (Node 24 LTS), digest
  `sha256:57701ab7c5e907b8a28c043c4ae5dad66156fc2016bc05602f07d688cf2c0202` (the manifest
  list digest, looked up on the Docker Hub registry API on 2026-12-21).
- `@agentclientprotocol/codex-acp` **2.16.1**, exactly. Its `CODEX_CONFIG` behaviour is what
  the gateway relies on; bump it only together with a re-check of that behaviour.
- Runs as the non-root `node` user; `/workspace` belongs to it.

To refresh the base image, resolve the tag with a token from `auth.docker.io` and read the
`Docker-Content-Digest` header of a request to
`registry-1.docker.io/v2/library/node/manifests/<tag>`, then update the `FROM` line and this
file.

## Entrypoint contract

`entrypoint.sh` reads the instance environment the gateway sets:

| Variable | Meaning |
| --- | --- |
| `OP_GATEWAY_URL` | Gateway URL: the origin of the public URL, without the portal path. The run token is sent to this URL only. |
| `OP_RUN_TOKEN` | The session's run token. |
| `OP_GIT_URL` | Repository URL, normally a gateway git-broker URL (`<gateway>/git/<host>/<path>`). Optional. |
| `OP_GIT_REF` | Branch, tag or commit. Optional. |
| `OP_GIT_DEPTH` | Clone depth, default `1`; `0` clones the full history. |
| `CODEX_CONFIG` | Codex config document built by the gateway (MCP server, tool timeout). |
| `AGENT_REPO_DIR` | Checkout directory, default `/workspace/repo` (tests override it). |

Behaviour:

1. An existing `/workspace/repo` checkout (a directory with `.git`) is kept; nothing is
   cloned. Its stored git header is replaced with the current run token (step 3).
2. Otherwise `OP_GIT_URL` is cloned at `OP_GIT_REF` with `--depth 1` (a ref that `--branch`
   cannot take, such as a commit, is fetched explicitly). The ref is bound to `--branch=` or
   follows `--end-of-options`, so a ref like `--upload-pack=...` is never read as an option;
   the gateway refuses refs beginning with `-` anyway. During the clone, git's extra header
   `http.<OP_GATEWAY_URL>/.extraHeader = Authorization: Bearer <run token>` is passed through
   git's environment config, so it is scoped to the gateway URL, never reaches another host,
   and never shows in a process list.
   - The clone goes into a fresh `mktemp -d` directory beside the target and is moved into
     place when it succeeds. Only that temporary directory is ever deleted.
   - A `/workspace/repo` that holds anything but no `.git` (for example after an agent ran
     `rm -rf .git`) is never cloned over or deleted: the start fails with a stderr line and
     the `_op/startup` failure below.
3. After the clone the same scoped header is stored in the repository's local config
   (`.git/config`), so the agent's own `git fetch`, `pull` and `push` reach the git broker
   too. It is written with the shell's `printf` builtin, not through argv. The run token
   therefore sits on the container's disk; it is session-bound, address-bound and already in
   the process environment.
4. Without `OP_GIT_URL` only the empty workspace directory is created.
5. On a clone failure the script writes exactly one line to stdout and exits 3:
   `{"jsonrpc":"2.0","method":"_op/startup","params":{"phase":"clone","ok":false,"reason":"..."}}`.
   The hub ends the session with `clone_failed`.
6. On success it `exec`s `codex-acp` from `/workspace/repo`.

stdout carries ACP only: the entrypoint writes nothing else to it, and all diagnostics go to
stderr.

## Tests

`make test-agent-image-entrypoint` runs `entrypoint_test.sh` (POSIX sh, stub `git` and
`codex-acp`). It does not build the image. One case runs the host's real `git` against a
loopback Python HTTP server and checks that a `git fetch` the agent runs after the start
sends the scoped header; it is skipped when `git` or `python3` is missing, unless
`REQUIRE_REAL_GIT=1` is set, which makes the skip a failure.

CI (job `agent-image`) builds the image, runs this test inside it under dash (where the
real-git case skips, the image has no `python3`), runs it again on the runner host with
`REQUIRE_REAL_GIT=1`, and checks that `codex-acp` answers an ACP `initialize` with version
`2.16.1`.

## Using it from an editor: `op-acp`

`make op-acp` builds `bin/op-acp`, a bridge from an editor's stdio ACP to the gateway's
`/acp/<agent-slug>` WebSocket. Give it the endpoint URL (`https://` or `wss://`; `http://` and
`ws://` only for a loopback host, since they would send the token in clear) and an API token
with agent access in `OP_ACP_TOKEN`:

```sh
OP_ACP_TOKEN=<api token> op-acp https://gateway.example/acp/codex
```

In Zed (`agent_servers`) and in JetBrains' custom agent settings, set the command to the
`op-acp` binary, the URL as its argument and `OP_ACP_TOKEN` in the environment.
