# Status

> **Pre-1.0.** Releases are published and signed (`docs/supply-chain.md`), but read this page before assuming a capability. This project keeps an honest account of what it does and does not enforce.

## What is true today

Evidence as of 2026-12-06. Each capability is measured on a real cluster (k3d) by `make e2e`; the test column cites what proves the claim.

| Capability | Ships & measured | NOT guaranteed |
|---|---|---|
| **An agent runs and answers** | `test/responder` deployed from registry digest, asked a question through its revision Service. `TestAnAgentAnswersThroughTheGateway` | — |
| **Traffic traverses a real gateway** | Gateway API + agentgateway 1.8.1; request reaches agent through Gateway's own Service via operator-emitted route. `TestAnAgentAnswersThroughTheGateway` | Chart ships no Gateway by default; e2e Gateway is harness-created |
| **Disallowed principal refused** | `<agent>-auth` policy with API-key auth and group authz; `401` for no key, `403` for wrong group, `200` for permitted. `TestTheGatewayRefusesADisallowedPrincipal` | Only one `AgentgatewayPolicy` per Agent; no budget/rate-limit/tool-filter compiled |
| **Gateway can be made the only way in** | Hand-authored NetworkPolicy: gateway reaches agent, ordinary namespace does not, operator card-fetch gets through. `TestTheGatewayIsTheOnlyWayIn` | Operator materializes no NetworkPolicy; skips on CNIs that do not enforce |
| **MCP tool call through gateway** | `tools/list` + `tools/call` via `AgentgatewayBackend`; allowlist removes disallowed tools from listing. `TestAnAgentCallsAnMCPToolThroughTheGateway`, `TestAnAgentCompletesATaskByCallingAToolThroughTheGateway` | Allowlist is hand-authored; operator does not emit it |
| **Card fetched and digested** | Operator fetches A2A card from container, validates, digests (A68) | Signature not verified; skills not cross-checked; registration deadline not counted |
| **Revision evaluated before traffic** | EvalSuite CRD; cases sent to candidate, promoted on pass, held on fail. `TestARevisionIsEvaluatedBeforeItTakesTraffic`, `TestAGatedCandidatePromotesOnlyOnAPassedVerdict`, `TestAFailingCaseHoldsTheCandidate` | Blue/green only; no runner Job, judge, dataset, canary, or eval through gateway |

### Gate exceptions

Not every promotion is gated:

- **No gate declared** — `GatesSkipped=True/NoGatesDeclared`
- **EvalSuite CRD absent** — `GatesSkipped=True/EvalSuiteCRDAbsent`
- **Admitted rollback pin** — `GatesBypassed=True/PinnedRollback` (no fresh verdict required)
- **Gate removed from Agent** — held candidate promotes without verdict

## What is NOT guaranteed

Stated plainly, because a promise nothing enforces is worse than an absent feature:

- **Policy compiler is one slice deep.** One `AgentgatewayPolicy` per Agent for API-key auth and group authz. No `AgentgatewayBackend` is emitted — no budget, rate limit or tool filter is operator-compiled. API keys are hand-managed bearer secrets.
- **Chart ships no Gateway by default.** `gateway.enabled` and `gateway.managed` both default to `false`. On install the chart tells you your agents are ungoverned.
- **No NetworkPolicy is materialized.** Agents are directly reachable; gateway controls are bypassable by default.
- **Card signatures not verified.** Skills not cross-checked against grants; registration deadline not counted.
- **Eval gate is narrow.** Blue/green, one suite per Agent, substring/equality matching, candidate's own Service, no credential. No runner, judge, dataset, canary or session replay.
- **Knowledge-graph and drift work is designed, not built.** Designs are hypotheses until their Status line says otherwise.

`docs/designs/02-agent-crd-operator.md` §5 is the authoritative list. `SECURITY.md` repeats it.

## Known gaps

