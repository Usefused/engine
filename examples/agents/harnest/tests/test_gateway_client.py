"""Exercise Harnest's real A2A client against controlled Fused protocol responses."""

import asyncio
import importlib.util
from pathlib import Path

import httpx
import pytest

TARGET = "b52720d5-509a-4c0a-86a3-e9b239d65329"
BASE = "http://127.0.0.1:8080"
SOURCE = Path(__file__).parents[1] / "support/lib/fused_agents.py"
SPEC = importlib.util.spec_from_file_location("example_fused_agents", SOURCE)
CLIENT = importlib.util.module_from_spec(SPEC)
SPEC.loader.exec_module(CLIENT)


@pytest.fixture(autouse=True)
def runtime_identity(monkeypatch):
    """Use a fake Support identity; these tests must never contact a real Engine."""
    monkeypatch.setenv("FUSED_ENGINE_URL", BASE)
    monkeypatch.setenv("FUSED_AGENT_TOKEN", "fused_agent_test_only")
    monkeypatch.setenv("FUSED_AGENT_ENVIRONMENT", "development")


def card(url):
    """Describe the exact HTTP+JSON interface supported by Fused's gateway."""
    return {
        "name": "Billing",
        "description": "Fixture",
        "version": "1.0.0",
        "supportedInterfaces": [
            {"url": url, "protocolBinding": "HTTP+JSON", "protocolVersion": "1.0"}
        ],
        "capabilities": {},
        "defaultInputModes": ["text/plain"],
        "defaultOutputModes": ["text/plain"],
        "skills": [
            {
                "id": "billing",
                "name": "Billing",
                "description": "Fixture",
                "tags": ["billing"],
            }
        ],
    }


class Gateway:
    """Record network authority while simulating grant changes between requests."""

    def __init__(self, *, visible=True, status=200, origin=None):
        """Keep discovery and invocation outcomes independent to test live revocation."""
        self.visible = visible
        self.status = status
        self.origin = origin
        self.requests = []

    def handle(self, request):
        """Implement only the three routes a successful invocation should need."""
        self.requests.append(request)
        assert request.url.host == "127.0.0.1"
        assert request.headers["authorization"] == "Bearer fused_agent_test_only"
        # Discovery returns only the caller's currently approved targets.
        if request.url.path == "/v1/agents/discover":
            agents = []
            # Visibility and invocation permission may change independently in flight.
            if self.visible:
                agents.append(
                    {"id": TARGET, "name": "billing", "environment": "development"}
                )
            return httpx.Response(200, json={"agents": agents, "next_cursor": None})
        # A hostile card must be rejected before its destination receives a token.
        if request.url.path == f"/v1/agents/{TARGET}/card":
            destination = BASE + "/a2a/" + TARGET
            # This explicit override exercises a compromised or misconfigured card.
            if self.origin is not None:
                destination = self.origin
            return httpx.Response(200, json=card(destination))
        assert request.url.path == f"/a2a/{TARGET}/message:send"
        assert request.method == "POST"
        # Fused may revoke the grant after discovery but before dispatch.
        if self.status != 200:
            return httpx.Response(self.status, json={"error": "denied"})
        return httpx.Response(
            200,
            json={
                "message": {
                    "messageId": "answer",
                    "contextId": "fused_context",
                    "role": "ROLE_AGENT",
                    "parts": [{"text": "Demo invoice INV-1001 is paid: GBP 49.00."}],
                }
            },
        )


def ask(gateway):
    """Run the production helper with an in-memory HTTP transport and no external I/O."""
    return asyncio.run(
        CLIENT.ask_registered_billing(
            "Check INV-1001", transport=httpx.MockTransport(gateway.handle)
        )
    )


def test_allowed_call_uses_harnest_a2a_and_support_identity():
    """An approved target is discovered, resolved, and called through one Engine."""
    gateway = Gateway()
    assert ask(gateway) == {
        "ok": True,
        "answer": "Demo invoice INV-1001 is paid: GBP 49.00.",
    }
    assert len(gateway.requests) == 3


def test_undeclared_or_ungranted_target_is_never_called():
    """No discoverable target means no card fetch, invocation, or origin fallback."""
    gateway = Gateway(visible=False)
    assert ask(gateway)["ok"] is False
    assert len(gateway.requests) == 1


@pytest.mark.parametrize("status", [401, 403, 429, 502])
def test_runtime_denial_is_not_retried_or_exposed(status):
    """A runtime rejection remains final even after successful discovery."""
    gateway = Gateway(status=status)
    result = ask(gateway)
    assert result["ok"] is False
    assert "test_only" not in str(result)
    assert len(gateway.requests) == 3


@pytest.mark.parametrize(
    "origin", ["https://evil.example/a2a", "http://127.0.0.1:9999/a2a", BASE + "/other"]
)
def test_card_cannot_redirect_runtime_credentials(origin):
    """Changing host, port, or route must stop before sending the A2A request."""
    gateway = Gateway(origin=origin)
    assert ask(gateway)["ok"] is False
    assert len(gateway.requests) == 2


def test_remote_plaintext_engine_is_rejected_before_network(monkeypatch):
    """The demo permits HTTP only on loopback to protect its runtime identity."""
    monkeypatch.setenv("FUSED_ENGINE_URL", "http://engine.example")
    gateway = Gateway()
    assert ask(gateway)["ok"] is False
    assert gateway.requests == []
