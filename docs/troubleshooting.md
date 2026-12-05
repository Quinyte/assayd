# Troubleshooting

This page covers common issues when installing and operating assayd. For installation steps, see [install.md](install.md).

## Quick reference

| Symptom | Cause | Fix |
|---------|-------|-----|
| Operator exits at start, last log names a kind | Gateway API or agentgateway CRDs missing | Install the CRDs (install.md §1–2) |
| `helm install` fails naming the Gateway's namespace | Namespace does not exist | Create the namespace, or use `gateway.managed: true` (checkout only) |
| Chart refuses to render: `gateway.servingUrl is empty` | Missing required value | Set `gateway.servingUrl` |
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

### Gateway admits ListenerSets or has a Gateway-level policy

**What the operator does:** before crediting an API-key policy, it checks whether a Gateway-level policy could have answered the anonymous `401` instead. If `spec.allowedListeners` admits ListenerSets (`Same`, `All`, or any `Selector`), or if a policy in the Gateway's namespace targets the Gateway and could answer (authentication, authorization, etc.), the operator holds API-key Agents with `PolicyApplyIncomplete/GatewayAuthPolicy`.

**What it does NOT hold:** `auth: none` Agents are published at once—they have no policy to verify. Read the condition message for details; the operator names which check it failed.

### `gateway.servingUrl` reaches the wrong target

The operator sends its anonymous `401` probe to `gateway.servingUrl` with the Agent's `Host` header. A URL that reaches no listener, or one that independently answers `401` (a proxy, another auth policy, or the wrong Gateway), leaves new Agents unpublished with `PolicyApplyIncomplete/AuthEnforcementUnverified` about four minutes after creation.

**Limitation:** A URL that reaches something that answers `401` on its own can be credited as if the Agent's policy answered. The operator checks the Gateway's status but cannot distinguish which component returned the `401` (`authtxn.go` ~1359–1375). If in doubt, check the operator logs and the Gateway's status directly.

## API key issues

### Key set refused

The writer is not in `admission.apiKeyWriters`. Check your groups with `kubectl auth whoami`. On kind, the admin is in `kubeadm:cluster-admins`, not `system:masters`. Add your identity to the chart value.

### `ApiKeySourceEmpty` condition

No `ConfigMap` in the run namespace carries `assayd.dev/api-keys: "true"` with entries under `data`. agentgateway reads `data` only—entries under `binaryData` are ignored. The operator counts entries, not parses them, so a wrong hash or wrong group reads as present.

### Every keyed request gets `401`

Possible causes:
- No key set in the run namespace
- Keys under `binaryData` instead of `data`
- Wrong label (`assayd.dev/api-keys: "true"` is required)
- Wrong hash (hash the key's bytes with no trailing newline)
- Duplicate key across multiple `ConfigMap`s (agentgateway calls this undefined)

A key set with the wrong label is not listed; if it's the only one, the Agent reads `ApiKeySourceEmpty`. The wrong hash is reported by nothing.

### Keys under `binaryData` beside `data` entries

A key under `binaryData` beside any `data` entry in a labelled key set is refused but reported by nothing. Keys under `binaryData` alone read `ApiKeySourceEmpty` with a message saying so.

### Key propagation delay

agentgateway reads key sets live. A new key takes effect within seconds to two minutes. The e2e allows up to two minutes.

## EvalSuite issues

### Suite create/update refused

The `assayd-evalsuite-writers` admission policy requires `update` on `agents.assayd.dev` in the suite's namespace, namespace-wide. A grant limited to named Agents, or to `patch` only, does not count. Even metadata-only edits are judged.

**GitOps controllers:** Argo CD, Flux, or similar controllers that apply suites need `update` on `agents.assayd.dev` in every namespace they apply one to.

**Foreground delete:** The garbage collector removes a suite's finalizer to finish a foreground delete. This passes where `kube-controller-manager` runs with `--use-service-account-credentials` (kubeadm's default). Where it does not, a foreground delete of a suite stalls.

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

Wait the configurable `evalSuiteCheckInterval` (default 30 s), then trigger a reconcile:

```bash
kubectl annotate agent -n <namespace> <name> assayd.dev/refresh-requested="$(date +%s)" --overwrite
```

Or restart the operator to refresh immediately.

### Path validation after upgrade

`spec.card.path` gains validation: it must start with `/`, use only unreserned characters, sub-delimiters, `:` and `@`, and be at most 1024 characters. Paths with `?`, `#`, `%`, spaces or non-ASCII bytes are refused on re-apply. Existing Agents keep working (CRD validation ratcheting preserves stored values that no longer pass) until their spec is edited.

### Legacy CRD defaults and pruning

An Agent CRD from before the API-key slice still defaults `auth` to `oauth` and refuses `apikey`. Apply the new CRDs; `--server-side --force-conflicts` overwrites fields the previous install set.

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
kubectl -n "${RUN_NS}" get httproute <agent>-serving \
  -o jsonpath='{.spec.rules[0].backendRefs[*].name}'
