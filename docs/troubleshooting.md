# Troubleshooting

This page covers common issues when installing and operating assayd. For installation steps, see [install.md](install.md).

## Quick reference

| Symptom | Cause | Fix |
|---------|-------|-----|
| Operator exits at start, last log names a kind | Gateway API or agentgateway CRDs missing | Install the CRDs (install.md §1–2) |
| `helm install` fails naming the Gateway's namespace | Namespace does not exist | Create the namespace, or use the [managed-Gateway values](install.md#path-b-from-a-checkout-managed-gateway) (`gateway.enabled` and `gateway.managed`, charts from 0.6.0) |
| Chart refuses to render: `gateway.servingUrl is empty` | Missing required value | Set `gateway.servingUrl` |
| Anonymous requests get `404` | Listener not named `http`, or selector wrong | Fix the listener name and `allowedRoutes` selector |
| `PolicyApplyIncomplete/AuthEnforcementUnverified` | `gateway.servingUrl` reaches no listener | Set the correct URL; check the Gateway's status directly |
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

**For a served Agent (since chart 0.5.0):** `Ready=False`, phase `Degraded`, `PolicyApplyIncomplete/ServingRouteNotAccepted`, naming the Gateway's condition at the route's current generation. `GovernanceSkipped` reads `AuthPolicyNotAttached` at the same time because renaming the listener also detaches `<agent>-auth`. No traffic is withdrawn. Restore the listener and it clears.

### Wrong listener selector

The listener's `allowedRoutes` must admit namespaces labelled `assayd.dev/run-namespace: "true"`. A selector that matches nothing reports `NotAllowedByListeners`.

### Gateway admits ListenerSets or has a Gateway-level policy

**What the operator does:** before crediting an API-key policy, it checks whether a Gateway-level policy could have answered the anonymous `401` instead. If `spec.allowedListeners` admits ListenerSets (`Same`, `All`, or any `Selector`), or if a policy in the Gateway's namespace targets the Gateway and could answer (authentication, authorization, etc.), the operator holds API-key Agents with `PolicyApplyIncomplete/GatewayAuthPolicy`.

**What it does NOT hold:** `auth: none` Agents are published at once—they have no policy to verify. Read the condition message for details; the operator names which check it failed.

### `gateway.servingUrl` reaches the wrong target

The operator sends its anonymous `401` probe to `gateway.servingUrl` with the Agent's `Host` header. The probe cannot distinguish which component returned the `401`. A URL that reaches something that answers `401` on its own (a proxy, another auth policy, or the wrong Gateway) can be credited as if the Agent's policy answered.

A URL that reaches no listener leaves new Agents unpublished with `PolicyApplyIncomplete/AuthEnforcementUnverified` about four minutes after creation. If in doubt, check the operator logs and the Gateway's status directly.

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

A key set with the wrong label is not listed; if it's the only one, the Agent reads `ApiKeySourceEmpty`. The wrong hash is reported by nothing.

### A valid key gets an unexpected `403`, or flips between `200` and `403`

First check the key's group: a key in a group other than the one named for the Agent's namespace gets `403` by design. If the group is right, the key's hash may be in more than one selected `ConfigMap` under different groups. Keep each hash in exactly one `ConfigMap`. On agentgateway 1.8.1 the `ConfigMap` that sorts last by namespace/name wins; assayd reports nothing, and that order is not a contract.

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

`spec.card.path` gains validation: it must start with `/`, use only unreserved characters, sub-delimiters, `:` and `@`, and be at most 1024 characters. Paths with `?`, `#`, `%`, spaces or non-ASCII bytes are refused. CRD validation ratcheting preserves stored values that no longer pass: status writes and unrelated spec edits succeed while the invalid path is **unchanged**; changing the path to another invalid value is refused.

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

`gateway.url` is unset, or the serving revision's Pods were rendered before it was set.

