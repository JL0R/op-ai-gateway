# SPDX-License-Identifier: AGPL-3.0-only
# Copyright (C) 2026 OnPrem AI Gateway contributors
"""ACP driver for the agent image live check (run.sh).

Runs the image over stdio (the entrypoint, so op-codex-setup runs for real), authenticates with the
gateway method, opens a session and sends one prompt on local-qwen, then one on gpt-6.3-astra
(same session). Then it asserts:
  1. the model option's values are exactly {local-qwen, gpt-6.3-astra};
  2. the stub saw a /v1/responses request for model local-qwen;
  3. the gpt-6.3-astra request's additional_tools text contains image_gen and web.run (only
     code-mode models list their tools there; local-qwen is a plain tool-mode catalog entry);
  4. the run token appears nowhere in the container's stderr.
Case "search" (stub features: web search only) asserts instead that the gpt-6.3-astra request has
web.run and no image_gen, which isolates supports_standalone_web_search.
Usage: drive.py <image> <container-name> <port> <bodydir> <stderr-file> <token> [both|search]"""
import glob
import json
import subprocess
import sys
import threading
import time

image, name, port, bodydir, errfile, token = sys.argv[1:7]
case = sys.argv[7] if len(sys.argv) > 7 else "both"
gateway = "http://host.docker.internal:%s" % port
WANT_MODELS = {"local-qwen", "gpt-6.3-astra"}
SESSION_MODEL = "local-qwen"
TOOLS_MODEL = "gpt-6.3-astra"

cmd = ["docker", "run", "-i", "--rm", "--name", name,
       "--add-host=host.docker.internal:host-gateway",
       "-e", "OP_GATEWAY_URL=" + gateway, "-e", "OP_RUN_TOKEN=" + token,
       "-e", "OP_CATALOG_ALLOW_HTTP=1", image]
errf = open(errfile, "w")
p = subprocess.Popen(cmd, stdin=subprocess.PIPE, stdout=subprocess.PIPE, stderr=errf, text=True, bufsize=1)

pending = {}
failures = []


def fail(msg):
    failures.append(msg)
    print("FAIL:", msg)


def reader():
    # Every stdout line must be a JSON-RPC message: the entrypoint's stdout carries only protocol
    # traffic (and the `_op/startup` failure line, itself a JSON-RPC message), so anything else is
    # a leak into the protocol stream and fails the check instead of being skipped.
    for line in p.stdout:
        try:
            msg = json.loads(line)
        except ValueError:
            fail("a non-JSON line on the container's stdout: %r" % line[:200])
            continue
        if not isinstance(msg, dict) or msg.get("jsonrpc") != "2.0":
            fail("a stdout line that is not a JSON-RPC message: %r" % line[:200])
            continue
        if "method" in msg and "id" in msg:  # a request from the agent: not supported here
            p.stdin.write(json.dumps({"jsonrpc": "2.0", "id": msg["id"], "error": {
                "code": -32601, "message": "not supported"}}) + "\n")
            p.stdin.flush()
        elif "id" in msg:
            pending[msg["id"]] = msg


threading.Thread(target=reader, daemon=True).start()
nid = [0]


def call(method, params, timeout=90):
    nid[0] += 1
    i = nid[0]
    p.stdin.write(json.dumps({"jsonrpc": "2.0", "id": i, "method": method, "params": params}) + "\n")
    p.stdin.flush()
    end = time.time() + timeout
    while time.time() < end:
        if i in pending:
            return pending.pop(i)
        if p.poll() is not None:
            return {"error": "agent exited with status %s during %s" % (p.returncode, method)}
        time.sleep(0.05)
    return {"error": "timeout in " + method}


def finish():
    try:
        p.stdin.close()
    except OSError:
        pass
    try:
        p.wait(timeout=10)
    except subprocess.TimeoutExpired:
        p.kill()
    errf.close()


def check_token_hygiene():
    with open(errfile) as f:
        if token in f.read():
            fail("the run token appears in the container's stderr")


def bail(msg):
    fail(msg)
    finish()
    check_token_hygiene()
    sys.exit(1)


init = call("initialize", {"protocolVersion": 1, "clientCapabilities": {
    "auth": {"_meta": {"gateway": True}}}, "clientInfo": {"name": "livecheck", "version": "0"}})
if "result" not in init:
    bail("initialize: %s" % init)
auth = call("authenticate", {"methodId": "gateway", "_meta": {"gateway": {
    "baseUrl": gateway + "/v1", "headers": {"Authorization": "Bearer " + token},
    "providerName": "op-ai-gateway"}}})
if "result" not in auth:
    bail("authenticate: %s" % auth)
s = call("session/new", {"cwd": "/workspace/repo", "mcpServers": []})
if "result" not in s:
    bail("session/new: %s" % s)
sid = s["result"]["sessionId"]

values = None
for opt in s["result"].get("configOptions") or []:
    if opt.get("id") == "model" or opt.get("category") == "model":
        values = [o.get("value") for o in opt.get("options", [])]
print("model option values:", values)
if values is None or set(values) != WANT_MODELS or len(values) != len(WANT_MODELS):
    fail("model option values %s, want exactly %s" % (values, sorted(WANT_MODELS)))

def prompt_on(model):
    sc = call("session/set_config_option", {"sessionId": sid, "configId": "model", "value": model})
    if "error" in sc:
        fail("set_config_option model=%s: %s" % (model, sc["error"]))
    r = call("session/prompt", {"sessionId": sid, "prompt": [{"type": "text", "text": "hi"}]}, timeout=120)
    print("prompt on %s:" % model, r.get("result", {}).get("stopReason") or r.get("error"))


prompt_on(SESSION_MODEL)
prompt_on(TOOLS_MODEL)
finish()

# Thread titles use a fixed model of their own; only the session model's request counts.
def requests_for(model):
    out = []
    for path in sorted(glob.glob(bodydir + "/body-*.json")):
        with open(path) as f:
            body = json.load(f)
        if body.get("model") == model:
            out.append(body)
    return out


if not requests_for(SESSION_MODEL):
    fail('the stub saw no /v1/responses request with "model":"%s"' % SESSION_MODEL)
tools_bodies = requests_for(TOOLS_MODEL)
if not tools_bodies:
    fail('the stub saw no /v1/responses request with "model":"%s"' % TOOLS_MODEL)
else:
    tools_text = json.dumps([i for b in tools_bodies for i in b.get("input", [])
                             if isinstance(i, dict) and i.get("type") == "additional_tools"])
    if "web.run" not in tools_text:
        fail("additional_tools text of the %s request lacks web.run" % TOOLS_MODEL)
    if case == "both" and "image_gen" not in tools_text:
        fail("additional_tools text of the %s request lacks image_gen" % TOOLS_MODEL)
    if case == "search" and "image_gen" in tools_text:
        fail("additional_tools text of the %s request has image_gen although image generation is off" % TOOLS_MODEL)

check_token_hygiene()

if failures:
    sys.exit(1)
print("OK (%s): model options, session model request, additional_tools, token hygiene" % case)
