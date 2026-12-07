# Design 30: Native tool policy (tool allowlist and rate limit)

- **Status**: not approved — failed two critique rounds (ADR-0036); scope cut: #79 deferred out of v0.6, #176 ships alone. The human's approvals, by design and part, are listed in `docs/designs/README.md`.
- **Phase**: P1 · **Size**: S · **Author**: WS-2b · **Date**: 2026-12 · **Issues**: #79, #176

## What was attempted

The operator would emit native agentgateway objects — an `HTTPRoute`, `AgentgatewayBackend` and `AgentgatewayPolicy` — to compile `spec.tools` into a tool allowlist and rate limit for the serving revision. The gateway's `Accepted`/`Attached` status would be reported without probing. #176's admission gaps would be closed in the same change.

## Why it failed

- **No destination authority.** Agent-author-chosen `ToolTarget {host, port}` recreates #176 through the operator: the author picks the destination, and the operator writes the Backend that reaches it. The control plane (Connector/MCPServer) is unbuilt; no administrator-owned object governs what destinations are allowed.
- **Invalid 1.8.1 objects.** `spec.policies.mcp` requires `spec.mcp`, which is mutually exclusive with `spec.static`. The rate-limit policy targeted the Backend, not an HTTPRoute. `targetRefs[].group` was omitted.
- **#176 stayed open.** The Backend admission reservation covered run namespaces only; a `toolRouteWriter` could still create a backend in the tools namespace reaching an Agent's Service.
- **Route attachment and hostname collision.** The `tools` listener uses `from: Same`, so run-namespace routes cannot attach. Same-named Agents in different namespaces would share the hostname.
- **No immutable revision intent.** The revision material schema was not updated; cleanup on binding removal or gateway-disable was unspecified.
- **Status misreports.** A missing rate-limiter read healthy; `PartiallyValid` and StatusSummary handling were wrong.

## What the next attempt must settle

1. **Destination authority and revocation.** An administrator-owned destination object (e.g. a cluster-scoped allowlist or a namespaced ref with ReferenceGrant) whose targets resolve to run namespaces. Revision Services and control-plane resolution are refused until built.
2. **Valid 1.8.1 MCP and rate objects.** Use `spec.mcp.targets[]` with `static {host, port, path, protocol}`, inline allowlist at `spec.mcp.authorization` or Backend-targeted Policy; rate limit as route-targeted `traffic.rateLimit.conditional`; throttling returns MCP `result.isError` (HTTP 200), not 429.
3. **A reachable, namespace-unique endpoint.** How the client learns the hostname, and how same-named Agents in different namespaces are distinguished. The route must attach to a listener the run namespace can reach.
4. **Immutable revision intent in material.** Classify new fields, ordered teardown on binding removal, gateway-disable and Agent deletion.
5. **Truthful status.** Healthy only when Backend `Accepted=True/Valid` at current generation AND any Policy `Accepted=True/Valid` AND `Attached=True` on the Gateway ancestor (not StatusSummary).
6. **Mutation-sensitive tests.** Destination refusal, revocation, held → promoted → pinned intent, cleanup, stale/partial status.

## Open questions (reframed)

| # | Question |
|---|----------|
| **Q1** | The endpoint policy is NOT caller isolation. Held or retained revisions share the same Backend, and direct ungoverned egress to the destination remains possible from any Pod. Is this acceptable for v0.6, or must the design add caller identity (JWT/mTLS) or NetworkPolicy? |
| **Q2** | The rate-limit key `source.address` is the downstream IP per proxy; a NAT or load balancer collapses distinct callers. Accept this bound? |
| **Q3** | Should `extraOperators` be allowed to choose gateway destinations, or only the operator ServiceAccount? |

## Scope cut

#79 is deferred out of v0.6. #176 ships alone as a separate PR, adding the admission rules only. The e2e keeps its hand-authored allowlists.
