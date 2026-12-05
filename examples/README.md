# assayd examples

A minimal example that shows assayd's core loop: a revision passes its EvalSuite and takes traffic; a bad revision fails and is held while the good one keeps serving.

## Prerequisites

- A Kubernetes cluster with:
  - The assayd chart installed (`helm install assayd charts/assayd`)
  - Gateway API v1.0+ CRDs installed
  - agentgateway 1.5.0+ running
  - A Gateway in the assayd namespace (the chart can ship one with `gateway.enabled=true`)
- `kubectl` configured with an explicit context (this example never uses the ambient context)

The quickstart (`hack/quickstart.sh`, issue #193) will set all of this up. Until it exists, you can provision a cluster manually or use `hack/e2e.sh` as a reference.

## Files

| File | What it does |
|------|--------------|
| `echo-suite.yaml` | An EvalSuite with one case: message "hello", expect contains "echo: hello" |
| `echo-agent.yaml` | An Agent running the echo responder, gated by the suite |
| `bad-revision.yaml` | A patch that changes the answer prefix so the agent fails its case |
| `api-key.sh` | Generates a random API key and writes it to a labelled ConfigMap |

## Walkthrough

Set your context and namespace (the examples use `default` and a context you create):

```bash
export CONTEXT=<your-context>
export NAMESPACE=default
```

### 1. Create the EvalSuite

The suite must exist before the Agent, or the operator cannot evaluate the first revision.

```bash
kubectl --context "$CONTEXT" -n "$NAMESPACE" apply -f echo-suite.yaml
```

### 2. Create the Agent

```bash
kubectl --context "$CONTEXT" -n "$NAMESPACE" apply -f echo-agent.yaml
```

The operator holds the first revision while the eval runs (~30 s), then promotes it on a Passed verdict. Watch it converge:

```bash
kubectl --context "$CONTEXT" -n "$NAMESPACE" get agent echo -w
```

Wait until the Agent reads `Serving`. Then check the conditions:

```bash
kubectl --context "$CONTEXT" -n "$NAMESPACE" get agent echo -o yaml | grep -A 20 'conditions:'
```

You should see `GatesPassed=True` with reason `EvalPassed`.

### 3. Create an API key

The gateway requires a valid API key. Run the script with your context and namespace:

```bash
./api-key.sh --context "$CONTEXT" --namespace "$NAMESPACE"
```

The script prints the key (save it!) and a ready curl command.

### 4. Call the agent through the gateway

If you've port-forwarded the gateway service:

```bash
kubectl --context "$CONTEXT" -n assayd port-forward svc/assayd-gateway 8080:8080 &
```

Then use the curl command the script printed. The response should be a completed task with `echo: hello` in the artifact.

### 5. Apply a bad revision

This patch changes the answer prefix so the agent's response no longer contains "echo:":

```bash
kubectl --context "$CONTEXT" -n "$NAMESPACE" apply -f bad-revision.yaml
```

The edit mints a new revision. The operator runs the suite against it and fails it. Watch the Agent:

```bash
kubectl --context "$CONTEXT" -n "$NAMESPACE" get agent echo -o yaml | grep -A 5 'type: GatesPassed'
```

You should see `GatesPassed=False` with reason `EvalFailed`, and the phase should be `Held`. Meanwhile, the first revision keeps serving every request through the gateway — the bad revision never takes traffic.

## Cleanup

```bash
kubectl --context "$CONTEXT" -n "$NAMESPACE" delete agent echo
kubectl --context "$CONTEXT" -n "$NAMESPACE" delete evalsuite echo-suite
kubectl --context "$CONTEXT" -n "$NAMESPACE" delete configmap assayd-api-keys
```
