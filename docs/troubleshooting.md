# Troubleshooting

This page covers common issues when installing and operating assayd. For installation steps, see [install.md](install.md).

## Quick reference

| Symptom | Cause | Fix |
|---------|-------|-----|
| Operator exits at start, last log names a kind | Gateway API or agentgateway CRDs missing | Install the CRDs (install.md §1–2) |
| `helm install` fails naming the Gateway's namespace | Namespace does not exist | Create the namespace, or use `gateway.managed: true` |
| Chart refuses to render: `gateway.servingUrl is empty` | Missing required value | Set `gateway.servingUrl` |
| `--wait` times out, operator shows `1/2` available | The `prod` profile's standby is never Ready by design | Use `profile=local`, or drop `--wait` and wait for one Ready pod |
| Anonymous requests get `404` | Listener not named `http`, or selector wrong | Fix the listener name and `allowedRoutes` selector |
| `PolicyApplyIncomplete/AuthEnforcementUnverified` | `gateway.servingUrl` reaches no listener | Set the correct URL |
| `PolicyApplyIncomplete/GatewayAuthPolicy` | Gateway admits ListenerSets or has a Gateway-level policy | Set `spec.allowedListeners` to `from: None`; remove the policy |
| `PolicyApplyIncomplete/AuthRecordNotKept` | Agent CRD predates `status.auth` | Apply the chart's CRDs (install.md §6) |
| `PolicyApplyIncomplete/ApiKeySourceEmpty` | No key set exists, or entries only under `binaryData` | Write a key set with entries under `data` |
| Key set refused, naming `assayd-api-keys` | Writer not in `admission.apiKeyWriters` | Add your identity to the value |
| EvalSuite refused, naming `assayd-evalsuite-writers` | Writer cannot `update` Agents in that namespace | Grant `update` on `agents.assayd.dev` there |
| `Registered=False/CardNameMismatch` | Card's `name` differs from Agent's name | Make them match |
| `Ready=False/ApiKeySourceEmpty` | No labelled key set, or no `data` entries | Write a key set (install.md §4) |
| Every keyed request gets `401` | Wrong hash, wrong label, or keys under `binaryData` | Check hash, label, and use `data` not `binaryData` |
| Tool route refused, naming `assayd-gateway-routes` | Writer not in `admission.toolRouteWriters`, or hostname/listener wrong | Add the writer, fix the route |
| Tool requests get `503 mcp: no backends configured` | Missing `appProtocol: agentgateway.dev/mcp` on Service | Add the `appProtocol` |

## Gateway issues

### Wrong listener name

The operator emits routes that attach to the listener named `http`. Name your listener anything else and every route reports `NoMatchingParent`, anonymous requests get `404`, and new Agents read `PolicyApplyIncomplete`.

**For a new Agent:** An API-key Agent reports `Ready=False`, reason `AuthEnforcementPending`, immediately. An `auth: none` Agent reports `Ready=True` for about four minutes, then `PolicyApplyIncomplete/AuthEnforcementUnverified`.

**For a served Agent (since chart 0.5.0):** `Ready=False`, phase `Degraded`, `PolicyApplyIncomplete/ServingRouteNotAccepted`, naming the Gateway's condition. `GovernanceSkipped` reads `AuthPolicyNotAttached` at the same time because renaming the listener also detaches `<agent>-auth`. No traffic is withdrawn. Restore the listener and it clears.

### Wrong listener selector

The listener's `allowedRoutes` must admit namespaces labelled `assayd.dev/run-namespace: "true"`. A selector that matches nothing reports `NotAllowedByListeners`.

### Gateway admits ListenerSets

If `spec.allowedListeners` is set to `Same`, `All` or any `Selector`, no new Agent is published and each reads `PolicyApplyIncomplete/GatewayAuthPolicy`. Leave it unset (the API server defaults it to `from: None`).

### Gateway-level policy attached

