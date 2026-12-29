# Design 38: check a rollback before it is served

- **Status**: **The first slice was approved by the human on 2026-12-26 (ADR-0036 Amendment 8)**, to be built in v0.10, after design 37's code. The first slice is the whole of this document as merged with that amendment. Two critique rounds; the edits that answer the second had no independent review. It is built ([#178](https://github.com/Quinyte/assayd/issues/178)): design 02 A92 records what it changes there. The upgrade from v0.9.0 is TEST 8 of `hack/upgrade-test.sh`. Two Agents are already pinned there and keep serving, a gated one to an unevaluated revision and an ungated one to a revision whose Secret has changed since; the same two pins set afterwards are refused. It sends no calls. The human's approvals, by design and part, are listed in `docs/designs/README.md`. Reviews: [round 1](reviews/38-critique-r1.md), [round 2](reviews/38-critique-r2.md).
- **Phase**: P1 · **Size**: M · **Date**: 2026-12-26 · **Issues**: [#178](https://github.com/Quinyte/assayd/issues/178), [#161](https://github.com/Quinyte/assayd/issues/161)
- **Track**: ADR-0036 item 2.
- **Stands on**: design 02 (the pin, A66 to A70, A80, A86) and design 16 §1.1 as built. Design 16 is frozen and is not edited. Where its Q5 (a) says which pins are admitted, and its A22.17 (a) what a refused pin leaves undone, this page governs. Both were the owner's decisions, and Q1 and Q5 change them. It also replaces A25.5's rule that the gate reads `passed[]` only for a reverted spec: a pin now reads it too.
- **Charter**: slow plane only. No pod, primitive, dependency, API field or permission is added.

## 1. Problem

`spec.release.targetRevisionDigest` pins an Agent to a retained revision, which then serves without being evaluated. Three things are wrong with it on main:

- **The pin accepts a revision that never passed.** On a gated Agent it refuses two: the one the current spec mints, and one recorded as failed against the suite in force. Every other is served.
- **The pin brings back an old Secret value.** A revision reads its own copy of each Secret, made when it was minted. If a key was rotated because it leaked, a rollback serves with the leaked one, or fails with one that no longer works. If the current spec no longer names the Secret, its copy may not be looked at at all: `verifyRetainedMaterial` walks the current spec's sources. (That check is gone since design 02 A93.)
- **A refused pin freezes the report and the gateway** (#161). The refusal returns early and leaves `Ready` as stored, so `Ready=False/EnvSourceUnresolved` can stay after the source is back, while the active revision serves. The gateway step does not run either. While the refusal stands, a missing `-auth` policy is not written again, and an edit from `auth: none` to `apikey` does nothing, while `Ready` and the auth conditions still read as they did.

ADR-0031 Amendment 1 asks for the first two checks, and says both need a `status.revisions[]` record. They do not. `status.eval` already keeps recorded passes, and the Secret to compare with is in the Agent's namespace.

## 2. Decision

Every pass checks that the pin resolves and that the revision's material is intact, as today. Two new rules follow, the Secret rule and then the pass rule. **They skip a pin that already serves**, because refusing it would roll nothing back. All of it runs before the pass touches the candidate, on every Agent. Today an Agent without an enforced gate has its material checked later, after an unfinished rollout has been dropped.

**Pass rule**, where the gate is enforced (a gate is declared and the EvalSuite CRD is installed). The two refusals above stay. A pin is otherwise admitted only if `status.eval` records a `Passed` verdict for its digest, in the current pair or in `passed[]`. If not, it is refused with `PinnedRevisionNotEligible`.

| The pinned revision | Answer |
|---|---|
| Passed, against the suite in force or another one | Admitted, unless one of the two refusals above applies. `GatesBypassed` names the suite digest it passed while it comes up, and `GatesPassed` once it serves (Q2) |
| Passed, and the suite is now missing or unreadable | Admitted. A broken suite must not block a rollback in an incident |
| Served before the gate was added | Refused: nothing evaluated it (Q1) |
| Its evals never finished, or it later failed | Refused. A later failure already removes the recorded pass |
| The Agent CRD is too old to keep the record | Refused, because nothing says it passed |
| Its pass dropped off `passed[]`, which keeps 10 | Refused, but not expected: `ReleasePinUnresolvable` comes first. Ten other revisions must pass after it, and only the two newest are retained beside the active one and the candidate |

The message gives both ways out: clear the pin and revert the spec, so that the gate evaluates the result; or leave the pin in place and remove `spec.gates`, which is recorded (design 16 Q9). Clearing the pin before removing the gate would promote a held candidate, so the refusals that say "remove `spec.gates` and then pin" today are reworded.

**Secret rule**, on every Agent, gated or not. The operator takes every Secret value the retained Deployment reads, from its `env` and `envFrom`, and compares the retained copy with the live Secret it was made from, read uncached. If a value differs, or the key or the Secret is gone, the pin is refused with a new reason, `PinnedSecretChanged`. Going by the Deployment, not the current spec, covers a Secret the spec has since dropped.

- Keys the revision does not read may change freely.
- If a live Secret cannot be read, or if any copy the Deployment reads is gone, a ConfigMap's included, the pin is refused as `ReleasePinUnresolvable`, which says so. `PinnedSecretChanged` is kept for a difference that was seen.
- The message names the Secret, never a key or a value. The way out is to clear the pin and revert the spec, which mints a revision with today's Secret, or to put the old value back if it is still good. If the spec then mints the pinned revision itself, a gated Agent needs the pin cleared.
- A rotation costs less than it seems. It mints a new revision of the same spec, and once that has served (and, with a gate, passed) it is a target for the next rollback.

**What else is checked.** Nothing, and this is the whole list:

| Follows today's rules after a rollback, already | Comes back with the revision, not checked |
|---|---|
| Its `-auth` policy: the current spec says whether a key is needed, and the gateway reads the keys live | Its image, and that image's signature |
| Tool destinations: a tool host needs its binding in the current spec, and a Backend that is approved today | Its tool policy: its own `allowedTools`, rate limit and `callerAuth`. They can be weaker than today's, or have no caller check at all (Q4) |
| Which Agents may call it (design 37, when built) | Its ConfigMap values, and anything written directly in `env` |
| The run namespace's quota, and its ingress policy where enabled | The rest of its Pod template |

So "a forbidden destination" means a tool host here. Nothing restricts where a Pod connects directly, before or after a rollback (#296).

**A refused pin** (#161), for each of the three reasons. `Degraded=True` with the refusal, as today, and phase `Degraded` unless the gateway step reports `Pending`. Then the pass finishes for the active revision, as design 02 A86 does for a candidate whose material fails:

- `Ready` is derived again: `True/Available` when the active revision has available replicas, its Service exists and has an address, and the gateway step reports no fault. Otherwise it is `False` with that cause. With no active revision it is `False` with the refusal's reason. A86's Service check skips a missing Service, and an active revision that the current spec mints, so here it must cover both, and its message says to clear the pin.
- `Progressing` is `False` with the refusal's reason, so that it stops saying a revision is rolling out. The first pass without a refused pin drops that reason, wherever it ends.
- The route and `-auth` are converged for the active revision. The candidate is not advanced and nothing is collected.
- If the active revision, its Service or its route is also at fault, that cause gives `Degraded` its reason, and the message carries the refusal too.
- Every refusal is looked at again within `CardDriftInterval` (5 minutes), or sooner if the gateway step asks. `ReleasePinUnresolvable` has no requeue today. Applying the same pin again changes nothing, so it does not bring a new pass, although design 16 A26.7 says it does.

**Failure modes.** The rule can refuse a good rollback in an incident: that is its cost, and each message names the way out. It reads only the spec, status, the Deployment, its copies and live Secrets, so a restart changes no answer. A Secret changed between the check and the switch is caught only if a pass runs in between. On upgrade, a pin not yet serving is judged by the new rules, and one that serves is left alone.

## 3. Evidence owed

All envtest and mutation-checked, except R8.

| # | Assertion | Falsifier |
|---|---|---|
| R1 | Gated: a pin to a revision with a pass in the pair, and one with it only in `passed[]`, is served. One that served before the gate, and one whose run never finished, is refused by name, and the active revision keeps serving. With the pin kept and `spec.gates` removed, the pinned revision serves and the held candidate does not | Drop the rule; read only the pair, or only `passed[]`; ignore the pin once ungated |
| R2 | A pass against an older suite is admitted, also with the suite deleted. A revision with a recorded pass is still refused if the spec mints it, or if it also failed the suite in force | Require the suite in force; refuse with no suite; let a pass override either refusal |
| R3 | Gated and ungated: after a rotation, a deleted key, or a deleted Secret the spec no longer names, the pin is refused with `PinnedSecretChanged`. The value is in no condition, event or log. A missing copy of a Secret or ConfigMap the spec has dropped is `ReleasePinUnresolvable` | Drop the rule; run it only when gated; walk the current spec's sources; print the value |
| R4 | A changed ConfigMap, a changed key the revision does not read, and an added key are all admitted | Compare whole objects; compare ConfigMaps |
| R5 | Each refusal, after an unresolved source: `Ready` is `True/Available` with the active revision available, and `False` with it unavailable, with a missing or headless Service, and with no active revision. The Service cases also with a mistyped pin on an Agent with no rollout. `Progressing` names the refusal, and stops once the pin is cleared while a source is missing | Leave `Ready` or `Progressing` as stored; carry the reason past the pin; always set it `True`; use A86's Service check as it is |
| R6 | While a pin is refused, a missing `-auth` policy is written again, and `none` to `apikey` is enforced. With a route fault as well, `Degraded` carries both causes | Return before the gateway step; let one overwrite the other |
| R7 | A refused pin leaves the recorded candidate as it was, on an ungated Agent too. A pin that serves with no recorded pass survives a rotation and a new suite, but still reports a lost material copy. Each refusal requeues, and a repaired cause is found with no write to the Agent | Check after the candidate step; judge the serving pin; skip every check for it; drop the requeue |
| R8 | Built operator with the real gateway: roll back to a passed revision, then to one refused for its Secret, under calls. No call reaches the refused one | A control for the envtest rows |

Existing tests change with the code: those that pin a revision with no recorded pass (for example `TestAPinToACandidateTheSpecHasLeftIsAdmitted`), the one that holds an ungated refusal to its old place, and design 34's three cases of a report carried past a refused pin. `readyFollowsCarriedAdvice` exists only for the early return that goes, so it goes too. Also changed are the description of `targetRevisionDigest`, with the CRDs and reference generated from it; design 02 §3.3 and §5's rows on rollback, on changed env content and on drift under a refused pin (as a numbered amendment); ADR-0031 Amendment 1's last paragraph (as a new amendment); the comment on `passed[]` that says it never decides a promotion; and `reasons.yaml`, `docs/status.md`, `docs/install.md` and `docs/compatibility.md`, which records the pins that are newly refused.

## 4. Order with design 37

Design 37 (#382) is being built in the same controller. Both touch the gateway step: design 37 adds a second route and a caller policy there, and this page calls that step from one more place, the refused pin. Its rollback test (D6) pins a revision, which on a gated Agent must have passed. **Design 37's code should merge first**, so that this work covers its route from the start and adds the caller list to R6.

## 5. Alternatives

- **`status.revisions[]`, a record for every revision.** It would keep each pass for as long as its revision, and could record what each one read. It is a new API and a new writer, it reopens design 16, and it would admit nothing more for a revision that served before the gate. Rejected.
- **Report and serve anyway.** A condition is easy to miss in an incident, and by then the old credential is in use. Rejected.
- **Give the old revision today's Secret.** That is a new revision that nobody evaluated under the old one's name. Rejected.

## 6. Questions for the owner, each decided as recommended on 2026-12-26

- **Q1. Should a gated Agent refuse a revision with no recorded pass: one that served before the gate was added, or whose evals never finished?** Yes. The cost: **after you add a gate, there is nothing to roll back to until two revisions have passed.** If the first one turns out bad, you evaluate the old spec again or remove the gate. This brings forward your decision on design 16 Q5, "(c) once `status.revisions[]` exists", without that record.
- **Q2. Should a pass against another suite count?** Yes. Otherwise every edit to a suite removes every rollback target. The cost: a rollback can serve a revision that the newer cases would have failed. The record holds a digest and no suite name, so a pass against any suite the Agent has used counts.
- **Q3. Should a changed Secret block a rollback?** Yes, on every Agent. The operator cannot tell a leaked key from a routine rotation. The cost: after a rotation, no version from before it can be pinned, although its key might still work. This reverses design 02 §3.3, which accepted that a rollback can bring back a rotated credential.
- **Q4. Are Secrets the only thing from the revision to check?** Yes, for now. ADR-0031 asks for "current security constraints". The cost: a rollback can bring back a wider tool list, a tool route without the caller check you have since turned on, or an unsigned image. Which of two tool policies is the stricter needs a rule of its own.
- **Q5. Should a refused pin still finish the pass for the revision that serves?** Yes. It replaces your answer to design 16 A22.17, which left it as built. The cost: a refusal no longer leaves everything as it was, because the gateway follows the current spec while it stands.

## 7. What it does NOT do

- **It does not repair the active revision's Deployment or Service while a pin is refused.** Today nothing does either (design 02 §5). A fault there is reported.
- **It does not derive `GatesPassed` again while a pin is refused.** If a run ends meanwhile, `status.eval` has its verdict and the condition is behind, as today.
- **It does not stop a retained revision's Pods.** They keep running with the old value until the revision is collected. The rule keeps the Agent's traffic from them.
- **It does not see a credential revoked only where it was issued.** The Secret must change.
- **It does not re-check a pin that serves.** A Secret rotated later does not reach the pinned revision until the pin is cleared.
- **It does not let a pin serve while a source the current spec names is missing.** That still stops at `EnvSourceUnresolved` (design 02 A70).
- **It does not protect against someone who can edit objects in the run namespace** (design 02 A57).
