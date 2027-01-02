# Status

> **Pre-1.0.** Releases are published and signed (`docs/supply-chain.md`), but read this page before assuming a capability. This project keeps an honest account of what it does and does not enforce.

## Release status

This checkout prepares the stable v0.11.0 [release](release-notes/v0.11.0.md). The [v0.11.0-rc.2 prerelease](https://github.com/Quinyte/assayd/releases/tag/v0.11.0-rc.2) passed all release checks in [run 53262955570](https://github.com/Quinyte/assayd/actions/runs/53262955570), including the Kubernetes 1.33 install, refusal below the floor and upgrade from v0.10.0. It is not the stable release. The v0.11.0-rc.1 image and chart were signed, but verification stopped before its cluster rows; it has no verified GitHub Release. Do not install RC1. The latest stable version and exact artifact digests are determined by the [GitHub release records](https://github.com/Quinyte/assayd/releases), not this page or green main CI. Do not use v0.11.0's published installation path until its own verified release exists.

## What is true today

This is the historical capability baseline, not a claim that the later eval-tool policy changes are absent. See the v0.11.0 scope and verification status above and the limitations below.

Evidence as of `main` at `4864c41` (2026-12-28), the operator code of v0.10.0 (agentgateway 1.8.1, Gateway API v1.7.1; the chart's Kubernetes floor is 1.33). Each capability is measured on a real cluster (k3d) by `make e2e` unless otherwise noted, and the test column cites what proves the claim. In `main` CI run 52208664305 at that commit, every e2e test cited below reported `PASS` in the `e2e (k3d)` lane, and in the lanes on Kubernetes 1.33 and 1.37, and the `test/envtest` package passed in the `envtest` lane. `TestTheGatewayIsTheOnlyWayIn` reported `SKIP` in the default suite, then `PASS` in both its baseline and enforced ingress phases, and `TestAnOptedInAgentSurvivesATokenKeyChange` reported `SKIP` there and `PASS` in its own phase. The `e2e (kind)` lane reported `SKIP` for every cited e2e test. The ingress test's logged cause is that kind's default CNI does not enforce NetworkPolicy, and the token-key test's is that it needs a disposable k3d cluster. Every other cited test's logged cause is that the responder needs a registry wired in at cluster creation, which only the k3d lane has. The `e2e (kind)` lane also installs no gateway.

| Capability | Ships & measured | Limits |
|---|---|---|
| **An agent runs and answers** | `test/responder` deployed from registry digest, asked a question through its revision Service. `TestAnAgentAnswersARequestThroughItsRevisionService`, `TestAnAgentAnswersThroughTheGateway` | — |
| **Traffic traverses a real gateway** | Gateway API + agentgateway 1.8.1; request reaches agent through Gateway's own Service via operator-emitted route. `TestAnAgentAnswersThroughTheGateway` | Chart ships no Gateway by default; e2e Gateway is harness-created |
| **Policy emitted for API-key Agents** | `<agent>-auth` AgentgatewayPolicy written for eligible API-key Agents: `401` for no key, `403` for wrong group, `200` for permitted. `TestTheGatewayRefusesADisallowedPrincipal` | Only for gateway-enabled Agents with `auth: apikey`; not for `auth: none`; not for refused Adopt. Legacy routes (pre-compiler) are `GovernanceSkipped`. One probe proves one replica (`AuthVerifiedOnOneReplica`). |
| **Opt-in ingress isolation** | `TestTheGatewayIsTheOnlyWayIn` on k3d: with the operator's policy on, the Gateway reaches the Agent, the operator registers its card and evaluates it, and ordinary Pods (including ones in the allowed namespaces but without matching labels) cannot connect directly. | Requires `gateway.ingressPolicy.enabled` and an enforcing CNI; kind reports the axis unverified. Other NetworkPolicies can allow additional sources. The policy does not restrict egress. |
| **MCP tool call through gateway** | `tools/list` + `tools/call` via `AgentgatewayBackend`; operator-emitted policy removes disallowed tools from listing and throttles calls beyond the rate limit. `TestOperatorEmittedToolPolicyWithSpecTools`, `TestAnAgentCompletesATaskByCallingAToolThroughTheGateway`, `TestTheGoogleADKExampleIsGatedPublishedAndHeldToItsTools`, `TestMCPToolRouteWritersPositiveControl` | One policy per `spec.tools` binding, not caller isolation unless the binding opts in (next row). [Several bindings](install.md#several-tool-servers-for-one-agent) are new in v0.9.0: each has its own host, server, allowlist and limit (`TestSeveralToolBindingsAreKeptApart`, `TestARemovedToolBindingStopsAlone`), an agent needs a change to use a second, and they do not limit what an Agent can do to one server. Rate limit counts per downstream IP, per proxy. The cited k3d tests measured enforcement through the gateway. On a live install, `ToolPolicyApplied=True` reports control-plane convergence, not enforcement on every proxy. Policy content comes from the serving revision's binding, so a held candidate's new binding takes effect only once that candidate serves. The current spec can still withdraw the published policy before any promotion: removing the binding or its `backendRef`, or setting `requiresApproval: true`, starts the withdrawal. Omitting `allowedTools` alone does not. Direct egress bypasses the gateway; no egress NetworkPolicy is created. |
| **Only the Agent itself can use its tool route (opt-in, new in v0.9.0)** | With `callerAuth: ServiceAccountToken`, the gateway answers `401` to a call with no token, an expired one or one for another audience, and `403` to another ServiceAccount's. The Agent's own token is served and does not reach the MCP server. `TestAnOptedInAgentIsTheOnlyCallerOfItsTools`, `TestAnOptedInAgentSurvivesATokenKeyChange` | Off by default, and the agent must send the token. A copied token works for up to an hour plus 60 seconds, and the listener is plain HTTP. It trusts the run namespace, protects one route and not the MCP server, and starts after the promotion switch. The eval gate does not test it. See [what the check does not do](install.md#what-the-check-does-not-do). |
| **An Agent chooses which other Agents may call it (opt-in, new in v0.10.0)** | With `agentCallers` on the called Agent and `spec.agents` on the caller, a listed Agent's Pod calls the other with its mounted token and is answered. An unlisted one gets `403`; no token, an expired one or one for another host gets `401`. `TestAnAgentCallsAnotherWithOnlyWhatIsInjected`, `TestAnAgentIsCalledOnlyByTheAgentsItLists`, `TestWhatTheAgentsAddressAnswersAtItsEdges`, `TestAnOptedInAgentIsTheOnlyCallerOfItsTools` (an expired token), `TestAnOptedInAgentSurvivesATokenKeyChange` | Off by default, same namespace only, and the calling agent must send the token. It does not close the API-key address, a copied token works until it expires, and the called agent is not told who called. No status compares the two Agents' lists. See [Letting Agents call each other](install.md#letting-agents-call-each-other) |
| **Card fetched and digested** | Operator fetches A2A card from container, validates, digests. `TestTheOperatorRegistersTheCardItFetched` | Signature not verified; skills not cross-checked against grants; registration deadline not counted |
| **Eval gate controls promotion** | EvalSuite CRD; cases sent to candidate, promoted on pass, held on fail. `TestARevisionIsEvaluatedBeforeItTakesTraffic`, `TestAGatedCandidatePromotesOnlyOnAPassedVerdict` (envtest), `TestAFailingCaseHoldsTheCandidate` (envtest) | Gate controls *promotion*, not reachability: candidate's Service exists before the verdict. A first revision that fails has no predecessor serving, so reads `Ready=False`. Blue/green only; no runner Job, judge, dataset, canary, or eval through gateway. |
| **Empty key source reported** | `ApiKeySourceEmpty` with `Ready=False`, phase `Degraded` when no `data` entries found. `TestAnEmptiedKeySetDegradesAServedAgentUntilKeysReturn` | Raised only for a served API-key Agent, with no in-flight auth transaction at the end of the pass, after a successful live list using its policy's selector. A failed list preserves a prior report. Counts `data` entries only; `binaryData` is not read by agentgateway 1.8.1. A rejected entry or keys for another group read as present. |
| **Reserved objects cannot be deleted around admission** | Each of the chart's six reservation policies also holds `DELETE` to the writers that may create or update. For each reserved resource, with RBAC held constant, a DELETE by an identity outside the reservation is denied and one inside it is allowed. `TestTheKeySetReservationCoversDelete`, `TestTheRunNamespacePolicyReservationCoversDelete`, `TestTheRunNamespaceRouteReservationCoversDelete`, `TestTheGatewayRouteReservationCoversDelete`, `TestTheToolObjectReservationCoversDelete`, `TestTheBackendReservationCoversDelete` (envtest); the operator's own cleanup still succeeds: `TestDeletingAnAgentRemovesItsReservedObjects`, `TestDeletingTheLastAgentRemovesItsRunNamespace` | Deletes in a terminating namespace, and the garbage collector deleting an owned dependent, stay admitted. RBAC still decides who can delete anything the reservations do not cover. |
| **Deleting an Agent drains its traffic first** | The operator withdraws the route, waits for agentgateway to confirm it, then deletes the workloads in the foreground and waits for the serving Pods up to `operator.drainDeadline` (default `5m`). New traffic stops once draining starts, and teardown proceeds at the deadline with its own reason: `TestDeletionStopsNewTrafficAndADrainExpiresAtItsDeadline`. An in-flight task that ends within the deadline finishes: `TestAnInFlightTaskFinishesThroughTheDrain`. A withdrawal that never takes effect is reported as blocked finalization, and the finalizer and workload stay: `TestARefusedWithdrawalStallsFinalizationUntilItIsAllowed` | The deadline is operator-wide, not per Agent. A delete can take up to the deadline. |

### Gate exceptions

Not every promotion is gated:

- **No gate declared** — `GatesSkipped=True/NoGatesDeclared`
- **EvalSuite CRD absent** — `GatesSkipped=True/EvalSuiteCRDAbsent`
- **Admitted rollback pin not yet serving** — `GatesBypassed=True/PinnedRollback` once admitted, even when `status.eval` records a `Passed` verdict for that revision, because the pin selects a retained workload whose own copies of its Secrets and ConfigMaps are still there, not a re-render of today's inputs. On a gated Agent the pinned revision must have a recorded `Passed` verdict, or the pin is refused with `PinnedRevisionNotEligible`. On every Agent a pin is refused with `PinnedSecretChanged` when a Secret value the revision reads has changed. A pin outside the retained set is refused, not re-minted. `TestARollbackIsCheckedBeforeItTakesCalls`. See [design 38](designs/38-rollback-check.md).
- **Admitted rollback pin that is serving** — `GatesBypassed` is omitted (the condition is removed) when the current `status.eval` pair records a `Passed` verdict for that revision; otherwise `GatesBypassed=True/PinnedRollback`.
- **Gate removed from Agent** — held candidate promotes without verdict

## What is NOT guaranteed

Stated plainly, because a promise nothing enforces is worse than an absent feature:

- **Policy compiler is two slices deep.** One `AgentgatewayPolicy` per eligible API-key Agent for auth; one `AgentgatewayPolicy` per tool binding for its allowlist and optional rate limit. That policy is written for each complete `spec.tools` binding of the serving revision, and of a gated candidate on the tool hosts that the serving revision does not use (with `requiresApproval` unset or false) against an approved Backend, and not for a legacy name-only binding. No `AgentgatewayBackend` is emitted — no budget is operator-compiled. API keys are shared bearer secrets; assayd neither issues nor expires them. **What the operator verifies, in order, for a new API-key Agent:** it prepares the route with no backends and writes the policy; waits until the Gateway accepts the prepared route and the policy has converged on it; credits an anonymous `401` through the Gateway (one replica: `AuthVerifiedOnOneReplica`); then adds the backends and checks the published route is accepted again before recording `Served`. A Gateway-level policy that could answer the probe holds the transaction under `GatewayAuthPolicy`; a foreign `traffic` policy targeting the route is reported as `ForeignTrafficPolicy`; a served Agent's own auth policy that no longer matches the recorded digest, and that the operator may not put back, is reported as `AuthPolicyNotAsServed`, with the route left serving (design 34); a `Create` that runs out of time reports `AuthEnforcementUnverified`. A new `auth: none` route skips the policy and the probe.
- **Chart ships no Gateway by default.** `gateway.enabled` and `gateway.managed` both default to `false`. The managed Gateway also needs a `gateway.servingUrl`, a distinct `gateway.namespace`, and Gateway API CRDs + agentgateway controller installed externally. On install the chart tells you your agents are ungoverned.
- **Ingress isolation is off by default.** Agents are directly reachable without an enforcing ingress policy. See [optional ingress NetworkPolicy](install.md#optional-ingress-networkpolicy).
- **Card signatures not verified.** Skills not cross-checked against grants; registration deadline not counted.
- **Eval gate is narrow.** Blue/green, one suite per Agent, substring/equality matching, candidate's own Service, no credential. No runner, judge, dataset, canary or session replay.
- **Evals test a revision's own tool policy only on tool hosts that the serving revision does not use.** That covers every tool of an Agent's first revision, and a binding that a later one adds under a new `hostPrefix`, and the first tool of an Agent that serves without any. A changed list on a tool in use is still tested with the old list. The first tool is tested only once the operator has recorded that the serving revision has none, which it does while that revision is the one in the spec. A revision that has not passed can call its own tools for real, and one whose tools cannot come up waits. `GatesPassed` states the limit. See [Evals and tools](install.md#evals-and-tools) ([design 39](designs/39-evals-under-own-tool-policy.md), [#375](https://github.com/Quinyte/assayd/issues/375), [#410](https://github.com/Quinyte/assayd/issues/410)).
- **Agent egress is not restricted.** No egress NetworkPolicy is created, so an agent can call an MCP server or any other endpoint directly. Tool policy governs only calls sent through the gateway ([#296](https://github.com/Quinyte/assayd/issues/296)). An administrator can write an egress policy by hand; see [Restricting agent egress](install.md#restricting-agent-egress-not-managed-by-assayd).
- **Knowledge-graph and drift work is designed, not built.** Designs are hypotheses until their Status line says otherwise.

The disclosed security gaps and remaining limitations are listed with their issues in the [v0.11.0 release notes](release-notes/v0.11.0.md#known-security-gaps).

`docs/designs/02-agent-crd-operator.md` §5 is the authoritative list. `SECURITY.md` repeats it.

## Known gaps

- **Clause 5 has no e2e pin** — only envtest pins it; removing it survives gate e2e rows
- **A rollback brings back what the revision carries** — its image, its tool policy (which can be weaker than today's) and its ConfigMap values are not checked; a pass against any suite counts; a pin that already serves is not judged again
- **A refused pin leaves the active revision's Deployment and Service unrepaired** — a fault there is reported, and its route and `-auth` keep converging
- **Chart RBAC is pinned by render, not on a cluster** — aggregation depends on cluster contents
- **Designs 02 and 07 lag the code** — rollout steps 3–5 and A5.4 premise owed (#99, #100)

## Planned next

v0.10.0 ([plan and outcome](roadmap/v0.10.md), [release notes](release-notes/v0.10.0.md)) follows v0.9.0 ([release notes](release-notes/v0.9.0.md)). It lets an Agent say which other Agents may call it (#382), refuses a new rollback pin with no recorded pass, on an Agent with a gate, or with a changed Secret value (#178, #161), withdraws or reports a tool route that was replaced (#383), gives a recreated Agent its tools back (#394), and adds end-to-end tests on Kubernetes 1.37 (#384).

The v0.11.0 plan is in [roadmap/v0.11.md](roadmap/v0.11.md). Built on main and included in the verified v0.11.0-rc.2 prerelease: evaluating a revision under its own tool policy (#375, [design 39](designs/39-evals-under-own-tool-policy.md)), also for the first tool of an Agent that already serves without tools (#410), a rollback after the spec's list of Secrets or ConfigMaps has changed (#412), [an example where one Agent calls another](../examples/agent-to-agent/README.md) (#413), and a status that says why an Agent's Pods do not start (#411, [design 02](designs/02-agent-crd-operator.md) A94). Everything the plan names is built.

Verifying workload image signatures waits for a policy-controller release and is on no milestone (#86).

## Try it

```bash
make quickstart   # kind: a gated agent answering through the gateway
./examples/try.sh examples/my-agent
make test         # unit, envtest, chart, docs, conformance
make e2e          # k3d: installs the gateway stack and runs test/e2e
```

`make quickstart` creates a kind cluster, builds and loads the operator, installs Gateway API and agentgateway, and runs the echo example. It takes about 1 m 20 s – 1 m 45 s on a laptop. It also starts a local image registry, and `examples/try.sh` uses it to run [an agent from a folder](../examples/my-agent/README.md) on that cluster.

`make e2e` needs Docker and k3d (and `jq` for the opt-in ingress phase). It creates a cluster with a wired-in registry, builds and pushes the responder and MCP server fixtures, installs Gateway API and agentgateway, and runs `test/e2e`. Some tests **skip and report an axis unverified** rather than pass — NetworkPolicy enforcement belongs to the CNI, and on one that does not implement it a policy is accepted and silently does nothing.

**To install on your own cluster**, follow [docs/install.md](install.md).

## Orientation

| Doc | What |
|---|---|
| [docs/install.md](install.md) | Installing with a gateway, API keys, CRD upgrades, and one A2A task end to end |
| [docs/troubleshooting.md](troubleshooting.md) | Conditions and their causes |
| [Approving a tool Backend](install.md#approving-a-tool-backend) | How an administrator makes an MCP Backend eligible for native tool policy |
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

An agent's identity is the **content** of its resolved spec, not a tag. Change a digest input — `spec.runtime.image`, `spec.runtime.env`, `spec.expose` and the other fields the revision projection reads (`internal/revision/revision.go`) — and you get a new revision with a new digest; a change to labels, annotations or status does not. Roll back with a pin and you get a retained workload, not a re-render of today's inputs that happens to carry yesterday's label.

**Governance — budgets, authentication, which tools an agent may reach — is a design goal that belongs at the gateway**, so it would hold regardless of which SDK or language the agent was written in. Today the operator compiles API-key authentication and group authorization. It also compiles an MCP tool allowlist and an optional per-minute rate limit for each complete `spec.tools` binding of the serving revision, and of a revision at the gate on the tool hosts that the serving one does not use (with `requiresApproval` unset or false), against an approved Backend. All of it applies on the gateway path only. Budgets are designed but not built.

Standards in use on `main`: A2A, MCP, Gateway API, OCI. Standards designed but not implemented: SPIFFE identity issuance and OTel export.

---

*For the detailed PR-by-PR history and test-level record, see [docs/research/status-history-2026-12.md](research/status-history-2026-12.md).*
