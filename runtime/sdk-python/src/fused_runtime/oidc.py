"""Zero-dependency OIDC auto-minting authentication providers and workload adapters for Fused."""

from __future__ import annotations

import asyncio
from datetime import datetime, timezone
import inspect
import ipaddress
import json
import math
import os
from pathlib import Path
import re
import socket
import subprocess
import threading
import time
from typing import Any, Awaitable, Callable, Mapping, Sequence
import urllib.error
import urllib.parse
import urllib.request

from .types import (
    FusedRuntimeError,
    MintTokenRequest,
    MintedToken,
    OidcNarrowOptions,
    RuntimeTransport,
    SubstituteTokenBinding,
)

# Bounded validation and transport ceilings matching the Fused OIDC exchange contract.
DEFAULT_K8S_TOKEN_PATH = "/var/run/secrets/tokens/fused-oidc"
FALLBACK_K8S_TOKEN_PATH = "/var/run/secrets/kubernetes.io/serviceaccount/token"
GCP_METADATA_IDENTITY_URL = (
    "http://169.254.169.254/computeMetadata/v1/instance/service-accounts/default/identity"
)

MAX_ASSERTION_BYTES = 8192
MAX_TOKEN_FILE_READ_BYTES = MAX_ASSERTION_BYTES + 64
MAX_ADAPTER_RESPONSE_BYTES = 32 * 1024
DEFAULT_ADAPTER_TIMEOUT_SEC = 10.0
AUTO_DETECT_GCP_TIMEOUT_SEC = 0.25
MAX_GRANT_LENGTH = 256
MAX_AUDIENCE_LENGTH = 512
MAX_REFRESH_LEAD_SEC = 60.0
MAX_HARD_FLOOR_SEC = 10.0
MAX_NAME_LENGTH = 256
MAX_OPERATION_LENGTH = 512
MAX_SELECTOR_LENGTH = 512
MAX_GRANT_ENTRIES = 1000
MAX_BINDINGS = 256
MAX_INT32 = 2_147_483_647
_READ_CHUNK_BYTES = 8192

_HEADER_TOKEN_FORBIDDEN = re.compile(r"[^\x21-\x7e]")
_FORBID_WHITESPACE = re.compile(r"[\x00-\x20\x7f]")
_FORBID_CONTROL = re.compile(r"[\x00-\x1f\x7f]")
_CONTENT_LENGTH_PATTERN = re.compile(r"\A\d+\Z", re.ASCII)
_IPV4_LOOPBACK_PATTERN = re.compile(r"\A127\.(\d{1,3})\.(\d{1,3})\.(\d{1,3})\Z", re.ASCII)
_ALLOWED_TRANSPORTS: frozenset[str] = frozenset(("runtime", "mcp", "webhooks"))
_BINDING_ALLOWED_KEYS: frozenset[str] = frozenset(("service", "auth_name", "end_user_ref", "resource_id"))
_NARROW_ALLOWED_KEYS: frozenset[str] = frozenset(
    (
        "name",
        "allow",
        "version_pins",
        "events",
        "transports",
        "bindings",
        "expires_in",
        "rate_limit_rpm",
        "concurrency_limit",
    )
)
_MINT_ALLOWED_KEYS: frozenset[str] = _NARROW_ALLOWED_KEYS | frozenset(("grant", "actor_token"))


# Indirection to monotonic clock keeps expiry tracking skew-proof while allowing deterministic unit tests.
_monotonic_now = time.monotonic


class _AdapterNoRedirectHandler(urllib.request.HTTPRedirectHandler):
    """Fail-closed redirect blocker protecting OIDC adapter tokens from redirect forwarding."""

    def _reject(self, req: Any, fp: Any, code: int, msg: str, headers: Any) -> Any:
        """Close the redirect response and raise a sanitized RuntimeError."""
        # Always close the socket before failing closed on any HTTP 3xx redirect.
        if fp is not None:
            try:
                fp.close()
            except Exception:
                pass
        raise FusedRuntimeError("RUNTIME_REDIRECT_REJECTED", code, False)

    def redirect_request(self, req: Any, fp: Any, code: int, msg: str, headers: Any, newurl: str) -> Any:
        """Unconditionally refuse to follow redirects on OIDC metadata/token endpoints."""
        return self._reject(req, fp, code, msg, headers)

    http_error_301 = _reject
    http_error_302 = _reject
    http_error_303 = _reject
    http_error_307 = _reject
    http_error_308 = _reject


def _build_adapter_opener(*, bypass_proxy: bool = False) -> urllib.request.OpenerDirector:
    """Build an isolated HTTP(S)-only urllib opener that fails closed on all redirects."""
    opener = urllib.request.OpenerDirector()
    # Bypass ambient HTTP_PROXY/HTTPS_PROXY when targeting link-local IMDS endpoints such as 169.254.169.254.
    proxy_handler = urllib.request.ProxyHandler({}) if bypass_proxy else urllib.request.ProxyHandler()
    # Register strictly HTTP(S) handlers plus fail-closed redirect blocking (no file/ftp handlers).
    for handler in (
        proxy_handler,
        urllib.request.HTTPHandler(),
        urllib.request.HTTPSHandler(),
        urllib.request.HTTPDefaultErrorHandler(),
        _AdapterNoRedirectHandler(),
        urllib.request.HTTPErrorProcessor(),
    ):
        opener.add_handler(handler)
    return opener


def _is_strict_int(value: Any) -> bool:
    """Return True strictly for Python ints while excluding bool subclasses."""
    # Reject booleans masquerading as 0 or 1 in numeric TTL/quota checks.
    return isinstance(value, int) and not isinstance(value, bool)


def _validate_printable_ascii_token(value: Any, label: str) -> str:
    """Validate that a JWT assertion or bearer token is bounded printable ASCII (<= 8192 bytes)."""
    # Reject missing, non-string, whitespace/control/non-ASCII, or oversized tokens without echoing them.
    if (
        not isinstance(value, str)
        or not value
        or _HEADER_TOKEN_FORBIDDEN.search(value) is not None
        or len(value.encode("utf-8")) > MAX_ASSERTION_BYTES
    ):
        raise ValueError(f"Invalid Fused {label}")
    return value


def _validate_bounded_str(value: Any, max_length: int, label: str, forbid_whitespace: bool) -> str:
    """Validate a bounded non-empty identifier string rejecting control chars and optional whitespace."""
    # Require a non-empty string within the declared maximum length.
    if not isinstance(value, str) or not value or len(value) > max_length:
        raise ValueError(f"Invalid Fused {label}")
    forbidden = _FORBID_WHITESPACE if forbid_whitespace else _FORBID_CONTROL
    # Reject control characters (and spaces for strict identifiers) across wire or subprocess boundaries.
    if forbidden.search(value) is not None:
        raise ValueError(f"Invalid Fused {label}")
    # Reject whitespace-only labels even when inner spaces are permitted.
    if not forbid_whitespace and not value.strip():
        raise ValueError(f"Invalid Fused {label}")
    return value


def _validate_cli_arg_id(value: Any, max_length: int, label: str) -> str:
    """Validate a CLI argument identifier so flag injection via leading hyphens is impossible."""
    valid = _validate_bounded_str(value, max_length, label, True)
    # Reject leading hyphens so untrusted identifiers can never be parsed as CLI flags.
    if valid.startswith("-"):
        raise ValueError(f"Invalid Fused {label}")
    return valid


def _validate_positive_int32(value: Any, label: str) -> int:
    """Validate a positive 32-bit integer control such as expires_in, rate_limit_rpm, or concurrency_limit."""
    # Reject booleans, floats, zero, negative, or out-of-range values locally.
    if not _is_strict_int(value) or value < 1 or value > MAX_INT32:
        raise ValueError(f"Invalid Fused {label}")
    return value


def _validate_token_file_path(path: Any, label: str) -> str:
    """Validate a local projected OIDC token path before opening it."""
    # Accept pathlib.Path or str while rejecting empty paths and NUL bytes.
    if isinstance(path, os.PathLike):
        raw = os.fspath(path)
    else:
        raw = path
    # Fail closed on non-string, blank, or NUL-containing paths before touching the filesystem.
    if not isinstance(raw, str) or not raw or not raw.strip() or "\x00" in raw:
        raise ValueError(f"Invalid Fused {label}")
    return raw


def _is_loopback_origin(origin: str) -> bool:
    """Check whether a normalized Engine origin targets loopback (127.x.x.x, ::1, or localhost)."""
    try:
        parsed = urllib.parse.urlsplit(origin)
    except ValueError:
        return False
    host = (parsed.hostname or "").lower()
    # Explicitly permit localhost and canonical IPv6 loopback ::1 for local CLI dev auth gating.
    if host in ("localhost", "::1"):
        return True
    # Verify IPv6 literals strictly (excluding IPv4-mapped forms).
    if ":" in host:
        try:
            addr = ipaddress.IPv6Address(host)
            return addr.ipv4_mapped is None and addr == ipaddress.IPv6Address("::1")
        except ValueError:
            return False
    match = _IPV4_LOOPBACK_PATTERN.fullmatch(host)
    # Reject non-127.x.x.x addresses or external hostnames.
    if match is None:
        return False
    for index in range(1, 4):
        octet_str = match.group(index)
        # Reject ambiguous leading zeros in dotted-decimal octets.
        if len(octet_str) > 1 and octet_str.startswith("0"):
            return False
        octet = int(octet_str)
        # Confirm every IPv4 octet stays inside 0..255.
        if octet < 0 or octet > 255:
            return False
    return True


