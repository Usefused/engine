"""Verify Support fails closed before network I/O when it has no runtime identity."""

import asyncio


def test_missing_runtime_identity_is_not_an_anonymous_call(tools, monkeypatch):
    """A registered dependency alone must never authorize a remote request."""
    monkeypatch.delenv("FUSED_AGENT_TOKEN", raising=False)
    assert asyncio.run(tools["ask_billing"]("Check INV-1001")) == {
        "ok": False,
        "error": "Fused runtime identity is not configured.",
    }
