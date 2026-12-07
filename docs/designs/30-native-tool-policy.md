# Design 30: Native tool policy (tool allowlist and rate limit)

- **Status**: not approved — round 3 under an owner exception to ADR-0036's two-round limit (2026-12-07). The human's approvals, by design and part, are listed in `docs/designs/README.md`.
- **Phase**: P1 · **Size**: S · **Author**: WS-2b · **Date**: 2026-12 · **Issues**: #79, #176

The operator emits native agentgateway objects — an `HTTPRoute`, `AgentgatewayBackend` (admin-authored) and `AgentgatewayPolicy` — to compile `spec.tools` into a tool allowlist and rate limit for the serving revision. The gateway's `Accepted`/`Attached` status is reported without probing. This design runs after #176, which reserves Backend writes in run namespaces to the operator.

**Bound.** This is not caller isolation. Any Pod in the cluster that can reach the gateway and knows the tool hostname gets that Agent's tool policy — held or retained revisions, other workloads, everything. Direct egress to the MCP server is ungoverned without NetworkPolicy (#78). The design is per-Agent traffic policy, not access control.

## Destination authority

**An administrator authors the Backend, not the Agent author.** The chart's tools namespace (the namespace the `tools` listener admits, which is the Gateway's namespace under `from: Same`) holds one `AgentgatewayBackend` per MCP server, with `spec.mcp.targets[]` naming its static endpoints. The Agent's `spec.tools[].backendRef.name` names that admin Backend; the author never names a host.

After #176, only trusted principals can author a Backend: `extraOperators` and a new `admission.backendWriters`, via the same admission reservation in every namespace. The operator is NOT a backendWriter and never writes an `AgentgatewayBackend`; admission keeps it that way. `extraOperators` may also write tool Backends (Q3: recommended yes; they already hold operator-equivalent trust and can label a namespace, so denying them Backend writes adds nothing).

The operator refuses a ref to a Backend that:
- does not exist in the tools namespace,
- is not in the tools namespace (checked by name, not by cross-namespace lookup), or
- lacks the label `assayd.dev/tool-backend: "true"` (reserved by the same admission, so labelling is trusted).

Refusal sets `ToolPolicyApplied=False`, reason `ToolBackendNotApproved`, emits nothing, and continues the reconcile. Revocation: deleting or unlabelling the Backend makes the operator delete the Agent's route and policy on the next pass (a watch on labelled Backends in the tools namespace).

## The endpoint

The operator writes a per-Agent `HTTPRoute` IN THE TOOLS NAMESPACE (so `from: Same` admits it) named `<agent>-<nshash>-tools`, where `<nshash>` is the first 8 hex characters of SHA-256(Agent namespace), making it namespace-unique. Its hostname is `<agent>.<namespace>.tools.<suffix>` (checked against RFC 1123: 253 characters max, each label ≤63; an Agent name of 52 and namespace of 63 fit). `parentRefs` names the assayd Gateway, `sectionName: tools`. It carries ONE `backendRef`: `{group: agentgateway.dev, kind: AgentgatewayBackend, name: <admin-backend>}`.

Ownership is name plus Agent-UID labels (`assayd.dev/agent-uid`), since cross-namespace `ownerReferences` are unsupported. The operator needs RBAC for `httproutes` and `agentgatewaypolicies` in the tools namespace. The chart knows the tools namespace: it is `gateway.namespace` (or its fallback `.Values.namespace`), where the Gateway lives.

