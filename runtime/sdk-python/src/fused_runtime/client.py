"""Zero-dependency static HTTP runtime client for Fused Engine."""

from __future__ import annotations

import asyncio
from datetime import datetime
import http.client
import ipaddress
import json
import math
import queue
import re
import select
import socket
import ssl
import time
from typing import Any, AsyncIterator, Awaitable, Callable, Iterator, Mapping, Sequence
import urllib.error
import urllib.parse
import urllib.request
import uuid
import weakref

from .oidc import (
    FusedAuthProvider,
    _AsyncBoundAuthSession,
    _SyncBoundAuthSession,
)
from .types import (
    CatalogEventDescriptor,
    CatalogOperationDescriptor,
    CatalogResponse,
    ConnectStartRequest,
    ConnectStartResponse,
    ConnectStatusRequest,
    ConnectStatusResponse,
    CreateSubstituteTokenRequest,
    CreateSubstituteTokenResponse,
    ExecutionActionRequired,
    ExecutionErrorDetail,
    ExecutionReceipt,
    FusedRuntimeError,
    JsonSchema,
    MintTokenRequest,
    MintedToken,
    RuntimePaginationOptions,
    RuntimeSelector,
    RuntimeTransport,
    SAFE_EXECUTION_ID_PATTERN,
    StreamDeliverPolicy,
    StreamEvent,
    SubstituteTokenBinding,
    sanitize_error_code,
)

# Client bounds matching the canonical Fused HTTP runtime wire contract.
DEFAULT_TIMEOUT_MS = 30_000
MAX_TIMEOUT_MS = 600_000
DEFAULT_MAX_RESPONSE_BYTES = 4 * 1024 * 1024
MAX_RESPONSE_BYTES_LIMIT = 64 * 1024 * 1024
MAX_INPUT_BYTES = 1024 * 1024
MAX_ERROR_BODY_BYTES = 64 * 1024
MAX_WAIT_SECONDS = 30
MAX_TOKEN_BYTES = 8192
MAX_OPERATION_LENGTH = 512
MAX_SELECTOR_LENGTH = 512
MAX_RETURN_URL_LENGTH = 2048
MAX_ERROR_MESSAGE_LENGTH = 512
MAX_CONNECT_SCOPES = 128
MAX_RESOURCE_INPUT_ENTRIES = 64
MAX_IDEMPOTENCY_KEY_LENGTH = 256
MAX_EXECUTION_ID_LENGTH = 128
MAX_SUBSTITUTE_NAME_LENGTH = 256
MAX_TIMESTAMP_LENGTH = 64
MAX_GRANT_ENTRIES = 1000
MAX_BINDINGS = 256
MAX_INT32 = 2_147_483_647
MAX_UINT32 = 0xFFFFFFFF
MAX_EVENT_CONSUMER_LENGTH = 64
MIN_EVENT_ACK_WAIT_MS = 5_000
MAX_EVENT_ACK_WAIT_MS = 300_000
MAX_EVENT_NACK_DELAY_MS = 300_000
MAX_EVENT_ACK_TOKEN_LENGTH = 4096
_READ_CHUNK_BYTES = 16 * 1024
DEFAULT_MAX_IDLE_CONNECTIONS = 16
MAX_IDLE_CONNECTIONS_LIMIT = 256
_POOL_IDLE_TIMEOUT_SEC = 60.0

_ORIGIN_FORBIDDEN_PATTERN = re.compile(r"[\x00-\x20\x7f\\?#@%]")
_HOSTNAME_ALLOWED_PATTERN = re.compile(r"\A[a-zA-Z0-9._-]+\Z", re.ASCII)
_HEADER_TOKEN_FORBIDDEN_PATTERN = re.compile(r"[^\x21-\x7e]")
_EVENT_CONSUMER_PATTERN = re.compile(r"\A[a-zA-Z0-9_-]{1,64}\Z", re.ASCII)
_FORBID_WHITESPACE_PATTERN = re.compile(r"[\x00-\x20\x7f]")
_FORBID_CONTROL_PATTERN = re.compile(r"[\x00-\x1f\x7f]")
_IPV4_LOOPBACK_PATTERN = re.compile(r"\A127\.(\d{1,3})\.(\d{1,3})\.(\d{1,3})\Z", re.ASCII)
_PORT_DIGITS_PATTERN = re.compile(r"\A\d{1,5}\Z", re.ASCII)
_CONTENT_LENGTH_PATTERN = re.compile(r"\A\d+\Z", re.ASCII)
_RFC3339_TIMESTAMP_PATTERN = re.compile(
    r"\A(\d{4})-(\d{2})-(\d{2})T(\d{2}):(\d{2}):(\d{2})(?:\.(\d+))?(Z|([+-])(\d{2}):(\d{2}))\Z",
    re.ASCII,
)

_ALLOWED_TRANSPORTS: frozenset[str] = frozenset(("runtime", "mcp", "webhooks"))
_RETRYABLE_HTTP_STATUSES: frozenset[int] = frozenset((408, 429, 502, 503, 504))
_SELECTOR_ALLOWED_KEYS: frozenset[str] = frozenset(
    ("end_user_ref", "auth_type", "auth_name", "resource_id", "environment", "return_url")
)
_CONNECT_START_ALLOWED_KEYS: frozenset[str] = frozenset(
    ("service", "end_user_ref", "auth_type", "auth_name", "return_url", "scopes", "resource_input")
)
_CONNECT_STATUS_ALLOWED_KEYS: frozenset[str] = frozenset(("service", "end_user_ref", "auth_name"))
_PAGINATION_ALLOWED_KEYS: frozenset[str] = frozenset(("max_pages",))
_BINDING_ALLOWED_KEYS: frozenset[str] = frozenset(("service", "auth_name", "end_user_ref", "resource_id"))
_SUBSTITUTE_ALLOWED_KEYS: frozenset[str] = frozenset(
    (
        "name",
        "allow",
        "version_pins",
        "events",
        "transports",
        "bindings",
        "expires_in",
        "expires_at",
        "rate_limit_rpm",
        "concurrency_limit",
    )
)


def _is_strict_int(value: Any) -> bool:
    """Return True only for integer values, explicitly rejecting booleans."""
    # Python treats bool as an int subclass; guard against True/False masquerading as 1/0.
    return isinstance(value, int) and not isinstance(value, bool)


def _is_finite_number(value: Any) -> bool:
    """Return True only for finite int/float JSON numbers, excluding booleans and NaN/Inf."""
    # Reject booleans and non-finite floats before storing numeric wire metadata.
    return isinstance(value, (int, float)) and not isinstance(value, bool) and math.isfinite(value)


def _is_loopback_ipv4(host: str) -> bool:
    """Verify whether a host literal is a canonical dotted-decimal IPv4 127.x.x.x loopback IP."""
    match = _IPV4_LOOPBACK_PATTERN.fullmatch(host)
    # Fail closed on hostnames like "localhost" or "127.0.0.1.evil.example".
    if match is None:
        return False
    # Confirm every remaining octet is canonical decimal within 0..255 with no leading zeros.
    for index in range(1, 4):
        raw_octet = match.group(index)
        # Reject non-canonical leading zeros to prevent ambiguous IPv4 parsing across stacks.
        if len(raw_octet) > 1 and raw_octet.startswith("0"):
            return False
        octet = int(raw_octet)
        # Keep every IPv4 octet strictly inside the 8-bit unsigned range.
        if octet < 0 or octet > 255:
            return False
    return True


def _parse_optional_port(raw_port: str) -> int:
    """Validate an explicit TCP port string within 1..65535."""
    # Accept only canonical ASCII decimal port numbers without signs or whitespace.
    if _PORT_DIGITS_PATTERN.fullmatch(raw_port) is None:
        raise ValueError("Invalid Fused Engine origin")
    port = int(raw_port)
    # Restrict explicit ports to valid TCP connect range 1..65535.
    if port < 1 or port > 65535:
        raise ValueError("Invalid Fused Engine origin")
    return port


def _parse_origin_authority(authority: str) -> tuple[str, int | None, bool]:
    """Parse and canonicalize the host[:port] authority, returning (host, port, is_loopback)."""
    # Reject empty authorities before slicing bracketed or host:port forms.
    if not authority:
        raise ValueError("Invalid Fused Engine origin")
    # Handle RFC 3986 bracketed IPv6 literals separately from DNS / IPv4 authorities.
    if authority.startswith("["):
        close_idx = authority.find("]")
        # Reject unclosed IPv6 brackets or empty bracket pairs.
        if close_idx <= 1:
            raise ValueError("Invalid Fused Engine origin")
        raw_ip = authority[1:close_idx]
        remainder = authority[close_idx + 1 :]
        # Parse IPv6 strictly via ipaddress and suppress exception chaining so malformed inputs never echo.
        try:
            ipv6_addr = ipaddress.IPv6Address(raw_ip)
        except ValueError:
            raise ValueError("Invalid Fused Engine origin") from None
        # Reject IPv4-mapped IPv6 addresses so only explicit ::1 qualifies as IPv6 loopback.
        is_loopback = ipv6_addr.ipv4_mapped is None and ipv6_addr == ipaddress.IPv6Address("::1")
        port: int | None = None
        # Parse an optional `:port` suffix immediately following the closing IPv6 bracket.
        if remainder:
            # Require a colon delimiter before the port number.
            if not remainder.startswith(":"):
                raise ValueError("Invalid Fused Engine origin")
            port = _parse_optional_port(remainder[1:])
        return f"[{ipv6_addr}]", port, is_loopback

    # Reject stray brackets in non-IPv6 authorities.
    if "[" in authority or "]" in authority:
        raise ValueError("Invalid Fused Engine origin")

    raw_host = authority
    port = None
    # Split a single optional `:port` suffix while rejecting multiple colons.
    if ":" in authority:
        parts = authority.split(":")
        # More than one colon outside brackets cannot be a valid host:port authority.
        if len(parts) != 2:
            raise ValueError("Invalid Fused Engine origin")
        raw_host, raw_port = parts
        port = _parse_optional_port(raw_port)

    # Restrict non-IPv6 hostnames strictly to RFC 1123 characters (rejecting WHATWG-forbidden delimiters).
    if not raw_host or _HOSTNAME_ALLOWED_PATTERN.fullmatch(raw_host) is None:
        raise ValueError("Invalid Fused Engine origin")
    canonical_host = raw_host.lower()
    return canonical_host, port, _is_loopback_ipv4(canonical_host)


def validate_engine_origin(url: str) -> str:
    """Validate and normalize a Fused Engine HTTP(S) origin.

    Enforces HTTPS everywhere except explicit loopback IPs (`127.x.x.x` and `::1`),
    rejecting `http://localhost`, embedded credentials, queries, fragments, control
    characters, and non-root paths (including `/foo/..`, `/./`, and `//`).
    """
    # Reject non-strings, empty strings, surrounding whitespace, and URL pollution characters upfront.
    if not isinstance(url, str) or not url or url.strip() != url or _ORIGIN_FORBIDDEN_PATTERN.search(url) is not None:
        raise ValueError("Invalid Fused Engine origin")
    scheme_sep = url.find("://")
    # Require an explicit scheme authority separator so raw path checks run before normalization.
    if scheme_sep <= 0:
        raise ValueError("Invalid Fused Engine origin")
    scheme = url[:scheme_sep].lower()
    # Restrict the runtime HTTP client strictly to http and https schemes.
    if scheme not in ("http", "https"):
        raise ValueError("Invalid Fused Engine origin")

    after_scheme = url[scheme_sep + 3 :]
    first_slash = after_scheme.find("/")
    # Reject any non-root path segment (including /foo/.., /./, or //) before normalization can collapse it.
    if first_slash != -1 and first_slash != len(after_scheme) - 1:
        raise ValueError("Invalid Fused Engine origin")

    authority = after_scheme[:-1] if first_slash != -1 else after_scheme
    canonical_host, port, is_loopback = _parse_origin_authority(authority)

    # Cross-check with urllib.parse.urlsplit as defense-in-depth against parser differentials without chaining raw input.
    try:
        parsed = urllib.parse.urlsplit(url)
    except ValueError:
        raise ValueError("Invalid Fused Engine origin") from None
    # Confirm parsed components remain strictly credential-free root origins.
    if (
        parsed.username is not None
        or parsed.password is not None
        or parsed.query != ""
        or parsed.fragment != ""
        or parsed.path not in ("", "/")
    ):
        raise ValueError("Invalid Fused Engine origin")

    # Confine plaintext HTTP strictly to explicit loopback IP literals so tokens never cross remote links unencrypted.
    if scheme == "http" and not is_loopback:
        raise ValueError("Fused Engine requires HTTPS; plaintext HTTP is restricted to loopback IPs")

    # Strip default ports (443 for HTTPS, 80 for HTTP) to match WHATWG URL.origin normalization.
    if (scheme == "https" and port == 443) or (scheme == "http" and port == 80):
        port = None
    # Emit normalized scheme://host:port only when an explicit non-default port remains.
    if port is not None:
        return f"{scheme}://{canonical_host}:{port}"
    return f"{scheme}://{canonical_host}"


def _validate_token(token: str) -> str:
    """Validate that a bearer Execution Token is bounded printable ASCII safe for an HTTP header."""
    # Reject missing, oversized, or header-injecting tokens without echoing the secret.
    if (
        not isinstance(token, str)
        or not token
        or len(token) > MAX_TOKEN_BYTES
        or _HEADER_TOKEN_FORBIDDEN_PATTERN.search(token) is not None
    ):
        raise ValueError("A valid Fused execution token is required")
    return token


def _validate_timeout_ms(timeout_ms: int | None, fallback: int) -> int:
    """Validate a request timeout in milliseconds against safe positive bounds."""
    # Preserve the configured default when an override is omitted.
    if timeout_ms is None:
        return fallback
    # Reject booleans, floats, zero, negative, or excessively long deadlines.
    if not _is_strict_int(timeout_ms) or timeout_ms < 1 or timeout_ms > MAX_TIMEOUT_MS:
        raise ValueError("Invalid Fused timeout")
    return timeout_ms


def _validate_max_response_bytes(limit: int | None) -> int:
    """Validate the maximum response body size ceiling in bytes."""
    # Apply the conservative 4 MiB default ceiling when omitted.
    if limit is None:
        return DEFAULT_MAX_RESPONSE_BYTES
    # Reject non-positive or unbounded memory limits before allocating buffers.
    if not _is_strict_int(limit) or limit < 1 or limit > MAX_RESPONSE_BYTES_LIMIT:
        raise ValueError("Invalid Fused response limit")
    return limit


def _validate_max_idle_connections(limit: int | None) -> int:
    """Validate the per-client idle HTTP keep-alive connection pool ceiling (0 disables pooling)."""
    # Default to 16 idle keep-alive sockets when callers omit an explicit cap.
    if limit is None:
        return DEFAULT_MAX_IDLE_CONNECTIONS
    # Reject booleans, floats, negative values, or excessive pool caps before constructing sockets.
    if not _is_strict_int(limit) or limit < 0 or limit > MAX_IDLE_CONNECTIONS_LIMIT:
        raise ValueError("Invalid Fused max_idle_connections")
    return limit


