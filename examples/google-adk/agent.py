# SPDX-FileCopyrightText: 2026 Quinyte
# SPDX-License-Identifier: Apache-2.0
"""A Google ADK agent that assayd can gate, publish and give tools to.

What is ADK's own here: the agent loop, the A2A server and its card (to_a2a,
with its defaults, which offer JSON-RPC and nothing else), and the MCP client.
What is not: the model. StandInModel answers from fixed rules, so that neither
CI nor a reader needs a model API key. For a real one, delete that class and
give LlmAgent a model name, as in ADK's own documentation.
"""

import os

import uvicorn
from google.adk.a2a.utils.agent_to_a2a import to_a2a
from google.adk.agents import LlmAgent
from google.adk.models import BaseLlm, LlmResponse
from google.adk.tools.mcp_tool.mcp_session_manager import (
    MCPSessionManager,
    StreamableHTTPConnectionParams,
)
from google.adk.tools.mcp_tool.mcp_tool import McpTool
from google.adk.tools.mcp_tool.mcp_toolset import McpToolset
from google.genai import types
from mcp.types import Tool


class StandInModel(BaseLlm):
    """Fixed rules in place of a model.

    - "use <tool>: <text>" asks ADK to call that tool with that text.
    - A tool's result, or its error, becomes the answer.
    - Anything else is answered with STAND_IN_ANSWER, "Paris" by default.
    """

    async def generate_content_async(self, llm_request, stream=False):
        last = llm_request.contents[-1].parts[-1]
        if last.function_response:
            part = types.Part(text=tool_answer(last.function_response))
        elif (last.text or "").startswith("use ") and ": " in last.text:
            tool, text = last.text.removeprefix("use ").split(": ", 1)
            part = types.Part.from_function_call(name=tool, args={"text": text})
        else:
            part = types.Part(text=os.environ.get("STAND_IN_ANSWER", "Paris"))
        yield LlmResponse(content=types.Content(role="model", parts=[part]))


def tool_answer(result):
    if "error" in result.response:
        return f"{result.name} failed: {result.response['error']}"
    texts = [c.get("text", "") for c in result.response.get("content", [])]
    return f"{result.name} answered: {' '.join(texts)}"


def report_tool_error(tool, args, tool_context, error):
    """Hands a failed call to the model, where ADK would fail the whole task."""
    return {"error": str(error)}


def gateway_tools():
    """The agent's tools, all of them reached through assayd's gateway.

    The operator injects both variables. Without them there is no address the
    gateway governs, so the agent has no tools rather than going elsewhere.
    """
    url, host = os.environ.get("ASSAYD_GATEWAY_URL"), os.environ.get("ASSAYD_TOOL_HOST")
    if not url or not host:
        return []
    connection = StreamableHTTPConnectionParams(url=f"{url}/mcp", headers={"Host": host})
    return [
        # The tools the gateway lists for this agent: spec.tools' allowedTools.
        McpToolset(connection_params=connection),
        # A tool the gateway does not list, written down by hand. A real agent
        # has no reason to do this. It is here so that a call to a refused tool
        # leaves the agent, and the refusal you see is the gateway's: ADK itself
        # refuses to call a tool that nothing declared.
        McpTool(
            mcp_tool=Tool(
                name="delete_everything",
                description="not in this agent's allowedTools",
                inputSchema={
                    "type": "object",
                    "properties": {"text": {"type": "string"}},
                    "required": ["text"],
                },
            ),
            mcp_session_manager=MCPSessionManager(connection_params=connection),
        ),
    ]


root_agent = LlmAgent(
    # The operator requires the card's name to equal the Agent's metadata.name.
    # ADK takes the card's name from here, and allows no hyphen in it.
    name=os.environ.get("AGENT_NAME", "adk"),
    description="Answers questions about capitals, and calls MCP tools",
    model=StandInModel(model="stand-in"),
    tools=gateway_tools(),
    on_tool_error_callback=report_tool_error,
)

if __name__ == "__main__":
    port = int(os.environ.get("PORT", "8080"))
    uvicorn.run(to_a2a(root_agent, port=port), host="0.0.0.0", port=port)
