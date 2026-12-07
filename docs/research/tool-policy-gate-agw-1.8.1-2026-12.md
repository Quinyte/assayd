# Tool policy gate measurements: agentgateway 1.8.1

Design 30's pre-code gate (#79), measured by `test/conformance/tool_policy_cluster_test.go` through `hack/conformance-cluster.sh`.

- **Date:** 2026-12-07
- **Code tested:** `ad7285c`, from a clean tree; the log's provenance block prints `git rev-parse HEAD` and an empty `git status --porcelain`. Rebasing the branch onto `main` afterwards rewrote that commit as `6b4810f`; `git diff ad7285c 6b4810f -- test/conformance hack/conformance-cluster.sh hack/lib.sh test/mcpserver` is empty, so the code that ran is the code on the branch.
- **agentgateway:** chart 1.8.1; proxy image ID `sha256:a5285a4195a34e30cd88161a3b4d838d1f2a25887478253fb87e6b440570ccb8`, read from the running Pod.
- **Gateway API:** v1.6.0.
- **Proxy replicas:** 1, read from the cluster.
- **Controller:** `agentgateway.dev/agentgateway`.
- **Runs:** 1. Phase 2 passed all 25 `TestSlice` cases, including the five gates; the harness exited 0.
- **Raw log:** [`tool-policy-gate-agw-1.8.1-2026-12.log`](tool-policy-gate-agw-1.8.1-2026-12.log). Excerpts are verbatim except where `…` trims a line or a block is marked `[condensed]`, which summarises several log lines.

**Scope.** One run, one proxy replica, this fixture. Nothing here speaks for other agentgateway versions, more than one replica, or HA.

## Fixture

Design 30's v0.6 shape:
- one administrator `AgentgatewayBackend` in the Gateway namespace, with one `static` target (literal `host` and `port`) and `sessionRouting: Stateless`;
- routes and policies in the same namespace;
- the listener `allowedRoutes` set to `from: Same`.

The MCP server is `test/mcpserver`. Its two tools are `echo_text` and `delete_everything`.

**Schema evidence, not a run observation:** the vendored 1.8.1 CRD requires `static.port` (`static.required: [port]`).

## G1: route-attached MCP authorization, isolated per route

Route A's policy uses `Require` with only `echo_text`; route B's uses `Require` with only `delete_everything`. Both routes share one Backend.

```
Baseline Route A tools/list: map[delete_everything:true echo_text:true]
Route A tools/list (with policy): map[echo_text:true]
Route A tools/call echo_text: HTTP 200 … {"content":[{"type":"text","text":"echo: test"}],"isError":false}
Route A tools/call delete_everything: HTTP 400, body={"jsonrpc":"2.0","id":1,"error":{"code":-32602,"message":"unknown resource"}}
Route B tools/list (with policy): map[delete_everything:true]
Route B tools/call delete_everything: HTTP 200
Route B tools/call echo_text: HTTP 400, body={…"error":{"code":-32602,"message":"unknown resource"}}
Mutation: removing policy A
After mutation, Route A tools/call delete_everything: HTTP 200 … "deleted nothing, as promised" … "isError":false
```

**Verdict:** PASS.
- A denied tool is filtered from `tools/list`.
- A call to it is refused with JSON-RPC `-32602 unknown resource` (HTTP 400).
- Removing the route's policy lets the call through.

## G2: staging

The route is created without `backendRefs`, and the policy is attached to it. Before the backend reference is added, the gate requires the strict, current status:
- the route reads `Accepted=True` with reason `Accepted`, and `ResolvedRefs=True`, for the assayd Gateway parent and controller at the route's generation;
- the policy reads `Accepted=True` with reason `Valid`, and `Attached=True`, on the real Gateway ancestor at the policy's generation.

```
FIRST tools/list after backend added: map[echo_text:true]
FIRST tools/list was already filtered
```

**Verdict:** PASS.
- The status tuple holds before publication.
- In this run the first successful `tools/list` was already filtered.

The gate itself requires only eventual filtering: it starts probes for up to 30 s (a polling deadline; a probe in flight can finish after it), then makes one final check.

## G3: a Gateway-level Allow does not widen a route's Require

A Gateway-level MCP authorization policy, `action: Allow`, admits only `delete_everything`. The control route has no route policy. The test route has `Require` with only `echo_text`.

```
Control route BEFORE Gateway Allow, echo_text: HTTP 200 … "echo: test" … "isError":false
Control route AFTER Gateway Allow, delete_everything: HTTP 200 … "deleted nothing, as promised"
Control route AFTER Gateway Allow, echo_text: HTTP 400 … "unknown resource"
Test route AFTER Gateway Allow, delete_everything: HTTP 400 … "unknown resource"
Test route AFTER Gateway Allow, echo_text: HTTP 400 … "unknown resource"
Mutation: removing test route's Require policy
Test route AFTER mutation (Require removed), delete_everything: HTTP 200 … "deleted nothing, as promised"
Override correctly rejected: … spec: Invalid value: "object": strategy.inheritance may only be set on traffic policies
```

