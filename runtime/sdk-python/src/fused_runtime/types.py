"""Typed contracts and sanitized error definitions for the Fused Python runtime SDK."""

from __future__ import annotations

from dataclasses import dataclass, field
import re
from typing import Any, Generic, Literal, Mapping, Sequence, TypeVar

# Bounded ASCII identifier grammar preventing upstream text or secrets from leaking via error codes or IDs.
SAFE_ERROR_CODE_PATTERN = re.compile(r"\A[a-zA-Z0-9][a-zA-Z0-9_.:-]{0,127}\Z", re.ASCII)
SAFE_EXECUTION_ID_PATTERN = re.compile(r"\A[a-zA-Z0-9][a-zA-Z0-9_.:-]{0,127}\Z", re.ASCII)

RuntimeTransport = Literal["runtime", "mcp", "webhooks"]
StreamDeliverPolicy = Literal["new", "all"]
ExecutionStatus = str
IdempotencyMode = str
JsonSchema = dict[str, Any]

T = TypeVar("T")


def sanitize_error_code(raw: Any, fallback: str = "RUNTIME_ERROR") -> str:
    """Return a bounded safe error code, falling back if the raw value is unsafe."""
    # Accept only bounded ASCII identifiers so raw provider payloads or secrets never leak as codes.
    if isinstance(raw, str) and SAFE_ERROR_CODE_PATTERN.fullmatch(raw) is not None:
        return raw
    return fallback


class FusedRuntimeError(Exception):
    """Sanitized fail-closed error raised by the Fused HTTP runtime client.

    Intentionally exposes only bounded code, HTTP status, retryability, and validated
    execution lineage so tokens, allowlists, and upstream payloads never leak in logs.
    """

    code: str
    status: int
    retryable: bool
    execution_id: str | None

    def __init__(
        self,
        code: str,
        status: int,
        retryable: bool,
        execution_id: str | None = None,
    ) -> None:
        """Initialize a sanitized runtime error whose string message equals its bounded code."""
        # Restrict the exception message strictly to the sanitized code so upstream text stays private.
        safe_code = sanitize_error_code(code, "RUNTIME_ERROR")
        super().__init__(safe_code)
        self.code = safe_code
        self.status = status
        self.retryable = retryable
        # Retain execution lineage only when it matches the bounded safe identifier grammar.
        if isinstance(execution_id, str) and SAFE_EXECUTION_ID_PATTERN.fullmatch(execution_id) is not None:
            self.execution_id = execution_id
        else:
            self.execution_id = None

    def __repr__(self) -> str:
        """Return a safe diagnostic representation containing only sanitized error metadata."""
        return (
            f"FusedRuntimeError(code={self.code!r}, status={self.status!r}, "
            f"retryable={self.retryable!r}, execution_id={self.execution_id!r})"
        )


@dataclass(frozen=True)
class RuntimeSelector:
    """Non-secret connection routing selectors evaluated inside the Execution Token's bound scope."""

    end_user_ref: str | None = None
    auth_type: str | None = None
    auth_name: str | None = None
    resource_id: str | None = None
    environment: str | None = None
    return_url: str | None = None


@dataclass(frozen=True)
class RuntimePaginationOptions:
    """Provider-neutral pagination ceiling forwarded to Engine's policy-bounded paginator."""

    max_pages: int


@dataclass(frozen=True)
class ExecutionErrorDetail:
    """Bounded, sanitized error detail attached to a failed or action_required execution receipt."""

    code: str
    message: str | None = None
    retryable: bool | None = None


@dataclass(frozen=True)
class ExecutionActionRequired:
    """Actionable end-user remediation metadata (such as an in-band OAuth link) on action_required receipts."""

    type: str
    reason: str
    service: str
    authorize_url: str
    expires_at: str
    auth_name: str | None = None


@dataclass(frozen=True)
class ExecutionReceipt(Generic[T]):
    """Full execution receipt envelope returned by call, executions.get, and executions.rerun."""

    execution_id: str
    status: ExecutionStatus
    operation: str | None = None
    kind: str | None = None
    status_code: int | None = None
    output: T | None = None
    action_required: ExecutionActionRequired | None = None
    error: ExecutionErrorDetail | None = None
    # Hide read_handle from repr/str so caller-held receipt handles never leak into logs, while keeping __eq__ intact.
    read_handle: str | None = field(default=None, repr=False)
    bucket_id: str | None = None
    token_id: str | None = None
    parent_token_id: str | None = None
    auth_connection_id: str | None = None
    idempotency_key: str | None = None
    replayed: bool | None = None
    attempt: int | None = None
    created_at: str | None = None
    completed_at: str | None = None


@dataclass(frozen=True)
class ConnectStartRequest:
    """Request payload for starting an end-user OAuth connect session via POST /v1/connect/sessions."""

    service: str
    end_user_ref: str
    auth_type: str | None = None
    auth_name: str | None = None
    return_url: str | None = None
    scopes: Sequence[str] | None = None
    resource_input: Mapping[str, str] | None = None


@dataclass(frozen=True)
class ConnectStartResponse:
    """Response returned by POST /v1/connect/sessions with a one-time browser authorization URL."""

    service: str
    authorize_url: str
    expires_at: str
    auth_name: str | None = None


@dataclass(frozen=True)
class ConnectStatusRequest:
    """Parameters for checking end-user OAuth readiness via GET /v1/connect/status."""

    service: str
    end_user_ref: str
    auth_name: str | None = None


