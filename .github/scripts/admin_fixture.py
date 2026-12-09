#!/usr/bin/env python3
"""Run the real adapter against a local fake upstream and a prefix proxy.

Standard library only. All credentials below are public test values, and the
adapter receives an explicit loopback OPENAI_BASE_URL in an isolated environment.

  go build -o /tmp/decision-adaptor ./cmd/adapter
  python3 .github/scripts/admin_fixture.py --binary /tmp/decision-adaptor \
      --host 0.0.0.0 --port 18081 --seed-demo
  python3 .github/scripts/admin_fixture.py --binary /tmp/decision-adaptor --self-test
"""

from __future__ import annotations

import argparse
import html
import http.client
import json
import os
from pathlib import Path
import signal
import socket
import subprocess
import tempfile
import threading
import time
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer
from urllib.parse import parse_qs, urlsplit


ADMIN_KEY = "fixture-admin-only-000000000000000000000000"
ADAPTER_KEY = "fixture-adapter-only-000000000000000000000"
UPSTREAM_KEYS = ["fixture-openai-only-key-1", "fixture-openai-only-key-2", "fixture-openai-only-key-3"]
SUB2_TOKEN = "fixture-sub2-token-is-not-a-management-credential"
MODEL = "gpt-5.4-nano"
PREFIX = "/decision-adaptor"
RATE_LIMIT_INPUT = "__fixture_429__"
AUTH_FAILURE_INPUT = "__fixture_401__"
AUDIT_TEXT = "fixture-private-audit-text-must-not-appear-in-metadata"
AUDIT_RULE = "fixture-private-instruction-must-not-appear-in-metadata"


def http_request(base_url, path, method="GET", token=None, body=None):
    """Return status, headers and bytes without redirects or environment proxies."""
    parsed = urlsplit(base_url)
    if parsed.scheme != "http":
        raise ValueError("The fixture accepts only explicit HTTP test endpoints")
    headers = {}
    data = None
    if token is not None:
        headers["Authorization"] = "Bearer " + token
    if body is not None:
        data = json.dumps(body, ensure_ascii=False).encode()
        headers["Content-Type"] = "application/json"
    connection = http.client.HTTPConnection(parsed.hostname, parsed.port, timeout=10)
    try:
        connection.request(method, parsed.path.rstrip("/") + path, data, headers)
        response = connection.getresponse()
        return response.status, dict(response.getheaders()), response.read()
    finally:
        connection.close()


def request_json(base_url, path, method="GET", token=None, body=None, expected=200):
    status, headers, data = http_request(base_url, path, method, token, body)
    if status != expected:
        raise AssertionError(f"{method} {path.split('?')[0]} returned {status}, expected {expected}")
    return (json.loads(data) if data else None), headers


def audit_body(text=AUDIT_TEXT):
    return {"model": MODEL, "state": text,
            "questions": {"fixture_policy": {"type": "noul", "instructions": AUDIT_RULE}}}


def free_port():
    with socket.socket() as listener:
        listener.bind(("127.0.0.1", 0))
        return listener.getsockname()[1]


class QuietHandler(BaseHTTPRequestHandler):
    protocol_version = "HTTP/1.1"

    def log_message(self, _format, *_args):
        pass  # Never print request URLs, headers, or bodies, even in this fixture.

    def respond(self, status, body=b"", content_type="application/json", headers=None):
        if isinstance(body, dict):
            body = json.dumps(body).encode()
        self.send_response(status)
        self.send_header("Content-Type", content_type)
        self.send_header("Content-Length", str(len(body)))
        self.send_header("Cache-Control", "no-store")
        for name, value in (headers or {}).items():
            self.send_header(name, value)
        self.end_headers()
        if self.command != "HEAD":
            self.wfile.write(body)


