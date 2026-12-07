# Design 30 critique round 4

**Verdict:** REVISE (3 BLOCKER, 8 MAJOR, 1 MINOR)

Round 4 edit-level critique. The admin-owned Backend model stands.

## Findings

### BLOCKER

**D:22,52 — Route/policy status matching.** In 1.8.1, policy ancestors omit `sectionName` (agentgateway controller `traffic_plugin.go:386-408`) and route status strips it (`translator/route_collections.go:733-744`). The design must: verify the live route has exactly one parent (the configured Gateway's `tools` listener) from the SPEC; match status by Gateway, controller and current generation; require current `ResolvedRefs=True` and the intended `backendRef` before `ToolPolicyApplied=True`. Reuse the `-auth` staging pattern, not its transaction or probe (`authtxn.go:1306-1375`).

**D:14 — Admission binding check.** The #266 policy can be present while its binding is absent, so the startup check passes and Backend writes are unrestricted. Must verify the effective binding (validationActions `Deny`, correct policyName, no matchResources narrowing) before publishing, as `LabelAuthorityPresent` checks both objects (`runnamespace.go:284-301`).

**D:22,44 — Tool hostname reservation.** A6.15 still permits unmanaged tool routes outside the serving suffix. Reserve an explicit, namespace-safe tool hostname space (e.g. `*.tools.<suffix>`) for the operator, checked on both old and new objects; say whether the admission rule rides #266 (in flight) or the #79 code PR. A correctly HTTPRoute-targeted policy does NOT trip the A75 hold (`authabove.go:378-383,576-605`). But on `tools`, 1.8.1 ORs MCP Allow rules (`crates/agentgateway/src/http/authorization.rs:226-274`) and lets an inherited Override replace the limiter (`store/binds.rs:1028-1065`) while the route policy still attaches. Fix: compile one cumulative `Require` membership predicate (check the CRD for `action: Require`), and refuse or report conflicting Gateway- or listener-level MCP-authorization and limiter policies (reason `ToolPolicyOverridden`); add both cases to the gate.

### MAJOR

1. **D:12-18 — Backend target restriction.** The vendored CRD lets `mcp.targets[].selector` select Services across namespaces, so a matching Service changes the destination set without a Backend edit. Approved Backends must use `static` targets only, or `selector` restricted to the Backend's namespace. Reject labelled non-MCP Backends (`ToolBackendNotApproved` with a message).

2. **D:40 — Serving revision selection.** The selected revision is not always the serving one: `agent_controller.go:1097,1184` selects the new revision before gateway reconciliation, and a missing-policy Lock can leave A2A on the old backend (`authtxn.go:1905-1944`). Take tool intent from the revision the serving route's backendRef actually names (the committed serving route), or keep tools withdrawn during the mismatch.

3. **E:21-56 — Gate staging.** Start with backendless routes, establish attachment, then publish. Use fresh buckets, count MCP setup requests, and assert successful calls followed by a throttle on BOTH routes. The fallback field is `spec.mcp.authorization` (not `spec.policies.mcp.authorization`). If route authorization fails, the fallback is the OWNER's decision; do not pre-decide it.

4. **D:22,26 — Withdrawal idempotency.** Make withdrawal idempotent and revocation reachable. Status events, retries and equivalent allowlist edits must not restart withdrawal: compare canonical intent plus the Backend UID and the relevant spec, include limiter-only changes, and wait for the withdrawn route's generation before changing the policy. Test restart and no-op behaviour. A Backend wake-up can hit an unrelated env-resolution return (`agent_controller.go:433-456`), so run live revocation BEFORE such early exits. For in-place administrator retargets: document as remove label, wait for withdrawal, THEN edit.

5. **D:40 — GC sweep extension.** Both sweeps rely on `material.go:258-276`, which accepts only `-env-N` names with a source annotation. Extend the ownership predicate and the keep-set tests. Store a format marker and an intent checksum on the retained revision, independent of the ConfigMap, so a deleted record is distinguishable from a pre-upgrade one, and the record's contents are verified.

6. **D:30,48 — Test migration.** Moving TOOLS_NS breaks `toolroute_test.go:88-90` and both MCP tests (`mcp_test.go:56,193`): use `requireGateway()` in all three or keep an alias, and preserve the unmanaged-writer positive control. Teardown: distinguish an absent CRD on a gateway-free install from a failed live read, or the unconditional cleanup can wedge deletion (`agent_controller.go:2495-2499`).

7. **D:38; E:88-114,147-149 — API validation.** `spec.tools` admits multiple entries today (`agent_types.go:53-56`): refuse more than one explicitly, and define legacy Name-only handling. Specify the rate bounds (min, max) and the counting: per source, per proxy, HTTP requests matched by the `tools/call` condition. Add product-code mutations for the rendered allowlist, limiter and targetRef; "revert to hand-authored" changes the fixture, not the compiler.

8. **E fallback path.** The fallback field is `spec.mcp.authorization`, not `spec.policies.mcp.authorization`. If route authorization fails, the fallback is the OWNER's decision, including how it would track revision intent; do not pre-decide it.

### MINOR

1. **D:8 — Effect timing.** The policy takes effect AFTER PUBLICATION CONVERGES, not when the revision starts serving. #78 covers ingress, not direct MCP egress (`docs/roadmap/v0.6.md:94`); correct the reference.
