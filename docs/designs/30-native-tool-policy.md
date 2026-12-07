# Design 30: Native tool policy (tool allowlist and rate limit)

- **Status**: not approved — round 6 under an owner exception to ADR-0036's two-round limit (2026-12-07). The human's approvals, by design and part, are listed in `docs/designs/README.md`.
- **Phase**: P1 · **Size**: M · **Author**: WS-2b · **Date**: 2026-12 · **Issues**: #79, #176

The operator emits native agentgateway objects — an `HTTPRoute` and `AgentgatewayPolicy` in the Gateway namespace — to compile `spec.tools` into a tool allowlist and rate limit for the SERVING revision. Admin-authored `AgentgatewayBackend`s name the destinations; the operator never writes a Backend. This design requires #176's admission reservation.

**Owner-accepted limit (2026-12-07).** A candidate's evals cannot exercise the tool policy it will inherit: one shared tool hostname carries only the serving revision's policy. Tool policy takes effect AFTER PUBLICATION CONVERGES; the eval gate checks A2A answers, not the allowlist. Direct MCP egress remains ungoverned (NetworkPolicy #78 covers ingress only). Held or retained revisions, and any Pod that knows the hostname, share the same policy.

## Destination authority

An administrator authors one `AgentgatewayBackend` per MCP server in the Gateway namespace, with `spec.mcp.targets[]`. **Approved Backends must use `static` targets only** with `host` entries (not `backendRef` to a Service, and not `selector`). v0.6 requires exactly ONE `static` target per approved Backend, else `ToolBackendNotApproved`; this ensures the RAW tool name matches the authorization check (`handler.rs:879-892`). Reject labelled non-MCP Backends with `ToolBackendNotApproved` and a message.

**#176 admission rules (prerequisite).** The same allowlist (the operator, `extraOperators`, `admission.backendWriters`) reserves Backend CREATE/UPDATE in EVERY namespace, and reserves the opt-in label `assayd.dev/tool-backend`. On every publishing pass, live-read BOTH the #176 policy AND its binding and verify the policy's coverage (CEL covers create/update of `agentgatewaybackends`, `validationActions: [Deny]`); a no-op policy under the right name does not satisfy it. Withdraw if the authority is lost and report `ToolAdmissionNotEffective`.

**Tool hostname reservation (#79 admission).** Reserve `*.<namespace>.tools.<suffix>` on old AND new objects. #176 does NOT add this rule; the #79 code PR adds it. Validate the rendered host does not exceed 253 characters (a 131-character suffix + 52-char agent + 63-char namespace + separators yields 254); refuse with `ToolHostnameTooLong`.

**Managed route and policy identity (#79 admission).** In the Gateway namespace, reserve the operator's managed route and policy names and targets on old AND new objects (the existing policy reservation is run-namespace-only, `admission.yaml:215-224`). Restrict deletes via RBAC. Verify the UID and the exact live spec; withdraw the route on a missing or drifted policy.

## Route and policy staging

Reuse the `-auth` staging pattern (`authtxn.go:1306-1375`), not its transaction or probe. Create the route PREPARED (no `backendRefs`). Write the policy with `targetRefs` naming the route. Wait for BOTH route conditions current and True: `Accepted=True` reason `Valid` AND `ResolvedRefs=True` at current generation (1.8.1 can report `Accepted=False` and `ResolvedRefs=True` together, `route_collections.go:747-796`). Wait for policy `Accepted=True` AND `Attached=True` at current generation. Only then add `backendRefs`.

**MCP authorization semantics.** MCP authorization cannot inherit `Override` (the CRD allows `strategy.inheritance` only on traffic-only policies); backend MCP rules compose with `Require` cumulative: every Require must pass before any Allow admits (`authorization.rs:254-274`). A Gateway-level Allow cannot widen our Require (G3 confirms). But a route-phase local limiter CAN be overridden by a Gateway- or listener-level traffic policy with Override, without changing the route policy's attachment status. `ToolPolicyOverridden` must live-read the Gateway (labels and listeners) and list/watch policies in its namespace, matching `targetRefs`, `targetSelectors`, section, phase and local limiter; fail closed on unreadable inputs. Disallow ListenerSets for this slice (refuse to publish while the Gateway admits them, as A75 does).

## Revocation and withdrawal

Index the PUBLISHED Backend from the owned route and status, and retain its intent until withdrawal, so revocation reaches it even when a Lock leaves an older revision serving. Run live revocation BEFORE early exits like env-resolution returns (`agent_controller.go:433-456`).

**Idempotency.** Compare canonical intent plus the Backend UID and the relevant spec; include limiter-only changes. Status events, retries and equivalent allowlist edits must not restart withdrawal. A retry is not a restart: require the route's `observedGeneration` at its stripped generation with no `backendRef` in status, or live absence, before changing the policy. Tests: restart mid-withdrawal, equivalent spec edit (no withdrawal).

**Steady-state withdrawal.** A live Agent removes its binding or disables the gateway while an external Gateway keeps serving: test that the old route stops forwarding.

## Serving revision selection

The selected revision is not always the serving one: `agent_controller.go:1097,1184` selects the new revision before gateway reconciliation, and a missing-policy Lock can leave A2A on the old backend (`authtxn.go:1905-1944`). **Take tool intent from the revision the serving route's backendRef actually names** (the committed serving route), or keep tools withdrawn during the mismatch.

## Material and GC

A dedicated immutable record of tool intent per revision: ConfigMap `<agent>-<rev>-tools-0` in the run namespace. Add a ConfigMap-specific branch in the shared GC predicate (`material.go:258-276`). **Two roles**: the authoritative version and checksum live in Agent status keyed by the full digest; the ConfigMap annotation is a copy used to verify contents. Test that both sweeps keep retained records and remove retired ones.

Persist and read back the full-digest-keyed marker and checksum BEFORE publication, so a stale CRD that prunes the status field cannot silently drop it (`agent_types.go:759-761`); refuse to publish if the read-back lacks it.

## Digest projection

`revision.go:360-362` currently hashes only name and approval. Extend to ONE canonical projection: `{backendRef.name, sorted allowedTools, rateLimitPerMinute}` into the revision digest, with per-field mutations.

## API

`spec.tools[]` admits multiple entries today (`agent_types.go:53-56`). **Refuse more than one explicitly** (XValidation, message ≤200 runes). Legacy Name-only bindings: compile to nothing, report `ToolBindingIncomplete`. Empty `allowedTools`: refused at admission. `requiresApproval: true`: visibly refused with `ToolBindingUnsupported`.

**Rate limit bounds.** `rateLimitPerMinute` is int32, min 1 (vendored), max 10000 (assayd's cap). Counting: per `source.address` (the downstream IP string), per proxy, using `traffic.rateLimit.conditional[].policy.local`. MCP CEL context is populated before route filters.

**CEL bounds.** The CRD caps the CEL string at 16,384 characters. Compute the worst case from maxItems × max name length plus escaping and set limits that fit, enforced at admission.

**Env var.** A fixed `ASSAYD_TOOL_HOST`, single binding, rendered from revision intent.

## Teardown

Route first, because the route must not outlive its policy. Verify LIVE ABSENCE of the route (a `Get` returning `NotFound`) before deleting the policy. Distinguish an absent CRD on a gateway-free install (skip cleanup) from a failed live read (retry). Cleanup runs independently of run-namespace existence and gateway enablement.

## Harness and tests

Switch `hack/e2e.sh`'s tools listener to `from: Same` (the Gateway namespace), not just the tests; keep the unmanaged-writer positive control. Use `requireGateway()` or keep an alias.

Product-code mutations: rendered allowlist expression, limiter value, route targetRef, Backend namespace lookup. See `docs/research/30-tool-policy-evidence-2026-12.md`.

## Pre-code gate

The gate measurement runs on branch `ws2b-tool-policy-gate` and writes `docs/research/tool-policy-gate-agw-1.8.1-2026-12.md`. It confirms: G1 isolation via Require, G2 backendless staging status, G3 inherited Allow can't widen Require plus MCP Override rejected, G4 the throttle response with fresh buckets in both exhaustion orders and from a second source, G5 a traffic Override changes the limiter while the route policy stays attached. Detection and withdrawal move to post-code tests.

## Charter

Fast-plane data (gateway filter) compiled by the existing slow-plane controller, on the gateway-filter socket. Existing primitives: Tool (MCP), Resource (CRD). No sixth primitive. Work estimate: M, ~3-4 PRs. Full evidence and test matrix: `docs/research/30-tool-policy-evidence-2026-12.md`.
