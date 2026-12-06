# Status as of 2026-12-06 (main `5405c5d`)

This page carries what assayd does and does not do today, moved from the README so the README can be short. Each claim here is what the code on `main` can honestly make. `AGENTS.md` and `CLAUDE.md` carry the same material for contributors; this page is for users evaluating assayd.

> **Pre-1.0.** Releases are published and signed (`docs/supply-chain.md`), but read this page before assuming a capability. This project keeps an honest account of what it does and does not enforce, because it has already been burned once by a summary that claimed more than the code did.

## The idea

An *assay* is the test that establishes whether metal is what it claims before it may be hallmarked. That is the thesis for ordinary gated promotion: a candidate revision is evaluated, and **what was evaluated is what runs**, provable by content rather than by convention.

An agent's identity is the **content** of its resolved spec, not a tag. Change a digest input — `spec.runtime.image`, `spec.runtime.env`, `spec.expose` and the other fields the revision projection reads (`internal/revision/revision.go`) — and you get a new revision with a new digest; a change to labels, annotations or status does not. Roll back with a pin and you get a retained workload, not a re-render of today's inputs that happens to carry yesterday's label: an admitted pin selects that workload and verifies its immutable material, without requiring a fresh or prior passing verdict (`GatesBypassed=True/PinnedRollback`), which differs from re-applying old YAML. A pin outside the retained set is refused, not re-minted.

**Governance — budgets, authentication, which tools an agent may reach — is a design goal that belongs at the gateway**, so it would hold regardless of which SDK or language the agent was written in. Today the only governance the operator compiles is API-key authentication and group authorization, enforced on the gateway path; budgets and tool access are designed but not built.

Everything the platform speaks is an existing standard. Standards in use on `main`: A2A, MCP, Gateway API, OCI. Standards designed but not implemented: SPIFFE identity issuance and OTel export.

## What is true today

Measured on a real cluster (k3d) by `make e2e`, not asserted:

- **An agent runs and answers.** The operator deploys it from a registry digest, mints a per-revision Service, and a request gets an answer back.
- **Traffic traverses a real gateway.** Gateway API + agentgateway; a request reaches the agent through the Gateway's own Service, carried by a route.
- **A disallowed principal is refused, by identity, under the policy the operator emits.** The operator reads Accepted/Attached status from the gateway. Separately, each new API-key Agent's route is published only after an anonymous request through it gets `401`; that shows unauthenticated access was refused by the replica that answered — it says nothing about group membership. A caller with a valid key for the wrong group gets `403` while a permitted one gets `200` on the same route — authentication and authorization are separate controls and are measured separately, with real keys.
- **The gateway can be made the only way in.** Under a hand-authored ingress rule an ordinary namespace cannot reach an agent directly, while the gateway and the operator's card fetch still can. The operator's eval sends use the same direct path, and are not measured under that rule.
- **An MCP tool call goes through the gateway**, with a hand-authored allowlist that removes disallowed tools from discovery entirely. The operator does not compile tool filters; the allowlist is authored by an administrator.
- **The operator fetches and digests the A2A card the container serves** — the container is the source of truth, not a fixture handed to the operator.
- **A revision is evaluated before it takes traffic** — with exceptions. On an Agent that declares a gate, the operator sends each case of its EvalSuite to the new revision as an A2A message, and promotes the revision only when the suite passes. A revision that fails is held while traffic stays on the one before it; a failed **first** revision has no predecessor serving, so the Agent stays unhealthy. The gate controls promotion, not reachability: the candidate's own Service exists before the verdict.

### Gate exceptions

Not every promotion is gated:

- **No gate declared**: an Agent with no `spec.gates` promotes without a verdict, under `GatesSkipped=True` reason `NoGatesDeclared`.
- **EvalSuite CRD absent**: an install without the EvalSuite CRD promotes without a verdict, under `GatesSkipped=True` reason `EvalSuiteCRDAbsent`.
- **Admitted rollback pin**: a pin the gate admits (`spec.release.targetRevisionDigest` naming a retained workload) promotes unevaluated, under `GatesBypassed=True` reason `PinnedRollback`, unless a `Passed` record for that revision is already current.
- **Gate removed from Agent**: a held candidate once the gate is removed promotes without a verdict.

