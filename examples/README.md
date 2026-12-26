# assayd examples

If you are bringing your own container, follow the [guide to putting your own agent behind the gate](../docs/guides/your-own-agent.md) first. It covers A2A 1.0, building and pushing an image, digest pinning, and observing passing and held revisions.

A minimal example that shows assayd's core loop: a revision passes its EvalSuite and takes traffic; a bad revision fails and is held while the good one keeps serving.

For an agent built with a framework, that also calls tools through the gateway, see the [Google ADK example](google-adk/README.md).

## Prerequisites

- A Kubernetes cluster with:
  - The assayd chart installed (see [docs/install.md](../docs/install.md) "Path B: From a checkout")
  - Gateway API v1.0+ CRDs installed
  - agentgateway 1.5.0+ running
  - A Gateway in the assayd-gateway namespace (the chart can ship one with `gateway.enabled=true` and the quickstart values)
- `kubectl` configured with an explicit context (this example never uses the ambient context)
- `jq` (the api-key.sh script uses it to JSON-encode the key entry)

**RBAC for API keys:** The `api-key.sh` script needs these permissions beyond what a plain user has:

1. **Namespace list** (cluster-scoped): to discover the run namespace (`assayd-run-<ns>`) by label. The operator hashes long namespace names, so the script cannot concatenate the name.
2. **ConfigMap get** in the run namespace: to check if the key set exists and read its label.
3. **ConfigMap create** in the run namespace: to create the key set on first use.
4. **ConfigMap patch** in the run namespace: to append keys to an existing key set.
5. **HTTPRoute get** in the run namespace: to read the hostname from the Agent's HTTPRoute.

**Admission for API keys:** On stock kind, the admin is `kubernetes-admin` in group `kubeadm:cluster-admins`, not `system:masters`, so the chart's `assayd-api-keys` admission policy denies writes to the key ConfigMap. The Path B command in `docs/install.md` lists both `system:masters` and `kubeadm:cluster-admins`; the quickstart lists `kubeadm:cluster-admins`. For a custom install, pass the full list you intend, because the flag replaces it: `--set 'admission.apiKeyWriters.groups={system:masters,kubeadm:cluster-admins}'`.

## Files

| File | What it does |
|------|--------------|
| `echo-suite.yaml` | An EvalSuite with one case: message "hello", expect contains "echo: hello" |
| `multi-check-suite.yaml` | An EvalSuite with four cases that uses both kinds of check, `contains` and `equals`. The walkthrough below does not use it |
| `echo-agent.yaml` | An Agent running the echo responder, gated by the suite |
| `bad-revision.yaml` | A patch that changes the answer prefix so the agent fails its case |
| `api-key.sh` | Generates a random API key and writes it to the run namespace |

## Walkthrough

Set your context and namespace (the examples use `default`):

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

Wait until `GatesPassed` becomes `True` with reason `EvalPassed`:

```bash
kubectl --context "$CONTEXT" -n "$NAMESPACE" get agent echo \
  -o jsonpath='{.status.conditions[?(@.type=="GatesPassed")].status}/{.status.conditions[?(@.type=="GatesPassed")].reason}'
# Expected: True/EvalPassed
```

At this point the Agent is `Degraded` with reason `ApiKeySourceEmpty` because no API key exists yet. This is expected.

### 3. Create an API key

The gateway requires a valid API key. The key ConfigMap must be in the **run namespace** (`assayd-run-<agent-namespace>`), not the Agent's namespace.

Run the script with your context, namespace, and agent name:

```bash
./api-key.sh --context "$CONTEXT" --namespace "$NAMESPACE" --agent echo
```

The script prints the key (save it!) and a curl example. If the Agent is not yet Ready when the script runs, the hostname in that curl command may be a placeholder; step 5 reads the final hostname after the Agent is Ready.

### 4. Wait for Ready

After creating the key, wait for the Agent to become Ready:

```bash
kubectl --context "$CONTEXT" -n "$NAMESPACE" wait agent echo --for=condition=Ready --timeout=120s
```

Or check manually:

```bash
kubectl --context "$CONTEXT" -n "$NAMESPACE" get agent echo \
  -o jsonpath='{.status.conditions[?(@.type=="Ready")].status}/{.status.conditions[?(@.type=="Ready")].reason}'
# Expected: True/Serving (or similar)
```

### 5. Call the agent through the gateway

Read the hostname from the HTTPRoute (now that the Agent is Ready):

```bash
RUN_NS=$(kubectl --context "$CONTEXT" get namespace \
  -l "assayd.dev/agent-namespace=$NAMESPACE" -o jsonpath='{.items[0].metadata.name}')
HOST=$(kubectl --context "$CONTEXT" -n "$RUN_NS" get httproute echo-serving \
  -o jsonpath='{.spec.hostnames[0]}')
echo "Host: $HOST"
```

Port-forward the gateway service (the quickstart Gateway is in `assayd-gateway` namespace):

```bash
kubectl --context "$CONTEXT" -n assayd-gateway port-forward svc/assayd 8080:8080 &
```

Call the agent with the key you saved and the hostname you just read:

```bash
curl -X POST 'http://localhost:8080/message:send' \
  -H 'Content-Type: application/json' \
  -H "Host: $HOST" \
  -H 'A2A-Version: 1.0' \
  -H "Authorization: Bearer <your-key>" \
  -d '{"message":{"messageId":"1","role":"ROLE_USER","parts":[{"text":"hello"}]}}'
```

The response should be a completed task with `echo: hello` in the artifact.

### 6. Apply a bad revision

This patch changes the answer prefix so the agent's response no longer contains "echo:":

```bash
kubectl --context "$CONTEXT" -n "$NAMESPACE" apply -f bad-revision.yaml
```

The edit mints a new revision. The operator runs the suite against it and fails it. Wait for the gate to fail (this takes ~30 s while the eval runs):

```bash
kubectl --context "$CONTEXT" -n "$NAMESPACE" wait agent echo \
  --for=jsonpath='{.status.conditions[?(@.type=="GatesPassed")].reason}'=EvalFailed \
  --timeout=120s
```

Then check the condition:

```bash
kubectl --context "$CONTEXT" -n "$NAMESPACE" get agent echo \
  -o jsonpath='{.status.conditions[?(@.type=="GatesPassed")].status}/{.status.conditions[?(@.type=="GatesPassed")].reason}'
# Expected: False/EvalFailed
```

The phase should be `Held`:

```bash
kubectl --context "$CONTEXT" -n "$NAMESPACE" get agent echo -o jsonpath='{.status.phase}'
# Expected: Held
```

Meanwhile, the first revision keeps serving every request through the gateway — the bad revision never takes traffic.

## Cleanup

To revoke the key you created (without affecting other keys in the shared ConfigMap), use the JSON patch command the script printed. The command uses the **discovered** run namespace (which may be hashed for long namespace names), so copy it exactly:

```bash
# Revoke a specific key — use the EXACT command printed by api-key.sh:
# kubectl --context "<ctx>" -n "<discovered-run-ns>" patch configmap assayd-api-keys \
#   --type=json -p '[{"op":"remove","path":"/data/key-<hash>"}]'
```

To remove the resources entirely:

```bash
kubectl --context "$CONTEXT" -n "$NAMESPACE" delete agent echo
kubectl --context "$CONTEXT" -n "$NAMESPACE" delete evalsuite echo-suite
# The run namespace and its contents are deleted by the operator when no Agents reference it.
```
