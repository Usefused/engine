"""Declare the Support agent; Harnest discovers its instructions and tools."""

from harnest.agent import Agent
from harnest.model import LiteLLMModel

root_agent = Agent(
    name="support",
    description="Answers support questions and delegates invoice questions to Billing through Fused.",
    history="session",
    model=LiteLLMModel.from_openai_environment(timeout=20, num_retries=0),
)
