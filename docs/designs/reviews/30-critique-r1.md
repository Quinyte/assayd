# Design 30 critique round 1

**Verdict:** REVISE (4 BLOCKER, 5 MAJOR, 2 MINOR)

Round 1 of the native tool policy design identified fundamental issues with destination authority, object validity, and test coverage.

## Findings

1. **BLOCKER:** the design silently picks `spec.tools[0]` when multiple bindings exist, never refusing or reporting. A later change could silently change which binding wins.

2. **BLOCKER:** "Target resolution" names Connector and MCPServer, but no control plane resolves them and both are unbuilt. The destination is a string the author chose, not an administrator-approved object.

3. **BLOCKER:** the 1.8.1 path is invalid. `AgentgatewayBackend.spec.mcp.authorization` exists only when `spec.mcp` is set; `spec.mcp` and `spec.static` are mutually exclusive. The design puts the allowlist on a static backend, which the CRD refuses.

4. **BLOCKER:** the rate limit targets the Backend via `targetRefs`, but `traffic.rateLimit` can only target Gateways, ListenerSets, HTTPRoutes, GRPCRoutes or InferencePools — not Backends.

5. **MAJOR:** the design claims the objects are owned by the Agent via `ownerReferences`, but cross-namespace owner references are not supported.

6. **MAJOR:** #176's two gaps are not closed. The Backend admission reservation is for run namespaces, but tool backends live in the tools namespace. A toolRouteWriter can still publish a static backend in the tools namespace naming an Agent's Service.

7. **MAJOR:** "Attached=True is trusted without a request through the backend" — but the allowlist filters at the MCP level, not at attachment. `Attached=True` says the policy attached, not that the allowlist works.

8. **MAJOR:** no test row for the admission refusal of >1 binding, no row for the allowlist actually filtering (not just trusting status), no row for rate limit boundary.

9. **MAJOR:** nothing in the design classifies the new `ToolBinding` fields as minting fields in the revision projection.

10. **MINOR:** the status section conflates `ToolPolicyApplied` with `GovernanceSkipped`, which the design says it does not touch.

11. **MINOR:** ~1200 words is not one page.