def _validate_header_token(value: Any, max_length: int, label: str) -> str:
    """Validate a non-empty printable-ASCII HTTP header token (0x21..0x7e)."""
    # Reject whitespace, control chars, and non-ASCII values locally to prevent header injection.
    if (
        not isinstance(value, str)
        or not value
        or len(value) > max_length
        or _HEADER_TOKEN_FORBIDDEN_PATTERN.search(value) is not None
    ):
        raise ValueError(f"Invalid Fused {label}")
    return value


def _validate_bounded_string(value: Any, max_length: int, label: str, forbid_whitespace: bool) -> str:
    """Validate a non-empty bounded string identifier, rejecting control chars and optional whitespace."""
    # Require a non-empty string within the declared ceiling.
    if not isinstance(value, str) or not value or len(value) > max_length:
        raise ValueError(f"Invalid Fused {label}")
    forbidden = _FORBID_WHITESPACE_PATTERN if forbid_whitespace else _FORBID_CONTROL_PATTERN
    # Reject control characters (and spaces for strict identifiers) across wire boundaries.
    if forbidden.search(value) is not None:
        raise ValueError(f"Invalid Fused {label}")
    # Reject whitespace-only labels even when internal spaces are permitted.
    if not forbid_whitespace and not value.strip():
        raise ValueError(f"Invalid Fused {label}")
    return value


def _validate_positive_int32(value: Any, label: str) -> int:
    """Validate a positive 32-bit integer control such as TTL seconds or rate/concurrency limits."""
    # Reject booleans, floats, zero, negative, or out-of-range integers locally.
    if not _is_strict_int(value) or value < 1 or value > MAX_INT32:
        raise ValueError(f"Invalid Fused {label}")
    return value


def _validate_execution_id(execution_id: Any) -> str:
    """Validate a path-bound execution ID before interpolating it into an execution route."""
    valid = _validate_bounded_string(execution_id, MAX_EXECUTION_ID_LENGTH, "execution_id", True)
    # Enforce the same safe bounded identifier grammar used by receipt parsing and error lineage.
    if SAFE_EXECUTION_ID_PATTERN.fullmatch(valid) is None:
        raise ValueError("Invalid Fused execution_id")
    return valid


def _resolve_idempotency_key(idempotency: bool, idempotency_key: str | None) -> str | None:
    """Resolve and validate the Idempotency-Key header value for an execution or rerun call."""
    # Guard against non-boolean idempotency toggles in dynamic callers.
    if not isinstance(idempotency, bool):
        raise ValueError("Invalid Fused idempotency flag")
    # Explicit opt-out omits the header, while a simultaneous explicit key fails as contradictory.
    if idempotency is False:
        # Never silently ignore an explicit key when idempotency is disabled.
        if idempotency_key is not None:
            raise ValueError("Cannot specify idempotency_key when idempotency is disabled")
        return None
    # Validate caller-supplied idempotency keys as bounded printable ASCII header tokens.
    if idempotency_key is not None:
        return _validate_header_token(idempotency_key, MAX_IDEMPOTENCY_KEY_LENGTH, "idempotency key")
    # Auto-generate a unique RFC 4122 UUIDv4 per invocation.
    return str(uuid.uuid4())


def _build_prefer_header(async_mode: bool, wait_seconds: int | None) -> str | None:
    """Build the RFC 7240 Prefer header when async execution or a bounded wait budget is requested."""
    # Guard against non-boolean async_mode values in dynamic callers.
    if not isinstance(async_mode, bool):
        raise ValueError("Invalid Fused async_mode")
    parts: list[str] = []
    # Request an asynchronous durable receipt when the caller opts into non-blocking dispatch.
    if async_mode:
        parts.append("respond-async")
    # Enforce Engine's 0..30 second bounded wait window locally before dispatching.
    if wait_seconds is not None:
        # Reject booleans, floats, negative, or out-of-range wait budgets.
        if not _is_strict_int(wait_seconds) or wait_seconds < 0 or wait_seconds > MAX_WAIT_SECONDS:
            raise ValueError("Invalid Fused wait_seconds")
        parts.append(f"wait={wait_seconds}")
    # Omit the header entirely when standard synchronous behavior is desired.
    return ", ".join(parts) if parts else None


def _serialize_selector(selector: RuntimeSelector | Mapping[str, Any] | None) -> dict[str, str] | None:
    """Validate and convert caller selector options into Engine's bounded snake_case wire dict."""
    # Omit selector when unspecified so Engine uses default token bindings.
    if selector is None:
        return None
    raw_fields: dict[str, Any]
    # Support both typed RuntimeSelector dataclasses and plain snake_case mappings.
    if isinstance(selector, RuntimeSelector):
        raw_fields = {
            "end_user_ref": selector.end_user_ref,
            "auth_type": selector.auth_type,
            "auth_name": selector.auth_name,
            "resource_id": selector.resource_id,
            "environment": selector.environment,
            "return_url": selector.return_url,
        }
    elif isinstance(selector, Mapping):
        # Reject unexpected keys so misspelled selector fields never silently drop.
        for key in selector.keys():
            if not isinstance(key, str) or key not in _SELECTOR_ALLOWED_KEYS:
                raise ValueError("Invalid Fused selector")
        raw_fields = dict(selector)
    else:
        raise ValueError("Invalid Fused selector")

    wire: dict[str, str] = {}
    selector_limits = (
        ("end_user_ref", MAX_SELECTOR_LENGTH),
        ("auth_type", MAX_SELECTOR_LENGTH),
        ("auth_name", MAX_SELECTOR_LENGTH),
        ("resource_id", MAX_SELECTOR_LENGTH),
        ("environment", MAX_SELECTOR_LENGTH),
        ("return_url", MAX_RETURN_URL_LENGTH),
    )
    for wire_key, max_len in selector_limits:
        value = raw_fields.get(wire_key)
        # Validate each present selector field while ignoring None entries.
        if value is not None:
            wire[wire_key] = _validate_bounded_string(value, max_len, "selector", False)
    # Omit empty selector objects so Engine treats the call as using default bindings.
    return wire if wire else None


def _serialize_pagination(pagination: RuntimePaginationOptions | Mapping[str, Any] | None) -> dict[str, int] | None:
    """Validate and convert pagination options into Engine's bounded snake_case wire dict."""
    # Omit pagination when unspecified so Engine applies compiled service defaults.
    if pagination is None:
        return None
    max_pages: Any
    # Support both RuntimePaginationOptions dataclasses and plain mappings.
    if isinstance(pagination, RuntimePaginationOptions):
        max_pages = pagination.max_pages
    elif isinstance(pagination, Mapping):
        # Require exact `max_pages` key without extraneous unknown keys.
        if set(pagination.keys()) != _PAGINATION_ALLOWED_KEYS:
            raise ValueError("Invalid Fused pagination bound")
        max_pages = pagination["max_pages"]
    else:
        raise ValueError("Invalid Fused pagination bound")

    # Bound pagination ceilings strictly within a positive unsigned 32-bit integer.
    if not _is_strict_int(max_pages) or max_pages < 1 or max_pages > MAX_UINT32:
        raise ValueError("Invalid Fused pagination bound")
    return {"max_pages": max_pages}


def _serialize_execute_body(
    operation: str,
    input_value: Any,
    selector: RuntimeSelector | Mapping[str, Any] | None,
    pagination: RuntimePaginationOptions | Mapping[str, Any] | None,
) -> bytes:
    """Validate and encode a POST /v1/execute JSON payload, enforcing input byte ceilings."""
    valid_operation = _validate_bounded_string(operation, MAX_OPERATION_LENGTH, "operation", True)
    # Normalize omitted inputs to an empty object so parameterless operations send valid JSON.
    normalized_input = {} if input_value is None else input_value
    # Serialize strictly as RFC 8259 JSON without chaining internal serializer errors carrying input objects.
    try:
        encoded_input = json.dumps(normalized_input, allow_nan=False, separators=(",", ":"))
    except (TypeError, ValueError, OverflowError):
        raise ValueError("Invalid Fused operation input") from None

    # Bound UTF-8 serialized input payload size before dispatching to Engine.
    if len(encoded_input.encode("utf-8")) > MAX_INPUT_BYTES:
        raise ValueError("Oversized Fused operation input")

    body: dict[str, Any] = {
        "operation": valid_operation,
        "input": json.loads(encoded_input),
    }
    wire_selector = _serialize_selector(selector)
    # Attach selector only when at least one explicit selector field was provided.
    if wire_selector is not None:
        body["selector"] = wire_selector
    wire_pagination = _serialize_pagination(pagination)
    # Attach pagination only when explicitly requested.
    if wire_pagination is not None:
        body["pagination"] = wire_pagination
    return json.dumps(body, allow_nan=False, separators=(",", ":")).encode("utf-8")


def _validate_grant_list(values: Any, label: str) -> list[str]:
    """Validate a bounded sequence of operation or event grant identifiers."""
    # Require a concrete non-string sequence within the declared grant entry cap.
    if isinstance(values, (str, bytes, bytearray)) or not isinstance(values, Sequence) or len(values) > MAX_GRANT_ENTRIES:
        raise ValueError(f"Invalid Fused {label}")
    validated: list[str] = []
    for entry in values:
        validated.append(_validate_bounded_string(entry, MAX_OPERATION_LENGTH, label, True))
    return validated


def _validate_transports(transports: Any) -> list[RuntimeTransport]:
    """Validate an optional transport list strictly against Fused's three runtime planes."""
    # Reject empty or non-sequence transport lists so tokens never silently disable all planes.
    if isinstance(transports, (str, bytes, bytearray)) or not isinstance(transports, Sequence) or len(transports) == 0:
        raise ValueError("Invalid Fused transports")
    validated: list[RuntimeTransport] = []
    for transport in transports:
        # Reject unrecognized transport names before contacting Engine.
        if not isinstance(transport, str) or transport not in _ALLOWED_TRANSPORTS:
            raise ValueError("Invalid Fused transport")
        validated.append(transport)  # type: ignore[arg-type]
    return validated


def _serialize_version_pins(pins: Any) -> dict[str, str]:
    """Validate and encode a per-target version pins map (`version_pins`) to wire JSON."""
    # Require a bounded mapping from target slug to version pin string.
    if not isinstance(pins, Mapping) or len(pins) > MAX_BINDINGS:
        raise ValueError("Invalid Fused version_pins")
    wire: dict[str, str] = {}
    for target, version in pins.items():
        valid_target = _validate_bounded_string(target, MAX_OPERATION_LENGTH, "version_pins target", True)
        valid_version = _validate_bounded_string(version, MAX_OPERATION_LENGTH, "version_pins version", True)
        wire[valid_target] = valid_version
    return wire


def _validate_expires_at(value: Any) -> str:
    """Validate an absolute RFC 3339 timestamp string for `expires_at`."""
    valid = _validate_bounded_string(value, MAX_TIMESTAMP_LENGTH, "expires_at", True)
    match = _RFC3339_TIMESTAMP_PATTERN.fullmatch(valid)
    # Require strict RFC 3339 syntax before checking calendar validity.
    if match is None:
        raise ValueError("Invalid Fused expires_at")
    year, month, day, hour, minute, second = (int(match.group(i)) for i in range(1, 7))
    # Confirm calendar date and wall-clock fields represent a real instant without chaining parser details.
    try:
        datetime(year, month, day, hour, minute, second)
    except ValueError:
        raise ValueError("Invalid Fused expires_at") from None
    # Validate explicit numeric UTC offset bounds when not using literal `Z`.
    if match.group(8) != "Z":
        offset_hours = int(match.group(10))
        offset_minutes = int(match.group(11))
        # Reject impossible timezone offsets outside +-23:59.
        if offset_hours > 23 or offset_minutes > 59:
            raise ValueError("Invalid Fused expires_at")
    return valid


def _serialize_substitute_binding(binding: Any) -> dict[str, str]:
    """Validate and encode a single substitute-token connection binding to wire JSON."""
    raw_fields: dict[str, Any]
    # Support both typed SubstituteTokenBinding dataclasses and plain mappings.
    if isinstance(binding, SubstituteTokenBinding):
        raw_fields = {
            "service": binding.service,
            "auth_name": binding.auth_name,
            "end_user_ref": binding.end_user_ref,
            "resource_id": binding.resource_id,
        }
    elif isinstance(binding, Mapping):
        # Reject unknown keys so typos never silently weaken a fixed connection binding.
        for key in binding.keys():
            if not isinstance(key, str) or key not in _BINDING_ALLOWED_KEYS:
                raise ValueError("Invalid Fused substitute token binding")
        raw_fields = dict(binding)
    else:
        raise ValueError("Invalid Fused substitute token binding")

    wire: dict[str, str] = {
        "service": _validate_bounded_string(raw_fields.get("service"), MAX_OPERATION_LENGTH, "binding service", True)
    }
    has_target = False
    for key, label in (
        ("auth_name", "binding auth_name"),
        ("end_user_ref", "binding end_user_ref"),
        ("resource_id", "binding resource_id"),
    ):
        val = raw_fields.get(key)
        # Validate and attach each present narrowing target field.
        if val is not None:
            wire[key] = _validate_bounded_string(val, MAX_SELECTOR_LENGTH, label, False)
            has_target = True
    # Fail closed if no auth_name, end_user_ref, or resource_id was supplied to narrow the binding.
    if not has_target:
        raise ValueError("Invalid Fused substitute token binding")
    return wire


def _extract_substitute_request_fields(request: Any) -> dict[str, Any]:
    """Normalize a CreateSubstituteTokenRequest dataclass or mapping into validated top-level keys."""
    # Support both typed dataclasses and snake_case dictionaries while rejecting unknown keys.
    if isinstance(request, CreateSubstituteTokenRequest):
        return {
            "name": request.name,
            "allow": request.allow,
            "version_pins": request.version_pins,
            "events": request.events,
            "transports": request.transports,
            "bindings": request.bindings,
            "expires_in": request.expires_in,
            "expires_at": request.expires_at,
            "rate_limit_rpm": request.rate_limit_rpm,
            "concurrency_limit": request.concurrency_limit,
        }
    if isinstance(request, Mapping):
        # Reject unknown keys so misspelled delegation controls never silently drop.
        for key in request.keys():
            if not isinstance(key, str) or key not in _SUBSTITUTE_ALLOWED_KEYS:
                raise ValueError("Invalid Fused substitute token request")
        return dict(request)
    raise ValueError("Invalid Fused substitute token request")


