# Tool policy gate measurements — agentgateway 1.8.1

**Date:** 2026-12-07  
**Head SHA tested:** `443bea0`  
**agentgateway chart version:** 1.8.1  
**Proxy image ID:** `sha256:a5285a4195a34e30cd88161a3b4d838d1f2a25887478253fb87e6b440570ccb8`  
**Gateway API version:** v1.6.0  
**Proxy replicas:** 1 (read from cluster)  
**Run count:** 1

## Fixture

Design 30 shape: one admin Backend in the Gateway namespace with one `static.host` target; routes and policies in the same namespace; listener `from: Same`. MCP server built from `test/mcpserver/`.

## G1 — Route-attached MCP authorization

Asserts that a route-level `backend.mcp.authorization` with `action: Require` filters `tools/list` and refuses `tools/call` on disallowed tools.

**Baseline (before policy):**
```
Baseline Route A tools/list: map[delete_everything:true echo_text:true]
```

**After policy (Route A allows only `echo_text`):**
```
Route A tools/list (with policy): map[echo_text:true]
Route A tools/call echo_text: HTTP 200, body=event: message
    data: {"jsonrpc":"2.0","id":1,"result":{"content":[{"type":"text","text":"echo: test"}],"isError":false}}

Route A tools/call delete_everything: HTTP 400, body={"jsonrpc":"2.0","id":1,"error":{"code":-32602,"message":"unknown resource"}}
```

**Route B (allows only `delete_everything`):**
```
Route B tools/list (with policy): map[delete_everything:true]
Route B tools/call delete_everything: HTTP 200
Route B tools/call echo_text: HTTP 400, body={"jsonrpc":"2.0","id":1,"error":{"code":-32602,"message":"unknown resource"}}
```

**Mutation check (remove policy, denied call succeeds):**
```
Mutation: removing policy A
After mutation, Route A tools/call delete_everything: HTTP 200, body=event: message
    data: {"jsonrpc":"2.0","id":1,"result":{"content":[{"type":"text","text":"deleted nothing, as promised"}],"isError":false}}
```

**Verdict:** PASS

## G2 — Staging pattern

Asserts that a policy can attach to a backendless route (Accepted=True, ResolvedRefs=True, Attached=True) BEFORE the backend is added, so the route goes live already filtered.

```
After backend added, tools/list: map[echo_text:true]
```

**Verdict:** PASS

## G3 — Require vs inherited Allow

Asserts that a RESTRICTIVE Gateway-level Allow changes control route behavior (delete_everything transitions from success to refusal), while the test route with its own Require still refuses.

**Control route BEFORE Gateway Allow:**
```
Control route BEFORE Gateway Allow, delete_everything: HTTP 200, body=event: message
    data: {"jsonrpc":"2.0","id":1,"result":{"content":[{"type":"text","text":"deleted nothing, as promised"}],"isError":false}}
```

**Control route AFTER Gateway Allow (transition asserted):**
```
Control route AFTER Gateway Allow, delete_everything: HTTP 400, body={"jsonrpc":"2.0","id":1,"error":{"code":-32602,"message":"unknown resource"}}
Control route AFTER Gateway Allow, echo_text: HTTP 200
```

**Test route (Require + Gateway Allow both exclude delete_everything):**
```
Test route after Gateway Allow, delete_everything: HTTP 400, body={"jsonrpc":"2.0","id":1,"error":{"code":-32602,"message":"unknown resource"}}
Test route after Gateway Allow, echo_text: HTTP 200
```

**Override on MCP authorization is rejected by CRD:**
```
Override correctly rejected: The AgentgatewayPolicy "g3-override-qvw" is invalid: spec: Invalid value: "object": strategy.inheritance may only be set on traffic policies
```

**Verdict:** PASS

## G4 — Rate limit

Asserts that `traffic.rateLimit.conditional` targeting `mcp.methodName == "tools/call"` enforces correctly: MCP setup (initialize, notifications/initialized, tools/list) does not consume budget; routes have independent buckets; source addresses have independent buckets.

