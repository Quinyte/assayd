# Evaluating a revision under its own tool policy: does the rollout hold up?

Design 36's first attempt at a tool host per revision was cut because of the rollout around it, not the gateway. These probes ask whether design 39's rule works in the operator's own loop, and whether a host per revision would ([#375](https://github.com/Quinyte/assayd/issues/375)).

- **Date:** 2026-12-28
- **assayd:** main at `4864c41`, with throwaway changes to `internal/controller`. They are not in the repository.
- **Raw output:** [`evals-under-own-tool-policy-2026-12.log`](evals-under-own-tool-policy-2026-12.log)

**Scope.** The operator's two controllers ran against a real API server (envtest, Kubernetes 1.36). There was no kubelet and no gateway: the test wrote the Deployment, route and policy statuses, and a stub answered the eval's message. So nothing here shows a tool call, and "evaluated" means that the case was sent while the hosts were as shown. What the 1.8.1 proxy does with two hosts of one Agent is in [the earlier note](eval-tool-policy-2026-12.md), P1 to P6.

## S: the proposed rule

A host that the serving revision does not use carries the gated candidate's policy, and no case is sent until the live route and policy are in force.

| Run | What happened |
|---|---|
| **First revision**, `auth: none` | Held at 0 cases while the route was not forwarding. Evaluated with its own list. The route stayed at generation 2 through the promotion |
| The same, API key | Generation 2 from the evals until the A2A address was open, and after |
| The same, `oauth`, which does not compile | Generation 2 through the promotion, with no A2A route. A second revision's new host came up and was kept too. The first host, which both revisions had, lost its backend at that second promotion |
| **A later revision adds host `v2`** | The serving host kept its list and generation. The case waited for `v2`. `v2` stayed at generation 2 through the promotion |
| The next revision drops the first binding | That host went at once. `v2` kept serving during the evals, and was withdrawn and published again at the promotion, as every used host is today |
| The revision that adds `v2` fails | It kept `v2`. The next revision, without the binding, had it withdrawn |
| A changed list on a used host | Evaluated under the serving list, as today |
| Status lost beside a live A2A route, list changed | The old list stayed until the promotion. The candidate was evaluated, not held |
| Policy widened, then deleted, before the next Agent pass | 0 cases in both. One case after the operator repaired it |
| Gate removed from a failed first revision | The host lost its backend for the pass that promoted it, and came back |

## T: states that the second review ran

The second reviewer wrote these runs. Three did not do what the page said. Two of them were changed and all were run again: the live route is now compared with the one that the operator would write, and a candidate whose own tool intent is not recorded waits. The third, the first tool of an Agent that serves without tools, is not covered.

| Run | What happened |
|---|---|
| An Agent serves without tools; revision 2 adds its first, with or without a `hostPrefix` | **Evaluated without it.** `ToolPolicyApplied` is `ToolPolicyUnverifiable`: the serving revision has no tool intent |
| The API server refuses the ConfigMap with the candidate's tool intent | 0 cases. Before the change, one case was sent. The later `Failed` in the log is the test's own: its stub never gives the expected answer |
| Route deleted, or pointed at another Backend, before the next Agent pass | 0 cases. Before the change, a case was sent after the route was pointed elsewhere |
| The Backend's approval removed, or its target changed, before the next Agent pass | **One case was sent, and passed** |
| The Backend does not exist | 0 cases. The cause is on `ToolPolicyApplied` |
| Old binding, then both, then only `v2`; pin to the first revision | It served with no tools. With the old binding back in the spec it had them |
| The revision that removes the old binding fails its gate | The revision that still served had only `v2` |
| A pin to the serving revision while a failed candidate holds `v2`, then no pin | `v2` was withdrawn, and came back |
| Two candidates in turn | The first one's host was withdrawn before the second one's case |
| The A2A route write is refused once at a promotion | Both hosts lost their backends for some passes, and came back |
| `oauth`: the Backend loses its approval after the promotion and gets it back | The tools did not come back |
| Status lost, new host added | Evaluated without the new host, not held |
| Another object at the A2A route's name | A first revision was evaluated without its tools |

**The existing suite.** All 816 envtest tests of main ran on the version with both changes. One failed because of the rule: `TestTheWayOutWorksForAFirstRevisionThatFailed`, which asserts that a held first revision has no tool route. Another 28 failed because `helm` was not installed on that machine; they test the chart, and need another run when this is built.

## R: a host per revision, which is not proposed

An earlier version also gave each revision its own host for as long as its Deployment existed. It used a `hostPrefix` made from the revision's hash, with `callerAuth` off, and did not change `ASSAYD_TOOL_HOST` to match.

- **R1.** Five gated revisions in turn, each with another list. Each was held until its own route forwarded. No route's generation changed at any promotion. A route lost its backend when its Deployment was collected, or was deleted by hand; the operator did not make that Deployment again.
- **R2.** Opting in and out: shared, own host, own host, shared, shared. The first four were evaluated while the host they used carried their own list. The candidate that opted out got the Agent's own host, which the serving revision did not use.
- **R3**, by the reviewer. A revision that failed its gate kept a host with its refused list for as long as its Deployment was retained. After a lost status, a route outlived its Deployment, because nothing recorded it.

## Not measured

- Any of this with a real gateway or real tool calls.
- `callerAuth`, or an Agent deleted and made again, under the changed rule.
- How long a candidate waits for its host on a real gateway.
