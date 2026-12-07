# Design 30 critique round 2

**Verdict:** FAIL. Second and final round under ADR-0036, so the scope is cut: #79 deferred out of v0.6, #176 ships alone.

## Findings

1. **BLOCKER:** Agent-author-chosen `ToolTarget {host, port}` recreates #176 through the operator. The Agent author picks the destination, and the operator writes the Backend that reaches it. No administrator-owned destination authority exists; the control plane the design defers to is unbuilt. The gap is moved, not closed.

2. **BLOCKER:** the MCP Backend is invalid. `spec.policies.mcp` requires `spec.mcp`, which is mutually exclusive with `spec.static`. The design puts a static `{host, port}` destination with an inline `spec.policies.mcp.authorization` allowlist. Use `spec.mcp.targets[]` for a named target with `static {host, port, path, protocol}`, then inline the allowlist there or target the Backend with a separate Policy.

3. **BLOCKER:** #176 stays open in the tools namespace. The admission reservation covers run namespaces only. A `toolRouteWriter` can still create an `AgentgatewayBackend` in the tools namespace whose `spec.static.host` reaches an Agent's Service, bypassing `-auth`.

4. **MAJOR:** `targetRefs[].group` is required when targeting a non-core-API kind. The design omits it for `AgentgatewayBackend`.

5. **MAJOR:** run-namespace routes can't attach to the `tools` listener. The chart's `tools` listener uses `allowedRoutes.namespaces.from: Same` (the Gateway's namespace), not `Selector`. A route in a run namespace cannot attach. Same-named Agents in different namespaces share the hostname `<agent>.tools.<suffix>`.

6. **MAJOR:** material stores no tool intent. The revision projection is told to classify new fields, but the material schema (`internal/revision/material.go`) is not updated. Finalizer and gateway-disable cleanup are unspecified.

7. **MAJOR:** status misreports. A missing rate-limiter Policy reads healthy (Backend alone suffices). `PartiallyValid` is a Gateway reason, not an operator one. The synthetic StatusSummary ancestor is explicitly excluded, but the check for the Gateway ancestor is not specified.

8. **MAJOR:** the test matrix misses: destination refusal (no admin authority) and revocation (admin removes destination while in use); held → promoted → pinned intent propagation; cleanup on binding removal or gateway disable; stale/partial status transitions with their mutations.

9. **MINOR:** 1356 words is not one page (~900 target).

## The scope cut

Design 30 failed two critique rounds. Under ADR-0036, the scope is cut:

- **#79 deferred out of v0.6.** Native tool policy objects are not shipped.
- **#176 ships alone** as a separate PR, adding the admission rules only.

The e2e keeps its hand-authored allowlists.