def _is_cli_dev_auth_allowed(origin: str) -> bool:
    """Permit cli_dev_auth strictly when FUSED_ALLOW_CLI_DEV_AUTH=1 or origin is loopback."""
    # Block accidental production CLI execution unless explicitly opted in or targeting loopback.
    return os.environ.get("FUSED_ALLOW_CLI_DEV_AUTH") == "1" or _is_loopback_origin(origin)


def _read_bounded_adapter_text(response: Any, max_bytes: int) -> str:
    """Read and strictly UTF-8 decode an OIDC adapter HTTP response within max_bytes."""
    headers = getattr(response, "headers", None)
    cl_header = headers.get("Content-Length") if headers is not None else None
    # Fail fast before reading any bytes when Content-Length already exceeds max_bytes.
    if isinstance(cl_header, str) and _CONTENT_LENGTH_PATTERN.fullmatch(cl_header.strip()) is not None:
        if int(cl_header.strip()) > max_bytes:
            raise ValueError("OIDC assertion response exceeded maximum size")

    chunks: list[bytes] = []
    total = 0
    while True:
        to_read = min(_READ_CHUNK_BYTES, max_bytes - total + 1)
        chunk = response.read(to_read)
        # Exit cleanly when the server closes the response stream.
        if not chunk:
            break
        total += len(chunk)
        # Abort reading immediately if aggregate bytes exceed the 32 KiB adapter cap.
        if total > max_bytes:
            raise ValueError("OIDC assertion response exceeded maximum size")
        chunks.append(chunk)
    try:
        return b"".join(chunks).decode("utf-8", errors="strict")
    except UnicodeDecodeError:
        raise ValueError("OIDC assertion response contained invalid UTF-8") from None


def _read_token_file_fresh(path: str) -> str:
    """Read a projected JWT file fresh up to MAX_TOKEN_FILE_READ_BYTES without caching bytes."""
    with open(path, "rb") as handle:
        raw = handle.read(MAX_TOKEN_FILE_READ_BYTES)
    try:
        text = raw.decode("utf-8", errors="strict")
    except UnicodeDecodeError:
        raise ValueError("Invalid Fused OIDC assertion") from None
    # Strip only surrounding CR/LF emitted by projected token writers while preserving inner-space rejection.
    trimmed = text.strip("\r\n")
    return _validate_printable_ascii_token(trimmed, "OIDC assertion")


def _serialize_exchange_binding(binding: Any) -> dict[str, str]:
    """Validate and encode a single OIDC exchange connection binding into snake_case wire JSON."""
    raw_fields: dict[str, Any]
    # Support both typed SubstituteTokenBinding dataclasses and plain snake_case mappings.
    if isinstance(binding, SubstituteTokenBinding):
        raw_fields = {
            "service": binding.service,
            "auth_name": binding.auth_name,
            "end_user_ref": binding.end_user_ref,
            "resource_id": binding.resource_id,
        }
    # Accept plain mappings only when all keys belong to the allowlisted binding schema.
    elif isinstance(binding, Mapping):
        # Reject unexpected keys so typos never silently drop binding constraints.
        for key in binding.keys():
            if not isinstance(key, str) or key not in _BINDING_ALLOWED_KEYS:
                raise ValueError("Invalid Fused exchange binding")
        raw_fields = dict(binding)
    else:
        raise ValueError("Invalid Fused exchange binding")

    wire: dict[str, str] = {
        "service": _validate_bounded_str(raw_fields.get("service"), MAX_OPERATION_LENGTH, "binding service", True)
    }
    has_target = False
    for key, label in (
        ("auth_name", "binding auth_name"),
        ("end_user_ref", "binding end_user_ref"),
        ("resource_id", "binding resource_id"),
    ):
        val = raw_fields.get(key)
        # Attach each explicitly provided narrowing target field.
        if val is not None:
            wire[key] = _validate_bounded_str(val, MAX_SELECTOR_LENGTH, label, False)
            has_target = True
    # Fail closed if no auth_name, end_user_ref, or resource_id narrows the binding.
    if not has_target:
        raise ValueError("Invalid Fused exchange binding")
    return wire


def _serialize_narrow_fields(narrow: OidcNarrowOptions | Mapping[str, Any] | None) -> dict[str, Any]:
    """Validate and convert optional OIDC narrowing controls into snake_case wire fields."""
    # Omit all narrowing keys when unspecified so Engine mints the full approved Grant scope.
    if narrow is None:
        return {}
    raw: dict[str, Any]
    # Extract typed OidcNarrowOptions fields when a dataclass instance is passed.
    if isinstance(narrow, OidcNarrowOptions):
        raw = {
            "name": narrow.name,
            "allow": narrow.allow,
            "version_pins": narrow.version_pins,
            "events": narrow.events,
            "transports": narrow.transports,
            "bindings": narrow.bindings,
            "expires_in": narrow.expires_in,
            "rate_limit_rpm": narrow.rate_limit_rpm,
            "concurrency_limit": narrow.concurrency_limit,
        }
    # Validate dictionary inputs strictly against the known narrowing key allowlist.
    elif isinstance(narrow, Mapping):
        # Reject unknown narrowing keys so typos never silently weaken security boundaries.
        for key in narrow.keys():
            if not isinstance(key, str) or key not in _NARROW_ALLOWED_KEYS:
                raise ValueError("Invalid Fused narrow options")
        raw = dict(narrow)
    else:
        raise ValueError("Invalid Fused narrow options")

    wire: dict[str, Any] = {}
    # Validate optional human-readable minted token name when present.
    if raw.get("name") is not None:
        wire["name"] = _validate_bounded_str(raw["name"], MAX_NAME_LENGTH, "token name", False)
    allow = raw.get("allow")
    # Preserve explicit allow lists while validating every operation identifier.
    if allow is not None:
        if isinstance(allow, (str, bytes, bytearray)) or not isinstance(allow, Sequence) or len(allow) > MAX_GRANT_ENTRIES:
            raise ValueError("Invalid Fused allow operation")
        wire["allow"] = [_validate_bounded_str(op, MAX_OPERATION_LENGTH, "allow operation", True) for op in allow]
    version_pins = raw.get("version_pins")
    # Validate optional per-target version pins mapping.
    if version_pins is not None:
        if not isinstance(version_pins, Mapping) or len(version_pins) > MAX_BINDINGS:
            raise ValueError("Invalid Fused version_pins")
        wire["version_pins"] = {
            _validate_bounded_str(t, MAX_OPERATION_LENGTH, "version_pins target", True): _validate_bounded_str(
                v, MAX_OPERATION_LENGTH, "version_pins version", True
            )
            for t, v in version_pins.items()
        }
    events = raw.get("events")
    # Preserve explicit empty `events: []` opt-out while validating every event identifier.
    if events is not None:
        if isinstance(events, (str, bytes, bytearray)) or not isinstance(events, Sequence) or len(events) > MAX_GRANT_ENTRIES:
            raise ValueError("Invalid Fused event grant")
        wire["events"] = [_validate_bounded_str(ev, MAX_OPERATION_LENGTH, "event grant", True) for ev in events]
    transports = raw.get("transports")
    # Validate requested runtime transport planes against Fused's closed set.
    if transports is not None:
        if isinstance(transports, (str, bytes, bytearray)) or not isinstance(transports, Sequence) or len(transports) == 0:
            raise ValueError("Invalid Fused transports")
        validated_transports: list[RuntimeTransport] = []
        for item in transports:
            # Reject unrecognized transport names before contacting Engine.
            if not isinstance(item, str) or item not in _ALLOWED_TRANSPORTS:
                raise ValueError("Invalid Fused transport")
            validated_transports.append(item)  # type: ignore[arg-type]
        wire["transports"] = validated_transports
    bindings = raw.get("bindings")
    # Validate optional connection bindings list.
    if bindings is not None:
        if isinstance(bindings, (str, bytes, bytearray)) or not isinstance(bindings, Sequence) or len(bindings) > MAX_BINDINGS:
            raise ValueError("Invalid Fused exchange bindings")
        wire["bindings"] = [_serialize_exchange_binding(b) for b in bindings]
    # Validate optional positive int32 TTL override when specified.
    if raw.get("expires_in") is not None:
        wire["expires_in"] = _validate_positive_int32(raw["expires_in"], "expires_in")
    # Validate optional positive int32 RPM ceiling when specified.
    if raw.get("rate_limit_rpm") is not None:
        wire["rate_limit_rpm"] = _validate_positive_int32(raw["rate_limit_rpm"], "rate_limit_rpm")
    # Validate optional positive int32 concurrency ceiling when specified.
    if raw.get("concurrency_limit") is not None:
        wire["concurrency_limit"] = _validate_positive_int32(raw["concurrency_limit"], "concurrency_limit")
    return wire


