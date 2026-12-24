<!--
SPDX-FileCopyrightText: 2026 Quinyte
SPDX-License-Identifier: Apache-2.0
-->

# Put your own agent behind the gate

A gated Agent must serve an [A2A 1.0](https://a2a-protocol.org/latest/specification/) card and the HTTP+JSON binding. The operator reads the card at `/.well-known/agent-card.json` and the gate sends `POST /message:send` with `A2A-Version: 1.0`. An image that only exposes a health endpoint, or an older A2A card with a top-level `url`, cannot register.

This guide uses the small responder in `test/responder` as the agent implementation. It keeps the example focused on the image and the gate. Replace the responder with your own container once you have the same contract. The contract details and failure conditions are in [`docs/agent-contract.md`](../agent-contract.md).

## Prerequisites

You need Docker with Buildx, a registry the cluster can pull anonymously (or an already configured image-pull secret), `kind`, `kubectl`, `jq`, and a checkout of assayd. The commands below use the disposable cluster created by `make quickstart`. Run them from the repository root.

Choose a globally unique image name. The registry must be reachable from the kind nodes. The examples below use GHCR. A private registry is outside this guide's scope.

```bash
export IMAGE=ghcr.io/<your-org>/assayd-echo
export CLUSTER=assayd-own-agent
```

## 1. Build and push the image

Build the responder for the architectures your cluster may use and push it directly to the registry. The Dockerfile uses a non-root user and a read-only-compatible binary, matching the Agent runtime security context.

```bash
docker buildx build \
  --platform linux/amd64,linux/arm64 \
  --file test/responder/Dockerfile \
  --tag "${IMAGE}:$(git rev-parse --short HEAD)" \
  --push .
```

The Agent CRD rejects a tag-only image. Read the manifest digest after the push and retain the complete `sha256:` value.

```bash
export IMAGE_DIGEST="$(docker buildx imagetools inspect "${IMAGE}:$(git rev-parse --short HEAD)" \
  --format '{{json .Manifest.Digest}}' | tr -d '"')"
export IMAGE_REF="${IMAGE}@${IMAGE_DIGEST}"
printf '%s\n' "${IMAGE_REF}"
```

The output must look like `<registry>/<repository>@sha256:<64 lowercase hex characters>`. Do not copy a digest from a different build. `imagePullPolicy` is `Always`, so every revision must be pullable from the registry when a Pod starts.

## 2. Start the quickstart cluster

Create a fresh cluster and install the Gateway, operator, and its example dependencies.

```bash
CLUSTER="${CLUSTER}" make quickstart
export KUBECONFIG="${TMPDIR:-/tmp}/assayd-quickstart-${CLUSTER}/kubeconfig"
export CONTEXT="kind-${CLUSTER}"
kubectl --context "$CONTEXT" cluster-info
```

`make quickstart` applies the checked-in echo example. Use a separate namespace for this walkthrough so that its Agent name and route are unambiguous.

```bash
export NAMESPACE=own-agent
kubectl --context "$CONTEXT" create namespace "$NAMESPACE"
```

## 3. Define the suite and Agent

The suite must exist before the Agent. This case exercises the responder's A2A `SendMessage` implementation and expects the stable artifact text.

```bash
cat > /tmp/own-agent-suite.yaml <<'YAML'
apiVersion: assayd.dev/v1alpha1
kind: EvalSuite
metadata:
  name: own-agent-suite
spec:
  dataset:
    cases:
      - id: echo-hello
        message: hello
        expect:
          contains: "echo: hello"
YAML
kubectl --context "$CONTEXT" -n "$NAMESPACE" apply -f /tmp/own-agent-suite.yaml
```

Set `AGENT_NAME` to the Agent metadata name. The responder uses that value in its card, and the operator requires the card name to match. Replace `IMAGE_REF` with the digest from step 1.

```bash
cat > /tmp/own-agent.yaml <<YAML
apiVersion: assayd.dev/v1alpha1
kind: Agent
metadata:
  name: own-echo
spec:
  runtime:
    image: ${IMAGE_REF}
    env:
      - name: AGENT_NAME
        value: own-echo
  gates:
    - evalSuiteRef: own-agent-suite
YAML
kubectl --context "$CONTEXT" -n "$NAMESPACE" apply -f /tmp/own-agent.yaml
```

Watch the first revision. It is held while the EvalSuite runs, then promoted when the verdict passes.

```bash
kubectl --context "$CONTEXT" -n "$NAMESPACE" get agent own-echo -w
kubectl --context "$CONTEXT" -n "$NAMESPACE" get agent own-echo \
  -o jsonpath='{.status.conditions[?(@.type=="GatesPassed")].status}/{.status.conditions[?(@.type=="GatesPassed")].reason}'; echo
# Expected: True/EvalPassed
```

The quickstart needs an API key before the gateway route becomes Ready. Create one with the repository helper, then wait for the Agent.

```bash
./examples/api-key.sh --context "$CONTEXT" --namespace "$NAMESPACE" --agent own-echo
kubectl --context "$CONTEXT" -n "$NAMESPACE" wait agent own-echo --for=condition=Ready --timeout=120s
```

## 4. Call the passing revision

Read the route hostname from the run namespace, then port-forward the quickstart gateway.

```bash
RUN_NS=$(kubectl --context "$CONTEXT" get namespace \
  -l "assayd.dev/agent-namespace=$NAMESPACE" -o jsonpath='{.items[0].metadata.name}')
HOST=$(kubectl --context "$CONTEXT" -n "$RUN_NS" get httproute own-echo-serving \
  -o jsonpath='{.spec.hostnames[0]}')
kubectl --context "$CONTEXT" -n assayd-gateway port-forward svc/assayd 18080:8080 >/tmp/own-agent-port-forward.log 2>&1 &
PORT_FORWARD_PID=$!
trap 'kill "$PORT_FORWARD_PID" 2>/dev/null || true' EXIT
sleep 2
```

Use the key printed by `api-key.sh` in place of `<your-key>`.

```bash
curl --fail-with-body -sS -X POST 'http://127.0.0.1:18080/message:send' \
  -H 'Content-Type: application/json' \
  -H "Host: $HOST" \
  -H 'A2A-Version: 1.0' \
  -H 'Authorization: Bearer <your-key>' \
  -d '{"message":{"messageId":"guide-pass-1","role":"ROLE_USER","parts":[{"text":"hello"}]}}' | jq .
```

The response is a completed task whose artifact contains `echo: hello`. This request goes through the gateway and reaches the currently serving, passing revision.

## 5. Hold a bad revision

Change only the responder's answer prefix. The new image is still pullable and its card still registers, so a failing gate is distinguishable from an image or card failure.

```bash
python3 - <<'PY'
from pathlib import Path
p = Path('/tmp/own-agent.yaml')
s = p.read_text()
needle = "      - name: AGENT_NAME\n        value: own-echo\n"
addition = needle + "      - name: ANSWER_PREFIX\n        value: \"wrong: \"\n"
if needle not in s:
    raise SystemExit("AGENT_NAME entry not found")
p.write_text(s.replace(needle, addition, 1))
PY
kubectl --context "$CONTEXT" -n "$NAMESPACE" apply -f /tmp/own-agent.yaml
kubectl --context "$CONTEXT" -n "$NAMESPACE" wait agent own-echo \
  --for=jsonpath='{.status.conditions[?(@.type=="GatesPassed")].reason}'=EvalFailed --timeout=120s
```

Check both the gate and the phase.

```bash
kubectl --context "$CONTEXT" -n "$NAMESPACE" get agent own-echo \
  -o jsonpath='{.status.conditions[?(@.type=="GatesPassed")].status}/{.status.conditions[?(@.type=="GatesPassed")].reason}'; echo
# Expected: False/EvalFailed
kubectl --context "$CONTEXT" -n "$NAMESPACE" get agent own-echo \
  -o jsonpath='{.status.phase}'; echo
# Expected: Held
```

Call the same gateway URL again. It still returns a completed task containing `echo: hello`, which demonstrates that the failed candidate did not take traffic while the previous revision remained served.

## Cleanup

```bash
kill "$PORT_FORWARD_PID" 2>/dev/null || true
kubectl --context "$CONTEXT" -n "$NAMESPACE" delete agent own-echo
kubectl --context "$CONTEXT" -n "$NAMESPACE" delete evalsuite own-agent-suite
CLUSTER="$CLUSTER" make quickstart-clean
```

For the complete card, port, security-context, and A2A requirements, see [`docs/agent-contract.md`](../agent-contract.md). The checked-in [echo example](../../examples/README.md) is the shorter path when you want to use the already-published image.