The client learns the URL: the operator injects the per-binding host into the Pod env as `ASSAYD_TOOL_<NAME>_HOST` (where `<NAME>` is the binding's `name` uppercased with hyphens to underscores), alongside the existing `ASSAYD_GATEWAY_URL`. This mints a new revision (the env is in the pod template), which is correct: the tool binding is capability. `docs/agent-contract.md` gains a row for `ASSAYD_TOOL_<NAME>_HOST` (Q4).

#176's run-namespace route refusal does not affect these routes, because they live in the tools namespace, not a run namespace.

## Policy

One `AgentgatewayPolicy` per Agent in the tools namespace, `targetRefs: [{group: gateway.networking.k8s.io, kind: HTTPRoute, name: <the per-Agent route>}]`. It carries:

- `backend.mcp.authorization` with an `Allow` action and `matchExpressions` containing `mcp.tool.name in [<allowedTools>]` (CEL list membership).
- When set, `traffic.rateLimit.conditional[]` on `mcp.methodName == "tools/call"` with `policy.local [{requests, unit: Minutes, key: source.address}]`.

The vendored 1.8.1 CRD's `spec.x-kubernetes-validations` **permit** `backend.mcp` + `traffic` on an HTTPRoute target. Extracted from `test/conformance/testdata/agentgateway-crds-1.8.1.tgz`:
- `backend.mcp may not be used with a Service target` — permits non-Service targets.
- `the 'traffic' field can only target a Gateway, ListenerSet, GRPCRoute, HTTPRoute, or InferencePool` — permits HTTPRoute.
- No rule forbids `backend` + `traffic` together.

**But the schema does not prove 1.8.1 ENFORCES route-attached `backend.mcp.authorization` on that route's backend.** Make that a GATING conformance-cluster measurement before any code:
1. The allowlist filters `tools/list` and refuses `tools/call` through the route.
2. The rate limit throttles as MCP `result.isError` with HTTP 200, not 429.
3. Another route to the same Backend is unaffected (the per-Agent isolation of the policy).

If enforcement fails, the stated fallback is a per-Agent admin Backend with inline `spec.mcp.authorization`, and stop.

## API

`spec.tools[]` is exactly ONE binding in this slice (`maxItems: 1` in the CRD or XValidation message ≤200 runes per design 28). Fields:
- `name`: a binding identifier only; no resolution claimed; existing validation.
- `backendRef.name`: the name of the admin Backend in the tools namespace.
- `allowedTools`: `[]string`, maxItems 64, the MCP tool-name pattern.
- `rateLimitPerMinute`: `*int32`, min 1.

Existing stored bindings without a `backendRef` compile to nothing and are reported as `ToolBindingIncomplete`; nothing is emitted.

## Revision intent

The tool fields are part of the revision material's full digest (a snapshot stored in revision material, as env sources are; check `material.go`). The source of intent is the ACTIVE revision's material (the pinned one under `spec.release.targetRevisionDigest`); a held candidate's intent is not applied. Missing material: emit nothing and report `ToolPolicyPending` with a message naming the cause.

**Teardown.** On Agent deletion, the finalizer deletes the tools-namespace route FIRST, then the policy; this order ensures the policy never targets a missing route. On `gateway.enabled=false`, or on losing eligibility (binding removed, Backend unlabelled), the same cleanup. Exact field ownership (rule 6): removing the limiter from the spec removes it live.

## Status

`ToolPolicyApplied`, separate from `Ready`/`GovernanceSkipped`. True only when:
- the route reads `Accepted=True` and `ResolvedRefs=True` at its current generation from the assayd Gateway, AND
- the policy has an ancestor for the assayd Gateway / agentgateway controller (NOT the synthetic `StatusSummary`) with `Accepted=True` reason `Valid` and `Attached=True` at its current generation.

**Reasons** (all in `internal/refgen/reasons.yaml`):
| Reason | Meaning |
|---|---|
| `ToolBackendNotApproved` | Backend missing, wrong namespace, or unlabelled |
| `ToolBindingIncomplete` | No `backendRef` in the binding |
| `ToolRouteNotAccepted` | Gateway did not accept the route at its current generation |
| `ToolPolicyRejected` | Gateway rejected the policy (`Accepted=False`) |
| `ToolPolicyPartiallyValid` | Gateway accepted with caveats (`PartiallyValid`) |
| `ToolPolicyNotAttached` | Gateway did not attach the policy to its ancestor |
| `ToolPolicyPending` | Stale or absent evidence; the message says so |
| `ToolPolicyWriteFailed` | Operator failed to write the route or policy |

Carry the Gateway's reason and message. This is CONTROL-PLANE EVIDENCE, not proof of enforcement. The watch on policies and routes is label-selected (`assayd.dev/agent-uid`).

## Charter

Traffic / gateway-filter socket. Existing primitives: Tool (MCP), Resource (CRD). No sixth primitive.

## Open questions

| # | Question | Recommendation |
|---|---|---|
| Q1 | The endpoint policy is NOT caller isolation. Held or retained revisions share the same Backend, and direct ungoverned egress to the destination remains possible from any Pod. Accept this bound for v0.6? | Yes — scope it and state it. |
| Q2 | The rate-limit key `source.address` is the downstream IP per proxy; a NAT or load balancer collapses distinct callers. Accept this bound? | Yes — it is what the gateway offers; document it. |
| Q3 | Should `extraOperators` be allowed to choose gateway destinations (write tool Backends)? | Yes — they already hold operator-equivalent trust; can label namespaces, write policies, and their ServiceAccount is in the admission policy. |
| Q4 | The env var name `ASSAYD_TOOL_<NAME>_HOST` and contract change: acceptable? | Yes — follows existing pattern; update `docs/agent-contract.md`. |

## Evidence table

| Claim | Evidence |
|---|---|
| `backend.mcp` + `traffic` valid on HTTPRoute target | CRD x-kubernetes-validations in `test/conformance/testdata/agentgateway-crds-1.8.1.tgz` permit it |
| Route-attached `backend.mcp.authorization` enforced | GATING conformance-cluster measurement required |
| Rate limit returns MCP `result.isError` (HTTP 200) | GATING conformance-cluster measurement required |
| Per-route policy isolation | GATING conformance-cluster measurement required |

## Test matrix

| Behaviour | Layer | Killing mutation |
|---|---|---|
| Destination refused: missing Backend | envtest | Remove the existence check |
| Destination refused: wrong namespace | envtest | Remove the namespace check |
| Destination refused: unlabelled Backend | envtest | Remove the label check |
| Revocation: unlabel → route deleted | envtest | Remove the Backend watch reconcile |
| Held→promoted→pinned intent: held allowlist not applied | envtest | Use candidate material instead of active material |
| Held→promoted→pinned intent: promotion applies new allowlist | envtest | Skip policy write on promotion |
| Held→promoted→pinned intent: pinning back restores old allowlist | envtest | Skip policy update on pin |
| Finalizer cleanup: route deleted first | envtest | Reverse deletion order |
| Gateway-disable cleanup | envtest | Skip cleanup path |
| Limiter removal drift | envtest | Skip policy update when limiter removed |
| Each status reason (all 8) | envtest | Remove the reason's condition write |
| `Accepted=True` alone not healthy | envtest | Remove `Attached=True` check |
| Synthetic ancestor not counted | envtest | Accept synthetic `StatusSummary` |
| Second binding refused | envtest / admission | Remove maxItems validation |
| e2e: allowlist via operator's route | e2e | Replace BOTH hand-authored allowlists in `test/e2e/mcp_test.go` ~117 and ~305 |
| e2e: rate-limit boundary with A2A control | e2e | Disable rate limit and expect calls to succeed |
| e2e: isolation of second Agent's route on same Backend | e2e | Use shared policy |
| GATING: route-attached authorization filters | conformance-cluster | None — gate, do not build if it fails |
