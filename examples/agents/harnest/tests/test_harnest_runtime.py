"""Compile and serve both real Harnest agents with a scripted, offline ADK model."""

import json
from pathlib import Path

import pytest
from fastapi.testclient import TestClient
from google.adk.models import LlmResponse
from google.adk.models.lite_llm import LiteLlm
from google.genai import types
from harnest.bundle import compile_artifact
from harnest.runtime import create_fastapi_app

ROOT = Path(__file__).parents[1]


async def scripted_model(self, llm_request, stream=False):
    """Exercise ADK's real tool loop without invoking a paid model endpoint."""
    last = llm_request.contents[-1]
    for part in last.parts:
        # A completed tool call is relayed so assertions observe its actual result.
        if part.function_response is not None:
            yield LlmResponse(
                content=types.Content(
                    role="model",
                    parts=[
                        types.Part(
                            text=json.dumps(dict(part.function_response.response))
                        )
                    ],
                )
            )
            return
    names = llm_request.tools_dict
    # Both agents must reach their own discovered business tool during this test.
    if "lookup_invoice" in names:
        call = types.FunctionCall(
            name="lookup_invoice", args={"invoice_id": "INV-1001"}
        )
    else:
        call = types.FunctionCall(
            name="ask_billing", args={"question": "Check INV-1001"}
        )
    yield LlmResponse(
        content=types.Content(role="model", parts=[types.Part(function_call=call)])
    )


@pytest.mark.parametrize("name", ["billing", "support"])
def test_compiled_native_a2a_authentication_and_tool_execution(
    name, tmp_path, monkeypatch
):
    """Verify real cards, origin denial, and model-to-tool execution on native A2A routes."""
    monkeypatch.setenv("OPENAI_MODEL", "offline-fixture")
    monkeypatch.setenv("OPENAI_BASE_URL", "https://models.example.invalid/v1")
    monkeypatch.setenv("OPENAI_API_KEY", "offline-fixture")
    monkeypatch.setenv("AGENT_ORIGIN_TOKEN", "origin-test-only")
    monkeypatch.delenv("FUSED_AGENT_TOKEN", raising=False)
    monkeypatch.setattr(LiteLlm, "generate_content_async", scripted_model)
    artifact = tmp_path / name
    compile_artifact(ROOT / name, artifact, framework="adk", bundle_selection=False)
    app = create_fastapi_app(artifact, playground_enabled=False, live_enabled=False)
    request = {
        "message": {
            "messageId": "demo-one",
            "role": "ROLE_USER",
            "parts": [{"text": "Check INV-1001"}],
        }
    }
    headers = {"Content-Type": "application/a2a+json", "A2A-Version": "1.0"}
    with TestClient(app) as client:
        public_card = client.get("/.well-known/agent-card.json")
        assert public_card.status_code == 200
        assert public_card.json()["supportedInterfaces"][0]["protocolVersion"] == "1.0"
        assert (
            client.post("/a2a/message:send", json=request, headers=headers).status_code
            == 401
        )
        headers["Authorization"] = "Bearer wrong-origin-token"
        assert (
            client.post("/a2a/message:send", json=request, headers=headers).status_code
            == 401
        )
        headers["Authorization"] = "Bearer origin-test-only"
        response = client.post("/a2a/message:send", json=request, headers=headers)
        assert response.status_code == 200, response.text
        message = response.json()["message"]
        assert message["contextId"]
        text = "".join(part.get("text", "") for part in message["parts"])
        # Billing returns real fixture data; Support must not bypass a missing runtime identity.
        if name == "billing":
            assert "paid" in text and "49.00" in text and "demo_data" in text
        else:
            assert "Fused runtime identity is not configured" in text
        monkeypatch.delenv("AGENT_ORIGIN_TOKEN")
        assert (
            client.post("/a2a/message:send", json=request, headers=headers).status_code
            == 401
        )
