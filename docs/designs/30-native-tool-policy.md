# Design 30: Native tool policy (tool allowlist and rate limit)

- **Status**: not approved — proposed. The human's approvals, by design and part, are listed in `docs/designs/README.md`.
- **Phase**: P1 · **Size**: S · **Author**: WS-2b · **Date**: 2026-12
- **Issues**: #79, #176

## 1. Decision

**The operator emits native agentgateway objects — an `AgentgatewayBackend` and an `AgentgatewayPolicy` — to compile `spec.tools` into a tool allowlist and rate limit, for the serving revision only.** The gateway's `Accepted` and `Attached` status is reported; no probing. No grants are emitted for retained revisions. `spec.budget` stays refused (ADR-0030 step 1, design 03 §3.1).

## 2. Objects emitted

For each eligible Agent the operator emits:

| Object | Name | Namespace | Owner |
|--------|------|-----------|-------|
| `AgentgatewayBackend` | `<agent>-tools` | run namespace | Agent |
| `AgentgatewayPolicy` | `<agent>-tools-policy` | run namespace | Agent |

**Eligibility**: a gateway-enabled Agent with at least one entry in `spec.tools`. An Agent with `spec.tools: []` or `spec.tools` absent emits neither object.

**Ownership**: the Agent is the `ownerReference` controller, so deletion cascades.

### 2.1 AgentgatewayBackend

```yaml
apiVersion: agentgateway.dev/v1alpha1
kind: AgentgatewayBackend
metadata:
  name: <agent>-tools
  namespace: <run-namespace>
  ownerReferences: [{ apiVersion: assayd.dev/v1alpha1, kind: Agent, name: <agent>, controller: true }]
  labels:
    assayd.dev/agent: <agent>
    assayd.dev/managed-by: assayd-operator
spec:
  mcp:
    url: <tool-binding-target>   # resolved from spec.tools[0].name via Connector or MCPServer
```

**Target resolution**: each `ToolBinding.Name` resolves in the Agent's namespace to a Connector tool facet or an `MCPServer` CR; names are unique across both kinds (design 11 §4). The `<agent>-tools` backend targets the first entry's resolved URL. Multiple tool servers require one Backend per server; a future change may fan out.

### 2.2 AgentgatewayPolicy

```yaml
apiVersion: agentgateway.dev/v1alpha1
kind: AgentgatewayPolicy
metadata:
  name: <agent>-tools-policy
  namespace: <run-namespace>
  ownerReferences: [{ apiVersion: assayd.dev/v1alpha1, kind: Agent, name: <agent>, controller: true }]
  labels:
    assayd.dev/agent: <agent>
    assayd.dev/managed-by: assayd-operator
spec:
  targetRefs:
    - group: agentgateway.dev
      kind: AgentgatewayBackend
      name: <agent>-tools
  backend:
    mcp:
      authorization:
        action: Allow
        policy:
          matchExpressions:
            - <CEL expression from compiled spec.tools allowlist>
  traffic:
    rateLimit:
      local:
        - key: "jwt.sub"           # per-caller bucket, once JWT auth is wired
          requests: <compiled limit>
          unit: Minutes
```

**Tool allowlist**: compiled from `spec.tools[].name` into a CEL `matchExpressions` allow rule. Example: `mcp.tool.name in ['get_weather', 'search']`. Tools not listed are filtered from `tools/list` and refused on `tools/call` with an MCP error.

**Rate limit**: the `traffic.rateLimit.local` block emits a per-caller bucket using a CEL key (e.g. `jwt.sub` or `source.address`). The rate is compiled from a new `ToolBinding.RateLimit` field (see §4). If no rate limit is specified, the block is omitted.

## 3. Attachment and serving revision

### 3.1 What they attach to

The `AgentgatewayPolicy` targets the `<agent>-tools` `AgentgatewayBackend` via `targetRefs`. The Backend is reachable from a tool route the administrator authors (or that `admission.toolRouteWriters` creates) on the Gateway's `tools` listener. The serving route (`<agent>-serving`) does NOT use this Backend; it reaches the Agent's revision Service directly.