**Phase 1 — MCP setup under active limiter:**
```
Phase 1: MCP setup under active limiter
initialize: HTTP 200, body=event: message
    data: {"jsonrpc":"2.0","id":1,"result":{"protocolVersion":"2025-06-18","capabilities":{"tools":{}},"serverInfo":{"name":"assayd-e2e-mcpserver","version":"0.1.0"}}}

notifications/initialized: HTTP 202, body=
tools/list: HTTP 200
tools/call #1: HTTP 200, body=event: message
    data: {"jsonrpc":"2.0","id":1,"result":{"content":[{"type":"text","text":"echo: call-1"}],"isError":false}}

tools/call #2: HTTP 200, body=event: message
    data: {"jsonrpc":"2.0","id":1,"result":{"content":[{"type":"text","text":"echo: call-2"}],"isError":false}}

tools/call #3: HTTP 200, body=event: message
    data: {"jsonrpc":"2.0","id":1,"result":{"content":[{"type":"text","text":"echo: call-3"}],"isError":false}}

tools/call #4: HTTP 200, body=event: message
    data: {"jsonrpc":"2.0","id":1,"result":{"content":[{"type":"text","text":"echo: call-4"}],"isError":false}}

tools/call #5: HTTP 200, body=event: message
    data: {"jsonrpc":"2.0","id":1,"result":{"content":[{"type":"text","text":"echo: call-5"}],"isError":false}}

tools/call #6 (throttle): HTTP 200, body={"jsonrpc":"2.0","id":1,"result":{"content":[{"type":"text","text":"rate limit exceeded (retry after 59s; limit 5, remaining 0)"}],"isError":true}}
```

**Phase 1b — MCP setup on exhausted bucket:**
```
Phase 1b: MCP setup on exhausted bucket
initialize on exhausted: HTTP 200
tools/list on exhausted: HTTP 200
tools/call on exhausted: HTTP 200, body={"jsonrpc":"2.0","id":1,"result":{"content":[{"type":"text","text":"rate limit exceeded (retry after 59s; limit 5, remaining 0)"}],"isError":true}}
```

**Phase 2 — Create B first, exhaust B first (reverse order):**
```
Phase 2: Create B first, exhaust B first
Route B call #1: HTTP 200, body=event: message
    data: {"jsonrpc":"2.0","id":1,"result":{"content":[{"type":"text","text":"echo: b"}],"isError":false}}

Route B call #2: HTTP 200, body=event: message
    data: {"jsonrpc":"2.0","id":1,"result":{"content":[{"type":"text","text":"echo: b"}],"isError":false}}

Route B call #3: HTTP 200, body=event: message
    data: {"jsonrpc":"2.0","id":1,"result":{"content":[{"type":"text","text":"echo: b"}],"isError":false}}

Route B call #4: HTTP 200, body=event: message
    data: {"jsonrpc":"2.0","id":1,"result":{"content":[{"type":"text","text":"echo: b"}],"isError":false}}

Route B call #5: HTTP 200, body=event: message
    data: {"jsonrpc":"2.0","id":1,"result":{"content":[{"type":"text","text":"echo: b"}],"isError":false}}

Route B #6 (throttle): HTTP 200, body={"jsonrpc":"2.0","id":1,"result":{"content":[{"type":"text","text":"rate limit exceeded (retry after 59s; limit 5, remaining 0)"}],"isError":true}}
Route A call #1: HTTP 200, body=event: message
    data: {"jsonrpc":"2.0","id":1,"result":{"content":[{"type":"text","text":"echo: a"}],"isError":false}}

Route A call #2: HTTP 200, body=event: message
    data: {"jsonrpc":"2.0","id":1,"result":{"content":[{"type":"text","text":"echo: a"}],"isError":false}}

Route A call #3: HTTP 200, body=event: message
    data: {"jsonrpc":"2.0","id":1,"result":{"content":[{"type":"text","text":"echo: a"}],"isError":false}}

Route A call #4: HTTP 200, body=event: message
    data: {"jsonrpc":"2.0","id":1,"result":{"content":[{"type":"text","text":"echo: a"}],"isError":false}}

Route A call #5: HTTP 200, body=event: message
    data: {"jsonrpc":"2.0","id":1,"result":{"content":[{"type":"text","text":"echo: a"}],"isError":false}}

Route A #6 (throttle): HTTP 200, body={"jsonrpc":"2.0","id":1,"result":{"content":[{"type":"text","text":"rate limit exceeded (retry after 59s; limit 5, remaining 0)"}],"isError":true}}
```

