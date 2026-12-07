# Design 30: Native tool policy (tool allowlist and rate limit)

- **Status**: not approved — proposed. The human's approvals, by design and part, are listed in `docs/designs/README.md`.
- **Phase**: P1 · **Size**: S · **Author**: WS-2b · **Date**: 2026-12 · **Issues**: #79, #176

## 1. What this design does NOT guarantee

**Rule 7: state the bound honestly.** The operator compiles tool configuration from the ACTIVE revision's `spec.tools` into one per-Agent tool endpoint. That is NOT caller isolation: any Pod that reaches that endpoint gets the same policy. Held candidates and retained revisions are not excluded by identity — they reach the same Backend if they reach the hostname. The rate limit's `source.address` key is the downstream IP per proxy instance, not an Agent or caller identity; a NAT or load balancer collapses distinct callers. This bound is the owner's call: **Q1**.

## 2. Charter

**Plane**: fast (technique). **Socket**: gateway-filter (AgentgatewayPolicy targeting a route and backend). **Pods added**: 0. **Stateful deps touched**: none. **Primitives used**: Tool (MCP).

## 3. Object path (agentgateway 1.8.1)

```
           ┌─────────────────────────────────────────────────────────────────┐
           │  Agent (spec.tools[0] binding)                                 │
           └────────────────────┬────────────────────────────────────────────┘
                                │ compiles
                                ▼
  ┌─────────────────────────────────────────────────────────────────────────┐
  │ HTTPRoute  <agent>-tools                                                │
  │   parentRefs: Gateway/<gw>, sectionName: tools                          │
  │   hostnames: ["<agent>.tools.<suffix>"]                                 │
  │   backendRefs: [{kind: AgentgatewayBackend, name: <agent>-tools}]       │
  └────────────────────┬────────────────────────────────────────────────────┘
                       │ routes to
                       ▼
  ┌─────────────────────────────────────────────────────────────────────────┐
  │ AgentgatewayBackend  <agent>-tools                                      │
  │   spec.static: {host, port}   # from admin-approved ToolBinding.target │
  │   spec.policies.mcp.authorization:                                      │
  │     action: Allow                                                       │
  │     policy.matchExpressions: ["mcp.tool.name in [...]"]                │
  └────────────────────┬────────────────────────────────────────────────────┘
                       │ if rateLimitPerMinute > 0
                       ▼
  ┌─────────────────────────────────────────────────────────────────────────┐
  │ AgentgatewayPolicy  <agent>-tools-ratelimit                             │
  │   targetRefs: [{kind: HTTPRoute, name: <agent>-tools}]                  │
  │   spec.traffic.rateLimit.conditional:                                   │
  │     - condition: 'mcp.methodName == "tools/call"'                       │
  │       policy.local: [{requests: N, unit: Minutes, key: source.address}] │
  └─────────────────────────────────────────────────────────────────────────┘
```

| Field path (1.8.1 CRD) | Evidence |
|------------------------|----------|
| `AgentgatewayBackend.spec.static.{host,port}` | Backend CRD `static` block; e2e `mcp_test.go:449` |
| `AgentgatewayBackend.spec.policies.mcp.authorization.action` | Backend CRD; enum `Allow`/`Deny`/`Require` |
| `AgentgatewayBackend.spec.policies.mcp.authorization.policy.matchExpressions` | CEL string array, maxItems 256 |
| `AgentgatewayPolicy.spec.traffic.rateLimit.conditional[].condition` | CEL, max 16384 chars |
| `AgentgatewayPolicy.spec.traffic.rateLimit.conditional[].policy.local[].{requests,unit,key}` | `unit` enum `Hours`/`Minutes`/`Seconds` |
| `AgentgatewayBackend.status.conditions[].type=Accepted` | Backend status; `observedGeneration` available |
| `AgentgatewayPolicy.status.ancestors[].conditions[].type` | `Accepted`, `Attached`; ancestor carries `controllerName` |

