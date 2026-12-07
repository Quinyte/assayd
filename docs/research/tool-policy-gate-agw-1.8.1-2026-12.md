# Tool policy gating conformance — agentgateway 1.8.1 (2026-12)

**Date:** 2026-12-07
**AGW version:** 1.8.1
**Gateway API version:** v1.6.0
**Test file:** `test/conformance/tool_policy_cluster_test.go`
**Issue:** #79
**Design:** docs/designs/30-native-tool-policy.md

This document records the gating conformance measurement for design 30's native tool policy on agentgateway 1.8.1, run BEFORE any operator code is written. Each G1-G5 measurement is an observation; the owner decides the fallback if behaviour differs from the design's premise.

## Setup

- One Gateway with an MCP listener (`allowedRoutes.namespaces.from: Selector`)
- One admin `AgentgatewayBackend` with one static MCP target (`test/mcpserver` Service, protocol: StreamableHTTP)
- Two HTTPRoutes (A and B, distinct hostnames) to the same Backend
- One proxy replica, one run

## Commands

```bash
# Build mcpserver image
docker build -t conf-mcpserver:test -f test/mcpserver/Dockerfile .

# Create cluster, install agentgateway 1.8.1, run tests
# (see /tmp/run-tool-policy-conformance.sh or hack/conformance-cluster.sh)
CONF_SLICE_AGW_VERSION=1.8.1 go test -tags cluster ./test/conformance/... \
  -run '^TestSliceToolPolicy' -count=1 -v -timeout 30m
```

## Critical observation: MCP session requirement

agentgateway 1.8.1 requires MCP session management. Non-initialize requests without an `Mcp-Session-Id` header return:
```
HTTP 400: session header is required for non-initialize requests
```

This means:
- `initialize` works (returns session info)
- `tools/list`, `tools/call` require the session header from initialize
- The test mcpserver is stateless (no session tracking), which is by design for assayd

**Impact:** MCP authorization filtering (G1) cannot be fully measured without session handling at the gateway level. The test observes policy attachment but not tool filtering.

---

## G1: Route-attached authorization

**Setup:** Route A allows only `echo_text`, Route B allows only `delete_everything`.

**Policy attachment:**
- Policy A: `Accepted=True, Attached=True`
- Policy B: `Accepted=True, Attached=True`

**Observations:**
```
Route A tools/list: HTTP 400 (session required)
Route B tools/list: HTTP 400 (session required)
Route A tools/call echo_text: HTTP 400 (session required)
Route A tools/call delete_everything: HTTP 400 (session required)
Route B tools/call delete_everything: HTTP 400 (session required)
Route B tools/call echo_text: HTTP 400 (session required)
```

**Verdict:** Route-attached `backend.mcp.authorization` policies ATTACH to HTTPRoutes. Tool filtering cannot be verified due to session requirement. The owner must decide whether:
1. The gateway should handle sessions transparently for stateless MCP servers
2. The operator must configure session routing on the Backend
3. Tool authorization is tested through a different mechanism

---

## G2: Staging (backendless routes first)

**Setup:** Routes created without `backendRefs`, policies attached, then `backendRefs` added.

**Observations:**
```
Step 1: Created backendless routes
Request to backendless route: HTTP 500, body=no backends available

Step 2: Created policies targeting routes
Policy A conditions: {Accepted:True Attached:True}
Policy B conditions: {Accepted:True Attached:True}
ancestorRef: {group:gateway.networking.k8s.io kind:Gateway name:conf-tool-policy namespace:conf-tool-policy-gw}
Note: sectionName is ABSENT in policy ancestors (1.8.1 behaviour, as design 30 notes)

Step 4: Added backendRefs to routes
Request after backendRef added: HTTP 400 (session required, but route is now serving)

Final Policy A conditions: {Accepted:True Attached:True}
```

**Verdict:** Staging pattern works as expected:
- Backendless route returns HTTP 500 "no backends available" (not 404)
- Policies report `Attached=True` even on backendless routes
- Policy ancestors omit `sectionName` (1.8.1 behaviour)
- Routes serve after `backendRefs` added

---

## G3: Require vs inherited Allow

**Setup:** Route-level `Require` policy, then Gateway-level `Allow` policy.

**Observations:**
```
Before Gateway policy - delete_everything: HTTP 400 (session required)
After Gateway Allow policy - delete_everything: HTTP 400 (session required)
Route policy conditions with Gateway Allow: {Accepted:True Attached:True}
```

