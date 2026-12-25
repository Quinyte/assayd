# A served Agent's auth policy, changed so that it is no longer the operator's

What does the operator report when `<agent>-auth` stops being the policy it served? Measured for design 34 (#93).

- **Date:** 2026-12-25
- **Code:** `185ee1a`
- **API server:** envtest, Kubernetes 1.36.2, with the agentgateway 1.4.1 CRDs that envtest pins. No gateway and no kubelet: the test writes route and policy status, and a stub answers the probe.
- **Method:** a throwaway test, not committed. Each row takes a new API-key Agent to `Served`, accepts its route and policy, writes a key set, makes the change, and runs five passes. The rows on the older render and on recovery ran one to three.

**Scope: the operator's reports, not the gateway's answers.** That an accepted route with an unattached auth policy answers an anonymous request with `200` was measured elsewhere: [1.5.0](a80-policy-half-conformance-2026-09.md) and [1.8.1](agentgateway-1.8-bump-2026-12.md). It was not measured again here, and no run here joins the two.

## Today

In rows 1 to 6 the object digested to `status.auth.appliedDigest` before the change. In every row the route kept its backend after it.

| # | State of `<agent>-auth` | Put back | `Ready` | `GovernanceSkipped` |
|---|---|---|---|---|
| 1 | Untouched | — | True | False, `AuthVerifiedOnOneReplica` |
| 2 | `targetRefs` changed, UID label kept | yes | True | False, `AuthVerifiedOnOneReplica` |
| 3 | UID label removed, target kept | no | False, `ForeignTrafficPolicy` | True, `ForeignTrafficPolicy` |
| 4 | UID label removed, `targetRefs` changed | **no** | **True** | **False, `AuthVerifiedOnOneReplica`** |
| 5 | All three `assayd.dev` labels removed, `targetRefs` changed | **no** | **True** | **False, `AuthVerifiedOnOneReplica`** |
| 6 | UID label removed, `spec.traffic` removed, target kept | **no** | **True** | **False, `AuthVerifiedOnOneReplica`** |
| 7 | UID label kept, `targetRefs` changed, recorded digest is one this build does not render | **no** | **True** | **False, `AuthVerifiedOnOneReplica`** |

Row 7 stands for an operator upgrade that changes the rendered policy. The recorded digest was a made-up value that no object has, so this row shows today's silence and not what the rule should do with an untouched object. The run below, where object and record agree, shows that.

**The watch.** Removing the labels reached a watch filtered on `assayd.dev/agent` as a delete event, about 4 ms later, carrying the labels from before the change. So the change itself can be mapped to its Agent. This used a plain filtered watch, not the running operator.

**Rollouts.** With row 4's object in place, a new image was made available. The operator promoted it, and the Agent still read `Ready=True`.

## The way out

On `185ee1a`, with row 4's object in place, the object was deleted. The next pass wrote the Agent's own policy under the missing-policy `Lock`, and `Ready` and `GovernanceSkipped` read `AuthPolicyMissing`. With the policy accepted and the stub answering an attributed `401`, the `Lock` ended and the Agent read `Ready=True`. With the throwaway rule below, the same delete also started the `Lock`; that run was not taken to its end.

**When this build does not render the recorded digest, deleting makes it worse.** An object and a record were made to agree on another render, and the object was deleted. The pass returned an error: the recorded target cannot be rendered, "Nothing is written. Delete the Agent and create it again". No policy was written back. The error is the one `internal/refgen/reasons.yaml` lists as `AuthTargetUnrenderable`, which does not withdraw the route.

## With a throwaway version of the rule

The rule: after re-assertion, an object that exists and does not digest to `status.auth.appliedDigest` is reported, unless `ForeignTrafficPolicy` already names it.

- Rows 1, 2 and 3 were unchanged. Rows 4 to 7 read `AuthPolicyNotAsServed` on `PolicyApplyIncomplete`, `GovernanceSkipped`, `Ready` and `Degraded`, and the route stayed published.
- An object and a record that agreed on another render raised nothing while untouched, and were reported once `targetRefs` changed.
- Of the 697 existing envtest tests, two failed because of the rule: `TestARenderUpgradeDoesNotSilenceTheKeySource`, and the case "a held claim over a pass that judged no policy" of `TestAnUnknownReadingHoldsAStandingReport`. Both write a recorded digest that no object has. 27 more failed for want of `helm`, which this machine did not have, and the same 27 fail without the rule.
