#!/usr/bin/env python3
"""Run the real adapter with a fake Sub2API, fake upstream and prefix proxy.

Standard library only. All credentials below are public test values, and the
adapter receives an explicit loopback OPENAI_BASE_URL in an isolated environment.

  go build -o /tmp/decision-adaptor ./cmd/adapter
  python3 .github/scripts/admin_fixture.py --binary /tmp/decision-adaptor \
      --host 0.0.0.0 --port 18081 --seed-demo
  python3 .github/scripts/admin_fixture.py --binary /tmp/decision-adaptor --self-test
"""

from __future__ import annotations

import argparse
import base64
import hashlib
import html
import hmac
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
from urllib.parse import parse_qs, urlencode, urlsplit


ADAPTER_KEY = "fixture-adapter-only-000000000000000000000"
UPSTREAM_KEYS = ["fixture-openai-only-key-1", "fixture-openai-only-key-2", "fixture-openai-only-key-3"]
JWT_SIGNING_KEY = b"public-fixture-only-jwt-signing-key-never-use-in-production"
MODEL = "gpt-5.4-nano"
PREFIX = "/decision-adaptor"
RATE_LIMIT_INPUT = "__fixture_429__"
AUTH_FAILURE_INPUT = "__fixture_401__"
BAD_INPUT = "__fixture_422__"
REFUSAL_INPUT = "__fixture_refusal__"
EMPTY_MARKER_INPUT = "__fixture_empty_marker__"
INVALID_MARKER_INPUT = "__fixture_invalid_marker__"
REFUSAL_TEXT = "fixture-private-refusal-must-not-appear-in-metadata"
AUDIT_TEXT = "fixture-private-audit-text-must-not-appear-in-metadata"
AUDIT_RULE = "fixture-private-instruction-must-not-appear-in-metadata"


def encode_segment(value):
    return base64.urlsafe_b64encode(json.dumps(value, separators=(",", ":")).encode()).rstrip(b"=").decode()


def mint_token(user_id=1, role="admin", lifetime=3600, session="fixture-session"):
    """Produce only public test JWTs, never a token accepted by a real Sub2API."""
    now = int(time.time())
    header = encode_segment({"alg": "HS256", "typ": "JWT"})
    claims = encode_segment({"user_id": user_id, "role": role, "token_version": 1,
                             "sid": session, "iat": now, "nbf": now - 1, "exp": now + lifetime,
                             "fixture": "decisionadaptor-local-only"})
    message = header + "." + claims
    signature = base64.urlsafe_b64encode(hmac.digest(JWT_SIGNING_KEY, message.encode(), "sha256")).rstrip(b"=").decode()
    return message + "." + signature


SUB2_TOKEN = mint_token()
SUB2_RENEWED_TOKEN = mint_token(session="fixture-renewed-session")
SUB2_USER_TOKEN = mint_token(user_id=2, role="user")
# A signed role claim is still subordinate to the backend's current user role.
SUB2_FORGED_ROLE_TOKEN = mint_token(user_id=2, role="admin")
SUB2_EXPIRED_TOKEN = mint_token(lifetime=-60)
SUB2_INACTIVE_TOKEN = mint_token(user_id=3)
SUB2_BAD_TOKEN = SUB2_TOKEN.rsplit(".", 1)[0] + "." + "A" * 43


def embedded_path(token=SUB2_TOKEN, theme="light", slash=True):
    parameters = {"theme": theme, "user_id": "1", "role": "admin", "ui_mode": "embedded"}
    if token is not None:
        parameters["token"] = token
    return PREFIX + ("/admin/" if slash else "/admin") + "?" + urlencode(parameters)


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