def _serialize_substitute_request(request: CreateSubstituteTokenRequest | Mapping[str, Any]) -> bytes:
    """Validate and encode a substitute token delegation request into Engine's §3.1 wire JSON."""
    fields = _extract_substitute_request_fields(request)
    expires_in = fields.get("expires_in")
    expires_at = fields.get("expires_at")
    # Reject ambiguous expiry requests specifying both relative TTL and absolute timestamp.
    if expires_in is not None and expires_at is not None:
        raise ValueError("Cannot specify both expires_in and expires_at")

    wire: dict[str, Any] = {
        "name": _validate_bounded_string(
            fields.get("name"), MAX_SUBSTITUTE_NAME_LENGTH, "substitute token name", False
        )
    }
    grant_count = 0

    allow = fields.get("allow")
    # Preserve explicit empty `allow: []` arrays while validating every granted operation.
    if allow is not None:
        valid_allow = _validate_grant_list(allow, "allow operation")
        wire["allow"] = valid_allow
        grant_count += len(valid_allow)

    version_pins = fields.get("version_pins")
    # Include optional per-target version pins map when supplied.
    if version_pins is not None:
        wire["version_pins"] = _serialize_version_pins(version_pins)

    events = fields.get("events")
    # Preserve explicit empty `events: []` opt-out while validating every granted event.
    if events is not None:
        valid_events = _validate_grant_list(events, "event grant")
        wire["events"] = valid_events
        grant_count += len(valid_events)

    # Match Engine's non-empty grant invariant locally so dead tokens fail immediately.
    if grant_count == 0:
        raise ValueError("Substitute token requires at least one allowed operation or event")

    transports = fields.get("transports")
    # Validate requested transport planes when explicitly supplied.
    if transports is not None:
        wire["transports"] = _validate_transports(transports)

    bindings = fields.get("bindings")
    # Validate and serialize fixed end-user connection bindings when supplied.
    if bindings is not None:
        # Reject non-sequences (including strings) or oversized binding arrays locally.
        if (
            isinstance(bindings, (str, bytes, bytearray))
            or not isinstance(bindings, Sequence)
            or len(bindings) > MAX_BINDINGS
        ):
            raise ValueError("Invalid Fused substitute token bindings")
        wire["bindings"] = [_serialize_substitute_binding(item) for item in bindings]

    # Attach validated absolute expiry timestamp or positive int32 controls when specified.
    if expires_at is not None:
        wire["expires_at"] = _validate_expires_at(expires_at)
    if expires_in is not None:
        wire["expires_in"] = _validate_positive_int32(expires_in, "expires_in")
    rate_limit_rpm = fields.get("rate_limit_rpm")
    if rate_limit_rpm is not None:
        wire["rate_limit_rpm"] = _validate_positive_int32(rate_limit_rpm, "rate_limit_rpm")
    concurrency_limit = fields.get("concurrency_limit")
    if concurrency_limit is not None:
        wire["concurrency_limit"] = _validate_positive_int32(concurrency_limit, "concurrency_limit")

    return json.dumps(wire, allow_nan=False, separators=(",", ":")).encode("utf-8")


class _NoRedirectHandler(urllib.request.HTTPRedirectHandler):
    """Fail-closed redirect handler that blocks all HTTP 3xx redirects to protect bearer tokens."""

    def _reject_redirect(
        self,
        req: urllib.request.Request,
        fp: Any,
        code: int,
        msg: str,
        headers: Any,
    ) -> Any:
        """Close the redirect response and raise a sanitized RUNTIME_REDIRECT_REJECTED error."""
        # Always release the underlying socket before failing closed on any 3xx redirect.
        if fp is not None:
            try:
                fp.close()
            except Exception:
                pass
        raise FusedRuntimeError("RUNTIME_REDIRECT_REJECTED", code, False)

    def redirect_request(
        self,
        req: urllib.request.Request,
        fp: Any,
        code: int,
        msg: str,
        headers: Any,
        newurl: str,
    ) -> urllib.request.Request | None:
        """Unconditionally refuse to construct a redirected request."""
        return self._reject_redirect(req, fp, code, msg, headers)

    # Intercept every HTTP redirect status handled by urllib before Location is ever evaluated.
    http_error_301 = _reject_redirect
    http_error_302 = _reject_redirect
    http_error_303 = _reject_redirect
    http_error_307 = _reject_redirect
    http_error_308 = _reject_redirect


def _build_http_opener() -> urllib.request.OpenerDirector:
    """Construct an isolated urllib opener supporting only HTTP/HTTPS with fail-closed redirect blocking."""
    opener = urllib.request.OpenerDirector()
    # Register only HTTP(S) transport and error handlers, excluding file/ftp/data handlers completely.
    for handler in (
        urllib.request.ProxyHandler(),
        urllib.request.HTTPHandler(),
        urllib.request.HTTPSHandler(),
        urllib.request.HTTPDefaultErrorHandler(),
        _NoRedirectHandler(),
        urllib.request.HTTPErrorProcessor(),
    ):
        opener.add_handler(handler)
    return opener


def _close_idle_connection_queue(idle_queue: queue.LifoQueue[tuple[http.client.HTTPConnection, float]]) -> None:
    """Drain and close every idle http.client connection remaining in a LifoQueue."""
    while True:
        try:
            conn, _ = idle_queue.get_nowait()
        except queue.Empty:
            return
        try:
            conn.close()
        except Exception:
            pass


def _is_pooled_socket_usable(sock: Any) -> bool:
    """Verify an idle pooled socket is still open with zero pending EOF/error bytes before sending a request."""
    # Reject detached or already-closed sockets immediately.
    if sock is None:
        return False
    try:
        # Closed file descriptors cannot be reused safely.
        if sock.fileno() < 0:
            return False
        # Discard TLS sockets holding unexpected buffered bytes rather than risking protocol desync.
        pending_fn = getattr(sock, "pending", None)
        if callable(pending_fn) and pending_fn() > 0:
            return False
        readable, _, errored = select.select([sock], [], [sock], 0.0)
        # An idle HTTP/1.1 keep-alive socket must have neither pending error nor readable FIN/EOF bytes.
        if readable or errored:
            return False
        return True
    except (OSError, ValueError):
        return False


def _origin_uses_ambient_proxy(origin: str) -> bool:
    """Return True when environment HTTP(S)_PROXY settings apply to this Engine origin."""
    parsed = urllib.parse.urlsplit(origin)
    proxies = urllib.request.getproxies()
    # Direct pooled connections apply whenever no proxy is configured for this URL scheme.
    if not proxies.get(parsed.scheme):
        return False
    hostname = parsed.hostname or ""
    # Honor NO_PROXY / OS bypass lists so loopback and internal hosts stay on the fast keep-alive pool.
    if hostname and urllib.request.proxy_bypass(hostname):
        return False
    return True


class _KeepAliveConnectionPool:
    """Thread-safe zero-dependency HTTP/1.1 keep-alive pool pinned to one validated Fused Engine origin."""

    __slots__ = ("_scheme", "_host", "_port", "_ssl_context", "_max_idle", "_idle", "_closed", "_finalizer", "__weakref__")

    def __init__(self, origin: str, max_idle: int = DEFAULT_MAX_IDLE_CONNECTIONS) -> None:
        """Initialize a persistent connection pool pinned to a single validated origin."""
        parsed = urllib.parse.urlsplit(origin)
        self._scheme = parsed.scheme
        self._host = parsed.hostname or ""
        # Default port follows RFC 9110 for http (80) vs https (443) when omitted from normalized origin.
        self._port = parsed.port if parsed.port is not None else (443 if self._scheme == "https" else 80)
        # Share one SSLContext per client so CA bundles and TLS session tickets reuse across connections.
        self._ssl_context = ssl.create_default_context() if self._scheme == "https" else None
        self._max_idle = max_idle
        # Allocate a bounded LifoQueue when pooling is enabled (max_idle == 0 keeps queue unused and closes on release).
        self._idle: queue.LifoQueue[tuple[http.client.HTTPConnection, float]] = queue.LifoQueue(
            maxsize=max(1, max_idle)
        )
        self._closed = False
        self._finalizer = weakref.finalize(self, _close_idle_connection_queue, self._idle)

    def checkout(self, timeout_sec: float) -> http.client.HTTPConnection:
        """Return a live reusable HTTP(S) connection or open a fresh one without retrying transmitted requests."""
        now = time.monotonic()
        # Pop the most recently active socket first (LIFO) and discard any expired or server-closed sockets.
        while not self._closed:
            try:
                conn, last_used = self._idle.get_nowait()
            except queue.Empty:
                break
            # Evict sockets past the idle window or whose peer already closed before writing any bytes.
            if (now - last_used) > _POOL_IDLE_TIMEOUT_SEC or not _is_pooled_socket_usable(conn.sock):
                try:
                    conn.close()
                except Exception:
                    pass
                continue
            conn.timeout = timeout_sec
            try:
                conn.sock.settimeout(timeout_sec)
            except OSError:
                try:
                    conn.close()
                except Exception:
                    pass
                continue
            return conn
        # Construct a new persistent HTTP/1.1 connection pinned strictly to this client's origin.
        if self._scheme == "https":
            return http.client.HTTPSConnection(
                self._host,
                self._port,
                timeout=timeout_sec,
                context=self._ssl_context,
            )
        return http.client.HTTPConnection(self._host, self._port, timeout=timeout_sec)

    def release(self, conn: http.client.HTTPConnection) -> None:
        """Return a clean, fully drained HTTP/1.1 connection to the idle pool or close it if full/disabled/closed."""
        # Close immediately when idle pooling is disabled (max_idle == 0), pool is closed, or socket is detached.
        if self._max_idle == 0 or self._closed or conn.sock is None:
            try:
                conn.close()
            except Exception:
                pass
            return
        try:
            self._idle.put_nowait((conn, time.monotonic()))
        except queue.Full:
            # Close overflow connections cleanly once the idle pool ceiling is reached.
            try:
                conn.close()
            except Exception:
                pass

    def close(self) -> None:
        """Mark the pool closed and release all idle keep-alive sockets immediately."""
        self._closed = True
        _close_idle_connection_queue(self._idle)


def _default_retryable_for_status(status: int) -> bool:
    """Return default retryability from an HTTP status code when Engine omits an explicit flag."""
    # Timeout, rate-limit, and gateway errors are transient; auth and validation errors are not.
    return status in _RETRYABLE_HTTP_STATUSES


def _assert_json_content_type(headers: Any, status: int, close_fn: Callable[[], None]) -> None:
    """Verify a successful HTTP response declares a JSON-compatible media type when Content-Type is present."""
    raw_header = headers.get("Content-Type") if headers is not None else None
    # Tolerate absent Content-Type headers until JSON parsing validates the body bytes.
    if not raw_header:
        return
    media_type = raw_header.split(";", 1)[0].strip().lower()
    # Restrict structured JSON suffixes strictly to `application/*+json` with a non-empty subtype.
    is_app_structured_json = (
        media_type.startswith("application/")
        and media_type.endswith("+json")
        and len(media_type) > len("application/+json")
    )
    # Reject HTML, SSE, or non-application `+json` media types before buffering the body.
    if media_type != "application/json" and not is_app_structured_json:
        close_fn()
        raise FusedRuntimeError("RUNTIME_RESPONSE_NOT_JSON", status, False)


def _apply_remaining_socket_timeout(response: Any, deadline: float) -> None:
    """Update the underlying response socket timeout to enforce an end-to-end request deadline."""
    remaining = deadline - time.monotonic()
    # Fail closed immediately once the total request deadline has elapsed.
    if remaining <= 0:
        raise FusedRuntimeError("RUNTIME_TIMEOUT", 408, True)
    # Unwrap HTTPError -> HTTPResponse -> BufferedReader -> SocketIO -> socket when present.
    cursor = response
    for _ in range(3):
        fp = getattr(cursor, "fp", None)
        # Stop descending once we reach the innermost buffered stream object.
        if fp is None:
            break
        cursor = fp
    raw = getattr(cursor, "raw", None)
    sock = getattr(raw, "_sock", None)
    settimeout = getattr(sock, "settimeout", None)
    # Propagate remaining budget onto the socket so stalled bodies time out at the total deadline.
    if callable(settimeout):
        try:
            settimeout(remaining)
        except OSError:
            pass


def _read_bounded_response_text(
    response: Any,
    status: int,
    max_bytes: int,
    deadline: float,
) -> str:
    """Read and strictly UTF-8 decode a response stream within max_bytes and deadline."""
    headers = getattr(response, "headers", None)
    content_length = headers.get("Content-Length") if headers is not None else None
    # Fail fast before reading any body bytes when Content-Length already exceeds the ceiling.
    if isinstance(content_length, str) and _CONTENT_LENGTH_PATTERN.fullmatch(content_length.strip()) is not None:
        if int(content_length.strip()) > max_bytes:
            raise FusedRuntimeError("RUNTIME_RESPONSE_TOO_LARGE", status, False)

    chunks: list[bytes] = []
    total_bytes = 0
    # Consume incrementally in bounded chunks so oversized payloads never buffer into RAM.
    while True:
        _apply_remaining_socket_timeout(response, deadline)
        # Never ask the transport for more than 1 byte beyond the remaining budget.
        to_read = min(_READ_CHUNK_BYTES, max_bytes - total_bytes + 1)
        chunk = response.read(to_read)
        # Stop when the upstream cleanly closes the response body stream.
        if not chunk:
            break
        total_bytes += len(chunk)
        # Abort immediately once cumulative bytes exceed the configured cap.
        if total_bytes > max_bytes:
            raise FusedRuntimeError("RUNTIME_RESPONSE_TOO_LARGE", status, False)
        chunks.append(chunk)

    raw_bytes = b"".join(chunks)
    # Enforce strict UTF-8 decoding without chaining UnicodeDecodeError.object containing raw response bytes.
    try:
        return raw_bytes.decode("utf-8", errors="strict")
    except UnicodeDecodeError:
        raise FusedRuntimeError("RUNTIME_RESPONSE_INVALID", status, False) from None


def _parse_json_object(raw_text: str, status: int) -> dict[str, Any]:
    """Parse a JSON text payload and require a plain JSON object."""
    # Reject malformed JSON without chaining JSONDecodeError.doc containing raw upstream response text.
    try:
        parsed = json.loads(raw_text)
    except (ValueError, TypeError):
        raise FusedRuntimeError("RUNTIME_RESPONSE_INVALID", status, False) from None
    # Engine runtime envelopes are always JSON objects, never primitives, null, or lists.
    if not isinstance(parsed, dict):
        raise FusedRuntimeError("RUNTIME_RESPONSE_INVALID", status, False)
    return parsed


def _extract_error_metadata(
    raw_text: str,
    fallback_code: str,
    default_retryable: bool,
) -> tuple[str, bool, str | None]:
    """Extract sanitized code, retryability, and execution_id from a non-2xx JSON error body."""
    # Preserve status-based fallback metadata when the error body is empty.
    if not raw_text.strip():
        return fallback_code, default_retryable, None
    parsed = json.loads(raw_text)
    # Ignore non-object JSON error payloads rather than inspecting arbitrary values.
    if not isinstance(parsed, dict):
        return fallback_code, default_retryable, None
    nested = parsed.get("error") if isinstance(parsed.get("error"), dict) else None
    # Prefer nested `error.code` over top-level `code` before applying the status fallback.
    raw_code = nested.get("code") if (nested is not None and nested.get("code") is not None) else parsed.get("code")
    code = sanitize_error_code(raw_code, fallback_code)

    # Honor explicit boolean retryability from nested `error.retryable`, then top-level `retryable`, else HTTP default.
    if nested is not None and isinstance(nested.get("retryable"), bool):
        retryable = nested["retryable"]
    elif isinstance(parsed.get("retryable"), bool):
        retryable = parsed["retryable"]
    else:
        retryable = default_retryable

    # Accept camelCase or snake_case execution lineage from either nested error or top-level object.
    raw_exec_id: Any = None
    for source in (nested, parsed):
        if source is None:
            continue
        if source.get("executionId") is not None:
            raw_exec_id = source.get("executionId")
            break
        if source.get("execution_id") is not None:
            raw_exec_id = source.get("execution_id")
            break
    # Retain execution lineage only when it matches the safe bounded identifier pattern.
    execution_id = (
        raw_exec_id
        if isinstance(raw_exec_id, str) and SAFE_EXECUTION_ID_PATTERN.fullmatch(raw_exec_id) is not None
        else None
    )
    return code, retryable, execution_id


