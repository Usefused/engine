"""Give Support one fixed outbound agent dependency, never model-selected authority."""

from harnest.agent import tool
from harnest.lib.fused_agents import ask_registered_billing


@tool
async def ask_billing(question: str) -> dict:
    """Ask the registered Billing agent through Fused using Support's runtime identity."""
    return await ask_registered_billing(question)
