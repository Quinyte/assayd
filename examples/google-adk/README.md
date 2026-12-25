# A Google ADK agent behind the gate and the gateway

An agent built with [Google's Agent Development Kit](https://github.com/google/adk-python), served by ADK's own A2A server with its default settings. assayd holds each version until it answers an eval suite, publishes it through the gateway, and allows it one tool of the two its tool server offers.

No model API key is needed. A stand-in model with fixed rules answers, so the same run works in CI and on your laptop.

| File | What it is |
|------|------------|
| `agent.py` | The agent: ADK's loop, A2A server and MCP client, and the stand-in model |
| `Dockerfile`, `requirements.in`, `requirements.txt` | Its image, with every dependency pinned by hash |
| `suite.yaml` | The eval suite: one question with a known answer |
| `agent.yaml` | The Agent: gated on the suite, allowed the tool `echo_text` |
| `bad-revision.yaml` | The same Agent with a wrong answer |
| `tool-server.yaml` | This repository's test MCP server, with `echo_text` and `delete_everything` |

## Before you start

- assayd installed from a checkout with a managed Gateway ([install guide, Path B](../../docs/install.md#path-b-from-a-checkout-managed-gateway)). That install also sets the address agents send tool calls to.
- A registry you can push to and your cluster can pull from. An Agent's image is always pulled, by digest, so an image loaded into the cluster by hand is not used.
- `docker`, `kubectl`, `jq` and `curl`.

Run the commands from the repository root, in one shell:

```bash
export CONTEXT=<your-context>
export NAMESPACE=default
export REGISTRY=<your-registry>
```

## 1. Build and push the two images

```bash
docker build -t "$REGISTRY/assayd-adk:example" examples/google-adk
docker push "$REGISTRY/assayd-adk:example"
docker build -t "$REGISTRY/assayd-mcpserver:example" -f test/mcpserver/Dockerfile .
docker push "$REGISTRY/assayd-mcpserver:example"

AGENT_IMAGE=$(docker inspect --format '{{index .RepoDigests 0}}' "$REGISTRY/assayd-adk:example")
TOOL_IMAGE=$(docker inspect --format '{{index .RepoDigests 0}}' "$REGISTRY/assayd-mcpserver:example")
echo "$AGENT_IMAGE" "$TOOL_IMAGE"
```

Both must end in `@sha256:` and 64 characters.

## 2. Run the tool server and approve it

```bash
sed "s|TOOL_IMAGE$|$TOOL_IMAGE|" examples/google-adk/tool-server.yaml |
  kubectl --context "$CONTEXT" apply -f -
```

Then create the Backend `mcp-tools` as [Approving a tool Backend](../../docs/install.md#approving-a-tool-backend) describes. Its example already points at this server. assayd sends tool calls only to a Backend that an administrator approved.

## 3. Gate the first version

```bash
kubectl --context "$CONTEXT" -n "$NAMESPACE" apply -f examples/google-adk/suite.yaml
sed "s|AGENT_IMAGE$|$AGENT_IMAGE|" examples/google-adk/agent.yaml |
  kubectl --context "$CONTEXT" -n "$NAMESPACE" apply -f -
kubectl --context "$CONTEXT" -n "$NAMESPACE" wait agent adk --for=condition=GatesPassed --timeout=300s
```

The operator reads the card ADK serves, sends the suite's question over A2A's JSON-RPC binding, which is the only one ADK offers by default, and publishes the agent once the answer passes.

## 4. Call it through the gateway

```bash
examples/api-key.sh --context "$CONTEXT" --namespace "$NAMESPACE" --agent adk
export KEY=<the key it printed>
kubectl --context "$CONTEXT" -n "$NAMESPACE" wait agent adk --for=condition=Ready --timeout=120s
kubectl --context "$CONTEXT" -n "$NAMESPACE" wait agent adk --for=condition=ToolPolicyApplied --timeout=120s
```

The `curl` command that script prints is for an HTTP+JSON agent. This one takes JSON-RPC, at `/`:

```bash
RUN_NS=$(kubectl --context "$CONTEXT" get namespace \
  -l "assayd.dev/agent-namespace=$NAMESPACE" -o jsonpath='{.items[0].metadata.name}')
HOST=$(kubectl --context "$CONTEXT" -n "$RUN_NS" get httproute adk-serving -o jsonpath='{.spec.hostnames[0]}')
kubectl --context "$CONTEXT" -n assayd-gateway port-forward svc/assayd 8080:8080 >/dev/null &

ask() {
  jq -n --arg text "$1" '{jsonrpc: "2.0", id: 1, method: "SendMessage", params: {message:
      {messageId: "1", role: "ROLE_USER", parts: [{text: $text}]}}}' |
    curl -sS http://localhost:8080/ -H "Host: $HOST" -H "Authorization: Bearer $KEY" \
      -H 'Content-Type: application/json' -H 'A2A-Version: 1.0' --data @- |
    jq -r '.result.task.artifacts[0].parts[0].text // .'
}

ask 'What is the capital of France?'
# Paris
ask 'use echo_text: hello'
# echo_text answered: echo: hello
ask 'use delete_everything: x'
# delete_everything failed: MCP tool execution failed: unknown resource
```

`unknown resource` is the gateway refusing the call: `agent.yaml` allows `echo_text` only. The tool server never saw it.

## 5. Hold a bad version

```bash
sed "s|AGENT_IMAGE$|$AGENT_IMAGE|" examples/google-adk/bad-revision.yaml |
  kubectl --context "$CONTEXT" -n "$NAMESPACE" apply -f -
kubectl --context "$CONTEXT" -n "$NAMESPACE" wait agent adk --timeout=300s \
  --for=jsonpath='{.status.conditions[?(@.type=="GatesPassed")].reason}'=EvalFailed
ask 'What is the capital of France?'
# Paris
```

The new version answers Lyon, so it is held, and the first one keeps answering.

## Use a real model

In `agent.py`, delete `StandInModel` and give `LlmAgent` a model that ADK supports. Delete the hand-written `delete_everything` tool too: it is there only so that you can watch the gateway refuse it. Pass the model's API key from a Secret, through `spec.runtime.env`, and write suite cases that hold however the model words its answer.

After you change `requirements.in`, run the command at the top of `requirements.txt` in this directory to pin it again.

## What to know

- **An eval case can't use a tool on the first version.** The operator creates the tool route after the first version is published ([#317](https://github.com/Quinyte/assayd/issues/317)). Until then ADK logs that the tools failed to load, and answers without them.
- **The card can change without a new version.** ADK lists the agent's tools in its card, and builds the card once, when the process starts. The first version starts before it has a tool route, so its card leaves out `echo_text`. After its Pod restarts, the card has it, and the operator reports [`CardDrifted`](../../docs/reference/conditions.md#carddrifted). That is a report: the agent keeps serving.
- **ADK's names allow no hyphen.** The operator requires the card's name to equal the Agent's `metadata.name`, and ADK takes it from the agent's name, so pick an Agent name with no hyphen that starts with a letter.
- **The gateway governs the calls sent through it.** Nothing stops an agent from calling a tool server directly. See [the agent contract](../../docs/agent-contract.md#calling-an-mcp-tool).

## Clean up

```bash
kubectl --context "$CONTEXT" -n "$NAMESPACE" delete agent adk
kubectl --context "$CONTEXT" -n "$NAMESPACE" delete evalsuite adk-suite
kubectl --context "$CONTEXT" -n assayd-gateway delete agentgatewaybackend mcp-tools
kubectl --context "$CONTEXT" -n assayd-gateway delete deployment,service mcpserver
```

CI builds this image and runs these manifests through the gate and the gateway on every code change (`TestTheGoogleADKExampleIsGatedPublishedAndHeldToItsTools` in `test/e2e/adk_test.go`).