class AuthFixture:
    """Small, mutable fake identity backend with real fixture-only JWT checks."""

    def __init__(self, host="127.0.0.1", port=0):
        self.host, self.port = host, port
        self.server = None
        self.thread = None
        self.lock = threading.Lock()
        self.calls = []
        self.users = {1: {"role": "admin", "status": "active"},
                      2: {"role": "user", "status": "active"},
                      3: {"role": "admin", "status": "disabled"}}

    def __enter__(self):
        self.start()
        return self

    def __exit__(self, *_args):
        self.close()

    def set_user(self, user_id, **changes):
        with self.lock:
            self.users[user_id].update(changes)

    def count(self):
        with self.lock:
            return len(self.calls)

    def validate(self, token):
        if len(token) > 8192:
            raise ValueError("invalid fixture JWT")
        pieces = token.split(".")
        if len(pieces) != 3:
            raise ValueError("invalid fixture JWT")

        def decode(value):
            return base64.b64decode(value + "=" * (-len(value) % 4), altchars=b"-_", validate=True)

        header = json.loads(decode(pieces[0]))
        if not isinstance(header, dict) or header.get("alg") != "HS256":
            raise ValueError("invalid fixture JWT")
        signature = hmac.new(JWT_SIGNING_KEY, (pieces[0] + "." + pieces[1]).encode(), hashlib.sha256).digest()
        if not hmac.compare_digest(signature, decode(pieces[2])):
            raise ValueError("invalid fixture JWT")
        claims = json.loads(decode(pieces[1]))
        if (not isinstance(claims, dict) or claims.get("fixture") != "decisionadaptor-local-only"
                or type(claims.get("exp")) is not int or type(claims.get("nbf")) is not int
                or claims["exp"] <= time.time() or claims["nbf"] > time.time()
                or type(claims.get("user_id")) is not int or claims.get("token_version") != 1):
            raise ValueError("invalid fixture JWT")
        return claims

    def start(self):
        fixture = self

        class Auth(QuietHandler):
            def do_GET(self):
                if self.path == "/healthz":
                    self.respond(200, {"status": "ok"})
                    return
                if self.path != "/api/v1/auth/me":
                    self.respond(404, {"error": "unknown fixture endpoint"})
                    return
                user_id, user, session = None, None, None
                try:
                    authorization = self.headers.get("Authorization", "")
                    if not authorization.startswith("Bearer "):
                        raise ValueError("missing fixture JWT")
                    claims = fixture.validate(authorization.removeprefix("Bearer "))
                    user_id, session = claims["user_id"], claims.get("sid")
                    with fixture.lock:
                        current = fixture.users.get(user_id)
                        if current and current["status"] == "active":
                            user = {"id": user_id, **current}
                except (ValueError, TypeError, UnicodeError, KeyError):
                    pass
                with fixture.lock:
                    fixture.calls.append({"user_id": user_id, "session": session, "status": 200 if user else 401})
                if user is None:
                    self.respond(401, {"code": 401, "reason": "INVALID_TOKEN", "message": "Invalid fixture session"})
                    return
                self.respond(200, {"code": 0, "message": "success", "data": user})

        self.server = ThreadingHTTPServer((self.host, self.port), Auth)
        self.base_url = f"http://127.0.0.1:{self.server.server_address[1]}"
        self.thread = threading.Thread(target=self.server.serve_forever, daemon=True)
        self.thread.start()

    def close(self):
        if self.server is not None:
            self.server.shutdown()
            self.server.server_close()
        if self.thread is not None:
            self.thread.join(timeout=2)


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
        self.auth = None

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
                status = 200
                if text == RATE_LIMIT_INPUT and credential == UPSTREAM_KEYS[0]:
                    status = 429
                elif text == AUTH_FAILURE_INPUT and credential == UPSTREAM_KEYS[1]:
                    status = 401
                elif text == BAD_INPUT:
                    status = 422
                with fixture.lock:
                    fixture.calls.append({"status": status, "model": payload.get("model")})
                    request_id = "fixture-upstream-" + str(len(fixture.calls))
                if status != 200:
                    self.respond(status, {"error": "fake upstream failure"},
                                 headers={"X-Request-ID": request_id, "Retry-After": "120"})
                    return
                response = {"model": payload["model"], "answers": [
                    {"name": question["name"], "type": "predicate", "probability": 0.125}
                    for question in payload["questions"]], "usage": {
                        "input_tokens": 37, "output_tokens": 5,
                        "input_tokens_details": {"cached_tokens": 3, "cache_write_tokens": 1}}}
                if text == REFUSAL_INPUT:
                    response["answers"] = [{"name": payload["questions"][0]["name"], "type": "refusal",
                                            "refusal": REFUSAL_TEXT}]
                    response["usage"] = {"input_tokens": 23, "output_tokens": 0}
                elif text == EMPTY_MARKER_INPUT:
                    response["answers"][0]["refusal"] = False
                    del response["usage"]
                elif text == INVALID_MARKER_INPUT:
                    response["answers"][0]["refusal"] = {"private": REFUSAL_TEXT}
                    response["usage"] = {"input_tokens": -1}
                self.respond(200, response, headers={"X-Request-ID": request_id})

        upstream_port = self.run_server(ThreadingHTTPServer(("127.0.0.1", 0), Upstream))
        self.auth = AuthFixture()
        self.auth.start()
        self.adapter_port = free_port()
        self.adapter_url = f"http://127.0.0.1:{self.adapter_port}"
        # Do not inherit actual API keys, proxy variables, or application settings.
        environment = {name: os.environ[name] for name in ("PATH", "SYSTEMROOT", "TMPDIR") if name in os.environ}
        environment.update({"LISTEN_ADDR": f"127.0.0.1:{self.adapter_port}",
                            "OPENAI_BASE_URL": f"http://127.0.0.1:{upstream_port}/v1",
                            "OPENAI_API_KEYS": json.dumps(UPSTREAM_KEYS),
                            "ADAPTER_API_KEY": ADAPTER_KEY,
                            "SUB2API_BASE_URL": self.auth.base_url,
                            "SUB2API_AUTH_TIMEOUT_MS": "3000",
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
                    query = parse_qs(path.query)
                    theme = query.get("theme", ["light"])[0]
                    theme = theme if theme in ("light", "dark") else "light"
                    kind = query.get("kind", ["admin"])[0]
                    token = {"admin": SUB2_TOKEN, "renewed": SUB2_RENEWED_TOKEN,
                             "user": SUB2_USER_TOKEN, "forged-role": SUB2_FORGED_ROLE_TOKEN,
                             "expired": SUB2_EXPIRED_TOKEN, "bad": SUB2_BAD_TOKEN,
                             "none": None}.get(kind, SUB2_BAD_TOKEN)
                    source = embedded_path(token, theme)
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
                           if name.lower() not in ("host", "connection", "transfer-encoding",
                                                  "cf-connecting-ip", "x-real-ip", "x-forwarded-for")}
                for name in ("CF-Connecting-IP", "X-Real-IP", "X-Forwarded-For"):
                    headers[name] = self.client_address[0]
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
        return request_json(self.base_url, PREFIX + "/admin/api/state", token=SUB2_TOKEN)[0]

    def exercise_failover(self):
        self.audit(RATE_LIMIT_INPUT)  # key_1 -> key_2
        self.audit(BAD_INPUT, expected=400)  # Keep key_2 usable.
        return self.audit(AUTH_FAILURE_INPUT)  # key_2 -> key_3

    def seed_demo(self):
        self.audit()
        self.audit()
        self.exercise_failover()

    def close(self):
        if self.process is not None and self.process.poll() is None:
            self.process.terminate()
            try:
                self.process.wait(timeout=10)
            except subprocess.TimeoutExpired:
                self.process.kill()
                self.process.wait(timeout=5)
        for server in reversed(self.servers):
            server.shutdown()
            server.server_close()
        for thread in self.threads:
            thread.join(timeout=2)
        if self.auth is not None:
            self.auth.close()
        if self.log is not None:
            self.log.close()
        if self.private is not None:
            self.private.cleanup()


def self_test(fixture):
    assert (fixture.data_dir.stat().st_mode & 0o777) == 0o700
    status, headers, _ = http_request(fixture.base_url, embedded_path(slash=False))
    assert status == 303 and headers["Location"].startswith("admin/?")
    redirected = parse_qs(urlsplit(headers["Location"]).query)
    assert redirected == {"theme": ["light"], "token": [SUB2_TOKEN]}
    request_json(fixture.base_url, PREFIX + "/admin/api/state?token=" + SUB2_TOKEN, expected=401)
    for token, expected in ((ADAPTER_KEY, 401), (SUB2_USER_TOKEN, 403),
                            (SUB2_FORGED_ROLE_TOKEN, 403), (SUB2_EXPIRED_TOKEN, 401),
                            (SUB2_INACTIVE_TOKEN, 401), (SUB2_BAD_TOKEN, 401)):
        request_json(fixture.base_url, PREFIX + "/admin/api/state", token=token, expected=expected)
    before = fixture.auth.count()
    fixture.state()
    fixture.state()
    assert fixture.auth.count() == before + 2, "Each management request must verify its Sub2API session"
    fixture.auth.set_user(1, role="user")
    try:
        request_json(fixture.base_url, PREFIX + "/admin/api/state", token=SUB2_TOKEN, expected=403)
    finally:
        fixture.auth.set_user(1, role="admin")
    fixture.seed_demo()
    snapshot = fixture.state()
    assert snapshot["totals"]["requests"] == 5
    assert snapshot["totals"]["successes"] == 4
    assert snapshot["totals"]["failures"] == 1
    assert [key["status"] for key in snapshot["keys"]] == ["cooling_down", "auth_failed", "ready"]
    assert snapshot["totals"]["input_tokens"] == 148
    assert [call["status"] for call in fixture.calls] == [200, 200, 429, 200, 422, 401, 200]
    # Seven upstream attempts produce five audit records, each attributed to its final key.
    assert [(key["stats"]["successes"], key["stats"]["failures"]) for key in snapshot["keys"]] == [
        (2, 1), (1, 2), (1, 0)]
    assert [(call["key_id"], call["upstream_request_id"], call["status_code"], call["upstream_status_code"])
            for call in snapshot["recent"]] == [
        ("key_3", "fixture-upstream-7", 200, 200),
        ("key_2", "fixture-upstream-5", 400, 422),
        ("key_2", "fixture-upstream-4", 200, 200),
        ("key_1", "fixture-upstream-2", 200, 200),
        ("key_1", "fixture-upstream-1", 200, 200)]
    fixture.audit(EMPTY_MARKER_INPUT)
    fixture.audit(INVALID_MARKER_INPUT, expected=502)
    fixture.audit(REFUSAL_INPUT, expected=400)
    snapshot = fixture.state()
    refusal, malformed, placeholder = snapshot["recent"][:3]
    assert refusal["error_code"] == "upstream_refusal" and refusal["upstream_status_code"] == 200
    assert refusal["upstream_request_id"] == "fixture-upstream-10" and refusal["refusal_count"] == 1
    assert refusal["usage_status"] == "reported" and refusal["input_tokens"] == 23 and refusal["output_tokens"] == 0
    assert refusal["diagnostics"][0]["category"] == "custom" and refusal["diagnostics"][0]["refused"]
    assert malformed["usage_status"] == "invalid" and malformed["diagnostics"][0]["field_type"] == "object"
    assert placeholder["usage_status"] == "missing" and not placeholder["diagnostics"][0]["refused"]
    assert snapshot["totals"]["requests"] == 8 and snapshot["totals"]["failures"] == 3
    assert snapshot["totals"]["input_tokens"] == 171
    serialized = json.dumps(snapshot)
    for private in [SUB2_TOKEN, ADAPTER_KEY, *UPSTREAM_KEYS, AUDIT_TEXT, AUDIT_RULE, "fixture_policy",
                    RATE_LIMIT_INPUT, AUTH_FAILURE_INPUT, BAD_INPUT,
                    REFUSAL_TEXT, REFUSAL_INPUT, EMPTY_MARKER_INPUT, INVALID_MARKER_INPUT]:
        assert private not in serialized
    print("Fixture self-test passed: online Sub2API verification, admin/user/expired/bad sessions, "
          "no authorization cache, prefix redirects, real audits, private metadata.", flush=True)


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--binary", type=Path)
    parser.add_argument("--host", default="127.0.0.1")
    parser.add_argument("--port", type=int, default=18081)
    parser.add_argument("--artifacts", type=Path)
    parser.add_argument("--seed-demo", action="store_true")
    parser.add_argument("--self-test", action="store_true")
    parser.add_argument("--auth-only", action="store_true", help="Run only the fake Sub2API for container acceptance")
    args = parser.parse_args()
    stopped = threading.Event()
    for name in (signal.SIGINT, signal.SIGTERM):
        signal.signal(name, lambda *_args: stopped.set())
    if args.auth_only:
        with AuthFixture(args.host, args.port) as auth:
            print(json.dumps({"auth_url": auth.base_url, "fixture": "Sub2API identity only"}), flush=True)
            stopped.wait()
        return
    if args.binary is None:
        parser.error("--binary is required unless --auth-only is used")
    with Fixture(args.binary, args.host, args.port, args.artifacts) as fixture:
        if args.self_test:
            self_test(fixture)
            return
        if args.seed_demo:
            fixture.seed_demo()
        print(json.dumps({"base_url": fixture.base_url, "admin_path": PREFIX + "/admin/",
                          "iframe_path": "/harness", "authentication": "fake Sub2API administrator session"}), flush=True)
        while not stopped.wait(1):
            if fixture.process.poll() is not None:
                raise RuntimeError("Adapter exited; inspect adapter.log")


if __name__ == "__main__":
    main()
