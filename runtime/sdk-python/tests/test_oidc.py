"""Comprehensive sync and async OIDC auto-minting tests for fused_runtime."""

from __future__ import annotations

import asyncio
from concurrent.futures import ThreadPoolExecutor
from dataclasses import dataclass
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer
import io
import json
import os
from pathlib import Path
import stat
import sys
import tempfile
import threading
import time
from typing import Any, Callable
import unittest
from unittest import mock
import urllib.request

from fused_runtime import (
    CreateSubstituteTokenResponse,
    FusedRuntimeError,
    MintTokenRequest,
    OidcNarrowOptions,
    StreamEvent,
    SubstituteTokenBinding,
    aws_web_identity,
    cli_dev_auth,
    create_async_fused,
    create_fused,
    custom,
    gcp_metadata,
    github_actions,
    k8s_service_account,
    oidc,
)


@dataclass
class RecordedRequest:
    """Captured HTTP request recorded by the local mock Engine server."""

    method: str
    path: str
    headers: dict[str, str]
    body_text: str


HandlerFunc = Callable[[BaseHTTPRequestHandler, RecordedRequest], None]


def _send_json(handler: BaseHTTPRequestHandler, status: int, payload: Any) -> None:
    """Write a JSON HTTP/1.1 response from a mock Engine route handler."""
    encoded = json.dumps(payload).encode("utf-8")
    handler.send_response(status)
    handler.send_header("Content-Type", "application/json; charset=utf-8")
    handler.send_header("Content-Length", str(len(encoded)))
    handler.end_headers()
    handler.wfile.write(encoded)


def _make_exchange_response(token: str, expires_in: int = 300, **extra: Any) -> dict[str, Any]:
    """Build a canonical POST /v1/tokens/exchange JSON response payload."""
    payload: dict[str, Any] = {
        "access_token": token,
        "issued_token_type": "urn:fused:params:oauth:token-type:execution_token",
        "token_type": "Bearer",
        "expires_in": expires_in,
        "expires_at": "2026-12-29T05:00:00Z",
        "scope": "acme-billing:getInvoice",
        "token_id": "tok_mint_1",
        "grant_id": "grant_1",
        "grant_rev": 4,
        "principal_id": "prn_1",
        "can_delegate": False,
    }
    payload.update(extra)
    return payload


class MockEngineServer:
    """Isolated loopback ThreadingHTTPServer simulating Fused Engine endpoints."""

    def __init__(self, route_handler: HandlerFunc) -> None:
        """Bind an ephemeral 127.0.0.1 HTTP/1.1 server delegating requests to route_handler."""
        self.requests: list[RecordedRequest] = []
        self._lock = threading.Lock()
        self._route_handler = route_handler
        outer = self

        class _Handler(BaseHTTPRequestHandler):
            """HTTP/1.1 request handler capturing requests cleanly for test assertions."""

            protocol_version = "HTTP/1.1"

            def log_message(self, format: str, *args: Any) -> None:
                """Silence default stderr access logs during test execution."""
                return None

            def _handle(self) -> None:
                """Read request body, record lowercase headers, and invoke route_handler."""
                cl_raw = self.headers.get("Content-Length", "0")
                length = int(cl_raw) if cl_raw.isdigit() else 0
                raw = self.rfile.read(length) if length > 0 else b""
                recorded = RecordedRequest(
                    method=self.command,
                    path=self.path,
                    headers={k.lower(): v for k, v in self.headers.items()},
                    body_text=raw.decode("utf-8", errors="replace"),
                )
                with outer._lock:
                    outer.requests.append(recorded)
                try:
                    outer._route_handler(self, recorded)
                except (BrokenPipeError, ConnectionResetError):
                    # Ignore expected client disconnect errors during teardown or SSE closure.
                    return None

            def do_GET(self) -> None:
                """Dispatch GET requests to the shared test route handler."""
                self._handle()

            def do_POST(self) -> None:
                """Dispatch POST requests to the shared test route handler."""
                self._handle()

        self._server = ThreadingHTTPServer(("127.0.0.1", 0), _Handler)
        self._server.daemon_threads = True
        self.origin = f"http://127.0.0.1:{self._server.server_address[1]}"
        self._thread = threading.Thread(
            target=self._server.serve_forever, kwargs={"poll_interval": 0.05}, daemon=True
        )
        self._thread.start()

    def close(self) -> None:
        """Stop the mock HTTP server and release its listening socket."""
        self._server.shutdown()
        self._server.server_close()
        self._thread.join(timeout=2.0)

    def __enter__(self) -> MockEngineServer:
        """Enter context manager returning this running server."""
        return self

    def __exit__(self, exc_type: Any, exc: Any, tb: Any) -> None:
        """Guarantee deterministic mock server shutdown on exit."""
        self.close()


