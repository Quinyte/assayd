# Design 30: Native tool policy (tool allowlist and rate limit)

- **Status**: not approved — round 4 under an owner exception to ADR-0036's two-round limit (2026-12-07). The human's approvals, by design and part, are listed in `docs/designs/README.md`.
- **Phase**: P1 · **Size**: M · **Author**: WS-2b · **Date**: 2026-12 · **Issues**: #79, #176

The operator emits native agentgateway objects — an `HTTPRoute` and `AgentgatewayPolicy` in the Gateway namespace — to compile `spec.tools` into a tool allowlist and rate limit for the SERVING revision. Admin-authored `AgentgatewayBackend`s name the destinations; the operator never writes a Backend. This design requires #176's admission reservation.

**Owner-accepted limit (2026-12-07).** A candidate's evals cannot exercise the tool policy it will inherit: one shared tool hostname carries only the serving revision's policy. Tool policy takes effect when a revision starts serving; the eval gate checks A2A answers, not the allowlist. Held or retained revisions, and any Pod that knows the hostname, share the same policy. Direct egress to the MCP server is ungoverned without NetworkPolicy (#78).

## Destination authority

An administrator authors one `AgentgatewayBackend` per MCP server in the Gateway namespace, with `spec.mcp.targets[]`. The Agent's `spec.tools[].backendRef.name` names that Backend; the author never names a host.

**#176 admission rules (prerequisite).** The same allowlist (the operator, `extraOperators`, `admission.backendWriters`) reserves Backend CREATE/UPDATE in EVERY namespace, and reserves the opt-in label `assayd.dev/tool-backend`. The operator itself is NOT a backendWriter: it gets READ ONLY (`get/list/watch`) on `AgentgatewayBackend`s, namespace-scoped to the Gateway namespace, and never writes one. #79 code requires the #176 reservation to be installed: on startup, check the ValidatingAdmissionPolicy exists (like `LabelAuthorityAbsent`; owed if not built by #176). Pre-existing labelled Backends from before the reservation: an upgrade note says to audit them.

**Trust statement.** A backendWriter can retarget an approved Backend to a revision Service or the control plane. That is trusted, not prevented — a backendWriter already holds equivalent privileges.

The operator refuses a binding whose Backend does not exist, is not in the Gateway namespace, or lacks `assayd.dev/tool-backend: "true"`. Refusal sets `ToolPolicyApplied=False`, reason `ToolBackendNotApproved`, emits nothing, and continues. A read error is `ToolBackendUnreadable`.

## Publication order

The route is created PREPARED (no `backendRefs`), mirroring `-auth` prepared routes in `httproute.go`. The policy is written, targeting the route. The route's `backendRef` is added only after the policy reads `Accepted=True` reason `Valid` AND `Attached=True` at its current generation, for the exact Gateway, the `tools` listener, and the agentgateway controller. On a change of Backend or allowlist: withdraw forwarding (strip `backendRefs`), update the policy, wait for attachment, then re-publish. This is a control-plane barrier, not a dataplane acknowledgement.

## Revocation

Watch Backends in the Gateway namespace (deletion and label loss), and map them to every Agent whose ACTIVE or PINNED material names the Backend, even if the current spec names another. Recheck eligibility live on every pass; withdraw the route on lost eligibility or unreadable intent. Converge eventually. A same-name replacement Backend: re-checked by the label and its UID recorded in `status.toolPolicy`; a UID change withdraws and re-publishes through the publication order. Deliberate retargeting by a backendWriter: documented as withdraw-first.

## Tools namespace

The chart-managed `tools` listener admits the Gateway's own namespace (`from: Same`, `gateway.yaml` ~120-128). The e2e harness currently admits a separate `TOOLS_NS` (`hack/e2e.sh` ~454-464); the harness aligns to the chart: the operator writes routes/policies into the Gateway namespace, which the chart knows as `gateway.namespace`. Change: remove the separate `TOOLS_NS` logic from `hack/e2e.sh` and use the Gateway namespace. RBAC: existing ClusterRole verbs already cover routes and policies; add only namespace-scoped Backend `get/list/watch` to the Gateway namespace. #176's run-namespace route rule does not touch the Gateway namespace, and A6.15 exempts the operator.

## Conformance gate

Two routes to the SAME Backend with OPPOSITE allowlists; positive AND negative `tools/list` and `tools/call` checks on both. Rate limit: from one stable source through one proxy, exhaust route A, then prove route B and an A2A control still work. Record the actual throttle response (expected: MCP `result.isError` with HTTP 200). Fallback: an admin per-Agent Backend using `spec.mcp.authorization`, provisioned by a backendWriter, with the route limiter retained and re-measured. If either check fails, STOP for an owner decision. See `docs/research/30-tool-policy-evidence-2026-12.md`.

## Revision and material

`internal/revision/revision.go` ~360-362: project `backendRef.name`, `allowedTools`, and `rateLimitPerMinute` explicitly into the revision digest. The env var is a fixed `ASSAYD_TOOL_HOST`, a single binding, rendered from revision intent (not live Backend eligibility). Keep the existing `ASSAYD_GATEWAY_URL` + Host-header path in `agent-contract.md`; document Host-header usage. An empty `allowedTools` is refused at admission (a misconfiguration). `requiresApproval: true` is visibly refused with `ToolBindingUnsupported`, not silently published.

A dedicated immutable record of tool intent per revision, using the same mechanism as env-source copies in `material.go`: a ConfigMap in the run namespace, labelled with the agent UID and revision, annotated with the full digest, with the same retention and GC. Pre-upgrade absence (a revision minted before this feature): no tool intent, emits nothing, reported as `ToolIntentAbsent`. Lost material (digest mismatch): routes withdrawn, `ToolIntentLost`. Select by `status.activeRevision`, not by the requested pin.

## Route identity

Reserve the managed route's identity: an admission rule (in #176's policy) refuses non-operator writes to routes and policies in the Gateway namespace carrying the operator's managed labels (`assayd.dev/agent-uid`), and refuses deletes of them by non-operators. Use a collision-safe name: `<agent>-<full-ns-hash>-tools` with a UID label check before any write; refuse to adopt an object whose UID label differs.

## Teardown

Route first, because the route must not outlive its policy. Verify LIVE ABSENCE of the route (a `Get` returning `NotFound`) before deleting the policy. Cleanup runs independently of run-namespace existence and gateway enablement: a disabled external Gateway can still serve an old route, so the finalizer cleans up even then.

## Status

`ToolPolicyApplied`, separate from `Ready`/`GovernanceSkipped`. True only when the route and policy both show explicit `Accepted=True` and `Attached=True` (for the policy) at their current generations, for the exact Gateway, `tools` listener, and agentgateway controller. Reasons: `ToolBackendNotApproved`, `ToolBackendUnreadable`, `ToolBindingIncomplete`, `ToolBindingUnsupported`, `ToolIntentAbsent`, `ToolIntentLost`, `ToolRouteNotAccepted`, `ToolPolicyRejected`, `ToolPolicyPartiallyValid`, `ToolPolicyNotAttached` (including synthetic-only ancestor), `ToolPolicyPending` (stale or absent evidence), `ToolPolicyWriteFailed`. Report the serving digest in the message. This is control-plane evidence, not proof of enforcement.

## Charter

Fast-plane data (gateway filter) compiled by the existing slow-plane controller, on the gateway-filter socket. Existing primitives: Tool (MCP), Resource (CRD). No sixth primitive. Work estimate: M, ~3-4 PRs. Full evidence and test matrix: `docs/research/30-tool-policy-evidence-2026-12.md`.