def _parse_http_error_response(
    response: Any,
    status: int,
    max_bytes: int,
    deadline: float,
) -> FusedRuntimeError:
    """Translate a non-2xx HTTP response stream into a bounded, sanitized FusedRuntimeError."""
    # Reject any 3xx redirect without exposing redirect headers or bodies.
    if 300 <= status < 400:
        return FusedRuntimeError("RUNTIME_REDIRECT_REJECTED", status, False)
    fallback_code = f"HTTP_{status}"
    default_retryable = _default_retryable_for_status(status)
    # Bound error-body reads even more tightly than data responses to guard against rogue error pages.
    error_cap = min(max_bytes, MAX_ERROR_BODY_BYTES)
    try:
        text = _read_bounded_response_text(response, status, error_cap, deadline)
        code, retryable, execution_id = _extract_error_metadata(text, fallback_code, default_retryable)
        return FusedRuntimeError(code, status, retryable, execution_id)
    except Exception:
        # Discard unreadable, non-JSON, or oversized error bodies and fall back to status metadata.
        return FusedRuntimeError(fallback_code, status, default_retryable)


def _parse_http_error(exc: urllib.error.HTTPError, max_bytes: int, deadline: float) -> FusedRuntimeError:
    """Translate a non-2xx HTTPError into a bounded, sanitized FusedRuntimeError."""
    return _parse_http_error_response(exc, exc.code, max_bytes, deadline)


def _is_timeout_exception(exc: BaseException) -> bool:
    """Identify whether a transport exception represents a socket/request timeout."""
    # Direct TimeoutError / socket.timeout indicates deadline expiration.
    if isinstance(exc, (socket.timeout, TimeoutError)):
        return True
    # urllib wraps socket timeouts inside URLError.reason.
    if isinstance(exc, urllib.error.URLError) and isinstance(exc.reason, (socket.timeout, TimeoutError)):
        return True
    return False


def _read_optional_str(source: Mapping[str, Any], camel_key: str, snake_key: str | None = None) -> str | None:
    """Read an optional string property accepting camelCase or snake_case Engine keys."""
    # Prefer camelCase while falling back to Engine's snake_case wire name when absent.
    value = source.get(camel_key)
    if value is None and snake_key is not None:
        value = source.get(snake_key)
    # Return strictly string values without coercing arbitrary objects.
    return value if isinstance(value, str) else None


def _read_optional_int(source: Mapping[str, Any], camel_key: str, snake_key: str | None = None) -> int | None:
    """Read an optional integer metadata field accepting camelCase or snake_case Engine keys."""
    # Prefer camelCase while falling back to snake_case wire names.
    value = source.get(camel_key)
    if value is None and snake_key is not None:
        value = source.get(snake_key)
    # Accept strict integers or finite whole-number floats, excluding booleans.
    if _is_strict_int(value):
        return value
    if _is_finite_number(value) and float(value).is_integer():
        return int(value)
    return None


def _read_optional_bool(source: Mapping[str, Any], camel_key: str, snake_key: str | None = None) -> bool | None:
    """Read an optional boolean property accepting camelCase or snake_case Engine keys."""
    # Prefer camelCase while falling back to snake_case wire names.
    value = source.get(camel_key)
    if value is None and snake_key is not None:
        value = source.get(snake_key)
    # Return strictly booleans without truthy coercion.
    return value if isinstance(value, bool) else None


def _read_optional_schema(source: Mapping[str, Any], camel_key: str, snake_key: str) -> JsonSchema | None:
    """Read an optional JSON Schema object from a catalog descriptor."""
    # Prefer camelCase schema keys while accepting Engine's snake_case catalog keys.
    value = source.get(camel_key)
    if value is None:
        value = source.get(snake_key)
    # Accept only plain JSON objects as schema definitions.
    return dict(value) if isinstance(value, dict) else None


def _read_optional_string_list(source: Mapping[str, Any], key: str, status: int) -> list[str] | None:
    """Read an optional list of strings, failing closed if the field is present with malformed items."""
    # Absent optional arrays remain None.
    if key not in source:
        return None
    value = source[key]
    # Fail closed if a declared string array is null, non-list, or contains non-string elements.
    if not isinstance(value, list) or not all(isinstance(item, str) for item in value):
        raise FusedRuntimeError("RUNTIME_RESPONSE_INVALID", status, False)
    return list(value)


def _read_optional_string_map(
    source: Mapping[str, Any],
    camel_key: str,
    snake_key: str,
    status: int,
) -> dict[str, str] | None:
    """Read an optional string-to-string map accepting camelCase or snake_case Engine keys."""
    # Prefer camelCase map keys while falling back to Engine's snake_case wire key.
    value = source[camel_key] if camel_key in source else source.get(snake_key)
    # Absent or null optional maps normalize to None.
    if value is None:
        return None
    # Fail closed if the map is not a JSON object or contains non-string values.
    if not isinstance(value, dict):
        raise FusedRuntimeError("RUNTIME_RESPONSE_INVALID", status, False)
    result: dict[str, str] = {}
    for entry_key, entry_value in value.items():
        # Reject non-string keys or values rather than coercing them.
        if not isinstance(entry_key, str) or not isinstance(entry_value, str):
            raise FusedRuntimeError("RUNTIME_RESPONSE_INVALID", status, False)
        result[entry_key] = entry_value
    return result


def _parse_receipt_error_detail(raw_error: Any, status: int, execution_id: str) -> ExecutionErrorDetail | None:
    """Parse and sanitize an embedded receipt error object with bounded code and control-char-free message."""
    # Absent or null error fields indicate no embedded failure detail.
    if raw_error is None:
        return None
    # Reject non-object error fields so malformed envelopes fail closed.
    if not isinstance(raw_error, dict):
        raise FusedRuntimeError("RUNTIME_RESPONSE_INVALID", status, False, execution_id)
    code = sanitize_error_code(raw_error.get("code"), "EXECUTION_FAILED")
    raw_message = raw_error.get("message")
    message: str | None = None
    # Preserve bounded control-character-free explanation on receipts without altering FusedRuntimeError messages.
    if isinstance(raw_message, str):
        cleaned = _FORBID_CONTROL_PATTERN.sub(" ", raw_message).strip()
        if cleaned:
            message = cleaned[:MAX_ERROR_MESSAGE_LENGTH]
    raw_retryable = raw_error.get("retryable")
    # Preserve explicit boolean retryability when supplied by Engine.
    retryable = raw_retryable if isinstance(raw_retryable, bool) else None
    return ExecutionErrorDetail(code=code, message=message, retryable=retryable)


def _is_safe_http_url(value: str) -> bool:
    """Return True only when value is a bounded absolute http:// or https:// URL."""
    # Reject empty or excessively long authorization URLs fail-closed.
    if not value or len(value) > MAX_RETURN_URL_LENGTH * 2:
        return False
    parsed = urllib.parse.urlsplit(value)
    # Restrict browser authorization links strictly to http/https schemes with a network host.
    return parsed.scheme.lower() in ("http", "https") and bool(parsed.netloc)


def _parse_action_required(raw_action: Any, status: int, execution_id: str) -> ExecutionActionRequired | None:
    """Parse and validate an in-band action_required payload attached to an ExecutionReceipt."""
    # Absent or null action_required fields mean no end-user remediation is required.
    if raw_action is None:
        return None
    # Reject non-object remediation payloads fail-closed.
    if not isinstance(raw_action, dict):
        raise FusedRuntimeError("RUNTIME_RESPONSE_INVALID", status, False, execution_id)
    action_type = _read_optional_str(raw_action, "type")
    reason = _read_optional_str(raw_action, "reason")
    service = _read_optional_str(raw_action, "service")
    authorize_url = _read_optional_str(raw_action, "authorizeUrl", "authorize_url")
    expires_at = _read_optional_str(raw_action, "expiresAt", "expires_at")
    # Require complete remediation metadata and an http(s) authorize_url (blocking javascript:/data: URLs).
    if not action_type or not reason or not service or not authorize_url or not expires_at or not _is_safe_http_url(authorize_url):
        raise FusedRuntimeError("RUNTIME_RESPONSE_INVALID", status, False, execution_id)
    return ExecutionActionRequired(
        type=action_type,
        reason=reason,
        service=service,
        authorize_url=authorize_url,
        expires_at=expires_at,
        auth_name=_read_optional_str(raw_action, "authName", "auth_name"),
    )


def _parse_execution_receipt(payload: Mapping[str, Any], status: int) -> ExecutionReceipt[Any]:
    """Parse and validate an Engine ExecutionReceipt envelope fail-closed."""
    execution_id = _read_optional_str(payload, "executionId", "execution_id")
    receipt_status = _read_optional_str(payload, "status")
    # Every valid Engine receipt must provide a safe bounded execution ID and non-empty status.
    if (
        not execution_id
        or SAFE_EXECUTION_ID_PATTERN.fullmatch(execution_id) is None
        or not receipt_status
    ):
        raise FusedRuntimeError("RUNTIME_RESPONSE_INVALID", status, False)

    status_code = _read_optional_int(payload, "statusCode", "status_code")
    raw_action = payload["actionRequired"] if "actionRequired" in payload else payload.get("action_required")
    action_required = _parse_action_required(raw_action, status, execution_id)
    error_detail = _parse_receipt_error_detail(payload.get("error"), status, execution_id)
    normalized_error = error_detail

    # Enforce strict per-status invariants so callers can safely branch on receipt.status.
    if receipt_status in ("completed", "succeeded"):
        # Never treat a receipt carrying an error payload as successful regardless of status text.
        if error_detail is not None:
            err_status = status_code if status_code is not None else (status if status >= 400 else 500)
            err_retryable = error_detail.retryable if error_detail.retryable is not None else False
            raise FusedRuntimeError(error_detail.code, err_status, err_retryable, execution_id)
    elif receipt_status == "action_required":
        # Action-required receipts must carry validated remediation metadata (including a safe authorize_url).
        if action_required is None:
            raise FusedRuntimeError("RUNTIME_RESPONSE_INVALID", status, False, execution_id)
    elif receipt_status in ("queued", "pending", "running"):
        # Non-terminal receipts must not carry contradictory terminal error objects.
        if error_detail is not None:
            err_status = status_code if status_code is not None else (status if status >= 400 else 500)
            err_retryable = error_detail.retryable if error_detail.retryable is not None else False
            raise FusedRuntimeError(error_detail.code, err_status, err_retryable, execution_id)
    elif receipt_status in ("failed", "cancelled", "indeterminate"):
        # Guarantee terminal unsuccessful receipts always carry a bounded ExecutionErrorDetail.
        if normalized_error is None:
            default_code = (
                "EXECUTION_CANCELLED"
                if receipt_status == "cancelled"
                else "EXECUTION_INDETERMINATE"
                if receipt_status == "indeterminate"
                else "EXECUTION_FAILED"
            )
            normalized_error = ExecutionErrorDetail(code=default_code, retryable=False)
    else:
        # Fail closed on unrecognized lifecycle states rather than returning an ambiguous receipt.
        raise FusedRuntimeError("RUNTIME_RESPONSE_INVALID", status, False, execution_id)

    # Preserve explicit null or string parent_token_id lineage without coercing arbitrary types.
    raw_parent = payload["parentTokenId"] if "parentTokenId" in payload else payload.get("parent_token_id")
    parent_token_id = raw_parent if isinstance(raw_parent, str) else None

    return ExecutionReceipt(
        execution_id=execution_id,
        status=receipt_status,
        operation=_read_optional_str(payload, "operation"),
        kind=_read_optional_str(payload, "kind"),
        status_code=status_code,
        output=payload["output"] if "output" in payload else None,
        action_required=action_required,
        error=normalized_error,
        read_handle=_read_optional_str(payload, "readHandle", "read_handle"),
        bucket_id=_read_optional_str(payload, "bucketId", "bucket_id"),
        token_id=_read_optional_str(payload, "tokenId", "token_id"),
        parent_token_id=parent_token_id,
        auth_connection_id=_read_optional_str(payload, "authConnectionId", "auth_connection_id"),
        idempotency_key=_read_optional_str(payload, "idempotencyKey", "idempotency_key"),
        replayed=_read_optional_bool(payload, "replayed"),
        attempt=_read_optional_int(payload, "attempt"),
        created_at=_read_optional_str(payload, "createdAt", "created_at"),
        completed_at=_read_optional_str(payload, "completedAt", "completed_at"),
    )


def _serialize_connect_start_request(request: ConnectStartRequest | Mapping[str, Any]) -> bytes:
    """Validate and serialize a POST /v1/connect/sessions request payload into snake_case JSON bytes."""
    # Support both typed ConnectStartRequest dataclasses and plain snake_case mappings.
    if isinstance(request, ConnectStartRequest):
        raw = {
            "service": request.service,
            "end_user_ref": request.end_user_ref,
            "auth_type": request.auth_type,
            "auth_name": request.auth_name,
            "return_url": request.return_url,
            "scopes": request.scopes,
            "resource_input": request.resource_input,
        }
    elif isinstance(request, Mapping):
        for key in request.keys():
            if not isinstance(key, str) or key not in _CONNECT_START_ALLOWED_KEYS:
                raise ValueError("Invalid Fused connect session request")
        raw = dict(request)
    else:
        raise ValueError("Invalid Fused connect session request")

    wire: dict[str, Any] = {
        "service": _validate_bounded_string(raw.get("service"), MAX_OPERATION_LENGTH, "connect service", True),
        "end_user_ref": _validate_bounded_string(raw.get("end_user_ref"), MAX_SELECTOR_LENGTH, "connect end_user_ref", False),
    }
    if raw.get("auth_type") is not None:
        wire["auth_type"] = _validate_bounded_string(raw["auth_type"], MAX_SELECTOR_LENGTH, "connect auth_type", False)
    if raw.get("auth_name") is not None:
        wire["auth_name"] = _validate_bounded_string(raw["auth_name"], MAX_SELECTOR_LENGTH, "connect auth_name", False)
    if raw.get("return_url") is not None:
        wire["return_url"] = _validate_bounded_string(raw["return_url"], MAX_RETURN_URL_LENGTH, "connect return_url", False)
    if raw.get("scopes") is not None:
        scopes = raw["scopes"]
        # Reject non-sequences, strings treated as sequences, or oversized scope lists locally.
        if not isinstance(scopes, Sequence) or isinstance(scopes, (str, bytes, bytearray)) or len(scopes) > MAX_CONNECT_SCOPES:
            raise ValueError("Invalid Fused connect scopes")
        wire["scopes"] = [_validate_bounded_string(scope, MAX_SELECTOR_LENGTH, "connect scope", False) for scope in scopes]
    if raw.get("resource_input") is not None:
        resource_input = raw["resource_input"]
        # Reject non-mappings or oversized resource_input maps locally.
        if not isinstance(resource_input, Mapping) or len(resource_input) > MAX_RESOURCE_INPUT_ENTRIES:
            raise ValueError("Invalid Fused connect resource_input")
        wire["resource_input"] = {
            _validate_bounded_string(k, MAX_SELECTOR_LENGTH, "connect resource_input key", False): _validate_bounded_string(
                v, MAX_SELECTOR_LENGTH, "connect resource_input value", False
            )
            for k, v in resource_input.items()
        }
    return json.dumps(wire, separators=(",", ":"), allow_nan=False).encode("utf-8")