**Rate-limit throttling behaviour (1.8.1)**: exceeding the limit returns HTTP 200 with an MCP JSON-RPC error (`result.isError`), not HTTP 429. The e2e asserts this.

## 4. API addition

```go
// ToolBinding grants one MCP tool server. At most ONE binding is accepted in v0.6;
// more than one is refused at admission with reason "spec.tools holds at most one
// binding in this release".
type ToolBinding struct {
    // Name of the MCP server (Connector tool facet or MCPServer CR), resolved in
    // the Agent's namespace.
    Name string `json:"name"`
    // Target is the administrator-approved destination: {host, port}.
    // +kubebuilder:validation:Required
    Target ToolTarget `json:"target"`
    // AllowedTools names the MCP tools this Agent may call; others are filtered
    // from tools/list and refused on tools/call. Empty means all tools allowed.
    // +kubebuilder:validation:MaxItems=64
    // +kubebuilder:validation:items:Pattern=^[a-z][a-z0-9_]*$
    AllowedTools []string `json:"allowedTools,omitempty"`
    // RateLimitPerMinute is calls/minute for tools/call on this binding.
    // Zero or absent means no rate limit compiled.
    // +kubebuilder:validation:Minimum=0
    RateLimitPerMinute int32 `json:"rateLimitPerMinute,omitempty"`
    RequiresApproval   bool  `json:"requiresApproval,omitempty"`
}
type ToolTarget struct {
    Host string `json:"host"`
    Port int32  `json:"port"`
}
```

**Revision projection**: `tools[].target`, `tools[].allowedTools`, and `tools[].rateLimitPerMinute` are classified as minting fields in `internal/revision/revision.go`. A change to any mints a new revision.

**Admission**: `spec.tools.size() > 1` is refused. The destination is `ToolTarget`, not a Connector/MCPServer reference (the control plane is unbuilt).

## 5. Lifecycle

| Event | Behaviour |
|-------|-----------|
| **Source of intent** | The ACTIVE revision's stored `spec.tools` (from `status.activeRevision`'s material). |
| **Candidate held** | The active revision's intent stands; candidate gets nothing. |
| **Pin (`spec.release.targetRevisionDigest`)** | The PINNED revision's tool intent, recorded in its revision material. |
| **Promotion** | The pass that writes `status.activeRevision` patches the Backend and Policy to the new spec; NO atomic cutover claim. |
| **Removal of last binding** | The objects are deleted. |
| **Loss of eligibility** (gateway disabled, `tools` absent) | The objects are deleted. |

**Ownership and cleanup**: explicit teardown using the name + Agent-UID label model (`httproute.go` pattern). No cross-namespace `ownerReferences`. Objects carry `assayd.dev/agent-uid: <Agent.metadata.uid>`. On reconcile, labelled objects in the run namespace whose Agent is gone are deleted.

**Exact reconciliation (rule 6)**: removing `rateLimitPerMinute` removes the Policy live; reducing `allowedTools` updates the Backend's CEL live. A drift between the stored revision and the objects is corrected on the next pass.

**RBAC**: the operator ServiceAccount needs `agentgatewaybackends` and `agentgatewaypolicies` in `agentgateway.dev`, verbs `get`, `list`, `watch`, `create`, `update`, `patch`, `delete`.

## 6. Status: `ToolPolicyApplied`

A tool-specific condition that does NOT touch `GovernanceSkipped` or A2A `Ready`.