@dataclass(frozen=True)
class ConnectStatusResponse:
    """Response returned by GET /v1/connect/status."""

    service: str
    end_user_ref: str
    connected: bool
    status: str
    auth_name: str | None = None


@dataclass(frozen=True)
class CatalogOperationDescriptor:
    """Flat-catalog operation metadata visible to the presenting Execution Token."""

    operation: str
    kind: str
    target: str | None = None
    version: str | None = None
    description: str | None = None
    idempotency: IdempotencyMode | None = None
    input_schema: JsonSchema | None = None
    output_schema: JsonSchema | None = None
    input_optional: bool | None = None


@dataclass(frozen=True)
class CatalogEventDescriptor:
    """Inbound webhook event metadata visible to the presenting Execution Token."""

    event: str
    service: str | None = None
    webhook_name: str | None = None
    description: str | None = None
    payload_schema: JsonSchema | None = None


@dataclass(frozen=True)
class CatalogResponse:
    """Token-filtered catalog discovery response returned by GET /v1/catalog."""

    operations: list[CatalogOperationDescriptor]
    events: list[CatalogEventDescriptor]
    schema_version: str | None = None
    transports: list[RuntimeTransport] | None = None


@dataclass(frozen=True)
class SubstituteTokenBinding:
    """Fixed end-user OAuth/OIDC connection binding requested when minting a substitute token."""

    service: str
    auth_name: str | None = None
    end_user_ref: str | None = None
    resource_id: str | None = None


@dataclass(frozen=True)
class CreateSubstituteTokenRequest:
    """Request payload for deriving a depth-1 narrowed substitute token from a delegable parent token."""

    name: str
    allow: Sequence[str] | None = None
    version_pins: Mapping[str, str] | None = None
    events: Sequence[str] | None = None
    transports: Sequence[RuntimeTransport] | None = None
    bindings: Sequence[SubstituteTokenBinding | Mapping[str, Any]] | None = None
    expires_in: int | None = None
    expires_at: str | None = None
    rate_limit_rpm: int | None = None
    concurrency_limit: int | None = None


@dataclass(frozen=True)
class CreateSubstituteTokenResponse:
    """One-time response returned by POST /v1/tokens/substitute."""

    # Hide one-time plaintext substitute token and allowlist fields from repr/str while preserving equality semantics.
    token: str = field(repr=False)
    token_id: str
    parent_token_id: str
    can_delegate: Literal[False] = False
    name: str | None = None
    allow: list[str] | None = field(default=None, repr=False)
    version_pins: dict[str, str] | None = field(default=None, repr=False)
    events: list[str] | None = field(default=None, repr=False)
    transports: list[RuntimeTransport] | None = None
    expires_at: str | None = None
    rate_limit_rpm: int | None = None
    concurrency_limit: int | None = None


# Fixed connection binding requested when narrowing an OIDC token exchange.
ExchangeTokenBinding = SubstituteTokenBinding


@dataclass(frozen=True)
class OidcNarrowOptions:
    """Optional monotonic narrowing controls forwarded to POST /v1/tokens/exchange."""

    name: str | None = None
    # Hide allowlists, version pins, events, and bindings from repr/str so logs never leak authorization scope.
    allow: Sequence[str] | None = field(default=None, repr=False)
    version_pins: Mapping[str, str] | None = field(default=None, repr=False)
    events: Sequence[str] | None = field(default=None, repr=False)
    transports: Sequence[RuntimeTransport] | None = None
    bindings: Sequence[SubstituteTokenBinding | Mapping[str, Any]] | None = field(default=None, repr=False)
    expires_in: int | None = None
    rate_limit_rpm: int | None = None
    concurrency_limit: int | None = None


@dataclass(frozen=True)
class MintTokenRequest:
    """One-off narrowed token mint request passed to fused.auth.mint(...)."""

    grant: str | None = None
    # Hide end-user actor tokens and allowlist scope fields from repr/str so caller logs stay secret-free.
    actor_token: Any = field(default=None, repr=False)
    name: str | None = None
    allow: Sequence[str] | None = field(default=None, repr=False)
    version_pins: Mapping[str, str] | None = field(default=None, repr=False)
    events: Sequence[str] | None = field(default=None, repr=False)
    transports: Sequence[RuntimeTransport] | None = None
    bindings: Sequence[SubstituteTokenBinding | Mapping[str, Any]] | None = field(default=None, repr=False)
    expires_in: int | None = None
    rate_limit_rpm: int | None = None
    concurrency_limit: int | None = None


@dataclass(frozen=True)
class MintedToken:
    """Response envelope returned by POST /v1/tokens/exchange and fused.auth.mint(...)."""

    # Hide minted bearer JWTs and granted scope from repr/str while keeping explicit attribute access intact.
    access_token: str = field(repr=False)
    token_type: str
    expires_in: int
    issued_token_type: str | None = None
    expires_at: str | None = None
    scope: str | None = field(default=None, repr=False)
    token_id: str | None = None
    grant_id: str | None = None
    grant_rev: int | None = None
    principal_id: str | None = None
    can_delegate: bool | None = None


@dataclass(frozen=True)
class StreamEvent:
    """Single Server-Sent Event frame emitted by GET /v1/events/stream."""

    data: str
    event: str | None = None
    id: str | None = None
