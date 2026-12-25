# Design 36: evals that use the candidate's own tool policy

- **Status**: **not approved — proposed.** Nothing here is built. The human's approvals, by design and part, are listed in `docs/designs/README.md`.
- **Phase**: P1 · **Size**: S (slice 1), M (slice 2) · **Date**: 2026-12-25 · **Issue**: [#317](https://github.com/Quinyte/assayd/issues/317)
- **Track**: ADR-0036 item 2. Roadmap v0.8 D2 authorized this page and not the build. It would lift the limit accepted in ADR-0036 Amendment 1, which design 30 and design 32 §4 both state.
- **Stands on**: one tool binding per Agent, as built. Design 35 (#316, proposed, not approved) would allow several. §2 says what this page adds if it is approved, and nothing here needs it.
- **Charter**: slow plane only. No pod, primitive or dependency is added.

## 1. Problem

An Agent's tool binding has one host, and its route follows the serving revision. So a candidate's evals never meet the tool policy the candidate will get. Measured on main, with the operator's controllers against a real API server ([research](../research/eval-tool-policy-2026-12.md), T1):

| Candidate | Tools during its evals | What the owner sees |
|---|---|---|
| The Agent's **first** revision | **None.** No route exists until the gate passes | `GatesPassed=True`, with no word about tools |
| A later revision with other tools | The old revision's allowlist and Backend | The same |

- **A wrong allowlist passes.** So does an agent that never sends its caller token (design 32). Both lose their tools at promotion.
- **A right one can fail.** A suite whose cases need a tool the serving revision lacks cannot pass. For a first revision that is every tool, so it is never published. This is worse than the limit's own wording, which speaks of the policy a candidate "will inherit". The way round it is to publish once without a gate and add the gate afterwards.

## 2. Decision

Two slices, each approvable alone.

**Slice 1: say so.** No API change.
- `GatesPassed` messages on an Agent with a tool binding add: `the suite ran before this revision's own tool policy took effect`. Where the tool had no route during the run (a first revision, or one that adds the binding), they say that instead.
- `docs/agent-contract.md`, `docs/status.md` and `docs/install.md` gain the first-revision case and the way round it.

**Slice 2: a tool host per revision, opt-in.** `spec.tools[].hostScope: Revision`, optional. Absent means today's behaviour and is left out of the revision digest and the recorded intent, so an upgrade changes neither. Setting it makes a new revision, and from then on:

- **Each revision has its own host**: `<rev>.rev.<agent>.<namespace>.tools.<suffix>`, where `<rev>` is the revision's 10-character name. The Pod gets it in `ASSAYD_TOOL_HOST`, and it never changes for that revision.
- **Each has its own route and policy**, compiled as today from that revision's recorded intent. They are named `<agent, cut to 29>-<16 hex>-<10 hex>-tools`, from the hash of `<namespace>/<agent>/rev/<revision digest>`. Today's 10 hex digits would be too few: a spec is free text, so someone could search for one that takes another Agent's object name. Admission already reserves the name pattern, and any host that ends in `.tools.<suffix>`.
- **At most two revisions have a route: the serving one and the candidate**, and only while the current spec still has the binding. The candidate's is withdrawn when it fails, or when the spec moves on. A new candidate's waits until that withdrawal is confirmed.
- **Each route has its own record**, in a new list `status.revisionToolPolicies` keyed by revision digest, with the fields of `status.toolPolicy`. That one keeps describing the shared host. Everything that reads the one record today must read these too: withdrawal and its retry, the attestation check, watches, retention of recorded intents, a Gateway namespace move, and the finalizer.
- **No case is sent until the candidate's tools are there.** Both controllers share one more send predicate: every opted-in binding of the candidate has converged by the rules that make `ToolPolicyApplied` True, and one plain `GET` to its host gets neither 404 nor 500 (§3). Until then `GatesPassed=False/EvalAwaitingTools`, with the cause.
- **Promotion changes nothing for tools.** The Pod that was evaluated keeps its host, policy, allowance and token audience. The old revision's route is withdrawn after the switch.

**If design 35 is approved**, each binding opts in on its own, and the list is keyed by `hostPrefix` too. A prefixed binding's host is `<hostPrefix>.<rev>.rev.<agent>.<namespace>.tools.<suffix>`, in its own variable, and `<hostPrefix>` joins the hash. No host can equal one of design 35's, whatever the prefix, because each form has a different number of labels. Nothing waits for a binding that did not opt in. **If it is cut**, delete this paragraph and row T8; the rest stands.

## 3. Behaviour and failure modes

- **What the gate then proves.** The allowlist, the Backend by name, the rate limit and the caller check that ran during the evals are the ones that serve. A later edit to the Backend object is not covered.
- **The candidate reaches its new tools before it passes.** Tool calls in evals are already real (design 16 §1.1). This makes them the *new* tools: a candidate given `refund` can issue refunds while it is on trial. Whoever sets the field already has that power by promoting the same spec. What changes is that an untested agent uses it. Without `callerAuth`, any Pod that knows the host can too, as today.
- **A tool fault can now hold a candidate.** An unapproved Backend, a lost admission binding or an unread key set stops an opted-in candidate from being evaluated. This is an exception to design 30 A1.1, for the candidate only. The serving revision, and an Agent that did not opt in, are unaffected.
- **A route can vanish during a case**, when token keys rotate or approval is lost. No further case is claimed, but the one in flight can fail, and that is final for the revision and suite, as for any gateway fault today (design 16).
- **Why the `GET`.** A converged status says what the control plane reported, not that a proxy has the route, and a case sent too early fails for good. The answer comes from one proxy, so with several replicas the race is narrower, not closed. It does not show that the policy is enforced. ADR-0036 item 3 chose no probing for tool policy, so this needs the owner's word (Q4).
- **Removing a binding** still withdraws it at once from the serving revision, before the gate, as today.
- **Opting out is not evaluated.** A candidate that drops the field goes back to the shared host, which has no route until promotion, so its evals find no tools there. Slice 1's message covers it.
- **No gate, or a pinned rollback.** Nothing is evaluated and promotion does not wait. The revision's route is published as today, after the switch for a rollback.
- **Draining.** Pods of the old revision lose their tools when its route goes. Today they lose their policy at the same point.
- **Old CRD.** An API server without the field drops it, and the Agent behaves as today. `ToolPolicyApplied`'s message names the host, so the difference shows. If `status` cannot keep the new list, nothing is published (`ToolStatusNotKept`) and the candidate is held.
- **Downgrade.** An older operator ignores the field, mints another revision and does not know the per-revision objects. Remove the field first.

## 4. Alternatives

- **One host, with a rule that reads the Pod's name in the caller token.** Measured: it gives each revision its own list with no new host or object. Rejected: it needs `callerAuth`, cannot give a candidate another Backend, and changes the serving Agent's live policy for every candidate. Kubernetes also cuts long Pod names, so past 46 characters of Agent name the revision is no longer whole in them.
- **A throwaway Deployment with another host for the evals.** What was evaluated would not be what serves.
- **Compare the allowlist with what the MCP server lists.** Cheap, and it finds a misspelt tool. It does not run the agent, so it finds neither a needed tool that is missing nor a token that is never sent.
- **On for everyone.** It changes every tool Agent's Pod on upgrade, and lets candidates use new tools without anyone choosing that.
- **Slice 1 alone.** It leaves the limit and stops hiding it.

## 5. Evidence

**Measured on the 1.8.1 proxy, without its controller** ([research](../research/eval-tool-policy-2026-12.md)): two hosts of one Agent on one MCP server keep their lists (P1), callers (P2) and allowances (P3) apart. All 514 serving calls ran while the candidate's route came and went (P4). The `GET` tells a missing route from a published one (P6). **Not measured:** the controller with two routes for one Agent, how far a proxy lags behind a converged status, and an agent calling a tool during an eval.

**Owed.** Each row is mutation-checked.

| # | Assertion | Falsifier |
|---|---|---|
| S1 | Slice 1, envtest: each message for a first and a later revision, and none on an Agent with no tools | Drop the first-revision branch |
| T1 | e2e: a first gated revision whose case needs its tool passes, and the MCP server saw the call before promotion | Publish only the serving revision |
| T2 | e2e: a candidate whose allowlist lacks the tool its case needs is held, while the serving revision answers with its own tools | Compile the candidate's route from the serving intent |
| T3 | e2e: with `callerAuth`, a candidate that never sends its token is held | Leave the check off the candidate's route |
| T4 | e2e: across a promotion the promoted Pods' tool calls never fail | Withdraw and republish at promotion |
| T5 | e2e: the time from converged status to the first answer that is not 404 is recorded over 20 routes | Skip the `GET`; cases then race it |
| T6 | envtest: no case is claimed before convergence, after a withdrawal, or on a proxy that answers 404; the reason names the cause | Drop the predicate from either controller |
| T7 | envtest: a failed and a superseded candidate lose their route, and a third route is never published | Skip the wait for withdrawal |
| T8 | Only with design 35, envtest: a binding whose prefix is another binding's revision name, or `rev`, never shares a host with it | Put the revision straight in front of the shared host |
| T9 | envtest: deleting the Agent, moving the Gateway namespace and disabling the gateway each remove both revisions' routes and policies, and the shared one left from before the opt-in | Read only `status.toolPolicy` |
| T10 | `hack/upgrade-test.sh`: a tool Agent without the field keeps its digest, Pods, host and objects | Put the absent field in the digest |

## 6. Questions for the owner

- **Q1: build slice 2 at all?** *Recommended: accept the design, and build it when someone needs it.* No user has asked for it. If design 35 is to be built as well, build that first: both change the same records.
- **Q2: build slice 1 now?** *Recommended: yes, in v0.9.0.* Today a pass can hide that no tool was ever reachable.
- **Q3: may an opted-in candidate use its new tools before it passes?** *Recommended: yes.* It is what the feature is, and the opt-in is per binding.
- **Q4: one presence request per candidate, although item 3 of ADR-0036 chose no probing?** *Recommended: yes.* It checks that a route exists, and claims nothing about enforcement.

## 7. What it does NOT do

- It does not make evals safe to run against production tools. Point the binding at a test Backend and the evaluated binding is no longer the one that serves.
- It does not prove enforcement at every proxy, or stop an agent calling an MCP server directly (#296).
- Eval requests still reach the candidate directly and not through the gateway (design 16 Q1).
- It does not re-evaluate a serving revision when its Backend changes.
