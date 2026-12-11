# Design 30 critique round 2

**Verdict:** FAIL (3 BLOCKER, 5 MAJOR, 1 MINOR)

Round 2's rewrite addressed some round-1 findings but introduced new structural issues. Under ADR-0036's two-round limit, the scope was cut: #79 deferred out of v0.6, #176 ships alone. The owner overrode this on 2026-12-07.

## Findings

1. **BLOCKER (a):** Agent-author-chosen `ToolTarget {host, port}` recreates #176 through the operator. The Agent author picks the destination, and the operator writes the Backend that reaches it. No administrator-owned destination authority exists; the control plane the design defers to is unbuilt. The gap is moved, not closed.

2. **BLOCKER (b):** the MCP Backend is invalid. `spec.policies.mcp` requires `spec.mcp`, which is mutually exclusive with `spec.static`. The design puts a static `{host, port}` destination with an inline `spec.policies.mcp.authorization` allowlist. Use `spec.mcp.targets[]` for a named target with `static {host, port, path, protocol}`, then inline the allowlist there or target the Backend with a separate Policy.

3. **BLOCKER (c):** #176 stays open in the tools namespace. The admission reservation covers run namespaces only. A `toolRouteWriter` can still create an `AgentgatewayBackend` in the tools namespace whose `spec.static.host` reaches an Agent's Service, bypassing `-auth`.

4. **MAJOR (d):** `targetRefs[].group` is required when targeting a non-core-API kind. The design omits it for `AgentgatewayBackend`. The route's backendRef needs `group: agentgateway.dev`.

5. **MAJOR (e):** run-namespace routes can't attach to the `tools` listener. The chart's `tools` listener uses `allowedRoutes.namespaces.from: Same` (`charts/assayd/templates/gateway.yaml` ~120-128), not `Selector`. A route in a run namespace cannot attach. Same-named Agents in different namespaces share the hostname `<agent>.tools.<suffix>`. How does the client learn the URL (`docs/agent-contract.md` ~78-92)?

6. **MAJOR (f):** `Name` claims resolution that is unbuilt. The name field's validation claims target resolution, but no code implements it.

7. **MAJOR (g):** material stores no tool intent (`internal/controller/material.go` ~82-98). The revision projection is told to classify new fields, but the material schema is not updated. Cleanup on finalizer and on gateway-disable is missing: reconcile returns on a missing Agent (`agent_controller.go` ~375-392).

8. **MAJOR (h):** status misreports. A missing rate-limiter Policy reads healthy (Backend alone suffices). `PartiallyValid` is a Gateway reason, not an operator one. The design relies on the synthetic `StatusSummary` ancestor that it cannot trust.

9. **MINOR (i):** the test matrix misses: destination refusal (no admin authority) and revocation (admin removes destination while in use); held → promoted → pinned intent propagation; cleanup on binding removal or gateway disable; stale/partial status transitions with their mutations; and RBAC setup is not a killing mutation.

10. **MINOR (j):** 1356 words is not one page (~900 target).

## Owner decision (2026-12-07)

The owner overrode ADR-0036's two-round scope cut: "fix the findings in #79 and #176; no release before the important fixes". Round 3 proceeds under this exception.
