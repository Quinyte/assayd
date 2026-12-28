# The Google ADK example on your own cluster

The agent from [Give an agent tools](README.md), without the quickstart's scripts: assayd holds each version until it answers its question, publishes it through the gateway, and allows it one tool of the two its tool server offers.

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

## Clean up

```bash
kubectl --context "$CONTEXT" -n "$NAMESPACE" delete agent adk
kubectl --context "$CONTEXT" -n "$NAMESPACE" delete evalsuite adk-suite
kubectl --context "$CONTEXT" -n assayd-gateway delete agentgatewaybackend mcp-tools
kubectl --context "$CONTEXT" -n assayd-gateway delete deployment,service mcpserver
```

CI builds this image and runs these manifests through the gate and the gateway on every code change (`TestTheGoogleADKExampleIsGatedPublishedAndHeldToItsTools` in `test/e2e/adk_test.go`).
