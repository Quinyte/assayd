# Evals and tool policy: what a candidate can reach today, and what the gateway can keep apart

Two questions, asked before design 36 relies on the answers ([#317](https://github.com/Quinyte/assayd/issues/317)). Which tools does a candidate have while its evals run? And can the pinned gateway hold two revisions of one Agent to different tool policies at once?

- **Date:** 2026-12-25
- **assayd:** main at `185ee1a`
- **agentgateway:** the `agentgateway-linux-amd64` binary from the v1.8.1 GitHub release. Its SHA-256 matches the published checksum (`69ed119d…b191`).
- **MCP server:** `test/mcpserver`, tools `echo_text` and `delete_everything`.
- **Raw output:** [`eval-tool-policy-2026-12.log`](eval-tool-policy-2026-12.log). `ok` marks a row that gave the answer written beside it in the script. For four rows of P1 to P3 that answer was corrected after a first run: the gateway refuses a tool with 400 and answers a throttled call with 200 and a message, and the script had expected other codes. The rows without `ok` had no expected answer. The log is from the last of three runs, except E8, which was run again with one more row. An earlier one put the revision straight in front of the serving host and gave the same answers.

**Scope.** T1 ran the operator's two controllers against a real API server (envtest, Kubernetes 1.36.2). There was no kubelet and no gateway: the test wrote the Deployment status, the route status and the policy status, and a stub answered the eval's message. P1 to P6 ran the gateway's proxy from a config file, with no agentgateway controller, no Kubernetes and token keys made for the test. So nothing here shows how the controller turns two `AgentgatewayPolicy` objects into those rules, how long a new route takes to reach the proxy after its status converges, or a real agent calling a tool during an eval. One proxy.

## T1: the tools a candidate has today

One Agent with a gate and a complete `spec.tools` binding. The state was read while the operator was waiting for the answer to the suite's one case.

| Candidate under evaluation | Tool route at that moment | Its verdict |
|---|---|---|
| **The Agent's first revision**, `allowedTools: [read]` | **None.** No route and no policy exist. `ToolPolicyApplied=False/ToolPolicyPending`, "waiting for a committed A2A serving route" | `Passed`, promoted. The route was published afterwards |
| The next revision, `allowedTools: [refund]` on another Backend | The serving revision's: `[read]`, on the old Backend | `Passed`, promoted. The route then moved to `[refund]` on the new Backend |

Both Pods were given the same `ASSAYD_TOOL_HOST`. `GatesPassed=True/EvalPassed` named the revision, the suite and the score, and said nothing about tools in either case.

**What follows, from the code and not from a run.** `reconcileTools` takes its intent from the revision the serving route names (`committedToolIntent`, `internal/controller/toolpolicy.go`). A first revision has no serving route until its gate passes. So a first revision whose suite needs a tool cannot pass, and its tool route is not published until it does.

## P1: two hosts, one Agent, one MCP server

The serving host's route allows `echo_text`. The candidate's route, on `f54a1fbe1e.rev.<the serving host>`, allows `delete_everything`.

| Host | Lists | Calls its own tool | Calls the other's |
|---|---|---|---|
| serving | `echo_text` | ran | refused (400) |
| candidate | `delete_everything` | ran | refused (400) |

With no candidate route, the candidate host answers 404. A 252-character host in the form design 36's cut slice would use was routed; the limit is 253.

## P2: the caller check, with one audience per host

Design 32's check on both routes, both naming the same ServiceAccount.

| Token | At the serving host | At the candidate host |
|---|---|---|
| audience: the serving host | ran | 401 |
| audience: the candidate host | 401 | ran |
| none | 401 | 401 |
| audience: the candidate host, another ServiceAccount | not run | 403 |

A session opened at the candidate host was not found at the serving host (404).

## P3: the rate limit

Three calls allowed on each route, all from one address. The candidate used its three and was limited. The serving host still had its three.

## P4: does the candidate's route disturb the serving one?

Four clients called `echo_text` on the serving host while the candidate's route was staged, published and removed ten times. **All 514 calls ran.**

**Control, a policy change on one host as the operator makes it today:** the route's backend is withdrawn, the policy is replaced, and the backend is put back. The same clients got 1146 answers of 500 while the backend was withdrawn, and `echo_text` was refused once the new policy was in. The script withdrew it for one second; how long the operator takes was not measured.

## P5: one host, with a rule that reads the Pod's name in the token

Kubernetes puts the Pod's name in a mounted token (`kubernetes.io` claim), and a revision's Pod names start with `<agent>-<revision>-`. One `Require` rule gave each revision its own list:

`jwt["kubernetes.io"].pod.name.startsWith("agent-a-f54a1fbe1e-") ? mcp.tool.name in ["delete_everything"] : mcp.tool.name in ["echo_text"]`

The candidate's Pod listed `delete_everything`, the serving Pod `echo_text`, and a token with no Pod claim listed nothing. The tokens were signed for the test in the shape Kubernetes uses. **Not measured:** a real Kubernetes token on this rule, or a long Agent name. Kubernetes cuts a generated name at 58 characters before its random suffix, so past 46 characters of Agent name the revision is no longer whole in the Pod's name.

## P6: can the operator see that a proxy has the candidate's route?

One plain `GET` to the candidate host, with no session, no token and no event-stream header:

| State of the candidate's route | Answer |
|---|---|
| none | 404 |
| published, backend withdrawn | 500 |
| published | 406 |
| published, with the caller check | 401 |
| backend withdrawn, with the caller check | 401 |

So with the caller check on, the answer does not tell a route that forwards from one that does not, which design 36 §4 records. The last row was added after the design's first review. Three requests to a published route spent nothing from an allowance of one call. The answers come from the one proxy that was asked. Whether the MCP server sees the request was not recorded.
