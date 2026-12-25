# Design 36: evals that use the candidate's own tool policy

- **Status**: **not approved — proposed.** Nothing here is built. One critique round so far ([round 1](reviews/36-critique-r1.md): REVISE, answered here). The human's approvals, by design and part, are listed in `docs/designs/README.md`.
- **Phase**: P1 · **Size**: S (slice 1), M (slice 2) · **Date**: 2026-12-25 · **Issue**: [#317](https://github.com/Quinyte/assayd/issues/317)
- **Track**: ADR-0036 item 2. Roadmap v0.8 D2 authorized this page and not the build, and put it after design 35 (#316) is settled. That one is still proposed.
- **Stands on**: one tool binding per Agent, as built. Only the last paragraph of §2 and row T8 depend on design 35.
- **Approving either slice needs an ADR-0036 amendment**: item 4 does not have this page in scope, and Amendment 1 accepted the limit it lifts. Slice 2 also needs an exception to design 30 A1.1 (§3).
- **Charter**: slow plane only. No pod, primitive or dependency is added.

## 1. Problem

An Agent's tool binding has one host, and its route follows the serving revision. So a candidate's evals never meet the tool policy the candidate will get. Measured on main, with the operator's controllers against a real API server ([research](../research/eval-tool-policy-2026-12.md), T1):

| Candidate | Tools during its evals | What the owner sees |
|---|---|---|
| The Agent's **first** revision | **None.** No route exists until the gate passes | `GatesPassed=True`, with no word about tools |
| A later revision with other tools | The old revision's allowlist and Backend | The same |

- **A wrong allowlist passes.** So does an agent that never sends its caller token (design 32). Both lose their tools at promotion.
- **A right one can fail.** A case that needs a tool the serving revision lacks fails. For a first revision that is every tool, so a suite that requires such a case never lets it be published. The way round is to publish once without a gate and add the gate afterwards.

## 2. Decision

Two slices, each approvable alone.

**Slice 1: say so.** No API change. Where the gateway is enabled and the Agent has a complete binding (`backendRef`, `allowedTools`, no `requiresApproval`) that has not opted in to slice 2:
- `GatesPassed` ends with one fixed sentence for the reasons `EvalRunning`, `EvalFailed`, `EvalPairAlreadyFailed` and `EvalPassed`: `evals do not use a revision's own tool policy; through the tool route they reach at most the tools of the revision serving at the time, and none if none was`. It comes from the spec alone, so it stays true on every later pass.
- While no revision is active, the first three also say `no revision is serving, so this one has no tool route during its evals`.
- `docs/agent-contract.md`, `docs/status.md` and `docs/install.md` gain the first-revision case and the way round it.

**Slice 2: a tool host per revision, opt-in.** `spec.tools[].hostScope: Revision`, optional, accepted only on a complete binding. Absent means today's behaviour and is left out of the revision digest and the recorded intent, so an upgrade changes neither. Setting it makes a new revision, and from then on:

- **Each revision has its own host**, `<rev>.rev.<agent>.<namespace>.tools.<suffix>`, where `<rev>` is the revision's 10-character name. The Pod gets it in `ASSAYD_TOOL_HOST`, as today.
- **Each has its own route and policy**, compiled as today from that revision's recorded intent, and named `<agent, cut to 35>-<rev>-<10 hex>-tools`. The hex is from the hash of `<namespace>/<agent>/rev/<revision digest>`. A name another Agent holds is refused with `ToolNameCollision`, as today. Admission already reserves these names and hosts.
- **The serving revision and the recorded candidate have a route**, while the current spec still has the binding. A failed candidate keeps its route, because an edit to the suite evaluates the same revision again. Any other revision is *retired*, and its route is withdrawn.
- **Each route has a record** in a new list, `status.revisionToolPolicies`, keyed by revision digest: the fields of `status.toolPolicy`, whether the route has converged, and if not, why. The Agent reconciler alone writes it. Everything that reads the one record today must read these too: withdrawal and its retry, the attestation check, watches, retention of recorded intents, a Gateway namespace move, and the finalizer.
- **A candidate's route waits until no retired record is left.** A serving revision's does not.
- **No case is sent until the candidate's record says converged**, by the rules that make `ToolPolicyApplied` True. Both controllers read that one field. Until then `GatesPassed=False/EvalAwaitingTools`, with the cause. This row comes after the failed ones, and a `Passed` verdict is not held by it.
- **`ToolPolicyApplied` is `True` only when the serving revision's route is applied and no retired record is left.** Otherwise it names the revision and host. A candidate's tools are reported on `GatesPassed` only.

**If design 35 is approved**, each binding opts in on its own, and the list is keyed by `hostPrefix` too. A prefixed binding's host is `<hostPrefix>.<rev>.rev.<agent>.<namespace>.tools.<suffix>`, in its own variable, and `<hostPrefix>` joins the hash. No host can equal one of design 35's, whatever the prefix, because each form has a different number of labels. Nothing waits for a binding that did not opt in. **If it is cut**, delete this paragraph and row T8; the rest stands.

## 3. Behaviour and failure modes

- **What the gate then proves.** The allowlist, the Backend by name, the rate limit and the caller check that ran during the evals are the ones that serve. A later edit to the Backend object is not covered, and does not start a new evaluation.
- **The candidate reaches its new tools before it passes, and keeps them if it fails**, until the spec moves on. Tool calls in evals are already real (design 16 §1.1). This makes them the *new* tools: an untested agent given `refund` can issue refunds while it is on trial. Without `callerAuth`, any Pod that knows the host can too, as today.
- **Promotion cuts the old Pods off.** The promoted Pods keep their host, policy, allowance and token audience. A task still running on the old revision gets 404 from its tools for good. Today such a task gets its tools back after a short gap, under the new revision's policy, because the host is shared. So opting in is worse for long tasks on a rollout that does not touch tools.
- **A tool fault can now hold a candidate**, for as long as it lasts: an unapproved Backend, a lost admission binding, an unread key set, or a host that is too long (it is 15 characters longer than today's). This is an exception to design 30 A1.1, for the candidate only. The serving revision, and an Agent that did not opt in, are unaffected.
- **A case can still meet a missing route.** Converged says what the control plane reported, not that every proxy has the route. A route also goes when token keys rotate or approval is lost. No further case is claimed then, but the one in flight can fail, and that is final for the revision and suite, as for any gateway fault today (design 16).
- **Removing the binding** withdraws every route at once, before the gate, as today.
- **Opting out is not evaluated.** A candidate that drops the field goes back to the shared host, which has no route until promotion. Slice 1's sentence covers it.
- **No gate, a pinned rollback, or the gateway disabled.** Promotion does not wait for tools. With the gateway disabled there is no tool route at all.
- **Old CRD.** An API server that does not know the field drops it, and the Agent behaves as today.
- **Downgrade.** An older operator would drop the list from status and leave its routes forwarding with nothing to withdraw them. First remove the field, then wait until the revision without it is promoted and `status.revisionToolPolicies` is empty.

## 4. Alternatives

- **Ask the gateway whether the route is there before the first case.** Measured and rejected: with the caller check on, a route that forwards nothing answers 401, the same as a published one (P6). It would also break ADR-0036 item 3, which chose no probing.
- **One host, with a rule that reads the Pod's name in the caller token.** Measured (P5): each revision gets its own list with no new host or object. Rejected: it needs `callerAuth`, cannot give a candidate another Backend, and changes the serving Agent's live policy for every candidate.
- **A throwaway Deployment with another host for the evals.** What was evaluated would not be what serves.
- **Compare the allowlist with what the MCP server lists.** It finds a misspelt tool. It finds neither a needed tool that is missing nor a token that is never sent.
- **On for everyone.** It changes every tool Agent's Pod on upgrade, and nobody chose to let candidates use new tools.

## 5. Evidence

**Measured on the 1.8.1 proxy, without its controller** ([research](../research/eval-tool-policy-2026-12.md)): two hosts of one Agent on one MCP server keep their lists (P1), callers (P2) and allowances (P3) apart. All 514 serving calls ran while the candidate's route came and went (P4). **Not measured:** the controller with two routes for one Agent, and an agent calling a tool during an eval. **To measure in the build, before it merges:** how far a proxy lags behind a converged record, over 20 routes. If a case can lose that race, it comes back to the owner.

**Owed.** Each row is mutation-checked. S1 is slice 1; the rest are slice 2.

| # | Assertion | Falsifier |
|---|---|---|
| S1 | envtest: the sentence is there for each of the four reasons, and again after a further pass and an operator restart. It is absent with no binding, an incomplete one, the gateway disabled, or the opt-in | Write it only on the pass that promotes |
| T1 | e2e: a first gated revision whose case needs its tool passes, and the MCP server saw the call before promotion | Publish only the serving revision |
| T2 | e2e: a candidate whose allowlist lacks the tool its case needs reads `EvalFailed`; with the tool allowed, the same suite passes. The serving revision keeps its own tools throughout | Compile the candidate's route from the serving intent |
| T3 | e2e: with `callerAuth`, a candidate that never sends its token reads `EvalFailed`, and one that sends it passes | Leave the check off the candidate's route |
| T4 | e2e: across a promotion the promoted Pods' tool calls never fail, and the old Pods' get 404 afterwards | Withdraw and republish at promotion; leave the old route |
| T5 | envtest: after `EvalFailed`, an edit to the suite starts a new run on the same route. A route lost after `Passed` does not stop promotion | Withdraw on failure; put the new row above the failed ones |
| T6 | envtest: no case is claimed before the record converges, after a withdrawal, or on a restart in either state, and the reason names the cause | Drop the predicate from either controller |
| T7 | envtest: a superseded candidate, and the old revision after a promotion and after a pinned rollback, lose their routes. While one withdrawal is held back, no new candidate's route is published and `ToolPolicyApplied` is `False`, naming the revision | Never withdraw; wait only for the last candidate; report only the serving record |
| T8 | Only with design 35, envtest: a binding whose prefix is another binding's revision name, or `rev`, never shares a host with it | Put the revision straight in front of the shared host |
| T9 | envtest: removing the binding, deleting the Agent, moving the Gateway namespace, disabling the gateway and losing admission each withdraw every revision's route, and the shared one from before the opt-in. Admission does not recover while one is still forwarding | Read only `status.toolPolicy`, in each place |
| T10 | `hack/upgrade-test.sh`: a tool Agent without the field keeps its digest, Pods, host and objects | Put the absent field in the digest |

## 6. Questions for the owner

- **Q1: build slice 1 now?** *Recommended: yes, in v0.9.0.* It is one sentence and three pages of docs. Today a pass can hide that no tool was ever reachable.
- **Q2: build slice 2 at all?** *Recommended: accept the design, and build it when someone needs it.* No user has asked for it, and it costs running tasks their tools at every promotion (§3). If design 35 is to be built as well, build that first: both change the same records.
- **Q3: may an opted-in candidate use its new tools before it passes?** *Recommended: yes.* It is what the feature is, and the opt-in is per binding.

## 7. What it does NOT do

- It does not make evals safe to run against production tools. Point the binding at a test Backend and the evaluated binding is no longer the one that serves.
- It does not prove enforcement at every proxy, or stop an agent calling an MCP server directly (#296).
- Eval requests still reach the candidate directly and not through the gateway (design 16 Q1).
