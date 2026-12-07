# Tool Policy Gating Measurements — agentgateway 1.8.1

Design 30 (native tool policy) rests on five claims about agentgateway's
MCP authorization and rate-limiting behaviour. This document records the
measurements made **before any operator code is written**, using hand-authored
objects only.

## Environment

- **agentgateway**: `cr.agentgateway.dev/agentgateway:v1.8.1`
- **cluster**: k3d conformance cluster via `hack/conformance-cluster.sh`
- **proxy replicas**: 1 (default)
- **runs**: 1 (single measurement pass)
- **fixture**: `test/mcpserver` (stateless MCP server with two tools: `echo_text` and `delete_everything`)

**Fixture shape (design 30 requirement):** ONE admin Backend IN THE GATEWAY
NAMESPACE with ONE `static.host` target. Routes and policies in the same
namespace. Listener uses `from: Same`.

## Verdict Table

| Gate | Claim | Result |
|------|-------|--------|
| G1 | Route-attached `backend.mcp.authorization` controls tool access | **PASS** |
| G2 | Policies can attach to backendless routes (staging) | **PASS** |
| G3 | `Require` is cumulative with inherited `Allow` | **PASS** |
| G4 | `traffic.rateLimit.conditional` throttles tools/call | **PASS** |
| G5 | Gateway-level Override replaces route traffic policy | **PASS** |

## Static Target Finding

**Static targets require a `port` field.** The CRD rejects:
```
spec.mcp.targets[0].static.port: Required value
```

The correct shape is:
```yaml
spec:
  mcp:
    sessionRouting: Stateless
    targets:
    - name: mcpserver
      static:
        host: conf-tp-mcpserver.conf-tp-gw.svc.cluster.local
        port: 8080
```

The `appProtocol: agentgateway.dev/mcp` observation from previous testing
applies to selector-based targets, not static targets.

## Raw Test Output (trimmed)

