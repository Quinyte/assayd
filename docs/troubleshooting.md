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
| `Ready=False/WorkloadNotAvailable`, or a new version that never takes over | The Agent's Pods do not start | Read the message, then see [An Agent's Pods do not start](#an-agents-pods-do-not-start) |
| Operator exits after 2 minutes, log says `pods is forbidden` | A ClusterRole you manage lacks `list` and `watch` on `pods` | Add them (install.md §6) |
| Every keyed request gets `401` | Wrong hash, wrong label, or keys under `binaryData` | Check hash, label, and use `data` not `binaryData` |
| Tool route refused, naming `assayd-gateway-routes` | Writer not in `admission.toolRouteWriters`, or hostname/listener wrong | Add the writer, fix the route |
| Tool requests get `503 mcp: no backends configured` | Missing `appProtocol: agentgateway.dev/mcp` on Service | Add the `appProtocol` |

## Quickstart on your laptop

`make quickstart` needs the tools in the [README's Quickstart](../README.md#quickstart) and a running Docker. It does not need Go on your machine: the operator image is built inside Docker. This section lists the setups it has been run on. Add yours when you try one.

### Apple silicon Mac with Docker Desktop

Run on 2026-12-25. Nothing had to be changed. `make quickstart` and `make quickstart-clean` both exited `0`.

| | |
|---|---|
| System | macOS 26.5.2, Apple M5 (arm64) |
| Docker | Docker Desktop, engine 29.6.1, `linux/arm64`, with 5 CPUs and 4 GiB of memory given to it |
| Installed for the run | kind v0.33.0, with `brew install kind`. Every other tool was already present |
| Tools | kubectl v1.36.3, Helm v3.18.4, jq 1.8.2, OpenSSL 3.6.3, curl 8.7.1, GNU Make 3.81, Bash 3.2.57 |
| Node image | `kindest/node:v1.37.0`, the default of kind v0.33.0 |
| First run | 5 m 16 s. The operator image was built with no cached layers, and its base images were downloaded during the run |
| Second run | 1 m 41 s, after `make quickstart-clean`, with the build cache from the first run |
| `make quickstart-clean` | about 1 s each time. No kind cluster, operator image or state directory was left |

What this tells you:

- **The first run takes longer than the README says.** The README's 1 m 20 s to 1 m 45 s matches the second run here. A first run downloads base images and compiles the operator, so its time depends on your connection.
- **The system Bash and Make are enough.** macOS ships Bash 3.2 and GNU Make 3.81, and the run used both.
- **4 GiB of memory for Docker was enough** for the one-node cluster.
- **Docker reported `linux/arm64`,** and the quickstart pulls the gateway images for the architecture Docker reports. Whether any container ran under emulation was not checked.

This run was before the quickstart started a local image registry and before `examples/try.sh` existed. Neither has been run on a Mac.

Not tried: Colima, Rancher Desktop, Podman and an Intel Mac. If you use Colima and a cluster fails to start, see the inotify note in [supply-chain.md](supply-chain.md).

### Windows with WSL2

Not tried yet. If you run it, add a section like the one above.

## An Agent's Pods do not start

The Agent's status names the image and the cause:

```bash
kubectl -n <namespace> get agent <agent> \
  -o jsonpath='{range .status.conditions[*]}{.type}={.status} {.reason}: {.message}{"\n"}{end}'
```

A first version shows it on `Ready`, with the reason `WorkloadNotAvailable`. A later version shows it on `Progressing`, with the reason `CandidateNotAvailable`, and the version before it goes on serving.

| The message ends with | What to check |
|---|---|
| `the image … cannot be pulled (ImagePullBackOff)` | The image's name and digest exist in the registry, the registry can be reached from the nodes, and it does not need a login. The Agent has no field for a pull secret, so the nodes need access of their own |
| `the image … cannot be pulled (InvalidImageName)` or `(ImageInspectError)` | The image's name, or the node's own copy of the image |
| `the container of the image … cannot be created (CreateContainerConfigError)` or `(CreateContainerError)` | An image that runs as root is the usual cause of the first: assayd runs every agent as a non-root user. `kubectl describe` on the Pod has the kubelet's own words |
| `the container of the image … has stopped more than once, the last time with the reason Error` | The agent's own log. `OOMKilled` means that it needs a higher memory limit. `Completed` means that the process ended by itself, and an agent has to go on running. `StartError` means that it could not be started: its command is not in the image, or its memory limit is far too low |

The status never shows the raw error text. That text and the log are on the Pod, in the Agent's run namespace. This is `assayd-run-<namespace>`, shortened when the name is long:

```bash
kubectl -n <run namespace> get pods -l assayd.dev/agent=<agent>
kubectl -n <run namespace> describe pod <pod>
kubectl -n <run namespace> logs <pod> --previous
```

The sentence goes away once the cause is fixed. After a crash that is fixed without a new version, that takes about 10 seconds of running.

**Some causes are not named**, and the message then says only that no replica is available: a Pod that cannot be scheduled, a Pod that a quota or an admission policy refuses, a volume that cannot be mounted, and an init container or sidecar that a webhook adds. `kubectl describe` on the Pod, or on the ReplicaSet when there is no Pod, shows them.

**A version that exits after running for about 9–10 seconds may still take over.** Kubernetes stores the readiness timestamp in whole seconds, so a run near the boundary can fall on either side of the window. Once a version has counted as available and been promoted, `Ready` can still change on each restart when the Agent has one replica. If the API server refused the window-only write, the revision is not held to the window; the operator's logs report the refusal.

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

### A rollback is refused

`Degraded=True` with one of these reasons means that `spec.release.targetRevisionDigest` was refused. Nothing was rolled back, and the message says why.

- **`PinnedRevisionNotEligible`**: the Agent has a gate, and the revision has no recorded pass, failed the current suite, or is the one the gate is evaluating. Clear the pin and revert the spec, or leave the pin in place and remove `spec.gates`. Do not clear the pin before you remove the gate, because that can promote a held candidate.
- **`PinnedSecretChanged`**: a Secret value the revision reads has changed since. Clear the pin and revert the spec to get a revision with today's Secret.
- **`ReleasePinUnresolvable`**: no retained revision has that digest, or one of its copies is gone, or its Secret cannot be read. A copy that is gone does not come back while the pin is set: clear the pin and revert the spec instead. A Secret or ConfigMap that was added to the spec, or removed from it, since that revision refuses no pin. `kubectl -n <run namespace> get deploy -l assayd.dev/agent=<agent>` lists the retained revisions.

While the pin is refused, the operator does not repair the active revision's Deployment or Service.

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

For native tool policy, also provide a `tools` listener that admits routes from the Gateway namespace. See the [Path A Gateway manifest](install.md#path-a-published-chart-060-bring-your-own-gateway).

The chart's `gateway.managed: true`, together with `gateway.enabled: true` and the other [managed-Gateway values](install.md#path-b-from-a-checkout-managed-gateway), creates a Gateway that meets all these requirements. It is supported from chart 0.6.0 and is off by default.

## Appendix: Condition reasons

**Read the condition message.** The table below gives common meanings; the actual message often has more detail.

| Condition | Reason | Meaning |
|-----------|--------|---------|
| `Ready=False` | `AuthEnforcementPending` | A Create or Lock is in progress |
| `Ready=False` | `ApiKeySourceEmpty` | No key set with `data` entries exists |
| `Ready=False` | `WorkloadNotAvailable` | No replica of the version has run for about 10 seconds yet, and nothing else serves. The message names the cause where it can |
| `Ready=False`, `Degraded=True` | `WorkloadUnavailable` | The version that serves has no available replica |
| `Progressing=True` | `CandidateNotAvailable` | The new version has no available replica, and the version before it goes on serving |
| `PolicyApplyIncomplete` | `AuthEnforcementUnverified` | The anonymous probe has not yet returned `401` |
| `PolicyApplyIncomplete` | `GatewayAuthPolicy` | Gateway admits ListenerSets or has a Gateway-level policy (applies to API-key Agents during verification) |
| `PolicyApplyIncomplete` | `AuthRecordNotKept` | The Agent CRD predates `status.auth` |
| `PolicyApplyIncomplete` | `ServingRouteNotAccepted` | The Gateway reports `Accepted=False` or `ResolvedRefs=False` on the route at current generation |
| `PolicyApplyIncomplete` | `AuthPolicyNotAttached` | Read the condition message—this can mean not attached, or attached but only partly valid |
| `PolicyApplyIncomplete` | `AuthPolicyNotAsServed` | The Agent's own auth policy was changed or replaced and the operator may not put it back, so the route may be open without authentication. The message says which way out applies: **do not delete the policy unless it says to** |
| `GovernanceSkipped` | `AuthVerifiedOnOneReplica` | One probe proves one gateway replica |
| `GovernanceSkipped` | `AuthPolicyNotAttached` | Read the condition message for the specific cause |
| `GatesSkipped` | `NoGatesDeclared` | The Agent has no `spec.gates` |
| `GatesSkipped` | `EvalSuiteCRDAbsent` | The EvalSuite CRD is not installed |
| `GatesPassed=False` | `EvalRunning` | The eval run is in progress |
| `GatesPassed=False` | `EvalFailed` | The candidate failed a case |
| `GatesPassed=False` | `EvalRecordNotKept` | The Agent CRD predates `status.eval` |
| `Registered=False` | `CardNameMismatch` | The card's `name` differs from the Agent's |
| `Registered=False` | `CardUnreachable` | The card could not be fetched |

## Publishing MCP tools

For chart 0.6.0, follow [Approving a tool Backend](install.md#approving-a-tool-backend), then declare a complete binding on the Agent:

```yaml
spec:
  tools:
  - name: search                # a logical name for this binding
    backendRef:
      name: my-mcp-backend      # an approved AgentgatewayBackend in gateway.namespace
    allowedTools: [echo_text]   # at least one tool name
    # rateLimitPerMinute: 60    # optional
```

An Agent that needs several MCP servers has one binding for each: see [Several tool servers for one Agent](install.md#several-tool-servers-for-one-agent). The operator writes the tool route and policy for the serving revision, not the Backend. It publishes them only when the Backend is approved and `requiresApproval` is unset or false. A legacy binding with only a `name` is still accepted, but publishes no native route or policy. The agent calls the tool as [Calling an MCP tool](agent-contract.md#calling-an-mcp-tool) describes. The old 0.5.0 manual walkthrough is retired: its Gateway manifest does not admit the operator's tool routes.

### Tool calls are refused after setting `callerAuth`

[Checking who calls a tool](install.md#checking-who-calls-a-tool) describes the setup. It is new in 0.9.0.

| What the agent gets | Likely cause |
|---|---|
| `401` | No token, an expired one, or one for another audience. The agent must read `ASSAYD_TOOL_TOKEN_FILE` for each request and send `Authorization: Bearer <token>`. If the variable is missing from the Pod, check that the chart sets `gateway.url`. |
| `403` | The token is valid but belongs to another ServiceAccount. Each Agent can use only its own tool host. |
| `500` | The operator has withdrawn the tool route, which then has no backend. Read `ToolPolicyApplied` on the Agent. |
| `404` | The operator has not made a tool route for this Agent, or the request names another host. Read `ToolPolicyApplied`, and send `ASSAYD_TOOL_HOST` as the `Host`. |

An Agent with [several bindings](install.md#several-tool-servers-for-one-agent) has one host and one token for each. A `401` can also mean that it sent one binding's token to another's host. The message on `ToolPolicyApplied` gives each binding's state.

Start with the condition:

```bash
kubectl -n "${NS:?}" get agent "${AGENT:?}" \
  -o jsonpath='{range .status.conditions[?(@.type=="ToolPolicyApplied")]}{.status} {.reason}: {.message}{"\n"}{end}'
```

- **The message says `the caller is not checked`** although you set the field: first check that the revision with the field is the one serving. The message describes the serving revision, so it stays while the new one waits for its evals, or while `spec.release` pins an older one. If it is serving, look for `callerAuth` in `kubectl get agent -o yaml`. If it is gone, the API server has the older Agent CRD and dropped it. Apply the CRDs, then set the field again.
- **`ToolCallerKeysUnavailable`:** the operator has not read the cluster's token issuer and public keys yet. If it lasts more than a minute, the operator's logs carry the error. Check that the operator's ClusterRole still allows `get` on `/.well-known/openid-configuration` and `/openid/v1/jwks`.
- **`ToolPolicyOverridden`:** another `AgentgatewayPolicy` on the Gateway, its `tools` listener or this route sets `strategy.inheritance: Override` with an authorization rule, which can remove the check. Remove it or change it to the default inheritance.
- **`Ready=False` with `ToolCallerServiceAccountNotOwned`:** a ServiceAccount named `assayd-agent-<name>` was already in the run namespace. The operator does not take it over. Check who made it, delete it, and the operator makes its own within a minute.

### One Agent's calls to another are refused

[Letting Agents call each other](install.md#letting-agents-call-each-other) describes the setup.

| What the calling agent gets | Likely cause |
|---|---|
| No `ASSAYD_AGENT_TOKEN_DIR` | The revision that serves has no `spec.agents`, the chart has `gateway.enabled: false`, or the API server has the older Agent CRD and dropped the field. Or no host in the list fits in 253 characters, as in the next row. |
| The directory has no file for the Agent | It is not in `spec.agents`, or its host is longer than 253 characters. The called Agent's `AgentCallersApplied` then reads `AgentCallersHostnameTooLong`, if it has a list. |
| `401` | No token, an expired one, or one for another host. The agent must read the file for each request, and send the file's name as the `Host`. An agent token also gets `401` at the called Agent's API-key address. |
| `403` | The called Agent does not list this one in `spec.expose.a2a.agentCallers`. |
| `404` | The called Agent has no list, does not exist or has not been published yet, or the call went to `ASSAYD_GATEWAY_URL` instead of `ASSAYD_AGENT_GATEWAY_URL`. |
| `500` | The operator has withdrawn the route, or is waiting for the Gateway to confirm its policy. Read `AgentCallersApplied` on the called Agent. |

A new `spec.agents` on a gated Agent takes effect when its revision serves, so check `status.activeRevision` first.