### 3.2 Serving revision selection

The objects are emitted **only for the serving revision** — the revision named by `status.activeRevision`. No Backend or Policy is emitted for a candidate under evaluation or for retained revisions the rollback mechanism keeps.

**Rationale**: a retained revision's bindings may differ from the current spec, and design 03's decision (ADR-0034 §3.2) is that `-auth` follows the current spec. Extending grants to retained revisions would require intersection logic the scope excludes.

### 3.3 On promotion and rollback

| Event | Behaviour |
|-------|-----------|
| **Promotion** | The pass that writes `status.activeRevision` to the new revision also updates `<agent>-tools` and `<agent>-tools-policy` to reflect the new revision's compiled `spec.tools`. The objects are updated in place (patch by name + UID label). |
| **Rollback (pin)** | A rollback is a spec edit that sets `spec.release.pin`; it does NOT re-emit old bindings. The current spec's `spec.tools` compiles the policy, matching `-auth`'s rule. |
| **Deletion** | `ownerReference` cascade deletes both objects. |

## 4. API addition: spec.tools rate limit

`ToolBinding` gains an optional `rateLimit` field:

```go
type ToolBinding struct {
    Name             string `json:"name"`
    RequiresApproval bool   `json:"requiresApproval,omitempty"`
    // RateLimit is calls per minute for this tool binding. Zero or absent means no limit compiled.
    // +optional
    RateLimit int32 `json:"rateLimit,omitempty"`
}
```

The CRD validation ensures `rateLimit >= 0`. Budgets (`spec.budget`) remain refused at admission.

## 5. Status conditions

| Condition | Reason | Trigger | Consequence |
|-----------|--------|---------|-------------|
| `ToolPolicyApplied=True` | `ToolPolicyAccepted` | Gateway reports `Accepted=True` on `<agent>-tools-policy` | Informational |
| `ToolPolicyApplied=False` | `ToolBackendNotAccepted` | Gateway reports `Accepted=False` on `<agent>-tools` | `Ready=False`, phase `Degraded` |
| `ToolPolicyApplied=False` | `ToolPolicyNotAccepted` | Gateway reports `Accepted=False` on `<agent>-tools-policy` | `Ready=False`, phase `Degraded` |
| `ToolPolicyApplied=False` | `ToolPolicyNotAttached` | Gateway reports `Attached=False` on `<agent>-tools-policy` | `Ready=False`, phase `Degraded`; `GovernanceSkipped=True` with reason `ToolPolicyNotAttached` |

**No probing**. Unlike `-auth`, the tool policy is reported from the Gateway's status alone. `Attached=True` is trusted without a request through the backend. The e2e validates enforcement with real MCP calls.

