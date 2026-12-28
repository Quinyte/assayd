# Design 35: several tool bindings per Agent

- **Status**: **The first slice was approved by the human on 2026-12-25 (ADR-0036 Amendment 6)**, and is **built** for v0.9.0. The first slice is the whole of this document as merged with that amendment. Rounds 1 and 2 ended in REVISE ([round 1](reviews/35-critique-r1.md), [round 2](reviews/35-critique-r2.md)), and round 2 was the last that ADR-0036 item 2 allows. On 2026-12-25 the owner allowed a third, on the answers to round 2 only. It ended in REVISE too ([round 3](reviews/35-critique-r3.md)). The same day the owner had its findings fixed here and allowed a fourth, on the whole page (ADR-0036 Amendment 6). It passed, with three minor findings answered here ([round 4](reviews/35-critique-r4.md)). The human's approvals, by design and part, are listed in `docs/designs/README.md`.
- **Phase**: P1 · **Size**: M · **Issue**: [#316](https://github.com/Quinyte/assayd/issues/316) (roadmap v0.8 row C1, moved to v0.9.0) · **Date**: 2026-12-25
- **Charter**: slow plane. The operator writes more of the objects it already writes, one set per binding. No Pods, primitives or stateful dependencies are added.

## 1. Problem

`spec.tools` holds at most one binding. An Agent that needs a search server and a ticket server cannot name both.

The owner chose the shape in the v0.8 roadmap (D2): **several bindings per Agent, not several servers inside one binding**, so that each server's grants stay separate. This page says how. It extends designs 30 (allowlist and rate limit) and 32 (caller check), and changes nothing for an Agent with one binding.

## 2. Decision

**Each binding gets its own host, and behind it its own route, policy and publication record.** The binding that has today's host keeps it. Every other binding names a `hostPrefix`, and is served at `<hostPrefix>.<agent>.<namespace>.tools.<suffix>`.

A host is what a route, a policy and a token audience are already tied to. With one host per binding, design 30's staging and design 32's check apply to each binding as they stand.

The alternatives:
- **One host with a path per binding.** Rejected. Once the route for `/tickets` is deleted, as a removed binding's is, the same call falls through to the `/` route and **another server answers it** (measured, M3).
- **Take the host from the binding's `name`.** Rejected. `name` is free text of any length today, and need not be a DNS label. Requiring one would tighten a field already in use, and something would still have to say which binding keeps today's host.
- **Give today's host to the first binding in the list.** Rejected. List order is not in the revision digest, so reordering the list would move hosts with no new revision and no gate.
- **Give every binding a new host as soon as there are two.** Rejected. Adding a second binding would move the first one's live host.

**Measured first**, on the released 1.8.1 proxy: [`multiple-tool-bindings-agw-1.8.1-2026-12.md`](../research/multiple-tool-bindings-agw-1.8.1-2026-12.md). That run had no agentgateway controller and no operator, so §5 owes every result again through the operator's own policies.

## 3. Interfaces

```yaml
tools:
- name: search                       # today's shape: served at ASSAYD_TOOL_HOST
  backendRef: {name: search-mcp}
  allowedTools: [search]
- name: tickets
  hostPrefix: tickets                # new: served at ASSAYD_TOOL_HOST_TICKETS
  backendRef: {name: tickets-mcp}
  allowedTools: [create_ticket]
  rateLimitPerMinute: 30
  callerAuth: ServiceAccountToken
```

**API:** `spec.tools[].hostPrefix`, optional, one DNS label (1 to 63 characters). It joins the digest and the recorded intent only when set, so an upgrade changes neither for an existing Agent. Two bindings may share a `name`, so the digest sorts by `name` and then by `hostPrefix`; sorting by `name` alone would let a reordered list make a new revision. The one-binding rule is replaced by these CRD rules. The first is a plain maximum with the API server's own message. The others say how to fix the spec:
- at most 8 bindings;
- at most one binding without a `hostPrefix`;
- no `hostPrefix` twice;
- with two or more bindings, or any `hostPrefix`, every binding has `backendRef` and `allowedTools` and none sets `requiresApproval`. A lone binding without a `hostPrefix` is accepted as today, complete or not.

**Environment.** The binding without a prefix keeps `ASSAYD_TOOL_HOST` and `ASSAYD_TOOL_TOKEN_FILE`. Each other one gets `ASSAYD_TOOL_HOST_<PREFIX>` and, with `callerAuth`, `ASSAYD_TOOL_TOKEN_FILE_<PREFIX>`: the prefix in upper case with `-` as `_`. Two prefixes cannot give one name, because a DNS label has neither upper case nor `_`. An Agent whose bindings all have prefixes gets no `ASSAYD_TOOL_HOST`.

**Gateway objects.** One `HTTPRoute` and one `AgentgatewayPolicy` per binding. The binding without a prefix keeps today's object name. A prefixed one is named `<agent, cut to 28>-<16 hex>-<10 hex>-tools`: the first 26 hex digits of the SHA-256 of `<namespace>/<agent>/<hostPrefix>`, split by a hyphen. That is at most 62 characters. Today's name is always 63 once an Agent's name has to be cut for it, so a cut name never equals a prefixed one. The new name fits the reserved name pattern, and the reserved host pattern covers the longer host, so the admission policy does not change. Today's 10 hex digits would be too few here: a prefix is free text, so someone could search for one that takes another Agent's object name. Labels do not change: a new one would fall outside the set the policy guards.

**Caller check.** `callerAuth` stays per binding. The Agent has one ServiceAccount, and **one token per opted-in binding, each made out to that binding's host**. The tokens share design 32's volume, the new ones at `bindings/<hostPrefix>`.

**Status.** `status.toolPolicy` keeps describing the binding without a prefix. A new list, `status.toolPolicies`, keyed by `hostPrefix`, holds the same fields for the others. As today, a route forwards only after its record was read back, so an Agent CRD too old to keep the list gives `ToolStatusNotKept` and no forwarding.

**Recorded intent.** Still one ConfigMap and one checksum per revision: today's exact bytes for a lone binding without a prefix, and otherwise a list sorted by `hostPrefix` under a new format name.

## 4. Behaviour

- **What is published.** A binding is identified by its `hostPrefix`, or by having none. It is published when the current spec **and** the serving revision's recorded intent both have it, with the serving revision's content. That is today's rule, applied to each binding. So a published binding that a newly serving revision lacks, for example after a rollback pin, **is withdrawn**, although the spec still has it.
- **Adding a binding** makes a new revision. Its host answers 404 until that revision is promoted, and `ToolPolicyApplied` is `False` until then: `ToolPolicyPending`, not in the serving revision yet. (If the serving revision recorded no tools at all, the reason stays today's `ToolPolicyUnverifiable`.) So a candidate's evals cannot use the new tool (design 30's accepted limit, [#317](https://github.com/Quinyte/assayd/issues/317)).
- **Removing a binding withdraws its route at once**, before the new revision is gated, as removing the only binding does today. The others stay. The revision that is still serving loses that tool, and does not get it back if the new revision fails its gate. To avoid that, promote an agent that no longer uses the tool first, and remove the binding after.
- **Changing a `hostPrefix`**, adding one to a binding or dropping one, is a removal and an addition: the tool is gone until the new revision is promoted. A prefix that no binding has any more is withdrawn at once. If another binding takes a prefix over in the same edit, as when two bindings exchange theirs, that host is not withdrawn: it keeps the serving revision's server and tools until promotion, whatever the binding there is now called.
- **A promotion withdraws and republishes every binding's route**, including the ones that did not change. Today's single route has the same short interruption.
- **Independence.** Each binding is checked, published and withdrawn by itself. One that fails, or returns an error, **does not end the pass for the others**: a pass that stopped there would leave another binding's old allowlist in place after a promotion. A pass has two steps, checking and withdrawing what the records name, then publishing. **An error in the first step for one binding skips the second for that binding only.** Today one flag skips it for the whole Agent (`toolRetry` in `agent_controller.go`), which is right for one binding and wrong for two. The failed binding is still retried. A Backend that loses its approval, or a policy that is overridden, stops that binding only. What is shared stops all of them: the Gateway, the admission authority, the caller-check keys for opted-in bindings, and the recorded intent.
- **Everything that reads the one record today must read all of them:** the early return that decides whether there is anything to withdraw, the retry that finishes a withdrawal when the gateway is off or no managed runtime remains, the check that every route is withdrawn before a new attestation, watches, retention of recorded intents, and the finalizer, which must withdraw every route even while one of them is held up or errors. Missing one can leave a route forwarding, or a withdrawal unfinished. What reads the one *binding* must read all of them too: the environment, the watches, and design 36's notice on `GatesPassed`, which then applies when any binding is complete.
- **Condition.** One `ToolPolicyApplied`, `True` only when every binding in the spec is applied, **with the serving revision's content, and no record of a removed one remains**, so a stalled withdrawal is not hidden by a healthy binding. Otherwise its reason is that of the first failing binding, the one without a prefix first and then by prefix, and its message gives each binding's state and the Backend that its host really reaches. That can differ from the spec until promotion, as it can today. Also as today, a pass that stops before the tool steps, for example on an `envFrom` source that does not exist, leaves the old condition in place. Its `observedGeneration` is then older than the Agent's `generation`, and `docs/reference/conditions.md` must say to compare the two. For a lone binding without a prefix, reason and message are today's. It still does not affect `Ready`.
- **Going back to v0.8.0.** That version knows one record. It leaves the prefixed routes forwarding, and never withdraws them. It also cannot read the new intent format, and would withdraw the remaining binding too. Before going back, remove every binding with a prefix, wait for `status.toolPolicies` to be empty, **and wait for the revision without them to be promoted**. `docs/install.md` must say so.

## 5. Evidence owed before this is called done

Each row runs through the operator's own objects and the real controller, in `test/e2e`, unless it says otherwise. T1 to T3 are roadmap row C1's own conditions.

| # | Assertion | Falsifier (a mutation that must fail the row) |
|---|---|---|
| T1 | One Agent, two bindings, two MCP servers, a different allowlist each. On each host only its own tool is listed, it runs **on that binding's own server**, and the other's tool is refused and reaches neither | Render both policies from one binding; point both routes at one Backend |
| T2 | Remove one binding: its host stops forwarding while the first revision still serves, and the other host still runs its own tool and refuses the other's. Then remove the other one instead. Pin back to a revision from before one was added, with the spec unchanged: that one's host stops forwarding. While a removed binding's withdrawal is held up, `ToolPolicyApplied` is `False` | Withdraw only the record without a prefix; withdraw all of them; judge the condition by the spec alone; after the pin, report the binding pending without withdrawing it |
| T3 | Upgrade from the published v0.8.0 (`hack/upgrade-test.sh`) with a live one-binding tool Agent: same revision, Pod UIDs, route and policy UIDs, recorded intent and status, and the tool still works. The script's check that CRDs only add must allow for the one replaced rule | Put the absent field in the digest; write the new intent format for a lone binding |
| T4 | Both bindings opted in: each host admits its own token and answers 401 to the other's, and neither server is sent a token. With **only the prefixed one** opted in, it still needs its token and the other host works without one | One audience for both; create the ServiceAccount only when the binding without a prefix opts in |
| T5 | The kubelet writes both tokens where the two variables say, readable by a non-root container. (The API server accepts two tokens at one path, so accepting the Pod proves nothing, M6) | Both at `token` |
| T6 | Use up one binding's rate limit: the other's is untouched | One route that carries both hosts (one policy on two routes would pass: the gateway counts per route) |
| T7 | envtest: reordering two bindings **with the same `name`** makes no new revision and writes nothing; adding a prefix does make one | Sort by `name` alone |
| T8 | envtest: with two published bindings, withdrawing one Backend's approval withdraws that route only, also when a held candidate names another Backend for that binding, so that only the record leads to the published one. Two bindings that exchange prefixes withdraw neither, and each host still reaches its old Backend until promotion. Losing the admission authority withdraws both, and no new attestation starts while **either** still has a backend | Index, or check for withdrawal, only `status.toolPolicy`; match the serving content by `name` |
| T9 | envtest: deleting the Agent, moving the Gateway namespace and disabling the gateway each remove both routes and policies, also when every binding has a prefix. On a delete, while either route's withdrawal is held up, and while either one's returns an error, the other still stops forwarding. The recorded intent of the published revision is kept while any record names it | Read only `status.toolPolicy` in the finalizer, the early return, the retry or the retention; stop the finalizer at the first route that waits; stop it at the first that errors |
| T10 | envtest: with a CRD that lacks `status.toolPolicies`, a binding with a prefix is never given a backend | Skip the read-back |
| T11 | envtest: every CRD rule of §3 refuses its case, and it is that rule that refuses, on Kubernetes 1.33 and the newest version tested, and a stored incomplete lone binding still accepts an unrelated edit | Drop each rule in turn |
| T12 | envtest: fail **each binding in turn**, once by a lost approval and once by an error in the step that checks the recorded publication. `ToolPolicyApplied` is `False` and names it, and the other's route still forwards. While it fails, promoting a revision that narrows the other's allowlist takes effect on that other host, and pinning back to a revision without the other withdraws it | Report only the first binding checked, or only the last; end the pass at the first one that fails or errors; skip publishing for every binding when one binding's check errors |
| T13 | envtest, with the chart's admission policy: a hand-written route that takes a prefixed binding's host, or its object name, is refused | An object name outside the reserved pattern |
| T14 | unit: a prefixed binding's object name carries 26 hex digits of its hash, has at most 62 characters for the longest Agent name, and fits the reserved pattern | Use today's 10-digit helper; cut the Agent's name to 29 |

## 6. Questions for the owner, answered on 2026-12-25

- **Q1: what after a second round that did not pass?** A third round, and then, when that one found a major problem, fix it for v0.9.0 and have a fourth. The fourth passed.
- **Q2: one host per binding, marked by `hostPrefix`?** **Yes**, as recommended. It is the only shape found where a missing route cannot reach another server, and where existing Agents do not change.
- **Q3: does removing a binding cut it off at once?** **Yes**, as recommended, and as today. The alternative is to wait for the new revision's promotion. That spares the serving revision, but a server someone wants cut off now would stay reachable until a gate passes.
- **Q4: at most 8 bindings?** **Yes**, as recommended. The number is a judgement, not a measurement. Each binding adds several live reads to every pass, and raising a maximum later breaks nobody.
- **Q5: accept it, and build it in v0.9.0?** **Yes** (ADR-0036 Amendment 6).

## 7. What it does NOT do (to be stated in the install, status and agent-contract text)

- **It does not let one binding reach several servers**, or merge tool lists. The agent opens one MCP connection per binding, so an agent written for one tool host needs a change to use a second.
- **It does not limit what an Agent can do to one server.** Two bindings may name the same Backend, or two Backends one server. The Agent then has both allowlists, each with its own rate limit.
- **An agent must send each token only to its own host.** With no check on the other host, the gateway passes the token on, and that server could use it on the first binding until it expires (measured, M4).
- **A candidate still talks to the serving revision's servers.** If a revision changes which server a host stands for, its calls during the gate reach the old one. Add a binding instead of repointing one.
- Without `callerAuth`, any Pod that reaches the gateway and knows a binding's host may use it, as today.
- **An Agent CRD from before this change** refuses a second binding. It drops an unknown `hostPrefix` from a lone one, which is then served at the Agent's own host. `kubectl apply` refuses the unknown field by default. Other clients may not.
- It does not change evals (#317), approvals, or direct egress ([#296](https://github.com/Quinyte/assayd/issues/296)).

## 8. Amendments

**A1 (2026-12-28, [#375](https://github.com/Quinyte/assayd/issues/375), design 39).** Three statements above change for a gated Agent:
- §4, "What is published" and "Adding a binding": a binding that the serving revision does not have is published with the **candidate's** content before its evals, where the serving revision's tools are known. Its evals use the new tool, and the host does not change at the promotion. Without a gate it still answers 404 until the promotion.
- §4, "Condition": `ToolPolicyApplied` is `True` when every binding is applied with the content of the revision whose host it is. For a candidate's host the message names that revision.
- §7, "A candidate still talks to the serving revision's servers", holds for hosts that the serving revision uses. Its advice, add a binding instead of repointing one, is now also how to have the change evaluated.