def _validate_actor_token_source(actor_token: Any) -> None:
    """Validate an optional static or callable actor_token upfront without echoing secret bytes."""
    # Omitted actor_token is valid for service-to-service Grants.
    if actor_token is None:
        return
    # Static strings must pass printable-ASCII and 8192-byte bounds immediately.
    if isinstance(actor_token, str):
        _validate_printable_ascii_token(actor_token, "actor_token")
        return
    # Dynamic actor_token suppliers must be callable.
    if not callable(actor_token):
        raise ValueError("Invalid Fused actor_token")


def _resolve_actor_token_sync(actor_token: Any) -> str | None:
    """Resolve an optional actor_token synchronously for a single exchange attempt."""
    # Omit actor_token when not configured.
    if actor_token is None:
        return None
    raw = actor_token() if callable(actor_token) else actor_token
    # Reject async coroutines passed into the synchronous FusedClient clearly.
    if inspect.isawaitable(raw):
        close_coro = getattr(raw, "close", None)
        # Close unawaited coroutine objects so Python does not emit RuntimeWarning on GC.
        if callable(close_coro):
            close_coro()
        raise FusedRuntimeError("OIDC_ACTOR_TOKEN_INVALID", 0, False)
    return _validate_printable_ascii_token(raw, "actor_token")


async def _resolve_actor_token_async(actor_token: Any) -> str | None:
    """Resolve an optional static, sync callable, or async callable actor_token cleanly."""
    # Omit actor_token when not configured.
    if actor_token is None:
        return None
    # Invoke callable actor_token suppliers fresh on every exchange attempt.
    if callable(actor_token):
        # Await coroutine functions natively on the event loop; also handle sync wrappers returning awaitables.
        if inspect.iscoroutinefunction(actor_token):
            raw = await actor_token()
        else:
            raw = actor_token()
            # Await returned Future/coroutine objects when a sync wrapper returns an awaitable.
            if inspect.isawaitable(raw):
                raw = await raw
    else:
        raw = actor_token
    return _validate_printable_ascii_token(raw, "actor_token")


def _parse_minted_token_payload(
    payload: Mapping[str, Any],
    status: int,
    *,
    allow_legacy_token_key: bool = False,
) -> MintedToken:
    """Parse and validate a POST /v1/tokens/exchange or fused-cli grant mint JSON envelope."""
    raw_token = payload.get("access_token")
    # Permit `token` fallback only when parsing local `fused-cli grant mint <grant> --json` responses.
    if raw_token is None and allow_legacy_token_key:
        raw_token = payload.get("token")
    try:
        access_token = _validate_printable_ascii_token(raw_token, "access_token")
    except ValueError:
        raise FusedRuntimeError("RUNTIME_RESPONSE_INVALID", status, False) from None

    raw_token_type = payload.get("token_type", "Bearer")
    # Enforce Bearer token semantics per RFC 8693 / RFC 6750.
    if not isinstance(raw_token_type, str) or raw_token_type.lower() != "bearer":
        raise FusedRuntimeError("RUNTIME_RESPONSE_INVALID", status, False)

    raw_expires_at = payload.get("expires_at")
    expires_at = raw_expires_at if isinstance(raw_expires_at, str) else None
    raw_expires_in = payload.get("expires_in")
    expires_in: int | None = None
    # Prefer explicit positive numeric expires_in seconds from Engine's exchange envelope.
    if (
        isinstance(raw_expires_in, (int, float))
        and not isinstance(raw_expires_in, bool)
        and math.isfinite(raw_expires_in)
        and raw_expires_in > 0
    ):
        floored = int(math.floor(raw_expires_in))
        # Reject sub-second TTLs that floor to zero.
        if floored >= 1:
            expires_in = floored
    # Fall back to deriving remaining seconds from expires_at when expires_in is absent.
    elif expires_at is not None:
        try:
            normalized = expires_at[:-1] + "+00:00" if expires_at.endswith("Z") else expires_at
            parsed_dt = datetime.fromisoformat(normalized)
            # Interpret timezone-naive ISO timestamps defensively as UTC.
            if parsed_dt.tzinfo is None:
                parsed_dt = parsed_dt.replace(tzinfo=timezone.utc)
            derived = int(math.floor((parsed_dt - datetime.now(timezone.utc)).total_seconds()))
            # Accept only future expiry timestamps yielding at least 1 second of TTL.
            if derived >= 1:
                expires_in = derived
        except ValueError:
            expires_in = None

    # Fail closed if neither a positive expires_in nor a future expires_at is present.
    if expires_in is None:
        raise FusedRuntimeError("RUNTIME_RESPONSE_INVALID", status, False)

    grant_rev_raw = payload.get("grant_rev")
    grant_rev = grant_rev_raw if _is_strict_int(grant_rev_raw) else None
    can_delegate_raw = payload.get("can_delegate")
    can_delegate = can_delegate_raw if isinstance(can_delegate_raw, bool) else None

    return MintedToken(
        access_token=access_token,
        token_type=raw_token_type,
        expires_in=expires_in,
        issued_token_type=payload.get("issued_token_type") if isinstance(payload.get("issued_token_type"), str) else None,
        expires_at=expires_at,
        scope=payload.get("scope") if isinstance(payload.get("scope"), str) else None,
        token_id=payload.get("token_id") if isinstance(payload.get("token_id"), str) else None,
        grant_id=payload.get("grant_id") if isinstance(payload.get("grant_id"), str) else None,
        grant_rev=grant_rev,
        principal_id=payload.get("principal_id") if isinstance(payload.get("principal_id"), str) else None,
        can_delegate=can_delegate,
    )


class AssertionProvider:
    """Base interface for zero-dependency workload OIDC assertion adapters."""

    def __repr__(self) -> str:
        """Return a safe diagnostic label without exposing credentials or tokens."""
        return f"{type(self).__name__}()"

    def get_assertion(self, audience: str, *, timeout_sec: float | None = None) -> str:
        """Synchronously acquire a fresh workload OIDC JWT for the target audience."""
        raise NotImplementedError

    async def get_assertion_async(self, audience: str, *, timeout_sec: float | None = None) -> str:
        """Asynchronously acquire a fresh workload OIDC JWT without blocking the event loop."""
        return await asyncio.to_thread(self.get_assertion, audience, timeout_sec=timeout_sec)


class _K8sServiceAccountAdapter(AssertionProvider):
    """Reads projected Kubernetes ServiceAccount JWT files fresh on every refresh."""

    __slots__ = ("_path",)

    def __init__(self, path: str | None) -> None:
        """Store an optional explicit projected token path."""
        self._path = path

    def get_assertion(self, audience: str, *, timeout_sec: float | None = None) -> str:
        """Re-read the projected K8s ServiceAccount JWT file fresh without caching file bytes."""
        # Honor an explicit caller path strictly without falling back to the default SA token.
        if self._path is not None:
            return _read_token_file_fresh(self._path)
        try:
            return _read_token_file_fresh(DEFAULT_K8S_TOKEN_PATH)
        except FileNotFoundError:
            # Fall back to the standard Kubernetes ServiceAccount mount only when the dedicated file is absent.
            return _read_token_file_fresh(FALLBACK_K8S_TOKEN_PATH)