def _parse_connect_start_response(payload: Mapping[str, Any], status: int) -> ConnectStartResponse:
    """Parse and validate a POST /v1/connect/sessions response payload."""
    service = _read_optional_str(payload, "service")
    authorize_url = _read_optional_str(payload, "authorizeUrl", "authorize_url")
    expires_at = _read_optional_str(payload, "expiresAt", "expires_at")
    # Every valid connect session response must carry service, a safe http(s) authorize_url, and expires_at.
    if not service or not authorize_url or not expires_at or not _is_safe_http_url(authorize_url):
        raise FusedRuntimeError("RUNTIME_RESPONSE_INVALID", status, False)
    return ConnectStartResponse(
        service=service,
        authorize_url=authorize_url,
        expires_at=expires_at,
        auth_name=_read_optional_str(payload, "authName", "auth_name"),
    )


def _build_connect_status_path(request: ConnectStatusRequest | Mapping[str, Any]) -> str:
    """Validate parameters and build the GET /v1/connect/status query path."""
    # Support both typed ConnectStatusRequest dataclasses and plain snake_case mappings.
    if isinstance(request, ConnectStatusRequest):
        raw = {
            "service": request.service,
            "end_user_ref": request.end_user_ref,
            "auth_name": request.auth_name,
        }
    elif isinstance(request, Mapping):
        for key in request.keys():
            if not isinstance(key, str) or key not in _CONNECT_STATUS_ALLOWED_KEYS:
                raise ValueError("Invalid Fused connect status request")
        raw = dict(request)
    else:
        raise ValueError("Invalid Fused connect status request")

    params: list[tuple[str, str]] = [
        ("service", _validate_bounded_string(raw.get("service"), MAX_OPERATION_LENGTH, "connect service", True)),
        ("end_user_ref", _validate_bounded_string(raw.get("end_user_ref"), MAX_SELECTOR_LENGTH, "connect end_user_ref", False)),
    ]
    if raw.get("auth_name") is not None:
        params.append(("auth_name", _validate_bounded_string(raw["auth_name"], MAX_SELECTOR_LENGTH, "connect auth_name", False)))
    return f"/v1/connect/status?{urllib.parse.urlencode(params)}"


def _parse_connect_status_response(payload: Mapping[str, Any], status: int) -> ConnectStatusResponse:
    """Parse and validate a GET /v1/connect/status response payload."""
    service = _read_optional_str(payload, "service")
    end_user_ref = _read_optional_str(payload, "endUserRef", "end_user_ref")
    connected = _read_optional_bool(payload, "connected")
    conn_status = _read_optional_str(payload, "status")
    # Every valid connect status response must provide service, end_user_ref, boolean connected, and status string.
    if not service or not end_user_ref or connected is None or not conn_status:
        raise FusedRuntimeError("RUNTIME_RESPONSE_INVALID", status, False)
    return ConnectStatusResponse(
        service=service,
        end_user_ref=end_user_ref,
        connected=connected,
        status=conn_status,
        auth_name=_read_optional_str(payload, "authName", "auth_name"),
    )


def _parse_catalog_operation(entry: Any, status: int) -> CatalogOperationDescriptor:
    """Parse one catalog operation descriptor, failing closed if identity fields are missing."""
    # Reject non-object items inside the catalog operations array.
    if not isinstance(entry, dict):
        raise FusedRuntimeError("RUNTIME_RESPONSE_INVALID", status, False)
    operation = _read_optional_str(entry, "operation")
    kind = _read_optional_str(entry, "kind")
    # Every catalog operation must declare its flat key and target kind.
    if not operation or not kind:
        raise FusedRuntimeError("RUNTIME_RESPONSE_INVALID", status, False)
    return CatalogOperationDescriptor(
        operation=operation,
        kind=kind,
        target=_read_optional_str(entry, "target"),
        version=_read_optional_str(entry, "version"),
        description=_read_optional_str(entry, "description"),
        idempotency=_read_optional_str(entry, "idempotency"),
        input_schema=_read_optional_schema(entry, "inputSchema", "input_schema"),
        output_schema=_read_optional_schema(entry, "outputSchema", "output_schema"),
        input_optional=_read_optional_bool(entry, "inputOptional", "input_optional"),
    )


def _parse_catalog_event(entry: Any, status: int) -> CatalogEventDescriptor:
    """Parse one catalog event descriptor, failing closed if the event key is missing."""
    # Reject non-object items inside the catalog events array.
    if not isinstance(entry, dict):
        raise FusedRuntimeError("RUNTIME_RESPONSE_INVALID", status, False)
    event = _read_optional_str(entry, "event")
    # Every catalog event must declare its flat event identifier.
    if not event:
        raise FusedRuntimeError("RUNTIME_RESPONSE_INVALID", status, False)
    return CatalogEventDescriptor(
        event=event,
        service=_read_optional_str(entry, "service"),
        webhook_name=_read_optional_str(entry, "webhookName", "webhook_name"),
        description=_read_optional_str(entry, "description"),
        payload_schema=_read_optional_schema(entry, "payloadSchema", "payload_schema"),
    )


def _parse_catalog_response(payload: Mapping[str, Any], status: int) -> CatalogResponse:
    """Parse and validate a GET /v1/catalog response payload."""
    raw_ops = payload.get("operations")
    # Require an explicit operations array so non-catalog objects fail closed.
    if not isinstance(raw_ops, list):
        raise FusedRuntimeError("RUNTIME_RESPONSE_INVALID", status, False)
    # Treat omitted events as empty while failing closed if a non-list value is supplied.
    if "events" in payload and not isinstance(payload["events"], list):
        raise FusedRuntimeError("RUNTIME_RESPONSE_INVALID", status, False)
    raw_events = payload.get("events", [])
    transports = _read_optional_string_list(payload, "transports", status)
    # Reject unknown transport names returned in catalog metadata.
    if transports is not None and not all(item in _ALLOWED_TRANSPORTS for item in transports):
        raise FusedRuntimeError("RUNTIME_RESPONSE_INVALID", status, False)

    return CatalogResponse(
        operations=[_parse_catalog_operation(item, status) for item in raw_ops],
        events=[_parse_catalog_event(item, status) for item in raw_events],
        schema_version=_read_optional_str(payload, "schemaVersion", "schema_version"),
        transports=transports,  # type: ignore[arg-type]
    )


def _parse_substitute_token_response(payload: Mapping[str, Any], status: int) -> CreateSubstituteTokenResponse:
    """Parse and validate a POST /v1/tokens/substitute response, enforcing the depth-1 invariant."""
    token = _read_optional_str(payload, "token")
    # Accept tokenId/token_id or Engine's canonical ExecutionTokenResponse `id` field.
    token_id = _read_optional_str(payload, "tokenId", "token_id") or _read_optional_str(payload, "id")
    parent_token_id = _read_optional_str(payload, "parentTokenId", "parent_token_id")
    # Every minted substitute token must return its secret, durable ID, and parent lineage ID.
    if not token or not token_id or not parent_token_id:
        raise FusedRuntimeError("RUNTIME_RESPONSE_INVALID", status, False)

    # Depth-1 invariant: fail closed if either canDelegate or can_delegate is present and not strictly boolean False.
    for key in ("canDelegate", "can_delegate"):
        if key in payload and payload[key] is not False:
            raise FusedRuntimeError("RUNTIME_RESPONSE_INVALID", status, False)

    allow = _read_optional_string_list(payload, "allow", status)
    version_pins = _read_optional_string_map(payload, "versionPins", "version_pins", status)
    events = _read_optional_string_list(payload, "events", status)
    transports = _read_optional_string_list(payload, "transports", status)
    # Reject unrecognized transport strings returned by a malformed server.
    if transports is not None and not all(item in _ALLOWED_TRANSPORTS for item in transports):
        raise FusedRuntimeError("RUNTIME_RESPONSE_INVALID", status, False)

    return CreateSubstituteTokenResponse(
        token=token,
        token_id=token_id,
        parent_token_id=parent_token_id,
        can_delegate=False,
        name=_read_optional_str(payload, "name"),
        allow=allow,
        version_pins=version_pins,
        events=events,
        transports=transports,  # type: ignore[arg-type]
        expires_at=_read_optional_str(payload, "expiresAt", "expires_at"),
        rate_limit_rpm=_read_optional_int(payload, "rateLimitRpm", "rate_limit_rpm"),
        concurrency_limit=_read_optional_int(payload, "concurrencyLimit", "concurrency_limit"),
    )


def _send_pooled_json_request(
    pool: _KeepAliveConnectionPool,
    method: str,
    path: str,
    body: bytes | None,
    headers: Mapping[str, str],
    max_response_bytes: int,
    deadline: float,
) -> tuple[int, dict[str, Any]]:
    """Execute one bounded, non-retrying JSON HTTP/1.1 keep-alive request through the connection pool."""
    remaining = deadline - time.monotonic()
    # Fail fast if the deadline already expired before checking out a socket.
    if remaining <= 0:
        raise FusedRuntimeError("RUNTIME_TIMEOUT", 408, True)

    conn = pool.checkout(remaining)
    reusable = False
    try:
        conn.request(method, path, body=body, headers=dict(headers))
        remaining = deadline - time.monotonic()
        # Abort before awaiting response headers if writing the request exhausted the deadline.
        if remaining <= 0:
            raise FusedRuntimeError("RUNTIME_TIMEOUT", 408, True)
        # Propagate the remaining request budget onto the live socket before reading headers.
        if conn.sock is not None:
            conn.sock.settimeout(remaining)
        response = conn.getresponse()
        status = int(response.status)
        # Reject any HTTP 3xx redirect fail-closed without following Location.
        if 300 <= status < 400:
            raise FusedRuntimeError("RUNTIME_REDIRECT_REJECTED", status, False)
        # Translate non-2xx responses into bounded sanitized errors while reusing clean 4xx keep-alive sockets.
        if status < 200 or status >= 300:
            runtime_err = _parse_http_error_response(response, status, max_response_bytes, deadline)
            # Reuse the socket only when a clean non-timeout 4xx body drained to EOF on HTTP/1.1.
            if status < 500 and status != 408 and not response.will_close and response.version == 11 and response.isclosed():
                reusable = True
            raise runtime_err
        _assert_json_content_type(response.headers, status, response.close)
        raw_text = _read_bounded_response_text(response, status, max_response_bytes, deadline)
        # Return the connection to the pool only when HTTP/1.1 keep-alive is active and the body drained to EOF.
        if not response.will_close and response.version == 11 and response.isclosed():
            reusable = True
        return status, _parse_json_object(raw_text, status)
    except FusedRuntimeError:
        # Preserve already-sanitized runtime errors raised by redirect, media, size, status, or JSON guards.
        raise
    except BaseException as exc:
        # Never swallow interpreter shutdown or keyboard interrupts.
        if not isinstance(exc, Exception):
            raise
        # Distinguish local deadline expiration from generic transport failures.
        if _is_timeout_exception(exc):
            raise FusedRuntimeError("RUNTIME_TIMEOUT", 408, True) from None
        # Collapse raw transport errors to a stable code with zero ambiguous auto-retry.
        raise FusedRuntimeError("RUNTIME_NETWORK_ERROR", 0, True) from None
    finally:
        # Either return a clean drained HTTP/1.1 socket to the pool or close it deterministically.
        if reusable:
            pool.release(conn)
        else:
            try:
                conn.close()
            except Exception:
                pass


def _send_single_json_request(
    opener: urllib.request.OpenerDirector,
    origin: str,
    method: str,
    path: str,
    body: bytes | None,
    bearer_token: str | None,
    extra_headers: Mapping[str, str] | None,
    effective_timeout_ms: int,
    max_response_bytes: int,
    pool: _KeepAliveConnectionPool | None = None,
) -> tuple[int, dict[str, Any]]:
    """Execute one bounded, non-retrying JSON HTTP attempt against Engine (reusing pooled keep-alive sockets)."""
    deadline = time.monotonic() + (effective_timeout_ms / 1000.0)
    headers: dict[str, str] = {"Accept": "application/json"}
    # Attach Authorization only on authenticated endpoints (omitted for POST /v1/tokens/exchange).
    if bearer_token is not None:
        headers["Authorization"] = f"Bearer {bearer_token}"
    # Merge caller-derived validated headers such as Idempotency-Key, Prefer, and read handles.
    if extra_headers:
        headers.update(extra_headers)
    # Attach JSON Content-Type only when sending a serialized request body.
    if body is not None:
        headers["Content-Type"] = "application/json"

    # Prefer the persistent HTTP/1.1 keep-alive pool for all direct connections; fall back to urllib only for ambient proxies.
    if pool is not None and not _origin_uses_ambient_proxy(origin):
        return _send_pooled_json_request(
            pool=pool,
            method=method,
            path=path,
            body=body,
            headers=headers,
            max_response_bytes=max_response_bytes,
            deadline=deadline,
        )

    request = urllib.request.Request(
        url=f"{origin}{path}",
        data=body,
        headers=headers,
        method=method,
    )

    try:
        remaining = deadline - time.monotonic()
        # Fail fast if the deadline already expired before opening the socket.
        if remaining <= 0:
            raise FusedRuntimeError("RUNTIME_TIMEOUT", 408, True)
        with opener.open(request, timeout=remaining) as response:
            status = int(response.status)
            # Reject any 3xx redirect that was not intercepted by _NoRedirectHandler.
            if 300 <= status < 400:
                raise FusedRuntimeError("RUNTIME_REDIRECT_REJECTED", status, False)
            _assert_json_content_type(response.headers, status, response.close)
            raw_text = _read_bounded_response_text(response, status, max_response_bytes, deadline)
            return status, _parse_json_object(raw_text, status)
    except FusedRuntimeError:
        # Preserve already-sanitized runtime errors raised by redirect, media, size, or JSON guards.
        raise
    except urllib.error.HTTPError as exc:
        # Always release the error response stream and convert non-2xx responses to sanitized errors.
        try:
            runtime_err = _parse_http_error(exc, max_response_bytes, deadline)
        finally:
            try:
                exc.close()
            except Exception:
                pass
        raise runtime_err from None
    except BaseException as exc:
        # Never swallow interpreter shutdown or keyboard interrupts.
        if not isinstance(exc, Exception):
            raise
        # Distinguish local deadline expiration from generic transport failures.
        if _is_timeout_exception(exc):
            raise FusedRuntimeError("RUNTIME_TIMEOUT", 408, True) from None
        # Collapse raw transport errors to a stable code so hostnames or proxies never leak.
        raise FusedRuntimeError("RUNTIME_NETWORK_ERROR", 0, True) from None


