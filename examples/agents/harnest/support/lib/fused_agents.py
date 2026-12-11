"""Discover Billing under Support's identity and call it only through Fused."""

import ipaddress
import os
from urllib.parse import urlsplit
from uuid import UUID

import httpx
from a2a.utils.errors import A2AError
from harnest.a2a import A2AClient, A2AClientError


def _engine_url() -> str:
    """Accept a configured Engine origin without credentials or redirect authority."""
    base = os.environ.get("FUSED_ENGINE_URL", "").rstrip("/")
    parsed = urlsplit(base)
    # The example constructs gateway routes itself, so an origin is required.
    if (
        not parsed.hostname
        or parsed.username
        or parsed.password
        or parsed.query
        or parsed.fragment
        or parsed.path
    ):
        raise ValueError("FUSED_ENGINE_URL must be an origin")
    try:
        loopback = ipaddress.ip_address(parsed.hostname).is_loopback
    except ValueError:
        # Localhost is the only named exception to the HTTPS requirement.
        loopback = parsed.hostname.lower() == "localhost"
    # Runtime credentials may cross plaintext HTTP only for local development.
    if parsed.scheme != "https" and not (parsed.scheme == "http" and loopback):
        raise ValueError("FUSED_ENGINE_URL requires HTTPS outside loopback")
    return base


async def ask_registered_billing(question: str, *, transport=None) -> dict:
    """Resolve fresh grants on every tool call; transport injection is only for tests."""
    token = os.environ.get("FUSED_AGENT_TOKEN", "")
    environment = os.environ.get("FUSED_AGENT_ENVIRONMENT", "development")
    # Missing runtime identity must never become an anonymous or direct-origin call.
    if not token or not environment:
        return {"ok": False, "error": "Fused runtime identity is not configured."}
    # Bound model-supplied input before making any network request.
    if not question.strip() or len(question) > 8000:
        return {
            "ok": False,
            "error": "Provide a non-empty question of at most 8000 characters.",
        }
    try:
        base = _engine_url()
        async with httpx.AsyncClient(
            headers={"Authorization": "Bearer " + token},
            follow_redirects=False,
            timeout=25,
            transport=transport,
        ) as http:
            discovery = await http.get(
                base + "/v1/agents/discover", params={"query": "billing"}
            )
            discovery.raise_for_status()
            # A declared dependency is not a grant; only live discovery supplies candidates.
            matches = [
                item
                for item in discovery.json()["agents"]
                if item["name"] == "billing" and item["environment"] == environment
            ]
            # Fail closed when access is absent or identity is ambiguous.
            if len(matches) != 1:
                return {
                    "ok": False,
                    "error": "Billing is not available to this agent in Fused. Check its grant and environment.",
                }
            target_id = str(UUID(matches[0]["id"]))
            card_url = base + "/v1/agents/" + target_id + "/card"
            response = await http.get(card_url)
            response.raise_for_status()
            card = response.json()
            interfaces = card.get("supportedInterfaces", [])
            # Pin the exact gateway route before giving a card a credential-bearing client.
            if not interfaces or any(
                interface.get("url") != base + "/a2a/" + target_id
                or interface.get("protocolBinding") != "HTTP+JSON"
                or interface.get("protocolVersion") != "1.0"
                for interface in interfaces
            ):
                return {
                    "ok": False,
                    "error": "Billing's card does not point at the configured Fused gateway.",
                }
            async with A2AClient(
                card_url, card=card, http_client=http, timeout=25
            ) as agent:
                result = await agent.send(question)
            # A failed or interrupted remote run must not be presented as a successful answer.
            if result.state != "completed":
                return {
                    "ok": False,
                    "error": "Billing did not complete the request.",
                    "state": result.state,
                }
            return {"ok": True, "answer": result.text}
    except (
        TimeoutError,
        httpx.HTTPError,
        A2AError,
        A2AClientError,
        ValueError,
        KeyError,
        TypeError,
    ):
        # Do not expose transport exception text, credentials, or retry possibly accepted work.
        return {
            "ok": False,
            "error": "Fused could not complete the Billing request. Check access and agent availability.",
        }