class _GitHubActionsAdapter(AssertionProvider):
    """Fetches GitHub Actions OIDC assertions with HTTPS, no-redirect, 32 KiB cap, and 10s timeout."""

    __slots__ = ("_audience", "_request_url", "_request_token", "_opener")

    def __init__(
        self,
        audience: str | None,
        request_url: str | None,
        request_token: str | None,
        opener: urllib.request.OpenerDirector | None,
    ) -> None:
        """Initialize GitHub Actions adapter with private credentials never exposed in repr()."""
        self._audience = audience
        self._request_url = request_url
        self._request_token = request_token
        self._opener = opener if opener is not None else _build_adapter_opener()

    def get_assertion(self, audience: str, *, timeout_sec: float | None = None) -> str:
        """Fetch a short-lived GitHub Actions OIDC JWT for the target audience."""
        raw_url = self._request_url if self._request_url is not None else os.environ.get("ACTIONS_ID_TOKEN_REQUEST_URL")
        raw_token = (
            self._request_token
            if self._request_token is not None
            else os.environ.get("ACTIONS_ID_TOKEN_REQUEST_TOKEN")
        )
        # Fail closed when GitHub Actions OIDC environment credentials are absent.
        if not raw_url or not raw_token:
            raise ValueError("GitHub Actions OIDC environment variables are not configured")
        req_token = _validate_printable_ascii_token(raw_token, "GitHub Actions request token")

        parsed = urllib.parse.urlsplit(raw_url)
        # Strictly enforce HTTPS and forbid embedded userinfo credentials on the OIDC endpoint URL.
        if parsed.scheme.lower() != "https" or not parsed.netloc or parsed.username is not None or parsed.password is not None:
            raise ValueError("GitHub Actions OIDC request URL must use HTTPS without credentials")

        target_aud = self._audience if self._audience is not None else _validate_bounded_str(audience, MAX_AUDIENCE_LENGTH, "audience", True)
        # Preserve existing query parameters (such as api-version=2.0) while setting audience=<target>.
        query_items = [(k, v) for k, v in urllib.parse.parse_qsl(parsed.query, keep_blank_values=True) if k != "audience"]
        query_items.append(("audience", target_aud))
        final_url = urllib.parse.urlunsplit(
            (parsed.scheme, parsed.netloc, parsed.path, urllib.parse.urlencode(query_items), "")
        )

        req = urllib.request.Request(
            url=final_url,
            headers={
                "Accept": "application/json",
                "Authorization": f"Bearer {req_token}",
            },
            method="GET",
        )
        effective_timeout = timeout_sec if timeout_sec is not None else DEFAULT_ADAPTER_TIMEOUT_SEC
        try:
            with self._opener.open(req, timeout=effective_timeout) as resp:
                status = int(resp.status)
                # Reject any 3xx redirect that bypassed the no-redirect handler.
                if 300 <= status < 400:
                    raise FusedRuntimeError("RUNTIME_REDIRECT_REJECTED", status, False)
                text = _read_bounded_adapter_text(resp, MAX_ADAPTER_RESPONSE_BYTES)
        except FusedRuntimeError:
            raise
        except (urllib.error.HTTPError, urllib.error.URLError, socket.timeout, TimeoutError):
            raise ValueError("GitHub Actions OIDC request failed") from None

        try:
            parsed_json = json.loads(text)
        except ValueError:
            raise ValueError("GitHub Actions OIDC response was not valid JSON") from None
        # Require a plain JSON object containing a bounded printable-ASCII `value` JWT.
        if not isinstance(parsed_json, dict):
            raise ValueError("GitHub Actions OIDC response was malformed")
        return _validate_printable_ascii_token(parsed_json.get("value"), "GitHub Actions OIDC token")


class _GCPMetadataAdapter(AssertionProvider):
    """Fetches identity JWTs strictly from the hardcoded GCP link-local metadata endpoint."""

    __slots__ = ("_audience", "_timeout_sec", "_opener")

    def __init__(
        self,
        audience: str | None,
        timeout_sec: float,
        opener: urllib.request.OpenerDirector | None,
    ) -> None:
        """Initialize the GCP metadata adapter with bounded timeout and direct proxy-bypass opener."""
        self._audience = audience
        self._timeout_sec = timeout_sec
        # Always bypass ambient HTTP_PROXY on link-local 169.254.169.254 IMDS requests by default.
        self._opener = opener if opener is not None else _build_adapter_opener(bypass_proxy=True)

    def get_assertion(self, audience: str, *, timeout_sec: float | None = None) -> str:
        """Fetch an identity JWT from hardcoded 169.254.169.254 with Metadata-Flavor: Google."""
        target_aud = self._audience if self._audience is not None else _validate_bounded_str(audience, MAX_AUDIENCE_LENGTH, "audience", True)
        encoded_aud = urllib.parse.quote(target_aud, safe="")
        # Keep the GCP metadata IP and path hardcoded so no config or env var can introduce SSRF.
        url = f"{GCP_METADATA_IDENTITY_URL}?audience={encoded_aud}&format=full"
        req = urllib.request.Request(
            url=url,
            headers={"Metadata-Flavor": "Google"},
            method="GET",
        )
        effective_timeout = timeout_sec if timeout_sec is not None else self._timeout_sec
        try:
            with self._opener.open(req, timeout=effective_timeout) as resp:
                status = int(resp.status)
                # Reject any 3xx redirect fail-closed.
                if 300 <= status < 400:
                    raise FusedRuntimeError("RUNTIME_REDIRECT_REJECTED", status, False)
                text = _read_bounded_adapter_text(resp, MAX_ADAPTER_RESPONSE_BYTES)
        except FusedRuntimeError:
            raise
        except (urllib.error.HTTPError, urllib.error.URLError, socket.timeout, TimeoutError):
            raise ValueError("GCP metadata identity request failed") from None

        return _validate_printable_ascii_token(text.strip("\r\n"), "GCP metadata identity token")


class _AWSWebIdentityAdapter(AssertionProvider):
    """Reads AWS_WEB_IDENTITY_TOKEN_FILE (or an explicit path) fresh on every refresh."""

    __slots__ = ("_token_file",)

    def __init__(self, token_file: str | None) -> None:
        """Store an optional explicit AWS web identity token file path."""
        self._token_file = token_file

    def get_assertion(self, audience: str, *, timeout_sec: float | None = None) -> str:
        """Re-read the AWS web identity JWT file fresh without caching bytes."""
        path = self._token_file if self._token_file is not None else os.environ.get("AWS_WEB_IDENTITY_TOKEN_FILE")
        # Fail closed when neither explicit token_file nor AWS_WEB_IDENTITY_TOKEN_FILE is configured.
        if not path:
            raise ValueError("AWS_WEB_IDENTITY_TOKEN_FILE is not configured")
        return _read_token_file_fresh(_validate_token_file_path(path, "AWS_WEB_IDENTITY_TOKEN_FILE"))


class _CustomAssertionAdapter(AssertionProvider):
    """Wraps a caller-supplied sync or async assertion callback with strict token validation."""

    __slots__ = ("_fn",)

    def __init__(self, fn: Callable[[str], str | Awaitable[str]]) -> None:
        """Store a validated callable assertion callback."""
        self._fn = fn

    def get_assertion(self, audience: str, *, timeout_sec: float | None = None) -> str:
        """Invoke a synchronous assertion callback and validate the returned JWT."""
        raw = self._fn(audience)
        # Reject async coroutine callbacks when invoked inside a synchronous FusedClient.
        if inspect.isawaitable(raw):
            close_coro = getattr(raw, "close", None)
            # Close unawaited coroutine objects before raising to prevent GC RuntimeWarnings.
            if callable(close_coro):
                close_coro()
            raise ValueError("Async custom assertion provider requires AsyncFusedClient")
        return _validate_printable_ascii_token(raw, "OIDC assertion")

    async def get_assertion_async(self, audience: str, *, timeout_sec: float | None = None) -> str:
        """Invoke a sync or async assertion callback cleanly for AsyncFusedClient."""
        # Await coroutine functions natively on the event loop; run sync functions in a worker thread.
        if inspect.iscoroutinefunction(self._fn):
            raw = await self._fn(audience)
        else:
            raw = await asyncio.to_thread(self._fn, audience)
            # Await returned awaitables when a sync wrapper produces a coroutine or Future.
            if inspect.isawaitable(raw):
                raw = await raw
        return _validate_printable_ascii_token(raw, "OIDC assertion")


def _validate_cli_binary_path(binary_path: Any) -> str:
    """Validate an optional path to the fused-cli binary, rejecting control chars and flag-like values."""
    # Accept pathlib.Path or str while rejecting empty strings, control bytes, or leading hyphens.
    raw = os.fspath(binary_path) if isinstance(binary_path, os.PathLike) else binary_path
    if not isinstance(raw, str) or not raw or not raw.strip() or _FORBID_CONTROL.search(raw) is not None or raw.startswith("-"):
        raise ValueError("Invalid Fused cli_dev_auth binary_path")
    return raw


def _invoke_cli_dev_mint(grant: str, binary_path: str, origin: str) -> MintedToken:
    """Execute `fused-cli grant mint <grant> --json` without shell and parse bounded JSON."""
    # Enforce the local-dev-only gate at execution time as well as client construction time.
    if not _is_cli_dev_auth_allowed(origin):
        raise FusedRuntimeError("CLI_DEV_AUTH_FORBIDDEN", 403, False)
    valid_grant = _validate_cli_arg_id(grant, MAX_GRANT_LENGTH, "grant")
    valid_binary = _validate_cli_binary_path(binary_path)
    argv = [valid_binary, "grant", "mint", valid_grant, "--json"]
    try:
        # Always invoke without a shell (`shell=False`) and bound execution with a 10-second timeout.
        completed = subprocess.run(
            argv,
            shell=False,
            capture_output=True,
            timeout=DEFAULT_ADAPTER_TIMEOUT_SEC,
            check=False,
        )
    except (OSError, subprocess.SubprocessError):
        raise FusedRuntimeError("CLI_DEV_AUTH_FAILED", 0, False) from None

    # Fail closed on non-zero exit codes without echoing stderr diagnostics that may contain sensitive data.
    if completed.returncode != 0:
        raise FusedRuntimeError("CLI_DEV_AUTH_FAILED", 0, False)
    # Enforce the 32 KiB stdout cap before decoding or JSON parsing.
    if len(completed.stdout) > MAX_ADAPTER_RESPONSE_BYTES:
        raise FusedRuntimeError("RUNTIME_RESPONSE_TOO_LARGE", 0, False)
    try:
        parsed = json.loads(completed.stdout.decode("utf-8", errors="strict"))
    except (UnicodeDecodeError, ValueError):
        raise FusedRuntimeError("RUNTIME_RESPONSE_INVALID", 0, False) from None
    # Require a plain JSON object from `fused-cli grant mint <grant> --json` output.
    if not isinstance(parsed, dict):
        raise FusedRuntimeError("RUNTIME_RESPONSE_INVALID", 0, False)
    return _parse_minted_token_payload(parsed, 200, allow_legacy_token_key=True)