kubectl -n "${RUN_NS}" get deploy -l assayd.dev/agent=<agent> \
  -o custom-columns='DEPLOY:.metadata.name,URL:.spec.template.spec.containers[0].env[?(@.name=="ASSAYD_GATEWAY_URL")].value'
```

## Helm issues

### CRDs not updated on `helm upgrade`

Helm never updates `crds/`. Apply them before every upgrade (install.md §6).

## Served route status

### Route status is read only during transactions

The operator reads a route's `Accepted` and `ResolvedRefs` status only while a Create or Lock transaction is in flight. A served Agent with no transaction in the slot re-derives route status on each pass, but reads only what agentgateway's default controller name writes. If you run agentgateway's controller under another name, served-route status is not read (#175).

## Appendix: Gateway requirements

For a bring-your-own Gateway, these requirements are fixed by the operator:

1. **Name:** the chart's `gateway.name` (default: `assayd`)
2. **Listener name:** `http` — emitted routes attach to it
3. **Listener `allowedRoutes`:** must admit namespaces labelled `assayd.dev/run-namespace: "true"`
4. **`spec.allowedListeners`:** must be absent or `from: None`
5. **PodSecurity:** the Gateway namespace needs `baseline`, not `restricted` (agentgateway sets no `seccompProfile`)

The chart's `gateway.managed: true` (checkout only, not chart 0.5.0) creates a Gateway meeting all these requirements.

## Appendix: Condition reasons

**Read the condition message.** The table below gives common meanings; the actual message often has more detail.

| Condition | Reason | Meaning |
|-----------|--------|---------|
| `Ready=False` | `AuthEnforcementPending` | A Create or Lock is in progress |
| `Ready=False` | `ApiKeySourceEmpty` | No key set with `data` entries exists |
| `PolicyApplyIncomplete` | `AuthEnforcementUnverified` | The anonymous probe has not yet returned `401` |
| `PolicyApplyIncomplete` | `GatewayAuthPolicy` | Gateway admits ListenerSets or has a Gateway-level policy (applies to API-key Agents during verification) |
| `PolicyApplyIncomplete` | `AuthRecordNotKept` | The Agent CRD predates `status.auth` |
| `PolicyApplyIncomplete` | `ServingRouteNotAccepted` | The Gateway reports `Accepted=False` or `ResolvedRefs=False` on the route |
| `PolicyApplyIncomplete` | `AuthPolicyNotAttached` | The Gateway reports the `-auth` policy is not attached, OR attached but only partly valid (`authserved.go` ~146–160) |
| `GovernanceSkipped` | `AuthVerifiedOnOneReplica` | One probe proves one gateway replica |
| `GovernanceSkipped` | `AuthPolicyNotAttached` | The `-auth` policy is not attached |
| `GatesSkipped` | `NoGatesDeclared` | The Agent has no `spec.gates` |
| `GatesSkipped` | `EvalSuiteCRDAbsent` | The EvalSuite CRD is not installed |
| `GatesPassed=False` | `EvalRunning` | The eval run is in progress |
| `GatesPassed=False` | `EvalFailed` | The candidate failed a case |
| `GatesPassed=False` | `EvalRecordNotKept` | The Agent CRD predates `status.eval` |
| `Registered=False` | `CardNameMismatch` | The card's `name` differs from the Agent's |
| `Registered=False` | `CardUnreachable` | The card could not be fetched |

## Appendix: Publishing MCP tools manually

The operator does not emit tool routes, `AgentgatewayBackend`s, or tool allowlists—that is WS-2b scope. You can publish them manually today.

**What the gateway does here is route and filter, not authenticate:**
- The tool call is unauthenticated. No identity is attached to an agent's outbound traffic.
- Nothing makes the gateway the agent's only way out. `ASSAYD_GATEWAY_URL` is an address, not a restriction.
- Nothing checks where a tool route sends traffic. An `AgentgatewayBackend` can name any address.

### Add a `tools` listener

Add a second listener to the Gateway with its own port and namespace selector:

```bash
kubectl apply -f - <<'EOF'
apiVersion: gateway.networking.k8s.io/v1
kind: Gateway
metadata:
  name: assayd
  namespace: assayd-gateway
spec:
  gatewayClassName: agentgateway
  listeners:
  - name: http
    port: 8080
    protocol: HTTP
    allowedRoutes:
      namespaces:
        from: Selector
        selector:
          matchLabels:
            assayd.dev/run-namespace: "true"
  - name: tools
    port: 8081
    protocol: HTTP
    allowedRoutes:
      namespaces:
        from: Selector
        selector:
          matchLabels:
            kubernetes.io/metadata.name: demo-tools
