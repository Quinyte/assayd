# Give an agent tools

An agent built with [Google's Agent Development Kit](https://github.com/google/adk-python) (ADK), and a tool server with two tools. The agent may use one of them. When it calls the other, the gateway refuses.

Run every command from the repository's root. If you have not run the quickstart yet, that comes first:

```bash
make quickstart
```

No model API key is needed: a stand-in for the model, with fixed rules, picks the tools.

## 1. Start the tool server

```bash
./examples/google-adk/tool-server.sh
```

This builds a small [MCP](https://modelcontextprotocol.io) server, starts it in the cluster, and approves it. The gateway sends an agent's tool calls only to servers that an administrator approved. On your own machine, that is you.

## 2. Run the agent

```bash
./examples/try.sh examples/google-adk
```

The first run downloads ADK, so give it a minute or two. It ends with the agent's answer:

```text
    passed: 1/1 right
==> asking it through the gateway: What is the capital of France?
    Paris
```

If you ran this agent before, from [the page before this one](../README.md), the first line is `this version already serves: assayd checked it before it took over`.

## 3. Have it use a tool

Ask for the tool it may use:

```bash
./examples/try.sh examples/google-adk "use echo_text: hello"
```

```text
    echo_text answered: echo: hello
```

Then ask for the other one:

```bash
./examples/try.sh examples/google-adk "use delete_everything: x"
```

```text
    delete_everything failed: MCP tool execution failed: unknown resource
```

`unknown resource` is the gateway refusing the call. The agent did send it, and the tool server never saw it.

## 4. Allow the other tool

What the agent may use is a list at the end of [`agent.yaml`](agent.yaml). Add a line below `- echo_text`, lined up with it:

```yaml
      allowedTools:
        - echo_text
        - delete_everything
```

Ask again. Do not worry about the name: this tool deletes nothing.

```bash
./examples/try.sh examples/google-adk "use delete_everything: x"
```

```text
    passed: 1/1 right
==> asking it through the gateway: use delete_everything: x
    delete_everything answered: deleted nothing, as promised
```

A change to the list is a new version of the agent, so assayd asked it the question in `agent.yaml` before it took over. It was asked with the old list, though: see [What to know](#what-to-know). Take the line out and run it again, and the tool is refused again.

## The files

| File | What it is |
|---|---|
| [`agent.py`](agent.py) | The agent, and the stand-in for the model |
| [`agent.yaml`](agent.yaml) | The question it has to answer correctly, and the tools it may use |
| [`Dockerfile`](Dockerfile), [`requirements.in`](requirements.in), [`requirements.txt`](requirements.txt) | How to package it, with every dependency pinned by hash |
| [`tool-server.yaml`](tool-server.yaml) | The tool server. Its code is this repository's [test MCP server](../../test/mcpserver/main.go) |
| [`tool-backend.yaml`](tool-backend.yaml) | The name that agents use for the tool server |
| [`tool-server.sh`](tool-server.sh) | Starts the tool server on the quickstart's cluster and approves it |
| [`own-cluster.md`](own-cluster.md) | The same example on your own cluster, step by step |
| [`bad-revision.yaml`](bad-revision.yaml) | A version that gets the question wrong, for `own-cluster.md` |

## Use a real model

1. In `agent.py`, delete `StandInModel` and give `LlmAgent` a model that ADK supports.
2. Delete the `McpTool` for `delete_everything` too. It is there only so that you can watch the gateway refuse it.
3. Give the agent the model's API key [from a Secret](../my-agent/README.md#give-it-a-secret).
4. Write questions in `agent.yaml` that hold however the model words its answer.

After you change `requirements.in`, run the command at the top of `requirements.txt` in this folder to pin it again.

## Go further

- **Your own tool server.** Run it in the cluster, and give agents a name for it with a file like `tool-backend.yaml`. [Approving a tool Backend](../../docs/install.md#approving-a-tool-backend) has the rules.
- **More than one tool server.** Give each its own entry under `tools` in `agent.yaml`. All but one need a `hostPrefix`, and the agent opens one connection for each. [Several tool servers](../../docs/install.md#several-tool-servers-for-one-agent) shows how.
- **Check who calls a tool.** As it stands, anything in the cluster that knows the agent's tool address can use the agent's tools. With `callerAuth: ServiceAccountToken` the gateway accepts only the agent itself. The agent has to send a token, so its code changes too. [Checking who calls a tool](../../docs/install.md#checking-who-calls-a-tool) shows how.

## What to know

- **The first version is asked its questions with its own tools. A later one is asked with the old list, for a tool server the agent already uses.** So when you add a line to `allowedTools`, let that version pass first, and add a question that needs the tool after that. A tool server you add under a `hostPrefix` is there from the first question. [Evals and tools](../../docs/install.md#evals-and-tools) has the details.
- **A version can call its tools before it has passed**, because its questions may need them. A first version whose tool server is not approved is not asked anything: it waits, and the Agent says `EvalWaitingForTools`.
- **The card can change without a new version.** ADK lists the agent's tools in its card, and builds the card once, when the process starts. If the gateway's list differs from the one it saw then, for example because you allowed another tool, the card changes when its Pod restarts, and the operator reports [`CardDrifted`](../../docs/reference/conditions.md#carddrifted). That is a report: the agent keeps serving.
- **ADK's names allow no hyphen.** The operator requires the card's name to equal the Agent's `metadata.name`, and ADK takes it from the agent's name, so pick an Agent name with no hyphen that starts with a letter.
- **The gateway governs the calls sent through it.** Nothing stops an agent from calling a tool server directly. See [the agent contract](../../docs/agent-contract.md#calling-an-mcp-tool).

## Clean up

This deletes the cluster and its image registry:

```bash
make quickstart-clean
```

The images you built stay in Docker, as `localhost:5001/adk:dev` and `localhost:5001/assayd-mcpserver:dev`. The port can be a later one, up to 5010, if 5001 was taken. Remove each with `docker rmi`.