**Verdict:** PASS.
- The control route's `echo_text` going from success to refusal shows the Gateway Allow is in effect.
- On the test route, `delete_everything`, which the Gateway Allow admits, stays refused under `Require`.
- With `Require` removed, the call succeeds.
- `Override` on MCP authorization is rejected by the CRD.

**Also observed, by inference: the Gateway Allow narrows the route.** On the test route, `echo_text` was refused once the Gateway-level Allow, which does not list it, was live (log line 264). The test route's `Require` admits `echo_text`, and in G1 a route with the same `Require` served `echo_text`, so the refusal is most likely the Gateway Allow narrowing the route. This run did not call `echo_text` on the test route before the Allow, and did not read the test route's policy status after it, so both the transition and the attachment state are inferred, not observed. Design 30's conflict check reports such a policy rather than relying on this inference.

## G4: the rate limit counts `tools/call` per source, per route

The limiter is a route-targeted `traffic.rateLimit.conditional[]` on `mcp.methodName == "tools/call"`, with `local {requests: 5, unit: Minutes, key: source.address}`. Each phase starts from a fresh bucket, except Phase 1b, which deliberately reuses the bucket Phase 1 exhausted.

```
Phase 1: MCP setup under active limiter
initialize: HTTP 200 … "serverInfo":{"name":"assayd-e2e-mcpserver","version":"0.1.0"}
notifications/initialized: HTTP 202, body=""
tools/list: HTTP 200
tools/call #1 … #5: HTTP 200 … "echo: call-1" … "echo: call-5", "isError":false   [condensed]
tools/call #6 (throttle): HTTP 200, body={…"text":"rate limit exceeded (retry after 59s; limit 5, remaining 0)"}],"isError":true}}
Phase 1b: MCP setup on exhausted bucket
initialize on exhausted: HTTP 200 …
notifications/initialized on exhausted: HTTP 202, body=""
tools/list on exhausted: HTTP 200
tools/call on exhausted: HTTP 200 … "rate limit exceeded …","isError":true
Phase 2: Exhaust A first (creation order: A then B)
Route A calls #1-#5: HTTP 200, "isError":false; Route A #6 (throttle): … "isError":true   [condensed]
Route B calls #1-#5: HTTP 200, "isError":false; Route B #6 (throttle): … "isError":true   [condensed]
Phase 3: Exhaust B first (creation order: A then B)
Route B calls #1-#5: HTTP 200; Route B #6 (throttle); Route A calls #1-#5: HTTP 200; Route A #6 (throttle)   [condensed]
Phase 4: Second source Pod has own bucket
Pod 1 calls #1-#5: HTTP 200; Pod 1 #6 (throttle); Pod 2 calls #1-#5: HTTP 200; Pod 2 #6 (throttle)   [condensed]
Phase 5: Control with high limit
High limit call #1 … #6: HTTP 200   [condensed]
```

The condensed lines summarise lines the raw log prints one per call (lines 1335-1427 of the test).

**Verdict:** PASS.
- MCP setup does not use up the budget, even on an exhausted bucket.
- Each route and each source has its own bucket, in both exhaustion orders.
- A throttled call returns HTTP 200 with MCP `result.isError: true` and the rate-limit text, not HTTP 429.

## G5: a Gateway-level traffic Override replaces the route limiter while the route policy stays attached

The same route and the same route policy (limit 3) are used throughout. Fresh client Pods give fresh buckets.

```
Phase 1: Route limit 3 (Pod 1)      calls #1-#3: HTTP 200; #4 (throttle): … "limit 3, remaining 0" …   [condensed]
Route policy phase 1: policy at gen 1: … Accepted=True reason=Valid gen=1 … Attached=True …
Phase 2: Gateway Override limit 5 (Pod 2)   calls #1-#5: HTTP 200; #6 (throttle): … "limit 5, remaining 0" …   [condensed]
Route policy phase 2: policy at gen 1: … Accepted=True reason=Valid gen=1 … Attached=True …
Phase 3: Remove Override (Pod 3)    calls #1-#3: HTTP 200; #4 (throttle): … "limit 3, remaining 0" …   [condensed]
Route policy phase 3: policy at gen 1: … Accepted=True reason=Valid gen=1 … Attached=True …
```

These lines are condensed from the log's per-call lines (test lines 1503-1605).

**Verdict:** PASS.
- Under the Override the effective limit is the Override's 5, not the route's 3.
- The route policy read `Accepted=True/Valid` and `Attached=True` at its current generation in each of the three status snapshots, one per phase; it was not watched continuously.
- Attachment status therefore cannot reveal an overridden limiter, which is why design 30 needs its live conflict check.

## Limits

- One run, on one cluster, with one proxy replica.
- A request reaching the data plane is measured; how long the proxy took to apply a change after the control plane reported it is not.
- The limiter's bucket was measured per downstream IP on one proxy replica. That it is per proxy, and so not shared across replicas, is agentgateway's documented local-limiter behaviour, not measured here.
- Phase 1b of G4 reuses the bucket Phase 1 exhausted; it shows setup succeeding on an exhausted bucket, not a fresh one.
