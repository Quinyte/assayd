# ADR-0036: assayd is the gate and policy layer for A2A agents; new work takes a lightweight design track

- **Status**: accepted · 2026-12-05 · decided by the project owner on 2026-12-05 (handoff on #82) · **Amended 2026-12-07 (Amendment 1)**: the human excepted design 30 from item 2's two-round limit and approved its first slice, which is the whole of design 30 · **Amended 2026-12-24 (Amendment 2)**: the human approved the first slice of design 33, which is the whole of design 33 (evals over A2A's JSON-RPC binding), and put it in scope · **Amended 2026-12-24 (Amendment 3)**: the human approved the first slice of design 32, which is the whole of design 32 (checking which Agent calls a tool), and put it in scope; **Amended 2026-12-25 (Amendment 4)**: the human approved the first slice of design 37, which is the whole of design 37 (which Agents may call an Agent), and put it in scope, to be built in v0.10; **Amended 2026-12-25 (Amendment 5)**: the human approved the first slice of design 36, which is the whole of design 36 (say that evals do not use the candidate's own tool policy), and put it in scope; **Amended 2026-12-25 (Amendment 6)**: the human approved the first slice of design 35, which is the whole of design 35 (several tool bindings per Agent), put it in scope, and allowed it two critique rounds past item 2's limit; **Amended 2026-12-25 (Amendment 7)**: the human approved the first slice of design 34 on 2026-12-25, which is the whole of design 34 (reporting an auth policy that is no longer the one served), and put it in scope; **Amended 2026-12-26 (Amendment 8)**: the human approved the first slice of design 38, which is the whole of design 38 (checking a rollback before it is served), and put it in scope, to be built in v0.10; **Amended 2026-12-28 (Amendment 9)**: the human approved the first slice of design 39, which is the whole of design 39 (evaluating a revision under its own tool policy), and put it in scope, to be built first in the release after v0.10; **Amended 2026-12-28 (Amendment 10)**: the human decided that v0.11.0 does not wait for the first tool of an Agent that already serves without tools (#410); **Amended 2026-12-28 (Amendment 11)**: the human approved the amendment to design 39 that covers that first tool, and put it in scope · records the decision behind [`docs/roadmap/v0.6.md`](../roadmap/v0.6.md), milestone `v0.6.0` · supersedes ADR-0030's build steps (5) and (6) only.
- **Context**: ADR-0030 narrowed delivery to one end-to-end slice. On k3d, against agentgateway 1.5.0, the slice works end to end: an agent answers through the gateway on a route the operator emits, under API-key authentication and group authorization the operator compiles, and a gated revision takes traffic only on a passing `EvalSuite` verdict. The kind lane installs no gateway, so the gateway path is unverified there. It is hard to adopt: `docs/install.md` walks through a manual install, but there is no packaged quickstart and no example image, and the chart ships no Gateway (#80). Design 03's proposed second slice (PR #187, closed unmerged) recommended a per-revision tool allowlist, trusted only after a differential probe, and drafted fourteen questions for the owner to get there. Its grant for a retained revision was the intersection of that revision's allowlist with the current spec's allowlist for the same binding.
- **Decision**:
  1. **Positioning.** assayd is the gate and policy layer for A2A agents on Kubernetes. It evaluates a gated Agent's new candidate revision against the revision's own Service, and promotes it blue/green only on a passing verdict, holding a failed one with its reason. It compiles the Agent spec into gateway policy and reports the evidence it has of what the gateway enforces, and that evidence's limits. assayd keeps its own `Agent` CRD and gets no new runtime features. kagent is an interop target, not a dependency. The exceptions to the gate, and what each policy report rests on, are in the roadmap's §1.
  2. **Lightweight design track.** A task that needs a design gets a one-page design or ADR, with at most two critique rounds. If it still fails after two rounds, the scope is cut rather than mechanism added. The work is then built and proven by tests. The rules in `AGENTS.md` still bind, including mutation-checking every test, rule 7 and rule 8.
  3. **Designs 03 and 16 are frozen.** No new amendment is written to either design. New work in their areas gets its own one-page design under item 2. PR #187 is closed as superseded. Design 03's second slice will be rebuilt narrowly under #79: native agentgateway tool-allowlist and rate-limit objects for the serving revision only, reported from the gateway's own `Accepted` and `Attached` status, with no probing. That work stays blocked until the owner lifts `needs-human-decision` on #79.
  4. **Scope for v0.x.** Only designs 02 and 07, design 03 §1.1 and design 16 §1.1 are in scope. Every other design, and the rest of designs 03 and 16, is out of scope for v0.x. They remain research, not commitments. The work they owed is labelled `deferred`: #83, #87, #88, #89, #90, #95 and #96. That work is revisited after v0.6.
- **Consequences**:
  - v0.6.0 is the first usable release, and its definition of done is §2 of the roadmap. The roadmap owns the scope of each task, and this ADR wins over the roadmap where the two disagree.
  - ADR-0030's build order changes at its last two steps. Step (5), one real domain on a knowledge snapshot, is deferred (#83). Step (6), a second framework, becomes interop with kagent-managed agents (#84, roadmap WS-5). ADR-0030's Status line marks those two steps as superseded here, and its body is not edited.
  - Text that designs 02 and 07 owe the code (#99, #100) is still written in those designs. A design's own Status line is still the source of truth for its approval (ADR-0030 Amendment 1), and this ADR approves nothing.
  - Whether a native tool-policy object is in fact enforced at agentgateway 1.8.x is not assumed here. #197 checks it, and WS-2b reports only what the gateway's status says.

## Amendment 1 (2026-12-07, the human's exception to item 2 for design 30, and approval of its first slice)

**The exception.** Design 30 (native tool policy, #79) failed its second critique round, so item 2 required its scope to be cut: #79 deferred, #176 shipped alone. On 2026-12-07 the human decided instead that #79 stays in v0.6 and that design 30 may take further rounds ("fix the findings in #79 and #176; no release before the important fixes"). Design 30 then took eleven rounds in all (`docs/designs/reviews/30-critique-r1.md` to `r7.md`, the last holding rounds 7 to 11), and its pre-code gate was measured on agentgateway 1.8.1 (#267, `docs/research/tool-policy-gate-agw-1.8.1-2026-12.md`). The exception covers design 30 only; item 2 is unchanged for every other design.

**The human's decisions on design 30, all on 2026-12-07:**
- the structural limit that a candidate's evals cannot exercise the tool policy it will inherit is accepted;
- its open questions Q1 to Q4 are answered as recommended (design 30, "Owner decisions");
- **its first slice, which is the whole of design 30 as merged with this amendment, is approved for implementation.**

**What it does not change.** Designs 03 and 16 stay frozen (item 3). Item 4's scope gains design 30 for v0.x. Design 30 being longer than one page is recorded here, not excused for other designs.

## Amendment 2 (2026-12-24, the human's approval of design 33: evals over A2A's JSON-RPC binding)

**Context.** Item 1 positions assayd as the gate for A2A agents. The gate speaks one of A2A's three standard bindings, `HTTP+JSON`. An agent wrapped by Google ADK declares only `JSONRPC`, so it is held however good its answers are ([research](../research/a2a-jsonrpc-frameworks-2026-12.md)).

**The human's decision, on 2026-12-24.**
- **The first slice of design 33, which is the whole of design 33 as merged with this amendment, is approved for implementation**, with its two questions decided as recommended (design 33 §6).
- Item 4's scope for v0.x gains design 33: a candidate whose card declares no `HTTP+JSON` 1.0 interface is evaluated on its first `JSONRPC` 1.0 interface.
- Design 33 governs JSON-RPC runs where design 16 §1.1 steps 2, 5 and 6 name `HTTP+JSON` as the only binding. Design 16 is not edited, and designs 03 and 16 stay frozen (item 3).
- gRPC, A2A 0.3, tenants and polling for an unfinished task stay out of scope.

**Consequences.** A Google ADK agent can pass the gate when it is served with `a2a-sdk` 1.x and its card carries the Agent's name. This does not reach every framework that offers JSON-RPC: design 33 §1 lists which stay held, and why. A candidate held today only for its binding is sent its suite when the operator is upgraded, and a failure then is final for that revision and suite.

## Amendment 3 (2026-12-24, the human's approval of design 32: check which Agent is calling a tool)

**Context.** Design 30 limits which tools a tool route allows and leaves open who may call it (design 30 Q1, #81). ADR-0010 names SPIFFE/SPIRE as the workload identity authority, and nothing in assayd installs it.

**The human's decision, on 2026-12-24.**
- **The first slice of design 32, which is the whole of design 32 as merged with this amendment, is approved for implementation**, with its three questions decided as recommended (design 32 §6): Kubernetes service account tokens, opt-in per tool binding, one hour each.
- Item 4's scope for v0.x gains design 32.
- Service account tokens are accepted for tool calls until SPIRE is built. ADR-0010 is not reversed, and the ADR that records the interim method lands with the code.

**What it does not change.** An Agent that does not opt in keeps today's behaviour. Direct egress (#296) and Agent-to-Agent identity stay out of scope.

## Amendment 4 (2026-12-25, the human's approval of design 37: which Agents may call an Agent)

**Context.** An Agent that calls another Agent needs an API key, and the gateway cannot tell which Agent is calling (#342). Amendment 3 accepted service account tokens for tool calls and left Agent-to-Agent identity out of scope.

**The human's decision, on 2026-12-25.**
- **The first slice of design 37, which is the whole of design 37 as merged with this amendment, is approved for implementation in v0.10**, with its six questions decided as recommended (design 37 §6): service account tokens, a second address for agent callers, a caller list that follows the current spec without a new revision, callers from the same namespace only, a called agent that is not told who called, and v0.10 as the release to build it in.
- Item 4's scope for v0.x gains design 37. This replaces Amendment 3's sentence that Agent-to-Agent identity stays out of scope.
- Service account tokens are accepted for calls between Agents, as for tool calls, until SPIRE is built. ADR-0010 is not reversed.
- The caller list is the one field under `expose` that is not part of the gated revision, which design 02 A25 otherwise makes the whole of `expose`. Design 02 is amended with the code.

**What it does not change.** The API-key route and its policy stay as they are. The edits that answered design 37's second critique round had no independent review. What was measured is the gateway's proxy alone, so every row of design 37 §5 is still owed. Direct egress (#296) stays out of scope.

## Amendment 5 (2026-12-25, the human's approval of design 36: say that evals do not use the candidate's own tool policy)

**Context.** Amendment 1 accepted that a candidate's evals cannot exercise the tool policy it will inherit. Measuring it for #317 showed two things that text leaves out: the verdict does not mention it, and an Agent's first revision is evaluated with no tools at all.

**The human's decision, on 2026-12-25.**
- **The first slice of design 36, which is the whole of design 36 as merged with this amendment, is approved for implementation in v0.9.0.** The opt-in tool host per revision that its §4 describes was cut after the second critique round, and is not approved.
- Item 4's scope for v0.x gains design 36.

**What it does not change.** The limit accepted in Amendment 1 stays. No verdict, promotion, route or policy changes. Designs 03, 16 and 30 are not edited. No reviewer read design 36 after its second round's cut.

## Amendment 6 (2026-12-25, the human's approval of design 35: several tool bindings per Agent)

**Context.** Design 30's first slice allows one tool binding per Agent. Design 35 (#316) allows several, each at its own host. It ended its second critique round in REVISE, so item 2 required its scope to be cut.

**The human's decisions, on 2026-12-25.**
- Design 35 may have a third round, on the answers to round 2 only. That round found a major problem.
- Its findings are fixed for v0.9.0 instead of cutting the scope, and the fixed design has a fourth round. That round passed (`docs/designs/reviews/35-critique-r4.md`).
- **The first slice of design 35, which is the whole of design 35 as merged with this amendment, is approved for implementation in v0.9.0**, with its questions decided as recommended (design 35 §6).
- Item 4's scope for v0.x gains design 35.

**What it does not change.** The extra rounds are an exception for design 35 only. Item 2 stands for every other design. An Agent with one binding keeps its host, objects, status and revision. Designs 03, 16, 30 and 32 are not edited. What was measured is the gateway's proxy alone, so every row of design 35 §5 is still owed.

## Amendment 7 (2026-12-25, the human's approval of design 34: report an auth policy that is no longer the one served)

**Context.** An Agent served with API keys relies on one `AgentgatewayPolicy`. Design 03 A82 recorded that the operator leaves some changes to it alone and reports them nowhere (#93). Design 34 was accepted on 2026-12-25 with building it left open. The same work found that the `ForeignTrafficPolicy` message gives advice that is unsafe after an upgrade that changes the rendered policy (#365).

**The human's decision, on 2026-12-25.**
- **The first slice of design 34, which is the whole of design 34 as merged with this amendment, is approved for implementation** in v0.9.0, with #365 fixed in the same pull request.
- Item 4's scope for v0.x gains design 34.

**What it does not change.** The operator still only reports: it does not withdraw the route, delete the object or take it back. Taking it back stays undecided (design 34 Q2). Design 03 stays frozen (item 3).

## Amendment 8 (2026-12-26, the human's approval of design 38: check a rollback before it is served)

**Context.** ADR-0031 Amendment 1 asks that a rollback be checked for its recorded gate evidence and against the current security constraints. Neither check was built (#178), because it was thought to need a `status.revisions[]` record. A refused pin also left an old reason in `Ready` (#161).

**The human's decision, on 2026-12-26.**
- **The first slice of design 38, which is the whole of design 38 as merged with this amendment, is approved for implementation in v0.10**, after design 37's code, with its five questions decided as recommended (design 38 §6): a gated Agent refuses a revision with no recorded pass; a pass against another suite counts; a changed Secret blocks a rollback on every Agent; nothing else that comes back with the revision is checked for now; and a refused pin still finishes the pass for the revision that serves.
- Item 4's scope for v0.x gains design 38.
- Design 38 governs where design 16's Q5 (a) says which pins are admitted, and where its A22.17 (a) leaves a refused pin's early return as built. It also replaces A25.5's rule on which gate checks read `status.eval.passed[]`: a pin now reads it. Design 16 is not edited.
- The changed-Secret check reverses design 02 §3.3, which accepted that a rollback can bring back a rotated credential. Design 02 and ADR-0031 are amended with the code.

**What it does not change.** A pin that already serves is not judged by the new rules. A rollback can still bring back a wider tool list, a tool route with no caller check, or an unsigned image. The edits that answered design 38's second critique round had no independent review, and every row of its §3 is still owed. Designs 03 and 16 stay frozen (item 3).

## Amendment 9 (2026-12-28, the human's approval of design 39: evaluate a revision under its own tool policy)

**Context.** Amendment 5 approved a sentence that says evals do not use the candidate's own tool policy, and left the gap itself to a later attempt (#375). Design 39 closes part of it with no new field: a tool host that the serving revision does not use carries the gated candidate's policy.

**The human's decision, on 2026-12-28.**
- **The first slice of design 39, which is the whole of design 39 as merged with this amendment, is approved for implementation first in the release after v0.10**, with its five questions decided as recommended (design 39 §7). A candidate whose own tools cannot come up waits instead of being evaluated without them. #375 closes once this is built, and a tool host per revision is left until someone asks for it.
- The build also covers the first tool of an Agent that already serves without tools. That part is not designed yet: it needs an amendment to design 39 with its own review first.
- Item 4's scope for v0.x gains design 39.
- Designs 30, 35 and 36 are amended with the code, where design 39 says so.

**What it does not change.** Nothing is built in v0.10. A changed tool list on a host that the serving revision uses is still evaluated under the serving revision's policy, which narrows and does not end the limit accepted in Amendment 1. Both critique rounds of design 39 ended in REVISE, the edits that answered the second had no independent review, and every row of its §5 table is still owed. Designs 03 and 16 stay frozen (item 3).

## Amendment 10 (2026-12-28, the human's decision that v0.11.0 does not wait for the first tool of an Agent that already serves without tools)

**The human's decision, on 2026-12-28, with the [v0.11.0 plan](../roadmap/v0.11.md).** This replaces Amendment 9's sentence that the build also covers the first tool of an Agent that already serves without tools. That part (#410) is still planned for v0.11.0, after an amendment to design 39 with its own review and the human's acceptance. The release does not wait for it: if that amendment fails its two critique rounds, or is not accepted when the rest is ready, it moves to the next release.

**What it does not change.** The rest of design 39 stays approved and is built first, and #375 closes once that is built. Designs 03 and 16 stay frozen (item 3).

## Amendment 11 (2026-12-28, the human's approval of design 39's amendment A1: the first tool of an Agent that already serves without tools)

**Context.** Amendment 9 approved design 39 and left out the first tool of an Agent that already serves without tools, because the operator cannot tell a revision without tools from one whose record was lost. Amendment 10 kept that part (#410) planned, after an amendment to design 39 with its own review. A1 is that amendment. Its first review also found a gap in the approved rule: while the A2A route lags behind a promotion, a new candidate's tool list can reach a host that the active revision uses.

**The human's decision, on 2026-12-28.**
- **Amendment A1 of design 39 (its §9) is approved for implementation**, with its two questions decided as recommended. A revision without tools is recorded as having none, and a missing record stays unreadable. A host counts as unused only if the active revision does not use it either. The cases that stay uncovered are documented, with a way out, and work as they do today.
- The second of those rules is built with the first slice (#375), because it closes a gap in it. The first is built after that (#410).
- Item 4's scope for v0.x gains A1.

**What it does not change.** Nothing is built by this approval. v0.11.0 still does not wait for #410 (Amendment 10). Both critique rounds of A1 ended in REVISE, the edits that answered the second had no independent review, no gateway or tool call was part of its measurements, and every row of its table is still owed. Designs 03 and 16 stay frozen (item 3).
