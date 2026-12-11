"""Declare the Billing agent; Harnest discovers its instructions and tools."""

from harnest.agent import Agent
from harnest.model import LiteLLMModel

root_agent = Agent(
    name="billing",
    description="Looks up sample invoices and explains their payment status.",
    history="session",
    model=LiteLLMModel.from_openai_environment(timeout=20, num_retries=0),
)