class _SyncSingleflightCall:
    """Shared singleflight state synchronizing concurrent synchronous threads on one token refresh."""

    __slots__ = ("generation", "event", "token", "error")

    def __init__(self, generation: int) -> None:
        """Initialize an incomplete singleflight refresh record."""
        self.generation = generation
        self.event = threading.Event()
        self.token: str | None = None
        self.error: BaseException | None = None


class _SyncBoundAuthSession:
    """Thread-safe synchronous token cache with monotonic proactive refresh and singleflight coalescing."""

    __slots__ = (
        "_lock",
        "_refresh_fn",
        "_mint_fn",
        "_cached_token",
        "_expires_at_mono",
        "_refresh_lead",
        "_hard_floor",
        "_in_flight",
        "_generation",
    )

    def __init__(
        self,
        refresh_fn: Callable[[], MintedToken],
        mint_fn: Callable[[MintTokenRequest | Mapping[str, Any] | None, int | None], MintedToken] | None,
    ) -> None:
        """Bind private refresh and optional one-off mint closures behind a threading.Lock."""
        self._lock = threading.Lock()
        self._refresh_fn = refresh_fn
        self._mint_fn = mint_fn
        self._cached_token: str | None = None
        self._expires_at_mono: float = 0.0
        self._refresh_lead: float = 0.0
        self._hard_floor: float = 0.0
        self._in_flight: _SyncSingleflightCall | None = None
        self._generation: int = 0

    def __repr__(self) -> str:
        """Return a safe representation that never exposes cached tokens."""
        return "_SyncBoundAuthSession()"

    def _run_refresh(self, call: _SyncSingleflightCall) -> None:
        """Execute one token exchange and publish its result to all waiting threads."""
        try:
            minted = self._refresh_fn()
            ttl_sec = float(minted.expires_in)
            refresh_lead = min(MAX_REFRESH_LEAD_SEC, math.floor(ttl_sec * 1000.0 * 0.20) / 1000.0)
            hard_floor = min(MAX_HARD_FLOOR_SEC, math.floor(ttl_sec * 1000.0 * 0.05) / 1000.0)
            expires_at_mono = _monotonic_now() + ttl_sec
            with self._lock:
                # Install the new token only if no newer 401 invalidation bumped the generation.
                if self._generation == call.generation:
                    self._cached_token = minted.access_token
                    self._expires_at_mono = expires_at_mono
                    self._refresh_lead = refresh_lead
                    self._hard_floor = hard_floor
                call.token = minted.access_token
        except BaseException as exc:
            call.error = exc
        finally:
            with self._lock:
                # Clear in_flight only when this call is still the active singleflight record.
                if self._in_flight is call:
                    self._in_flight = None
            call.event.set()

    def get_token(self) -> str:
        """Return a valid cached token, trigger background proactive refresh, or coalesce on singleflight."""
        owner = False
        wait_call: _SyncSingleflightCall | None = None
        bg_call: _SyncSingleflightCall | None = None

        with self._lock:
            now = _monotonic_now()
            # Evaluate cached token freshness strictly against the monotonic clock.
            if self._cached_token is not None:
                remaining = self._expires_at_mono - now
                # Remaining TTL beyond refresh_lead returns immediately with zero background work.
                if remaining > self._refresh_lead:
                    return self._cached_token
                # Inside proactive refresh window: return cached token immediately and refresh asynchronously.
                if remaining > self._hard_floor:
                    if self._in_flight is None:
                        bg_call = _SyncSingleflightCall(self._generation)
                        self._in_flight = bg_call
                    cached_value = self._cached_token
                else:
                    cached_value = None
            else:
                cached_value = None

            # Cold start or remaining <= hard_floor: join existing singleflight or become the refresh owner.
            if cached_value is None:
                if self._in_flight is not None:
                    wait_call = self._in_flight
                else:
                    wait_call = _SyncSingleflightCall(self._generation)
                    self._in_flight = wait_call
                    owner = True

        # Start proactive background refresh outside the lock so callers never observe a latency spike.
        if bg_call is not None:
            thread = threading.Thread(target=self._run_refresh, args=(bg_call,), daemon=True)
            thread.start()
            return cached_value  # type: ignore[return-value]
        # Return the still-valid cached token immediately when a background refresh was already running.
        if cached_value is not None:
            return cached_value

        # Foreground refresh owner runs the exchange; coalesced peers block on the shared Event.
        if owner:
            self._run_refresh(wait_call)  # type: ignore[arg-type]
        else:
            wait_call.event.wait()  # type: ignore[union-attr]

        # Re-raise any exchange or assertion failure captured by the singleflight owner.
        if wait_call.error is not None:  # type: ignore[union-attr]
            raise wait_call.error  # type: ignore[union-attr]
        return wait_call.token  # type: ignore[union-attr,return-value]

    def invalidate(self, failed_token: str) -> None:
        """Evict a rejected token on HTTP 401 without clearing a fresher replacement minted concurrently."""
        with self._lock:
            # Only invalidate and advance generation when the rejected token is still cached.
            if self._cached_token == failed_token:
                self._cached_token = None
                self._generation += 1
                # Detach any older-generation singleflight refresh so post-401 retry fetches a fresh token.
                if self._in_flight is not None and self._in_flight.generation < self._generation:
                    self._in_flight = None

    def mint(
        self,
        request: MintTokenRequest | Mapping[str, Any] | None = None,
        timeout_ms: int | None = None,
    ) -> MintedToken:
        """Mint a one-off narrowed token without mutating this session's cached token."""
        # Reject mint() on non-OIDC auth providers such as standalone cli_dev_auth.
        if self._mint_fn is None:
            raise FusedRuntimeError("AUTH_MINT_UNSUPPORTED", 400, False)
        return self._mint_fn(request, timeout_ms)


class _AsyncSingleflightCall:
    """Shared singleflight state synchronizing concurrent asyncio coroutines on one token refresh."""

    __slots__ = ("generation", "task", "background", "waiters")

    def __init__(self, generation: int, task: asyncio.Task[str], background: bool) -> None:
        """Track singleflight task metadata and active foreground waiter count."""
        self.generation = generation
        self.task = task
        self.background = background
        self.waiters = 0


