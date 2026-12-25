# Design 34: report an auth policy that is no longer the one served

- **Status**: **The first slice was approved by the human on 2026-12-25 (ADR-0036 Amendment 7).** The first slice is the whole of this document as merged with that amendment. Built for v0.9.0. Two critique rounds; no reviewer read the answers to the second. The human's approvals, by design and part, are listed in `docs/designs/README.md`.
- **Phase**: P1 · **Size**: S · **Date**: 2026-12-25 · **Issue**: [#93](https://github.com/Quinyte/assayd/issues/93)
- **Track**: ADR-0036 item 2. Design 03 is frozen (item 3), so this is its own page. It adds one report beside design 03 §3.2 and §3.3.3 and changes no rule in them.
- **Charter**: slow plane only. No pod, primitive, CRD field, watch, API read or RBAC rule is added.

## 1. Problem

An Agent served with API keys relies on one object, the `AgentgatewayPolicy` named `<agent>-auth` in its run namespace. The operator puts that object back when it drifts, but only if it still carries the Agent's `assayd.dev/agent-uid` label (design 03 §3.2) and this build still renders the digest in `status.auth.appliedDigest` (§3.3.1). Otherwise it leaves the object alone, which is right, and writes only a log line, which is not.

`ForeignTrafficPolicy` reports an object that is not the Agent's **and still targets the Agent's route**. The other cases are reported nowhere: the Agent stays `Ready=True`, and `GovernanceSkipped=False` still quotes a probe of a policy that is gone. Design 03 A82 recorded this gap.

Measured in envtest on `185ee1a` ([note](../research/auth-policy-not-as-served-2026-12.md)):

| What happened to `<agent>-auth` | Today |
|---|---|
| Changed, label kept | Put back |
| Label removed, still targets the route | `ForeignTrafficPolicy`, `Ready=False` |
| Label removed, no longer targets the route | **Not put back, not reported** |
| Label removed, traffic rules removed | **Not put back, not reported** |
| Changed, label kept, after an upgrade that renders another digest | **Not put back, not reported** |

On the gateway, an accepted route whose auth policy attaches to nothing answers an anonymous request with `200` (measured on agentgateway 1.5.0 and 1.8.1).

**Who can do it.** With the chart, admission lets only the operator and `admission.extraOperators` write policies in a run namespace. That leaves those identities, an administrator who removes the admission policy, an install without it, and a change made before it was installed. This is a missing alarm behind a lock, not a missing lock.

## 2. Decision

**Compare the stored object with the recorded digest, and report a difference.** On a pass that serves an API-key Agent with no transaction in the slot, after the operator has re-asserted what it may, `<agent>-auth` must digest to `status.auth.appliedDigest`. The digest covers the name, the three `assayd.dev` labels and the whole `spec`, so one comparison on the object the pass has already read catches every gap above, whatever the object targets.

If the object exists and differs, `PolicyApplyIncomplete=True` and `GovernanceSkipped=True` with a new reason, **`AuthPolicyNotAsServed`**. `Ready=False` and `Degraded=True` carry it too, unless another cause already holds `Ready`. The message names the object and says the route **may** be open without authentication.

**The message must say which way out applies**, worked out again on every pass because an upgrade can change it:

| This build | What the message says to do |
|---|---|
| Renders the recorded digest | **Delete the object.** The operator writes its own under the missing-policy `Lock`, and trusts it only after an anonymous request gets a `401` it can attribute to the gateway |
| Does not (an upgrade changed the render, or status was restored under a new UID), or writes no policy for this Agent at all (it was edited to `external`) | **Do not delete the object on its own.** Nothing is written back: measured, the `Lock` fails and the route is left with no policy. Delete the Agent, then this object, then create the Agent again. This is an outage |
| Renders it, and put its own policy back on this pass, yet the object still differs: a default in the installed CRD or an admission webhook changes what the operator writes | **Do not delete the object on its own.** The next one would likely be changed too, and the `Lock` cannot settle on a changed policy. Find what changes it and stop that, and the report clears by itself. A pass that compares nothing takes this case from the stored message |

With the chart, only the operator's ServiceAccount or an `admission.extraOperators` identity can write or delete the object (design 07 A11). The operator usually notices a delete within 5 minutes, and later while a new revision is not ready or passes are failing: its watch sees only objects that carry the `assayd.dev/agent` label. Only a pass that reaches the `-auth` step writes the policy back, so where the message says to delete, it also says to fix any other failure the Agent reports first.

**What happens to traffic and to the other reports:**
- **The route keeps serving, and the object is neither changed nor deleted**, as with `ForeignTrafficPolicy`. The owner decided that for the neighbouring reports (design 03 §9: C1; B1 with B4). Withdrawing would let whoever can edit the policy turn the Agent off.
- When a pass raises `ForeignTrafficPolicy` for this same object, that report stands alone. Otherwise the new reason ranks just before `ForeignTrafficPolicy`, so it leads every reason it can stand beside, on all four conditions.
- **A failing pass must not clear it.** A pass that compared reports the result even if a later write fails. A pass that did not compare keeps the stored report. `ForeignTrafficPolicy` is dropped on a pass that ends in an error, and copying that would bring back the false `GovernanceSkipped=False` for as long as the error lasts. On a pass that returns early, an unresolved env source included, both reports are kept.
- **It clears** when the object matches again (with no new probe), when a transaction is in the slot, whose own reasons then apply, or when the gateway is turned off. An absent object puts the missing-policy `Lock` in the slot. An Agent edited from `runtime` to `external` keeps either report, marked as carried and never cleared while it stays external, because no pass then reads its policy.

## 3. What it does NOT do

- **It does not close the route, repair the object or stop a rollout.** The Agent may be open until a person acts, and no alert ships today (design 10). New revisions, gated or not, are still promoted onto the route meanwhile.
- It reports what stands when a pass runs. A change made and undone between passes is not seen.
- An object the operator may put back but could not, because the write failed, is not reported by this reason: `PolicyWriteFailed` says so.
- **It cannot tell a removed `assayd.dev/agent-uid` label from one that something removes on every write.** It says to delete the object in both cases, and in the second that does not help. Nor does it where the label was removed once from an object whose spec something changes on every write: the operator does not write that object, so it cannot see the change.
- It covers served API-key Agents only. `auth: none` has no policy to lose, a refused `Adopt` already says it is unauthenticated, and a transaction in flight already refuses such an object.
- It trusts `status.auth`. Whoever can write both the policy and the Agent's status can hide the change.
- **It cannot tell harm from a harmless difference.** After an upgrade that changes the render, removing one `assayd.dev` label raises it although authentication may still work. So the message says "may".
- **It makes the digest matter more.** If a release changes how `Digest` serializes, or an agentgateway CRD adds a default inside the fields assayd renders, every served API-key Agent would be reported at once, with §2's third row as the way out for the second. Where that upgrade also changed what this build renders, the message gives §2's second row, and recreating the Agent does not end the outage until the default is gone. The golden test guards the first. Envtest guards the second only for the CRD it installs, which is 1.4.1. E8 covers the supported release, and nothing covers a later CRD that a user installs.

## 4. Alternatives rejected

- **Take the object back.** Its Kubernetes UID, recorded when the operator writes it, would prove it is the same object with a label removed. That needs a new status field and a second ownership rule beside §3.2's, and a replaced object would still need this report. It can follow (Q2).
- **Treat it as a missing policy.** The `Lock` cannot write over an object that is not the Agent's, so it would stall under a reason that says "missing" of an object that is there.
- **Send an anonymous request on every pass.** It would test the real thing. The owner was offered a repeat probe for a neighbouring case and did not take it (B2).

## 5. Evidence owed before this is called done

A throwaway version of the comparison reported every gap in the table and left the first two rows as they are. It was then removed. It did not have the two messages or the rules for failing passes, which come from the critique. Every row here is owed in full.

| # | Assertion | Falsifier (a mutation that must fail the row) |
|---|---|---|
| E1 | envtest: each unreported row of §1 raises the reason on all four conditions, the route keeps its backend, and the object's `resourceVersion` does not move | Return early when the label is missing; compare only `targetRefs`; strip the backend; write over the object |
| E2 | envtest: label removed and route still targeted raises only `ForeignTrafficPolicy`; with another foreign policy on the route, the new reason leads | Drop the "already named" test; swap the order |
| E3 | envtest: a changed object that carries the label is put back and nothing is raised | Compare before re-asserting |
| E4 | envtest, digest rendered: the message says to delete; the delete leads to `AuthPolicyMissing`, then `Ready=True` after an attributed `401` | Skip the `Lock` while the report stands |
| E5 | envtest, digest not rendered: an untouched object raises nothing; a changed one raises the reason and says not to delete it; putting it back clears the report, and so does turning the gateway off; deleting it anyway gives the `Lock`'s reasons; deleting the Agent and the object and creating the Agent again reaches `Ready=True` | Compare with this build's render; use one message for both cases; never clear; keep the report over an absent object |
| E6 | envtest: the report survives a lost race, a lasting route-write error (also with the label removed and the route still targeted), an unresolved env source, an unavailable run namespace, a release pin that does not resolve, and an edit to `external`. `Ready` stays `False` in each, also when a compile failure stands beside a lost race. A report kept across a change of render changes its advice. An object changed as it is written is never one to delete, on a pass that compares and on one that does not. With the gateway off, no pass carries advice to delete | Report only when the pass succeeds; leave the reason out of the carried ones or of the lost-race list; copy the stored message; tell an external Agent to delete; forget that the operator had put its own back; carry a report with the gateway off |
| E7 | envtest, an Agent with a recorded card: a label-stripping edit alone wakes the operator in under 5 seconds | Drop the policy watch |
| E8 | e2e on the pinned gateway, as the operator's identity: the Agent reads the reason and the anonymous answer is recorded; after the delete, `401` and `Ready=True`; an untouched Agent is never reported | Remove the report; report every object |

Two existing tests write a recorded digest that no object has, which the new rule reports. Their fixtures change, not what they assert (the note names them).

## 6. Owner decisions (2026-12-25)

The owner accepted this design as recommended.

- **Q1: report this, and only report it. Decided: yes.** It ends the case where a possibly open Agent says it is protected, and it matches the owner's earlier decisions on the neighbouring reports. The costs, accepted with it: the Agent may stay open, and keep taking new revisions, until a person acts; a harmless edit after an upgrade also turns it `Ready=False`; and in that upgrade case the way out is to recreate the Agent.
- **Q2: should the operator also take the object back by itself? Decided: not now.** It needs a new status field and a wider ownership rule. Decide it after the report has shipped.
- **Q3: build it in v0.9.0? Decided: yes** (ADR-0036 Amendment 7). It is small and adds no API. [#365](https://github.com/Quinyte/assayd/issues/365), where the `ForeignTrafficPolicy` message gives the wrong one of §2's two ways out, is fixed in the same pull request.