**Unknown readings hold a standing report** (design 03 A80's rule): if the Gateway has not reported at the current generation, a prior broken report is re-asserted rather than cleared.

## 6. Closing #176: Backend reservation and route scoping

Design 07 A6.15 recorded two gaps. This design closes both:

### 6.1 AgentgatewayBackend admission reservation

**Gap**: an `AgentgatewayBackend` is not reserved by admission and can name an Agent's revision Service as a static host.

**Fix**: add `AgentgatewayBackend` to the chart's admission policy, reserved to `admission.toolRouteWriters` plus the operator's own ServiceAccount. The rule:

- `agentgatewaybackends` in `agentgateway.dev` is refused for identities NOT in `admission.toolRouteWriters` and NOT the operator ServiceAccount.
- The refusal message names the reservation and the values flag.

This prevents a tool route writer from authoring a Backend whose `spec.static.host` reaches an Agent's Service, bypassing `-auth`.

### 6.2 Tool route in run namespace

**Gap**: a tool route in a run namespace can reach an Agent on a tool listener without its `<agent>-auth`.

**Fix**: the chart's admission policy refuses an HTTPRoute in a namespace labelled `assayd.dev/run-namespace: "true"` from any identity in `admission.toolRouteWriters`. The operator reserves that label (design 07 A5.9). The rule:

- An HTTPRoute in a run namespace is refused unless authored by the operator ServiceAccount.
- A tool route writer who also holds `httproutes` RBAC in a run namespace is blocked at admission, not just RBAC.

This closes the path where a writer creates a route in a run namespace whose `backendRefs` name an Agent's Service with no `ReferenceGrant` and no `-auth` policy.

## 7. What is NOT guaranteed

Rule 7: state only what the code enforces.

- **Multiple tool servers per Agent**: this design emits one Backend for `spec.tools[0]`. Multiple servers require a fan-out change.
- **Tool-level rate limits**: the rate limit applies per-binding, not per-tool-name. A single-tool binding is equivalent.
- **Cross-namespace tool references**: `ToolBinding` resolves in the Agent's namespace only (design 24 §4.1 reasoning).
- **Retained-revision grants**: a rollback or retained revision gets no policy of its own.
- **Probed enforcement**: the tool policy is reported from status, not measured by a request. The e2e is the enforcement proof.

## 8. Testing

### 8.1 envtest

| Row | Asserts | Mutation that must kill it |
|-----|---------|---------------------------|
| `TestToolPolicyEmittedForEligibleAgent` | An Agent with `spec.tools` gets `<agent>-tools` and `<agent>-tools-policy` | Delete the emit call; row fails (no objects) |
| `TestToolPolicyNotEmittedForEmptyTools` | An Agent with `spec.tools: []` gets neither object | Delete the eligibility check; row fails (objects exist) |
| `TestToolPolicyOwnerReference` | Both objects have `ownerReferences` controller=true | Drop the ownerRef; row fails (cascade broken) |
| `TestToolBackendNotAcceptedDegraded` | `Accepted=False` on Backend → `ToolPolicyApplied=False/ToolBackendNotAccepted`, `Ready=False` | Remove the status read; row fails (no condition) |
| `TestToolPolicyNotAttachedGovernanceSkipped` | `Attached=False` → `GovernanceSkipped=True/ToolPolicyNotAttached` | Remove the composition; row fails (wrong reason) |

### 8.2 e2e

| Row | Asserts | Mutation that must kill it |
|-----|---------|---------------------------|
| `TestToolAllowlistFiltersDisallowedTools` | A tool not in `spec.tools` is absent from `tools/list` and refused on `tools/call` | Drop the allowlist CEL; row fails (tool visible) |
| `TestToolRateLimitEnforced` | Exceeding `rateLimit` returns `429` | Drop the rateLimit block; row fails (no 429) |

The e2e's hand-authored `backend.mcp.authorization` allowlist in `test/e2e/mcp_test.go` (~line 519) is removed; the operator-emitted policy replaces it.

### 8.3 conformance-cluster (owed)

| Row | Asserts |
|-----|---------|
| `TestBackendReservationPreventsStaticHostBypass` | An identity in `toolRouteWriters` cannot create an `AgentgatewayBackend` whose `spec.static.host` reaches an Agent's Service |
| `TestRunNamespaceRouteRefusedForToolWriter` | An HTTPRoute in a run namespace from a `toolRouteWriters` identity is refused at admission |

## 9. Open questions

| # | Question | Recommendation |
|---|----------|----------------|
| Q1 | Should `spec.tools` grow a tool-name allowlist field (e.g. `tools[].allow: [name1, name2]`) beyond binding-level on/off? | **No for v0.6**: the binding is the allowlist; named tools require a schema change. Revisit post-v0.6 if callers need finer control. |
| Q2 | Should the rate limit key be configurable, or hardcoded to `source.address` (pre-JWT)? | **Hardcode `source.address` for v0.6**: JWT auth on the tool path is unbuilt. Document the future `jwt.sub` path. |
| Q3 | The admission reservation names `admission.toolRouteWriters` for Backends. Should there be a separate `admission.backendWriters`? | **No**: keep one list for tool-path authoring. A separate list splits a single concern. |

## 10. Resulting ADRs

None required. This design operates under ADR-0036's lightweight track and ADR-0034's scope (design 03 frozen; new work gets its own design).