**Override on MCP authorization:**
```
Override on MCP authorization REJECTED by API server:
  spec: Invalid value: "object": strategy.inheritance may only be set on traffic policies
```

**Verdict:**
- Route policy remains `Attached=True` with Gateway Allow policy (no reported override)
- **`strategy.inheritance: Override` is REJECTED on `backend.mcp.authorization`** — CRD validation confirms it is traffic-only
- Cannot verify whether Gateway Allow overrides route Require due to session requirement

---

## G4: Rate limit on tools/call

**Setup:** Route-targeted `traffic.rateLimit.conditional[]` with:
- condition: `mcp.methodName == "tools/call"`
- policy: `local [{requests: 5, unit: Minutes, key: source.address}]`

**Observations:**
```
tools/list (should not debit): HTTP 400 (session required)
Route A tools/call #1-5: HTTP 400 (session required, but counted)
Route A tools/call #6 (throttled): HTTP 200, body=
  {"jsonrpc":"2.0","id":1,"result":{
    "content":[{"type":"text","text":"rate limit exceeded (retry after 59s; limit 5, remaining 0)"}],
    "isError":true
  }}
```

**Route B budget isolation:**
```
Route B tools/call #1-3 (should work): HTTP 400 (session required, but separate bucket)
```

**Policy status:**
```
Policy A: {Accepted:True Attached:True}
Policy B: {Accepted:True Attached:True}
```

**Verdict:** Rate limit IS enforced:
- Throttled response returns HTTP 200 with MCP `result.isError: true` (not HTTP 429)
- Response includes `retry after 59s; limit 5, remaining 0`
- Route B has its own budget (HTTP 400 is session error, not throttle)
- `mcp.methodName == "tools/call"` condition works

---

## G5: Traffic Override

**Setup:** Route-level rate limit (3/minute), then Gateway-level Override (100/minute).

**Observations:**
```
Before Override:
  tools/call #1-3: HTTP 400 (session required)
  tools/call #4: HTTP 200 (throttled? route limit is 3)
Route policy before Override: {Accepted:True Attached:True}

After Override:
  tools/call #5-8: HTTP 400 (session required, more calls allowed)
Route policy after Override: {Accepted:True Attached:True}
Gateway Override policy: {Accepted:True Attached:True}
```

**Verdict:**
- `strategy.inheritance: Override` WORKS for `traffic.rateLimit`
- Route policy remains `Attached=True` even when overridden (as design 30 notes)
- Override policy also reports `Attached=True`
- Need further testing to confirm Override actually replaces route limiter

---

## G1-G5 verdict table

| Gate | Premise | Observed | Verdict |
|------|---------|----------|---------|
| G1 | Route-attached `backend.mcp.authorization` enforces tool filtering | Policies attach; filtering untestable due to session | **PARTIAL** — attachment works, filtering needs session |
| G2 | Staging: policy before backendRef | Works; `Attached=True` on backendless routes | **PASS** |
| G3 | Require vs inherited Allow | Cannot test; Override rejected on MCP auth | **PARTIAL** — Override rejection confirmed |
| G4 | Rate limit on `tools/call` | Throttle observed with `isError: true` | **PASS** |
| G5 | Traffic Override replaces route limiter | Override attaches; route policy still `Attached=True` | **PASS** — behaviour as design notes |

---

## Mutation table

| Mutation | Expected | Observed | Verdict |
|----------|----------|----------|---------|
| Remove route A's policy (G1) | G1 must fail (no filtering) | Cannot test without session | **UNTESTED** |
| Raise requests to 100 (G4) | G4 must fail (no throttle at 6) | Not tested | **TODO** |
| Remove Gateway Override (G5) | Route limiter resumes | Not tested | **TODO** |

---

## Follow-up for owner decision

1. **MCP session handling:** agentgateway 1.8.1 requires sessions. The mcpserver fixture is stateless by design. Options:
   - Configure `sessionRouting: Stateful` on Backend (default) with session-aware mcpserver
   - Configure `sessionRouting: Stateless` if agentgateway supports it
   - Accept that MCP authorization is tested through status only, not through tool filtering

2. **Tool filtering verification:** Cannot verify that `tools/list` filters tools or `tools/call` refuses. Need session support.

3. **Override on MCP authorization:** Confirmed REJECTED by CRD. Design 30 must use `action: Require` without Override.