class _AsyncBoundAuthSession:
    """Asyncio-safe token cache using asyncio.Lock, singleflight Tasks, and monotonic proactive refresh."""

    __slots__ = (
        "_lock",
        "_lock_loop",
        "_refresh_fn",
        "_mint_fn",
        "_cached_token",
        "_expires_at_mono",
        "_refresh_lead",
        "_hard_floor",
        "_in_flight",
        "_generation",
    )

    def __init__(
        self,
        refresh_fn: Callable[[], Awaitable[MintedToken]],
        mint_fn: Callable[[MintTokenRequest | Mapping[str, Any] | None, int | None], Awaitable[MintedToken]] | None,
    ) -> None:
        """Bind async refresh and optional one-off mint coroutines cleanly."""
        self._lock: asyncio.Lock | None = None
        self._lock_loop: asyncio.AbstractEventLoop | None = None
        self._refresh_fn = refresh_fn
        self._mint_fn = mint_fn
        self._cached_token: str | None = None
        self._expires_at_mono: float = 0.0
        self._refresh_lead: float = 0.0
        self._hard_floor: float = 0.0
        self._in_flight: _AsyncSingleflightCall | None = None
        self._generation: int = 0

    def __repr__(self) -> str:
        """Return a safe representation that never exposes cached tokens."""
        return "_AsyncBoundAuthSession()"

    def _get_lock(self) -> asyncio.Lock:
        """Return an asyncio.Lock bound to the currently running event loop."""
        loop = asyncio.get_running_loop()
        # Recreate the lock cleanly if the client is reused across separate asyncio.run() loops.
        if self._lock is None or self._lock_loop is not loop:
            self._lock = asyncio.Lock()
            self._lock_loop = loop
        return self._lock

    def _start_refresh_locked(self, background: bool) -> _AsyncSingleflightCall:
        """Spawn a singleflight asyncio.Task while holding the session lock."""
        refresh_gen = self._generation
        entry_holder: list[_AsyncSingleflightCall] = []

        async def _execute_refresh() -> str:
            """Run one async exchange and update cache only if generation still matches."""
            try:
                minted = await self._refresh_fn()
                ttl_sec = float(minted.expires_in)
                refresh_lead = min(MAX_REFRESH_LEAD_SEC, math.floor(ttl_sec * 1000.0 * 0.20) / 1000.0)
                hard_floor = min(MAX_HARD_FLOOR_SEC, math.floor(ttl_sec * 1000.0 * 0.05) / 1000.0)
                expires_at_mono = _monotonic_now() + ttl_sec
                # Install refreshed token only if no newer 401 invalidation bumped the generation.
                if self._generation == refresh_gen:
                    self._cached_token = minted.access_token
                    self._expires_at_mono = expires_at_mono
                    self._refresh_lead = refresh_lead
                    self._hard_floor = hard_floor
                return minted.access_token
            finally:
                # Clear in_flight only when this entry is still the active singleflight task.
                if entry_holder and self._in_flight is entry_holder[0]:
                    self._in_flight = None

        task = asyncio.create_task(_execute_refresh())
        # Retrieve background task exceptions cleanly so failed proactive refreshes never log warnings.
        if background:
            def _swallow_bg_error(done_task: asyncio.Task[str]) -> None:
                """Consume exceptions on detached proactive refresh tasks."""
                # Read exception on completed non-cancelled tasks so asyncio never logs unhandled task warnings.
                if not done_task.cancelled():
                    done_task.exception()

            task.add_done_callback(_swallow_bg_error)

        entry = _AsyncSingleflightCall(refresh_gen, task, background)
        entry_holder.append(entry)
        self._in_flight = entry
        return entry

    async def get_token(self) -> str:
        """Return a valid cached token, kick off background refresh in lead window, or coalesce on singleflight."""
        lock = self._get_lock()
        async with lock:
            now = _monotonic_now()
            # Evaluate cached token freshness strictly against the monotonic clock.
            if self._cached_token is not None:
                remaining = self._expires_at_mono - now
                # Remaining TTL beyond refresh_lead returns immediately with zero async overhead.
                if remaining > self._refresh_lead:
                    return self._cached_token
                # Inside proactive refresh window: return cached token immediately and launch background task.
                if remaining > self._hard_floor:
                    if self._in_flight is None:
                        self._start_refresh_locked(background=True)
                    return self._cached_token

            # Cold start or remaining <= hard_floor: join existing singleflight task or spawn one.
            entry = self._in_flight if self._in_flight is not None else self._start_refresh_locked(background=False)
            entry.waiters += 1

        decremented = False
        try:
            # Shield the shared singleflight task so one caller cancelling does not poison concurrent peers.
            return await asyncio.shield(entry.task)
        except asyncio.CancelledError:
            entry.waiters -= 1
            decremented = True
            # Cancel the underlying foreground task only when the last waiting caller cancels, and detach
            # self._in_flight atomically (zero awaits) so an immediately arriving caller starts a fresh exchange.
            if not entry.background and entry.waiters == 0:
                if self._in_flight is entry:
                    self._in_flight = None
                if not entry.task.done():
                    def _consume_detached_error(done_task: asyncio.Task[str]) -> None:
                        """Consume any racing exception on a detached cancelled foreground task."""
                        if not done_task.cancelled():
                            done_task.exception()

                    entry.task.add_done_callback(_consume_detached_error)
                    entry.task.cancel()
            raise
        finally:
            # Decrement waiter count on normal completion or non-cancellation errors.
            if not decremented:
                entry.waiters -= 1

    async def invalidate(self, failed_token: str) -> None:
        """Evict a rejected token on HTTP 401 without clearing a fresher replacement minted concurrently."""
        lock = self._get_lock()
        async with lock:
            # Only evict and advance generation when the rejected token is still cached.
            if self._cached_token == failed_token:
                self._cached_token = None
                self._generation += 1
                # Detach any older-generation singleflight task so post-401 retry fetches a fresh token.
                if self._in_flight is not None and self._in_flight.generation < self._generation:
                    self._in_flight = None

    async def mint(
        self,
        request: MintTokenRequest | Mapping[str, Any] | None = None,
        timeout_ms: int | None = None,
    ) -> MintedToken:
        """Mint a one-off narrowed token without mutating this session's cached token."""
        # Reject mint() on non-OIDC providers such as standalone cli_dev_auth.
        if self._mint_fn is None:
            raise FusedRuntimeError("AUTH_MINT_UNSUPPORTED", 400, False)
        return await self._mint_fn(request, timeout_ms)


class FusedAuthProvider:
    """Opaque dynamic authentication provider passed to FusedClient / AsyncFusedClient / stream_events."""

    __slots__ = ("kind",)

    def __init__(self, kind: str) -> None:
        """Store only a non-secret provider kind label on the base object."""
        self.kind = kind

    def __repr__(self) -> str:
        """Return a safe diagnostic representation that never exposes credentials or secrets."""
        return f"FusedAuthProvider(kind={self.kind!r})"

    def _bind_sync(
        self,
        origin: str,
        send_exchange_fn: Callable[[bytes, int | None], tuple[int, dict[str, Any]]],
    ) -> _SyncBoundAuthSession:
        """Bind this provider to a synchronous client session."""
        raise NotImplementedError

    def _bind_async(
        self,
        origin: str,
        send_exchange_fn: Callable[[bytes, int | None], tuple[int, dict[str, Any]]],
    ) -> _AsyncBoundAuthSession:
        """Bind this provider to an asynchronous client session."""
        raise NotImplementedError


class _CliDevAuthProvider(FusedAuthProvider):
    """Local-development-only auth provider backed by `fused-cli grant mint` without shell."""

    __slots__ = ("_grant", "_binary_path")

    def __init__(self, grant: str | None, binary_path: str) -> None:
        """Store validated CLI dev auth grant and executable path privately."""
        super().__init__("cli_dev_auth")
        self._grant = grant
        self._binary_path = binary_path

    def _bind_sync(
        self,
        origin: str,
        send_exchange_fn: Callable[[bytes, int | None], tuple[int, dict[str, Any]]],
    ) -> _SyncBoundAuthSession:
        """Bind standalone cli_dev_auth directly to a sync singleflight session (no double-exchange)."""
        # Require an explicit grant when passing cli_dev_auth directly as `auth=cli_dev_auth(grant=...)`.
        if self._grant is None:
            raise ValueError("cli_dev_auth requires grant when used directly as an auth provider")
        # Enforce the local-dev-only security gate immediately at client construction time.
        if not _is_cli_dev_auth_allowed(origin):
            raise ValueError(
                "cli_dev_auth is disabled for non-loopback Engine origins unless FUSED_ALLOW_CLI_DEV_AUTH=1 is set"
            )
        grant = self._grant
        binary_path = self._binary_path
        return _SyncBoundAuthSession(
            refresh_fn=lambda: _invoke_cli_dev_mint(grant, binary_path, origin),
            mint_fn=None,
        )

    def _bind_async(
        self,
        origin: str,
        send_exchange_fn: Callable[[bytes, int | None], tuple[int, dict[str, Any]]],
    ) -> _AsyncBoundAuthSession:
        """Bind standalone cli_dev_auth directly to an async singleflight session (no double-exchange)."""
        # Require an explicit grant when passing cli_dev_auth directly as `auth=cli_dev_auth(grant=...)`.
        if self._grant is None:
            raise ValueError("cli_dev_auth requires grant when used directly as an auth provider")
        # Enforce the local-dev-only security gate immediately at client construction time.
        if not _is_cli_dev_auth_allowed(origin):
            raise ValueError(
                "cli_dev_auth is disabled for non-loopback Engine origins unless FUSED_ALLOW_CLI_DEV_AUTH=1 is set"
            )
        grant = self._grant
        binary_path = self._binary_path

        async def _refresh_async() -> MintedToken:
            """Run the non-shell subprocess CLI mint on a worker thread so the event loop stays responsive."""
            return await asyncio.to_thread(_invoke_cli_dev_mint, grant, binary_path, origin)

        return _AsyncBoundAuthSession(refresh_fn=_refresh_async, mint_fn=None)