- **Clause 5 has no e2e pin** — only envtest pins it; removing it survives gate e2e rows
- **Q5 (a) admits three pin shapes** — superseded candidate pinned separately; spec-edit-and-pin; env-source edit lifting refusal
- **Refused pin freezes serving revision's convergence** — route, `-auth`, drift stop converging while pin stands
- **Chart RBAC is pinned by render, not on a cluster** — aggregation depends on cluster contents
- **Designs 02 and 07 lag the code** — rollout steps 3–5 and A5.4 premise owed (#99, #100)
- **1.30 CI leg owed** — chart floor is 1.30; CI runs 1.35.5 and 1.35.0 (#134)

## Pending in v0.6

These are v0.6 work items, not shipped yet:

- **Native tool policy (#79)** — tool allowlist and rate limit as native agentgateway objects. Blocked on `needs-human-decision`.
- **Operator-managed NetworkPolicy (#78)** — the ingress rule is hand-authored today.
- **kagent integration guide (#84)** — guide for gating a kagent-managed A2A agent.

## Try it

```bash
make quickstart   # kind: a gated agent answering through the gateway
make test         # unit, envtest, chart, docs, conformance
make e2e          # k3d: installs the gateway stack and runs test/e2e
```

`make quickstart` creates a kind cluster, builds and loads the operator, installs Gateway API and agentgateway, and runs the examples. It takes about 1 m 20 s – 1 m 45 s on a laptop.

`make e2e` needs Docker and k3d. It creates a cluster with a wired-in registry, builds and pushes the responder and MCP server fixtures, installs Gateway API and agentgateway, and runs `test/e2e`. Some tests **skip and report an axis unverified** rather than pass — NetworkPolicy enforcement belongs to the CNI, and on one that does not implement it a policy is accepted and silently does nothing.

**To install on your own cluster**, follow [docs/install.md](install.md).

## Orientation

| Doc | What |
|---|---|
| [docs/install.md](install.md) | Installing with a gateway, API keys, CRD upgrades, and one A2A task end to end |
| [docs/troubleshooting.md](troubleshooting.md) | Conditions and their causes, and the appendix that publishes an MCP tool behind the gateway |
| [docs/agent-contract.md](agent-contract.md) | What a container must do to run as an Agent, what the operator injects, and how it calls an MCP tool |
| [docs/architecture.md](architecture.md) | The full architecture (canonical) |
| [docs/designs/README.md](designs/README.md) | Per-component designs **and their real status** — start here |
| [docs/decisions/](decisions/) | ADRs — every settled decision, with its context |
| [docs/research/](research/) | Dated landscape research, with sources and re-verify dates |
| [AGENTS.md](../AGENTS.md) | How to work in this repo: the rules, the commands, what each test layer can honestly claim |
| [CONTRIBUTING.md](../CONTRIBUTING.md) · [GOVERNANCE.md](../GOVERNANCE.md) · [SECURITY.md](../SECURITY.md) | Contributing (DCO), how decisions get made, how to report a vulnerability |

**"Approved" on a design does not mean settled or buildable.** Check the Status line of the document you are about to rely on; `docs/designs/README.md` is the index.

## The idea

An *assay* is the test that establishes whether metal is what it claims before it may be hallmarked. That is the thesis for ordinary gated promotion: a candidate revision is evaluated, and **what was evaluated is what runs**, provable by content rather than by convention.

An agent's identity is the **content** of its resolved spec, not a tag. Change a digest input — `spec.runtime.image`, `spec.runtime.env`, `spec.expose` and the other fields the revision projection reads (`internal/revision/revision.go`) — and you get a new revision with a new digest. Roll back with a pin and you get a retained workload, not a re-render of today's inputs that happens to carry yesterday's label.

**Governance — budgets, authentication, which tools an agent may reach — is a design goal that belongs at the gateway**, so it would hold regardless of which SDK or language the agent was written in. Today the only governance the operator compiles is API-key authentication and group authorization, enforced on the gateway path; budgets and tool access are designed but not built.

---

*For the detailed PR-by-PR history and test-level record, see [docs/research/status-history-2026-12.md](research/status-history-2026-12.md).*