An `AgentgatewayPolicy` in the Gateway's namespace that targets the Gateway and could answer an anonymous request (authentication, authorization, `extAuth`, `directResponse`) holds every new Agent with `PolicyApplyIncomplete/GatewayAuthPolicy`. Remove the policy.

### `gateway.servingUrl` reaches the wrong listener

The operator sends its anonymous `401` probe to `gateway.servingUrl` with the Agent's `Host` header. A URL that reaches no listener, or one that answers `401` for some other reason (a proxy, a different auth policy), leaves every new Agent unpublished with `PolicyApplyIncomplete/AuthEnforcementUnverified` about four minutes after creation.

## API key issues

### Key set refused

The writer is not in `admission.apiKeyWriters`. Check your groups with `kubectl auth whoami`. On kind, the admin is in `kubeadm:cluster-admins`, not `system:masters`. Add your identity to the chart value.

### `ApiKeySourceEmpty` condition

No `ConfigMap` in the run namespace carries `assayd.dev/api-keys: "true"` with entries under `data`. agentgateway reads `data` only — entries under `binaryData` are ignored. The operator counts entries, not parses them, so a wrong hash or wrong group reads as present.

### Every keyed request gets `401`

Possible causes:
- No key set in the run namespace
- Keys under `binaryData` instead of `data`
- Wrong label (`assayd.dev/api-keys: "true"` is required)
- Wrong hash (hash the key's bytes with no trailing newline)

A key set with the wrong label is not listed; if it's the only one, the Agent reads `ApiKeySourceEmpty`. The wrong hash is reported by nothing.

### Keys under `binaryData` beside `data` entries

A key under `binaryData` beside any `data` entry in a labelled key set is refused but reported by nothing. Keys under `binaryData` alone read `ApiKeySourceEmpty` with a message saying so.

## EvalSuite issues

### Suite create/update refused

The `assayd-evalsuite-writers` admission policy requires `update` on `agents.assayd.dev` in the suite's namespace, namespace-wide. A grant limited to named Agents, or to `patch` only, does not count. Even metadata-only edits are judged.

### `GatesSkipped/EvalSuiteCRDAbsent`

The EvalSuite CRD is not installed. The chart ships it in `crds/`; apply them (install.md §6).

### `GatesPassed=False/EvalRecordNotKept`

The Agent CRD predates `status.eval`. Apply the chart's CRDs.

### A held candidate's cases keep running

The eval controller sends cases to the candidate's revision Service while the send predicates hold. A candidate is held when:
- It is unavailable or has no card
- It is a pinned rollback or in `failed[]`
- It is not the revision the current spec mints (while the digest can be computed)
- An `-auth` Create or Lock is recorded (with exceptions)
- An I1 hold applies

## CRD upgrade issues

### `AuthRecordNotKept`

The Agent CRD predates `status.auth`. Apply the CRDs:

```bash
kubectl apply --server-side --force-conflicts -f charts/assayd/crds/
```

Wait 30 seconds (the discovery interval), then trigger a reconcile:

```bash
kubectl annotate agent <name> assayd.dev/refresh-requested="$(date +%s)" --overwrite
```

Or restart the operator to refresh immediately.

### Path validation after upgrade

`spec.card.path` gains validation: it must start with `/`, use only unreserved characters, sub-delimiters, `:` and `@`, and be at most 1024 characters. Paths with `?`, `#`, `%`, spaces or non-ASCII bytes are refused on re-apply. Existing Agents keep working (CRD validation ratcheting) until their spec is edited.

## Tool route issues

### Route refused by admission

The `assayd-gateway-routes` policy checks:
- The writer is in `admission.toolRouteWriters` (or is the operator)
- The route names a `sectionName` (not `http`)
- The route lists hostnames that are not an Agent's

The refusal message names which rule failed.

### `503 mcp: no backends configured`

The MCP Service's port lacks `appProtocol: agentgateway.dev/mcp`. Without it, the backend reports `Accepted=True` but every request gets this error.

### `ASSAYD_GATEWAY_URL is not set` in an agent

`gateway.url` is unset, or the serving revision's Pods were rendered before it was set. The operator injects the URL only into the revision the current spec names, in a reconcile that reaches the render. Check which revision serves and what it carries:

```bash
RUN_NS=$(kubectl get ns -l assayd.dev/agent-namespace=<namespace> -o jsonpath='{.items[0].metadata.name}')
kubectl -n "$RUN_NS" get httproute <agent>-serving \
  -o jsonpath='{.spec.rules[0].backendRefs[*].name}'
kubectl -n "$RUN_NS" get deploy -l assayd.dev/agent=<agent> \
  -o custom-columns='DEPLOY:.metadata.name,URL:.spec.template.spec.containers[0].env[?(@.name=="ASSAYD_GATEWAY_URL")].value'
```

## Helm issues

### `--wait` times out under `prod` profile

The `prod` profile runs two operator replicas. Only the leader is Ready; the standby is not Ready by design (readiness is "this process is reconciling"). The Deployment stays at 1/2 available.

**Fix:** Use `profile=local`, or drop `--wait` and wait for one Ready pod:

```bash
kubectl -n assayd-system get pods \
  -l app.kubernetes.io/component=agent-operator \
  -o jsonpath='{range .items[*]}{.status.conditions[?(@.type=="Ready")].status}{"\n"}{end}' | grep -qx True && echo "Ready"
```

### CRDs not updated on `helm upgrade`

Helm never updates `crds/`. Apply them before every upgrade (install.md §6).

## Appendix: Gateway requirements

For a bring-your-own Gateway, these requirements are fixed by the operator:

1. **Name:** the chart's `gateway.name` (default: `assayd`)
2. **Listener name:** `http` — emitted routes attach to it
3. **Listener `allowedRoutes`:** must admit namespaces labelled `assayd.dev/run-namespace: "true"`
4. **`spec.allowedListeners`:** must be absent or `from: None`
5. **PodSecurity:** the Gateway namespace needs `baseline`, not `restricted` (agentgateway sets no `seccompProfile`)

The chart's `gateway.managed: true` creates a Gateway meeting all these requirements.

## Appendix: Condition reasons

| Condition | Reason | Meaning |
|-----------|--------|---------|
| `Ready=False` | `AuthEnforcementPending` | A Create or Lock is in progress |
| `Ready=False` | `ApiKeySourceEmpty` | No key set with `data` entries exists |
| `PolicyApplyIncomplete` | `AuthEnforcementUnverified` | The anonymous probe has not yet returned `401` |
| `PolicyApplyIncomplete` | `GatewayAuthPolicy` | Gateway admits ListenerSets or has a Gateway-level policy |
| `PolicyApplyIncomplete` | `AuthRecordNotKept` | The Agent CRD predates `status.auth` |
| `PolicyApplyIncomplete` | `ServingRouteNotAccepted` | The Gateway reports `Accepted=False` or `ResolvedRefs=False` on the route |
| `PolicyApplyIncomplete` | `AuthPolicyNotAttached` | The Gateway reports the `-auth` policy is not attached |
| `GovernanceSkipped` | `AuthVerifiedOnOneReplica` | One probe proves one gateway replica |
| `GovernanceSkipped` | `AuthPolicyNotAttached` | The `-auth` policy is not attached |
| `GatesSkipped` | `NoGatesDeclared` | The Agent has no `spec.gates` |
| `GatesSkipped` | `EvalSuiteCRDAbsent` | The EvalSuite CRD is not installed |
| `GatesPassed=False` | `EvalRunning` | The eval run is in progress |
| `GatesPassed=False` | `EvalFailed` | The candidate failed a case |
| `GatesPassed=False` | `EvalRecordNotKept` | The Agent CRD predates `status.eval` |
| `Registered=False` | `CardNameMismatch` | The card's `name` differs from the Agent's |
| `Registered=False` | `CardUnreachable` | The card could not be fetched |