```
=== RUN   TestSliceToolPolicyG1RouteAttachedAuthorization
    tool_policy_cluster_test.go:366: MCP server image: conf-tp-mcpserver:633446-92953
    tool_policy_cluster_test.go:414: Baseline Route A tools/list: map[delete_everything:true echo_text:true]
    tool_policy_cluster_test.go:454: Policy A: map[Accepted:True Attached:True], ancestor: map[group:gateway.networking.k8s.io kind:Gateway name:conf-tp namespace:conf-tp-gw]
    tool_policy_cluster_test.go:455: Policy B: map[Accepted:True Attached:True], ancestor: map[group:gateway.networking.k8s.io kind:Gateway name:conf-tp namespace:conf-tp-gw]
    tool_policy_cluster_test.go:479: Route A tools/list (with policy): map[echo_text:true]
    tool_policy_cluster_test.go:492: Route A tools/call echo_text: HTTP 200, body=event: message
        data: {"jsonrpc":"2.0","id":1,"result":{"content":[{"type":"text","text":"echo: test"}],"isError":false}}
    tool_policy_cluster_test.go:505: Route A tools/call delete_everything: HTTP 400, body={"jsonrpc":"2.0","id":1,"error":{"code":-32602,"message":"unknown resource"}}
    [...]
    tool_policy_cluster_test.go:563: After mutation, Route A tools/call delete_everything: HTTP 200, body=event: message
        data: {"jsonrpc":"2.0","id":1,"result":{"content":[{"type":"text","text":"deleted nothing, as promised"}],"isError":false}}
    tool_policy_cluster_test.go:573: G1 PASS: route-attached backend.mcp.authorization IS enforced
--- PASS: TestSliceToolPolicyG1RouteAttachedAuthorization (13.08s)

=== RUN   TestSliceToolPolicyG2Staging
    tool_policy_cluster_test.go:611: Backendless route status: map[Accepted:True ResolvedRefs:True], reason: Accepted
    tool_policy_cluster_test.go:642: Policy on backendless route: map[Accepted:True Attached:True]
    tool_policy_cluster_test.go:672: After backend added, tools/list: map[echo_text:true]
    tool_policy_cluster_test.go:684: G2 PASS: staging pattern works
--- PASS: TestSliceToolPolicyG2Staging (9.32s)

=== RUN   TestSliceToolPolicyG3RequireVsInheritedAllow
    tool_policy_cluster_test.go:763: Control route before Gateway Allow: map[delete_everything:true echo_text:true]
    tool_policy_cluster_test.go:792: Control route after Gateway Allow: map[delete_everything:true echo_text:true]
    tool_policy_cluster_test.go:801: Test route after Gateway Allow, delete_everything: HTTP 400, body={"jsonrpc":"2.0","id":1,"error":{"code":-32602,"message":"unknown resource"}}
    tool_policy_cluster_test.go:836: Override correctly rejected: The AgentgatewayPolicy "g3-override-pw1" is invalid: spec: Invalid value: "object": strategy.inheritance may only be set on traffic policies
    tool_policy_cluster_test.go:839: G3 PASS: Require is cumulative; Override rejected on MCP auth
--- PASS: TestSliceToolPolicyG3RequireVsInheritedAllow (11.64s)

=== RUN   TestSliceToolPolicyG4RateLimit
    tool_policy_cluster_test.go:897: Phase 1: MCP setup under active limiter
    tool_policy_cluster_test.go:907: initialize: HTTP 200
    tool_policy_cluster_test.go:913: notifications/initialized: HTTP 500
    tool_policy_cluster_test.go:916: tools/list: HTTP 200
    tool_policy_cluster_test.go:924: tools/call #1: HTTP 200, success=true, rateLimited=false
    tool_policy_cluster_test.go:924: tools/call #2: HTTP 200, success=true, rateLimited=false
    tool_policy_cluster_test.go:924: tools/call #3: HTTP 200, success=true, rateLimited=false
    tool_policy_cluster_test.go:924: tools/call #4: HTTP 200, success=true, rateLimited=false
    tool_policy_cluster_test.go:924: tools/call #5: HTTP 200, success=true, rateLimited=false
    tool_policy_cluster_test.go:940: tools/call #6 (throttle): HTTP 200, body={"jsonrpc":"2.0","id":1,"result":{"content":[{"type":"text","text":"rate limit exceeded (retry after 59s; limit 5, remaining 0)"}],"isError":true}}
    tool_policy_cluster_test.go:952: Phase 2a: Exhaust A then B
    tool_policy_cluster_test.go:973: Route A exhausted: throttle={"jsonrpc":"2.0","id":1,"result":{"content":[{"type":"text","text":"rate limit exceeded (retry after 59s; limit 5, remaining 0)"}],"isError":true}}
    [...]
    tool_policy_cluster_test.go:1046: Pod 1 exhausted: throttle={"jsonrpc":"2.0","id":1,"result":{"content":[{"type":"text","text":"rate limit exceeded (retry after 59s; limit 5, remaining 0)"}],"isError":true}}
    tool_policy_cluster_test.go:1086: G4 PASS: rate limit enforced correctly
--- PASS: TestSliceToolPolicyG4RateLimit (26.45s)

=== RUN   TestSliceToolPolicyG5TrafficOverride
    tool_policy_cluster_test.go:1145: Phase 1: Route limit 3
    tool_policy_cluster_test.go:1163: Phase 1: Route limit 3 enforced (4th throttled)
    tool_policy_cluster_test.go:1172: Phase 2: Gateway Override limit 5
    tool_policy_cluster_test.go:1222: Phase 2: Override limit 5 enforced (6th throttled)
    tool_policy_cluster_test.go:1229: Phase 2: Route policy g5-pol-p2-pw1 remains Attached=True
    tool_policy_cluster_test.go:1232: Phase 3: Remove Override
    tool_policy_cluster_test.go:1256: Phase 3: Route limit 3 resumes after Override removed
    tool_policy_cluster_test.go:1273: G5 PASS: Override replaces route limiter; route policy stays Attached=True
--- PASS: TestSliceToolPolicyG5TrafficOverride (21.59s)
```