## What is NOT true today

Stated plainly, because a promise nothing enforces is worse than an absent feature:

- **The policy compiler is one slice deep.** With `gateway.enabled`, the operator emits one `AgentgatewayPolicy` per new API-key Agent: API-key authentication and one rule admitting the group named for the Agent's namespace. That is all it compiles. Legacy routes — routes published before the compiler existed, or whose status was lost — keep no policy and are reported as `Adopt` in `status.auth`. No `AgentgatewayBackend` is emitted, so **no budget, rate limit or tool filter is compiled by the operator for any agent.** A hand-authored MCP allowlist can enforce tool filtering; assayd does not emit it. API keys are shared bearer secrets that an administrator writes and rotates by hand; nothing in assayd issues or expires one.
- **The chart ships no Gateway by default.** `gateway.enabled` defaults to `false`. With `gateway.enabled: true` **and** `gateway.managed: true` **and** `gateway.servingUrl` set **and** a distinct `gateway.namespace` **and** Gateway API CRDs + agentgateway controller installed externally, the chart renders a Gateway object (and its namespace). See [charts/assayd/values-quickstart.yaml](../charts/assayd/values-quickstart.yaml) for the complete set. Both flags default to `false`. On install the chart tells you your agents are ungoverned.
- **No NetworkPolicy is materialized**, so an agent Pod is directly reachable and gateway controls are bypassable by default.
- **Card signatures are not verified**, skills are not cross-checked against grants, and the registration deadline is not counted.
- **The eval gate is built only as design 16 §1.1's narrow slice**: blue/green, one suite per Agent, each case matched by substring or equality, sent to the candidate's own Service — not through the gateway, and with no credential. No runner, judge, dataset, canary or session replay exists. `AGENTS.md` lists what the slice does not do.
- **The knowledge-graph and drift work is designed, not built.** Designs are hypotheses until their Status line says otherwise.

`docs/designs/02-agent-crd-operator.md` §5 is the authoritative list. `SECURITY.md` repeats it, because someone assessing risk should not have to find it.

## Pending in v0.6

These are v0.6 work items on `main`, not shipped yet:

- **Native tool policy (#79)**: the tool allowlist and rate limit to be emitted as native agentgateway objects. `main` pins agentgateway 1.5.0; the 1.8.1 bump is on branch `ws2a-agentgateway-1-8` (#222), waiting on the owner's decision on #197. #79 is blocked on a separate `needs-human-decision` from the owner.
- **Operator-managed NetworkPolicy (#78)**: the ingress rule is hand-authored today; the operator will materialize it.
- **kagent integration guide (#84)**: the guide for gating a kagent-managed A2A agent with assayd.

## Try it

```bash
make quickstart   # kind: a gated agent answering through the gateway
make test         # unit, envtest, chart, docs, conformance
make e2e          # k3d: installs the gateway stack and runs test/e2e
```

`make quickstart` creates a kind cluster, builds and loads the operator, installs Gateway API and agentgateway, and runs the examples. It takes about 1 m 20 s – 1 m 45 s on a laptop.

`make e2e` needs Docker and k3d. It creates a cluster with a wired-in registry, builds and pushes the responder and MCP server fixtures, installs Gateway API and agentgateway, and runs `test/e2e`. Some tests **skip and report an axis unverified** rather than pass — NetworkPolicy enforcement belongs to the CNI, and on one that does not implement it a policy is accepted and silently does nothing.

**To install on your own cluster**, follow [docs/install.md](install.md): the prerequisites the chart needs before it installs, the published chart, API keys, and one A2A task through the gateway, answered `200`, `401` or `403` by key. What a container must do to run as an Agent is [docs/agent-contract.md](agent-contract.md).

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

**"Approved" on a design does not mean settled or buildable.** Check the Status line of the document you are about to rely on: a design's own Status line is the source of truth, and `docs/designs/README.md` summarises it (ADR-0030 Amendment 1). The human's approvals, by design and part, are listed in `docs/designs/README.md`; no design is approved whole.
