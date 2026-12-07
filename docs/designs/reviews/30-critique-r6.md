# Design 30 critique round 6

**Verdict:** REVISE, converging (4 BLOCKER, 10 MAJOR, 1 MINOR)

Narrow the slice to ONE measured Backend shape: one literal-host static Streamable HTTP target, `sessionRouting: Stateless`. The gate PR #267 is being re-run on exactly that shape. Promise control-plane convergence only. Re-estimate the size (L as written, M if narrowed).

## Findings

### BLOCKER

**D:22.** A healthy 1.8.1 route reports reason `Accepted`, not `Valid` (`route_collections.go:747-752`). Require route `Accepted=True` and `ResolvedRefs=True`, current; reserve `Valid` for policy acceptance.

**D:14.** A `Deny` binding narrowed by `matchResources` still passes the check. Verify the exact supported policy and effective binding (`policyName`, match scope with no narrowing, `validationActions` Deny, and the writer-validation expression), plus the #79 reservations; recheck after authority changes.

**D:30; E:84-86.** `HTTPRoute.status` has no `backendRef`, so that check is vacuous. Require the live stripped spec plus the intended controller's conditions AT that generation, or live absence. State that neither proves proxy withdrawal, before the policy is changed.

**D:12,70.** Require `sessionRouting: Stateless` for approved Backends in this slice (the default is Stateful). A literal static host doesn't consult `appProtocol` (`backend_plugin.go:349-411`). The gate repeats on that shape (#267 rework); reference it.

### MAJOR

1. **D:24, Override.** Reuse the Gateway target matcher. Include unconditional AND conditional local limits at an unset or `PostRouting` phase. Requeue on Gateway label and listener changes as well as policy changes. Withdraw on a POTENTIAL conflict, and distinguish reasons: unreadable config (`ToolPolicyUnverifiable`) vs a proven override (`ToolPolicyOverridden`).

2. **E:20-28, T:584-618.** G2 must assert the route's two current conditions (the #267 rework does this); narrow the evidence claim until it lands.

3. **D:18, identity.** Collision-safe naming in the shared Gateway namespace: two same-named Agents in different namespaces need distinct objects. Specify namespace-qualified names with a hash suffix that fits 63 characters, the durable UID labels, and cover policy `targetSelectors` as well as `targetRefs` in the reservation.

4. **M3.** The gate rework asserts five successes and a sixth throttle on both routes in both orders, plus the second source; reference #267 and keep the matrix aligned.

5. **D:32-36.** Removing the binding and disabling the gateway take PRECEDENCE over committed intent: a pin serving a revision with a binding, after the current `spec.tools` is cleared, still withdraws. Test that the route stays withdrawn on the next reconcile.

6. **D:22.** `Accepted=True/PartiallyValid` can mean only part of the combined policy translated (`traffic_plugin.go:336-345`). Verify the sole `tools` parent from the live spec, match status by Gateway, controller and generation, require policy `Accepted=True/Valid` plus `Attached=True`, and report `ToolPolicyApplied` only after the published route's intended Backend is confirmed.

7. **D:14; roadmap:93.** #266 reserves Backend WRITES, not historical approvals (A8 excludes existing objects), so an old label is not evidence. Require re-attestation under the effective reservation: e.g. the approval label must carry or be accompanied by an annotation written after the reservation (a timestamp or generation check?). Pick something implementable and say so. Document that approved destinations are available to ALL Agent authors.

8. **D:36-42.** GC protects the status active and candidate revisions, not the committed route's revision (`agent_controller.go:2326-2368`), so a Lock can leave the route on an older revision whose intent gets swept. Keep the verified serving digest and its published intent until withdrawal; prune the status markers with retired material.

9. **D:32,60.** If `gateway.namespace` changes, cleanup using the current config misses the old route. Persist the publication coordinates (namespace, names, UIDs) in status before forwarding, retain cleanup permissions across disable and migration, and test both.

10. **D:36-42, GC.** Keep the verified serving digest and its published intent until withdrawal; prune the status markers with retired material.

### MINOR

1. **D:52,56,70; agent-contract.md:84-89.** Specify the throttle contract: HTTP 200 with `result.isError: true` and rate-limit text, not 429. Document `ASSAYD_TOOL_HOST` as the Host header used with `ASSAYD_GATEWAY_URL`.