def _create_exchange_sender(
    opener: urllib.request.OpenerDirector,
    origin: str,
    default_timeout_ms: int,
    max_response_bytes: int,
    pool: _KeepAliveConnectionPool | None = None,
) -> Callable[[bytes, int | None], tuple[int, dict[str, Any]]]:
    """Create a private unauthenticated JSON POST sender for POST /v1/tokens/exchange."""

    def send_exchange(body: bytes, timeout_ms: int | None = None) -> tuple[int, dict[str, Any]]:
        """Dispatch POST /v1/tokens/exchange without Authorization header or 401 retries."""
        effective_timeout = _validate_timeout_ms(timeout_ms, default_timeout_ms)
        return _send_single_json_request(
            opener=opener,
            origin=origin,
            method="POST",
            path="/v1/tokens/exchange",
            body=body,
            bearer_token=None,
            extra_headers=None,
            effective_timeout_ms=effective_timeout,
            max_response_bytes=max_response_bytes,
            pool=pool,
        )

    return send_exchange


def _create_sync_transport_sender(
    opener: urllib.request.OpenerDirector,
    origin: str,
    token: str | None,
    auth_session: _SyncBoundAuthSession | None,
    default_timeout_ms: int,
    max_response_bytes: int,
    pool: _KeepAliveConnectionPool | None = None,
) -> Callable[[str, str, bytes | None, Mapping[str, str] | None, int | None], tuple[int, dict[str, Any]]]:
    """Create a private sync HTTP sender with bounded 1x 401 recovery only for dynamic auth providers."""

    def send_json_request(
        method: str,
        path: str,
        body: bytes | None = None,
        extra_headers: Mapping[str, str] | None = None,
        timeout_ms: int | None = None,
    ) -> tuple[int, dict[str, Any]]:
        """Execute one bounded authenticated JSON request (with at most 1 retry on 401 for dynamic auth)."""
        effective_timeout_ms = _validate_timeout_ms(timeout_ms, default_timeout_ms)
        # Allow a single 401 recovery retry ONLY for dynamic auth providers; static tokens execute once.
        max_attempts = 2 if auth_session is not None else 1
        for attempt in range(max_attempts):
            bearer = auth_session.get_token() if auth_session is not None else token
            try:
                return _send_single_json_request(
                    opener=opener,
                    origin=origin,
                    method=method,
                    path=path,
                    body=body,
                    bearer_token=bearer,
                    extra_headers=extra_headers,
                    effective_timeout_ms=effective_timeout_ms,
                    max_response_bytes=max_response_bytes,
                    pool=pool,
                )
            except FusedRuntimeError as err:
                # Bounded 1x 401 recovery: evict the rejected dynamic token and re-exchange once before failing.
                if auth_session is not None and attempt == 0 and err.status == 401 and bearer is not None:
                    auth_session.invalidate(bearer)
                    continue
                raise
        raise FusedRuntimeError("RUNTIME_ERROR", 0, False)

    return send_json_request


def _create_async_transport_sender(
    opener: urllib.request.OpenerDirector,
    origin: str,
    token: str | None,
    auth_session: _AsyncBoundAuthSession | None,
    default_timeout_ms: int,
    max_response_bytes: int,
    pool: _KeepAliveConnectionPool | None = None,
) -> Callable[[str, str, bytes | None, Mapping[str, str] | None, int | None], Awaitable[tuple[int, dict[str, Any]]]]:
    """Create a private async HTTP sender coordinating asyncio auth singleflight with 1x 401 recovery."""

    async def send_json_request(
        method: str,
        path: str,
        body: bytes | None = None,
        extra_headers: Mapping[str, str] | None = None,
        timeout_ms: int | None = None,
    ) -> tuple[int, dict[str, Any]]:
        """Execute one bounded async authenticated JSON request with bounded 1x 401 recovery for dynamic auth."""
        effective_timeout_ms = _validate_timeout_ms(timeout_ms, default_timeout_ms)
        # Allow at most 1 retry on HTTP 401 ONLY when using dynamic auth; static tokens never retry.
        max_attempts = 2 if auth_session is not None else 1
        for attempt in range(max_attempts):
            bearer = await auth_session.get_token() if auth_session is not None else token
            try:
                return await asyncio.to_thread(
                    _send_single_json_request,
                    opener,
                    origin,
                    method,
                    path,
                    body,
                    bearer,
                    extra_headers,
                    effective_timeout_ms,
                    max_response_bytes,
                    pool,
                )
            except FusedRuntimeError as err:
                # Bounded 1x 401 recovery: evict rejected dynamic token and re-exchange once on the event loop.
                if auth_session is not None and attempt == 0 and err.status == 401 and bearer is not None:
                    await auth_session.invalidate(bearer)
                    continue
                raise
        raise FusedRuntimeError("RUNTIME_ERROR", 0, False)

    return send_json_request


def _build_event_stream_path(
    events: Sequence[str] | None,
    *,
    consumer: str | None = None,
    ack_wait_ms: int | None = None,
    deliver: StreamDeliverPolicy | None = None,
    has_last_event_id: bool = False,
) -> str:
    """Validate optional event stream filters and durability params and build `/v1/events/stream`."""
    params: dict[str, str] = {}

    # Validate and attach explicit event filters when narrowing the token's authorized list.
    if events is not None:
        validated = _validate_grant_list(events, "event filter")
        # Match Engine's invalid_event_filter contract by rejecting explicit empty filter lists.
        if len(validated) == 0:
            raise ValueError("Invalid Fused event filter")
        params["events"] = ",".join(validated)

    # Validate optional named durable consumer and reject conflicts with client-side Last-Event-ID.
    if consumer is not None:
        # Enforce Engine's safe ASCII durable consumer identifier bounds locally.
        if (
            not isinstance(consumer, str)
            or len(consumer) > MAX_EVENT_CONSUMER_LENGTH
            or _EVENT_CONSUMER_PATTERN.fullmatch(consumer) is None
        ):
            raise ValueError("Invalid Fused event consumer")
        # Server-tracked durable consumers cannot combine with a client-supplied Last-Event-ID cursor.
        if has_last_event_id:
            raise ValueError("Cannot combine Fused event consumer with last_event_id")
        params["consumer"] = consumer

    # Validate optional ack_wait_ms strictly for durable consumers within Engine's [5s, 5m] window.
    if ack_wait_ms is not None:
        # Reject ack_wait_ms when no durable consumer is selected so intent never silently drops.
        if consumer is None:
            raise ValueError("Fused ack_wait_ms requires consumer")
        # Reject booleans, floats, and out-of-range redelivery timeouts locally.
        if (
            not _is_strict_int(ack_wait_ms)
            or ack_wait_ms < MIN_EVENT_ACK_WAIT_MS
            or ack_wait_ms > MAX_EVENT_ACK_WAIT_MS
        ):
            raise ValueError("Invalid Fused ack_wait_ms")
        params["ack_wait_ms"] = str(ack_wait_ms)

    # Validate optional initial deliver policy ("new" or "all") and reject conflicts with Last-Event-ID.
    if deliver is not None:
        # Explicit deliver policy conflicts with resuming from an exact Last-Event-ID sequence.
        if has_last_event_id:
            raise ValueError("Cannot combine Fused event deliver policy with last_event_id")
        # Restrict deliver policy strictly to Engine's two supported modes.
        if deliver not in ("new", "all"):
            raise ValueError("Invalid Fused event deliver policy")
        params["deliver"] = deliver

    # Omit query string completely when all parameters are left at Engine defaults.
    if not params:
        return "/v1/events/stream"
    return f"/v1/events/stream?{urllib.parse.urlencode(params)}"


def _serialize_event_ack_body(ack_token: str, *, delay_ms: int | None = None) -> bytes:
    """Validate and encode a POST /v1/events/ack or /v1/events/nack JSON request payload."""
    valid_token = _validate_header_token(ack_token, MAX_EVENT_ACK_TOKEN_LENGTH, "ack_token")
    wire: dict[str, Any] = {"ack_token": valid_token}
    # Validate optional nack redelivery delay against Engine's [0, 300000] ms bounds.
    if delay_ms is not None:
        # Reject booleans, floats, negative, or out-of-range delays locally.
        if not _is_strict_int(delay_ms) or delay_ms < 0 or delay_ms > MAX_EVENT_NACK_DELAY_MS:
            raise ValueError("Invalid Fused nack delay_ms")
        wire["delay_ms"] = delay_ms
    return json.dumps(wire, allow_nan=False, separators=(",", ":")).encode("utf-8")


def _assert_event_ack_status(payload: Mapping[str, Any], http_status: int, expected: str) -> None:
    """Verify Engine's ack/nack confirmation envelope carries the expected status string."""
    # Fail closed if a 2xx response lacks Engine's exact ack/nack confirmation status.
    if payload.get("status") != expected:
        raise FusedRuntimeError("RUNTIME_RESPONSE_INVALID", http_status, False)


def _open_single_sse_response(
    opener: urllib.request.OpenerDirector,
    origin: str,
    path: str,
    bearer_token: str,
    extra_headers: Mapping[str, str],
    effective_timeout_ms: int,
    max_response_bytes: int,
) -> Any:
    """Open one authenticated GET /v1/events/stream SSE connection with redirect and media-type checks."""
    deadline = time.monotonic() + (effective_timeout_ms / 1000.0)
    headers: dict[str, str] = {
        "Accept": "text/event-stream",
        "Authorization": f"Bearer {bearer_token}",
    }
    headers.update(extra_headers)
    req = urllib.request.Request(url=f"{origin}{path}", headers=headers, method="GET")

    try:
        remaining = deadline - time.monotonic()
        # Fail fast if the initial connect deadline has already elapsed.
        if remaining <= 0:
            raise FusedRuntimeError("RUNTIME_TIMEOUT", 408, True)
        response = opener.open(req, timeout=remaining)
    except FusedRuntimeError:
        raise
    except urllib.error.HTTPError as exc:
        try:
            runtime_err = _parse_http_error(exc, max_response_bytes, deadline)
        finally:
            try:
                exc.close()
            except Exception:
                pass
        raise runtime_err from None
    except BaseException as exc:
        if not isinstance(exc, Exception):
            raise
        if _is_timeout_exception(exc):
            raise FusedRuntimeError("RUNTIME_TIMEOUT", 408, True) from None
        raise FusedRuntimeError("RUNTIME_NETWORK_ERROR", 0, True) from None

    status = int(response.status)
    # Fail closed on any 3xx redirect that reached the response object.
    if 300 <= status < 400:
        response.close()
        raise FusedRuntimeError("RUNTIME_REDIRECT_REJECTED", status, False)
    raw_ct = response.headers.get("Content-Type") if response.headers is not None else None
    media_type = raw_ct.split(";", 1)[0].strip().lower() if isinstance(raw_ct, str) else ""
    # Require text/event-stream so JSON/HTML error proxies cannot masquerade as SSE streams.
    if media_type != "text/event-stream":
        response.close()
        raise FusedRuntimeError("RUNTIME_RESPONSE_INVALID", status, False)
    return response


def _read_next_sse_event(response: Any, max_event_bytes: int) -> StreamEvent | None:
    """Read and parse the next bounded SSE event frame from an open HTTPResponse (None on EOF)."""
    event_id: str | None = None
    event_name: str | None = None
    data_lines: list[str] = []
    frame_bytes = 0

    while True:
        raw_line = response.readline(max_event_bytes + 1)
        # End iteration cleanly when the server closes the SSE stream.
        if not raw_line:
            # Flush a final unterminated event block if data lines were buffered before EOF.
            if data_lines:
                return StreamEvent(data="\n".join(data_lines), event=event_name, id=event_id)
            return None
        frame_bytes += len(raw_line)
        # Bound memory per SSE frame strictly to max_event_bytes.
        if frame_bytes > max_event_bytes:
            raise FusedRuntimeError("RUNTIME_RESPONSE_TOO_LARGE", int(response.status), False)
        try:
            line = raw_line.decode("utf-8", errors="strict").rstrip("\r\n")
        except UnicodeDecodeError:
            raise FusedRuntimeError("RUNTIME_RESPONSE_INVALID", int(response.status), False) from None

        # Blank line terminates the current SSE frame.
        if line == "":
            if data_lines:
                return StreamEvent(data="\n".join(data_lines), event=event_name, id=event_id)
            event_id = None
            event_name = None
            frame_bytes = 0
            continue
        # Ignore SSE keepalive/readiness comments starting with ':'.
        if line.startswith(":"):
            continue
        if ":" in line:
            field_name, value = line.split(":", 1)
            # Strip one optional leading space after the colon per the WHATWG EventSource spec.
            if value.startswith(" "):
                value = value[1:]
        else:
            field_name, value = line, ""
        # Capture standard SSE fields while ignoring extension fields.
        if field_name == "id":
            event_id = value
        elif field_name == "event":
            event_name = value
        elif field_name == "data":
            data_lines.append(value)


def _normalize_mint_arguments(
    request: MintTokenRequest | Mapping[str, Any] | None,
    kwargs: dict[str, Any],
) -> MintTokenRequest | Mapping[str, Any] | None:
    """Allow callers to pass either a MintTokenRequest/dict OR ergonomic keyword arguments to auth.mint()."""
    # Reject combining both a positional request object and keyword field overrides to prevent ambiguity.
    if request is not None and kwargs:
        raise ValueError("Cannot pass both a MintTokenRequest and keyword field overrides to mint()")
    if kwargs:
        return kwargs
    return request


def _validate_client_auth_exclusivity(token: str | None, auth: FusedAuthProvider | None) -> None:
    """Enforce strict mutual exclusion between static `token` and dynamic `auth` providers."""
    # Reject specifying both token and auth simultaneously.
    if token is not None and auth is not None:
        raise ValueError("Cannot specify both token and auth")
    # Reject specifying neither token nor auth.
    if token is None and auth is None:
        raise ValueError("A valid Fused execution token or auth provider is required")
    # Validate auth provider type explicitly when supplied.
    if auth is not None and not isinstance(auth, FusedAuthProvider):
        raise ValueError("A valid Fused auth provider is required")


class FusedAuthClient:
    """Synchronous one-off OIDC token minting helper attached to FusedClient.auth."""

    __slots__ = ("_auth_session",)

    def __init__(self, auth_session: _SyncBoundAuthSession | None) -> None:
        """Bind to the client's private synchronous auth session (or None for static-token clients)."""
        self._auth_session = auth_session

    def __repr__(self) -> str:
        """Return a safe diagnostic representation without revealing auth credentials."""
        return "FusedAuthClient()"

    def mint(
        self,
        request: MintTokenRequest | Mapping[str, Any] | None = None,
        *,
        timeout_ms: int | None = None,
        grant: str | None = None,
        actor_token: Any = None,
        name: str | None = None,
        allow: Sequence[str] | None = None,
        version_pins: Mapping[str, str] | None = None,
        events: Sequence[str] | None = None,
        transports: Sequence[RuntimeTransport] | None = None,
        bindings: Sequence[SubstituteTokenBinding | Mapping[str, Any]] | None = None,
        expires_in: int | None = None,
        rate_limit_rpm: int | None = None,
        concurrency_limit: int | None = None,
    ) -> MintedToken:
        """Mint a one-off narrowed token via OIDC exchange without mutating the client's cached token."""
        # Reject one-off OIDC minting on static-token clients fail-closed.
        if self._auth_session is None:
            raise FusedRuntimeError("AUTH_MINT_UNSUPPORTED", 400, False)
        kw_fields = {
            key: value
            for key, value in (
                ("grant", grant),
                ("actor_token", actor_token),
                ("name", name),
                ("allow", allow),
                ("version_pins", version_pins),
                ("events", events),
                ("transports", transports),
                ("bindings", bindings),
                ("expires_in", expires_in),
                ("rate_limit_rpm", rate_limit_rpm),
                ("concurrency_limit", concurrency_limit),
            )
            if value is not None
        }
        effective_req = _normalize_mint_arguments(request, kw_fields)
        return self._auth_session.mint(effective_req, timeout_ms=timeout_ms)