class _FakeAdapterResponse:
    """Minimal HTTP response double for testing GitHub Actions and GCP metadata adapters."""

    def __init__(self, status: int, body: bytes, headers: dict[str, str] | None = None) -> None:
        """Store status, headers, and an in-memory BytesIO stream."""
        self.status = status
        self.headers = headers or {}
        self._stream = io.BytesIO(body)

    def read(self, n: int = -1) -> bytes:
        """Read bounded chunks from the fake response body."""
        return self._stream.read(n)

    def close(self) -> None:
        """Close the fake response stream cleanly."""
        self._stream.close()

    def __enter__(self) -> _FakeAdapterResponse:
        """Support context-manager usage matching urllib responses."""
        return self

    def __exit__(self, exc_type: Any, exc: Any, tb: Any) -> None:
        """Close stream automatically on context exit."""
        self.close()


class _StubOpener(urllib.request.OpenerDirector):
    """Stub urllib OpenerDirector intercepting adapter requests without touching the network."""

    def __init__(self, fn: Callable[[urllib.request.Request, float | None], _FakeAdapterResponse]) -> None:
        """Bind a deterministic request handler callback."""
        super().__init__()
        self._fn = fn

    def open(self, fullurl: Any, data: Any = None, timeout: Any = None) -> Any:
        """Invoke the configured request callback and return its fake response."""
        return self._fn(fullurl, timeout)