**Phase 3 — Second source Pod has own bucket:**
```
Phase 3: Second source Pod has own bucket
Pod 1 call #1: HTTP 200, body=event: message
    data: {"jsonrpc":"2.0","id":1,"result":{"content":[{"type":"text","text":"echo: pod1"}],"isError":false}}

Pod 1 call #2: HTTP 200, body=event: message
    data: {"jsonrpc":"2.0","id":1,"result":{"content":[{"type":"text","text":"echo: pod1"}],"isError":false}}

Pod 1 call #3: HTTP 200, body=event: message
    data: {"jsonrpc":"2.0","id":1,"result":{"content":[{"type":"text","text":"echo: pod1"}],"isError":false}}

Pod 1 call #4: HTTP 200, body=event: message
    data: {"jsonrpc":"2.0","id":1,"result":{"content":[{"type":"text","text":"echo: pod1"}],"isError":false}}

Pod 1 call #5: HTTP 200, body=event: message
    data: {"jsonrpc":"2.0","id":1,"result":{"content":[{"type":"text","text":"echo: pod1"}],"isError":false}}

Pod 1 #6 (throttle): HTTP 200, body={"jsonrpc":"2.0","id":1,"result":{"content":[{"type":"text","text":"rate limit exceeded (retry after 59s; limit 5, remaining 0)"}],"isError":true}}
Pod 2 call #1: HTTP 200, body=event: message
    data: {"jsonrpc":"2.0","id":1,"result":{"content":[{"type":"text","text":"echo: pod2"}],"isError":false}}

Pod 2 call #2: HTTP 200, body=event: message
    data: {"jsonrpc":"2.0","id":1,"result":{"content":[{"type":"text","text":"echo: pod2"}],"isError":false}}

Pod 2 call #3: HTTP 200, body=event: message
    data: {"jsonrpc":"2.0","id":1,"result":{"content":[{"type":"text","text":"echo: pod2"}],"isError":false}}

Pod 2 call #4: HTTP 200, body=event: message
    data: {"jsonrpc":"2.0","id":1,"result":{"content":[{"type":"text","text":"echo: pod2"}],"isError":false}}

Pod 2 call #5: HTTP 200, body=event: message
    data: {"jsonrpc":"2.0","id":1,"result":{"content":[{"type":"text","text":"echo: pod2"}],"isError":false}}

Pod 2 #6 (throttle): HTTP 200, body={"jsonrpc":"2.0","id":1,"result":{"content":[{"type":"text","text":"rate limit exceeded (retry after 59s; limit 5, remaining 0)"}],"isError":true}}
```

**Phase 4 — Control with high limit (100 requests, 6 succeed):**
```
Phase 4: Control with high limit
High limit call #1: HTTP 200
High limit call #2: HTTP 200
High limit call #3: HTTP 200
High limit call #4: HTTP 200
High limit call #5: HTTP 200
High limit call #6: HTTP 200
```

**Verdict:** PASS

## G5 — Traffic Override

Asserts that a Gateway-level traffic policy with `strategy.inheritance: Override` replaces the route's limiter, while the route policy remains Attached=True throughout.

