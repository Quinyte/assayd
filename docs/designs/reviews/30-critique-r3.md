# Design 30 critique round 3

**Verdict:** FAIL (2 BLOCKER, 10 MAJOR, 1 MINOR)

Round 3 was permitted by the owner's exception to ADR-0036 (2026-12-07). The design addressed structural issues from round 2 but left several implementation gaps.

**Owner decision (2026-12-07, recorded on #79):** ACCEPT the structural limit that a candidate's evals cannot exercise the tool policy it will inherit (one shared tool hostname carries only the serving revision's policy). Tool policy takes effect when a revision starts serving; the eval gate checks A2A answers, not the allowlist. Keep the rate limit.

## Findings

### BLOCKER

**B1 — Destination reservation.** The design assumes a cluster-wide Backend reservation, but the roadmap (~93) and status (~56) promise only a run-namespace rule and name different writers. Missing: operator READ ONLY on Backends; reservation before publishing; audit pre-existing labels; backendWriter trust statement (a backendWriter can retarget an approved Backend to a revision Service or the control plane; that is trusted, not prevented).

**B2 — Publication order.** A route with a live backend can serve while its policy write fails or attachment is pending. Independent route and policy changes pair a new destination with the old policy. Must: stage or withdraw, publish only after attachment. This is a control-plane barrier, not a dataplane acknowledgement.

### MAJOR

1. **Revocation.** No watch on Backend deletion or label loss. Missing: watch for active/pinned material, live recheck, withdraw on lost eligibility or unreadable intent, same-name replacement UID check, withdraw-first retargeting documentation.

2. **Tools namespace mismatch.** The chart listener admits the Gateway namespace (`from: Same`) but the e2e harness a separate `TOOLS_NS` (`hack/e2e.sh` ~454-464). Must align. Missing: namespace-scoped Backend read-only RBAC.

3. **Conformance gate insufficiency.** The gate can pass without exercising a denied tool or a shared bucket. Must: two routes with opposite allowlists, positive AND negative checks, exhaust route A then prove B and an A2A control work, record the actual throttle response, name who provisions the fallback `spec.policies.mcp.authorization`, stop on failure.

4. **Revision projection incomplete.** A pod-template edit doesn't mint an assayd revision (`revision.go` ~360-362 hashes only binding name and approval). Missing: project `backendRef.name`, `allowedTools`, `rateLimitPerMinute`; a fixed `ASSAYD_TOOL_HOST` from intent; keep the old path; define empty allowlists behavior; refuse `requiresApproval: true` visibly.

5. **Material mechanism missing.** `material.go` creates only env-source copies. Missing: a dedicated immutable record; retention and GC; pre-upgrade absence vs loss distinction; select by actually-serving revision; held candidates see the old policy (stated).

6. **Route identity unprotected.** A6.15's hostname check protects only the new host. Missing: reserve managed route identity on old AND new objects; restrict policy writers and deletes; collision-safe name.

7. **Teardown ordering incomplete.** The route must not outlive its policy. Missing: verify live absence of route before deleting policy; cleanup independent of run-namespace existence and gateway enablement.

8. **Status precision missing.** Missing: match exact Gateway, `tools` listener AND controller; distinguish explicit `Accepted=False`/`ResolvedRefs=False` from absent or stale evidence; a current synthetic-only `Attached=False` means `ToolPolicyNotAttached`, not silence; report serving digest; separate `ToolBackendUnreadable` from `ToolBackendNotApproved`.

9. **Matrix mutations incorrect.** Mutations must change product code, not fixtures: rendered allowlist, limiter, route target, namespace lookup, watch mapping, deletion ordering, per-field digest/env projection, status transitions.

### MINOR

1. **Size and charter.** 1,606 words exceeds one page. Move evidence table and test matrix to a companion file under `docs/research/`. Name policy as fast-plane data on the gateway-filter socket. Add work re-estimate.
