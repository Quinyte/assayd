# Design 30: Native tool policy (tool allowlist and rate limit)

- **Status**: **The first slice was approved by the human on 2026-12-07 (ADR-0036 Amendment 1).** The first slice is the whole of this document as merged with that amendment; later amendments are decided, not approved (see §Amendments). Eleven critique rounds under the human's exception to ADR-0036's two-round limit; pre-code gate measured on agentgateway 1.8.1 (#267); open questions answered by the human on 2026-12-07.
- **Phase**: P1 · **Size**: M · **Author**: WS-2b · **Date**: 2026-12 · **Issues**: #79, #176

The operator emits native agentgateway objects — an `HTTPRoute` and `AgentgatewayPolicy` in the Gateway namespace — to compile `spec.tools` into a tool allowlist and rate limit for the SERVING revision. Admin-authored `AgentgatewayBackend`s name the destinations; the operator never writes a Backend. This design requires #176's admission reservation.

**v0.6 slice.** ONE Backend shape: one literal-host `static` Streamable HTTP target, `sessionRouting: Stateless`. The gate (#267) measures exactly this shape. Control-plane convergence only; proxy withdrawal is not proven.

**Owner-accepted limit (2026-12-07).** A candidate's evals cannot exercise the tool policy it will inherit. Tool policy takes effect AFTER PUBLICATION CONVERGES. Direct MCP egress remains ungoverned (#78 is ingress). Approved destinations are available to ALL Agent authors.

## Destination authority

An administrator authors one `AgentgatewayBackend` per MCP server in the Gateway namespace, with `spec.mcp.targets[]`. **v0.6 approved shape:** exactly ONE `static` target with a literal `host` and an explicit `port` (1.8.1 requires `static.port`; measured, #267), not `backendRef`, `sessionRouting: Stateless` (the default is Stateful; `backend_plugin.go:349-411`). Reject non-MCP Backends, `selector` targets, `backendRef` targets, multiple targets, or Stateful routing with `ToolBackendNotApproved` and a message.

**#176 admission rules (prerequisite).** Reserves Backend writes in EVERY namespace (the operator, `extraOperators`, `admission.backendWriters`), reserves the opt-in label `assayd.dev/tool-backend`. On every publishing pass, verify the EXACT supported policy and EFFECTIVE binding: correct `policyName`, match scope with no `matchResources` narrowing (a narrowed `Deny` binding still passes a name-only check), `validationActions: [Deny]`, and the writer-validation expression. Verify the #79 reservations too. Recheck after any authority change. The outcomes, and what each reports, are the three listed under re-attestation below.

**Re-attestation.** #266 reserves Backend WRITES, not historical approvals (A8 excludes existing objects), so an old label is not evidence. The approval label's VALUE must equal the current **attestation token**, `assayd.dev/tool-backend: <token>`, where the token is `<binding UID>-<epoch>`: the effective `assayd-gateway-backends` binding's UID (36 characters, server-generated, so nothing labelled before the binding existed can carry it), a hyphen, and an epoch of 26 lowercase unpadded base32 characters (a random 128-bit value), 63 characters in all, a valid label value. The operator keeps the epoch in `ConfigMap/<operator namespace>/assayd-tool-attestation` and publishes the full token there as `data.token`; only the operator writes that ConfigMap, and the chart grants `get` on it, by `resourceNames`, to the `backendWriters` users and groups. Install RBAC must reserve mutation and deletion of this ConfigMap to the operator; Backend writers receive only named `get` from the chart (owed by the #79 implementation PR; the chart grants neither today). If a live read returns `NotFound` for `assayd-tool-attestation`, discard cached attestation state, recreate it with `data.lossPending: "true"` and no `data.token`, and block publication until the pending-loss recovery sequence completes. Three outcomes of the authority check above:
- **Effective:** publish as normal.
- **Unreadable** (a timeout, a `Forbidden`, a failed list): fail closed for this pass (no new or changed publication; routes already published are left as they are), report `ToolAdmissionUnverifiable`, retry, and leave the epoch unchanged. An unreadable binding is not observed loss.
- **Observed not effective** (absent, or present but narrowed, not `Deny`, or with a different expression): first, in ONE write to the ConfigMap, set `data.lossPending: "true"` and remove `data.token`; only then withdraw every published tool route, and report `ToolAdmissionNotEffective`. Withdrawal is idempotent and resumes after a restart, because `lossPending` stays set. While `lossPending` is set, finish and verify withdrawal even if authority has recovered or is unreadable; only once withdrawal is verified and authority is effective may one write persist a fresh epoch and token and clear `lossPending`, before any publication. An in-place repair that keeps the binding UID therefore still invalidates every earlier approval, which reads `ToolBackendNotReattested` until re-approved.

Helm upgrades patch the binding and keep its UID; an administrator who deletes and recreates it changes the UID and must re-approve. **Residue, not enforced:** admission reads informer state, so a gap the operator never observes (weakened and repaired between two passes, or before the binding's informer synced) changes neither the UID nor the epoch. The same holds for a loss the operator observed but had not yet persisted (it stopped before the `lossPending` write) when a same-UID repair followed before it restarted: nothing durable records it, so it is an unobserved gap. Rotating the token on every start would close that window, but it would invalidate every approval on every restart, upgrade and leader change, so this design does not do it. The #79 implementation PR must document that only reserved writers may write Backends in the Gateway namespace through install and repair. assayd does not verify this RBAC.

**Tool hostname reservation (#79 admission).** Reserve `*.<namespace>.tools.<suffix>` on old AND new objects. Validate the rendered host ≤253 characters; refuse with `ToolHostnameTooLong`.

**Managed route and policy identity (#79 admission).** Collision-safe naming: `<prefix>-<hash>-tools`, where the prefix is the Agent name truncated to 46 characters and the hash is 10 characters of the SHA-256 of the full `<namespace>/<name>`, which makes a collision unlikely, not impossible (46 + 1 + 10 + 6 = 63). A managed name already held by an object carrying a different Agent UID is refused, `ToolNameCollision`; the operator never adopts it. Cover policy `targetSelectors` as well as `targetRefs` in the reservation. Durable UID labels (`assayd.dev/agent-uid`). Restrict deletes via RBAC. Verify the UID and the exact live spec; withdraw on a missing or drifted policy.

## Route and policy staging

Reuse the `-auth` staging pattern, not its transaction or probe. Create the route PREPARED (no `backendRefs`). Write the policy with `targetRefs` naming the route. **Only then add `backendRefs`**, and only on a pass where BOTH status tuples below match the configured Gateway, the intended controller and each object's current generation.

**Route status.** Require route `Accepted=True` reason `Accepted` (not `Valid`; 1.8.1 uses `Accepted`, `route_collections.go:747-752`) AND `ResolvedRefs=True`, current generation, intended controller. Verify the sole `tools` parent from the live SPEC.

**Policy status.** Require policy `Accepted=True` reason `Valid` AND `Attached=True`, current generation. `Accepted=True/PartiallyValid` means only part translated (`traffic_plugin.go:336-345`); refuse it. Report `ToolPolicyApplied=True` only after the published route's intended Backend is confirmed in the live spec; before that the condition is `False` with the reason that applies (A1.1).

**MCP authorization semantics.** MCP auth cannot inherit `Override`; `Require` is cumulative (`authorization.rs:254-274`). A Gateway-level Allow cannot widen our Require (G3). It can very likely NARROW it: in #267's run, a Gateway-level `Allow` that does not list a tool was followed by that tool being refused on a route whose `Require` admits it (an inference: the run did not observe the same route before the Allow, nor its attachment after). The conflict check below therefore also lists Gateway- and listener-level `backend.mcp.authorization` policies on the `tools` listener and reports any as `ToolPolicyNarrowed`, naming the policy. It does not withdraw, because narrowing fails closed: it removes tool access, never adds it.

**Limiter override detection.** Reuse the Gateway target matcher. Include unconditional AND conditional `traffic.rateLimit` local limits at an unset or `PostRouting` phase. Requeue on Gateway label and listener changes as well as policy changes. Its scope is the Gateway namespace, listed live and unfiltered: in the pinned 1.8.1 CRD both `targetRefs` and `targetSelectors` are namespace-local, so no policy elsewhere can target the managed route. The check also covers **foreign policies that target the managed route or its rule directly**, by `targetRefs` or `targetSelectors`: the reservations refuse new writes, not objects that predate them, and 1.8.1 can let an older same-route limiter win while the managed policy still reads `Attached=True` (`binds.rs:1001-1021,1053-1065`). Withdraw on a POTENTIAL conflict. Distinguish reasons: unreadable config (`ToolPolicyUnverifiable`) vs a proven override (`ToolPolicyOverridden`). Disallow ListenerSets (as A75 does).

## Revocation and withdrawal

**Spec change precedence.** Removing the binding and disabling the gateway take PRECEDENCE over committed intent: a pin serving a revision with a binding, after the current `spec.tools` is cleared, still withdraws. Test that the route stays withdrawn on the next reconcile.

Index the PUBLISHED Backend from the route's live spec and status, retain its intent until withdrawal. Run live revocation BEFORE early exits.

**Withdrawal verification.** `HTTPRoute.status` has no `backendRef`, so that field cannot be checked. Require the live stripped SPEC (no `backendRefs`) plus the intended controller's conditions AT that generation, or live absence. State that NEITHER proves proxy withdrawal; we promise control-plane convergence, not dataplane acknowledgement. Only then change the policy.

**Idempotency.** Compare canonical intent plus the Backend UID and the relevant spec. Status events, retries and equivalent edits must not restart withdrawal. Test restart mid-withdrawal and equivalent spec edit (no restart).

**Steady-state withdrawal.** A live Agent removes its binding or disables the gateway while an external Gateway keeps serving: test that the old route stops forwarding (control-plane).

## Serving revision selection

Take tool intent from the revision the serving route's backendRef actually names (the committed serving route), or keep tools withdrawn during the mismatch.

## Material and GC

ConfigMap `<agent>-<ns-hash>-<rev>-tools-0` in the run namespace. ConfigMap-specific branch in the GC predicate. Two roles: authoritative checksum in Agent status keyed by the full digest; ConfigMap annotation verifies contents.

**Retained intent.** GC protects the status active and candidate revisions, not the committed route's revision (`agent_controller.go:2326-2368`), so a Lock can leave the route on an older revision whose intent gets swept. Keep the verified serving digest and its published intent until withdrawal. Prune the status markers with retired material. The Agent's teardown deletes every one of its tool ConfigMaps, and an Agent created again takes over one that an older operator left (A3).

Persist and read back the marker/checksum BEFORE publication; refuse to publish if the read-back lacks it.

## Publication coordinates

If `gateway.namespace` changes, cleanup using the current config misses the old route. Persist the publication coordinates (namespace, names, UIDs) in `status.toolPolicy` before forwarding. Retain cleanup permissions (RBAC and the finalizer) across disable and migration. Test both: gateway disabled, gateway migrated.

## Digest projection

Extend `revision.go:360-362`: canonical projection `{backendRef.name, sorted allowedTools, rateLimitPerMinute}` with per-field mutations, keeping the binding's existing `name` in the projection (A1.3).

## API

Refuse >1 binding (XValidation). Legacy Name-only: `ToolBindingIncomplete`. Empty `allowedTools`: refused at admission. `requiresApproval: true`: `ToolBindingUnsupported`.

**Rate limit.** `rateLimitPerMinute` int32, min 1 (vendored), max 10000 (assayd's cap). Counting: per `source.address`, per proxy, `traffic.rateLimit.conditional[].policy.local`. CRD caps CEL at 16,384 characters; enforce at admission.

**Throttle contract.** HTTP 200 with MCP `result.isError: true` and rate-limit text, not 429.

**Env var.** `ASSAYD_TOOL_HOST` is the Host header used with `ASSAYD_GATEWAY_URL`. Document in `agent-contract.md`.

## Teardown

Route first; verify LIVE ABSENCE before deleting the policy. Distinguish absent CRD (skip) from failed read (retry). Cleanup runs independently of run-namespace existence and gateway enablement.

## Owner decisions (2026-12-07)

The human's answers to the open questions. They are separate from the approval of the design, which ADR-0036 Amendment 1 records.

| # | Question | Decision |
|---|---|---|
| Q1 | The policy is per Agent, not caller isolation: any Pod that reaches the gateway and knows the host gets that Agent's tool policy, held or retained revisions included, and a Pod that calls the MCP server directly bypasses the gateway (#78 adds ingress rules only, not egress). | Accepted for v0.6; documented as a limit. |
| Q2 | The limiter counts per downstream IP (`source.address`) at each proxy: callers behind one NAT or load balancer share a budget, and replicas count separately. | Accepted for v0.6; documented. |
| Q3 | An approved tool Backend can be used by any Agent, in any namespace, that names it. | Cluster-wide approval for v0.6; documented. Per-namespace grants are later work. |
| Q4 | Approvals must be redone after the binding is deleted and recreated, or after an observed loss of the reservation. | Accepted. |

Settled elsewhere: `extraOperators` may write Backends (#266, design 07 A8); the injected variable is the single `ASSAYD_TOOL_HOST`.

## Pre-code gate

PR #267 measures the v0.6 shape. G1 isolation via Require; G2 backendless staging with route's two current conditions; G3 inherited Allow can't widen Require; G4 five successes and a sixth throttle on both routes in both orders, plus a second source; G5 traffic Override changes the limiter. See `docs/research/tool-policy-gate-agw-1.8.1-2026-12.md`.

## Charter

Fast-plane data compiled by the slow-plane controller. Tool (MCP), Resource (CRD). No sixth primitive. **Size: M** (narrowed to one Backend shape). Full evidence: `docs/research/30-tool-policy-evidence-2026-12.md`.

## Amendments

- **A1 (2026-12-07, decided by the human on 2026-12-07) — three gaps the implementation plan found, each answered as recommended.** The plan for #79 found three points the approved text does not settle; the human answered each as recommended.
  - **A1.1 Readiness.** Every tool reason is carried by a new condition type, `ToolPolicyApplied`, which is `True` only when the published route and policy meet the status rules above. A tool-policy problem never changes `Ready`, `Degraded` or A2A serving. Two reasons are added to those above: `ToolPolicyPending`, while publication has not converged, and `ToolStatusNotKept`, when the Agent CRD is too old to keep `status.toolPolicy`, so the read-back fails and nothing is published.
  - **A1.2 Tool names.** Each `allowedTools` entry matches `^[A-Za-z0-9_.-]{1,64}$`, and a binding lists at most 64. Admission refuses anything else. The worst-case rendered membership expression is about 5,000 characters, inside the CRD's 16,384.
  - **A1.3 API details.** `rateLimitPerMinute` is optional: unset means no limiter, and removing it removes the live limiter. The binding's `name` stays in the revision digest projection, so existing Agents with a name-only binding do not mint new revisions on upgrade.
- **A2 (2026-12-24, [#339](https://github.com/Quinyte/assayd/issues/339), measured; no rule changes) — the policy holds for MCP 2026-07-28 clients on agentgateway 1.8.1.** The gate and the e2e had used the 2025 versions only. 2026-07-28 removes `initialize` and sessions, and repeats the method and the tool name in headers, so those results did not carry over. On that version `tools/list` shows only `allowedTools`, any other tool is refused with HTTP 400 and `-32602 unknown resource`, and the throttle contract above is unchanged. The rendered policy is the same for every version. Separately from the policy, agentgateway itself refuses a call whose `Mcp-Name` header disagrees with its body, with HTTP 400 and `-32020`. `TestOperatorEmittedToolPolicyWithSpecTools` asserts these replies for the operator's own objects. `TestMCPToolRouteWritersPositiveControl` shows that a route without a policy lists both tools and answers the refused call. That a refused call never reaches the server comes from a run by hand, not from the e2e. Evidence and what was not measured: `docs/research/mcp-2026-07-28-tool-policy-2026-12.md`.
- **A3 (2026-12-26, [#394](https://github.com/Quinyte/assayd/issues/394), uncritiqued) — a tool ConfigMap goes with its Agent, and one left behind is taken over.** The text above gave the ConfigMap a GC of its own and said nothing of the teardown. Up to v0.9.0 the teardown deleted only the env copies, so an Agent deleted while its run namespace stayed left its tool ConfigMaps. The same Agent created again has the same revision, so the same ConfigMap name, and refused the leftover for its old UID: `ToolPolicyApplied=False/ToolPolicyUnverifiable`, and no tool route. TEST 7 of `hack/upgrade-test.sh` makes this state on v0.9.0 and shows that the upgrade alone brings the tool back.
  - **A3.1 Teardown.** Before it is released, the finalizer deletes this Agent's tool ConfigMaps of every revision. As in design 02 A57, the name decides what may be deleted, here and in the GC: `<agent>-<ns-hash>-<rev>-tools-0` for the revision its label gives. Labels alone are not enough. A ConfigMap that someone relabelled as another Agent's, another revision's or no tool intent is left behind. Unlike A57's env copies, only a changed UID label is put right, by A3.2. After any other change of label a person has to delete the ConfigMap.
  - **A3.2 Takeover.** When the operator records the tool intent of the revision the spec gives, it uses an existing ConfigMap of that name only if the ConfigMap is immutable, is not being deleted, and has exactly the labels, digest, checksum and data the operator would write. The Agent UID label may name another UID, but not be missing or empty, nor name an Agent that still exists in the namespace. The operator then writes its own UID there. Other metadata, such as another annotation, is ignored and kept. Everything else is refused as before, and looked at again within a minute. A refusal says why in the condition. An API error is logged and not quoted there, as in design 03 A90. The content decides what the policy allows, and it is compared whole, so a takeover cannot widen an allowlist.
  - **A3.3 An Agent already refused.** It recovers on the new operator's first passes if its spec still gives the refused revision. If the spec was edited since, or a rollback pin stands, the serving revision's leftover is not taken over, because the spec no longer says what it should hold. The tools come back once the new revision is promoted, or the old spec is put back and the pin removed.
  - **A3.4 What stays.** A leftover that is not taken over is not deleted, even once the new Agent has retired its revision: it carries another UID, and there is no spec to compare it with. It holds a binding's name, Backend, allowlist and limits, and no Secret value. It is taken over if the spec gives that revision again, and otherwise goes with the run namespace.
- **A4 (2026-12-28, [#375](https://github.com/Quinyte/assayd/issues/375), design 39) — a tool host can carry a candidate's policy.** "Serving revision selection" above holds for every host that the serving revision uses. A host that it does not use carries the gated candidate's intent, from before its evals. While no A2A route is published, the serving revision is `status.activeRevision`: it keeps the tools it already has and is given no new ones. Before, they were withdrawn. A pass that finds the live Agent newer than the one it holds leaves the tool hosts as they are.