def _auto_detect_source_sync(
    grant: str,
    audience: str,
    origin: str,
    allow_cli_dev_fallback: bool,
) -> tuple[str, AssertionProvider | None, str | None, MintedToken | None]:
    """Auto-detect workload identity: K8s SA -> GitHub Actions -> GCP metadata -> AWS -> CLI dev auth."""
    # 1. Check Kubernetes projected ServiceAccount token files first (local filesystem check).
    if Path(DEFAULT_K8S_TOKEN_PATH).is_file() or Path(FALLBACK_K8S_TOKEN_PATH).is_file():
        return ("assertion", k8s_service_account(), None, None)
    # 2. Check GitHub Actions OIDC environment variables next.
    if os.environ.get("ACTIONS_ID_TOKEN_REQUEST_URL") and os.environ.get("ACTIONS_ID_TOKEN_REQUEST_TOKEN"):
        return ("assertion", github_actions(), None, None)
    # 3. Probe GCP instance metadata with a short 250ms timeout so non-GCP hosts fall through promptly.
    try:
        probe = _GCPMetadataAdapter(audience=None, timeout_sec=AUTO_DETECT_GCP_TIMEOUT_SEC, opener=None)
        first_jwt = probe.get_assertion(audience)
        return ("assertion", gcp_metadata(), first_jwt, None)
    except Exception:
        pass
    # 4. Check AWS EKS Pod Identity / IRSA web identity token file environment variable.
    if os.environ.get("AWS_WEB_IDENTITY_TOKEN_FILE"):
        return ("assertion", aws_web_identity(), None, None)
    # 5. Fall back to local `fused-cli grant mint` ONLY when permitted in dev and no OIDC-only narrowing applies.
    if allow_cli_dev_fallback and _is_cli_dev_auth_allowed(origin):
        minted = _invoke_cli_dev_mint(grant, "fused-cli", origin)
        return ("cli_dev", None, None, minted)
    raise FusedRuntimeError("OIDC_ASSERTION_UNAVAILABLE", 0, False)


def _extract_mint_request_fields(request: MintTokenRequest | Mapping[str, Any] | None) -> tuple[str | None, Any, dict[str, Any]]:
    """Validate and split a MintTokenRequest or mapping into (grant_override, actor_token, narrow_wire)."""
    # Empty mint() request mints a fresh un-narrowed token against the configured OIDC Grant.
    if request is None:
        return None, None, {}
    raw: dict[str, Any]
    # Extract fields from a typed MintTokenRequest dataclass when supplied.
    if isinstance(request, MintTokenRequest):
        raw = {
            "grant": request.grant,
            "actor_token": request.actor_token,
            "name": request.name,
            "allow": request.allow,
            "version_pins": request.version_pins,
            "events": request.events,
            "transports": request.transports,
            "bindings": request.bindings,
            "expires_in": request.expires_in,
            "rate_limit_rpm": request.rate_limit_rpm,
            "concurrency_limit": request.concurrency_limit,
        }
    # Validate plain dict mint requests strictly against allowed wire keys.
    elif isinstance(request, Mapping):
        # Reject unknown keys so typos never silently drop minting constraints.
        for key in request.keys():
            if not isinstance(key, str) or key not in _MINT_ALLOWED_KEYS:
                raise ValueError("Invalid Fused mint request")
        raw = dict(request)
    else:
        raise ValueError("Invalid Fused mint request")

    grant_override = raw.get("grant")
    # Validate explicit Grant override when provided.
    if grant_override is not None:
        grant_override = _validate_bounded_str(grant_override, MAX_GRANT_LENGTH, "grant", True)
    actor_override = raw.get("actor_token")
    _validate_actor_token_source(actor_override)
    narrow_only = {k: v for k, v in raw.items() if k not in ("grant", "actor_token") and v is not None}
    narrow_wire = _serialize_narrow_fields(narrow_only)
    return grant_override, actor_override, narrow_wire


class _OidcAuthProvider(FusedAuthProvider):
    """OIDC auto-minting auth provider storing grant, assertion, actor_token, and narrowing privately."""

    __slots__ = ("_grant", "_assertion", "_actor_token", "_narrow_wire", "_has_narrow", "_audience")

    def __init__(
        self,
        grant: str,
        assertion: AssertionProvider | _CliDevAuthProvider | None,
        actor_token: Any,
        narrow_wire: dict[str, Any],
        has_narrow: bool,
        audience: str | None,
    ) -> None:
        """Store pre-validated OIDC exchange settings privately (never exposed in repr)."""
        super().__init__("oidc")
        self._grant = grant
        self._assertion = assertion
        self._actor_token = actor_token
        self._narrow_wire = narrow_wire
        self._has_narrow = has_narrow
        self._audience = audience

    def _bind_sync(
        self,
        origin: str,
        send_exchange_fn: Callable[[bytes, int | None], tuple[int, dict[str, Any]]],
    ) -> _SyncBoundAuthSession:
        """Bind OIDC provider to a thread-safe synchronous singleflight token manager."""
        target_audience = self._audience if self._audience is not None else origin
        # Support `oidc(grant=..., assertion=cli_dev_auth(...))` directly without double-exchanging.
        if isinstance(self._assertion, _CliDevAuthProvider):
            # Fail closed when cli_dev_auth is combined with narrowing or actor_token rather than silently dropping them.
            if self._has_narrow or self._actor_token is not None:
                raise ValueError(
                    "cli_dev_auth does not support narrow or actor_token; use an OIDC assertion provider instead"
                )
            if not _is_cli_dev_auth_allowed(origin):
                raise ValueError(
                    "cli_dev_auth is disabled for non-loopback Engine origins unless FUSED_ALLOW_CLI_DEV_AUTH=1 is set"
                )
            cli_binary = self._assertion._binary_path
            grant = self._grant
            return _SyncBoundAuthSession(
                refresh_fn=lambda: _invoke_cli_dev_mint(grant, cli_binary, origin),
                mint_fn=None,
            )

        detect_lock = threading.Lock()
        detected_assertion: AssertionProvider | None = self._assertion
        detected_cli_dev = False

        def exchange_once_sync(
            exchange_grant: str,
            narrow_wire: Mapping[str, Any],
            actor_source: Any,
            timeout_ms: int | None = None,
        ) -> MintedToken:
            """Acquire a fresh workload assertion and exchange it via POST /v1/tokens/exchange."""
            nonlocal detected_assertion, detected_cli_dev
            subject_token: str | None = None
            allow_cli_fallback = len(narrow_wire) == 0 and actor_source is None

            # Auto-detect workload source once when no explicit assertion adapter was configured.
            with detect_lock:
                local_assertion = detected_assertion
                local_cli_dev = detected_cli_dev
            # Run auto-detection on cold start before attempting exchange.
            if local_assertion is None and not local_cli_dev:
                kind, resolved_provider, first_jwt, first_minted = _auto_detect_source_sync(
                    exchange_grant, target_audience, origin, allow_cli_fallback
                )
                with detect_lock:
                    # Memoize whether auto-detection chose local CLI dev auth or an OIDC assertion provider.
                    if kind == "cli_dev":
                        detected_cli_dev = True
                    else:
                        detected_assertion = resolved_provider
                # Return the CLI-minted token directly without double-exchanging via POST /v1/tokens/exchange.
                if kind == "cli_dev" and first_minted is not None:
                    return first_minted
                local_assertion = resolved_provider
                subject_token = first_jwt

            # Continue direct CLI dev minting after auto-detection selected it.
            if local_cli_dev:
                if not allow_cli_fallback:
                    raise FusedRuntimeError("AUTH_MINT_UNSUPPORTED", 400, False)
                return _invoke_cli_dev_mint(exchange_grant, "fused-cli", origin)

            # Acquire a fresh OIDC workload assertion unless GCP auto-detect already fetched one.
            if subject_token is None:
                try:
                    raw_assertion = local_assertion.get_assertion(target_audience)  # type: ignore[union-attr]
                except FusedRuntimeError:
                    raise
                except Exception:
                    raise FusedRuntimeError("OIDC_ASSERTION_FAILED", 0, False) from None
                try:
                    subject_token = _validate_printable_ascii_token(raw_assertion, "OIDC assertion")
                except ValueError:
                    raise FusedRuntimeError("OIDC_ASSERTION_INVALID", 0, False) from None

            try:
                actor_jwt = _resolve_actor_token_sync(actor_source)
            except FusedRuntimeError:
                raise
            except Exception:
                raise FusedRuntimeError("OIDC_ACTOR_TOKEN_INVALID", 0, False) from None

            wire: dict[str, Any] = {
                "grant": exchange_grant,
                "subject_token": subject_token,
            }
            # Omit actor_token when absent; include narrowing fields only when present.
            if actor_jwt is not None:
                wire["actor_token"] = actor_jwt
            wire.update(narrow_wire)

            body = json.dumps(wire, allow_nan=False, separators=(",", ":")).encode("utf-8")
            status, payload = send_exchange_fn(body, timeout_ms)
            return _parse_minted_token_payload(payload, status, allow_legacy_token_key=False)

        def mint_one_off_sync(
            request: MintTokenRequest | Mapping[str, Any] | None = None,
            timeout_ms: int | None = None,
        ) -> MintedToken:
            """Mint a one-off narrowed token without mutating the client's cached token."""
            grant_override, actor_override, mint_narrow_wire = _extract_mint_request_fields(request)
            effective_grant = grant_override if grant_override is not None else self._grant
            effective_actor = actor_override if actor_override is not None else self._actor_token
            return exchange_once_sync(effective_grant, mint_narrow_wire, effective_actor, timeout_ms)

        return _SyncBoundAuthSession(
            refresh_fn=lambda: exchange_once_sync(self._grant, self._narrow_wire, self._actor_token, None),
            mint_fn=mint_one_off_sync,
        )

    def _bind_async(
        self,
        origin: str,
        send_exchange_fn: Callable[[bytes, int | None], tuple[int, dict[str, Any]]],
    ) -> _AsyncBoundAuthSession:
        """Bind OIDC provider to an asyncio-safe singleflight token manager supporting async callbacks."""
        target_audience = self._audience if self._audience is not None else origin
        # Support `oidc(grant=..., assertion=cli_dev_auth(...))` directly without double-exchanging.
        if isinstance(self._assertion, _CliDevAuthProvider):
            # Fail closed when cli_dev_auth is combined with narrowing or actor_token rather than silently dropping them.
            if self._has_narrow or self._actor_token is not None:
                raise ValueError(
                    "cli_dev_auth does not support narrow or actor_token; use an OIDC assertion provider instead"
                )
            if not _is_cli_dev_auth_allowed(origin):
                raise ValueError(
                    "cli_dev_auth is disabled for non-loopback Engine origins unless FUSED_ALLOW_CLI_DEV_AUTH=1 is set"
                )
            cli_binary = self._assertion._binary_path
            grant = self._grant

            async def _cli_refresh_async() -> MintedToken:
                """Run direct CLI dev mint off the event loop thread."""
                return await asyncio.to_thread(_invoke_cli_dev_mint, grant, cli_binary, origin)

            return _AsyncBoundAuthSession(refresh_fn=_cli_refresh_async, mint_fn=None)

        detected_assertion: AssertionProvider | None = self._assertion
        detected_cli_dev = False

        async def exchange_once_async(
            exchange_grant: str,
            narrow_wire: Mapping[str, Any],
            actor_source: Any,
            timeout_ms: int | None = None,
        ) -> MintedToken:
            """Acquire a fresh workload assertion asynchronously and exchange it via POST /v1/tokens/exchange."""
            nonlocal detected_assertion, detected_cli_dev
            subject_token: str | None = None
            allow_cli_fallback = len(narrow_wire) == 0 and actor_source is None

            # Auto-detect workload source off the event loop once when no explicit assertion was configured.
            if detected_assertion is None and not detected_cli_dev:
                kind, resolved_provider, first_jwt, first_minted = await asyncio.to_thread(
                    _auto_detect_source_sync,
                    exchange_grant,
                    target_audience,
                    origin,
                    allow_cli_fallback,
                )
                if kind == "cli_dev":
                    detected_cli_dev = True
                    return first_minted  # type: ignore[return-value]
                detected_assertion = resolved_provider
                subject_token = first_jwt

            # Continue direct CLI dev minting if auto-detection selected CLI dev auth.
            if detected_cli_dev:
                if not allow_cli_fallback:
                    raise FusedRuntimeError("AUTH_MINT_UNSUPPORTED", 400, False)
                return await asyncio.to_thread(_invoke_cli_dev_mint, exchange_grant, "fused-cli", origin)

            # Acquire a fresh OIDC workload assertion unless GCP auto-detect already retrieved one.
            if subject_token is None:
                try:
                    raw_assertion = await detected_assertion.get_assertion_async(target_audience)  # type: ignore[union-attr]
                except FusedRuntimeError:
                    raise
                except Exception:
                    raise FusedRuntimeError("OIDC_ASSERTION_FAILED", 0, False) from None
                try:
                    subject_token = _validate_printable_ascii_token(raw_assertion, "OIDC assertion")
                except ValueError:
                    raise FusedRuntimeError("OIDC_ASSERTION_INVALID", 0, False) from None

            try:
                actor_jwt = await _resolve_actor_token_async(actor_source)
            except FusedRuntimeError:
                raise
            except Exception:
                raise FusedRuntimeError("OIDC_ACTOR_TOKEN_INVALID", 0, False) from None

            wire: dict[str, Any] = {
                "grant": exchange_grant,
                "subject_token": subject_token,
            }
            # Omit actor_token when absent; include narrowing fields only when present.
            if actor_jwt is not None:
                wire["actor_token"] = actor_jwt
            wire.update(narrow_wire)

            body = json.dumps(wire, allow_nan=False, separators=(",", ":")).encode("utf-8")
            status, payload = await asyncio.to_thread(send_exchange_fn, body, timeout_ms)
            return _parse_minted_token_payload(payload, status, allow_legacy_token_key=False)

        async def mint_one_off_async(
            request: MintTokenRequest | Mapping[str, Any] | None = None,
            timeout_ms: int | None = None,
        ) -> MintedToken:
            """Asynchronously mint a one-off narrowed token without mutating the cached session token."""
            grant_override, actor_override, mint_narrow_wire = _extract_mint_request_fields(request)
            effective_grant = grant_override if grant_override is not None else self._grant
            effective_actor = actor_override if actor_override is not None else self._actor_token
            return await exchange_once_async(effective_grant, mint_narrow_wire, effective_actor, timeout_ms)

        return _AsyncBoundAuthSession(
            refresh_fn=lambda: exchange_once_async(self._grant, self._narrow_wire, self._actor_token, None),
            mint_fn=mint_one_off_async,
        )


