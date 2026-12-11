"""Require the origin credential held by Fused before executing any agent work."""

import hmac
import os

from harnest import lifecycle
from harnest.auth import AuthenticationError, AuthPrincipal


@lifecycle.authenticate
async def authenticate(connection, principal):
    """Authenticate the gateway independently of its caller's Fused runtime token."""
    expected = os.environ.get("AGENT_ORIGIN_TOKEN", "")
    supplied = connection.headers.get("authorization", "")
    # A missing deployment secret must fail closed, including in local development.
    if not expected or not hmac.compare_digest(
        supplied.encode(), ("Bearer " + expected).encode()
    ):
        raise AuthenticationError()
    # Fused owns end-caller authorization and opaque task handles at its boundary.
    return AuthPrincipal(user_id="fused-gateway")
