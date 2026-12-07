# Design 30 critique round 5

**Verdict:** REVISE (4 BLOCKER, 7 MAJOR)

The gating conformance measurement is running on branch `ws2b-tool-policy-gate` and will produce `docs/research/tool-policy-gate-agw-1.8.1-2026-12.md`. The pre-code gate cannot require operator conditions or impossible MCP override checks; detection and withdrawal move to post-code tests.

## Findings

### BLOCKER

**B1 partial (D:22,52).** 1.8.1 can report `Accepted=False` and `ResolvedRefs=True` together (`route_collections.go:747-796`): require BOTH route conditions current and True before `ToolPolicyApplied=True`.

**B2 partial (D:14).** Live-read BOTH the #266 policy and its binding on every publishing pass, not only at startup, and verify the policy's coverage (its CEL covers create/update of `agentgatewaybackends`, Deny). A no-op policy under the right name must not satisfy it. Withdraw if the authority is lost.

**B3 partial (D:16,20-24,54).** #266 does NOT add the hostname reservation, so make the old/new tool-hostname rule an explicit #79 prerequisite (in the #79 code PR's admission change). Agent and namespace labels fit 52/63 characters, but the whole host can exceed 253 (a 131-character suffix yields 254), so validate the rendered host and refuse with a reason.

**NEW BLOCKER (D:24, E:66-70).** MCP authorization cannot inherit `Override` (the CRD allows `strategy.inheritance` only on traffic-only policies), and backend MCP rules compose, so `Require` is cumulative: every Require must pass before any Allow admits (`authorization.rs:254-274`). So a Gateway-level Allow cannot widen our Require, if G3 confirms. But a route-phase local limiter CAN be overridden by a Gateway- or listener-level traffic policy with Override, without changing the route policy's attachment status. So `ToolPolicyOverridden` must live-read the Gateway (labels and listeners) and list and watch the policies in its namespace, matching `targetRefs` and `targetSelectors`, section, phase and local limiter; fail closed on unreadable inputs. Disallow ListenerSets for this slice (refuse to publish while the Gateway admits them, as A75 does) rather than resolving their parents.

**NEW BLOCKER (E:18,24-27,56-70,190).** The pre-code gate cannot require an operator condition or an impossible MCP override. Rewrite the gate section to point at the measurement note (G1 isolation via Require, G2 backendless staging status, G3 inherited Allow can't widen Require plus MCP Override rejected, G4 the throttle response with fresh buckets both orders and a second source, G5 a traffic Override changes the limiter while the route policy stays attached). Move detection and withdrawal to post-code tests.

**NEW BLOCKER (D:16,20-24,54).** Restore the managed route and policy identity protections: in the Gateway namespace, reserve the operator's managed route and policy names and targets on old AND new objects (an admission rule; the existing policy reservation is run-namespace-only, `admission.yaml:215-224`), restrict deletes via RBAC, verify the UID and the exact live spec, and withdraw the route on a missing or drifted policy.

### MAJOR

1. **M1 (D:12-18).** Static targets: `static` also accepts a namespace-local Service `backendRef`, not only a literal host; say what is approved.

2. **M3 (E:21-56).** The gate uses fresh buckets between phases, five successes then a throttle on BOTH routes, in both exhaustion orders (the gate coder is doing this; reference it).

3. **M4 (D:22,26).** A retry is not a restart, and seeing a stripped spec is not acknowledgement: require the current withdrawal status (the route's `observedGeneration` at its stripped generation, with no `backendRef` in status) or live absence before changing the policy. Tests: restart mid-withdrawal, and an equivalent spec edit (no withdrawal).

4. **M5 (D:40, GC).** `<agent>-<rev>-tools-0` needs a ConfigMap-specific branch in the shared GC predicate (`material.go:258-276`). The authoritative version and checksum live in Agent status, keyed by the full digest; the ConfigMap annotation is a copy used to verify contents. State both roles, and test that both sweeps keep retained records and remove retired ones.

5. **M6 (D:30,48).** Switch `hack/e2e.sh`'s tools listener to `from: Same` (the Gateway namespace) too, not just the tests; keep the unmanaged-writer positive control.

6. **M7 (D:38; E:88-114,147-149).** `rateLimitPerMinute` is int32, min 1 (vendored), max 10000 (assayd's cap; say so). `source.address` is the downstream IP string; MCP CEL context is populated before route filters; use `traffic.rateLimit.conditional[].policy.local`.

7. **MAJOR (digest projection).** The digest projection: `revision.go:360-362` hashes only name and approval. Specify ONE canonical projection of `{backendRef.name, sorted allowedTools, rateLimitPerMinute}` into the revision digest, with per-field mutations. Persist and read back the full-digest-keyed marker and checksum BEFORE publication, so a stale CRD that prunes the status field cannot silently drop it (`agent_types.go:759-761`; refuse to publish if the read-back lacks it).

8. **MAJOR (Backend index).** Index the PUBLISHED Backend from the owned route and status, and retain its intent until withdrawal, so revocation reaches it even when a Lock leaves an older revision serving. Or make withdrawal mandatory whenever the serving route and the selected revision disagree. Pick one.

9. **MAJOR (steady-state withdrawal).** Steady-state withdrawal when a live Agent removes its binding or disables the gateway while an external Gateway keeps serving; test that the old route stops forwarding.

10. **MAJOR (CEL bounds).** Bound the encoded membership expression: the CRD caps the CEL string at 16,384 characters, so compute the worst case from maxItems × max name length plus escaping and set limits that fit, enforced at admission. Name matching: 1.8.1 authorizes the RAW tool name before adding a target prefix (`handler.rs:879-892`), so v0.6 requires exactly ONE static target per approved Backend (else `ToolBackendNotApproved`).