**Phase 1 — Route limit 3:**
```
Phase 1: Route limit 3
Phase 1 call #1: HTTP 200, body=event: message
    data: {"jsonrpc":"2.0","id":1,"result":{"content":[{"type":"text","text":"echo: p1"}],"isError":false}}

Phase 1 call #2: HTTP 200, body=event: message
    data: {"jsonrpc":"2.0","id":1,"result":{"content":[{"type":"text","text":"echo: p1"}],"isError":false}}

Phase 1 call #3: HTTP 200, body=event: message
    data: {"jsonrpc":"2.0","id":1,"result":{"content":[{"type":"text","text":"echo: p1"}],"isError":false}}

Phase 1 #4 (throttle): HTTP 200, body={"jsonrpc":"2.0","id":1,"result":{"content":[{"type":"text","text":"rate limit exceeded (retry after 59s; limit 3, remaining 0)"}],"isError":true}}
Route policy phase 1: policy at gen 1: ancestor gateway.networking.k8s.io/Gateway conf-tp in conf-tp-gw; Accepted=True reason=Valid gen=1 (Policy accepted); Attached=True reason=Attached gen=1 (Attached to all targets)
```

**Phase 2 — Gateway Override limit 5:**
```
Phase 2: Gateway Override limit 5 (recreate route policy for fresh bucket)
Phase 2 call #1: HTTP 200, body=event: message
    data: {"jsonrpc":"2.0","id":1,"result":{"content":[{"type":"text","text":"echo: p2"}],"isError":false}}

Phase 2 call #2: HTTP 200, body=event: message
    data: {"jsonrpc":"2.0","id":1,"result":{"content":[{"type":"text","text":"echo: p2"}],"isError":false}}

Phase 2 call #3: HTTP 200, body=event: message
    data: {"jsonrpc":"2.0","id":1,"result":{"content":[{"type":"text","text":"echo: p2"}],"isError":false}}

Phase 2 call #4: HTTP 200, body=event: message
    data: {"jsonrpc":"2.0","id":1,"result":{"content":[{"type":"text","text":"echo: p2"}],"isError":false}}

Phase 2 call #5: HTTP 200, body=event: message
    data: {"jsonrpc":"2.0","id":1,"result":{"content":[{"type":"text","text":"echo: p2"}],"isError":false}}

Phase 2 #6 (throttle): HTTP 200, body={"jsonrpc":"2.0","id":1,"result":{"content":[{"type":"text","text":"rate limit exceeded (retry after 59s; limit 5, remaining 0)"}],"isError":true}}
Route policy phase 2: policy at gen 1: ancestor gateway.networking.k8s.io/Gateway conf-tp in conf-tp-gw; Accepted=True reason=Valid gen=1 (Policy accepted); Attached=True reason=Attached gen=1 (Attached to all targets)
```

**Phase 3 — Remove Override, route limit resumes:**
```
Phase 3: Remove Override (recreate route policy for fresh bucket)
Phase 3 call #1: HTTP 200, body=event: message
    data: {"jsonrpc":"2.0","id":1,"result":{"content":[{"type":"text","text":"echo: p3"}],"isError":false}}

Phase 3 call #2: HTTP 200, body=event: message
    data: {"jsonrpc":"2.0","id":1,"result":{"content":[{"type":"text","text":"echo: p3"}],"isError":false}}

Phase 3 call #3: HTTP 200, body=event: message
    data: {"jsonrpc":"2.0","id":1,"result":{"content":[{"type":"text","text":"echo: p3"}],"isError":false}}

Phase 3 #4 (throttle): HTTP 200, body={"jsonrpc":"2.0","id":1,"result":{"content":[{"type":"text","text":"rate limit exceeded (retry after 59s; limit 3, remaining 0)"}],"isError":true}}
Route policy phase 3: policy at gen 1: ancestor gateway.networking.k8s.io/Gateway conf-tp in conf-tp-gw; Accepted=True reason=Valid gen=1 (Policy accepted); Attached=True reason=Attached gen=1 (Attached to all targets)
```

**Verdict:** PASS

## Finding: static.port required

The AgentgatewayBackend CRD requires `static.port` when using `static.host`:

```
spec.mcp.targets[0].static.port: Required value
```

## Limits

- One run, one replica, this fixture only.
- Not tested: other agentgateway versions, HA configurations, multi-namespace scenarios.