class AsyncFusedAuthClient:
    """Asynchronous one-off OIDC token minting helper attached to AsyncFusedClient.auth."""

    __slots__ = ("_auth_session",)

    def __init__(self, auth_session: _AsyncBoundAuthSession | None) -> None:
        """Bind to the client's private asynchronous auth session (or None for static-token clients)."""
        self._auth_session = auth_session

    def __repr__(self) -> str:
        """Return a safe diagnostic representation without revealing auth credentials."""
        return "AsyncFusedAuthClient()"

    async def mint(
        self,
        request: MintTokenRequest | Mapping[str, Any] | None = None,
        *,
        timeout_ms: int | None = None,
        grant: str | None = None,
        actor_token: Any = None,
        name: str | None = None,
        allow: Sequence[str] | None = None,
        version_pins: Mapping[str, str] | None = None,
        events: Sequence[str] | None = None,
        transports: Sequence[RuntimeTransport] | None = None,
        bindings: Sequence[SubstituteTokenBinding | Mapping[str, Any]] | None = None,
        expires_in: int | None = None,
        rate_limit_rpm: int | None = None,
        concurrency_limit: int | None = None,
    ) -> MintedToken:
        """Asynchronously mint a one-off narrowed token without mutating the client's cached token."""
        # Reject one-off OIDC minting on static-token clients fail-closed.
        if self._auth_session is None:
            raise FusedRuntimeError("AUTH_MINT_UNSUPPORTED", 400, False)
        kw_fields = {
            key: value
            for key, value in (
                ("grant", grant),
                ("actor_token", actor_token),
                ("name", name),
                ("allow", allow),
                ("version_pins", version_pins),
                ("events", events),
                ("transports", transports),
                ("bindings", bindings),
                ("expires_in", expires_in),
                ("rate_limit_rpm", rate_limit_rpm),
                ("concurrency_limit", concurrency_limit),
            )
            if value is not None
        }
        effective_req = _normalize_mint_arguments(request, kw_fields)
        return await self._auth_session.mint(effective_req, timeout_ms=timeout_ms)


class FusedExecutionsClient:
    """Synchronous execution inspection and rerun client scoped to the presenting Execution Token."""

    __slots__ = ("_send",)

    def __init__(
        self,
        send_fn: Callable[[str, str, bytes | None, Mapping[str, str] | None, int | None], tuple[int, dict[str, Any]]],
    ) -> None:
        """Bind the executions sub-client to the parent client's private transport closure."""
        self._send = send_fn

    def __repr__(self) -> str:
        """Return a safe representation without exposing transport internals."""
        return "FusedExecutionsClient()"

    def get(
        self,
        execution_id: str,
        *,
        read_handle: str | None = None,
        timeout_ms: int | None = None,
    ) -> ExecutionReceipt[Any]:
        """Fetch an execution receipt by ID, forwarding an optional read handle header."""
        valid_id = _validate_execution_id(execution_id)
        headers: dict[str, str] = {}
        # Forward optional read handles only after printable-ASCII header validation.
        if read_handle is not None:
            headers["X-Execution-Read-Handle"] = _validate_header_token(
                read_handle, MAX_IDEMPOTENCY_KEY_LENGTH, "read_handle"
            )
        encoded_id = urllib.parse.quote(valid_id, safe="-_.~")
        status, payload = self._send("GET", f"/v1/executions/{encoded_id}", None, headers, timeout_ms)
        return _parse_execution_receipt(payload, status)

    def rerun(
        self,
        execution_id: str,
        *,
        idempotency: bool = True,
        idempotency_key: str | None = None,
        read_handle: str | None = None,
        wait_seconds: int | None = None,
        async_mode: bool = False,
        timeout_ms: int | None = None,
    ) -> ExecutionReceipt[Any]:
        """Re-run an existing durable execution by ID with optional read handle, idempotency, and Prefer headers."""
        valid_id = _validate_execution_id(execution_id)
        headers: dict[str, str] = {}
        # Forward optional read handles only after printable-ASCII header validation.
        if read_handle is not None:
            headers["X-Execution-Read-Handle"] = _validate_header_token(
                read_handle, MAX_IDEMPOTENCY_KEY_LENGTH, "read_handle"
            )
        resolved_key = _resolve_idempotency_key(idempotency, idempotency_key)
        # Attach Idempotency-Key unless explicitly disabled by the caller.
        if resolved_key is not None:
            headers["Idempotency-Key"] = resolved_key
        prefer = _build_prefer_header(async_mode, wait_seconds)
        # Attach RFC 7240 Prefer header only when async or wait controls are requested.
        if prefer is not None:
            headers["Prefer"] = prefer
        encoded_id = urllib.parse.quote(valid_id, safe="-_.~")
        status, payload = self._send("POST", f"/v1/executions/{encoded_id}/rerun", b"{}", headers, timeout_ms)
        return _parse_execution_receipt(payload, status)


class FusedTokensClient:
    """Synchronous token delegation client available only to explicitly delegable root Execution Tokens."""

    __slots__ = ("_send",)

    def __init__(
        self,
        send_fn: Callable[[str, str, bytes | None, Mapping[str, str] | None, int | None], tuple[int, dict[str, Any]]],
    ) -> None:
        """Bind the tokens sub-client to the parent client's private transport closure."""
        self._send = send_fn

    def __repr__(self) -> str:
        """Return a safe representation without exposing transport internals."""
        return "FusedTokensClient()"

    def create_substitute(
        self,
        request: CreateSubstituteTokenRequest | Mapping[str, Any],
        *,
        timeout_ms: int | None = None,
    ) -> CreateSubstituteTokenResponse:
        """Mint a depth-1 narrowed substitute token from a delegable root Execution Token."""
        body = _serialize_substitute_request(request)
        status, payload = self._send("POST", "/v1/tokens/substitute", body, None, timeout_ms)
        return _parse_substitute_token_response(payload, status)


class FusedConnectClient:
    """Runtime end-user OAuth connect session and status client using the parent transport closure."""

    __slots__ = ("_send",)

    def __init__(
        self,
        send_fn: Callable[[str, str, bytes | None, Mapping[str, str] | None, int | None], tuple[int, dict[str, Any]]],
    ) -> None:
        """Bind the connect sub-client to the parent client's private transport sender."""
        self._send = send_fn

    def __repr__(self) -> str:
        """Return a safe representation without exposing transport internals."""
        return "FusedConnectClient()"

    def start(
        self,
        request: ConnectStartRequest | Mapping[str, Any],
        *,
        timeout_ms: int | None = None,
    ) -> ConnectStartResponse:
        """Start an end-user OAuth connect session via POST /v1/connect/sessions."""
        body = _serialize_connect_start_request(request)
        status, payload = self._send("POST", "/v1/connect/sessions", body, None, timeout_ms)
        return _parse_connect_start_response(payload, status)

    def status(
        self,
        request: ConnectStatusRequest | Mapping[str, Any],
        *,
        timeout_ms: int | None = None,
    ) -> ConnectStatusResponse:
        """Check whether an end-user reference currently has an active OAuth connection via GET /v1/connect/status."""
        path = _build_connect_status_path(request)
        status, payload = self._send("GET", path, None, None, timeout_ms)
        return _parse_connect_status_response(payload, status)


class FusedClient:
    """Zero-dependency synchronous HTTP client for Fused Engine's single runtime surface."""

    __slots__ = ("_pool", "_send", "_open_stream", "executions", "tokens", "auth", "connect")

    def __init__(
        self,
        engine_url: str,
        token: str | None = None,
        *,
        auth: FusedAuthProvider | None = None,
        timeout_ms: int | None = None,
        max_response_bytes: int | None = None,
        max_idle_connections: int | None = None,
    ) -> None:
        """Initialize a validated Fused runtime client without exposing bearer credentials on the instance."""
        origin = validate_engine_origin(engine_url)
        _validate_client_auth_exclusivity(token, auth)
        valid_timeout_ms = _validate_timeout_ms(timeout_ms, DEFAULT_TIMEOUT_MS)
        valid_max_bytes = _validate_max_response_bytes(max_response_bytes)
        valid_max_idle = _validate_max_idle_connections(max_idle_connections)

        opener = _build_http_opener()
        pool = _KeepAliveConnectionPool(origin, max_idle=valid_max_idle)
        self._pool = pool
        exchange_sender = _create_exchange_sender(opener, origin, valid_timeout_ms, valid_max_bytes, pool=pool)

        valid_token: str | None = None
        bound_auth: _SyncBoundAuthSession | None = None
        # Validate static token or bind dynamic auth provider upfront so misconfigurations fail fast.
        if token is not None:
            valid_token = _validate_token(token)
        else:
            bound_auth = auth._bind_sync(origin, exchange_sender)  # type: ignore[union-attr]

        self._send = _create_sync_transport_sender(
            opener=opener,
            origin=origin,
            token=valid_token,
            auth_session=bound_auth,
            default_timeout_ms=valid_timeout_ms,
            max_response_bytes=valid_max_bytes,
            pool=pool,
        )

        def open_stream_closure(
            path: str,
            headers: Mapping[str, str],
            override_auth: FusedAuthProvider | None,
            stream_timeout_ms: int | None,
        ) -> Iterator[StreamEvent]:
            """Connect GET /v1/events/stream with 1x 401 recovery and yield bounded SSE frames."""
            effective_timeout = _validate_timeout_ms(stream_timeout_ms, valid_timeout_ms)
            active_auth = bound_auth
            active_token = valid_token
            # Bind an optional per-stream auth override (reusing client session if identical provider passed).
            if override_auth is not None:
                if not isinstance(override_auth, FusedAuthProvider):
                    raise ValueError("A valid Fused auth provider is required")
                active_auth = (
                    bound_auth
                    if (override_auth is auth and bound_auth is not None)
                    else override_auth._bind_sync(origin, exchange_sender)
                )
                active_token = None

            max_attempts = 2 if active_auth is not None else 1
            response: Any = None
            for attempt in range(max_attempts):
                bearer = active_auth.get_token() if active_auth is not None else active_token
                try:
                    response = _open_single_sse_response(
                        opener=opener,
                        origin=origin,
                        path=path,
                        bearer_token=bearer,  # type: ignore[arg-type]
                        extra_headers=headers,
                        effective_timeout_ms=effective_timeout,
                        max_response_bytes=valid_max_bytes,
                    )
                    break
                except FusedRuntimeError as err:
                    # Bounded 1x 401 recovery on initial SSE connect for dynamic auth providers.
                    if active_auth is not None and attempt == 0 and err.status == 401 and bearer is not None:
                        active_auth.invalidate(bearer)
                        continue
                    raise

            def _iterate() -> Iterator[StreamEvent]:
                """Yield SSE frames and guarantee the underlying socket closes on exit or error."""
                try:
                    while True:
                        ev = _read_next_sse_event(response, valid_max_bytes)
                        if ev is None:
                            break
                        yield ev
                finally:
                    try:
                        response.close()
                    except Exception:
                        pass

            return _iterate()

        self._open_stream = open_stream_closure
        self.executions = FusedExecutionsClient(self._send)
        self.tokens = FusedTokensClient(self._send)
        self.auth = FusedAuthClient(bound_auth)
        self.connect = FusedConnectClient(self._send)

    def __repr__(self) -> str:
        """Return a safe representation that never reveals bearer token credentials."""
        return "FusedClient()"

    def close(self) -> None:
        """Close all pooled idle HTTP keep-alive connections held by this client."""
        self._pool.close()

    def __enter__(self) -> FusedClient:
        """Support context-manager usage cleanly."""
        return self

    def __exit__(self, exc_type: Any, exc: Any, tb: Any) -> None:
        """Release pooled keep-alive sockets on context manager exit without suppressing exceptions."""
        self.close()
        return None

    def call(
        self,
        operation: str,
        input: Any = None,
        *,
        idempotency: bool = True,
        idempotency_key: str | None = None,
        selector: RuntimeSelector | Mapping[str, Any] | None = None,
        pagination: RuntimePaginationOptions | Mapping[str, Any] | None = None,
        wait_seconds: int | None = None,
        async_mode: bool = False,
        timeout_ms: int | None = None,
    ) -> ExecutionReceipt[Any]:
        """Execute a flat-catalog operation via POST /v1/execute and return its validated ExecutionReceipt."""
        body = _serialize_execute_body(operation, input, selector, pagination)
        headers: dict[str, str] = {}
        resolved_key = _resolve_idempotency_key(idempotency, idempotency_key)
        # Attach Idempotency-Key unless explicitly disabled for this invocation.
        if resolved_key is not None:
            headers["Idempotency-Key"] = resolved_key
        prefer = _build_prefer_header(async_mode, wait_seconds)
        # Forward RFC 7240 Prefer wait/async directives only when requested.
        if prefer is not None:
            headers["Prefer"] = prefer
        status, payload = self._send("POST", "/v1/execute", body, headers, timeout_ms)
        return _parse_execution_receipt(payload, status)

    def catalog(self, *, timeout_ms: int | None = None) -> CatalogResponse:
        """Fetch the token-filtered flat-catalog operations and webhook events from GET /v1/catalog."""
        status, payload = self._send("GET", "/v1/catalog", None, None, timeout_ms)
        return _parse_catalog_response(payload, status)

    def stream_events(
        self,
        *,
        events: Sequence[str] | None = None,
        last_event_id: str | None = None,
        consumer: str | None = None,
        ack_wait_ms: int | None = None,
        deliver: StreamDeliverPolicy | None = None,
        auth: FusedAuthProvider | None = None,
        timeout_ms: int | None = None,
    ) -> Iterator[StreamEvent]:
        """Subscribe to verified provider webhook events over GET /v1/events/stream."""
        path = _build_event_stream_path(
            events,
            consumer=consumer,
            ack_wait_ms=ack_wait_ms,
            deliver=deliver,
            has_last_event_id=last_event_id is not None,
        )
        headers: dict[str, str] = {}
        # Forward optional SSE Last-Event-ID resumption cursor after printable-ASCII validation.
        if last_event_id is not None:
            headers["Last-Event-ID"] = _validate_header_token(
                last_event_id, MAX_IDEMPOTENCY_KEY_LENGTH, "last_event_id"
            )
        return self._open_stream(path, headers, auth, timeout_ms)

    def ack_event(self, ack_token: str, *, timeout_ms: int | None = None) -> None:
        """Explicitly acknowledge a durable webhook event delivery via POST /v1/events/ack."""
        body = _serialize_event_ack_body(ack_token)
        status, payload = self._send("POST", "/v1/events/ack", body, None, timeout_ms)
        _assert_event_ack_status(payload, status, "acked")

    def nack_event(
        self,
        ack_token: str,
        *,
        delay_ms: int | None = None,
        timeout_ms: int | None = None,
    ) -> None:
        """Negatively acknowledge a durable webhook event delivery via POST /v1/events/nack."""
        body = _serialize_event_ack_body(ack_token, delay_ms=delay_ms)
        status, payload = self._send("POST", "/v1/events/nack", body, None, timeout_ms)
        _assert_event_ack_status(payload, status, "nacked")


