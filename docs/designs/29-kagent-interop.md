# Design 29: kagent interop — scope decision for v0.6

- **Status**: not approved — scope decided: option (A), chosen by the owner on 2026-12-07 (#84), after two critique rounds (ADR-0036). The human's approvals, by design and part, are listed in `docs/designs/README.md`.
- **Phase**: P1 · **Size**: S · **Author**: WS-5 agent · **Date**: 2026-12-05

## 1. Facts (pinned to kagent v1.0.1)

**kagent's model** (`docs/architecture/a2a-transports.md` lines 23–60, `configuration-and-compilation.md` at v1.0.1):

- Agents are reached through the shared controller Service (`http://kagent-controller.kagent:8083`), not per-agent Services.
- kagent applies its own authentication and requires `A2A-Version: 1.0`.
- The card advertises JSON-RPC and gRPC — not the HTTP+JSON binding assayd's eval controller uses.

**assayd today:** `spec.external` returns `Ready=False/ExternalRegistrationUnimplemented`. The eval controller skips Agents without `spec.runtime`. `HTTPRoute.backendRefs` renders a revision Service reference, not an external URL.

**Therefore:** assayd cannot gate a kagent-managed agent in v0.6. kagent selects its latest successful revision for new sessions; evaluating the live endpoint does not bind a verdict to a served revision.

## 2. Options

### (A) Governance-only guide (recommended)

One manually configured, route-scoped JSON-RPC example — no new assayd code:

- An administrator-authored `HTTPRoute` on the chart's existing `tools` listener (not `http`, which admission reserves for the operator per `charts/assayd/templates/admission.yaml:161–169`), written by an identity in `admission.toolRouteWriters`, with a non-serving hostname, matching only the named kagent agent's JSON-RPC path (`/agents/{namespace}/{name}`), targeting kagent's shared controller Service via a `ReferenceGrant` from the kagent namespace.
- An administrator-authored `AgentgatewayPolicy` for API-key authentication + group authorization on that route.
- The example holds a valid upstream identity fixed (kagent's own authentication is upstream of the gateway policy).

**Stated plainly:** nothing gates kagent revisions; direct access to kagent's controller is outside the policy.

**Test row** (on a cluster with real kagent v1.0.1): the allowed key returns a completed `SendMessage` task with the fixture's expected output; anonymous → `401`; wrong group → `403`. Mutation checks: (1) remove group authorization → wrong-group key succeeds, anonymous still `401`; (2) then remove API-key authentication → anonymous (still valid upstream) succeeds.

### (B) Defer the kagent guide

Defer WS-5's kagent guide until revision gating of external agents is in scope. The agentgateway guide (WS-5's second deliverable) stays in scope either way.

## 3. Owner decision

**Decided 2026-12-07: option (A).** The owner chose the recommended option. Roadmap §1's "It is also meant to gate agents that other runtimes run, such as kagent" is replaced with the governance-only scope, and §2.7 and WS-5 are updated to match: the guide shows gateway governance of one kagent agent's route, says plainly that nothing gates kagent revisions, and carries the test row above. Option (B) was not taken.

## A1 (2026-12-24, #340) — the test row measured again on kagent v1.1.1

§1's facts and §2's test row were pinned to kagent v1.0.1. The guide now targets v1.1.1, so both were checked again.

**§1 still holds at v1.1.1.** `docs/architecture/a2a-transports.md` serves both transports on the controller's API listener, port 8083 by default (lines 3–4), advertises JSON-RPC then gRPC (line 43), and asks for `A2A-Version: 1.0`, answering other versions with `-32009` (lines 73–76). HTTP+JSON is still not advertised. §1's own line range, 23–60, is the v1.0.1 file's. `configuration-and-compilation.md` still selects the latest successful revision for new sessions (lines 578–585), so the decision in §3 stands: assayd cannot bind a verdict to the revision kagent serves.

**§2's test row passed on v1.1.1**, on Kubernetes v1.35.0 and v1.37.0: `200` with the fixture's output, `401`, `403`; then, with group authorization removed, `200` for the wrong group and `401` with no key; then `200` with no policy. The guide records the run.

**What the run found wrong in the guide.** The wrong-group check sent no key, so as published it read `401` and could never read `403`. It now sends the wrong group's key.
