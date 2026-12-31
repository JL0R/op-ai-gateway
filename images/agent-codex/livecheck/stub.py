# SPDX-License-Identifier: AGPL-3.0-only
# Copyright (C) 2026 OnPrem AI Gateway contributors
"""Stub gateway for the agent image live check (run.sh).

Serves /v1/models, /v1/codex/features and a minimal /v1/responses SSE stream. Every request is
appended to a JSON-lines log; every /v1/responses body is saved as body-<n>.json next to it.
Usage: stub.py <portfile> <logfile> <bodydir> [features-json]. It binds 0.0.0.0 on a free port chosen by the
OS and writes the port to <portfile> once it listens."""
import itertools
import json
import os
import socketserver
import sys
import threading
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer

PORTFILE, LOG, BODYDIR = sys.argv[1], sys.argv[2], sys.argv[3]
lock = threading.Lock()
counter = itertools.count(1)

MODELS = {"object": "list", "data": [
    {"id": "local-qwen", "object": "model"},
    {"id": "gpt-6.3-astra", "object": "model"},
]}
# The field names the gateway's /v1/codex/features answers with.
FEATURES = json.loads(sys.argv[4]) if len(sys.argv) > 4 else {"image_generation": True, "web_search": True}


def sse(events):
    return "".join("event: %s\ndata: %s\n\n" % (e["type"], json.dumps(e)) for e in events).encode()


class Handler(BaseHTTPRequestHandler):
    def log_message(self, *args):
        pass

    def read_body(self):
        n = int(self.headers.get("Content-Length") or 0)
        return self.rfile.read(n) if n else b""

    def record(self, body):
        entry = {"method": self.command, "path": self.path,
                 "authorization": self.headers.get("Authorization")}
        if body:
            try:
                parsed = json.loads(body)
                entry["model"] = parsed.get("model")
                if self.path.startswith("/v1/responses"):
                    name = "body-%d.json" % next(counter)
                    with open(os.path.join(BODYDIR, name), "w") as f:
                        json.dump(parsed, f)
                    entry["body"] = name
            except ValueError:
                entry["raw"] = body[:200].decode(errors="replace")
        with lock, open(LOG, "a") as f:
            f.write(json.dumps(entry) + "\n")

    def send_json(self, code, obj):
        data = json.dumps(obj).encode()
        self.send_response(code)
        self.send_header("Content-Type", "application/json")
        self.send_header("Content-Length", str(len(data)))
        self.end_headers()
        self.wfile.write(data)

    def do_GET(self):
        self.record(b"")
        if self.path.startswith("/v1/models"):
            return self.send_json(200, MODELS)
        if self.path.startswith("/v1/codex/features"):
            return self.send_json(200, FEATURES)
        self.send_json(404, {"error": {"message": "not found"}})

    def do_POST(self):
        body = self.read_body()
        self.record(body)
        if not self.path.startswith("/v1/responses"):
            return self.send_json(404, {"error": {"message": "not found"}})
        data = sse([
            {"type": "response.created", "response": {"id": "resp_1"}},
            {"type": "response.output_item.done", "item": {
                "type": "message", "role": "assistant", "id": "msg_1",
                "content": [{"type": "output_text", "text": "ok"}]}},
            {"type": "response.completed", "response": {"id": "resp_1", "usage": {
                "input_tokens": 1, "output_tokens": 1, "total_tokens": 2,
                "input_tokens_details": {"cached_tokens": 0},
                "output_tokens_details": {"reasoning_tokens": 0}}}},
        ])
        self.send_response(200)
        self.send_header("Content-Type", "text/event-stream")
        self.send_header("Content-Length", str(len(data)))
        self.end_headers()
        self.wfile.write(data)


class Server(ThreadingHTTPServer):
    daemon_threads = True

    def server_bind(self):
        # Skip HTTPServer.server_bind: it resolves the FQDN, which hangs without DNS (macOS).
        socketserver.TCPServer.server_bind(self)
        self.server_port = self.server_address[1]


server = Server(("0.0.0.0", 0), Handler)
with open(PORTFILE + ".tmp", "w") as f:
    f.write(str(server.server_address[1]))
os.rename(PORTFILE + ".tmp", PORTFILE)
server.serve_forever()
