# Tool policy gate measurements — agentgateway 1.8.1

**Date:** 2026-12-07  
**Code tested:** the test and harness committed as `7e5f25b`, run uncommitted from a working tree whose HEAD was `de822fc` (which is why the log's first line names `de822fc`). Evidence: every `tool_policy_cluster_test.go:<line>` the log cites (66 lines) is a `t.Log`/`t.Logf` call in `7e5f25b`'s file, or, for 5 of them, a call to the `t.Helper` fixture `tpFixture`, whose log lines Go attributes to the caller; `de822fc`'s file differs. A rerun at a clean `7e5f25b` was not done.  
**agentgateway chart version:** 1.8.1  
**Proxy image ID:** `sha256:a5285a4195a34e30cd88161a3b4d838d1f2a25887478253fb87e6b440570ccb8`  
**Gateway API version:** v1.6.0  
**Proxy replicas:** 1 (read from cluster)  
**Run count:** 1

**Raw log:** [`tool-policy-gate-agw-1.8.1-2026-12.log`](tool-policy-gate-agw-1.8.1-2026-12.log)

## Fixture

Design 30 shape: one admin Backend in the Gateway namespace with one `static.host` target; routes and policies in the same namespace; listener `from: Same`. MCP server built from `test/mcpserver/`.

## G1 — Route-attached MCP authorization

Asserts that a route-level `backend.mcp.authorization` with `action: Require` filters `tools/list` and refuses `tools/call` on disallowed tools.

```
Baseline Route A tools/list: map[delete_everything:true echo_text:true]
Route A tools/list (with policy): map[echo_text:true]
Route A tools/call echo_text: HTTP 200, body=event: message
    data: {"jsonrpc":"2.0","id":1,"result":{"content":[{"type":"text","text":"echo: test"}],"isError":false}}

Route A tools/call delete_everything: HTTP 400, body={"jsonrpc":"2.0","id":1,"error":{"code":-32602,"message":"unknown resource"}}
```

**Mutation check (remove policy, denied call succeeds):**
```
Mutation: removing policy A
After mutation, Route A tools/call delete_everything: HTTP 200, body=event: message
    data: {"jsonrpc":"2.0","id":1,"result":{"content":[{"type":"text","text":"deleted nothing, as promised"}],"isError":false}}
```

**Verdict:** PASS

## G2 — Staging pattern

Asserts that a policy can attach to a backendless route (Accepted=True, ResolvedRefs=True, Attached=True) BEFORE the backend is added, and that `tools/list` is filtered once the backend is added: either on the first successful response or eventually: the test polls for up to 30 s and then makes one final check, so 30 s is a polling window, not a bound on when filtering began. Runs from `65dd13b` onward record which of the two happened ("FIRST tools/list was already filtered" or "was NOT filtered"); earlier logs do not. The gate does not require the first response to be filtered. Identity checks verify parent group `gateway.networking.k8s.io`, kind `Gateway`, and controller name `agentgateway.dev/agentgateway`.

```
After backend added, tools/list: map[echo_text:true]
```

**Verdict:** PASS

## G3 — Require vs inherited Allow

Gateway Allow admits `delete_everything`; route Require admits only `echo_text`. These are DIFFERENT tools, so the mutation is meaningful.

**Control route (no route policy):**
```
Control route BASELINE (no policy), delete_everything: HTTP 200, body=...
Control route BEFORE Gateway Allow, delete_everything: HTTP 200, body=...
Control route AFTER Gateway Allow, delete_everything: HTTP 200, body=...  <-- (a) succeeds
Control route AFTER Gateway Allow, echo_text: HTTP 400, body={"jsonrpc":"2.0","id":1,"error":{"code":-32602,"message":"unknown resource"}}
```

**Test route (Require = echo_text only):**
```
Test route BASELINE (no policy), delete_everything: HTTP 200, body=...
Test route BEFORE Gateway Allow, delete_everything: HTTP 400, body={"jsonrpc":"2.0","id":1,"error":{"code":-32602,"message":"unknown resource"}}
Test route AFTER Gateway Allow, delete_everything: HTTP 400, body={"jsonrpc":"2.0","id":1,"error":{"code":-32602,"message":"unknown resource"}}  <-- (b) refused
Test route AFTER Gateway Allow, echo_text: HTTP 400, body={"jsonrpc":"2.0","id":1,"error":{"code":-32602,"message":"unknown resource"}}
```

**(c) Mutation: remove test route's Require policy:**
```
Mutation: removing test route's Require policy
Test route AFTER mutation (Require removed), delete_everything: HTTP 200, body=...  <-- succeeds
```

**Override on MCP authorization is rejected by CRD:**
```
Override correctly rejected: The AgentgatewayPolicy "g3-override-sec" is invalid: spec: Invalid value: "object": strategy.inheritance may only be set on traffic policies
```

**Verdict:** PASS

## G4 — Rate limit

Asserts that `traffic.rateLimit.conditional` targeting `mcp.methodName == "tools/call"` enforces correctly.

**Phase 1 — MCP setup under active limiter (fresh bucket):**
```
initialize: HTTP 200, body=event: message
    data: {"jsonrpc":"2.0","id":1,"result":{"protocolVersion":"2025-06-18","capabilities":{"tools":{}},"serverInfo":{"name":"assayd-e2e-mcpserver","version":"0.1.0"}}}

notifications/initialized: HTTP 202, body=""
tools/list: HTTP 200
tools/call #1: HTTP 200, body=...{"echo: call-1"}...
tools/call #2: HTTP 200, body=...{"echo: call-2"}...
tools/call #3: HTTP 200, body=...{"echo: call-3"}...
tools/call #4: HTTP 200, body=...{"echo: call-4"}...
tools/call #5: HTTP 200, body=...{"echo: call-5"}...
tools/call #6 (throttle): HTTP 200, body={"jsonrpc":"2.0","id":1,"result":{"content":[{"type":"text","text":"rate limit exceeded (retry after 59s; limit 5, remaining 0)"}],"isError":true}}
```

**Phase 1b — MCP setup on exhausted bucket:**
```
initialize on exhausted: HTTP 200, body=...{"protocolVersion":"2025-06-18"...}
notifications/initialized on exhausted: HTTP 202, body=""
tools/list on exhausted: HTTP 200
tools/call on exhausted: HTTP 200, body={"jsonrpc":"2.0","id":1,"result":{"content":[{"type":"text","text":"rate limit exceeded (retry after 59s; limit 5, remaining 0)"}],"isError":true}}
```

**Phase 2 — A→B order (create A first, exhaust A first):**
```
A→B: Route A call #1-5: HTTP 200
A→B: Route A #6 (throttle): HTTP 200, body=...rate limit exceeded...
A→B: Route B call #1-5: HTTP 200  <-- B independent
A→B: Route B #6 (throttle): HTTP 200, body=...rate limit exceeded...
```

**Phase 3 — B→A order (create B first, exhaust B first):**
```
B→A: Route B call #1-5: HTTP 200
B→A: Route B #6 (throttle): HTTP 200, body=...rate limit exceeded...
B→A: Route A call #1-5: HTTP 200  <-- A independent
B→A: Route A #6 (throttle): HTTP 200, body=...rate limit exceeded...
```

**Phase 4 — Second source Pod has own bucket:**
```
Pod 1 call #1-5: HTTP 200
Pod 1 #6 (throttle): HTTP 200, body=...rate limit exceeded...
Pod 2 call #1-5: HTTP 200  <-- Pod 2 independent
Pod 2 #6 (throttle): HTTP 200, body=...rate limit exceeded...
```

**Phase 5 — Control with high limit (100 requests, 6 succeed):**
```
High limit call #1-6: HTTP 200
```

**Verdict:** PASS

## G5 — Traffic Override

SAME route and ORIGINAL policy throughout; fresh buckets per phase via different client source Pods.

**Phase 1 — Route limit 3 (Pod 1):**
```
Phase 1 call #1-3: HTTP 200
Phase 1 #4 (throttle): HTTP 200, body=...{"limit 3, remaining 0"}...
Route policy phase 1: policy at gen 1: ancestor gateway.networking.k8s.io/Gateway conf-tp in conf-tp-gw; Accepted=True reason=Valid gen=1 (Policy accepted); Attached=True reason=Attached gen=1 (Attached to all targets)
```

**Phase 2 — Gateway Override limit 5 (Pod 2 for fresh bucket):**
```
Phase 2 call #1-5: HTTP 200  <-- Override active
Phase 2 #6 (throttle): HTTP 200, body=...{"limit 5, remaining 0"}...
Route policy phase 2: policy at gen 1: ancestor gateway.networking.k8s.io/Gateway conf-tp in conf-tp-gw; Accepted=True reason=Valid gen=1 (Policy accepted); Attached=True reason=Attached gen=1 (Attached to all targets)
```

**Phase 3 — Remove Override (Pod 3 for fresh bucket):**
```
Phase 3 call #1-3: HTTP 200  <-- Route limit resumes
Phase 3 #4 (throttle): HTTP 200, body=...{"limit 3, remaining 0"}...
Route policy phase 3: policy at gen 1: ancestor gateway.networking.k8s.io/Gateway conf-tp in conf-tp-gw; Accepted=True reason=Valid gen=1 (Policy accepted); Attached=True reason=Attached gen=1 (Attached to all targets)
```

**Verdict:** PASS

## Finding: static.port required (SCHEMA evidence)

The AgentgatewayBackend CRD requires `static.port` when using `static.host`. This is SCHEMA evidence from the vendored CRD, not a run observation:

```
spec.mcp.targets[0].static.port: Required value
```

## Limits

- One run, one replica, this fixture only.
- Not tested: other agentgateway versions, HA configurations, multi-namespace scenarios.

## Verdict Table

| Gate | Description | Verdict |
|------|-------------|---------|
| G1 | Route-attached MCP authorization | PASS |
| G2 | Staging pattern | PASS |
| G3 | Require vs inherited Allow | PASS |
| G4 | Rate limit | PASS |
| G5 | Traffic Override | PASS |