def k8s_service_account(path: str | os.PathLike[str] | None = None) -> AssertionProvider:
    """Create a Kubernetes projected ServiceAccount JWT file assertion adapter."""
    explicit = _validate_token_file_path(path, "k8s_service_account path") if path is not None else None
    return _K8sServiceAccountAdapter(explicit)


def github_actions(
    *,
    audience: str | None = None,
    request_url: str | None = None,
    request_token: str | None = None,
    opener: urllib.request.OpenerDirector | None = None,
) -> AssertionProvider:
    """Create a GitHub Actions OIDC assertion adapter enforcing HTTPS, no redirects, and 32 KiB cap."""
    valid_aud = _validate_bounded_str(audience, MAX_AUDIENCE_LENGTH, "audience", True) if audience is not None else None
    return _GitHubActionsAdapter(valid_aud, request_url, request_token, opener)


def gcp_metadata(
    *,
    audience: str | None = None,
    opener: urllib.request.OpenerDirector | None = None,
) -> AssertionProvider:
    """Create a GCP metadata identity token adapter targeting hardcoded 169.254.169.254."""
    valid_aud = _validate_bounded_str(audience, MAX_AUDIENCE_LENGTH, "audience", True) if audience is not None else None
    return _GCPMetadataAdapter(valid_aud, DEFAULT_ADAPTER_TIMEOUT_SEC, opener)


def aws_web_identity(token_file: str | os.PathLike[str] | None = None) -> AssertionProvider:
    """Create an AWS EKS Pod Identity / IRSA web identity token file assertion adapter."""
    explicit = _validate_token_file_path(token_file, "aws_web_identity token_file") if token_file is not None else None
    return _AWSWebIdentityAdapter(explicit)


def custom(provider: Callable[[str], str | Awaitable[str]]) -> AssertionProvider:
    """Create a custom workload OIDC assertion adapter backed by a sync or async callable."""
    # Reject non-callable providers immediately at construction time.
    if not callable(provider):
        raise ValueError("Invalid Fused custom assertion provider")
    return _CustomAssertionAdapter(provider)


def cli_dev_auth(
    grant: str | None = None,
    *,
    binary_path: str | os.PathLike[str] | None = None,
) -> FusedAuthProvider:
    """Create a local-dev-only auth provider invoking `fused-cli grant mint` without shell."""
    valid_grant = _validate_cli_arg_id(grant, MAX_GRANT_LENGTH, "grant") if grant is not None else None
    valid_binary = _validate_cli_binary_path(binary_path) if binary_path is not None else "fused-cli"
    return _CliDevAuthProvider(valid_grant, valid_binary)


def oidc(
    grant: str,
    *,
    assertion: AssertionProvider | FusedAuthProvider | None = None,
    actor_token: str | Callable[[], str | Awaitable[str]] | None = None,
    narrow: OidcNarrowOptions | Mapping[str, Any] | None = None,
    audience: str | None = None,
) -> FusedAuthProvider:
    """Create an OIDC auto-minting authentication provider for a Fused Execution Grant."""
    valid_grant = _validate_bounded_str(grant, MAX_GRANT_LENGTH, "grant", True)
    valid_aud = _validate_bounded_str(audience, MAX_AUDIENCE_LENGTH, "audience", True) if audience is not None else None
    _validate_actor_token_source(actor_token)
    narrow_wire = _serialize_narrow_fields(narrow)
    # Accept AssertionProvider or cli_dev_auth adapter while rejecting arbitrary objects upfront.
    if assertion is not None and not isinstance(assertion, (AssertionProvider, _CliDevAuthProvider)):
        raise ValueError("Invalid Fused OIDC assertion provider")
    return _OidcAuthProvider(valid_grant, assertion, actor_token, narrow_wire, narrow is not None, valid_aud)