class OidcRuntimeTest(unittest.TestCase):
    """Tests covering OIDC auto-minting, singleflight, proactive refresh, 1x 401 recovery, and redaction."""

    def test_mutual_exclusion_and_validation_guards(self) -> None:
        """Clients enforce strict mutual exclusion between token and auth and fail fast on invalid configs."""
        provider = oidc(grant="checkout-backend", assertion=custom(lambda _aud: "eyJ.sub.sig"))
        for factory in (create_fused, create_async_fused):
            # Reject specifying both static token and dynamic auth simultaneously.
            with self.assertRaisesRegex(ValueError, "both token and auth"):
                factory("https://engine.example", "fused-tok-static", auth=provider)
            # Reject specifying neither token nor auth.
            with self.assertRaisesRegex(ValueError, "token or auth"):
                factory("https://engine.example")
            # Reject cli_dev_auth on non-loopback origins without FUSED_ALLOW_CLI_DEV_AUTH=1.
            with mock.patch.dict(os.environ, {}, clear=False):
                os.environ.pop("FUSED_ALLOW_CLI_DEV_AUTH", None)
                with self.assertRaisesRegex(ValueError, "FUSED_ALLOW_CLI_DEV_AUTH"):
                    factory("https://engine.example", auth=cli_dev_auth(grant="checkout-backend"))
                with self.assertRaisesRegex(ValueError, "FUSED_ALLOW_CLI_DEV_AUTH"):
                    factory("https://engine.example", auth=oidc(grant="checkout-backend", assertion=cli_dev_auth()))

            # Fail closed at bind time when cli_dev_auth is combined with narrow or actor_token.
            with self.assertRaisesRegex(ValueError, "narrow or actor_token"):
                factory(
                    "http://127.0.0.1:28081",
                    auth=oidc(
                        grant="checkout-backend",
                        assertion=cli_dev_auth(),
                        narrow={"allow": ["acme-billing:getInvoice"]},
                    ),
                )
            with self.assertRaisesRegex(ValueError, "narrow or actor_token"):
                factory(
                    "http://127.0.0.1:28081",
                    auth=oidc(
                        grant="checkout-backend",
                        assertion=cli_dev_auth(),
                        actor_token="eyJ.end-user.sig",
                    ),
                )

        # Reject invalid OIDC and CLI parameters synchronously before touching the network.
        with self.assertRaises(ValueError):
            oidc(grant="")
        with self.assertRaises(ValueError):
            oidc(grant="bad grant")
        with self.assertRaises(ValueError):
            oidc(grant="ok", actor_token="bad\r\ntoken")
        with self.assertRaises(ValueError):
            oidc(grant="ok", narrow={"expires_in": 0})
        with self.assertRaises(ValueError):
            oidc(grant="ok", narrow={"transports": []})
        with self.assertRaises(ValueError):
            cli_dev_auth(grant="--inject")
        with self.assertRaises(ValueError):
            cli_dev_auth(grant="ok", binary_path="-evil")

    def test_wire_contract_narrowing_and_secret_redaction(self) -> None:
        """Exchange requests match the exact JSON contract, omit optional keys, and redact secrets."""
        observed_audiences: list[str] = []
        exchange_bodies: list[dict[str, Any]] = []

        def handler(req: BaseHTTPRequestHandler, recorded: RecordedRequest) -> None:
            """Serve POST /v1/tokens/exchange and POST /v1/execute."""
            # Validate unauthenticated JSON exchange requests.
            if recorded.method == "POST" and recorded.path == "/v1/tokens/exchange":
                self.assertNotIn("authorization", recorded.headers)
                body = json.loads(recorded.body_text)
                exchange_bodies.append(body)
                _send_json(req, 200, _make_exchange_response("eyJ.minted-secret-jwt.sig", 300))
                return
            # Validate minted bearer JWT on POST /v1/execute.
            if recorded.method == "POST" and recorded.path == "/v1/execute":
                self.assertEqual(recorded.headers.get("authorization"), "Bearer eyJ.minted-secret-jwt.sig")
                _send_json(req, 200, {"executionId": "exec_1", "status": "succeeded", "output": {"ok": True}})
                return
            _send_json(req, 404, {"error": {"code": "not_found"}})

        with MockEngineServer(handler) as srv:
            # 1. Un-narrowed Grant omits optional keys and defaults audience to normalized engine origin.
            simple_auth = oidc(
                grant="checkout-backend",
                assertion=custom(lambda aud: (observed_audiences.append(aud) or "eyJ.wk-secret.sig")),
            )
            client = create_fused(f"{srv.origin}/", auth=simple_auth)
            self.assertEqual(client.call("acme:ping", {}).output, {"ok": True})
            self.assertEqual(observed_audiences[0], srv.origin)
            self.assertEqual(
                exchange_bodies[0],
                {"grant": "checkout-backend", "subject_token": "eyJ.wk-secret.sig"},
            )

            # 2. Narrowed Grant with dynamic actor_token and explicit audience override.
            narrow_auth = oidc(
                grant="support-triage-agent",
                audience="api://custom-aud",
                assertion=custom(lambda aud: (observed_audiences.append(aud) or "eyJ.wk-2.sig")),
                actor_token=lambda: "eyJ.actor-secret.sig",
                narrow=OidcNarrowOptions(
                    name="triage-1",
                    allow=["acme-billing:getInvoice"],
                    version_pins={"acme-billing": "1.0.0"},
                    events=[],
                    transports=["runtime"],
                    bindings=[SubstituteTokenBinding(service="acme-billing", auth_name="acme_oauth", resource_id="r1")],
                    expires_in=180,
                    rate_limit_rpm=20,
                    concurrency_limit=4,
                ),
            )
            narrow_client = create_fused(srv.origin, auth=narrow_auth)
            self.assertEqual(narrow_client.call("acme:ping", {}).output, {"ok": True})
            self.assertEqual(observed_audiences[1], "api://custom-aud")
            self.assertEqual(
                exchange_bodies[1],
                {
                    "grant": "support-triage-agent",
                    "subject_token": "eyJ.wk-2.sig",
                    "actor_token": "eyJ.actor-secret.sig",
                    "name": "triage-1",
                    "allow": ["acme-billing:getInvoice"],
                    "version_pins": {"acme-billing": "1.0.0"},
                    "events": [],
                    "transports": ["runtime"],
                    "bindings": [{"service": "acme-billing", "auth_name": "acme_oauth", "resource_id": "r1"}],
                    "expires_in": 180,
                    "rate_limit_rpm": 20,
                    "concurrency_limit": 4,
                },
            )

            # Confirm minted tokens, actor_token, and allowlist/scope fields never appear in repr() or str().
            narrow_opts = OidcNarrowOptions(
                name="triage-1",
                allow=["secret-svc:refund"],
                version_pins={"secret-svc": "9.9.9"},
                events=["secret-svc:invoice.paid"],
                bindings=[SubstituteTokenBinding(service="secret-svc", auth_name="secret_oauth", resource_id="res_secret")],
            )
            mint_req = MintTokenRequest(
                allow=["secret-svc:refund"],
                version_pins={"secret-svc": "9.9.9"},
                events=["secret-svc:invoice.paid"],
                bindings=[SubstituteTokenBinding(service="secret-svc", auth_name="secret_oauth", resource_id="res_secret")],
                actor_token="eyJ.actor-secret.sig",
            )
            sub_resp = CreateSubstituteTokenResponse(
                token="fused-sub-secret",
                token_id="tok_sub_1",
                parent_token_id="tok_parent_1",
                allow=["secret-svc:refund"],
                version_pins={"secret-svc": "9.9.9"},
                events=["secret-svc:invoice.paid"],
            )
            minted = narrow_client.auth.mint(mint_req)
            combined_diag = " ".join(
                [
                    repr(client),
                    str(client),
                    repr(narrow_client),
                    repr(simple_auth),
                    repr(narrow_auth),
                    repr(narrow_opts),
                    repr(mint_req),
                    repr(minted),
                    repr(sub_resp),
                ]
            )
            for forbidden in (
                "eyJ.minted-secret-jwt.sig",
                "eyJ.wk-secret.sig",
                "eyJ.actor-secret.sig",
                "fused-sub-secret",
                "acme-billing:getInvoice",
                "secret-svc:refund",
                "secret-svc:invoice.paid",
                "9.9.9",
                "secret_oauth",
                "res_secret",
            ):
                self.assertNotIn(forbidden, combined_diag)

    def test_sync_singleflight_proactive_refresh_and_401_recovery(self) -> None:
        """Sync FusedClient coalesces 40 threads to 1 exchange, refreshes proactively, and recovers 1x on 401."""
        lock = threading.Lock()
        assertion_calls = 0
        exchange_calls = 0
        runtime_attempts = 0
        valid_tokens: set[str] = set()
        force_401 = False
        bg_started = threading.Event()
        release_bg = threading.Event()

        def handler(req: BaseHTTPRequestHandler, recorded: RecordedRequest) -> None:
            """Serve exchange, execute, catalog, executions, and SSE stream routes."""
            nonlocal exchange_calls, runtime_attempts
            # Serve POST /v1/tokens/exchange with controlled hold on exchange #2 to verify non-blocking proactive refresh.
            if recorded.path == "/v1/tokens/exchange":
                with lock:
                    exchange_calls += 1
                    current = exchange_calls
                if current == 1:
                    time.sleep(0.03)
                elif current == 2:
                    bg_started.set()
                    release_bg.wait(timeout=2.0)
                issued = f"eyJ.sync-tok-{current}.sig"
                with lock:
                    valid_tokens.add(issued)
                _send_json(req, 200, _make_exchange_response(issued, 300))
                return

            with lock:
                runtime_attempts += 1
                allowed_headers = {f"Bearer {tok}" for tok in valid_tokens}
                reject_all = force_401
            # Return HTTP 401 when token is revoked or persistent 401 failure is simulated.
            if reject_all or recorded.headers.get("authorization") not in allowed_headers:
                _send_json(req, 401, {"error": {"code": "invalid_execution_token"}})
                return
            if recorded.path == "/v1/execute":
                _send_json(
                    req,
                    200,
                    {"executionId": "exec_sync", "status": "succeeded", "output": {"auth": recorded.headers["authorization"]}},
                )
                return
            if recorded.path == "/v1/catalog":
                _send_json(req, 200, {"operations": [], "events": []})
                return
            if recorded.path == "/v1/executions/exec_sync":
                _send_json(req, 200, {"executionId": "exec_sync", "status": "succeeded"})
                return
            if recorded.path == "/v1/executions/exec_sync/rerun":
                _send_json(req, 200, {"executionId": "exec_sync", "status": "succeeded", "attempt": 2})
                return
            if recorded.path.startswith("/v1/events/stream"):
                payload = b": connected\n\nid: ev_1\nevent: invoice.paid\ndata: {\"ok\":true}\n\n"
                req.send_response(200)
                req.send_header("Content-Type", "text/event-stream")
                req.send_header("Content-Length", str(len(payload)))
                req.end_headers()
                req.wfile.write(payload)
                return
            _send_json(req, 404, {"error": {"code": "not_found"}})

        def get_assertion(_aud: str) -> str:
            """Count workload assertion invocations across concurrent threads."""
            nonlocal assertion_calls
            with lock:
                assertion_calls += 1
            return "eyJ.sync-assertion.sig"

        fake_now = [10_000.0]
        with mock.patch.object(sys.modules["fused_runtime.oidc"], "_monotonic_now", side_effect=lambda: fake_now[0]):
            with MockEngineServer(handler) as srv:
                client = create_fused(
                    srv.origin,
                    auth=oidc(grant="checkout-backend", assertion=custom(get_assertion)),
                )

                # 1. Cold-start singleflight: 40 concurrent threads must trigger strictly 1 assertion + 1 exchange.
                with ThreadPoolExecutor(max_workers=40) as pool:
                    results = list(pool.map(lambda i: client.call("acme:ping", {"i": i}), range(40)))
                self.assertEqual(len(results), 40)
                self.assertEqual(assertion_calls, 1)
                self.assertEqual(exchange_calls, 1)
                self.assertEqual(results[0].output["auth"], "Bearer eyJ.sync-tok-1.sig")

                # 2. Proactive window (ttl=300s => lead=60s, hard=10s; remaining=30s): returns cached token immediately and refreshes in background.
                fake_now[0] += 270.0
                fast_res = client.call("acme:ping", {})
                self.assertEqual(fast_res.output["auth"], "Bearer eyJ.sync-tok-1.sig")
                self.assertTrue(bg_started.wait(timeout=1.0))
                release_bg.set()
                # Wait briefly for background thread to install sync-tok-2.
                deadline_wait = time.time() + 1.0
                while time.time() < deadline_wait:
                    if client.call("acme:ping", {}).output["auth"] == "Bearer eyJ.sync-tok-2.sig":
                        break
                    time.sleep(0.01)
                self.assertEqual(client.call("acme:ping", {}).output["auth"], "Bearer eyJ.sync-tok-2.sig")
                self.assertEqual(exchange_calls, 2)

                # 3. Hard-floor expiry (remaining=5s <= 10s): blocks and refreshes synchronously to sync-tok-3.
                fake_now[0] += 295.0
                self.assertEqual(client.call("acme:ping", {}).output["auth"], "Bearer eyJ.sync-tok-3.sig")
                self.assertEqual(exchange_calls, 3)

                # 4. One-off client.auth.mint() does NOT mutate cached sync-tok-3.
                minted = client.auth.mint(allow=["acme:read"], transports=["mcp"], expires_in=120)
                self.assertEqual(minted.access_token, "eyJ.sync-tok-4.sig")
                self.assertEqual(client.call("acme:ping", {}).output["auth"], "Bearer eyJ.sync-tok-3.sig")
                self.assertEqual(exchange_calls, 4)

                # 5. Bounded 1x 401 recovery across call, catalog, executions.get, executions.rerun, and stream_events.
                with lock:
                    valid_tokens.clear()
                self.assertEqual(client.call("acme:ping", {}).output["auth"], "Bearer eyJ.sync-tok-5.sig")
                with lock:
                    valid_tokens.clear()
                client.catalog()
                with lock:
                    valid_tokens.clear()
                self.assertEqual(client.executions.get("exec_sync").execution_id, "exec_sync")
                with lock:
                    valid_tokens.clear()
                self.assertEqual(client.executions.rerun("exec_sync").attempt, 2)
                with lock:
                    valid_tokens.clear()
                events = list(client.stream_events(events=["acme:invoice.paid"], last_event_id="ev_0"))
                self.assertEqual(events, [StreamEvent(data='{"ok":true}', event="invoice.paid", id="ev_1")])

                # 6. Persistent 401 stops strictly after 1 retry (2 HTTP attempts total).
                with lock:
                    force_401 = True
                    attempts_before = runtime_attempts
                    exchanges_before = exchange_calls
                with self.assertRaises(FusedRuntimeError) as err_ctx:
                    client.call("acme:ping", {})
                self.assertEqual(err_ctx.exception.status, 401)
                self.assertEqual(runtime_attempts - attempts_before, 2)
                self.assertEqual(exchange_calls - exchanges_before, 1)

                # 7. Static token client NEVER retries on 401 and rejects auth.mint().
                static_client = create_fused(srv.origin, "fused-tok-static-sync")
                with lock:
                    static_before = runtime_attempts
                with self.assertRaises(FusedRuntimeError) as static_err:
                    static_client.call("acme:ping", {})
                self.assertEqual(static_err.exception.status, 401)
                self.assertEqual(runtime_attempts - static_before, 1)
                with self.assertRaises(FusedRuntimeError) as mint_err:
                    static_client.auth.mint(allow=["acme:ping"])
                self.assertEqual(mint_err.exception.code, "AUTH_MINT_UNSUPPORTED")

    def test_async_singleflight_proactive_refresh_mint_and_401_recovery(self) -> None:
        """AsyncFusedClient coalesces 100 coroutines with async callbacks, refreshes proactively, and recovers 1x on 401."""
        lock = threading.Lock()
        assertion_calls = 0
        actor_calls = 0
        exchange_calls = 0
        runtime_attempts = 0
        valid_tokens: set[str] = set()
        force_401 = False
        bg_started = threading.Event()
        release_bg = threading.Event()

        def handler(req: BaseHTTPRequestHandler, recorded: RecordedRequest) -> None:
            """Serve async client exchange, execute, and SSE routes."""
            nonlocal exchange_calls, runtime_attempts
            if recorded.path == "/v1/tokens/exchange":
                with lock:
                    exchange_calls += 1
                    current = exchange_calls
                # Hold exchange #2 until the async caller proves non-blocking proactive return.
                if current == 2:
                    bg_started.set()
                    release_bg.wait(timeout=2.0)
                issued = f"eyJ.async-tok-{current}.sig"
                with lock:
                    valid_tokens.add(issued)
                _send_json(req, 200, _make_exchange_response(issued, 300))
                return

            with lock:
                runtime_attempts += 1
                allowed_headers = {f"Bearer {tok}" for tok in valid_tokens}
                reject_all = force_401
            if reject_all or recorded.headers.get("authorization") not in allowed_headers:
                _send_json(req, 401, {"error": {"code": "invalid_execution_token"}})
                return
            if recorded.path == "/v1/execute":
                _send_json(
                    req,
                    200,
                    {"executionId": "exec_async", "status": "succeeded", "output": {"auth": recorded.headers["authorization"]}},
                )
                return
            if recorded.path.startswith("/v1/events/stream"):
                payload = b"id: a1\nevent: job.done\ndata: {\"done\":true}\n\n"
                req.send_response(200)
                req.send_header("Content-Type", "text/event-stream")
                req.send_header("Content-Length", str(len(payload)))
                req.end_headers()
                req.wfile.write(payload)
                return
            _send_json(req, 404, {"error": {"code": "not_found"}})

        async def async_assertion(_aud: str) -> str:
            """Async workload assertion callback verifying native asyncio coroutine support."""
            nonlocal assertion_calls
            assertion_calls += 1
            await asyncio.sleep(0.02)
            return "eyJ.async-assertion.sig"

        async def async_actor() -> str:
            """Async end-user actor_token callback verifying native coroutine support."""
            nonlocal actor_calls
            actor_calls += 1
            await asyncio.sleep(0.01)
            return "eyJ.async-actor.sig"

        fake_now = [20_000.0]

        async def run_flow(origin: str) -> None:
            """Exercise async singleflight, proactive refresh, mint isolation, SSE, and 1x 401 recovery."""
            nonlocal force_401
            async with create_async_fused(
                origin,
                auth=oidc(
                    grant="async-agent",
                    assertion=custom(async_assertion),
                    actor_token=async_actor,
                ),
            ) as client:
                # 1. 100 concurrent coroutines coalesce to strictly 1 async assertion, 1 actor call, and 1 exchange.
                outputs = await asyncio.gather(*[client.call("acme:ping", {"idx": i}) for i in range(100)])
                self.assertEqual(len(outputs), 100)
                self.assertEqual(assertion_calls, 1)
                self.assertEqual(actor_calls, 1)
                self.assertEqual(exchange_calls, 1)
                self.assertEqual(outputs[0].output["auth"], "Bearer eyJ.async-tok-1.sig")

                # 2. Proactive refresh window returns cached token immediately and refreshes in background task.
                fake_now[0] += 270.0
                immediate = await client.call("acme:ping", {})
                self.assertEqual(immediate.output["auth"], "Bearer eyJ.async-tok-1.sig")
                # Let background task invoke exchange #2 on worker thread.
                for _ in range(50):
                    if bg_started.is_set():
                        break
                    await asyncio.sleep(0.01)
                self.assertTrue(bg_started.is_set())
                release_bg.set()
                for _ in range(50):
                    res = await client.call("acme:ping", {})
                    if res.output["auth"] == "Bearer eyJ.async-tok-2.sig":
                        break
                    await asyncio.sleep(0.01)
                self.assertEqual((await client.call("acme:ping", {})).output["auth"], "Bearer eyJ.async-tok-2.sig")
                self.assertEqual(exchange_calls, 2)

                # 3. One-off async auth.mint() does NOT mutate cached async-tok-2.
                minted = await client.auth.mint(allow=["acme:read"], transports=["mcp"], expires_in=90)
                self.assertEqual(minted.access_token, "eyJ.async-tok-3.sig")
                self.assertEqual((await client.call("acme:ping", {})).output["auth"], "Bearer eyJ.async-tok-2.sig")

                # 4. Async 1x 401 recovery on call and stream_events.
                with lock:
                    valid_tokens.clear()
                recovered = await client.call("acme:ping", {})
                self.assertEqual(recovered.output["auth"], "Bearer eyJ.async-tok-4.sig")

                with lock:
                    valid_tokens.clear()
                streamed = [ev async for ev in client.stream_events(events=["acme:job.done"])]
                self.assertEqual(streamed, [StreamEvent(data='{"done":true}', event="job.done", id="a1")])

                # 5. Persistent 401 stops strictly after 1 retry (2 attempts total).
                with lock:
                    force_401 = True
                    before_attempts = runtime_attempts
                    before_exchanges = exchange_calls
                with self.assertRaises(FusedRuntimeError) as err_ctx:
                    await client.call("acme:ping", {})
                self.assertEqual(err_ctx.exception.status, 401)
                self.assertEqual(runtime_attempts - before_attempts, 2)
                self.assertEqual(exchange_calls - before_exchanges, 1)

            # 6. Async singleflight cancellation clears _in_flight atomically so the next caller starts a fresh exchange.
            cancel_attempts = 0
            first_started = asyncio.Event()
            with lock:
                force_401 = False

            async def slow_then_fast_assertion(_aud: str) -> str:
                """Block first attempt until cancelled, then succeed immediately on the second attempt."""
                nonlocal cancel_attempts
                cancel_attempts += 1
                # Hold attempt #1 open until cancelled so the fresh caller must not attach to it.
                if cancel_attempts == 1:
                    first_started.set()
                    try:
                        await asyncio.sleep(5.0)
                    except asyncio.CancelledError:
                        raise
                return "eyJ.fresh-after-cancel.sig"

            cancel_client = create_async_fused(
                origin,
                auth=oidc(grant="async-cancel", assertion=custom(slow_then_fast_assertion)),
            )
            first_task = asyncio.create_task(cancel_client.call("acme:ping", {}))
            await first_started.wait()
            first_task.cancel()
            with self.assertRaises(asyncio.CancelledError):
                await first_task
            # Immediately invoke a fresh caller right after cancellation — must start attempt #2 and succeed.
            recovered_after_cancel = await cancel_client.call("acme:ping", {})
            self.assertTrue(recovered_after_cancel.output["auth"].startswith("Bearer eyJ.async-tok-"))
            self.assertEqual(cancel_attempts, 2)

        with mock.patch.object(sys.modules["fused_runtime.oidc"], "_monotonic_now", side_effect=lambda: fake_now[0]):
            with MockEngineServer(handler) as srv:
                asyncio.run(run_flow(srv.origin))

    def test_builtin_adapters_and_cli_dev_auth_without_double_exchange(self) -> None:
        """All 6 workload adapters enforce strict bounds, HTTPS/no-redirect, and zero-shell cli_dev_auth."""
        with tempfile.TemporaryDirectory(prefix="fused-py-oidc-") as tmp:
            # 1. k8s_service_account re-reads rotated token files fresh and rejects invalid bytes.
            k8s_path = Path(tmp) / "k8s-token"
            k8s_path.write_text("eyJ.k8s-v1.sig\n", encoding="utf-8")
            k8s = k8s_service_account(k8s_path)
            self.assertEqual(k8s.get_assertion("https://engine.example"), "eyJ.k8s-v1.sig")
            k8s_path.write_text("eyJ.k8s-v2.sig\r\n", encoding="utf-8")
            self.assertEqual(k8s.get_assertion("https://engine.example"), "eyJ.k8s-v2.sig")
            k8s_path.write_text("x" * 8193, encoding="utf-8")
            with self.assertRaises(ValueError):
                k8s.get_assertion("https://engine.example")

            # 2. aws_web_identity reads AWS_WEB_IDENTITY_TOKEN_FILE fresh on rotation.
            aws_path = Path(tmp) / "aws-token"
            aws_path.write_text("eyJ.aws-v1.sig\n", encoding="utf-8")
            with mock.patch.dict(os.environ, {"AWS_WEB_IDENTITY_TOKEN_FILE": str(aws_path)}):
                aws = aws_web_identity()
                self.assertEqual(aws.get_assertion("https://engine.example"), "eyJ.aws-v1.sig")
                aws_path.write_text("eyJ.aws-v2.sig", encoding="utf-8")
                self.assertEqual(aws.get_assertion("https://engine.example"), "eyJ.aws-v2.sig")

            # 3. github_actions validates HTTPS, preserves query params, sends bearer header, and enforces 32 KiB cap.
            captured_gh: list[tuple[str, str | None]] = []

            def gh_stub(req: urllib.request.Request, _timeout: float | None) -> _FakeAdapterResponse:
                """Record GitHub Actions request URL and Authorization header."""
                captured_gh.append((req.full_url, req.get_header("Authorization")))
                return _FakeAdapterResponse(200, json.dumps({"value": "eyJ.gh-jwt.sig"}).encode("utf-8"))

            gh = github_actions(
                request_url="https://token.actions.githubusercontent.com/id?api-version=2.0",
                request_token="gh-secret-req",
                opener=_StubOpener(gh_stub),
            )
            self.assertEqual(gh.get_assertion("https://engine.example"), "eyJ.gh-jwt.sig")
            self.assertEqual(
                captured_gh[0],
                (
                    "https://token.actions.githubusercontent.com/id?api-version=2.0&audience=https%3A%2F%2Fengine.example",
                    "Bearer gh-secret-req",
                ),
            )
            self.assertNotIn("gh-secret-req", repr(gh))

            # Reject plaintext HTTP GitHub Actions URLs and >32 KiB responses.
            with self.assertRaisesRegex(ValueError, "HTTPS"):
                github_actions(
                    request_url="http://token.actions.githubusercontent.com/id",
                    request_token="gh-secret-req",
                ).get_assertion("https://engine.example")
            with self.assertRaisesRegex(ValueError, "maximum size"):
                github_actions(
                    request_url="https://token.actions.githubusercontent.com/id",
                    request_token="gh-secret-req",
                    opener=_StubOpener(lambda _r, _t: _FakeAdapterResponse(200, b"a" * (33 * 1024))),
                ).get_assertion("https://engine.example")

            # 4. gcp_metadata targets hardcoded 169.254.169.254 with Metadata-Flavor: Google and bypasses ambient HTTP_PROXY.
            captured_gcp: list[tuple[str, str | None]] = []

            def gcp_stub(req: urllib.request.Request, _timeout: float | None) -> _FakeAdapterResponse:
                """Record GCP metadata URL and Metadata-Flavor header."""
                captured_gcp.append((req.full_url, req.get_header("Metadata-flavor")))
                return _FakeAdapterResponse(200, b"eyJ.gcp-jwt.sig\n")

            gcp = gcp_metadata(opener=_StubOpener(gcp_stub))
            self.assertEqual(gcp.get_assertion("https://engine.example"), "eyJ.gcp-jwt.sig")
            self.assertEqual(
                captured_gcp[0],
                (
                    "http://169.254.169.254/computeMetadata/v1/instance/service-accounts/default/identity?audience=https%3A%2F%2Fengine.example&format=full",
                    "Google",
                ),
            )
            # Confirm default gcp_metadata opener registers zero active ProxyHandlers even when HTTP_PROXY is set
            # (ProxyHandler({}) registers no proxy scheme openers, whereas github_actions retains ambient proxy support).
            with mock.patch.dict(os.environ, {"HTTP_PROXY": "http://proxy.invalid:3128"}):
                default_gcp = gcp_metadata()
                gcp_proxy_handlers = [
                    h for h in default_gcp._opener.handlers if isinstance(h, urllib.request.ProxyHandler)  # type: ignore[attr-defined]
                ]
                self.assertEqual(gcp_proxy_handlers, [])
                default_gh = github_actions()
                gh_proxy_handlers = [
                    h for h in default_gh._opener.handlers if isinstance(h, urllib.request.ProxyHandler)  # type: ignore[attr-defined]
                ]
                self.assertEqual(len(gh_proxy_handlers), 1)

            # 5. cli_dev_auth invokes fused-cli without shell and skips /v1/tokens/exchange both standalone and in oidc().
            argv_log = Path(tmp) / "argv.json"
            cli_bin = Path(tmp) / "fused-cli"
            cli_bin.write_text(
                f"#!/usr/bin/env python3\n"
                f"import json, sys\n"
                f"open({str(argv_log)!r}, 'w').write(json.dumps(sys.argv[1:]))\n"
                f"print(json.dumps({{'access_token': 'eyJ.py-cli-dev.sig', 'expires_in': 300, 'token_type': 'Bearer'}}))\n",
                encoding="utf-8",
            )
            cli_bin.chmod(cli_bin.stat().st_mode | stat.S_IXUSR)

            exchange_hits = 0

            def cli_handler(req: BaseHTTPRequestHandler, recorded: RecordedRequest) -> None:
                """Verify zero /v1/tokens/exchange hits when using cli_dev_auth."""
                nonlocal exchange_hits
                if recorded.path == "/v1/tokens/exchange":
                    exchange_hits += 1
                    _send_json(req, 500, {"error": {"code": "should_not_exchange"}})
                    return
                if recorded.path == "/v1/execute":
                    self.assertEqual(recorded.headers.get("authorization"), "Bearer eyJ.py-cli-dev.sig")
                    _send_json(req, 200, {"executionId": "exec_cli", "status": "succeeded", "output": {"cli": True}})
                    return
                if recorded.path.startswith("/v1/events/stream"):
                    self.assertEqual(recorded.headers.get("authorization"), "Bearer eyJ.py-cli-dev.sig")
                    payload = b"event: ping\ndata: {\"ok\":true}\n\n"
                    req.send_response(200)
                    req.send_header("Content-Type", "text/event-stream")
                    req.send_header("Content-Length", str(len(payload)))
                    req.end_headers()
                    req.wfile.write(payload)
                    return
                _send_json(req, 404, {"error": {"code": "not_found"}})

            new_path = f"{tmp}{os.pathsep}{os.environ.get('PATH', '')}"
            with mock.patch.dict(os.environ, {"PATH": new_path}):
                with MockEngineServer(cli_handler) as srv:
                    # Direct auth=cli_dev_auth(grant=..., binary_path=...) usage on loopback origin.
                    direct = create_fused(srv.origin, auth=cli_dev_auth(grant="checkout-dev", binary_path=cli_bin))
                    self.assertEqual(direct.call("acme:ping", {}).output, {"cli": True})
                    self.assertEqual(exchange_hits, 0)

                    # Wrapped oidc(grant=..., assertion=cli_dev_auth()) must also avoid double-exchange.
                    wrapped = create_fused(
                        srv.origin,
                        auth=oidc(grant="checkout-dev", assertion=cli_dev_auth()),
                    )
                    self.assertEqual(wrapped.call("acme:ping", {}).output, {"cli": True})
                    self.assertEqual(exchange_hits, 0)
                    # Verify exact allowlisted argv (`grant mint <grant> --json`).
                    self.assertEqual(
                        json.loads(argv_log.read_text(encoding="utf-8")),
                        ["grant", "mint", "checkout-dev", "--json"],
                    )

                    # Per-stream auth override works cleanly on stream_events().
                    static_client = create_fused(srv.origin, "fused-tok-unrelated")
                    streamed = list(static_client.stream_events(auth=cli_dev_auth(grant="checkout-dev")))
                    self.assertEqual(streamed, [StreamEvent(data='{"ok":true}', event="ping", id=None)])
                    self.assertEqual(exchange_hits, 0)


if __name__ == "__main__":
    unittest.main()