class Fixture:
    def __init__(self, binary, host="127.0.0.1", port=0, artifacts=None):
        self.binary = Path(binary).resolve()
        self.host, self.port = host, port
        self.artifacts = Path(artifacts).resolve() if artifacts else None
        self.process = None
        self.servers = []
        self.threads = []
        self.calls = []
        self.lock = threading.Lock()
        self.private = None
        self.log = None

    def __enter__(self):
        try:
            self.start()
            return self
        except BaseException:
            self.close()
            raise

    def __exit__(self, *_args):
        self.close()

    def run_server(self, server):
        self.servers.append(server)
        thread = threading.Thread(target=server.serve_forever, daemon=True)
        self.threads.append(thread)
        thread.start()
        return server.server_address[1]

    def start(self):
        if not self.binary.is_file():
            raise ValueError("Build the adapter and pass its path using --binary")
        self.private = tempfile.TemporaryDirectory(prefix="decision-adaptor-ui-")
        self.data_dir = Path(self.private.name) / "data"
        self.data_dir.mkdir(mode=0o700)
        artifact_dir = self.artifacts or Path(self.private.name)
        artifact_dir.mkdir(parents=True, exist_ok=True)
        self.log = (artifact_dir / "adapter.log").open("w", encoding="utf-8")
        fixture = self

        class Upstream(QuietHandler):
            def do_POST(self):
                if self.path != "/v1/decisions":
                    self.respond(404, {"error": "unknown fixture endpoint"})
                    return
                payload = json.loads(self.rfile.read(int(self.headers.get("Content-Length", "0"))))
                credential = self.headers.get("Authorization", "").removeprefix("Bearer ")
                if not credential.startswith("fixture-openai-only-"):
                    self.respond(401, {"error": "fixture accepts only fake upstream credentials"})
                    return
                text = payload.get("input")
                status = 429 if text == RATE_LIMIT_INPUT else 401 if text == AUTH_FAILURE_INPUT else 200
                with fixture.lock:
                    fixture.calls.append({"status": status, "model": payload.get("model")})
                    request_id = "fixture-upstream-" + str(len(fixture.calls))
                if status != 200:
                    self.respond(status, {"error": "fake upstream failure"},
                                 headers={"X-Request-ID": request_id, "Retry-After": "120"})
                    return
                self.respond(200, {"model": payload["model"], "answers": [
                    {"name": question["name"], "type": "predicate", "probability": 0.125}
                    for question in payload["questions"]], "usage": {
                        "input_tokens": 37, "output_tokens": 5,
                        "input_tokens_details": {"cached_tokens": 3, "cache_write_tokens": 1}}},
                    headers={"X-Request-ID": request_id})

        upstream_port = self.run_server(ThreadingHTTPServer(("127.0.0.1", 0), Upstream))
        self.adapter_port = free_port()
        self.adapter_url = f"http://127.0.0.1:{self.adapter_port}"
        # Do not inherit actual API keys, proxy variables, or application settings.
        environment = {name: os.environ[name] for name in ("PATH", "SYSTEMROOT", "TMPDIR") if name in os.environ}
        environment.update({"LISTEN_ADDR": f"127.0.0.1:{self.adapter_port}",
                            "OPENAI_BASE_URL": f"http://127.0.0.1:{upstream_port}/v1",
                            "OPENAI_API_KEYS": json.dumps(UPSTREAM_KEYS),
                            "ADAPTER_API_KEY": ADAPTER_KEY, "ADMIN_API_KEY": ADMIN_KEY,
                            "OPENAI_MODEL": MODEL, "DATA_DIR": str(self.data_dir),
                            "LOG_LEVEL": "info", "LOG_FORMAT": "json"})
        self.process = subprocess.Popen([str(self.binary)], env=environment, stdout=self.log, stderr=self.log)
        deadline = time.monotonic() + 15
        while True:
            if self.process.poll() is not None:
                raise RuntimeError("Adapter exited during startup; inspect adapter.log")
            try:
                request_json(self.adapter_url, "/healthz")
                break
            except (OSError, http.client.HTTPException):
                if time.monotonic() >= deadline:
                    raise RuntimeError("Adapter did not become healthy")
                time.sleep(0.05)

        class Proxy(QuietHandler):
            def handle_request(self):
                path = urlsplit(self.path)
                if path.path == "/favicon.ico":
                    self.respond(204)
                    return
                if path.path == "/harness":
                    theme = parse_qs(path.query).get("theme", ["light"])[0]
                    theme = theme if theme in ("light", "dark") else "light"
                    source = PREFIX + "/admin?theme=" + theme + "&token=" + SUB2_TOKEN + "&user_id=42"
                    document = ("<!doctype html><html><head><meta charset=utf-8>"
                                "<meta name=viewport content='width=device-width,initial-scale=1'>"
                                "<title>Same-origin embedding fixture</title>"
                                "<style>html,body{margin:0;height:100%;width:100%}"
                                "iframe{display:block;border:0;width:100%;height:100vh}</style></head>"
                                "<body><iframe id=admin-frame title='审核管理' src='" + html.escape(source) +
                                "'></iframe></body></html>").encode()
                    self.respond(200, document, "text/html; charset=utf-8",
                                 {"Content-Security-Policy": "default-src 'self'; frame-src 'self'; style-src 'unsafe-inline'"})
                    return
                if not path.path.startswith(PREFIX + "/"):
                    self.respond(404, {"error": "unknown fixture endpoint"})
                    return
                target = self.path[len(PREFIX):]
                headers = {name: value for name, value in self.headers.items()
                           if name.lower() not in ("host", "connection", "transfer-encoding")}
                body = self.rfile.read(int(self.headers.get("Content-Length", "0")))
                connection = http.client.HTTPConnection("127.0.0.1", fixture.adapter_port, timeout=10)
                try:
                    connection.request(self.command, target, body or None, headers)
                    upstream = connection.getresponse()
                    data = upstream.read()
                    self.send_response(upstream.status)
                    for name, value in upstream.getheaders():
                        if name.lower() not in ("connection", "transfer-encoding", "content-length", "server", "date"):
                            self.send_header(name, value)
                    self.send_header("Content-Length", str(len(data)))
                    self.end_headers()
                    if self.command != "HEAD":
                        self.wfile.write(data)
                finally:
                    connection.close()

            do_GET = do_HEAD = do_POST = do_PATCH = do_DELETE = do_OPTIONS = handle_request

        proxy_port = self.run_server(ThreadingHTTPServer((self.host, self.port), Proxy))
        self.base_url = f"http://127.0.0.1:{proxy_port}"

    def audit(self, text=AUDIT_TEXT, expected=200):
        return request_json(self.base_url, PREFIX + "/v1/systemone", "POST", ADAPTER_KEY,
                            audit_body(text), expected=expected)

    def state(self):
        return request_json(self.base_url, PREFIX + "/admin/api/state", token=ADMIN_KEY)[0]

    def seed_demo(self):
        self.audit()
        self.audit()
        self.audit(RATE_LIMIT_INPUT, expected=429)
        self.audit(AUTH_FAILURE_INPUT, expected=502)
        self.audit()

    def close(self):
        for server in reversed(self.servers):
            server.shutdown()
            server.server_close()
        for thread in self.threads:
            thread.join(timeout=2)
        if self.process is not None and self.process.poll() is None:
            self.process.terminate()
            try:
                self.process.wait(timeout=10)
            except subprocess.TimeoutExpired:
                self.process.kill()
                self.process.wait(timeout=5)
        if self.log is not None:
            self.log.close()
        if self.private is not None:
            self.private.cleanup()