class AsyncFusedExecutionsClient:
    """Asynchronous execution inspection and rerun client using the parent async transport closure."""

    __slots__ = ("_send",)

    def __init__(
        self,
        send_fn: Callable[[str, str, bytes | None, Mapping[str, str] | None, int | None], Awaitable[tuple[int, dict[str, Any]]]],
    ) -> None:
        """Bind the async executions sub-client to the parent client's private async sender."""
        self._send = send_fn

    def __repr__(self) -> str:
        """Return a safe representation without exposing transport internals."""
        return "AsyncFusedExecutionsClient()"

    async def get(
        self,
        execution_id: str,
        *,
        read_handle: str | None = None,
        timeout_ms: int | None = None,
    ) -> ExecutionReceipt[Any]:
        """Asynchronously fetch an execution receipt by ID."""
        valid_id = _validate_execution_id(execution_id)
        headers: dict[str, str] = {}
        # Forward optional read handles only after printable-ASCII header validation.
        if read_handle is not None:
            headers["X-Execution-Read-Handle"] = _validate_header_token(
                read_handle, MAX_IDEMPOTENCY_KEY_LENGTH, "read_handle"
            )
        encoded_id = urllib.parse.quote(valid_id, safe="-_.~")
        status, payload = await self._send("GET", f"/v1/executions/{encoded_id}", None, headers, timeout_ms)
        return _parse_execution_receipt(payload, status)

    async def rerun(
        self,
        execution_id: str,
        *,
        idempotency: bool = True,
        idempotency_key: str | None = None,
        read_handle: str | None = None,
        wait_seconds: int | None = None,
        async_mode: bool = False,
        timeout_ms: int | None = None,
    ) -> ExecutionReceipt[Any]:
        """Asynchronously re-run an existing durable execution by ID."""
        valid_id = _validate_execution_id(execution_id)
        headers: dict[str, str] = {}
        # Forward optional read handles only after printable-ASCII header validation.
        if read_handle is not None:
            headers["X-Execution-Read-Handle"] = _validate_header_token(
                read_handle, MAX_IDEMPOTENCY_KEY_LENGTH, "read_handle"
            )
        resolved_key = _resolve_idempotency_key(idempotency, idempotency_key)
        # Attach Idempotency-Key unless explicitly disabled by the caller.
        if resolved_key is not None:
            headers["Idempotency-Key"] = resolved_key
        prefer = _build_prefer_header(async_mode, wait_seconds)
        # Attach RFC 7240 Prefer header only when async or wait controls are requested.
        if prefer is not None:
            headers["Prefer"] = prefer
        encoded_id = urllib.parse.quote(valid_id, safe="-_.~")
        status, payload = await self._send("POST", f"/v1/executions/{encoded_id}/rerun", b"{}", headers, timeout_ms)
        return _parse_execution_receipt(payload, status)


class AsyncFusedTokensClient:
    """Asynchronous token delegation client using the parent async transport closure."""

    __slots__ = ("_send",)

    def __init__(
        self,
        send_fn: Callable[[str, str, bytes | None, Mapping[str, str] | None, int | None], Awaitable[tuple[int, dict[str, Any]]]],
    ) -> None:
        """Bind the async tokens sub-client to the parent client's private async sender."""
        self._send = send_fn

    def __repr__(self) -> str:
        """Return a safe representation without exposing transport internals."""
        return "AsyncFusedTokensClient()"

    async def create_substitute(
        self,
        request: CreateSubstituteTokenRequest | Mapping[str, Any],
        *,
        timeout_ms: int | None = None,
    ) -> CreateSubstituteTokenResponse:
        """Asynchronously mint a depth-1 narrowed substitute token."""
        body = _serialize_substitute_request(request)
        status, payload = await self._send("POST", "/v1/tokens/substitute", body, None, timeout_ms)
        return _parse_substitute_token_response(payload, status)


class AsyncFusedConnectClient:
    """Asynchronous runtime end-user OAuth connect session and status client."""

    __slots__ = ("_send",)

    def __init__(
        self,
        send_fn: Callable[[str, str, bytes | None, Mapping[str, str] | None, int | None], Awaitable[tuple[int, dict[str, Any]]]],
    ) -> None:
        """Bind the async connect sub-client to the parent client's private async sender."""
        self._send = send_fn

    def __repr__(self) -> str:
        """Return a safe representation without exposing transport internals."""
        return "AsyncFusedConnectClient()"

    async def start(
        self,
        request: ConnectStartRequest | Mapping[str, Any],
        *,
        timeout_ms: int | None = None,
    ) -> ConnectStartResponse:
        """Asynchronously start an end-user OAuth connect session via POST /v1/connect/sessions."""
        body = _serialize_connect_start_request(request)
        status, payload = await self._send("POST", "/v1/connect/sessions", body, None, timeout_ms)
        return _parse_connect_start_response(payload, status)

    async def status(
        self,
        request: ConnectStatusRequest | Mapping[str, Any],
        *,
        timeout_ms: int | None = None,
    ) -> ConnectStatusResponse:
        """Asynchronously check end-user OAuth connection readiness via GET /v1/connect/status."""
        path = _build_connect_status_path(request)
        status, payload = await self._send("GET", path, None, None, timeout_ms)
        return _parse_connect_status_response(payload, status)


class AsyncFusedClient:
    """Zero-dependency asynchronous HTTP client with asyncio.Lock OIDC singleflight and 1x 401 recovery."""

    __slots__ = ("_pool", "_send", "_open_stream", "executions", "tokens", "auth", "connect")

    def __init__(
        self,
        engine_url: str,
        token: str | None = None,
        *,
        auth: FusedAuthProvider | None = None,
        timeout_ms: int | None = None,
        max_response_bytes: int | None = None,
        max_idle_connections: int | None = None,
    ) -> None:
        """Initialize a validated async Fused client without exposing bearer credentials on the instance."""
        origin = validate_engine_origin(engine_url)
        _validate_client_auth_exclusivity(token, auth)
        valid_timeout_ms = _validate_timeout_ms(timeout_ms, DEFAULT_TIMEOUT_MS)
        valid_max_bytes = _validate_max_response_bytes(max_response_bytes)
        valid_max_idle = _validate_max_idle_connections(max_idle_connections)

        opener = _build_http_opener()
        pool = _KeepAliveConnectionPool(origin, max_idle=valid_max_idle)
        self._pool = pool
        exchange_sender = _create_exchange_sender(opener, origin, valid_timeout_ms, valid_max_bytes, pool=pool)

        valid_token: str | None = None
        bound_auth: _AsyncBoundAuthSession | None = None
        # Validate static token or bind dynamic async auth provider upfront so misconfigurations fail fast.
        if token is not None:
            valid_token = _validate_token(token)
        else:
            bound_auth = auth._bind_async(origin, exchange_sender)  # type: ignore[union-attr]

        self._send = _create_async_transport_sender(
            opener=opener,
            origin=origin,
            token=valid_token,
            auth_session=bound_auth,
            default_timeout_ms=valid_timeout_ms,
            max_response_bytes=valid_max_bytes,
            pool=pool,
        )

        async def open_stream_async(
            path: str,
            headers: Mapping[str, str],
            override_auth: FusedAuthProvider | None,
            stream_timeout_ms: int | None,
        ) -> AsyncIterator[StreamEvent]:
            """Connect GET /v1/events/stream asynchronously with 1x 401 recovery and yield bounded SSE frames."""
            effective_timeout = _validate_timeout_ms(stream_timeout_ms, valid_timeout_ms)
            active_auth = bound_auth
            active_token = valid_token
            # Bind an optional per-stream auth override (reusing client session if identical provider passed).
            if override_auth is not None:
                if not isinstance(override_auth, FusedAuthProvider):
                    raise ValueError("A valid Fused auth provider is required")
                active_auth = (
                    bound_auth
                    if (override_auth is auth and bound_auth is not None)
                    else override_auth._bind_async(origin, exchange_sender)
                )
                active_token = None

            max_attempts = 2 if active_auth is not None else 1
            response: Any = None
            for attempt in range(max_attempts):
                bearer = await active_auth.get_token() if active_auth is not None else active_token
                try:
                    response = await asyncio.to_thread(
                        _open_single_sse_response,
                        opener,
                        origin,
                        path,
                        bearer,  # type: ignore[arg-type]
                        headers,
                        effective_timeout,
                        valid_max_bytes,
                    )
                    break
                except FusedRuntimeError as err:
                    # Bounded 1x 401 recovery on initial SSE connect for dynamic auth providers.
                    if active_auth is not None and attempt == 0 and err.status == 401 and bearer is not None:
                        await active_auth.invalidate(bearer)
                        continue
                    raise

            async def _iterate_async() -> AsyncIterator[StreamEvent]:
                """Yield SSE frames off the event loop and close the response stream cleanly on exit."""
                try:
                    while True:
                        ev = await asyncio.to_thread(_read_next_sse_event, response, valid_max_bytes)
                        if ev is None:
                            break
                        yield ev
                finally:
                    try:
                        await asyncio.to_thread(response.close)
                    except Exception:
                        pass

            return _iterate_async()

        self._open_stream = open_stream_async
        self.executions = AsyncFusedExecutionsClient(self._send)
        self.tokens = AsyncFusedTokensClient(self._send)
        self.auth = AsyncFusedAuthClient(bound_auth)
        self.connect = AsyncFusedConnectClient(self._send)

    def __repr__(self) -> str:
        """Return a safe representation that never reveals bearer token credentials."""
        return "AsyncFusedClient()"

    async def aclose(self) -> None:
        """Close all pooled idle HTTP keep-alive connections held by this async client."""
        await asyncio.to_thread(self._pool.close)

    async def __aenter__(self) -> AsyncFusedClient:
        """Support async context-manager usage cleanly."""
        return self

    async def __aexit__(self, exc_type: Any, exc: Any, tb: Any) -> None:
        """Release pooled keep-alive sockets on async context exit without suppressing exceptions."""
        await self.aclose()
        return None

    async def call(
        self,
        operation: str,
        input: Any = None,
        *,
        idempotency: bool = True,
        idempotency_key: str | None = None,
        selector: RuntimeSelector | Mapping[str, Any] | None = None,
        pagination: RuntimePaginationOptions | Mapping[str, Any] | None = None,
        wait_seconds: int | None = None,
        async_mode: bool = False,
        timeout_ms: int | None = None,
    ) -> ExecutionReceipt[Any]:
        """Asynchronously execute a flat-catalog operation via POST /v1/execute and return its ExecutionReceipt."""
        body = _serialize_execute_body(operation, input, selector, pagination)
        headers: dict[str, str] = {}
        resolved_key = _resolve_idempotency_key(idempotency, idempotency_key)
        # Attach Idempotency-Key unless explicitly disabled for this invocation.
        if resolved_key is not None:
            headers["Idempotency-Key"] = resolved_key
        prefer = _build_prefer_header(async_mode, wait_seconds)
        # Forward RFC 7240 Prefer wait/async directives only when requested.
        if prefer is not None:
            headers["Prefer"] = prefer
        status, payload = await self._send("POST", "/v1/execute", body, headers, timeout_ms)
        return _parse_execution_receipt(payload, status)

    async def catalog(self, *, timeout_ms: int | None = None) -> CatalogResponse:
        """Asynchronously fetch the token-filtered catalog from GET /v1/catalog."""
        status, payload = await self._send("GET", "/v1/catalog", None, None, timeout_ms)
        return _parse_catalog_response(payload, status)

    async def stream_events(
        self,
        *,
        events: Sequence[str] | None = None,
        last_event_id: str | None = None,
        consumer: str | None = None,
        ack_wait_ms: int | None = None,
        deliver: StreamDeliverPolicy | None = None,
        auth: FusedAuthProvider | None = None,
        timeout_ms: int | None = None,
    ) -> AsyncIterator[StreamEvent]:
        """Asynchronously subscribe to verified provider webhook events over GET /v1/events/stream."""
        path = _build_event_stream_path(
            events,
            consumer=consumer,
            ack_wait_ms=ack_wait_ms,
            deliver=deliver,
            has_last_event_id=last_event_id is not None,
        )
        headers: dict[str, str] = {}
        # Forward optional SSE Last-Event-ID resumption cursor after printable-ASCII validation.
        if last_event_id is not None:
            headers["Last-Event-ID"] = _validate_header_token(
                last_event_id, MAX_IDEMPOTENCY_KEY_LENGTH, "last_event_id"
            )
        stream = await self._open_stream(path, headers, auth, timeout_ms)
        async for ev in stream:
            yield ev

    async def ack_event(self, ack_token: str, *, timeout_ms: int | None = None) -> None:
        """Asynchronously acknowledge a durable webhook event delivery via POST /v1/events/ack."""
        body = _serialize_event_ack_body(ack_token)
        status, payload = await self._send("POST", "/v1/events/ack", body, None, timeout_ms)
        _assert_event_ack_status(payload, status, "acked")

    async def nack_event(
        self,
        ack_token: str,
        *,
        delay_ms: int | None = None,
        timeout_ms: int | None = None,
    ) -> None:
        """Asynchronously negatively acknowledge a durable webhook event delivery via POST /v1/events/nack."""
        body = _serialize_event_ack_body(ack_token, delay_ms=delay_ms)
        status, payload = await self._send("POST", "/v1/events/nack", body, None, timeout_ms)
        _assert_event_ack_status(payload, status, "nacked")


def create_fused(
    engine_url: str,
    token: str | None = None,
    *,
    auth: FusedAuthProvider | None = None,
    timeout_ms: int | None = None,
    max_response_bytes: int | None = None,
    max_idle_connections: int | None = None,
) -> FusedClient:
    """Create a zero-dependency synchronous Fused Engine HTTP runtime client."""
    return FusedClient(
        engine_url=engine_url,
        token=token,
        auth=auth,
        timeout_ms=timeout_ms,
        max_response_bytes=max_response_bytes,
        max_idle_connections=max_idle_connections,
    )


def create_async_fused(
    engine_url: str,
    token: str | None = None,
    *,
    auth: FusedAuthProvider | None = None,
    timeout_ms: int | None = None,
    max_response_bytes: int | None = None,
    max_idle_connections: int | None = None,
) -> AsyncFusedClient:
    """Create a zero-dependency asynchronous Fused Engine HTTP runtime client."""
    return AsyncFusedClient(
        engine_url=engine_url,
        token=token,
        auth=auth,
        timeout_ms=timeout_ms,
        max_response_bytes=max_response_bytes,
        max_idle_connections=max_idle_connections,
    )
