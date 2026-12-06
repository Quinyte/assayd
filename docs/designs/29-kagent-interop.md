# Design 29: kagent interop — scope decision for v0.6

- **Status**: proposed · awaiting the owner's decision · The human's approvals, by design and part, are listed in `docs/designs/README.md`.
- **Phase**: P1 · **Size**: S · **Author**: WS-5 agent · **Date**: 2026-12-05

## 1. Facts (pinned to kagent v1.0.1)

**kagent's model** (sources: `docs/architecture/a2a-transports.md`, `docs/architecture/configuration-and-compilation.md` at tag v1.0.1):

- CRDs serve `api.kagent.dev/v1alpha3`. Agents are reached through the shared controller Service (`http://kagent-controller.kagent:8083`), not per-agent Services.
- Cards and JSON-RPC are served under kagent's controller authentication at `/agents/{namespace}/{name}/.well-known/agent-card.json` and `/agents/{namespace}/{name}`.
- The card advertises **JSON-RPC and gRPC** interfaces — not the HTTP+JSON binding assayd's eval controller uses (design 16 §1.1).
- BYO agents require private A2A gRPC + kagent TaskStore contract, not assayd's card + HTTP+JSON.

**assayd today:**

- `spec.external` returns `Ready=False`, reason `ExternalRegistrationUnimplemented` (`internal/controller/agent_controller.go:1351`).
- The eval controller skips Agents without `spec.runtime` (`internal/controller/evalcontroller.go:216`).
- `HTTPRoute.backendRefs` renders a revision Service reference, not an HTTPS URL (`internal/controller/httproute.go:194–205`).

**Therefore:** assayd cannot gate a kagent-managed agent in v0.6. kagent selects its latest successful revision for new sessions, so evaluating its live endpoint and flipping a route does not bind a verdict to the served revision. Running a BYO kagent image under `spec.runtime` would be a port, not interop — the contracts differ.

## 2. Options

### (A) Governance-only guide (recommended)

Cut WS-5 to a guide using **existing** gateway configuration — no new assayd code:

- Put a kagent agent behind agentgateway with an administrator-authored `HTTPRoute` + API-key policy.
- State plainly: nothing gates its revisions; direct access to kagent's controller is outside the policy.
- Roadmap §2.7 and WS-5 text change to: "governance guide; gating kagent agents is out of v0.6 scope."

**Test row:** on a cluster you create, a real pinned kagent agent reachable through the gateway with the configured policy. Assert: a completed task/result (JSON-RPC `result`, not just HTTP 200); `401` anonymous; `403` wrong group — each attributed to the policy. Mutation-checked.

### (B) Defer WS-5 entirely

Defer until revision gating of external agents is in scope. That requires a new design: authorized external backend, protected run-namespace lifecycle (ADR-0031 decision 3), policy verification before publication, an evaluator for kagent's JSON-RPC binding.

### (C) Build spec.external policy-layer routing in v0.6

Build authorized backend, run-namespace lifecycle, bounded card fetch, policy verification before publication. Larger than WS-5 assumed; needs explicit owner approval.

## 3. Recommendation

**(A).** It delivers the interop story v0.6 promised — a kagent agent behind assayd's gateway, with authentication — without new runtime code or scope expansion. The limitation (no gate) is stated, not hidden.

---

**The owner decides.**
