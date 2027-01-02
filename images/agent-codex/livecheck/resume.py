# SPDX-License-Identifier: AGPL-3.0-only
# Copyright (C) 2026 OnPrem AI Gateway contributors
"""ACP driver for the resume case of the agent image live check (run.sh).

Container A (run token A) runs with a host directory bind-mounted as CODEX_HOME, opens a session
and takes a prompt carrying a marker; it then exits. Container B (run token B, the same
directory) must then:
  1. advertise agentCapabilities.loadSession in initialize;
  2. answer session/load with A's session id successfully;
  3. replay the marker as session updates during session/load;
  4. send the marker in the input of its next /v1/responses request once prompted;
  5. carry token B (never token A) on every request it makes to the gateway.
Like drive.py it requires stdout to be JSON-RPC only and the run tokens to stay out of stderr.
Usage: resume.py <image> <container-name> <port> <bodydir> <stderr-file> <token> <stub-log>
Container B is named <container-name>-b, its stderr goes to <stderr-file>.b and its token is
<token>-b."""
import glob
import json
import os
import shutil
import subprocess
import sys
import tempfile
import threading
import time

image, name, port, bodydir, errfile, token_a, stublog = sys.argv[1:8]
token_b = token_a + "-b"
gateway = "http://host.docker.internal:%s" % port
MARKER = "PINEAPPLE-4242"
CWD = "/workspace/repo"
failures = []


def fail(msg):
    failures.append(msg)
    print("FAIL:", msg)


class Agent:
    def __init__(self, cname, token, errpath, codexhome):
        self.token = token
        self.errpath = errpath
        cmd = ["docker", "run", "-i", "--rm", "--name", cname,
               "--add-host=host.docker.internal:host-gateway",
               "-v", codexhome + ":/home/node/.codex",
               "-e", "OP_GATEWAY_URL=" + gateway, "-e", "OP_RUN_TOKEN=" + token,
               "-e", "OP_CATALOG_ALLOW_HTTP=1", image]
        self.errf = open(errpath, "w")
        self.p = subprocess.Popen(cmd, stdin=subprocess.PIPE, stdout=subprocess.PIPE,
                                  stderr=self.errf, text=True, bufsize=1)
        self.pending, self.notes, self.nid = {}, [], 0
        threading.Thread(target=self.reader, daemon=True).start()

    def reader(self):
        # Every stdout line must be a JSON-RPC message (see drive.py).
        for line in self.p.stdout:
            try:
                msg = json.loads(line)
            except ValueError:
                fail("a non-JSON line on the container's stdout: %r" % line[:200])
                continue
            if not isinstance(msg, dict) or msg.get("jsonrpc") != "2.0":
                fail("a stdout line that is not a JSON-RPC message: %r" % line[:200])
                continue
            if "method" in msg and "id" in msg:  # a request from the agent: not supported here
                self.p.stdin.write(json.dumps({"jsonrpc": "2.0", "id": msg["id"], "error": {
                    "code": -32601, "message": "not supported"}}) + "\n")
                self.p.stdin.flush()
            elif "id" in msg:
                self.pending[msg["id"]] = msg
            else:
                self.notes.append(msg)

    def call(self, method, params, timeout=90):
        self.nid += 1
        i = self.nid
        self.p.stdin.write(json.dumps({"jsonrpc": "2.0", "id": i, "method": method, "params": params}) + "\n")
        self.p.stdin.flush()
        end = time.time() + timeout
        while time.time() < end:
            if i in self.pending:
                return self.pending.pop(i)
            if self.p.poll() is not None:
                return {"error": "agent exited with status %s during %s" % (self.p.returncode, method)}
            time.sleep(0.05)
        return {"error": "timeout in " + method}

    def handshake(self):
        init = self.call("initialize", {"protocolVersion": 1, "clientCapabilities": {
            "auth": {"_meta": {"gateway": True}}}, "clientInfo": {"name": "livecheck", "version": "0"}})
        if "result" not in init:
            return init, None
        auth = self.call("authenticate", {"methodId": "gateway", "_meta": {"gateway": {
            "baseUrl": gateway + "/v1", "headers": {"Authorization": "Bearer " + self.token},
            "providerName": "op-ai-gateway"}}})
        return init, auth

    def finish(self):
        try:
            self.p.stdin.close()
        except OSError:
            pass
        try:
            self.p.wait(timeout=15)
        except subprocess.TimeoutExpired:
            self.p.kill()
        self.errf.close()

    def check_token_hygiene(self, *tokens):
        with open(self.errpath) as f:
            text = f.read()
        for t in tokens:
            if t in text:
                fail("a run token appears in the container's stderr (%s)" % self.errpath)


