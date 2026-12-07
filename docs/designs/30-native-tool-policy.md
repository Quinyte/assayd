# Design 30: Native tool policy (tool allowlist and rate limit)

- **Status**: not approved — round 5 under an owner exception to ADR-0036's two-round limit (2026-12-07). The human's approvals, by design and part, are listed in `docs/designs/README.md`.
- **Phase**: P1 · **Size**: M · **Author**: WS-2b · **Date**: 2026-12 · **Issues**: #79, #176

The operator emits native agentgateway objects — an `HTTPRoute` and `AgentgatewayPolicy` in the Gateway namespace — to compile `spec.tools` into a tool allowlist and rate limit for the SERVING revision. Admin-authored `AgentgatewayBackend`s (MCP, `static` targets only) name the destinations; the operator never writes a Backend. This design requires #176's admission reservation.

**Owner-accepted limit (2026-12-07).** A candidate's evals cannot exercise the tool policy it will inherit: one shared tool hostname carries only the serving revision's policy. Tool policy takes effect AFTER PUBLICATION CONVERGES; the eval gate checks A2A answers, not the allowlist. Direct MCP egress remains ungoverned (NetworkPolicy #78 covers ingress only). Held or retained revisions, and any Pod that knows the hostname, share the same policy.

## Destination authority

An administrator authors one `AgentgatewayBackend` per MCP server in the Gateway namespace, with `spec.mcp.targets[]`. **Approved Backends must use `static` targets only** (not `selector`, which can match Services across namespaces and change the destination set without a Backend edit). The Agent's `spec.tools[].backendRef.name` names that Backend; the author never names a host. Reject labelled non-MCP Backends with `ToolBackendNotApproved` and a message.

**#176 admission rules (prerequisite).** The same allowlist (the operator, `extraOperators`, `admission.backendWriters`) reserves Backend CREATE/UPDATE in EVERY namespace, and reserves the opt-in label `assayd.dev/tool-backend`. Verify the EFFECTIVE BINDING before publishing: `validationActions: [Deny]`, correct policyName, no `matchResources` narrowing — as `LabelAuthorityPresent` checks both objects (`runnamespace.go:284-301`). If the binding is absent or misconfigured, refuse and report `ToolAdmissionNotEffective`.

**Tool hostname reservation.** Reserve `*.<namespace>.tools.<suffix>` (the operator's namespace-safe tool hostname space), checked on both old and new objects. This admission rule rides #176 (owed if not built there, documented).

## Route and policy staging

Reuse the `-auth` staging pattern (`authtxn.go:1306-1375`), not its transaction or probe. Create the route PREPARED (no `backendRefs`). Write the policy with `targetRefs` naming the route. Wait for the policy's status to show `Accepted=True` reason `Valid` AND `Attached=True` at its current generation, for the agentgateway controller. Only then add `backendRefs` to the route.

**Status matching (1.8.1 behaviour).** Policy ancestors omit `sectionName`; route status strips it. Fix: verify the live route's SPEC has exactly one parent, the configured Gateway's `tools` listener; match status by Gateway, controller and current generation; require current `ResolvedRefs=True` and the intended `backendRef` before `ToolPolicyApplied=True`.

**MCP authorization semantics.** 1.8.1 ORs MCP Allow rules and lets an inherited Override replace the limiter while the route policy still attaches. Fix: compile one cumulative `Require` membership predicate (`action: Require` in the CRD). If conflicting Gateway- or listener-level MCP-authorization or limiter policies exist and would override, report `ToolPolicyOverridden` and withdraw. Add both cases to the conformance gate.

## Revocation and withdrawal

Watch Backends in the Gateway namespace (deletion and label loss), and map them to every Agent whose ACTIVE or PINNED material names the Backend. Run live revocation BEFORE early exits like env-resolution returns (`agent_controller.go:433-456`). Recheck eligibility live on every pass; withdraw the route on lost eligibility or unreadable intent.

**Idempotency.** Compare canonical intent plus the Backend UID and the relevant spec; include limiter-only changes. Status events, retries and equivalent allowlist edits must not restart withdrawal. Wait for the withdrawn route's generation (confirmed absent or stripped `backendRefs`) before changing the policy. For in-place administrator retargets: documented procedure is remove label → wait for withdrawal → edit.

**Same-name replacement.** Record the Backend UID in `status.toolPolicy`; a UID change withdraws and re-publishes through staging.

## Serving revision selection

The selected revision is not always the serving one: `agent_controller.go:1097,1184` selects the new revision before gateway reconciliation, and a missing-policy Lock can leave A2A on the old backend (`authtxn.go:1905-1944`). **Take tool intent from the revision the serving route's backendRef actually names** (the committed serving route), or keep tools withdrawn during the mismatch.

## Material and GC

A dedicated immutable record of tool intent per revision, using a ConfigMap in the run namespace. Extend `material.go:258-276`'s ownership predicate: accept `-tools-0` names with a tool-intent annotation (distinct from `-env-N` with source annotation). Store a format marker (`assayd.dev/tool-intent-format: v1`) and an intent checksum on the status per retained revision, independent of the ConfigMap, so a deleted record is distinguishable from a pre-upgrade absence and the record's contents are verified.

Pre-upgrade absence (no tool intent ConfigMap AND no format marker in status): emit nothing, report `ToolIntentAbsent`. Lost material (digest mismatch or missing when marker says it should exist): withdraw routes, report `ToolIntentLost`.

## API

`spec.tools[]` admits multiple entries today (`agent_types.go:53-56`). **Refuse more than one explicitly** (XValidation, message ≤200 runes). Legacy Name-only bindings: compile to nothing, report `ToolBindingIncomplete`. Empty `allowedTools`: refused at admission. `requiresApproval: true`: visibly refused with `ToolBindingUnsupported`.

**Rate limit bounds.** `rateLimitPerMinute`: min 1, max 10000. Counting: per source (`source.address`), per proxy, HTTP requests matched by `mcp.methodName == "tools/call"`.

**Env var.** A fixed `ASSAYD_TOOL_HOST`, single binding, rendered from revision intent. Keep the existing `ASSAYD_GATEWAY_URL` + Host-header path in `agent-contract.md`.

## Teardown

Route first, because the route must not outlive its policy. Verify LIVE ABSENCE of the route (a `Get` returning `NotFound`) before deleting the policy. Distinguish an absent CRD on a gateway-free install (skip cleanup) from a failed live read (retry), so unconditional cleanup does not wedge deletion (`agent_controller.go:2495-2499`). Cleanup runs independently of run-namespace existence and gateway enablement.

## Tests

Moving to Gateway namespace breaks `toolroute_test.go:88-90` and both MCP tests (`mcp_test.go:56,193`): use `requireGateway()` or keep an alias `ASSAYD_E2E_TOOLS_NS → gateway namespace`. Preserve the unmanaged-writer positive control.

Product-code mutations (not fixture changes): rendered allowlist expression, limiter value, route targetRef, Backend namespace lookup. See `docs/research/30-tool-policy-evidence-2026-12.md`.

## Charter

Fast-plane data (gateway filter) compiled by the existing slow-plane controller, on the gateway-filter socket. Existing primitives: Tool (MCP), Resource (CRD). No sixth primitive. Work estimate: M, ~3-4 PRs. Full evidence and test matrix: `docs/research/30-tool-policy-evidence-2026-12.md`.
