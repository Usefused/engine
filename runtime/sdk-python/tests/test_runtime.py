"""Comprehensive unit and loopback HTTP integration tests for fused_runtime."""

from __future__ import annotations

import asyncio
from dataclasses import dataclass
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer
import json
import re
import threading
import time
from typing import Any, Callable
import unittest

from fused_runtime import (
    AsyncFusedClient,
    CatalogEventDescriptor,
    CatalogOperationDescriptor,
    CatalogResponse,
    CreateSubstituteTokenRequest,
    CreateSubstituteTokenResponse,
    FusedClient,
    FusedRuntimeError,
    RuntimePaginationOptions,
    RuntimeSelector,
    SubstituteTokenBinding,
    create_async_fused,
    create_fused,
    validate_engine_origin,
)

_UUID_V4_PATTERN = re.compile(
    r"\A[0-9a-f]{8}-[0-9a-f]{4}-4[0-9a-f]{3}-[89ab][0-9a-f]{3}-[0-9a-f]{12}\Z",
    re.IGNORECASE,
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
    """Write a JSON HTTP/1.1 response with Content-Length from a mock route handler."""
    encoded = json.dumps(payload).encode("utf-8")
    handler.send_response(status)
    handler.send_header("Content-Type", "application/json; charset=utf-8")
    handler.send_header("Content-Length", str(len(encoded)))
    handler.end_headers()
    handler.wfile.write(encoded)


class MockEngineServer:
    """Isolated local loopback ThreadingHTTPServer simulating Fused Engine endpoints."""

    def __init__(self, route_handler: HandlerFunc) -> None:
        """Start an ephemeral 127.0.0.1 HTTP/1.1 server delegating to route_handler."""
        self.requests: list[RecordedRequest] = []
        self._lock = threading.Lock()
        self._route_handler = route_handler
        outer = self

        class _RequestHandler(BaseHTTPRequestHandler):
            """HTTP/1.1 request handler recording incoming requests for test assertions."""

            protocol_version = "HTTP/1.1"

            def log_message(self, format: str, *args: Any) -> None:
                """Silence default stderr access logs during test execution."""
                return None

            def _handle_any(self) -> None:
                """Read request body, record lowercase headers, and invoke the test route handler."""
                length_raw = self.headers.get("Content-Length", "0")
                length = int(length_raw) if length_raw.isdigit() else 0
                raw_body = self.rfile.read(length) if length > 0 else b""
                headers_lower = {k.lower(): v for k, v in self.headers.items()}
                recorded = RecordedRequest(
                    method=self.command,
                    path=self.path,
                    headers=headers_lower,
                    body_text=raw_body.decode("utf-8", errors="replace"),
                )
                with outer._lock:
                    outer.requests.append(recorded)
                try:
                    outer._route_handler(self, recorded)
                except BrokenPipeError:
                    # Expected when a client cancels or drops a slow/oversized response early.
                    return None
                except ConnectionResetError:
                    # Expected when a client closes a socket immediately after rejecting headers.
                    return None

            def do_GET(self) -> None:
                """Dispatch GET requests to the shared mock handler."""
                self._handle_any()

            def do_POST(self) -> None:
                """Dispatch POST requests to the shared mock handler."""
                self._handle_any()

        self._server = ThreadingHTTPServer(("127.0.0.1", 0), _RequestHandler)
        self._server.daemon_threads = True
        self.port = self._server.server_address[1]
        self.origin = f"http://127.0.0.1:{self.port}"
        # Use a short shutdown poll interval so test teardown remains fast and deterministic.
        self._thread = threading.Thread(
            target=self._server.serve_forever, kwargs={"poll_interval": 0.05}, daemon=True
        )
        self._thread.start()

    def close(self) -> None:
        """Shut down the mock Engine server and release its listening socket."""
        self._server.shutdown()
        self._server.server_close()
        self._thread.join(timeout=2.0)

    def __enter__(self) -> MockEngineServer:
        """Enter context manager returning this running mock server."""
        return self

    def __exit__(self, exc_type: Any, exc: Any, tb: Any) -> None:
        """Guarantee deterministic mock server shutdown on context exit."""
        self.close()


class FusedRuntimeTest(unittest.TestCase):
    """End-to-end test suite verifying wire parity and security invariants for fused_runtime."""

    def test_validate_engine_origin_hardening(self) -> None:
        """Origin validation enforces HTTPS except explicit 127.x.x.x / ::1 IPs and rejects URL pollution."""
        valid_cases = [
            ("https://engine.example", "https://engine.example"),
            ("https://engine.example/", "https://engine.example"),
            ("https://engine.example:443/", "https://engine.example"),
            ("https://engine.example:8443/", "https://engine.example:8443"),
            ("HTTPS://ENGINE.EXAMPLE:8443/", "https://engine.example:8443"),
            ("http://127.0.0.1:28081", "http://127.0.0.1:28081"),
            ("http://127.0.0.1:80/", "http://127.0.0.1"),
            ("http://127.10.20.30:28081/", "http://127.10.20.30:28081"),
            ("http://[::1]:28081", "http://[::1]:28081"),
            ("http://[0:0:0:0:0:0:0:1]:28081/", "http://[::1]:28081"),
            ("https://127.0.0.1:8443", "https://127.0.0.1:8443"),
        ]
        for raw, expected in valid_cases:
            self.assertEqual(validate_engine_origin(raw), expected)

        rejected_cases = [
            "",
            "http://engine.example",
            "http://engine.example:28081",
            "http://localhost:28081",
            "http://127.0.0.1.evil.example:28081",
            "http://127.01.0.1:28081",
            "http://127.1:28081",
            "http://0.0.0.0:28081",
            "http://192.168.1.10:28081",
            "http://[::ffff:127.0.0.1]:28081",
            "https://user:pass@engine.example",
            "https://token@engine.example",
            "https://@engine.example",
            "https://:@engine.example",
            "https://engine.example/v1",
            "https://engine.example/foo/..",
            "https://engine.example/./",
            "https://engine.example//",
            "https://engine.example?token=secret",
            "https://engine.example#fragment",
            " https://engine.example",
            "https://engine.example ",
            "https://engine.example\\@evil.example",
            "https://engine.example\r\nX-Injected: 1",
            "https://engine.example:0",
            "https://engine.example:70000",
            "https://engine.example:abc",
            "http://[not-ipv6]:8080",
            "https://bad<host>.example",
            "https://bad>host.example",
            'https://bad"host.example',
            "https://bad;host.example",
            "https://bad,host.example",
            "https://bad^host.example",
            "https://bad|host.example",
            "grpc://127.0.0.1:50051",
            "javascript:alert(1)",
        ]
        for candidate in rejected_cases:
            with self.assertRaises(ValueError, msg=f"Expected origin rejection: {candidate!r}") as origin_ctx:
                validate_engine_origin(candidate)
            # Suppress exception chaining so raw invalid origins never persist on __cause__.
            self.assertIsNone(origin_ctx.exception.__cause__)

        # Ensure plaintext non-loopback HTTP surfaces the specific HTTPS-required error message.
        with self.assertRaisesRegex(ValueError, "HTTPS"):
            validate_engine_origin("http://localhost:28081")

    def test_call_and_execute_raw_wire_contract(self) -> None:
        """call() and execute_raw() send exact POST /v1/execute payloads and map lifecycle statuses."""

        def handler(req: BaseHTTPRequestHandler, recorded: RecordedRequest) -> None:
            """Serve distinct receipt states per operation to test unwrapping and raw receipts."""
            self.assertEqual(recorded.method, "POST")
            self.assertEqual(recorded.path, "/v1/execute")
            self.assertEqual(recorded.headers.get("authorization"), "Bearer fused-root-test-token-secret")
            self.assertEqual(recorded.headers.get("content-type"), "application/json")
            body = json.loads(recorded.body_text)
            op = body["operation"]
            # Completed native service call returning structured invoice payload.
            if op == "acme-billing:getInvoice":
                _send_json(
                    req,
                    200,
                    {
                        "executionId": "exec_invoice_1",
                        "operation": op,
                        "kind": "service",
                        "status": "succeeded",
                        "output": {"id": "inv_123", "amountCents": 4200},
                        "bucket_id": "bucket_prod",
                        "token_id": "tok_root",
                        "parent_token_id": None,
                    },
                )
                return
            # Async pending receipt for composed app capability.
            if op == "billing-ops:refundInvoice":
                _send_json(
                    req,
                    202,
                    {
                        "execution_id": "exec_refund_2",
                        "operation": op,
                        "kind": "app",
                        "status": "pending",
                        "read_handle": "handle_abc123",
                        "replayed": False,
                        "attempt": 1,
                        "created_at": "2026-12-28T22:00:00Z",
                    },
                )
                return
            # Completed receipt with falsy boolean output to ensure falsy values survive unwrapping.
            if op == "acme-billing:checkFlag":
                _send_json(
                    req,
                    200,
                    {
                        "executionId": "exec_flag_3",
                        "status": "completed",
                        "output": False,
                    },
                )
                return
            # Queued receipt must map to retryable 202 EXECUTION_PENDING in call().
            if op == "billing-ops:queuedJob":
                _send_json(req, 202, {"executionId": "exec_queued_4", "status": "queued"})
                return
            # Running receipt must also map to retryable 202 EXECUTION_PENDING in call().
            if op == "billing-ops:runningJob":
                _send_json(req, 202, {"executionId": "exec_running_5", "status": "running"})
                return
            # Indeterminate outcome must fail closed as non-retryable EXECUTION_INDETERMINATE.
            if op == "billing-ops:uncertainWrite":
                _send_json(
                    req,
                    200,
                    {
                        "executionId": "exec_indeterminate_6",
                        "status": "indeterminate",
                        "statusCode": 504,
                    },
                )
                return
            # Cancelled outcome without embedded error object maps to EXECUTION_CANCELLED.
            if op == "billing-ops:cancelledJob":
                _send_json(
                    req,
                    200,
                    {
                        "executionId": "exec_cancelled_7",
                        "status": "cancelled",
                        "statusCode": 499,
                    },
                )
                return
            _send_json(req, 404, {"error": {"code": "operation_not_found"}})

        with MockEngineServer(handler) as mock:
            client = create_fused(mock.origin, "fused-root-test-token-secret", timeout_ms=2000, max_response_bytes=4096)
            self.assertIsInstance(client, FusedClient)
            # Never expose bearer credentials or the removed execute_raw method on the client.
            self.assertFalse(hasattr(client, "token"))
            self.assertFalse(hasattr(client, "execute_raw"))
            self.assertNotIn("fused-root-test-token-secret", repr(client))
            self.assertNotIn("fused-root-test-token-secret", str(client))

            invoice_res = client.call(
                "acme-billing:getInvoice",
                {"invoiceId": "inv_123"},
                idempotency_key="idem-invoice-1",
                selector=RuntimeSelector(
                    end_user_ref="cust_42",
                    auth_type="oauth2",
                    auth_name="acme_oauth",
                    resource_id="res_9",
                    environment="prod",
                ),
                pagination=RuntimePaginationOptions(max_pages=3),
                wait_seconds=10,
            )
            self.assertEqual(invoice_res.status, "succeeded")
            self.assertEqual(invoice_res.output, {"id": "inv_123", "amountCents": 4200})
            self.assertEqual(
                json.loads(mock.requests[0].body_text),
                {
                    "operation": "acme-billing:getInvoice",
                    "input": {"invoiceId": "inv_123"},
                    "selector": {
                        "end_user_ref": "cust_42",
                        "auth_type": "oauth2",
                        "auth_name": "acme_oauth",
                        "resource_id": "res_9",
                        "environment": "prod",
                    },
                    "pagination": {"max_pages": 3},
                },
            )
            self.assertEqual(mock.requests[0].headers.get("idempotency-key"), "idem-invoice-1")
            self.assertEqual(mock.requests[0].headers.get("prefer"), "wait=10")

            # Async pending execution returns the pending ExecutionReceipt directly without throwing.
            pending_res = client.call(
                "billing-ops:refundInvoice",
                {"invoiceId": "inv_123", "reason": "duplicate_charge"},
                async_mode=True,
                wait_seconds=0,
            )
            self.assertEqual(pending_res.execution_id, "exec_refund_2")
            self.assertEqual(pending_res.operation, "billing-ops:refundInvoice")
            self.assertEqual(pending_res.kind, "app")
            self.assertEqual(pending_res.status, "pending")
            self.assertEqual(pending_res.read_handle, "handle_abc123")
            # Redact read_handle from repr/str so receipts can be logged safely without leaking handles.
            self.assertNotIn("handle_abc123", repr(pending_res))
            self.assertNotIn("handle_abc123", str(pending_res))
            self.assertIs(pending_res.replayed, False)
            self.assertEqual(pending_res.attempt, 1)
            self.assertEqual(pending_res.created_at, "2026-12-28T22:00:00Z")
            self.assertEqual(mock.requests[1].headers.get("prefer"), "respond-async, wait=0")

            # Omitted input normalizes to `{}` and falsy `False` output is preserved verbatim on receipt.output.
            flag_res = client.call("acme-billing:checkFlag")
            self.assertEqual(flag_res.status, "completed")
            self.assertIs(flag_res.output, False)
            self.assertEqual(
                json.loads(mock.requests[2].body_text),
                {"operation": "acme-billing:checkFlag", "input": {}},
            )

            # Queued and running states return their non-terminal ExecutionReceipt cleanly.
            for op, expected_status, exec_id in (
                ("billing-ops:queuedJob", "queued", "exec_queued_4"),
                ("billing-ops:runningJob", "running", "exec_running_5"),
            ):
                non_term = client.call(op, {})
                self.assertEqual(non_term.status, expected_status)
                self.assertEqual(non_term.execution_id, exec_id)

            # Indeterminate returns status="indeterminate" with a synthesized non-retryable error detail.
            ind_res = client.call("billing-ops:uncertainWrite", {})
            self.assertEqual(ind_res.status, "indeterminate")
            self.assertEqual(ind_res.status_code, 504)
            self.assertEqual(ind_res.execution_id, "exec_indeterminate_6")
            self.assertIsNotNone(ind_res.error)
            self.assertEqual(ind_res.error.code, "EXECUTION_INDETERMINATE")  # type: ignore[union-attr]
            self.assertIs(ind_res.error.retryable, False)  # type: ignore[union-attr]

            # Cancelled returns status="cancelled" with a synthesized non-retryable EXECUTION_CANCELLED error.
            cancel_res = client.call("billing-ops:cancelledJob", {})
            self.assertEqual(cancel_res.status, "cancelled")
            self.assertEqual(cancel_res.status_code, 499)
            self.assertEqual(cancel_res.execution_id, "exec_cancelled_7")
            self.assertIsNotNone(cancel_res.error)
            self.assertEqual(cancel_res.error.code, "EXECUTION_CANCELLED")  # type: ignore[union-attr]
            self.assertIs(cancel_res.error.retryable, False)  # type: ignore[union-attr]

    def test_catalog_normalization_and_validation(self) -> None:
        """catalog() parses GET /v1/catalog snake_case/camelCase fields and fails closed on invalid shapes."""
        mode = {"value": "valid"}

        def handler(req: BaseHTTPRequestHandler, recorded: RecordedRequest) -> None:
            """Return either a valid catalog or a malformed catalog payload."""
            self.assertEqual(recorded.method, "GET")
            self.assertEqual(recorded.path, "/v1/catalog")
            self.assertIsNone(recorded.headers.get("content-type"))
            # Switch between valid catalog and malformed non-array operations.
            if mode["value"] == "valid":
                _send_json(
                    req,
                    200,
                    {
                        "schema_version": "1",
                        "transports": ["runtime", "mcp"],
                        "operations": [
                            {
                                "operation": "acme-billing:getInvoice",
                                "kind": "service",
                                "target": "acme-billing",
                                "version": "1.0.0",
                                "description": "Fetch one invoice",
                                "idempotency": "on",
                                "input_schema": {"type": "object", "properties": {"invoiceId": {"type": "string"}}},
                                "output_schema": {"type": "object", "properties": {"id": {"type": "string"}}},
                                "input_optional": False,
                            }
                        ],
                        "events": [
                            {
                                "event": "github/repo-a:push",
                                "service": "github",
                                "webhook_name": "repo-a",
                                "description": "Push event",
                                "payload_schema": {"type": "object"},
                            }
                        ],
                    },
                )
                return
            _send_json(req, 200, {"operations": "not-an-array"})

        with MockEngineServer(handler) as mock:
            client = create_fused(mock.origin, "fused-catalog-token")
            catalog = client.catalog()
            self.assertEqual(
                catalog,
                CatalogResponse(
                    schema_version="1",
                    transports=["runtime", "mcp"],
                    operations=[
                        CatalogOperationDescriptor(
                            operation="acme-billing:getInvoice",
                            kind="service",
                            target="acme-billing",
                            version="1.0.0",
                            description="Fetch one invoice",
                            idempotency="on",
                            input_schema={"type": "object", "properties": {"invoiceId": {"type": "string"}}},
                            output_schema={"type": "object", "properties": {"id": {"type": "string"}}},
                            input_optional=False,
                        )
                    ],
                    events=[
                        CatalogEventDescriptor(
                            event="github/repo-a:push",
                            service="github",
                            webhook_name="repo-a",
                            description="Push event",
                            payload_schema={"type": "object"},
                        )
                    ],
                ),
            )

            mode["value"] = "invalid"
            with self.assertRaises(FusedRuntimeError) as ctx:
                client.catalog()
            self.assertEqual(ctx.exception.code, "RUNTIME_RESPONSE_INVALID")

    def test_executions_get_and_rerun_and_local_guards(self) -> None:
        """executions.get and executions.rerun encode IDs, send read handles, and reject unsafe inputs locally."""

        def handler(req: BaseHTTPRequestHandler, recorded: RecordedRequest) -> None:
            """Serve encoded GET execution and POST rerun routes."""
            # Match percent-encoded execution ID on GET route.
            if recorded.method == "GET" and recorded.path == "/v1/executions/exec_01%3Aalpha":
                self.assertEqual(recorded.headers.get("x-execution-read-handle"), "rh_secret_handle")
                _send_json(
                    req,
                    200,
                    {
                        "executionId": "exec_01:alpha",
                        "status": "succeeded",
                        "output": {"refundId": "ref_77"},
                        "completedAt": "2026-12-28T22:10:00Z",
                    },
                )
                return
            # Match percent-encoded execution ID on POST rerun route with headers and empty JSON object body.
            if recorded.method == "POST" and recorded.path == "/v1/executions/exec_01%3Aalpha/rerun":
                self.assertEqual(recorded.headers.get("x-execution-read-handle"), "rh_rerun_handle")
                self.assertEqual(recorded.headers.get("idempotency-key"), "rerun-key-1")
                self.assertEqual(recorded.headers.get("prefer"), "respond-async, wait=5")
                self.assertEqual(recorded.body_text, "{}")
                _send_json(
                    req,
                    202,
                    {
                        "executionId": "exec_01:alpha",
                        "status": "running",
                        "attempt": 2,
                    },
                )
                return
            _send_json(req, 404, {"error": {"code": "execution_not_found"}})

        with MockEngineServer(handler) as mock:
            client = create_fused(mock.origin, "fused-exec-token")
            fetched = client.executions.get("exec_01:alpha", read_handle="rh_secret_handle")
            self.assertEqual(fetched.execution_id, "exec_01:alpha")
            self.assertEqual(fetched.status, "succeeded")
            self.assertEqual(fetched.output, {"refundId": "ref_77"})
            self.assertEqual(fetched.completed_at, "2026-12-28T22:10:00Z")

            rerun = client.executions.rerun(
                "exec_01:alpha",
                read_handle="rh_rerun_handle",
                idempotency_key="rerun-key-1",
                async_mode=True,
                wait_seconds=5,
            )
            self.assertEqual(rerun.execution_id, "exec_01:alpha")
            self.assertEqual(rerun.status, "running")
            self.assertEqual(rerun.attempt, 2)

            # Malformed execution IDs and non-ASCII/control header values must fail locally with zero requests.
            prior_count = len(mock.requests)
            for bad_id in ("", "..", "../tokens", "a/b", "exec id", "-leading", "exec?x=1", "exec#frag", "execé"):
                with self.assertRaisesRegex(ValueError, "execution_id"):
                    client.executions.get(bad_id)
                with self.assertRaisesRegex(ValueError, "execution_id"):
                    client.executions.rerun(bad_id)
            for bad_handle in ("handle-café", "handle-🔑", "handle space", "handle\r\nX: 1", ""):
                with self.assertRaisesRegex(ValueError, "read_handle"):
                    client.executions.get("exec_01", read_handle=bad_handle)
                with self.assertRaisesRegex(ValueError, "read_handle"):
                    client.executions.rerun("exec_01", read_handle=bad_handle)
            with self.assertRaisesRegex(ValueError, "idempotency key"):
                client.executions.rerun("exec_01", idempotency_key="idem-café")
            self.assertEqual(len(mock.requests), prior_count)

    def test_tokens_create_substitute_and_depth_one_enforcement(self) -> None:
        """tokens.create_substitute serializes §3.1 wire JSON, maps 403s, and enforces depth-1 can_delegate=False."""
        mode = {"value": "ok"}

        def handler(req: BaseHTTPRequestHandler, recorded: RecordedRequest) -> None:
            """Serve valid substitute tokens, 403 depth-2 denials, and anomalous can_delegate payloads."""
            self.assertEqual(recorded.method, "POST")
            self.assertEqual(recorded.path, "/v1/tokens/substitute")
            current = mode["value"]
            # Depth-2 delegation denial must sanitize diagnostic messages and keep code/status.
            if current == "forbidden":
                _send_json(
                    req,
                    403,
                    {
                        "error": {
                            "code": "token_delegation_forbidden",
                            "message": "substitute token secret_hash_xyz cannot delegate further",
                        }
                    },
                )
                return
            # Return anomalous can_delegate values to verify strict `is False` enforcement.
            if current in ("true", "string_true", "string_false", "int_one", "int_zero", "null"):
                anomalous_values: dict[str, Any] = {
                    "true": True,
                    "string_true": "true",
                    "string_false": "false",
                    "int_one": 1,
                    "int_zero": 0,
                    "null": None,
                }
                _send_json(
                    req,
                    201,
                    {
                        "token": "fused-sub-bad",
                        "id": "tok_sub_bad",
                        "parent_token_id": "tok_root",
                        "can_delegate": anomalous_values[current],
                    },
                )
                return
            _send_json(
                req,
                201,
                {
                    "token": "fused-sub-ephemeral-secret",
                    "id": "tok_sub_1",
                    "parent_token_id": "tok_root_1",
                    "name": "triage-agent-session-4821",
                    "allow": ["acme-billing:getInvoice", "billing-ops:refundInvoice"],
                    "version_pins": {"acme-billing": "1.0.0"},
                    "events": [],
                    "transports": ["mcp"],
                    "expires_at": "2026-12-28T23:15:00Z",
                    "rate_limit_rpm": 20,
                    "concurrency_limit": 4,
                    "can_delegate": False,
                },
            )

        with MockEngineServer(handler) as mock:
            client = create_fused(mock.origin, "fused-parent-token")
            minted = client.tokens.create_substitute(
                CreateSubstituteTokenRequest(
                    name="triage-agent-session-4821",
                    allow=["acme-billing:getInvoice", "billing-ops:refundInvoice"],
                    version_pins={"acme-billing": "1.0.0"},
                    events=[],
                    transports=["mcp"],
                    bindings=[
                        SubstituteTokenBinding(
                            service="acme-billing",
                            auth_name="acme_oauth",
                            end_user_ref="cust_42",
                            resource_id="res_acct_7",
                        )
                    ],
                    expires_in=900,
                    rate_limit_rpm=20,
                    concurrency_limit=4,
                )
            )
            self.assertEqual(
                json.loads(mock.requests[0].body_text),
                {
                    "name": "triage-agent-session-4821",
                    "allow": ["acme-billing:getInvoice", "billing-ops:refundInvoice"],
                    "version_pins": {"acme-billing": "1.0.0"},
                    "events": [],
                    "transports": ["mcp"],
                    "bindings": [
                        {
                            "service": "acme-billing",
                            "auth_name": "acme_oauth",
                            "end_user_ref": "cust_42",
                            "resource_id": "res_acct_7",
                        }
                    ],
                    "expires_in": 900,
                    "rate_limit_rpm": 20,
                    "concurrency_limit": 4,
                },
            )
            self.assertEqual(
                minted,
                CreateSubstituteTokenResponse(
                    token="fused-sub-ephemeral-secret",
                    token_id="tok_sub_1",
                    parent_token_id="tok_root_1",
                    can_delegate=False,
                    name="triage-agent-session-4821",
                    allow=["acme-billing:getInvoice", "billing-ops:refundInvoice"],
                    version_pins={"acme-billing": "1.0.0"},
                    events=[],
                    transports=["mcp"],
                    expires_at="2026-12-28T23:15:00Z",
                    rate_limit_rpm=20,
                    concurrency_limit=4,
                ),
            )
            # Redact one-time plaintext substitute token from repr/str while preserving dataclass equality.
            self.assertNotIn("fused-sub-ephemeral-secret", repr(minted))
            self.assertNotIn("fused-sub-ephemeral-secret", str(minted))
            self.assertNotEqual(
                minted,
                CreateSubstituteTokenResponse(
                    token="fused-sub-different-secret",
                    token_id="tok_sub_1",
                    parent_token_id="tok_root_1",
                    can_delegate=False,
                    name="triage-agent-session-4821",
                    allow=["acme-billing:getInvoice", "billing-ops:refundInvoice"],
                    version_pins={"acme-billing": "1.0.0"},
                    events=[],
                    transports=["mcp"],
                    expires_at="2026-12-28T23:15:00Z",
                    rate_limit_rpm=20,
                    concurrency_limit=4,
                ),
            )

            # Dict form with absolute RFC 3339 expires_at serializes cleanly to wire `expires_at`.
            client.tokens.create_substitute(
                {
                    "name": "absolute-expiry-sub",
                    "allow": ["acme-billing:*"],
                    "expires_at": "2026-12-29T00:00:00.123456789Z",
                }
            )
            self.assertEqual(
                json.loads(mock.requests[1].body_text),
                {
                    "name": "absolute-expiry-sub",
                    "allow": ["acme-billing:*"],
                    "expires_at": "2026-12-29T00:00:00.123456789Z",
                },
            )

            # Depth-2 403 denial surfaces sanitized token_delegation_forbidden without leaking messages.
            mode["value"] = "forbidden"
            with self.assertRaises(FusedRuntimeError) as forbidden_ctx:
                client.tokens.create_substitute({"name": "depth-2", "allow": ["acme-billing:getInvoice"]})
            self.assertEqual(forbidden_ctx.exception.code, "token_delegation_forbidden")
            self.assertEqual(forbidden_ctx.exception.status, 403)
            self.assertIs(forbidden_ctx.exception.retryable, False)
            self.assertNotIn("secret_hash_xyz", str(forbidden_ctx.exception))

            # Every non-False can_delegate or camelCase canDelegate response fails closed.
            for bad_mode in ("true", "string_true", "string_false", "int_one", "int_zero", "null"):
                mode["value"] = bad_mode
                with self.assertRaises(FusedRuntimeError) as bad_ctx:
                    client.tokens.create_substitute({"name": "check", "allow": ["acme-billing:getInvoice"]})
                self.assertEqual(bad_ctx.exception.code, "RUNTIME_RESPONSE_INVALID")

            # Local validation failures must reject before sending any HTTP requests.
            before_invalid = len(mock.requests)
            invalid_requests: list[tuple[Any, str]] = [
                ({"name": "   ", "allow": ["acme-billing:getInvoice"]}, "substitute token name"),
                ({"name": "dead", "allow": [], "events": []}, "at least one allowed operation or event"),
                (
                    {
                        "name": "both-expiries",
                        "allow": ["acme-billing:getInvoice"],
                        "expires_in": 60,
                        "expires_at": "2026-12-29T00:00:00Z",
                    },
                    "both expires_in and expires_at",
                ),
                ({"name": "bad-date", "allow": ["a:b"], "expires_at": "2026-02-30T00:00:00Z"}, "expires_at"),
                ({"name": "bad-date-fmt", "allow": ["a:b"], "expires_at": "2026-12-29"}, "expires_at"),
                ({"name": "bad-pins", "allow": ["a:b"], "version_pins": ["1.0.0"]}, "version_pins"),
                ({"name": "bad-pins-empty", "allow": ["a:b"], "version_pins": {"svc": ""}}, "version_pins"),
                ({"name": "bad-transport", "allow": ["a:b"], "transports": ["graphql"]}, "transport"),
                ({"name": "empty-binding", "allow": ["a:b"], "bindings": [{"service": "svc"}]}, "binding"),
                ({"name": "zero-ttl", "allow": ["a:b"], "expires_in": 0}, "expires_in"),
                ({"name": "bool-ttl", "allow": ["a:b"], "expires_in": True}, "expires_in"),
                ({"name": "neg-rpm", "allow": ["a:b"], "rate_limit_rpm": -1}, "rate_limit_rpm"),
                ({"name": "float-conc", "allow": ["a:b"], "concurrency_limit": 1.5}, "concurrency_limit"),
            ]
            for payload, pattern in invalid_requests:
                with self.assertRaisesRegex(ValueError, pattern) as sub_err_ctx:
                    client.tokens.create_substitute(payload)
                # Suppress __cause__ on validation errors so raw dates or request fragments never leak.
                self.assertIsNone(sub_err_ctx.exception.__cause__)
            self.assertEqual(len(mock.requests), before_invalid)

    def test_redirects_blocked_fail_closed(self) -> None:
        """All 3xx redirects fail closed with RUNTIME_REDIRECT_REJECTED and never forward tokens."""
        stolen_hits = {"count": 0}
        redirect_status = {"code": 302}

        def handler(req: BaseHTTPRequestHandler, recorded: RecordedRequest) -> None:
            """Issue a 3xx redirect and track whether the redirect target is ever contacted."""
            # Count any erroneous follow-up request to the redirect Location target.
            if recorded.path == "/stolen":
                stolen_hits["count"] += 1
                _send_json(req, 200, {"executionId": "exec_bad", "status": "succeeded", "output": {}})
                return
            req.send_response(redirect_status["code"])
            req.send_header("Location", "/stolen")
            req.send_header("Content-Length", "0")
            req.end_headers()

        with MockEngineServer(handler) as mock:
            client = create_fused(mock.origin, "fused-secret-bearer")
            for status_code in (300, 301, 302, 303, 304, 307, 308):
                redirect_status["code"] = status_code
                with self.assertRaises(FusedRuntimeError) as ctx:
                    client.call("acme-billing:getInvoice", {"invoiceId": "inv_1"})
                self.assertEqual(ctx.exception.code, "RUNTIME_REDIRECT_REJECTED")
                self.assertEqual(ctx.exception.status, status_code)
                self.assertIs(ctx.exception.retryable, False)
            self.assertEqual(stolen_hits["count"], 0)

    def test_response_size_media_and_json_bounds(self) -> None:
        """Oversized responses (Content-Length and chunked), bad media types, and bad JSON fail closed."""
        mode = {"value": "content-length"}

        def handler(req: BaseHTTPRequestHandler, _recorded: RecordedRequest) -> None:
            """Emit distinct oversized, non-JSON, malformed, and valid +json response fixtures."""
            current = mode["value"]
            # Oversized Content-Length declared upfront.
            if current == "content-length":
                body = json.dumps({"executionId": "e1", "status": "succeeded", "output": "a" * 500}).encode("utf-8")
                req.send_response(200)
                req.send_header("Content-Type", "application/json")
                req.send_header("Content-Length", str(len(body)))
                req.end_headers()
                req.wfile.write(body)
                return
            # Oversized chunked HTTP/1.1 transfer without Content-Length.
            if current == "chunked-stream":
                req.send_response(200)
                req.send_header("Content-Type", "application/json")
                req.send_header("Transfer-Encoding", "chunked")
                req.end_headers()
                for part in (b'{"executionId":"e1","status":"succeeded","output":"', b"b" * 300, b'"}'):
                    req.wfile.write(f"{len(part):x}\r\n".encode("ascii") + part + b"\r\n")
                    req.wfile.flush()
                req.wfile.write(b"0\r\n\r\n")
                return
            # Non-JSON SSE response.
            if current == "non-json-media":
                body = b'data: {"executionId":"e1"}\n\n'
                req.send_response(200)
                req.send_header("Content-Type", "text/event-stream")
                req.send_header("Content-Length", str(len(body)))
                req.end_headers()
                req.wfile.write(body)
                return
            # Non-application `+json` suffix must be rejected.
            if current == "text-plus-json":
                body = b'{"executionId":"e1","status":"succeeded","output":{}}'
                req.send_response(200)
                req.send_header("Content-Type", "text/foo+json")
                req.send_header("Content-Length", str(len(body)))
                req.end_headers()
                req.wfile.write(body)
                return
            # Empty application/+json subtype must be rejected.
            if current == "empty-app-plus-json":
                body = b'{"executionId":"e1","status":"succeeded","output":{}}'
                req.send_response(200)
                req.send_header("Content-Type", "application/+json")
                req.send_header("Content-Length", str(len(body)))
                req.end_headers()
                req.wfile.write(body)
                return
            # Syntactically corrupt JSON body.
            if current == "invalid-json":
                body = b"{broken-json"
                req.send_response(200)
                req.send_header("Content-Type", "application/json")
                req.send_header("Content-Length", str(len(body)))
                req.end_headers()
                req.wfile.write(body)
                return
            # Invalid UTF-8 bytes must fail closed.
            if current == "invalid-utf8":
                body = b"\xff\xfe\xfd"
                req.send_response(200)
                req.send_header("Content-Type", "application/json")
                req.send_header("Content-Length", str(len(body)))
                req.end_headers()
                req.wfile.write(body)
                return
            # JSON array envelope instead of object.
            if current == "array-json":
                _send_json(req, 200, ["not", "an", "object"])
                return
            # Valid structured `application/*+json` response.
            body = json.dumps({"executionId": "exec_vnd", "status": "succeeded", "output": {"ok": True}}).encode("utf-8")
            req.send_response(200)
            req.send_header("Content-Type", "application/vnd.fused+json; charset=utf-8")
            req.send_header("Content-Length", str(len(body)))
            req.end_headers()
            req.wfile.write(body)

        with MockEngineServer(handler) as mock:
            client = create_fused(mock.origin, "fused-bounds-token", max_response_bytes=128)
            expected_by_mode = [
                ("content-length", "RUNTIME_RESPONSE_TOO_LARGE"),
                ("chunked-stream", "RUNTIME_RESPONSE_TOO_LARGE"),
                ("non-json-media", "RUNTIME_RESPONSE_NOT_JSON"),
                ("text-plus-json", "RUNTIME_RESPONSE_NOT_JSON"),
                ("empty-app-plus-json", "RUNTIME_RESPONSE_NOT_JSON"),
                ("invalid-json", "RUNTIME_RESPONSE_INVALID"),
                ("invalid-utf8", "RUNTIME_RESPONSE_INVALID"),
                ("array-json", "RUNTIME_RESPONSE_INVALID"),
            ]
            for fixture, expected_code in expected_by_mode:
                mode["value"] = fixture
                with self.assertRaises(FusedRuntimeError, msg=f"Fixture {fixture}") as ctx:
                    client.call("acme-billing:getInvoice", {"invoiceId": "1"})
                self.assertEqual(ctx.exception.code, expected_code)
                self.assertIs(ctx.exception.retryable, False)
                # Never chain JSONDecodeError/UnicodeDecodeError onto __cause__ where raw response bytes live.
                self.assertIsNone(ctx.exception.__cause__)

            mode["value"] = "valid-plus-json"
            vnd_res = client.call("acme-billing:getInvoice", {"invoiceId": "1"})
            self.assertEqual(vnd_res.status, "succeeded")
            self.assertEqual(vnd_res.output, {"ok": True})

    def test_idempotency_headers_and_zero_auto_retry(self) -> None:
        """Idempotency keys auto-generate, validate ASCII, support opt-out, and never auto-retry socket drops."""
        drop_next = {"value": False}

        def handler(req: BaseHTTPRequestHandler, _recorded: RecordedRequest) -> None:
            """Abruptly drop the TCP connection when drop_next is armed, else succeed."""
            # Trigger an abrupt mid-request socket drop to assert zero silent client retries.
            if drop_next["value"]:
                # Signal HTTP/1.1 BaseHTTPRequestHandler to exit its keep-alive loop so rfile/wfile close the fd immediately.
                req.close_connection = True
                req.connection.close()
                return
            _send_json(req, 200, {"executionId": "exec_ok", "status": "succeeded", "output": {"ok": True}})

        with MockEngineServer(handler) as mock:
            client = create_fused(mock.origin, "fused-idem-token")
            client.call("acme-billing:getInvoice", {"invoiceId": "1"})
            client.call("acme-billing:getInvoice", {"invoiceId": "2"})
            client.call("acme-billing:getInvoice", {"invoiceId": "3"}, idempotency_key="custom-idem-3")
            client.call("acme-billing:getInvoice", {"invoiceId": "4"}, idempotency=False)

            key0 = mock.requests[0].headers.get("idempotency-key", "")
            key1 = mock.requests[1].headers.get("idempotency-key", "")
            self.assertRegex(key0, _UUID_V4_PATTERN)
            self.assertRegex(key1, _UUID_V4_PATTERN)
            self.assertNotEqual(key0, key1)
            self.assertEqual(mock.requests[2].headers.get("idempotency-key"), "custom-idem-3")
            self.assertIsNone(mock.requests[3].headers.get("idempotency-key"))

            # Local validation rejects contradictory flags, non-ASCII keys, and malformed selector/pagination shapes.
            prior = len(mock.requests)
            with self.assertRaisesRegex(ValueError, "idempotency_key"):
                client.call("acme-billing:getInvoice", {}, idempotency=False, idempotency_key="bad")
            for bad_key in ("key-café", "key-🔑", "key space", "key\nline", ""):
                with self.assertRaisesRegex(ValueError, "idempotency key"):
                    client.call("acme-billing:getInvoice", {}, idempotency_key=bad_key)
            for bad_shape in ("bad", 123, []):
                with self.assertRaisesRegex(ValueError, "Invalid Fused selector"):
                    client.call("acme-billing:getInvoice", {}, selector=bad_shape)  # type: ignore[arg-type]
                with self.assertRaisesRegex(ValueError, "Invalid Fused pagination bound"):
                    client.call("acme-billing:getInvoice", {}, pagination=bad_shape)  # type: ignore[arg-type]
            self.assertEqual(len(mock.requests), prior)

            # Ambiguous socket drop must fail after exactly one attempt with zero auto-retry.
            before_drop = len(mock.requests)
            drop_next["value"] = True
            with self.assertRaises(FusedRuntimeError) as drop_ctx:
                client.call("billing-ops:refundInvoice", {"invoiceId": "inv_9"})
            self.assertEqual(drop_ctx.exception.code, "RUNTIME_NETWORK_ERROR")
            self.assertEqual(drop_ctx.exception.status, 0)
            self.assertIs(drop_ctx.exception.retryable, True)
            self.assertEqual(len(mock.requests), before_drop + 1)

    def test_sanitized_errors_and_timeouts(self) -> None:
        """Error responses hide upstream messages/HTML/secrets, and slow headers/bodies time out cleanly."""
        mode = {"value": "http-secret"}

        def handler(req: BaseHTTPRequestHandler, _recorded: RecordedRequest) -> None:
            """Emit sanitized-error test cases plus slow-header and slow-body stalls."""
            current = mode["value"]
            # Forbidden response carrying sensitive diagnostic text that must never leak.
            if current == "http-secret":
                _send_json(
                    req,
                    403,
                    {
                        "error": {
                            "code": "operation_not_allowed",
                            "message": "Bearer secret_leak_abc allowlist=[acme-billing:createRefund]",
                            "executionId": "exec_denied_1",
                        }
                    },
                )
                return
            # Unsafe error code containing spaces/secrets must fall back to HTTP_500.
            if current == "http-unsafe-code":
                _send_json(req, 500, {"error": {"code": "provider failed bearer=super_secret_token"}})
                return
            # HTML 502 gateway error page must fall back to retryable HTTP_502 without leaking HTML.
            if current == "http-html-502":
                body = b"<html><body>Upstream secret_proxy_dump</body></html>"
                req.send_response(502)
                req.send_header("Content-Type", "text/html")
                req.send_header("Content-Length", str(len(body)))
                req.end_headers()
                req.wfile.write(body)
                return
            # 429 without explicit retryable defaults to retryable=True.
            if current == "http-429":
                _send_json(req, 429, {"error": {"code": "rate_limit_exceeded"}})
                return
            # 200 OK failed receipt carrying raw provider secret message.
            if current == "failed-receipt":
                _send_json(
                    req,
                    200,
                    {
                        "executionId": "exec_fail_9",
                        "status": "failed",
                        "statusCode": 503,
                        "error": {
                            "code": "provider_unavailable",
                            "message": "RAW_PROVIDER_BODY_SECRET",
                            "retryable": True,
                        },
                    },
                )
                return
            # Receipt claiming succeeded while also carrying an error must still fail closed.
            if current == "succeeded-with-error":
                _send_json(
                    req,
                    200,
                    {
                        "executionId": "exec_conflict_10",
                        "status": "succeeded",
                        "output": {"ok": True},
                        "error": {"code": "post_validation_failed"},
                    },
                )
                return
            # Stall before writing headers to exercise request timeout.
            if current == "hang-headers":
                time.sleep(0.35)
                return
            # Send headers immediately then stall mid-body to exercise end-to-end body timeout.
            req.send_response(200)
            req.send_header("Content-Type", "application/json")
            req.send_header("Content-Length", "100")
            req.end_headers()
            req.wfile.write(b'{"executionId":"exec_slow","status":"succeeded","output":')
            req.wfile.flush()
            time.sleep(0.35)

        with MockEngineServer(handler) as mock:
            client = create_fused(mock.origin, "fused-err-token", timeout_ms=2000)

            mode["value"] = "http-secret"
            with self.assertRaises(FusedRuntimeError) as ctx:
                client.call("acme-billing:createRefund", {"invoiceId": "1"})
            self.assertEqual(ctx.exception.code, "operation_not_allowed")
            self.assertEqual(str(ctx.exception), "operation_not_allowed")
            self.assertEqual(ctx.exception.status, 403)
            self.assertIs(ctx.exception.retryable, False)
            self.assertEqual(ctx.exception.execution_id, "exec_denied_1")
            self.assertNotIn("secret_leak_abc", str(ctx.exception))
            self.assertNotIn("allowlist", str(ctx.exception))

            mode["value"] = "http-unsafe-code"
            with self.assertRaises(FusedRuntimeError) as ctx:
                client.call("acme-billing:getInvoice", {"invoiceId": "1"})
            self.assertEqual(ctx.exception.code, "HTTP_500")
            self.assertNotIn("super_secret_token", str(ctx.exception))

            mode["value"] = "http-html-502"
            with self.assertRaises(FusedRuntimeError) as ctx:
                client.call("acme-billing:getInvoice", {"invoiceId": "1"})
            self.assertEqual(ctx.exception.code, "HTTP_502")
            self.assertEqual(ctx.exception.status, 502)
            self.assertIs(ctx.exception.retryable, True)
            self.assertNotIn("secret_proxy_dump", str(ctx.exception))

            mode["value"] = "http-429"
            with self.assertRaises(FusedRuntimeError) as ctx:
                client.call("acme-billing:getInvoice", {"invoiceId": "1"})
            self.assertEqual(ctx.exception.code, "rate_limit_exceeded")
            self.assertEqual(ctx.exception.status, 429)
            self.assertIs(ctx.exception.retryable, True)

            mode["value"] = "failed-receipt"
            failed_res = client.call("acme-billing:getInvoice", {"invoiceId": "1"})
            self.assertEqual(failed_res.status, "failed")
            self.assertEqual(failed_res.status_code, 503)
            self.assertEqual(failed_res.execution_id, "exec_fail_9")
            self.assertIsNotNone(failed_res.error)
            self.assertEqual(failed_res.error.code, "provider_unavailable")  # type: ignore[union-attr]
            self.assertIs(failed_res.error.retryable, True)  # type: ignore[union-attr]

            mode["value"] = "succeeded-with-error"
            with self.assertRaises(FusedRuntimeError) as ctx:
                client.call("acme-billing:getInvoice", {"invoiceId": "1"})
            self.assertEqual(ctx.exception.code, "post_validation_failed")
            self.assertEqual(ctx.exception.execution_id, "exec_conflict_10")

            mode["value"] = "hang-headers"
            with self.assertRaises(FusedRuntimeError) as ctx:
                client.call("acme-billing:getInvoice", {"invoiceId": "1"}, timeout_ms=80)
            self.assertEqual(ctx.exception.code, "RUNTIME_TIMEOUT")
            self.assertEqual(ctx.exception.status, 408)
            self.assertIs(ctx.exception.retryable, True)

            mode["value"] = "hang-body"
            with self.assertRaises(FusedRuntimeError) as ctx:
                client.call("acme-billing:getInvoice", {"invoiceId": "1"}, timeout_ms=80)
            self.assertEqual(ctx.exception.code, "RUNTIME_TIMEOUT")
            self.assertEqual(ctx.exception.status, 408)
            self.assertIs(ctx.exception.retryable, True)

    def test_client_construction_guards(self) -> None:
        """Client construction rejects invalid tokens, timeouts, and response ceilings upfront."""
        with self.assertRaisesRegex(ValueError, "HTTPS"):
            create_fused("http://remote.example", "tok")
        for bad_token in ("", "tok\r\nEvil: 1", "tok space", "tok-café", "x" * 8193):
            with self.assertRaisesRegex(ValueError, "token"):
                create_fused("https://engine.example", bad_token)
        for bad_timeout in (0, -1, True, 600_001):
            with self.assertRaisesRegex(ValueError, "timeout"):
                create_fused("https://engine.example", "tok", timeout_ms=bad_timeout)  # type: ignore[arg-type]
        for bad_limit in (0, -1, False, 64 * 1024 * 1024 + 1):
            with self.assertRaisesRegex(ValueError, "response limit"):
                create_fused("https://engine.example", "tok", max_response_bytes=bad_limit)  # type: ignore[arg-type]

        # Direct FusedRuntimeError construction also sanitizes unsafe codes and execution IDs.
        err = FusedRuntimeError("unsafe code with spaces", 500, False, execution_id="../bad")
        self.assertEqual(err.code, "RUNTIME_ERROR")
        self.assertEqual(str(err), "RUNTIME_ERROR")
        self.assertIsNone(err.execution_id)

    def test_async_fused_client_delegation(self) -> None:
        """AsyncFusedClient delegates every endpoint cleanly via asyncio.to_thread with full parity."""

        def handler(req: BaseHTTPRequestHandler, recorded: RecordedRequest) -> None:
            """Serve execute, catalog, executions.get, executions.rerun, and tokens.create_substitute."""
            # Route POST /v1/execute calls.
            if recorded.method == "POST" and recorded.path == "/v1/execute":
                body = json.loads(recorded.body_text)
                _send_json(
                    req,
                    200,
                    {
                        "executionId": "exec_async_1",
                        "operation": body["operation"],
                        "status": "succeeded",
                        "output": {"echo": body["input"]},
                    },
                )
                return
            # Route GET /v1/catalog calls.
            if recorded.method == "GET" and recorded.path == "/v1/catalog":
                _send_json(
                    req,
                    200,
                    {
                        "schema_version": "1",
                        "operations": [{"operation": "acme:ping", "kind": "service"}],
                        "events": [],
                    },
                )
                return
            # Route GET /v1/executions/{id}.
            if recorded.method == "GET" and recorded.path == "/v1/executions/exec_async_1":
                self.assertEqual(recorded.headers.get("x-execution-read-handle"), "rh_async")
                _send_json(req, 200, {"executionId": "exec_async_1", "status": "succeeded", "output": {"ok": 1}})
                return
            # Route POST /v1/executions/{id}/rerun.
            if recorded.method == "POST" and recorded.path == "/v1/executions/exec_async_1/rerun":
                _send_json(req, 202, {"executionId": "exec_async_1", "status": "queued", "attempt": 2})
                return
            # Route POST /v1/tokens/substitute.
            if recorded.method == "POST" and recorded.path == "/v1/tokens/substitute":
                _send_json(
                    req,
                    201,
                    {
                        "token": "fused-sub-async",
                        "id": "tok_sub_async",
                        "parent_token_id": "tok_parent_async",
                        "can_delegate": False,
                    },
                )
                return
            _send_json(req, 404, {"error": {"code": "not_found"}})

        async def run_async_flow(origin: str) -> None:
            """Exercise all AsyncFusedClient endpoints concurrently and sequentially."""
            async with create_async_fused(origin, "fused-async-secret") as client:
                self.assertIsInstance(client, AsyncFusedClient)
                self.assertFalse(hasattr(client, "token"))
                self.assertFalse(hasattr(client, "execute_raw"))
                self.assertNotIn("fused-async-secret", repr(client))

                first_res, second_res, cat = await asyncio.gather(
                    client.call("acme:ping", {"hello": "world"}),
                    client.call("acme:ping", {"raw": True}),
                    client.catalog(),
                )
                self.assertEqual(first_res.status, "succeeded")
                self.assertEqual(first_res.output, {"echo": {"hello": "world"}})
                self.assertEqual(second_res.execution_id, "exec_async_1")
                self.assertEqual(len(cat.operations), 1)
                self.assertEqual(cat.operations[0].operation, "acme:ping")

                fetched = await client.executions.get("exec_async_1", read_handle="rh_async")
                self.assertEqual(fetched.output, {"ok": 1})

                rerun = await client.executions.rerun("exec_async_1", async_mode=True)
                self.assertEqual(rerun.status, "queued")
                self.assertEqual(rerun.attempt, 2)

                sub = await client.tokens.create_substitute({"name": "async-sub", "allow": ["acme:ping"]})
                self.assertEqual(sub.token, "fused-sub-async")
                self.assertIs(sub.can_delegate, False)

        with MockEngineServer(handler) as mock:
            asyncio.run(run_async_flow(mock.origin))

    def test_input_bounds_wait_bounds_and_oversized_error_fallback(self) -> None:
        """Oversized/invalid inputs and bad wait_seconds reject locally; huge error bodies fall back cleanly."""

        def handler(req: BaseHTTPRequestHandler, recorded: RecordedRequest) -> None:
            """Serve oversized 500 error page or empty-selector verification response."""
            # Emit a >64 KiB error body to verify error-body capping falls back to HTTP_500.
            if recorded.path == "/v1/execute":
                body = json.loads(recorded.body_text)
                if body["operation"] == "acme:hugeError":
                    huge = ("x" * (70 * 1024)).encode("ascii")
                    req.send_response(500)
                    req.send_header("Content-Type", "application/json")
                    req.send_header("Content-Length", str(len(huge)))
                    req.end_headers()
                    req.wfile.write(huge)
                    return
                _send_json(req, 200, {"executionId": "exec_sel_1", "status": "succeeded", "output": {"ok": True}})
                return
            _send_json(req, 404, {"error": {"code": "not_found"}})

        with MockEngineServer(handler) as mock:
            client = create_fused(mock.origin, "fused-bounds-secret")
            # Reject >1 MiB inputs, NaN floats, unserializable objects, and bad wait_seconds locally.
            with self.assertRaisesRegex(ValueError, "Oversized"):
                client.call("acme:big", {"blob": "a" * (1024 * 1024 + 16)})
            with self.assertRaisesRegex(ValueError, "Invalid Fused operation input") as nan_ctx:
                client.call("acme:nan", {"v": float("nan")})
            self.assertIsNone(nan_ctx.exception.__cause__)
            with self.assertRaisesRegex(ValueError, "Invalid Fused operation input") as obj_ctx:
                client.call("acme:obj", {"v": object()})
            self.assertIsNone(obj_ctx.exception.__cause__)
            for bad_wait in (-1, 31, True, 1.5):
                with self.assertRaisesRegex(ValueError, "wait_seconds"):
                    client.call("acme:wait", {}, wait_seconds=bad_wait)  # type: ignore[arg-type]
            self.assertEqual(len(mock.requests), 0)

            # Empty RuntimeSelector() must be omitted from the serialized JSON body.
            empty_sel_res = client.call("acme:emptySel", {}, selector=RuntimeSelector())
            self.assertEqual(empty_sel_res.status, "succeeded")
            self.assertEqual(empty_sel_res.output, {"ok": True})
            self.assertNotIn("selector", json.loads(mock.requests[0].body_text))

            # Oversized error bodies exceed MAX_ERROR_BODY_BYTES and cleanly fall back to HTTP_500.
            with self.assertRaises(FusedRuntimeError) as err_ctx:
                client.call("acme:hugeError", {})
            self.assertEqual(err_ctx.exception.code, "HTTP_500")
            self.assertEqual(err_ctx.exception.status, 500)
            self.assertIs(err_ctx.exception.retryable, False)

    def test_in_band_action_required_and_runtime_connect_helpers(self) -> None:
        """call() returns action_required receipts with authorize_url and connect.start/status work sync and async."""
        step = {"value": "action_required"}

        def handler(req: BaseHTTPRequestHandler, recorded: RecordedRequest) -> None:
            """Serve action_required receipts, POST /v1/connect/sessions, and GET /v1/connect/status."""
            if recorded.path == "/v1/execute":
                if step["value"] == "unsafe_url":
                    _send_json(
                        req,
                        200,
                        {
                            "execution_id": "exec_bad_url",
                            "status": "action_required",
                            "action_required": {
                                "type": "oauth_connect",
                                "reason": "connection_required",
                                "service": "github",
                                "authorize_url": "javascript:alert(1)",
                                "expires_at": "2026-12-31T22:15:00Z",
                            },
                        },
                    )
                    return
                _send_json(
                    req,
                    200,
                    {
                        "execution_id": "exec_oauth_1",
                        "operation": "github:listRepos",
                        "kind": "service",
                        "status": "action_required",
                        "status_code": 409,
                        "read_handle": "fused-rh-py-1",
                        "action_required": {
                            "type": "oauth_connect",
                            "reason": "connection_required",
                            "service": "github",
                            "auth_name": "github_oauth",
                            "authorize_url": "https://engine.example/connect/start?session=py1",
                            "expires_at": "2026-12-31T22:15:00Z",
                        },
                        "error": {
                            "code": "connection_required",
                            "message": "User must connect github first.",
                            "retryable": True,
                        },
                    },
                )
                return
            if recorded.path == "/v1/connect/sessions":
                _send_json(
                    req,
                    200,
                    {
                        "service": "github",
                        "auth_name": "github_oauth",
                        "authorize_url": "https://engine.example/connect/start?session=py2",
                        "expires_at": "2026-12-31T22:20:00Z",
                    },
                )
                return
            if recorded.path.startswith("/v1/connect/status?"):
                _send_json(
                    req,
                    200,
                    {
                        "service": "github",
                        "end_user_ref": "user_42",
                        "connected": True,
                        "status": "connected",
                        "auth_name": "github_oauth",
                    },
                )
                return
            _send_json(req, 404, {"error": {"code": "not_found"}})

        with MockEngineServer(handler) as mock:
            client = create_fused(mock.origin, "fused-connect-token")
            receipt = client.call(
                "github:listRepos",
                {},
                selector=RuntimeSelector(end_user_ref="user_42", return_url="https://app.example/done"),
            )
            self.assertEqual(receipt.status, "action_required")
            self.assertEqual(receipt.status_code, 409)
            self.assertEqual(receipt.read_handle, "fused-rh-py-1")
            self.assertIsNotNone(receipt.action_required)
            self.assertEqual(receipt.action_required.authorize_url, "https://engine.example/connect/start?session=py1")  # type: ignore[union-attr]
            self.assertEqual(receipt.action_required.service, "github")  # type: ignore[union-attr]
            self.assertEqual(receipt.error.code, "connection_required")  # type: ignore[union-attr]
            self.assertEqual(receipt.error.message, "User must connect github first.")  # type: ignore[union-attr]
            self.assertEqual(
                json.loads(mock.requests[0].body_text)["selector"],
                {"end_user_ref": "user_42", "return_url": "https://app.example/done"},
            )

            # Unsafe authorize_url schemes fail closed.
            step["value"] = "unsafe_url"
            with self.assertRaises(FusedRuntimeError) as bad_ctx:
                client.call("github:listRepos", {}, selector={"end_user_ref": "user_42"})
            self.assertEqual(bad_ctx.exception.code, "RUNTIME_RESPONSE_INVALID")

            # Sync connect.start and connect.status map fields cleanly.
            started = client.connect.start(
                {"service": "github", "end_user_ref": "user_42", "return_url": "https://app.example/done"}
            )
            self.assertEqual(started.authorize_url, "https://engine.example/connect/start?session=py2")
            self.assertEqual(started.auth_name, "github_oauth")
            status = client.connect.status({"service": "github", "end_user_ref": "user_42", "auth_name": "github_oauth"})
            self.assertIs(status.connected, True)
            self.assertEqual(status.status, "connected")

            # Async connect.start and connect.status mirror sync parity.
            async def run_async_connect(origin: str) -> None:
                """Verify AsyncFusedClient.connect.start and connect.status."""
                async with create_async_fused(origin, "fused-connect-token") as aclient:
                    a_start = await aclient.connect.start({"service": "github", "end_user_ref": "user_42"})
                    a_status = await aclient.connect.status({"service": "github", "end_user_ref": "user_42"})
                    self.assertEqual(a_start.service, "github")
                    self.assertIs(a_status.connected, True)

            asyncio.run(run_async_connect(mock.origin))


if __name__ == "__main__":
    unittest.main()