def log_entries():
    out = []
    with open(stublog) as f:
        for line in f:
            out.append(json.loads(line))
    return out


def body_of(entry):
    with open(os.path.join(bodydir, entry["body"])) as f:
        return json.load(f)


def responses(entries):
    return [e for e in entries if e["path"].startswith("/v1/responses") and e.get("body")]


def bail(agent, msg):
    fail(msg)
    agent.finish()
    sys.exit(1)


codexhome = tempfile.mkdtemp(prefix="op-livecheck-codexhome-")
os.chmod(codexhome, 0o777)  # the container's user (uid 1000) writes into it
try:
    # --- run 1: a fresh container, a session whose thread holds the marker ---
    a = Agent(name, token_a, errfile, codexhome)
    init, auth = a.handshake()
    if auth is None or "result" not in auth:
        bail(a, "run 1 initialize/authenticate: %s" % (auth or init))
    s = a.call("session/new", {"cwd": CWD, "mcpServers": []})
    if "result" not in s:
        bail(a, "run 1 session/new: %s" % s)
    sid = s["result"]["sessionId"]
    r = a.call("session/prompt", {"sessionId": sid, "prompt": [{"type": "text", "text": "Remember the word %s." % MARKER}]}, timeout=120)
    print("run 1 prompt:", r.get("result", {}).get("stopReason") or r.get("error"))
    if "result" not in r:
        bail(a, "run 1 session/prompt: %s" % r)
    a.finish()
    a.check_token_hygiene(token_a, token_b)
    n_a = len(log_entries())

    # --- run 2: a NEW container, the same CODEX_HOME contents, another run token ---
    b = Agent(name + "-b", token_b, errfile + ".b", codexhome)
    init, auth = b.handshake()
    if auth is None or "result" not in auth:
        bail(b, "run 2 initialize/authenticate: %s" % (auth or init))
    if not init["result"].get("agentCapabilities", {}).get("loadSession"):
        fail("initialize does not advertise agentCapabilities.loadSession: %s" % init["result"].get("agentCapabilities"))
    load = b.call("session/load", {"sessionId": sid, "cwd": CWD, "mcpServers": []})
    print("session/load:", "ok" if "result" in load else load)
    if "result" not in load:
        fail("session/load of %s: %s" % (sid, load))
    elif MARKER not in json.dumps(b.notes):
        fail("the replay of session/load does not contain the marker")
    r = b.call("session/prompt", {"sessionId": sid, "prompt": [{"type": "text", "text": "Which word did I ask you to remember?"}]}, timeout=120)
    print("run 2 prompt:", r.get("result", {}).get("stopReason") or r.get("error"))
    if "result" not in r:
        fail("run 2 session/prompt: %s" % r)
    b.finish()
    b.check_token_hygiene(token_a, token_b)

    entries = log_entries()
    for e in entries[:n_a]:
        if e.get("authorization") != "Bearer " + token_a:
            fail("a run 1 request without token A: %s %s" % (e["method"], e["path"]))
    for e in entries[n_a:]:
        if e.get("authorization") != "Bearer " + token_b:
            fail("a run 2 request without token B: %s %s (%s)" % (e["method"], e["path"], e.get("authorization")))
    run2 = responses(entries[n_a:])
    if not run2:
        fail("the stub saw no /v1/responses request from run 2")
    elif not any(MARKER in json.dumps(body_of(e).get("input", [])) for e in run2):
        fail("no /v1/responses request of run 2 carries the marker in its input")
finally:
    shutil.rmtree(codexhome, ignore_errors=True)

if failures:
    sys.exit(1)
print("OK (resume): loadSession, session/load replay, marker in the next request, run 2 tokens, token hygiene")