| Reason | Trigger | Consequence |
|--------|---------|-------------|
| `ToolPolicyHealthy` | Backend `Accepted=True` at current gen AND (no Policy OR Policy `Accepted=True/Valid` AND `Attached=True` on Gateway ancestor) | `ToolPolicyApplied=True` |
| `ToolBackendRejected` | Backend `Accepted=False` | `ToolPolicyApplied=False`; message carries Gateway reason |
| `ToolBackendPartiallyValid` | Backend `Accepted=True` with `reason=PartiallyValid` | `ToolPolicyApplied=False` |
| `ToolPolicyRejected` | Policy `Accepted=False` | `ToolPolicyApplied=False`; message carries Gateway reason |
| `ToolPolicyNotAttached` | Policy `Attached=False` on Gateway ancestor (not synthetic StatusSummary) | `ToolPolicyApplied=False` |
| `ToolPolicyPending` | Gateway has not reported at current generation | `ToolPolicyApplied=Unknown`; holds prior broken report |
| `ToolPolicyReadError` | Local read/list error | `ToolPolicyApplied=Unknown`; requeue |

Requeue on status-only changes via the Backend and Policy watches. Every reason lives in `internal/refgen/reasons.yaml`.

## 7. Closing #176

### 7.1 Backend admission reservation

`AgentgatewayBackend` writes in labelled run namespaces (`assayd.dev/run-namespace: "true"`) are reserved to the operator ServiceAccount and `admission.extraOperators`. `toolRouteWriters` stays ROUTE-ONLY.

```yaml
# admission.yaml addition
- expression: |
    !(request.namespace in namespaces.filter(n, n.metadata.labels.?['assayd.dev/run-namespace'].orValue('') == 'true'))
    || variables.operator
  message: "AgentgatewayBackends in labelled run namespaces are authored by the assayd operator alone..."
```

### 7.2 HTTPRoute and GRPCRoute in run namespaces

HTTPRoute and GRPCRoute writes in labelled run namespaces from non-operators are refused, matching `admission.yaml:~107-130,155-169`. Finalizer-removal updates and garbage collection are preserved by the existing `variables.touched` check.

**Positive case**: a listed `toolRouteWriters` identity still publishes on `tools` from the tools namespace (not a run namespace), with a non-serving hostname.

## 8. Test matrix

| Behaviour | Layer | Killing mutation |
|-----------|-------|------------------|
| Backend + route emitted for eligible Agent | envtest | Delete emit call → no objects |
| No objects for `tools: []` | envtest | Remove eligibility check → objects exist |
| Objects deleted when last binding removed | envtest | Remove teardown call → objects remain |
| Rate-limit removal updates Policy live | envtest | Skip Policy patch → stale Policy |
| `ToolPolicyApplied=False` on `Accepted=False` | envtest | Remove status read → no condition |
| `Attached=True` required for healthy | envtest | Accept on `Accepted` alone → false healthy |
| Allowlist filters tools/list | e2e | Set CEL to `true` → all tools visible |
| Allowlist refuses tools/call | e2e | Remove allowlist → tool callable |
| Rate limit returns MCP error (not 429) | e2e | Remove rateLimit → no throttle; A2A control task completes |
| Backend in run namespace refused for non-operator | conformance | Grant RBAC first → admission refuses |
| Route in run namespace refused for toolWriter | conformance | GC control: finalizer removal allowed |
| >1 binding refused at admission | envtest | Remove size check → >1 accepted |

The e2e replaces BOTH hand-authored allowlists (`test/e2e/mcp_test.go:~117`, `~305`).

## 9. Open questions

| # | Question | Recommendation |
|---|----------|----------------|
| **Q1** | The endpoint policy is NOT caller isolation (§1). Accept this bound for v0.6? | **Yes**: caller identity needs JWT or mTLS on the tool path, neither built. State the bound in `docs/status.md`. |
| **Q2** | Rate-limit key: should it be configurable, or hardcoded `source.address`? | **Hardcode** for v0.6. `jwt.sub` awaits JWT auth on the tool path. |
| **Q3** | Should `extraOperators` be allowed to write Backends? | **Yes**: they are already trusted for routes, same posture. |

## 10. Scope cut if this fails

Ship #176 alone (the admission rules), defer #79 (the tool policy objects). The admission changes are standalone and close the security gap. `toolRouteWriters` can still publish hand-authored backends and policies in the tools namespace.

## 11. Resulting ADRs

None required. This design operates under ADR-0036's lightweight track.