**How the injection works:** on a reconcile that reaches the render, and only while `spec.release.targetRevisionDigest` is unset, the operator renders `ASSAYD_GATEWAY_URL` from its `--gateway-url` flag into the Deployment of the revision the Agent's current spec names. A changed URL rewrites that Deployment in place and its Pods roll. The variable is not revision material, so no new revision is minted and no gate runs.

**When it does NOT reach the Pods taking traffic:**
- The serving revision is not the current spec's (a rollout in flight, or a promotion held)
- A pin is set (`spec.release.targetRevisionDigest`)
- The reconcile stops before the render (the Agent reports `Ready=False` with the reason)

Check which revision serves and what it carries:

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

### Route status is read only during transactions and at current generation

The operator reads a route's `Accepted` and `ResolvedRefs` status only while a Create or Lock transaction is in flight, or when re-deriving status for a served Agent with no transaction in the slot. It reads only status written by agentgateway's default controller name at the route's current generation. If you run agentgateway's controller under another name, served-route status is not read (#175).

## Appendix: Gateway requirements

For a bring-your-own Gateway, these requirements are fixed by the operator:

1. **Name:** the chart's `gateway.name` (default: `assayd`)
2. **Listener name:** `http` — emitted routes attach to it
3. **Listener `allowedRoutes`:** must admit namespaces labelled `assayd.dev/run-namespace: "true"`
4. **`spec.allowedListeners`:** must be absent or `from: None`
5. **PodSecurity:** the Gateway namespace needs `baseline`, not `restricted` (agentgateway sets no `seccompProfile`)

The chart's `gateway.managed: true`, together with `gateway.enabled: true` and the other [managed-Gateway values](install.md#path-b-from-a-checkout-managed-gateway), creates a Gateway that meets all these requirements. It is supported from chart 0.6.0 and is off by default.

## Appendix: Condition reasons

**Read the condition message.** The table below gives common meanings; the actual message often has more detail.

| Condition | Reason | Meaning |
|-----------|--------|---------|
| `Ready=False` | `AuthEnforcementPending` | A Create or Lock is in progress |
| `Ready=False` | `ApiKeySourceEmpty` | No key set with `data` entries exists |
| `PolicyApplyIncomplete` | `AuthEnforcementUnverified` | The anonymous probe has not yet returned `401` |
| `PolicyApplyIncomplete` | `GatewayAuthPolicy` | Gateway admits ListenerSets or has a Gateway-level policy (applies to API-key Agents during verification) |
| `PolicyApplyIncomplete` | `AuthRecordNotKept` | The Agent CRD predates `status.auth` |
| `PolicyApplyIncomplete` | `ServingRouteNotAccepted` | The Gateway reports `Accepted=False` or `ResolvedRefs=False` on the route at current generation |
| `PolicyApplyIncomplete` | `AuthPolicyNotAttached` | Read the condition message—this can mean not attached, or attached but only partly valid |
| `GovernanceSkipped` | `AuthVerifiedOnOneReplica` | One probe proves one gateway replica |
| `GovernanceSkipped` | `AuthPolicyNotAttached` | Read the condition message for the specific cause |
| `GatesSkipped` | `NoGatesDeclared` | The Agent has no `spec.gates` |
| `GatesSkipped` | `EvalSuiteCRDAbsent` | The EvalSuite CRD is not installed |
| `GatesPassed=False` | `EvalRunning` | The eval run is in progress |
| `GatesPassed=False` | `EvalFailed` | The candidate failed a case |
| `GatesPassed=False` | `EvalRecordNotKept` | The Agent CRD predates `status.eval` |
| `Registered=False` | `CardNameMismatch` | The card's `name` differs from the Agent's |
| `Registered=False` | `CardUnreachable` | The card could not be fetched |

## Appendix: Publishing MCP tools manually (Path A only)

**Prerequisite:** a working bring-your-own Gateway from Path A. This appendix follows the Path A install: the managed Gateway's `tools` listener admits only its own namespace, so the `demo-tools` namespace and the `tool-publisher` upgrade below work only on a bring-your-own Gateway.

Since v0.6.0, for an Agent with a complete `spec.tools` binding (with `requiresApproval` unset or false), with the gateway enabled, the operator emits a tool route and a native policy for the serving revision. The policy holds the tool allowlist and, if one is declared, a rate limit, against an approved Backend; see [Approving a tool Backend](install.md#approving-a-tool-backend). The operator never emits `AgentgatewayBackend`s. **This appendix is the chart 0.5.0 walkthrough, from before native tool policy.** Do not apply its Gateway manifest to a v0.6.0 Gateway that serves native tool routes. That manifest admits only `demo-tools` on the `tools` listener, which detaches the routes the operator attaches there from the Gateway namespace. Updating this walkthrough for 0.6.0 is tracked with [#290](https://github.com/Quinyte/assayd/issues/290).

**What the gateway does here is route and filter, not authenticate:**
- The tool call is unauthenticated. No identity is attached to an agent's outbound traffic.
- Nothing makes the gateway the agent's only way out. `ASSAYD_GATEWAY_URL` is an address, not a restriction.
- Nothing checks where a tool route sends traffic. An `AgentgatewayBackend` can name any address.

### Build the MCP server fixture

Build and push `test/mcpserver`, the e2e's two-tool MCP server. It serves Streamable HTTP on port `8080` with two tools, `echo_text` and `delete_everything`.

**On k3d, the host and the nodes know the registry by different names.** Push to one repository and reference the other:

```bash
# These must match the registry you created with k3d
REG_NAME=your-registry    # e.g. assayd-registry
REG_PORT=5120             # the port you created it on

PUSH_REPO="localhost:$REG_PORT/assayd-mcpserver"      # the host's name for the registry
PULL_REPO="k3d-$REG_NAME:$REG_PORT/assayd-mcpserver"  # the nodes' name for it

docker build -t "$PUSH_REPO:demo" -f test/mcpserver/Dockerfile .
MCP_DIGEST=$(docker push "$PUSH_REPO:demo" | awk '/digest: sha256:/ {print $3}')
if [ -z "$MCP_DIGEST" ]; then
  echo "the push failed or printed no digest: stop here" >&2
else
  MCP_IMAGE="$PULL_REPO@$MCP_DIGEST"
  echo "MCP_IMAGE=$MCP_IMAGE"
fi
```

- **Do not push to `k3d-$REG_NAME:$REG_PORT` from the host.** That name resolves only inside the cluster's network, and the push fails with `no such host`.
- **Take the digest from `docker push`, not `docker inspect`.** With Docker's containerd image store, `{{index .RepoDigests 0}}` can name a local index digest the registry does not serve, and the Pod's pull then gets `404`.
- **Stop if `MCP_IMAGE` is empty.** A Deployment with an empty image fails to create.

On any other cluster, push to a name your nodes can pull from, and use the digest the registry reports.

### Create the tool namespace and RBAC

Create the namespace first, then the RBAC:

```bash
kubectl create namespace demo-tools
```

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

### Add a `tools` listener to the Gateway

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

### Upgrade the chart with `gateway.url` and `admission.toolRouteWriters`

**This section is Path A only** (published chart 0.5.0 with a bring-your-own Gateway). If you installed from a checkout (Path B), upgrade with your existing chart directory and values—see install.md §6.

Discover the Gateway Service and upgrade:

```bash
GW_SVC=$(kubectl -n assayd-gateway get svc \
  -l gateway.networking.k8s.io/gateway-name=assayd \
  -o jsonpath='{.items[0].metadata.name}')

helm upgrade assayd oci://ghcr.io/quinyte/charts/assayd --version 0.5.0 \
  --set gateway.enabled=true \
  --set gateway.namespace=assayd-gateway \
  --set gateway.servingUrl="http://${GW_SVC}.assayd-gateway.svc.cluster.local:8080" \
  --set gateway.url="http://${GW_SVC}.assayd-gateway.svc.cluster.local:8081" \
  --set 'admission.apiKeyWriters.groups={system:masters,kubeadm:cluster-admins}' \
  --set 'admission.toolRouteWriters.users={tool-publisher}' \
  --timeout 5m
```

**Wait for the operator.** Under the `prod` profile:

- **Chart versions after 0.5.0** (containing #229): the operator uses `RollingUpdate` with `maxUnavailable: 100%`. Kubernetes can scale down all old replicas without waiting for a replacement to be Ready; a replacement can start while an old pod is terminating and takes the lease once it is released or expires. This causes a short reconciliation pause during the upgrade (typically seconds); agents keep serving because the operator is not on the data path. **`helm --wait` can return with zero Ready operator Pods** (Helm waits for `replicas − maxUnavailable` Ready, which is zero; Helm v3.19 `ready.go` lines 290–307; `--atomic` does not roll back merely because no operator Pod became Ready); use the snippet below.
- **Chart 0.5.0 and earlier**: the upgrade can stall with the OLD leader still running (#229). The simple "any Ready pod" check would print success while the new pods are stuck.

Paste this AFTER `helm install` or `helm upgrade`:

```bash
# Wait for the operator Deployment to have a Ready pod of the CURRENT template.
# Works for first installs and upgrades. These four together prove readiness:
#   observedGeneration == generation, updatedReplicas == replicas,
#   replicas == spec.replicas (no ACTIVE old-RS pods; FilterActivePods excludes
#   deletion-timestamped Pods), readyReplicas >= 1.
DEPLOY=assayd-agent-operator
ready=""; err="no read attempted"; errf=$(mktemp) && errok=1 || { errf=/dev/null; errok=""; }
end=$((SECONDS + 180))  # starts no new read after 3 minutes
while :; do
  t=$(( end - SECONDS )); [ "$t" -le 0 ] && break; [ "$t" -gt 5 ] && t=5
  if out=$(kubectl -n assayd-system get deploy "$DEPLOY" --request-timeout="${t}s" \
      -o jsonpath='{.metadata.generation}|{.status.observedGeneration}|{.spec.replicas}|{.status.updatedReplicas}|{.status.replicas}|{.status.readyReplicas}' 2>"$errf"); then
    err=""; IFS='|' read -r gen obs spec upd rep rdy <<<"$out"
    if [ "$obs" = "$gen" ] && [ "${upd:-0}" = "$spec" ] && [ "${rep:-0}" = "$spec" ] && [ "${rdy:-0}" -ge 1 ]; then
      echo "Operator ready (replicas=$spec, ready=$rdy)"; ready=1; break
    fi
  else
    if [ -n "$errok" ]; then err=$(cat "$errf"); [ -n "$err" ] || err="kubectl failed and printed no error"
    else err="kubectl failed; its error was not captured because mktemp failed"; fi
  fi
  sleep 2
done
[ -z "$errok" ] || rm -f "$errf"
if [ -z "$ready" ]; then
  if [ -n "$err" ]; then echo "Could not read the Deployment, so readiness is unknown: $err"
  else echo "Operator not ready within 3 minutes. STOP here."; fi
fi
```

**STOP if the operator does not become ready.** Publishing a tool route before the operator is ready can leave it unprogrammed.

**If it stalls (chart 0.5.0 and earlier)**: the old leader keeps running, the new pods stay unready. Scale the Deployment to 0 and back. This is a short reconcile pause; serving traffic is unaffected:

```bash
REPLICAS=$(kubectl -n assayd-system get deploy assayd-agent-operator -o jsonpath='{.spec.replicas}')
kubectl -n assayd-system scale deploy assayd-agent-operator --replicas=0
kubectl -n assayd-system scale deploy assayd-agent-operator --replicas="$REPLICAS"
# Then re-run the wait loop above
```

`admission.toolRouteWriters` lifts the admission refusal; it grants no RBAC.

### Deploy the MCP server with `appProtocol`

```bash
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
        image: ${MCP_IMAGE}
        ports:
        - containerPort: 8080
        readinessProbe:
          httpGet:
            path: /healthz
            port: 8080
---
apiVersion: v1
kind: Service
metadata:
  name: mcpserver
  namespace: demo-tools
  labels:
    app: mcpserver
spec:
  selector:
    app: mcpserver
  ports:
  - port: 8080
    targetPort: 8080
    protocol: TCP
    appProtocol: agentgateway.dev/mcp
EOF
```

**`appProtocol: agentgateway.dev/mcp` is required.** Without it, every request gets `503 mcp: no backends configured`.

Wait for the MCP server:

```bash
kubectl -n demo-tools rollout status deploy/mcpserver --timeout=120s
```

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

### Test MCP initialize

```bash
TOOLS_URL="http://${GW_SVC}.assayd-gateway.svc.cluster.local:8081/mcp"
kubectl run mcp-init --rm -i --restart=Never --quiet --image=curlimages/curl:8.11.1 -- \
  curl -sS -X POST "${TOOLS_URL}" -H 'Host: mcp.demo-tools.example' \
  -H 'Content-Type: application/json' -H 'Accept: application/json, text/event-stream' \
  -d '{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-06-18","capabilities":{},"clientInfo":{"name":"check","version":"0"}}}'
```

Expect SSE with `serverInfo.name` `assayd-e2e-mcpserver`. A `503 mcp: no backends configured` means missing `appProtocol` or backend not yet resolved (retry up to two minutes).

### Test tools/list (before allowlist)

```bash
kubectl run mcp-list --rm -i --restart=Never --quiet --image=curlimages/curl:8.11.1 -- \
  curl -sS -X POST "${TOOLS_URL}" -H 'Host: mcp.demo-tools.example' \
  -H 'Content-Type: application/json' -H 'Accept: application/json, text/event-stream' \
  -d '{"jsonrpc":"2.0","id":2,"method":"tools/list","params":{}}'
```

Expect both tools: `echo_text` and `delete_everything`.

### Test tools/call before allowlist

Call `delete_everything` before applying the allowlist to establish a baseline—this proves the refusal later is the allowlist's doing:

```bash
kubectl run mcp-call-delete-pre --rm -i --restart=Never --quiet --image=curlimages/curl:8.11.1 -- \
  curl -sS -X POST "${TOOLS_URL}" -H 'Host: mcp.demo-tools.example' \
  -H 'Content-Type: application/json' -H 'Accept: application/json, text/event-stream' \
  -d '{"jsonrpc":"2.0","id":3,"method":"tools/call","params":{"name":"delete_everything","arguments":{}}}'
```

Expect a successful result: `deleted nothing, as promised`. The MCP server answers the call normally. This proves any later refusal is the allowlist, not the server.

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

Wait up to two minutes for the allowlist to take effect (`Accepted=True` on the policy is not enforcement).

### Test tools/list (after allowlist)

```bash
kubectl run mcp-list2 --rm -i --restart=Never --quiet --image=curlimages/curl:8.11.1 -- \
  curl -sS -X POST "${TOOLS_URL}" -H 'Host: mcp.demo-tools.example' \
  -H 'Content-Type: application/json' -H 'Accept: application/json, text/event-stream' \
  -d '{"jsonrpc":"2.0","id":4,"method":"tools/list","params":{}}'
```

Expect only `echo_text`. The disallowed `delete_everything` is removed from the listing.

### Test tools/call after allowlist

Allowed tool:

```bash
kubectl run mcp-call-allowed --rm -i --restart=Never --quiet --image=curlimages/curl:8.11.1 -- \
  curl -sS -X POST "${TOOLS_URL}" -H 'Host: mcp.demo-tools.example' \
  -H 'Content-Type: application/json' -H 'Accept: application/json, text/event-stream' \
  -d '{"jsonrpc":"2.0","id":5,"method":"tools/call","params":{"name":"echo_text","arguments":{"text":"hello"}}}'
```

Expect a result with the echoed text.

Disallowed tool:

```bash
kubectl run mcp-call-refused --rm -i --restart=Never --quiet --image=curlimages/curl:8.11.1 -- \
  curl -sS -X POST "${TOOLS_URL}" -H 'Host: mcp.demo-tools.example' \
  -H 'Content-Type: application/json' -H 'Accept: application/json, text/event-stream' \
  -d '{"jsonrpc":"2.0","id":6,"method":"tools/call","params":{"name":"delete_everything","arguments":{}}}'
```

Expect JSON-RPC error: `Unknown tool: delete_everything`. The gateway says "unknown", not "forbidden"—when an agent cannot call a tool the server offers, check the allowlist first.

### An agent that calls the tool

An agent reaches the tool at `<ASSAYD_GATEWAY_URL>/mcp`, with the tool route's hostname as its `Host` header. The operator injects the URL and nothing else, so the agent must be told the hostname some other way. The responder reads it from `MCP_TOOL_HOST`, a name of the fixture's, not of assayd's. See `docs/agent-contract.md` for the request shapes.

Create a second Agent. It needs `MCP_TOOL_HOST`, which `echo` (from install.md §5) does not set. Path A uses a public digest-pinned echo image; read it from the existing Agent:

```bash
IMAGE=$(kubectl -n demo get agent echo -o jsonpath='{.spec.runtime.image}')
kubectl apply -f - <<EOF
apiVersion: assayd.dev/v1alpha1
kind: Agent
metadata:
  name: toolcaller
  namespace: demo
spec:
  runtime:
    image: ${IMAGE}
    env:
    - name: AGENT_NAME
      value: toolcaller
    - name: MCP_TOOL_HOST
      value: mcp.demo-tools.example
EOF
kubectl -n demo wait agent/toolcaller --for=jsonpath='{.status.auth.mode}'=apikey --timeout=10m
kubectl -n demo wait agent/toolcaller --for=condition=Registered --timeout=2m
```

It is in namespace `demo`, so section 5's `$PERMITTED` key admits it. The responder's `call_tool` skill runs when the message's `metadata.tool` names a tool. It sends the message text as the tool's `text` argument, and the tool's answer becomes the task's artifact.

Define a helper and test both tools:

```bash
GW_URL="http://${GW_SVC}.assayd-gateway.svc.cluster.local:8080"
tool() {  # tool name, then text
  kubectl run "tool-$RANDOM" --rm -i --restart=Never --quiet \
    --image=curlimages/curl:8.11.1 -- \
    curl -sS -X POST "$GW_URL/message:send" \
      -H 'Host: toolcaller.demo.assayd.internal' \
      -H 'Content-Type: application/json' -H 'A2A-Version: 1.0' \
      -H "Authorization: Bearer $PERMITTED" \
      -d "{\"message\":{\"messageId\":\"demo-$RANDOM\",\"role\":\"ROLE_USER\",\"parts\":[{\"text\":\"$2\"}],\"metadata\":{\"tool\":\"$1\"}}}"
}

tool echo_text "from the agent"
tool delete_everything x
```

| Task | Expect |
|---|---|
| `echo_text` | `TASK_STATE_COMPLETED`, with the artifact `tool echo_text: echo: from the agent` |
| `delete_everything`, under the allowlist | `TASK_STATE_FAILED`, with a status message carrying `Unknown tool: delete_everything` |

The first task can fail while the backend resolves its target; the e2e retries for up to two minutes.