def self_test(fixture):
    assert (fixture.data_dir.stat().st_mode & 0o777) == 0o700
    status, headers, _ = http_request(fixture.base_url, PREFIX + "/admin?token=" + SUB2_TOKEN)
    assert status == 303 and headers["Location"] == "admin/"
    request_json(fixture.base_url, PREFIX + "/admin/api/state?token=" + ADMIN_KEY, expected=401)
    fixture.seed_demo()
    snapshot = fixture.state()
    assert snapshot["totals"]["requests"] == 5
    assert snapshot["totals"]["successes"] == 3
    assert snapshot["totals"]["failures"] == 2
    assert [key["status"] for key in snapshot["keys"]] == ["cooling_down", "auth_failed", "ready"]
    assert snapshot["totals"]["input_tokens"] == 111
    assert len(fixture.calls) == 5
    serialized = json.dumps(snapshot)
    for private in [ADMIN_KEY, ADAPTER_KEY, *UPSTREAM_KEYS, AUDIT_TEXT, AUDIT_RULE]:
        assert private not in serialized
    print("Fixture self-test passed: real adapter, prefix redirects, fake 200/429/401, private metadata.", flush=True)


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--binary", required=True, type=Path)
    parser.add_argument("--host", default="127.0.0.1")
    parser.add_argument("--port", type=int, default=18081)
    parser.add_argument("--artifacts", type=Path)
    parser.add_argument("--seed-demo", action="store_true")
    parser.add_argument("--self-test", action="store_true")
    args = parser.parse_args()
    stopped = threading.Event()
    for name in (signal.SIGINT, signal.SIGTERM):
        signal.signal(name, lambda *_args: stopped.set())
    with Fixture(args.binary, args.host, args.port, args.artifacts) as fixture:
        if args.self_test:
            self_test(fixture)
            return
        if args.seed_demo:
            fixture.seed_demo()
        print(json.dumps({"base_url": fixture.base_url, "admin_path": PREFIX + "/admin/",
                          "iframe_path": "/harness", "fake_admin_key": ADMIN_KEY}), flush=True)
        while not stopped.wait(1):
            if fixture.process.poll() is not None:
                raise RuntimeError("Adapter exited; inspect adapter.log")


if __name__ == "__main__":
    main()