EOF
```

**Warnings:**
- Select the tool namespace by `kubernetes.io/metadata.name` or a label of your own, never `assayd.dev/*` (admission reserves those).
- Never let a tool listener's selector admit a run namespace—a route there can reach an Agent's Service with no `-auth` in front.
- Do not set `spec.allowedListeners`; leave it `from: None`.

### Set `gateway.url` and `admission.toolRouteWriters`

Upgrade the chart:

```bash
helm upgrade assayd charts/assayd \
  --set gateway.enabled=true \
  --set gateway.namespace=assayd-gateway \
  --set gateway.servingUrl="http://${GW_SVC}.assayd-gateway.svc.cluster.local:8080" \
  --set gateway.url="http://${GW_SVC}.assayd-gateway.svc.cluster.local:8081" \
  --set 'admission.toolRouteWriters.users={tool-publisher}' \
  ... # other values
```

`admission.toolRouteWriters` lifts the admission refusal; it grants no RBAC. Grant each identity routes in its namespace:

```bash
kubectl apply -f - <<'EOF'
apiVersion: rbac.authorization.k8s.io/v1
kind: Role
metadata:
  name: tool-publisher
  namespace: demo-tools
rules:
- apiGroups: [gateway.networking.k8s.io]
  resources: [httproutes]
  verbs: [get, list, watch, create, update, patch, delete]
---
apiVersion: rbac.authorization.k8s.io/v1
kind: RoleBinding
metadata:
  name: tool-publisher
  namespace: demo-tools
roleRef:
  apiGroup: rbac.authorization.k8s.io
  kind: Role
  name: tool-publisher
subjects:
- apiGroup: rbac.authorization.k8s.io
  kind: User
  name: tool-publisher
EOF
```

**Never grant route RBAC in a run namespace.** A tool route writer with route RBAC there can create a route whose `backendRefs` name an Agent's Service—reaching it without `-auth`.

### Create the MCP server with `appProtocol`

```bash
kubectl create namespace demo-tools
kubectl apply -f - <<EOF
apiVersion: apps/v1
kind: Deployment
metadata:
  name: mcpserver
  namespace: demo-tools
spec:
  replicas: 1
  selector:
    matchLabels:
      app: mcpserver
  template:
    metadata:
      labels:
        app: mcpserver
    spec:
      containers:
      - name: mcpserver
        image: <your-mcp-server-image>
        ports:
        - containerPort: 8080
---
apiVersion: v1
kind: Service
metadata:
  name: mcpserver
  namespace: demo-tools
spec:
  selector:
    app: mcpserver
  ports:
  - port: 8080
    targetPort: 8080
    appProtocol: agentgateway.dev/mcp
EOF
```

**`appProtocol: agentgateway.dev/mcp` is required.** Without it, every request gets `503 mcp: no backends configured`.

### Create the backend and route

```bash
kubectl apply -f - <<'EOF'
apiVersion: agentgateway.dev/v1alpha1
kind: AgentgatewayBackend
metadata:
  name: mcp-tools
  namespace: demo-tools
spec:
  mcp:
    sessionRouting: Stateless
    targets:
    - name: fixture
      selector:
        services:
          matchLabels:
            app: mcpserver
EOF

kubectl --as tool-publisher apply -f - <<'EOF'
apiVersion: gateway.networking.k8s.io/v1
kind: HTTPRoute
metadata:
  name: mcp-tools
  namespace: demo-tools
spec:
  parentRefs:
  - name: assayd
    namespace: assayd-gateway
    sectionName: tools
  hostnames:
  - mcp.demo-tools.example
  rules:
  - backendRefs:
    - group: agentgateway.dev
      kind: AgentgatewayBackend
      name: mcp-tools
EOF
```

**Route rules:**
- Must name `sectionName` (and not `http`)
- Must list `hostnames` that are not an Agent's serving host
- Refusals name `assayd-gateway-routes` with the specific rule

### Add an allowlist

```bash
kubectl apply -f - <<'EOF'
apiVersion: agentgateway.dev/v1alpha1
kind: AgentgatewayPolicy
metadata:
  name: mcp-allowlist
  namespace: demo-tools
spec:
  targetRefs:
  - group: agentgateway.dev
    kind: AgentgatewayBackend
    name: mcp-tools
  backend:
    mcp:
      authorization:
        action: Allow
        policy:
          matchExpressions:
          - 'mcp.tool.name == "echo_text"'
EOF
```

**Behaviour:**
- A tool the allowlist does not admit is removed from `tools/list`—the agent never learns it exists.
- A call to it fails with `Unknown tool: <name>`, not "forbidden".
- `Accepted=True` on the policy is not enforcement; wait until the refused call is refused (up to two minutes).

### Test the path

```bash
TOOLS_URL="http://${GW_SVC}.assayd-gateway.svc.cluster.local:8081/mcp"
kubectl run mcp-test --rm -i --restart=Never --image=curlimages/curl:8.11.1 -- \
  curl -sS -X POST "${TOOLS_URL}" -H 'Host: mcp.demo-tools.example' \
  -H 'Content-Type: application/json' -H 'Accept: application/json, text/event-stream' \
  -d '{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-06-18","capabilities":{},"clientInfo":{"name":"check","version":"0"}}}'
```

Expect SSE with `serverInfo`. A `503 mcp: no backends configured` means missing `appProtocol` or backend not yet resolved.