## Detailed Findings

### G1: Route-attached authorization

**Assertions verified:**
1. Baseline: Both tools visible without policy
2. Route A (Require echo_text): `tools/list` returns `map[echo_text:true]`
3. Route A: `tools/call echo_text` returns `{"result":{"content":[{"text":"echo: test"}]}}`
4. Route A: `tools/call delete_everything` returns `{"error":{"code":-32602,"message":"unknown resource"}}`
5. Route B (Require delete_everything): mirror behavior
6. **Mutation**: Removing policy A makes `delete_everything` CALLABLE (call transition, not just list)

**Key response shapes:**
- Allowed call: `{"result":{"content":[{"type":"text","text":"echo: test"}],"isError":false}}`
- Refused call: `{"error":{"code":-32602,"message":"unknown resource"}}`

### G2: Staging (backendless routes)

**Assertions verified:**
1. Backendless route status: `Accepted=True` (reason `Accepted`), `ResolvedRefs=True`
2. Policy on backendless route: `Accepted=True`, `Attached=True` BEFORE backend added
3. After backend added: `tools/list` returns non-empty filtered list `map[echo_text:true]`

### G3: Require vs inherited Allow

**Assertions verified:**
1. Control route (no policy): Gateway-level Allow doesn't change behavior (both tools visible)
2. Test route (Require echo_text): `delete_everything` STILL refused with Gateway Allow present
3. CRD rejects Override on MCP authorization: `"strategy.inheritance may only be set on traffic policies"`

**Control route purpose:** Proves Gateway-level Allow policy is LIVE (would change a route without its own Require).

### G4: Rate limit on tools/call

**Assertions verified:**
1. MCP setup (`initialize`, `notifications/initialized`, `tools/list`) does NOT debit (full 5-call budget remains)
2. Five successful `tools/call` (HTTP 200, no isError)
3. 6th throttled: HTTP 200 with `{"result":{"isError":true,"content":[{"text":"rate limit exceeded (retry after 59s; limit 5, remaining 0)"}]}}`
4. **Exhaust A then B:** Route A throttled, Route B has independent budget
5. **Exhaust B then A:** Reverse order same behavior
6. **Second source Pod:** Pod 1 exhausted (throttle asserted), Pod 2 gets 5 successes + throttle independently
7. **Control (100 requests):** 6 calls all succeed

**Note:** `notifications/initialized` returns HTTP 500 (stateless server doesn't track sessions), but does not debit.

### G5: Traffic Override

**Assertions verified:**
1. Route limit 3: 3 succeed, 4th throttled (fresh bucket)
2. Gateway Override limit 5: 5 succeed beyond route limit, 6th throttled (fresh bucket)
3. Route policy remains `Attached=True` throughout
4. After Override removed: route limit 3 resumes (fresh bucket)

**Limits used:** Route 3 → Override 5 → Removed → Route 3

## Test File

`test/conformance/tool_policy_cluster_test.go` (build tag: `cluster`)

Run with:
```bash
make conformance-cluster  # provisions cluster, runs tests, tears down
```

Or manually with a private kubeconfig:
```bash
export KUBECONFIG=/path/to/private/kubeconfig
export CONF_SLICE_AGW_VERSION=1.8.1
export CONF_MCP_IMAGE=conf-tp-mcpserver:your-tag
go test -tags cluster ./test/conformance/... -run '^TestSlice' -v
```

## Scope and Limitations

These measurements are scoped to:
- This fixture (stateless MCP server with two tools)
- agentgateway 1.8.1 on k3d
- Single run (not statistical)
- Static target backends (not selector)

The conclusions do not extend beyond this configuration without re-measurement.
