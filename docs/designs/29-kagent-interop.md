# Design: kagent interop

- **Status**: draft · not approved · The human's approvals, by design and part, are listed in `docs/designs/README.md`.
- **Phase**: P1 · **Size**: S · **Author**: WS-5 agent · **Date**: 2026-12-05

## 1. Purpose & scope

This design answers how to gate a kagent-managed A2A agent with assayd. It owns the mechanism for interop between the two platforms; it does not own kagent's behaviour or any change to kagent itself.

**What it covers:** mechanism selection, what assayd can and cannot enforce for a kagent-managed agent, the test row that proves it.

**What it does not cover:** kagent internals, identity federation, budget enforcement, tool allowlist compilation (those depend on design 03's unbuilt parts).

## 2. Doctrine & charter gates

- **Plane:** slow (engine) — the Agent reconciler.
- **Socket:** CRD+controller (existing `Agent` CRD, `spec.external`).
- **Pods added:** 0.
- **Stateful deps touched:** none.
- **Primitives used:** Agent only.

## 3. kagent's current model (research summary)

**Source:** Context7, `/kagent-dev/kagent` (Benchmark Score 54.95), documentation retrieved 2026-12-05.

| Concern | kagent today |
|---------|--------------|
| CRDs | `agents.api.kagent.dev/v1alpha3`, `harnesses.api.kagent.dev/v1alpha3`, `agenttemplates.api.kagent.dev/v1alpha3`, `modelconfigs.api.kagent.dev/v1alpha3` |
| Traffic | Public A2A at `/agents/{namespace}/{name}` through kagent's core gateway; private A2A on port 80 to substrate actors |
| Agent Card | `GET /agents/{namespace}/{name}/.well-known/agent-card.json` |
| BYO agent | A `Harness` with an explicit `spec.workload.image` (digest-pinned, `@sha256:`), `spec.workload.command`, implementing private A2A gRPC and `/readyz`. TaskStore contract required. |
| Revisions | kagent compiles each Agent into a substrate actor; `Agent.status.workloadImage` reports the image. Revision identity is kagent's. |
| Service naming | No per-agent Kubernetes Service is exposed; the gateway routes by namespace/name path. |

**Key constraint:** kagent owns revision identity and scheduling. assayd's gate requires assayd to mint revisions (design 02 §3.3), because the gate runs the EvalSuite against a candidate's own Service before promoting it. A kagent-managed agent's Service does not exist in the form design 16 §1.1 expects.

## 4. assayd's current model

| Field | Implemented? |
|-------|--------------|
| `spec.runtime` | Yes — full reconcile, revision identity, gate, gateway policy |
| `spec.external` | No — returns `Ready=False`, reason `ExternalRegistrationUnimplemented` |

`spec.external` today: the reconciler sets `GovernanceSkipped` and exits. No route, no policy, no eval.

## 5. Options

### Option (a): spec.external — policy only, no gate

**Mechanism:** Implement `spec.external` for a kagent-managed endpoint:

1. The user creates an assayd `Agent` with `spec.external.endpoint: https://kagent.example/agents/kagent/my-agent`.
2. assayd fetches the Agent Card from that endpoint (design 02 §3.4, unbuilt).
3. assayd emits an `HTTPRoute` and `<agent>-auth` policy pointing at the external endpoint (design 03 §1.1).
4. assayd reports `GovernanceSkipped=False` once the gateway accepts.

**What is enforced:** API-key authentication at the gateway.

**What is NOT enforced (rule 7):** The gate. Because kagent owns revisions, assayd has no candidate Service to evaluate. A bad revision reaches callers through kagent's own gateway before assayd ever sees it.

**Test row:** envtest or conformance row that creates an external Agent, waits for the route/policy, and measures `401`/`403`/`200` through the gateway.

**Pros:** Smallest mechanism; kagent keeps its runtime.
**Cons:** No gate — assayd's headline value proposition.

### Option (b): spec.runtime — assayd runs the BYO image

**Mechanism:** The user authors in kagent (AgentTemplate, Harness, ModelConfig) but deploys with assayd's `spec.runtime`:

1. Build the BYO image the same way kagent would (`spec.workload.image`, digest-pinned).
2. Create an assayd `Agent` with `spec.runtime.image` pointing at that digest.
3. assayd mints revisions, runs the EvalSuite, promotes blue/green.
4. The agent uses kagent's TaskStore contract (`runtime.control_plane_url`) for task persistence.

**What is enforced:** The gate (design 16 §1.1); API-key authentication (design 03 §1.1).

**What is NOT enforced (rule 7):** kagent's own revision machinery; a user who wants both must reconcile two CRDs.

**Test row:** e2e row on k3d that deploys a BYO-shaped image via assayd, gates it with an EvalSuite, and measures the held/promoted transitions.

**Pros:** Full gate; assayd's value proposition intact.
**Cons:** Two CRDs; image must satisfy both contracts.

### Option (c): report-only binding — no route, no gate

**Mechanism:** assayd's `spec.external` fetches and reports the card but emits no route:

1. The user creates an assayd `Agent` with `spec.external`.
2. assayd fetches the card, records its digest, sets `Registered=True`.
3. No `HTTPRoute`, no policy, no eval. `GovernanceSkipped=True`.

**What is enforced:** Nothing.

**What is NOT enforced (rule 7):** Everything — gate, authentication, tool allowlist.

**Test row:** envtest row that creates an external Agent, waits for the card fetch, and asserts `GovernanceSkipped=True`.

**Pros:** Minimal; makes the API surface consistent.
**Cons:** No value beyond bookkeeping.

## 6. Recommendation

**Option (a): spec.external, policy only.**

Reasoning:
1. ADR-0036 says "kagent is an interop target, not a dependency". Option (b) makes assayd the runtime, which duplicates kagent's job.
2. The gate requires assayd to mint revisions. That is not a mechanism gap; it is a semantic constraint of design 16 §1.1. Without a candidate Service, there is nothing to evaluate.
3. Option (a) adds authentication at the gateway, which closes the "no governance at all" gap for external agents.
4. Option (c) adds nothing the user can rely on.

**What must be true for (a):** design 02 §3.4's card fetch and design 03 §1.1's policy compilation must work for an external endpoint. Card fetch is unbuilt; policy compilation is built for `spec.runtime`. The delta is small.

**Rule 8:** A user who chooses `spec.external` must understand that the gate is not enforced. The condition `GovernanceSkipped=False` is misleading if the gate never ran. Consider a new condition, `GatesEnforced=False`, or `GatesSkipped=True` reason `ExternalAgentNotGated`.

## 7. Test row

For option (a):

**e2e row `TestAnExternalAgentIsServedThroughTheGateway`:**
1. Start a mock A2A server outside the cluster (or use `test/responder` on a known Service).
2. Create an assayd `Agent` with `spec.external.endpoint` pointing at it.
3. Wait for `Ready=True`, `GovernanceSkipped=False`.
4. Measure: `401` without key, `403` with wrong-group key, `200` with correct key.
5. Assert no `GatesPassed` condition (since no gate ran).

**Mutation-check:** remove the policy emitter; the row must fail.

## 8. Open questions for the owner

1. **Gate messaging:** Should `spec.external` set `GatesSkipped=True` reason `ExternalAgentNotGated`, or is `GovernanceSkipped=False` (policy enforced, gate not) acceptable?
2. **Card fetch:** Design 02 §3.4's card fetch is unbuilt. Should WS-5 build it for external agents only, or wait for the runtime path?
3. **OAuth:** `spec.external.oauthClientRef` is in the CRD but OAuth is `PolicyCompileFailed`. Should WS-5 scope out OAuth and require `spec.expose.a2a.auth: apikey`?
