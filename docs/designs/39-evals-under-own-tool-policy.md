# Design 39: evaluate a revision under its own tool policy

- **Status**: **The first slice was approved by the human on 2026-12-28 (ADR-0036 Amendment 9)**, to be built first in the release after v0.10. The first slice is the whole of this document as merged with that amendment. Two critique rounds, both REVISE; the edits that answer the second had no independent review. **Built** ([#375](https://github.com/Quinyte/assayd/issues/375)), with decision 2 of A1; decision 1 of A1 is built too ([#410](https://github.com/Quinyte/assayd/issues/410)). What the build settled, and where each row of §5 is measured, are in A2 (§10). **Amendment A1 (§9) was approved by the human on 2026-12-28 (ADR-0036 Amendment 11).** It had two critique rounds of its own, both REVISE, and the edits that answer the second had no independent review either. The human's approvals, by design and part, are listed in `docs/designs/README.md`. Reviews: [round 1](reviews/39-critique-r1.md), [round 2](reviews/39-critique-r2.md).
- **Phase**: P1 · **Size**: S · **Date**: 2026-12-28 · **Issue**: [#375](https://github.com/Quinyte/assayd/issues/375)
- **Track**: ADR-0036 item 2. Roadmap v0.10 D5 makes this a design only: no build is planned in v0.10.
- **Stands on**: designs 30, 32, 35 and 36. It answers the questions that design 36 §4 left to a later attempt.
- **Amends**: design 30's serving revision selection (tools while no A2A route is published), design 35 §4 (a host answers 404 until its revision is promoted; what `ToolPolicyApplied` means) and design 36's notice.
- **Charter**: slow plane only. No pod, primitive, dependency or API field.

## 1. Problem

A candidate's evals never meet the tool policy it will get (design 36). An Agent's **first** revision has no tools at all while it is evaluated. A later one has the serving revision's tools. So a wrong allowlist can pass, and so can an agent that never sends its caller token. A right one can fail: **a gated Agent cannot add a tool together with a case that needs it**. The way out today is to publish once without the gate.

## 2. Decision

**A tool host that the serving revision does not use carries the gated candidate's policy.** Today it carries nothing until the promotion. Each binding has its own host (design 35), so this covers:

- every tool of an Agent's **first** revision, because nothing serves yet;
- a binding that a later revision **adds under a new `hostPrefix`**, when the serving revision has a tool already;
- the **first tool** of an Agent that already serves without tools, if the operator has recorded that the serving revision has none (A1, §9).

**Without that record, a first tool is not covered.** The operator cannot tell a revision without tools from a lost record. Its candidate is then evaluated without the tool. A1 says when the record is missing, and gives the way out. Publishing that revision once without the gate works too, untested. `GatesPassed` goes on saying there that evals do not use a revision's own policy.

**It does not cover a changed list or Backend on a host that the serving revision uses.** That host has to go on serving. To have such a change evaluated:

1. Add it as a second binding with a new `hostPrefix`, and have the agent use that binding's variables: `ASSAYD_TOOL_HOST_<PREFIX>`, and with `callerAuth` also `ASSAYD_TOOL_TOKEN_FILE_<PREFIX>`. It takes one of the eight bindings.
2. Let that revision be promoted.
3. Remove the old binding. This cuts the old host **at once**, for the serving revision too, whether or not the new revision then passes.

A rollback to a revision from before step 1 needs the old binding back in the spec beside the pin. Without it, that revision serves with no tools.

**The serving revision** is the one that the live A2A route names. While no A2A route is published, it is `status.activeRevision`. A first revision is one where that is empty and no object has the A2A route's name, so a lost status beside a live route is not a first revision (design 36 A1). If the serving revision's recorded tool intent cannot be read or verified, every host counts as used, as today.

**While no A2A route is published, the serving revision keeps the tools it already has**, and is given no new ones. This is for API keys, the default: there the A2A address opens some passes after the first promotion, and the tools that the revision has just passed with would go away in between. It also changes Agents that serve today: they lose their tools while their A2A address is withdrawn, and would now keep them. Removing the binding, losing the Backend's approval or turning the gateway off still cuts them.

**No case is sent until those hosts are up.** For each host that this rule gives to the candidate, the eval controller reads the route and the policy live before it starts a run and before each claim. Both must be the recorded objects and hold what the operator would write, and the Gateway must report them current, with the route forwarding. The candidate's hosts come from its spec, so one whose own tool intent could not be recorded waits too. Until then the gate says `EvalWaitingForTools`, names the binding, and points to `ToolPolicyApplied` for the cause. It comes after `EvalWaitingForAuth` and before `EvalCandidateUnaddressable` and the refusals to start a run. For every other host, evals run as today.

**What the operator says changes.** Where the rule gives the candidate nothing, `GatesPassed` keeps today's text. Elsewhere design 36's advice to publish once without the gate goes, and the sentence states a limit that is true of older passes too: a pass covers a revision's own tool policy only on hosts that no serving revision used, and only if its evals started under a release with this rule. `ToolPolicyApplied` can now be `True` for a candidate's host, and its message names the revision. `docs/agent-contract.md`, `docs/install.md` and the conditions reference say the same.

## 3. The four questions in #375

| Question | Answer |
|---|---|
| Which revisions keep a route during a promotion? | The serving one keeps every host that it uses and that is still in the spec, as today. A host that only the candidate uses normally does not change at the promotion. If the operator's write to the A2A route is refused at that moment, the host goes away and comes back within some passes |
| How does the eval controller know that a route is live? | The status record says which objects and which revision. The live route and policy say whether they are in force now. The record alone is never enough. **The Backend is not read.** A change to it, or a lost approval, is seen at the Agent controller's next pass, and a case sent before that can pass or fail for good. So can one where anything changes between the read and the agent's call |
| What happens on opting out? | There is nothing to opt into |
| Is losing tools at a promotion acceptable for a running task? | This design does not change it. On a host that both revisions use, the list changes at the promotion. After a change made through a new `hostPrefix`, the old Pods keep the old host until its binding is removed |

## 4. What it costs

- **A candidate that has not passed can call real tools of its own.** Until now it could reach only the serving revision's. Whoever can edit a gated Agent can open a tool host with any list, on any Backend that an administrator approved, before any pass. Until now they had to pass the gate or remove it. A new host also has its own rate limit beside the old one's.
- **A candidate that failed keeps those hosts** until another replaces it, so that an edited suite can be run on it. Without `callerAuth`, any Pod that reaches the gateway can call them, as with every tool host today.
- **A candidate whose own tools cannot come up now waits**, for example while its Backend is not approved. Today it is evaluated without them, and promoted if its suite needs none. The ways out are to get the Backend approved, take the binding out, or remove the gate. The serving revision is not affected.
- **At the upgrade**, a run in progress is not started again. Its remaining cases run with the tools, so one verdict can mix both. A pair that already failed stays failed; edit the suite or the spec.
- **Removing the gate** withdraws a candidate's own hosts for a moment while it is promoted.
- **Going back to an older operator** needs no preparation. It withdraws the host and waits for the promotion, as it does now.

## 5. Evidence

Measured on 2026-12-28 with throwaway changes to main at `4864c41`: the operator's two controllers on a real API server, **with no gateway and no tool call** ([research](../research/evals-under-own-tool-policy-2026-12.md)). That 1.8.1's proxy keeps two hosts of one Agent apart is P1 to P4 of design 36's research.

- **S1**: a first revision was held at 0 cases until its host was up, and its route did not change through the promotion. With an API key, and with an auth type that does not compile, the route did not change either.
- **S2**: a later revision's new host came up beside the serving one, which did not change. Evals waited for it, and the promotion did not change it. Dropping the old binding afterwards worked.
- **S3**: a changed list on a used host was evaluated as today, and so was one after a lost status.
- **S4**: no case was sent with the policy widened or deleted, with the route deleted or pointed elsewhere, with the Backend not approved, or with the candidate's intent not recorded. With the Backend changed or its approval removed after the last pass, **a case was sent**.
- **S5**: the three steps for a changed list worked. A pin to the revision before them had no tools until the old binding was back.
- **S6**: the first tool of an Agent that served without tools was evaluated without it.

Owed before it is called done:

| # | Assertion | Falsifier |
|---|---|---|
| E1 | e2e, `auth: none` and API key: a first revision whose list lacks the tool that its case needs **fails its evals**. With the tool in the list it passes and is promoted, and its first call after that works. The route's generation is the same from the evals until the A2A address is open | Take the intent from the A2A route only; withdraw while no A2A route is published |
| E2 | e2e: E1 for a tool that a later revision adds under a new `hostPrefix`, while the serving revision is under calls. None of its calls fails before the promotion | Give the candidate a host that the serving revision uses |
| E3 | e2e: with `callerAuth`, a first revision whose agent sends its token passes, and one that sends none fails | Leave the check out of the candidate's policy |
| E4 | envtest: no case is sent while the route or the policy is missing, changed, someone else's, pointed at another Backend, not reported current, or another revision's; nor while the Backend is not approved or the candidate's intent is not recorded. The message names the binding | Drop each check in turn; trust the record alone; read an unrecorded candidate intent as "no tools" |
| E5 | envtest: after a lost status beside a live A2A route, nothing of the candidate is published at a host that the serving revision uses, and nothing is held. The same with an unreadable serving intent | Decide on `status.activeRevision` alone; treat an unreadable intent as "not in use" |
| E6 | envtest: an Agent whose A2A route is withdrawn keeps its tools, and its candidate gets only the hosts that the active revision does not use. A refused write to the A2A route at a promotion ends with every host up | Decide on the A2A route alone |
| E7 | envtest: a failed candidate keeps its hosts, and an edited suite runs on it. The next candidate replaces them, and one without the binding withdraws them | Withdraw on failure; keep by name alone |
| E8 | envtest: an incomplete binding, or a disabled gateway, holds nothing | Wait for every binding |
| E9 | Upgrade: an Agent waiting at the gate, and a serving one, keep their Pods and revisions | Put anything new in the digest |
| E10 | `GatesPassed` says the new sentence for a first and a later revision. It keeps today's for an Agent that served without tools, an unreadable serving intent and a lost status | Say the new sentence everywhere; keep design 36's text |
| E11 | envtest: the three steps for a changed list, a pin to the first revision, and the old binding put back | Keep the old host after its binding is gone |

## 6. Alternatives

- **A host per revision, opt-in.** This is design 36's cut slice, and round 1 reviewed a new version of it here. It would also cover a changed list on a used host without a second binding, and its rollout worked in the lab (R1, R2 in the research). It needs a new field, a new status list, `callerAuth`, clean-up by label, and up to eight more routes for each kept revision. Old Pods would keep their old list, even one that failed the gate. Nobody has asked for it, and a new `hostPrefix` does the same job by hand.
- **Give a used host both lists during the evals.** The serving revision would get tools that no gate has passed for it, and a wrong list would still pass.
- **Leave it at design 36's sentence.** It says that the gate has a gap, and leaves it.

## 7. Questions, with the owner's answers (2026-12-28)

The owner took all five as recommended.

- **Q1: approve this page?** Yes.
- **Q2: when to build it?** First in the release after v0.10. It is small, and it removes the need to publish a first revision without its gate.
- **Q3: may a candidate wait when its tools cannot come up?** Yes. A verdict given without its tools can be wrong, and a failed one is final. The other choice is to evaluate it without them, as today, and say so.
- **Q4: should the build also cover the first tool of an Agent that serves without tools?** Yes, as an amendment to this page with its own review. Each new revision would also record that it has no tools, so that only a missing record is unreadable. Revisions made before the upgrade stay uncovered until their next promotion. It came out of the last review round this page was allowed, so it is neither designed nor tried here, and this approval does not cover how it is done. (Loosened the same day by ADR-0036 Amendment 10: v0.11.0 does not wait for this part, #410. A1, §9, is that amendment. It says which older revisions are covered without a promotion.)
- **Q5: close #375 once this is built?** Yes, with a host per revision left until someone asks for it.

## 8. What it does NOT do

- A changed list or Backend on a host in use is still evaluated under the serving revision's policy.
- An Agent's first tool after it has served without any is evaluated without it where the operator has not recorded that the serving revision has none (A1, §9).
- If an object that is not the operator's has the A2A route's name, a first revision is evaluated without its tools, as today.
- A pass proves only the tools that the suite's cases use.
- "Reported current" is the Gateway controller's word, not proof that every proxy has it.
- An Agent whose A2A auth does not compile still gets no tools at a later promotion for a binding that it had before, or after its tools were withdrawn for any reason.
- An agent that connects to its tools only once, when it starts, may start before its host is up, as today.

## 9. Amendment A1 (approved 2026-12-28): the first tool of an Agent that already serves without tools

**Approved by the human on 2026-12-28 (ADR-0036 Amendment 11). Decision 2 is built, with §2 (#375), because it closes a gap in it. Decision 1 is built after it (#410).** Issue: [#410](https://github.com/Quinyte/assayd/issues/410). It goes on top of §2. Two critique rounds, both REVISE; the edits that answer the second had no independent review ([round 1](reviews/39-a1-critique-r1.md), [round 2](reviews/39-a1-critique-r2.md)).

**Problem.** A revision without tools leaves no record about tools, and the operator cannot tell that from a lost record. So every host counts as used, and the Agent's first tool is evaluated without that tool. A wrong list passes and is promoted. A case that needs the tool cannot pass.

**Decision 1. A revision whose spec lists no tools is recorded as having none.** `status.toolIntentChecksums` holds a checksum for each kept revision with tools. For one without, it now holds the word `none`, kept as long as a checksum would be. That revision uses no host, so §2's rule gives the candidate all of its own. **A missing record stays unreadable.** The digest covers `spec.tools`, so no ConfigMap goes with the word.

**Decision 2. A host is unused only if `status.activeRevision` does not use it either**, and a record of that revision that cannot be read counts as using it. §2 asks only the revision that the A2A route names. While the route lags behind a promotion, for example because the operator's write to it was refused, that is the revision before. If the spec changes again then, the new candidate's list goes on a host of the revision that has just passed, and once the write works that revision serves with it for one pass. §2 alone does this for a new `hostPrefix`; decision 1 would add the first tool. Until the route has moved, that candidate is evaluated without the host, as today.

**Which Agents are covered.** `none` is written where a checksum is written today: for the revision that the spec describes, when no pin is set, in a pass that gets that far. So an Agent from before the upgrade is covered after one pass if its spec still describes the revision that serves. A serving revision has no `none`, and its next first tool is evaluated without it as today, when:

- this operator has not completed a pass with it in the spec and no pin. It was made before the upgrade and the spec has moved on, a pin brought it back, or something that it reads was missing;
- the status was lost, and the spec changed before the next pass;
- it lists a binding that the operator cannot compile, such as one with no `backendRef`.

The way out is to put that revision's spec back without a pin, wait for its `none`, and add the tool again. In the third case, promote a revision that lists no tools first. **If the revision with the tool already has a verdict, passed or failed, change its suite or spec too.** A verdict is final for that pair, so one that passed without its tool would be promoted again with no case sent.

**What the operator says.** `GatesPassed` uses §2's new sentence for these candidates, and adds that an Agent's first tool after it served without any is covered only if the operator had recorded that it had none before those evals started. The active revision counts as serving there too. It keeps today's where no record was found, except after a lost status, where it says nothing, as today. After a rollback to a revision with `none`, `ToolPolicyApplied` says that the revision does not have the binding. The field's description, the pages that §2 names, §2's third paragraph and §8's first point change too.

**What it costs.** §4 now also holds for these Agents: a first tool can be called before any pass, a failed candidate keeps it, and one whose tools cannot come up waits. At the upgrade each Agent without tools gets one status write, and no Pod or revision changes. An older operator that finds `none` does what it does today, with another message.

**Measured** with throwaway changes on a real API server, **no gateway and no tool call** ([research](../research/evals-under-own-tool-policy-2026-12.md), F): the first tool waited for its host, was evaluated with its own list, and kept its route through the promotion. The uncovered cases were as listed, and decision 2 closed the gap it names.

**Owed before it is called done:**

| # | Assertion | Falsifier |
|---|---|---|
| E12 | e2e: an Agent serves without tools and is under calls. Its next revision adds a tool. With a list that lacks the tool its case needs, it **fails its evals**. With the right list it passes and is promoted, and its first call works. No call to the serving revision fails before the promotion | Do not record `none` |
| E13 | Upgrade, e2e: an Agent without tools, made by the release before, gets `none` with no new revision and no new Pod, and then passes E12 | Record it only for a revision made after the upgrade |
| E14 | envtest: the candidate gets nothing where the serving revision has no record, for each case above, and where a revision with tools lost its record | Read a missing record as `none`; record `none` for a binding that cannot be compiled |
| E15 | envtest: `none` stays while its revision can be rolled back to, and goes with it. After that rollback `ToolPolicyApplied` says that the revision does not have the binding | Drop it at the promotion; never drop it; read it as unreadable |
| E16 | envtest: the A2A route's write is refused at a promotion and the spec changes again. No host that the active revision uses ever carries the new list, for a first tool and for a new `hostPrefix`. The same with the active revision's record gone | Ask only the revision that the route names; read a missing record of the active one as "unused" |
| E17 | `GatesPassed` says each sentence where this section puts it. This replaces E10's part about an Agent that served without tools | Keep E10 as it was; say the new sentence with no record |

**Alternatives.**

- **Read a missing record as "no tools".** After a lost status, a host in use would get the candidate's list. E5 forbids that.
- **Compare digests**: if the candidate's spec without its tools has the serving revision's digest, that revision had none. It needs no record, but says nothing when the edit changes anything else, and a first tool usually comes with a new image or prompt.

**Questions, with the owner's answers (2026-12-28).** The owner took both as recommended.

- **A1-Q1: approve this amendment, with both decisions?** Yes. Decision 2 closes a gap in the part that is already approved.
- **A1-Q2: is it enough to document the cases that stay uncovered?** Yes. They stay as they are today, and have a way out. The other choice is to add the digest comparison.

## 10. Amendment A2 (2026-12-28, from the build of #375, uncritiqued): what the build settled

The rule of §2 is unchanged. The build adds one wait and one withdrawal, for a host that an earlier candidate left (the fifth point below). The words of §2 that the code had to settle:

- **"The gated candidate"** is `status.candidateRevision` in a pass that enforces the Agent's gate. A pinned revision that is not available yet is recorded there too, and then gets the hosts that the serving revision does not use. While a pin is refused, the candidate before it keeps its hosts.
- **"The tools it already has"** are the bindings whose publication record names `status.activeRevision`.
- **A binding that no rule gives to anyone** is withdrawn, or not published, as before. Without a gate, a revision's own hosts still come up at its promotion.
- **Every promotion still withdraws and publishes again each host that both revisions use** (design 35 §4). The candidate's own hosts already carry its policy, so they do not change.

**Six things that the page did not say, or said too shortly:**

- **A lost status write at the first promotion can take the host away for some passes**, as a refused write to the A2A route can (§3). With an API key, the A2A route's object is then there beside an empty `status.activeRevision`, which §2 reads as a lost status. The host comes back once the promotion is recorded. A pass whose copy of the Agent is only behind sees the same two things, so it reads the live Agent, finds the promotion there, and leaves the host as it is.
- **"The Backend is not approved" in E4 means never approved, or found to be so by the Agent controller.** Approval lost after that pass is the case of §3 where a case can be sent.
- **A pin or a restored spec can promote another revision than the candidate whose list is on a host.** The A2A route would then name a revision that uses that host while the host still has the candidate's list, for one pass. So a pass that promotes first writes the route of each host that carries neither the outgoing nor the new revision's list, so that it forwards nothing. It does not wait for the Gateway to report that, so the old list can stay in force for as long as the Gateway takes to act on it. If a route cannot be written, the pass promotes nothing and is tried again, and `ToolPolicyApplied` says `ToolPolicyUnverifiable` with the host, the route and the error. The host then comes back with the new revision's list, as a host that both revisions use does.
- **On the pass that promotes, `ToolPolicyApplied` still calls the revision a candidate.** The next pass corrects it.
- **A candidate can leave a host behind.** Take a binding's list away, or the binding itself, and the next candidate has nothing for a host that still carries the list before it. The host is withdrawn, also for a binding with no `allowedTools`, which used to be left alone, and its route is deleted. No case is sent until the Gateway has reported the withdrawal, because a case could still use the earlier list there. A Gateway that does not accept the emptied route keeps the wait open, and `GatesPassed` names the host. Nobody is left to report where the Gateway or its `tools` listener is gone or cannot be read, or where the route is deleted or is not the operator's, so nothing waits there. So an incomplete binding, which holds nothing by itself (E8), can wait for the host it had.
- **A status that is lost whole while a candidate's list is on a host, before the spec changes, takes the record of that host with it.** Nothing then says that the host has to be withdrawn. If the next candidate has no list for that host, its cases can run against the earlier list, and it can serve with it until the host is decided again. It takes both events, and is not covered.

**Not closed: a binding with no `allowedTools` while the serving revision's tools are not known.** Every host then counts as in use (§2), so an earlier list on that binding's host stays, and the next candidate without a list is tested against it. It is so when the serving revision's record is lost, and also when a revision without a list has itself been promoted, because such a revision records no tools: it then serves with the list of the revision before it, as it did before this design. Removing the binding, or giving it a list, ends it.

**Not closed: an object that is not the operator's takes the A2A route's name while an earlier candidate's list is on a host.** Evals then go on without waiting for tools (§8), so the next candidate can be tested against that list: until the Gateway acts on the withdrawal if the new one has a list there, and for as long as the object is there if it has none.

**An edit that lands while a pass runs no longer takes the serving revision's tools away.** Each decision on a tool host reads the live Agent. Before this build, a pass that held an older copy than the live one read that as "no tools" and withdrew the serving revision's host until the next pass. E2 found it on a real cluster: calls to the serving revision failed for about half a second when the new binding was added. Such a pass now leaves every tool host as it is. A read that fails for another reason, such as an API error, still withdraws, as before.

**Where each row is measured.** Each rule named as a falsifier was taken out, and the test failed:

| Row | Where |
|---|---|
| E1 | `TestAFirstRevisionIsEvaluatedUnderItsOwnTools` (`test/e2e`). An Agent with `auth: oauth`, whose A2A address never opens, is what catches both falsifiers there: with the other two auth types the address can open before another pass runs. `TestAFirstRevisionIsEvaluatedUnderItsOwnToolPolicy` (`test/envtest`) has that pass |
| E2 | `TestAToolThatALaterRevisionAddsIsEvaluatedBeforeItServes` (`test/e2e`), with calls to the serving revision all the while; `TestALaterRevisionIsEvaluatedAtTheHostsItAdds`, `TestAnEditDuringAPassLeavesTheServingToolsUp` and `TestAPassWithTheAgentFromBeforeItsFirstPromotionLeavesItsToolsUp` (`test/envtest`) |
| E3 | `TestAFirstRevisionIsEvaluatedUnderItsOwnCallerCheck` (`test/e2e`), `TestACandidatesOwnHostChecksItsCaller` (`test/envtest`) |
| E4 to E7, E11 | `evalowntools_test.go` (`test/envtest`), each test naming its row |
| The first, third and fifth of the six things above | `TestALostRecordGivesTheCandidateNoHost`, `TestAPromotionNeverServesWithAnotherCandidatesList`, `TestAReplacedToolRouteHoldsNoPromotion`, `TestAPromotionThatCannotWithdrawAHostSaysSo`, `TestNoCaseIsSentWhileAnEarlierCandidatesHostForwards`, `TestAReplacedToolRouteHoldsNoEvals`, `TestAToolRouteThatIsGoneHoldsNoEvals`, `TestAGatewayThatIsGoneHoldsNoEvals` and `TestACandidateWithoutAListLeavesTheServingRevisionsHostUp` (`test/envtest`) |
| No gate | `TestAnUngatedRevisionGetsTheHostItAddsAtItsPromotion` (`test/envtest`) |
| E8, E10 | `evalowntools_test.go` and `evaltoolnotice_test.go` (`test/envtest`) |
| E9 | TEST 9 of `hack/upgrade-test.sh`, from v0.10.0. A revision that waited at the gate there also gets its own tools, passes and is promoted, on the Pod it waited with. Its cases use no tool |
| E12 | `TestTheFirstToolOfAServingAgentIsEvaluatedBeforeItServes` (`test/e2e`), with calls to the serving revision all the while; `TestTheFirstToolOfAServingAgentIsEvaluatedUnderItsOwnPolicy` (`test/envtest`) |
| E13 | TEST 9 of `hack/upgrade-test.sh`, from v0.10.0: an Agent without tools gets `none` on the same revision and Pod, and its first tool then fails with the wrong list and passes with the right one. The calls all the while are E12's |
| E14 | `TestAFirstToolGetsNoHostWhereTheServingToolsAreNotRecorded` (`test/envtest`) |
| E15 | `TestARevisionWithoutToolsIsRememberedWhileItCanBeRolledBackTo` (`test/envtest`) |
| E16 | `TestAHostOfTheActiveRevisionIsNeverTheNextCandidates` (`test/envtest`) |
| E17 | `TestTheEvalToolNoticeOfAFirstTool`, and the test of E14 where nothing is recorded (`test/envtest`) |

Not measured: more than one replica of the proxy.
