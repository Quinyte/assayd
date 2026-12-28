# Design 36: say that evals do not use the candidate's own tool policy

- **Status**: **The first slice was approved by the human on 2026-12-25 (ADR-0036 Amendment 5)**, to be built in v0.9.0. The first slice is the whole of this document as merged with that amendment. §2 is built, with S1 to S6 in `test/envtest/evaltoolnotice_test.go`. A1 (2026-12-25) changes §2 after the review of that code, and is decided, not approved. Two critique rounds ([round 1](reviews/36-critique-r1.md), [round 2](reviews/36-critique-r2.md)). Round 2 passed §2. It did not pass an opt-in tool host per revision, so that part was cut (ADR-0036 item 2) and §4 keeps what a later attempt needs. The human's approvals, by design and part, are listed in `docs/designs/README.md`.
- **Phase**: P1 · **Size**: S · **Date**: 2026-12-25 · **Issue**: [#317](https://github.com/Quinyte/assayd/issues/317)
- **Track**: ADR-0036 item 2. Roadmap v0.8 D2 authorized this page and not a build. ADR-0036 Amendment 5 approves it and puts it in scope. The limit accepted in Amendment 1 stays.
- **Stands on**: at most one tool binding per Agent, as built.
- **Charter**: slow plane only. No pod, primitive, dependency or API field is added.

## 1. Problem

An Agent's tool binding has one host, and its route follows the serving revision. So a candidate's evals never meet the tool policy the candidate will get. Measured on main, with the operator's controllers against a real API server ([research](../research/eval-tool-policy-2026-12.md), T1):

| Candidate | Tools during its evals | What the owner sees |
|---|---|---|
| The Agent's **first** revision | **None.** No route exists until the gate passes | During the run, `ToolPolicyApplied=False`, waiting for a serving route. Then `GatesPassed=True`, with no word about tools |
| A later revision with other tools | The old revision's allowlist and Backend | `GatesPassed=True`, with no word about tools |

- **A wrong allowlist can pass.** So can an agent that never sends its caller token (design 32). Both lose their tools at promotion.
- **A right one can fail.** A case that needs a tool the serving revision lacks fails. For a first revision that is every tool, so a suite that requires such a case never lets it be published. The verdict does not say why.

The owner accepted the limit. Its wording speaks of the policy a candidate "will inherit", and says nothing about a first revision having no tools.

## 2. Decision

Say it where the verdict is read. This applies where the gateway is enabled and the Agent's binding is complete: `backendRef`, `allowedTools` and no `requiresApproval`.

- **`GatesPassed` ends with one fixed sentence** for the reasons `EvalRunning`, `EvalFailed`, `EvalPairAlreadyFailed` and `EvalPassed`, the last from either of its two sources: `evals do not use a revision's own tool policy; through the tool route they reach at most the tools of the revision serving at the time, and none if none was`.
- **While no revision is active, the first three add the way out**: `no revision is serving, so this one has no tool route during its evals; if its suite needs a tool, publish it once without the gate, which serves it unevaluated, then add the gate` (A1). The docs say so too.
- **Only `GatesPassed` carries them.** `Ready` reuses the gate's message today and keeps its present text.
- **Where `status.activeRevision` is empty and the serving route exists, neither is there** (A1): the status was lost or not yet written, and an earlier revision may still serve. Where the A2A route's auth does not compile, the second sentence alone is left out.
- **Both come from the spec, the gateway setting, `status.activeRevision` and that route alone**, so they hold on every later pass and after a restart. Neither says what one past run reached, because nothing records that.
- **Docs.** `docs/agent-contract.md` says that evals run under the serving revision's policy, which is wrong for a first revision, and is corrected. `docs/reference/conditions.md`, `docs/status.md` and `docs/install.md` gain the first-revision case and the way out.

**Failure modes.** Text only: no verdict, promotion, route or policy changes, and nothing new can hold a rollout. On upgrade the message changes once on each Agent it applies to.

## 3. Evidence owed

| # | Assertion. S1 to S3 are mutation-checked | Falsifier |
|---|---|---|
| S1 | envtest: the fixed sentence is on each of the four reasons, on `EvalPassed` from the recorded pair and from `passed[]`, and again after a further pass and a restart | Write it only on the pass that promotes; leave out one source |
| S2 | envtest: the second is there with no active revision, and not with one | Always add it; leave out the check |
| S3 | envtest: neither is there with no binding, an incomplete one, or the gateway disabled, and `Ready` never carries them | Drop each condition in turn |
| S4 | envtest: a first revision published without a gate gets its tool route, and the gate added afterwards holds the next revision. Also from a first revision that failed its gate (A1) | A control: today's code should pass it |
| S5 | envtest: neither is there after a status is lost while a revision is published (A1). Nor where the route cannot be read. Mutation-checked | Drop the route check |
| S6 | envtest: with `auth: oauth`, which does not compile, only the first sentence is there (A1). Mutation-checked | Drop the compile check |

Round 2's reviewer built a throwaway version of the two sentences. They were true in each state it reached.

## 4. Cut: a tool host per revision

The real fix is for a candidate to be evaluated under its own policy. The gateway can do it. On the 1.8.1 proxy, without its controller, two hosts of one Agent on one MCP server keep their allowlists, callers and allowances apart, and all 514 serving calls ran while the candidate's route came and went (P1 to P4).

The model was an opt-in field, `spec.tools[].hostScope: Revision`, that gives each revision its own host, route and policy. No review faulted it. The rollout around it failed round 2, and a later attempt must first answer these:

- **Which revisions keep a route.** "Serving" means both `status.activeRevision` and the revision the live A2A route names. They differ during a promotion, and either one alone cuts tools off from Pods that need them.
- **What the eval controller may trust.** The operator strips a route before it writes status, so a "tools are ready" record goes stale and cases are sent to a dead route. Each of those failures is final.
- **Opting out.** The next revision is evaluated with no tools at all, so it can be stuck, and so can a downgrade that waits for it.

It also has a cost: a task still running on the old revision loses its tools at every promotion. Asking the gateway first whether a route is there does not help, because with the caller check on, a route that forwards nothing answers 401, the same as a published one (P6).

## 5. Alternatives

- **One host, with a rule that reads the Pod's name in the caller token.** Measured (P5). It needs `callerAuth`, cannot give a candidate another Backend, and changes the serving Agent's live policy for every candidate.
- **A throwaway Deployment with another host for the evals.** What was evaluated would not be what serves.
- **Compare the allowlist with what the MCP server lists.** It finds a misspelt tool. It finds neither a needed tool that is missing nor a token that is never sent.
- **Say it only in the docs.** The owner of a held first revision reads the condition, not the docs.

## 6. Questions for the owner, answered on 2026-12-25

- **Q1: approve §2, and build it in v0.9.0?** **Yes**, as recommended. Two sentences and four pages of docs. Today a pass can hide that no tool was ever reachable, and a first revision can be held by a verdict that does not say why.
- **Q2: take §4 up again?** Not decided. *Recommended: not until someone needs it.* No user has asked for it. It would be a new design under its own issue.

## 7. What it does NOT do

- It does not test a candidate's tool policy. A wrong allowlist can still pass, now with a notice.
- It does not say what tools one past run could reach.
- It does not stop an agent calling an MCP server directly (#296).

## Amendments

### A1 (2026-12-25): a lost status, and a way out that costs or fails

Two reviews of §2's code found three faults in §2 as approved. The third fix has not been reviewed.

- **The second sentence was false after a lost status.** It was decided from an empty `status.activeRevision` alone. Reproduced in envtest: with the status cleared, as a backup restore can do, the earlier revision's A2A route and tool route were still published while the message said that no revision was serving. Its advice would have replaced that revision with an unevaluated one. The serving route is first written after a promotion, so where one exists beside an empty `status.activeRevision`, or cannot be read, neither sentence is there. A leftover route that serves nothing hides them too: silence is the safe side.
- **The way out did not say that it skips the evaluation.** The sentence is also shown to the owner of a revision that failed. It now says `which serves it unevaluated`.
- **The way out was offered where it cannot work.** With `expose.a2a.auth: oauth`, which this build does not compile, removing the gate activates the revision and publishes no A2A route, so no tool route either. Reproduced in envtest. The second sentence is left out where the A2A route's own inputs do not compile.

### A2 (2026-12-28): replaced where design 39 applies

[Design 39](39-evals-under-own-tool-policy.md) ([#375](https://github.com/Quinyte/assayd/issues/375)) evaluates a candidate under its own policy on every host that the serving revision does not use. §2's first sentence stays where the serving revision's tools are not known. Elsewhere `GatesPassed` states the limit that is left. The second sentence, the way out for a first revision, is gone: that revision has its own tools during its evals. A1's silence after a lost status stays. S1 to S6 are changed to match in `test/envtest/evaltoolnotice_test.go`. §4 stays cut.
