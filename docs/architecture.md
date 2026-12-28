# assayd — Architecture v1.0

> **assayd** is the project's permanent name, not a codename — ADR-0001 Amendment 1 records the rename from the "plume" working title (and "graphene" before that) as **done**, with `assayd.dev` authoritative and the API group. An earlier version of this line still called it "a neutral internal codename … rename before any public release is a tracked task", which was true when written and is now the first thing a reader of this document would get wrong. A rendered version with figures lives at `docs/architecture.html`; the plates live in `docs/diagrams/`.

- **Status**: **superseded in part — read §18 before relying on this document.** Its original header said "design phase complete · 27/27 component designs approved, each through independent adversarial critique; 26 ADRs recorded. Implementation may begin." **Two of those are now false.** Design **02** is not approved, and no critique of it has returned PASS. Design **03** is approved only in part: its thirteenth critique passed its first slice, which the human approved on 2026-09-12; the human has since approved some of its amendments (`docs/designs/README.md` lists which); the rest of design 03 is not approved. The ADRs live in [`docs/decisions/`](decisions/); 0020 and 0033 are superseded. ADR-0030 narrowed delivery to one end-to-end slice and demoted five designs to hypotheses. A design's own Status line is the source of truth for its status and beats any summary, including this one; `docs/designs/README.md` summarises it (ADR-0030 Amendment 1, which corrects ADR-0030's "the README arbitrates"). The human's approvals, by design and part, are listed in `docs/designs/README.md`.
- **Thesis**: A radically lightweight, Kubernetes-native agent platform. The domain is a pluggable knowledge graph; everything else is an open standard with a thin binding.

## 00 · What v1.0 incorporates

v0.1 was the strategy document, written before any component was designed. v1.0 folds in what the design phase settled. Two distinct things happened, and conflating them would flatter the process — so they are listed separately.

### Corrections to v0.1 itself

| v0.1 said | v1.0 says | Where |
|---|---|---|
| Subgraph scoping is **enforced at the gateway** | **Gateway-injected, provider-enforced** — the gateway never parses MCP bodies, so providers carry scope and the conformance suite gains a scope battery | design 01 A1 · ADR-0028 |
| An approval-gated tool pauses and "the agent just sees a slow tool" | A typed, retryable **`APPROVAL_PENDING`** the caller must handle — protection is fail-closed either way, but black-box agents that treat it as fatal will fail the task, which is documented rather than hidden | ADR-0025 (22) |
| Budgets are enforced at the gateway | **Two tiers, and neither is a ceiling** (ADR-0028, correcting ADR-0020): the gateway bounds *sustained rate* per replica but **cannot stop the request that crosses the budget** — token counts are not known until a request completes, and pre-dispatch estimation is unreachable from Kubernetes. The receipt tier is exact only at summing its own `usd_est` estimates, priced from the same table the gateway uses, so it is not exact in USD and is not independent. **No bound is published**: the excess tracks concurrency, which nothing constrains — 100 concurrent requests admitted 100x a one-replica budget in a measured spike (ADR-0028 Amendment 1). The receipt tier is the only real limit | ADR-0028 |
| Six CRDs | Six *core* CRDs plus `Connector`, `Pack`, `Grant`, `Tenant` | §03 |

### Draft errors that critique caught before implementation

None of these ever reached code — they were caught in review, and each produced a decision that is now load-bearing. They are recorded because the *reasoning* is reusable, not because the strategy was wrong.

| The design draft proposed | Why it failed review | Now |
|---|---|---|
| The KG adapter extracts at write time | The extraction-quality gate would run *after* the write it exists to prevent | Extraction is the pipeline's; **the adapter is LLM-free** (ADR-0023) |
| Version forks copy source episodes forward | Re-extraction is non-deterministic, so vN+1 would differ from vN and `kg diff` breaks at the root | A fork is a **deterministic data copy** (ADR-0023) |
| Receipt IDs minted at transform time | A fresh ID per retry defeats the dedup that audit integrity depends on | **`receipt_id` derived from the span** (ADR-0021) |
| Hash-chaining inside the tap | Parallel tap replicas cannot share one chain | **Single-writer chainer downstream of the stream** (ADR-0026) |
| Eval jobs borrow the gate controller's identity | SPIFFE identities are pod-attested and cannot be lent | **Per-run eval SVIDs** with temporary route grants (ADR-0024) |
| Tenancy "adds no new isolation primitives" | It adds two — the thesis was asserted, not tested | Two named mechanisms, priced and recorded (ADR-0026) |

Everything else in v0.1 survived critique. The full decision record is indexed in §20; open items carried into implementation are listed there too.

## 01 · The lightweight doctrine

Every design decision passes six rules. This is the product: competitors ship platforms; assayd ships a control plane.

1. **Bind, don't build.** CRDs + operators + a CLI. Zero proprietary protocols, zero bundled agent framework, zero bundled UI.
2. **Two stateful substrates, one sink, one set of keys.** Postgres + NATS are the only stateful substrate: durability, eval results, audit, KV, object store, queues — all in those two. No Kafka, no Redis, no Temporal cluster. OpenObserve is the only stateful sink — nothing takes a decision or an audit answer from it — and SPIRE's CA signing keys are the only stateful key material (ADR-0035, decided by the human on 2026-09-29). *Until 2026-09-29 this rule read "Two stateful deps, ever", which was false: the allowlist already admitted OpenObserve, and SPIRE's default chart keeps its CA keys on a PVC.*
3. **Library over server.** If a capability can run as a library inside an existing pod (DBOS, DeepEval, OTel SDK), it never becomes a service.
4. **The reconcile loop is the product.** Versioning = CR generations + GitOps. Self-healing = conditions + controllers. assayd adds *semantic* health to machinery Kubernetes already has.
5. **Weight budget is a spec.** Core control plane ≤ 8 pods — arithmetic, enforced by `TestCorePodBudget` (§17). Helm installs the checkout chart on Kubernetes 1.33 or later and refuses 1.32 (ADR-0037), and a CI lane measures that floor. **Two distros are a CI target, not four**: `hack/e2e.sh` accepts `DISTRO=k3d` and `DISTRO=kind` and exits non-zero on anything else, and `.github/workflows/ci.yml` runs both on code-changing PRs (docs-only PRs skip them). NFR-3 also names **minikube and k3s**; nothing runs them, so they are intended and untested. Managed clusters are not tested.
6. **Tiered install.** `core` (agents + KG + security + traces) → `plus` (evals, drift, modelhub). Each tier is *designed* to be independently removable, and **removability is untested because only one tier renders**: `charts/assayd/templates/_helpers.tpl` calls `fail` on `tier: plus`, because that tier would add Argo Workflows, Phoenix, OpenFGA and eval-runner images that are not built, and rendering it as if it worked would be worse than refusing. NFR-7 asks for both tiers installable; only `core` is.

## 02 · System overview

> **Designed, not shipped — and several sentences below are false today.** One operator exists, `agent-operator`; there is no workflow-, model- or tenant-operator. **The policy compiler is two slices deep. With `gateway.enabled`, it compiles an Agent's `-auth` (API-key authentication plus one CEL rule admitting the group named for its namespace), and, for each complete `spec.tools` binding of the serving revision, and of a revision at the gate on the tool hosts that the serving one does not use (with `requiresApproval` unset or false), a tool allowlist and an optional rate limit against an administrator-approved Backend (design 30). It compiles nothing else.** `ToolPolicyApplied=True` reports control-plane convergence, not enforcement on every proxy. No `AgentgatewayBackend` is emitted, no budget is enforced, and agent egress is not restricted. Registration today reads the card only — directory publish and identity issuance are not implemented — and when `gateway.enabled` is set the operator emits the Agent's serving `HTTPRoute` and, for a **new** API-key Agent, its `<agent>-auth` `AgentgatewayPolicy`, publishing the route only after an anonymous request through it gets `401`; a route published before the compiler, or whose status was lost, gets no new policy, and its authentication is not guaranteed (§18). The chart deploys neither NATS nor Postgres, and ships no Gateway by default.

Three planes:

- **Control plane** (GitOps): Git repo of CRs → Argo CD/Flux → **three core assayd operators** (agent, workflow, model) — plus the enterprise tenant-operator — which reconcile CRs into bindings — routes, identity, gates. The CLI is sugar over CRs.
- **Data plane**: **agentgateway** — one data plane for A2A · MCP · LLM · HTTP traffic. AuthN via SPIFFE + OAuth; guardrail filters; rate limits; **policy compiled from Agent CR budgets/tools/expose blocks**. Every hop crosses it — which is where guarantees live, so they hold for black-box agents regardless of SDK.
- **Substrate**: **NATS JetStream** (events · KV directory · object store · session receipts) + **Postgres** (DBOS durable workflows · eval results · audit index).

Identity: SPIRE issues SVIDs to agent pods and the gateway; the platform IdP (Zitadel by default) handles humans + OAuth token exchange.

**BYO-SDK contract**: an agent is any container that serves A2A and exposes an Agent Card. LangGraph, CrewAI, ADK, Pydantic AI, Claude Agent SDK, or a bash script. Registration = the operator reads the card, publishes to the OASF directory (JetStream KV), issues identity, wires gateway routes.

**Color rule in all figures** (see architecture.html): accent = assayd-built; grey = adopted open components. Very little is accent — that is the thesis.

## 03 · The API surface

> **Designed, not shipped.** Two CRDs ship in the chart today: `Agent` (`config/crd/assayd.dev_agents.yaml`) and `EvalSuite` (`config/crd/assayd.dev_evalsuites.yaml`), the second in design 16 §1.1's subset only. The rest of this section is the target surface.

| CRD | Declares | Reconciled by |
|---|---|---|
| `Agent` | BYO container speaking A2A, or external A2A endpoint — identity, sandbox, KG bindings, tools, budgets, eval gates, expose | agent-operator |
| `KnowledgeGraph` | The domain contract: provider, ontology, ingestion, versioning, semantic probes | agent-operator |
| `EvalSuite` | Semantic admission gates: runner, datasets, metrics, thresholds | agent-operator |
| `Workflow` | Durable orchestration binding — DBOS function or Argo DAG, triggered by JetStream events | workflow-operator |
| `Model` | ModelHub envelope: train → package → eval-gate → serve | model-operator |
| `App` | kro ResourceGraphDefinition composing all of the above + frontend, generated API, pinned members | kro + App watcher |

Four more resources the design phase made concrete:

| CRD | Declares | Design |
|---|---|---|
| `Connector` | One system-of-record, three optional facets: tool (MCP — the only agent-facing surface), ingestion (bulk readers → KG), events (CloudEvents → JetStream) | 11 |
| `Pack` | An installed fast-plane bundle: filters, skills, templates, patterns, readers, runners, dashboards, signals | 18 |
| `Grant` | An ad-hoc, expirable ReBAC relationship — the only path to a tuple outside CR reconciliation | 24 |
| `Tenant` | Enterprise fan-out: namespace/vCluster, NATS account, RLS roles, IdP org, gateway partition, quotas | 26 |

### Agent CR

```yaml
apiVersion: assayd.dev/v1alpha1        # the group, settled — ADR-0001 A1 records the rename as done
kind: Agent
metadata: {name: prior-auth-reviewer}
spec:
  runtime:
    image: ghcr.io/acme/pa-agent:1.4.2   # ANY SDK — only contract: serves A2A
    sandbox: {profile: gvisor}            # → kubernetes-sigs/agent-sandbox
  card: {path: /.well-known/agent-card.json}
  identity: {}                             # SPIRE SVID injected
  knowledge:
    - name: payer-policies
      version: "v12"
  tools:
    - name: claims-system
  budget: {tokensPerDay: 2M, usdPerDay: 40}   # refused at admission until enforced (ADR-0034 B2); helm upgrade keeps an older installed CRD
  gates:
    - evalSuiteRef: pa-regression
  expose:
    a2a: {visibility: org, auth: oauth}
```

### The App CR — whole products, not just plumbing

An App is a **shippable product**: frontend + API + agents/workflows/graphs, released as one unit.

- **The backend mostly disappears.** Workflows exposed as `POST /api/<name>`; an agent's A2A task stream is the chat endpoint over SSE. BFF shrinks to nothing unless genuinely needed.
- **Human auth with zero custom code.** IdP OIDC login; gateway exchanges the user token into on-behalf-of agent credentials → per-user receipts and budgets.
- **Released as a unit.** Members pinned (agent v1.4.2, graph v12, frontend v2.1.0); agents inside still pass individual eval gates; rollback restores the coherent set.
- **Scaffolded.** `assayd init app` → frontend template + typed TS client generated from Agent Cards / MCP schemas.

```yaml
kind: App
metadata: {name: prior-auth-desk}
spec:
  frontend: {image: ghcr.io/acme/pa-desk-ui:2.1.0, route: pa.acme.dev}
  api:
    - workflowRef: prior-auth-check     # → POST /api/prior-auth-check
    - agentRef: pa-reviewer             # → SSE /api/chat
  members:
    agents:  [{name: pa-reviewer, version: "1.4.2"}]
    graphs:  [{name: payer-policies, version: "v12"}]
  auth: {oidc: platform-idp, roles: [reviewer, admin]}
```

## 04 · The KnowledgeGraph contract — the differentiator

> **Designed, not shipped.** No `KnowledgeGraph` CRD exists; `Agent` is the only CRD the chart ships (§03).

**The domain is data, not code.** New vertical = new `KnowledgeGraph` CR, everything else reused.

```yaml
kind: KnowledgeGraph
spec:
  provider: graphiti | cognee | trustgraph | neo4j | byo   # byo = any MCP endpoint
  ontology: {configMapRef: payer-ontology}   # THE domain contract — entities, relations,
                                             # invariants, bundles, probes, health.pass_threshold
  ingestion:
    connectorRef: sharepoint-sops            # a Connector's ingestion facet (design 11)
    schedule: "0 2 * * *"                    # builds run as Jobs (design 14), not Workflow CRs
  versioning: {strategy: snapshot}           # immutable version per ontology/corpus change
  build:  {budget: {tokensPerRun: 2M, usdPerRun: 20}}
  probes: {budget: {tokensPerDay: 100k}}     # probes live in the ontology; the CR budgets them
```

Probes, their `via` execution, and the promotion threshold live in the **ontology document**, not the CR — the CR may tighten `health.pass_threshold` but never loosen it (design 12 §10 A1). The version-scoped endpoint is derived, not declared.

The contract is designed to give a graph three properties. assayd does not claim them as new: a [prior-art scan of 2026-08-22](research/paper/03-versioned-kg-contract.md) found versioned graphs, pinned releases and the ontology diff as review in earlier systems. It does not cover probe-based readiness or evals derived from the ontology.

- **Versioned like a deployment.** Agents pin `knowledge[].version`; roll forward = rollout, roll back = repoint; the ontology diff is code review.
- **Semantic readiness.** Ready = probe set passes, not pod-up. Agents bound to a non-Ready graph get no traffic.
- **The ontology is the eval scaffold.** Probe sets, golden sets, and drift baselines all derive from the one reviewed artifact.

## 05 · Communication & durability

> **Designed, not shipped.** The chart deploys none of NATS, DBOS or Argo, and the `plus` tier refuses to render by design (`charts/assayd/templates/_helpers.tpl`). In the exposure table only A2A through the gateway is proven today; read the other rows as roadmap.

"Workflow engine" is three jobs; conflating them is how platforms get heavy:

| Job | Binding | Why · weight |
|---|---|---|
| Agent↔agent messaging, events, KV, receipts | **NATS JetStream** | CNCF-graduated, one binary, KV + object store built in · 1 pod |
| Durable execution inside workflows | **DBOS** (library on Postgres) | Crash-resume/retries/idempotency via decorated functions; the anti-Temporal choice. DBOS-the-library costs 0 pods; the `Workflow` CRD's **event triggers require standing workers**, so design 21 adds workflow-operator + runtime (+2, plus tier) — §17 |
| Batch DAGs (ingestion, training, nightly evals) | **Argo Workflows** | plus tier; never for agent loops |

### Exposure — everything that runs here is also a server

Symmetry rule: consume open standards **and publish over the same ones**. A declarative `expose` block per CR, compiled to gateway listeners (per-consumer budgets are **not** part of it — design 03 A48 removed them as not Agent-scoped, and design 26 A2 owes the tenant intent that replaces them); external consumers are just another authenticated principal (IdP OAuth client, receipts).

| Resource | Exposed as | Consumer sees |
|---|---|---|
| `Agent` → A2A | org/public A2A endpoint | Agent Card at `/.well-known/agent-card.json`, OASF listing, full task interface |
| `Workflow` → MCP | named MCP tool | *Roadmap* — the intent field exists (design 03) but the projection semantics are not yet designed; HTTP/SSE is the specified path (design 23) |
| `Agent` → MCP | single tool | *Roadmap* — same status as the Workflow→MCP projection |
| `Workflow/Agent` → HTTP | REST + SSE | app-facing projection with the logged-in user's OIDC context |
| `KnowledgeGraph` → MCP | read-only server | 6-tool surface with gateway-injected, provider-enforced subgraph scoping (design 01 A1) |
| `App` → bundle | product surface | curated versioned offering |

## 06 · Security plane — zero-trust, no mesh

> **Designed, not shipped.** None of these bindings runs today: no SPIRE, Zitadel or OpenFGA is deployed; with `gateway.enabled`, the policies compiled are an Agent's `-auth` (API-key authentication plus one CEL rule admitting the group named for its namespace) and, for each complete `spec.tools` binding of the serving revision, and of a revision at the gate on the tool hosts that the serving one does not use (with `requiresApproval` unset or false), against an approved Backend and whatever the auth mode, a tool allowlist with an optional rate limit (design 30). `ToolPolicyApplied=True` reports control-plane convergence, not enforcement on every proxy, and no budget is compiled; the sandbox CRD is not bound, so every sandboxed agent downgrades (`SandboxDowngraded`); the optional ingress NetworkPolicy is off by default and no egress NetworkPolicy is materialized (design 07 A10); and no image or card signature is verified — the chart's eight admission policies reserve who may write, nothing else. `assayd-namespace-labels` reserves five `assayd.dev` namespace labels (`pods-by`, `run-namespace`, `tenant-sync`, `agent-namespace`, `owned-by`) and the `assayd.dev/binding-nonce` annotation to the operator and `admission.extraOperators`; `assayd-gateway-routes` reserves a route on the assayd Gateway's serving listener `http`, or naming no listener, to them, and admits `admission.toolRouteWriters` on any other listener only with hostnames no Agent's serving host can match (design 07 A6.15); `assayd-gateway-backends` reserves `AgentgatewayBackend` creates and updates to them and `admission.backendWriters` (by default `system:masters`), because a Backend's static host can name any in-cluster Service (design 07 A8); `assayd-run-namespace-routes` reserves HTTPRoute and GRPCRoute in run namespaces (labelled `assayd.dev/run-namespace: "true"`) to operators, because a route in a run namespace can reach an Agent's revision Service with no `<agent>-auth` (design 07 A8); `assayd-tool-objects` reserves managed tool routes and policies (those with names matching `^[a-z0-9-]{1,46}-[0-9a-f]{10}-tools$`, or hostnames ending in `.tools.<suffix>`, or the `assayd.dev/agent-uid` label) in the Gateway namespace to operators (design 07 A9); in run namespaces, `assayd-gateway-policies` reserves `AgentgatewayPolicy` writes to the operator and `admission.extraOperators`, and `assayd-api-keys` reserves a `ConfigMap` labelled `assayd.dev/api-keys` to them and `admission.apiKeyWriters` (by default `system:masters`). Each of those seven refuses a create, or an update that changes what it reserves, from anyone else. In every namespace, `assayd-evalsuite-writers` admits an `EvalSuite` create or update, metadata-only edits included, only from a principal the API server's authorizer says may `update` Agents in that namespace, namespace-wide (design 16 §1.1, Q6 (c)). It exempts no identity, so every cluster-wide Agent editor passes it, the operator included; RBAC alone, `get` and nothing else on `evalsuites`, keeps the operator from writing a suite. The chart grants an `admission.extraOperators` identity nothing: its RBAC is the administrator's, and if that lets it update Agents, it passes too. Deletes are RBAC's.

**Guarantees live outside the agent.**

| Concern | Binding | Weight |
|---|---|---|
| Agent identity | **SPIRE** — X.509 SVIDs, auto-rotated | 2 pods |
| Human auth + delegation | **IdentityProvider slot** — default **Zitadel** (Go binary on our Postgres, organizations-native, built-in audit; AGPL, used unmodified); **Keycloak** profile (CNCF incubating); Dex-style federation for BYO IdPs. OAuth token exchange → on-behalf-of chains | 1 pod |
| Runtime authorization (ReBAC) | **AuthzProvider slot** — default **OpenFGA** (CNCF; reuses Postgres): user→agent→tool/subgraph relations + delegation chains checked at the gateway per hop; SpiceDB alternative | 1 pod · plus |
| All agent traffic | **agentgateway** — one Gateway-API-conformant data plane; budgets compiled from CRs | 1–2 pods |
| Isolation | **agent-sandbox** CRD (gVisor/Kata) + default-deny NetworkPolicy (agent reaches only the gateway) | 0 pods |
| Supply chain | **cosign/sigstore** signed images/cards/ModelKits + built-in `ValidatingAdmissionPolicy` | 0 pods |
| Guardrails | Gateway filters | 0 pods |

**Identity, as designed**: SPIFFE identities are pod-attested and never lent — so every principal that needs gateway-enforced treatment gets its own. The operator provisions **`agent-actor`** OAuth clients per agent (so `act` chains name real agents), **`workflow-actor`** clients per workflow (so budgets and ReBAC bite on a shared runtime), and **per-run eval SVIDs** with route grants added at Job launch and revoked at Job end. Hard-mode tenancy runs **per-tenant SPIRE federated to the host trust domain** (`ClusterFederatedTrustDomain`).

### Authorization has three layers

1. **Build-time (k8s RBAC + CEL admission)**: who may create/edit CRs; "prod agents must have eval gates", "images must be signed".
2. **Runtime (ReBAC via OpenFGA)**: may user U invoke agent A; may agent A call tool T / read subgraph S / delegate to B on U's behalf. Delegation chain is a first-class relation → immediate revocation.
3. **Policy-as-config**: `requiresApproval`, budgets, environment scoping, content rules.

**As designed (ADR-0025, design 24)**: ReBAC objects are coarse (CRs, not rows) — entity-level scope stays compiled at the gateway, and the two mechanisms never overlap. Delegated traffic checks **every attested `act` link**, not just the tip; machine hops check the immediate SVID link; lineage headers are governance telemetry and never an authz subject. User↔role facts resolve as **OpenFGA contextual tuples from verified JWT claims** — no directory sync, and revocation rides token lifetime. There is **no fail-open knob**, and enablement is shadow-first by construction.

### Service mesh — deliberately optional, by architecture

Core needs no mesh: by design, all agent traffic crosses one gateway (L7 policy + SPIRE mTLS + observability). *(Today that holds only for traffic sent through the gateway: agent egress is not restricted, and SPIRE is not deployed; see §18.)* 2026 facts: Istio ambient is GA and cheap (ztunnel, ~90% less memory); Istio announced experimental agentgateway support (KubeCon EU 2026). An **`ambient` profile** adds ztunnel-only L4 mTLS for residual traffic (Postgres/NATS); waypoints never (agentgateway is the L7).

### Multi-tenancy — layered, mostly inherited

| Layer | Soft (teams) | Hard (external customers) |
|---|---|---|
| Control plane | namespace-per-tenant + Capsule policy | **vCluster** per tenant |
| Messaging/receipts | **NATS accounts** — per-tenant JetStream isolation | same |
| Data | **Postgres RLS** per tenant + per-tenant KG instances | same |
| Identity | Zitadel **organizations** ↔ tenants 1:1 | same |
| Traffic | Gateway partitions: routes, budgets, egress allowlists per tenant | same |

Enterprise `Tenant` CR = one-object fan-out (namespace/vCluster, NATS account, RLS role, IdP org, gateway partition, quotas).

### Compliance profiles — HIPAA as configuration, not a project

Most HIPAA technical safeguards are emergent: per-action attribution (on-behalf-of receipts), complete audit (receipt stream), access controls (ReBAC), encryption in transit (SPIRE/ambient). The `compliance: hipaa` pack configures the rest: hash-chained receipts + 6-year retention, **BAA model-egress allowlists at the gateway**, mandatory PHI redaction (gateway + ingestion normalize), automatic logoff, break-glass role, encryption-at-rest classes. Extends to SOC 2 / GDPR.

## 07 · Harness & observability

> **Designed, not shipped — and that applies to every bullet below, not to one clause in one of them.** Nothing in this section exists: `go.mod` requires no OTel SDK and no NATS client, and `api/ internal/ cmd/ charts/ config/` contain no span export, no JetStream writer, no OpenObserve, and no `PrometheusRule` or `ServiceMonitor`. An earlier version of this note called out a single clause — alert rules "shipped in the chart, each fixture-tested in CI" — which left the receipt stream and the gateway's spans reading as facts by omission. They are not facts. The bullets are written as intent below; §18 says what runs.

- **Sessions & receipts** *(intended)*: every A2A task through the gateway would be recorded to JetStream — request/response, tool calls, model calls, cost, identity chain — and replayable, so one stream serves as audit log, debugging substrate and eval-data collector. No receipt is written today, because nothing writes to JetStream and the chart deploys no NATS.
- **Traces** *(intended)*: OTel **GenAI semantic conventions**, pinned to a commit SHA (see below — the conventions moved to an unreleased repo, so there is no version number to pin). The gateway would emit a span per hop, which is what gives uninstrumented agents traces at all; OpenLLMetry would add interior spans. The operator emits no spans and exports nothing.
- **Backend** *(intended)*: **OpenObserve** (single binary: metrics+logs+traces). **Phoenix** optional in plus. The chart deploys neither.
- **Golden signals** *(intended)*: task success rate, tool-error rate, tokens/task, cost/task, latency/hop, loop depth, handoff count, termination reasons — with alert rules shipped in the chart, each fixture-tested in CI. **No alert rule ships in this repository and no fixture test exists**, which is also why nothing pages when a degraded state is reported (NFR-8, design 10).

**As designed (ADR-0021, design 04)**: receipts derive from the gateway's own OTel export — one telemetry path, fanned out in the tap, so audit and observability cannot drift. `receipt_id` is **derived from the span** (UUIDv5 over trace+span) so `Nats-Msg-Id` dedup survives retries; delivery is *effectively-once within a sized, alarmed horizon*. Streams are **per-tenant, in the tenant's NATS account**. A **mandatory, non-configurable credential scrub** runs at every capture level. Receipt discrimination is **transport-derived** — only the gateway-SVID export listener mints receipts, so an agent emitting gateway-lookalike spans produces none. The semconv "pin" is a **commit SHA** of the unreleased `semantic-conventions-genai` repo, absorbed solely in the transform.

## 08 · Evals — semantic admission

> **Partly shipped: design 16 §1.1's first slice, built through its ten build steps and the changes the human decided since: design 16 A24, decided by the human on 2026-10-29, wrote the text of #122, built by PR #141, and #123, built by PR #142, and design 16 A25, decided by the human on 2026-11-01, that of #133, built by PR #148, and design 16 A26, decided by the human on 2026-11-01, that of #135, built by PR #149, and design 16 A28, decided by the human on 2026-11-05, that of #144 and #145, built by PR #163, and design 16 A29 option (b), decided by the human on 2026-11-19 and built with the fold for #139. CI measures the chart's floor, Kubernetes 1.33, in its own lanes (ADR-0037).** The chart installs the `EvalSuite` CRD, and the operator runs an eval controller beside the Agent reconciler, with its own work queue and two workers. For a gated candidate that is available, carded and under no recorded `-auth` `Create` or `Lock` — other than a J2 or K2 `Lock` that can finish only through a promotion, with no Gateway-level or foreign traffic policy holding it — it fetches the candidate's card, takes its first `HTTP+JSON` 1.0 endpoint, or its first `JSONRPC` 1.0 one where it has none (design 33), and sends each of the suite's cases to the candidate revision's own Service as one A2A `SendMessage` — not through the gateway, and with no credential — claiming each case in `status.eval` before it sends it, recording each outcome, and writing a `Passed` or `Failed` verdict with the last. The Agent reconciler promotes a gated candidate only on design 16 §1.1's four promotion conditions — a `Passed` verdict in `status.eval`, for the candidate's full digest, against the digest of its suite as read in that pass, with the candidate's card recorded — and otherwise holds it, naming why in `GatesPassed` (`EvalRunning`, `EvalPaused`, `EvalWaitingForAuth`, `EvalCandidateUnaddressable`, `EvalFailed` and others). A failed pair is not evaluated again until its suite is edited. On a gated Agent a pin, `spec.release.targetRevisionDigest`, is refused, `Degraded=True/PinnedRevisionNotEligible`, when it names the candidate the current spec mints, or a revision `status.eval.failed[]` records against the suite in force — unless that suite is missing or cannot be read, or the Agent CRD is too old to keep `failed[]`, when the pin is admitted. Any other pin is promoted without evaluation, under `GatesBypassed=True/PinnedRollback`; until it serves it is judged again on each pass, so a suite edited to one it failed refuses it. A pin to the revision already serving is never refused, and reads `GatesBypassed` only while `status.eval` records no `Passed` verdict for it. Not built: runner Jobs, judges, datasets, and evaluation through the gateway. Who may write a suite is reserved by `assayd-evalsuite-writers`: only a principal who may `update` Agents in the suite's namespace, namespace-wide, so a grant limited to named Agents, or to `patch`, is refused. A principal that can write `agents/status` can forge a verdict, as it can already forge `activeRevisionDigest`.

Agents and models **earn traffic**. Rollout: new version → HELD (no traffic) → Eval Job (DeepEval/Inspect) fed by the ontology-derived golden set + replayed production sessions → gate (score ≥ threshold) → pass: gateway-weighted canary → 100%; fail: rollback with the report in CR status + PR. Production traffic continuously becomes regression data.

**As designed (ADR-0024, design 16)**: the gate runs **once, pre-canary** — canary progression is SLO-judged, not re-evaluated. Datasets and reports are **content-addressed artifacts** binding (dataset, judge, revision) digests, which makes rerun-shopping structurally impossible. Everything **fails closed**: empty dataset, judge unavailable, or budget exhausted means the candidate does not pass. `EvalRunner` is a designed provider slot (DeepEval first, Inspect second; no such interface exists in code yet) with cross-runner parity required on mechanical metrics. Models reuse the same flow with **their own metric family** (quality on a golden set, latency/throughput, refusal-safety, cost per 1k tokens — never per-task, since models have no tasks).

```yaml
kind: EvalSuite
spec:
  runner: deepeval
  dataset:
    goldenSetRef: pa-golden-v3
    fromSessions: {sample: 200, since: 7d}
  metrics: [task_completion, tool_correctness, faithfulness_to_kg, cost_regression]
  gate: {minScore: 0.85, blocking: true}
```

## 09 · Drift & self-healing

> **Designed, not shipped.** No drift detector or remediation controller exists; `ModelDrifted` is a declared condition type that nothing sets.

Detectors write conditions; controllers act; humans see semantic health in `kubectl get agents`.

| Drift | Detector | Action |
|---|---|---|
| KG drift (`KnowledgeStale`) | ontology probe failures; ingestion lag | trigger an ingestion **build Job** (design 14) → alert |
| Model drift (`ModelDrifted`) | hourly canary prompts; embedded-output distance | pin previous model / fallback route |
| Behavioral (`Degraded`) | SLO burn on success rate, cost/task | auto-rollback to last eval-passing version |
| Embedding | centroid distance (core); Phoenix (plus) | re-index the KG |

**As designed (ADR-0025, design 20)**: every automated remediation requires **all four** guardrails — a deploy that **correlates in time** (otherwise the world changed, not the code, and rollback would be superstition), a **rate limit** of one action per target per day (flapping pages instead of looping), a **receipt** under `principal: drift:<controller>`, and an honored **manual-override** annotation. The same detector that set a condition clears it. Baselines **ratchet one way** (explicit rebaseline only). New installs run **alert-only for 14 days** — self-healing earns trust with evidence first. On core tier, rollback targets the last *serving* revision and the escalation says so: "last-serving, not last-proven".

## 10 · ModelHub (plus tier)

> **Designed, not shipped.** No `Model` CRD and no model-operator exist.

`Model` CR: train → package → eval-gate → serve; same EvalSuite gate as agents.

| Stage | Binding |
|---|---|
| Versioning/packaging | **KitOps ModelKits** (CNCF ModelPack) — OCI artifacts, `kit://` URIs, cosign-signed |
| Serving (generative) | **KServe `LLMInferenceService`** — built on **llm-d**: KV-cache-aware routing, disaggregated prefill/decode, scale-to-zero |
| Serving (classic) | **KServe** InferenceService fronting **Triton**/vLLM; **Kueue** for GPU queueing |
| Training | **Kubeflow Trainer v2** TrainJob (SFT/DPO/GRPO; Unsloth landing as BuiltinTrainer) |
| Experiments | MLflow (tracking only) |

**As designed (ADR-0026 + design 25 A1/A2)**: weighted model shifting uses Gateway API `backendRefs` weights, **not** `AgentgatewayModel`, which ADR-0028 records as experimental and disabled by default. KServe **split its API at v0.17**, and the generative path — `LLMInferenceService` — **is built on llm-d**. So the honest statement is that assayd binds llm-d *transitively* through KServe **for generative serving** (the classic `InferenceService` path does not involve it), not "only for one giant model" as v0.1 had it. Generative pools bind at the gateway as a **GAIE `InferencePool`** (OSS in agentgateway), which means KV-cache-aware routing and prefill/decode disaggregation arrive by binding a contract rather than building anything — while budgets, receipts, authz and egress allowlists stay exactly where they always are. Because llm-d is Sandbox-stage and moving fast, assayd pins the two **contracts** (`LLMInferenceService`, `InferencePool`) and never llm-d internals. **KServe runs in RawDeployment mode — a stated constraint, not a default.** It is what lets KServe run without Knative or Istio, which is the only reason binding it respects the pod budget (rule 5) and the meshless core (ADR-0012); Serverless mode is forbidden and CI asserts no Knative CRDs are required. Kits are the **only serving source** (signed, digest-pinned), resolved by a chart-shipped `ClusterStorageContainer` from `kit://` URIs. The shadow InferenceService gets a **candidate-only route admitting just the eval run principal**; general Backend registration happens only on pass. The operator **writes `internal/<model>` pricing rows** at serve time so agent policy compilation can never fail on an unpriced in-cluster model. Traffic shifts at the gateway via virtual models — never a second canary system. Models gate through design 16's flow with **their own metric family** (§08).

## 11 · Developer experience — the golden path

> **Designed, not shipped.** No CLI exists in the repository; none of the commands below can be run.

Target: **empty directory → agent answering from a KG on a local cluster in under 15 minutes.** Lifecycle = five commands: `init → dev → invoke → build → deploy`.

- **Scaffolded**: `assayd init` interview (what/which graph/which tools/which SDK — recommendations with reasoning, never silent) → ~100-line agent **the user owns**.
- **BYO**: per-SDK templates wrap existing agents in A2A + card + Dockerfile.
- **External**: `assayd agent register --endpoint`.
- **Dev loop**: `assayd dev` — k3d/minikube, hot reload, live receipts in the terminal; `assayd eval run --quick`.
- **Deploy**: `assayd build` (buildpacks/ko + cosign + SBOM) → `assayd deploy` (GitOps commit; rollout streams the eval gate).
- **Workflows**: declarative YAML (compiled to DBOS) or code-first DBOS; `assayd workflow test --event fixtures/x.json`.
- **Apps**: `assayd init app` — frontend + typed client + IdP login wired.

Wizard rule everywhere: *the platform asks, you choose* — a blank field the user can't understand is a product failure.

## 12 · Component plan

Sizes: S <1wk · M 1–3wk · L 3–6wk (solo). Phases → §18.

| Component | Owns | Binds | Size | Phase |
|---|---|---|---|---|
| CLI | wizard, dev loop, build/deploy, kg/eval/session/drift verbs | cobra, buildpacks/ko, cosign | L | P1+ |
| SDK templates | A2A wrapper + card + Dockerfile per SDK | a2a-sdk | M | P1 |
| agent-operator | Agent controller: sandbox/deploy, SPIRE entries, routes, directory reg, rollout gating | kubebuilder, agent-sandbox | L | P1 |
| Policy compiler | Agent CR budgets/tools/guardrails + expose → gateway config | agentgateway CRDs | M | P1 |
| Receipt tap | gateway taps → receipt envelopes → JetStream | NATS | M | P1 |
| Agent directory | OASF records in JetStream KV; federates MCP Registry | OASF | S | P1 |
| Identity glue | SPIRE registrar, IdP bootstrap (Zitadel org/Keycloak realm), token exchange | SPIRE, Zitadel/Keycloak | M | P1 |
| Umbrella chart | tiers, profiles (local/prod), e2e CI on k3d+kind | Helm | M | P1 |
| Observability pack | OTel wiring (pinned semconv), dashboards, alerts | OpenObserve | M | P1+ |
| Connector CRD | 3 facets: MCP server, ingestion source, event receiver | MCP, CloudEvents, ESO | M | P2 |
| Ontology spec | KG contract schema: entities/relations/invariants/probes | — | M | P2 |
| Provider adapters | Graphiti first; cognee; BYO passthrough — 6-tool MCP surface | MCP | M ea. | P2 |
| Ingestion pipeline | acquire→extract→resolve→validate→write + extraction QA | DBOS/Argo | L | P2 |
| Probe engine | semantic-readiness runner + conditions | — | M | P2 |
| EvalSuite controller | eval Jobs, dataset builder, gate orchestration | DeepEval/Inspect | L | P3 |
| Session replay | receipts → replayable fixtures | NATS | M | P3 |
| Pack format + installer | signed OCI bundles; `assayd pack` verbs; contract checks | OCI, cosign | M | P3 |
| Knowledge pattern packs | sop-decision-tree, policy-rules, episodic-memory, entity-catalog, qa-corpus | packs | M | P2–P3 |
| Drift controllers | canary prompts, SLO burn, embedding distance; remediations | OpenObserve | L | P4 |
| workflow-operator | Workflow CR → DBOS/Argo; JetStream triggers | DBOS | M | P4 |
| Loop governance | hop limits, A2A cycle detection, kill switch, approval interrupts | gateway+operator | M | P4 |
| App layer | HTTP projection, typed client gen, app templates, release pinning | kro, IdP | M | P4 |
| AuthzProvider (OpenFGA) | ReBAC model, gateway check integration | OpenFGA | M | P4 |
| model-operator | Model CR envelope | KServe, Trainer, KitOps | L | P5 |
| Tenant CR | tenancy fan-out | vCluster, Capsule | L | ent |
| Compliance profile packs | hipaa/soc2/gdpr | packs | M | ent |

### Connectors — MCP-only? Three planes, one rule

**MCP is the only agent-facing connector surface.** But "connector" is three jobs:

| Plane | Shape | Protocol |
|---|---|---|
| Tool | agent ↔ system, sync | **MCP only** (public MCP Registry = catalog) |
| Ingestion | system → KG, bulk | **Build Jobs** running native readers (design 14); declared by a Connector's ingestion facet (results reach agents via the KG's MCP surface) |
| Event | system → platform, async | **CloudEvents → JetStream** → Workflows |

One `Connector` CR declares a system-of-record with three optional facets; credentials once (Secrets/ESO; OAuth token exchange for user-delegated).

## 13 · Graph engineering

> **Designed, not shipped.** No `KnowledgeGraph` CRD, no CLI and no provider adapter exist.

### The ontology document

One reviewed YAML artifact per domain — entities, relations, invariants, probes. Everything derives from it.

### Creating a graph — three starting points, zero infrastructure

**You bring documents and review an ontology; Kubernetes runs everything else.** Conditions: `Ingesting → Validating → ProbesPassing → Ready`.

1. **From a knowledge pattern**: `assayd kg init --pattern sop-decision-tree --from connector/sharepoint-sops`.
2. **From scratch with a proposed ontology**: sample 20–50 docs → platform *proposes* (with reasoning) → human edits → lock v1. Never silently generated.
3. **BYO graph**: wrap in a provider adapter; gains probes + versioning.

### Knowledge patterns (packs)

| Pattern | Source | Graph shape | Agents get |
|---|---|---|---|
| `sop-decision-tree` | SOPs, runbooks | walkable procedure graph (Step/Decision/BRANCH(condition)/Role/ON_EXCEPTION) | `next_step(state)` — walk, don't retrieve; path citations; invariants (Decision ≥2 branches, paths terminate) + one auto-probe per branch |
| `policy-rules` | policies, contracts | clause/applicability/supersession | "does X apply, effective when" |
| `episodic-memory` | tickets, incidents | bitemporal event graph | "what changed, what did we know when" |
| `entity-catalog` | product/org/CRM | entity–relation | lookups, joins, traversals |
| `qa-corpus` | FAQs, wikis | question-intent | grounded answers w/ citations |

### Ingestion pipeline

acquire (connector facet) → normalize (chunk·dedup·PII) → extract (ontology-guided LLM) → resolve entities → **two gates** (invariants hold? extraction P/R ≥ bar on a labeled sample?) → write + provenance (source·ts·bitemporal) → snapshot vN → probes → Ready. Failing batches are quarantined — never silently degrade a live graph.

**As designed (ADR-0023)**: `ontology/v1` is normative — a closed type system (no `ref()` attrs: entity-to-entity facts are relations; no arrays or nesting), canonical relation references as full triple strings, closed invariant/recipe/generator sets that packs *use* but never define, a **normative Pydantic derivation table** (entity descriptions are the extraction prompt, so their composition is part of extraction quality), probes requiring `via` (the question text is a label, never the executable), and a `migrates` grammar that makes breaking changes announce themselves. Gate A gates on the **Wilson lower bound** of pooled precision/recall — advisory under `LabelsSparse` until n ≥ 200, because a gate that flakes teaches operators to override it. Builds are **Jobs-with-DBOS with a park/resume lifecycle**: on a review pause the Job exits (0 pods is true even mid-review) and the operator relaunches it on resolution.

### The provider adapter interface (the whole pluggability contract)

Six MCP tools: `search` · `neighbors` · `get_context_bundle` · `cite` · `schema` · `probe`. Beyond six = provider-specific bonus, invisible to portable agents.

### Operations

Snapshot per change (namespace-per-version); `assayd kg diff v11 v12`; re-embedding = version bump; PII redacted at normalize; per-agent subgraph scoping injected by the gateway and enforced by the provider (design 01 A1).

## 14 · Loop engineering

> **Designed, not shipped.** No lineage, approval-voucher or kill-switch code exists in the operator.

Two loops, separated: the **inner loop** (user-owned scaffold) and the **governance ring** (platform-enforced at the data plane — holds for black-box agents).

- **Inner loop** (~100 lines, yours): assemble (card + KG bundle + skills) → act (via gateway) → observe → stop-check. Skills = versioned, governed instruction assets loaded per task by a router. Named termination reasons: `goal_met · budget · max_depth · timeout · interrupted`. Receipt per iteration.
- **Governance ring**: budgets (tokens/$/wall-clock) → terminate with reason `budget`; hop limit + A2A cycle detection; approval interrupts; kill switch; loop metrics with alert rules (designed; none exist yet).

**As designed (ADR-0025, design 22)**: lineage enforcement is **stateless in-proxy CEL** over a gateway-owned header — no cycle-detection service, no shared state; the lineage *is* the state, and client-supplied values are stripped. Default is **any-revisit-denied**, with opt-in occurrence-counted reentry (`allowReentry`/`maxVisits`) for legitimate callback patterns. Approvals are **durable typed pendings**: the interceptor records the request and returns a retryable `APPROVAL_PENDING`; on approval it issues a **single-use voucher the gateway consumes** — the operator binary never sits in the tool-call data path. Kill is a **sticky guard state**, exited only by explicit revive.

## 15 · Extension model — the pattern charter

> **Designed, not shipped.** None of the provider slots below exists as an interface in code, and no `Pack` CRD or CLI exists.

**Two planes, hard boundary**: slow plane = engine (operators, gateway binding, substrate — ships rarely); fast plane = **technique plane** (ontologies, skills, policies, filters, drivers, templates — versioned data artifacts). New technique = artifact publish, never a platform release.

**Seven meta-patterns** (Claude Code is the model): microkernel · behavior-is-data · closed primitive set (**five primitives**: Agent/A2A, Tool/MCP, Event/CloudEvents, Resource/CRD, Artifact/OCI — a sixth needs a core RFC) · lifecycle hooks (pre-hop/post-hop; pre-reconcile/post-rollout/on-condition) · convention discovery (labeled CRs, well-known OCI paths) · versioned contracts N/N−1 + conformance · **packs**.

**Four sockets + triage**: capability → provider slot (planned to ship first: KnowledgeGraphProvider, IdentityProvider, AuthzProvider, EvalRunner; reserved: MemoryProvider, DriftDetector, SandboxProfile — none exists as an interface in code yet) · traffic → gateway filter · lifecycle → new CRD + separate controller · practice → template/skill. Fits none → core RFC (must stay rare).

**Packs**: one signed OCI artifact bundling filters/skills/templates/drivers/CRs with a manifest declaring socket contracts. `assayd pack install context-compaction` → filter live on all agents, template + skill indexed, no redeploys, rollback = uninstall.

**Enforcement**: every feature proposal names its pattern + socket; engine changes presumed wrong until an RFC proves the five primitives can't express it.

**As designed (ADR-0024, design 18)**: `pack/v1` has a **closed facet catalog** (filters, skills, templates, patterns, readers, catalog, runners, dashboards, signals) — a new facet kind is a contract revision, which is what keeps packs data. **Exactly one has been granted**: ADR-0026 approves a tenth, `profile`, for compliance bundles — named as an exception rather than absorbed silently. Pack CRs are cluster-scoped; trust roots in a **signer allowlist** with provenance displayed wherever pack content is offered. Because multiple sources can now contribute to one gateway concern, filters carry **priority bands** and merge deterministically — platform and compliance bands outrank pack bands by construction, and a same-field collision is a hard install error. Pack filters route **through the policy compiler**, so a pack cannot become a gateway-config backdoor.

## 16 · Competitive positioning

> **The assayd column states the target, not what ships.** Only the gateway-path row is true today, and the eval-gating row in part: eval-as-admission is built only as design 16 §1.1's narrow slice — blue/green, one suite of A2A cases per Agent, sent to the candidate's own Service and not through the gateway (§08). Session replay, drift controllers and the Postgres+NATS substrate are designed, not built.

| | kagent (CNCF/Solo.io) | Rossoctl (ex-Kagenti, IBM) | Dapr Agents | assayd |
|---|---|---|---|---|
| Agent model | prompt+tools config run by own ADK engine | framework-neutral intercept | Python framework on actors | any container speaking A2A |
| Domain | none (ops tools) | knowledge-base service | none | **versioned KG contract, ontology-first** |
| Eval gating | — | — | — | **eval-as-admission + session replay** |
| Drift/self-heal | — | partial | retries | **semantic conditions + controllers** |
| Footprint | moderate | heavy (16GB/4c dev) | Dapr runtime | **≤8 pods, Postgres+NATS the only substrate** |
| UI stance | UI early | UI-led | n/a | CLI + security first |

kagent answers "how do I run an agent on k8s"; assayd answers "how do I run an agent I can trust with my business" — kagent interoperability in v0.6 is route governance only (#84, design 29 option A): a guide puts the gateway's API-key authentication and group authorization in front of one kagent agent; nothing gates kagent revisions. **Checked against the tag, 2026-09-05**: kagent v0.10.0 (released 2026-09-04) carries a `BYO` arm on its `AgentSpec` — "a user-provided container image … expects it to serve the agent over the A2A protocol on port 8080" — so framework neutrality and BYO A2A containers are **shared capability, not a moat**. kagent is a prospective integration target, not a straw man. Whatever assayd is for has to survive that sentence. Palantir AIP validates ontology-first at $-scale; assayd is its open, lightweight, k8s-native expression. Eval-gated rollout is 2026 best-practice *as SaaS + scripts*.

**The sentence that used to close this section is withdrawn, and is quoted here rather than deleted.** It read: *"nobody ships it as a k8s primitive — 12–18-month window."* Both halves are wrong, and the decision record said so before this line was written. **ADR-0006's context correction of 2026-08-22** retracted that exact number after an adversarial prior-art scan: Flagger holds a canary at weight 0, exposes a `-canary` service its own docs call available "only during the canary analysis… for conformance testing", runs `pre-rollout` hooks before any traffic reaches it, and records the outcome in `status.conditions` with a reason; Argo Rollouts' `prePromotionAnalysis` + `previewService` is a near-tie; and gating promotion on quality against a baseline is TFX "blessing". The rollout mechanics are mature Kubernetes prior art and the gate content is mature ML prior art. **ADR-0030 then withdrew the first-mover framing outright.** §19 carries the same retraction against the risk row that sold it. **No window is claimed.** What assayd composes may still be worth building; a head start is not the argument for it, and this roadmap selling urgency its own decision record had already rejected is the defect, not the composition.

### Open source and enterprise — the split

**Apache 2.0 core** (CNCF path open, no AGPL adoption tax, no BSL community damage). Open-core by component, never by crippling the core. **Single team free; organizational scale paid**:

- OSS: the full loop for one team — runtime, KG + patterns, evals + gating, drift, receipts, packs, CLI, exposure, Apps — **and SSO**.
- Enterprise: `Tenant` CR + hard multi-tenancy fan-out, compliance profiles + audit reporting, **SCIM and directory sync**, fleet management, advanced governance, support.
- **`SSO/SCIM` is what the enterprise row used to read, and the SSO half is withdrawn.** ADR-0015's own Decision says "never paywall correctness or safety" and then listed SSO among the enterprise modules, which contradicted the rule in the same paragraph. **Amendment 1 (2026-09-10) settled it against the list**: CISA's Secure-by-Design guidance puts single sign-on "in the base offering" with no SSO tax, and paywalling authentication is now the practice being named rather than a neutral default. **SSO is free core.** SCIM, fleet management, hard multi-tenancy and compliance reporting stay paid — they are scale, not safety.
- **Never paywall correctness or safety** — evals, receipts, signing, drift stay open. Trust is the funnel.

## 17 · Weight budget — core tier

> **Designed, not shipped.** The chart deploys one workload today — `assayd-agent-operator`. The budget below is the target.

agent-operator **2 at the default profile** (the only assayd-code workload, and `operator.replicas: 2` under `profile: prod` — one active, one never-Ready standby holding the lease) · agentgateway 1–2 · SPIRE 2 · Zitadel 1 (on our Postgres) · NATS 1 · Postgres 1 · OpenObserve 1 — **9 pods at the low end and 10 at the high end.** At `profile: local`, which collapses replicas to 1, it is 8 and 9.

**The "≈ 8 pods" this ledger used to print was arithmetic it does not do, and the first attempt at this correction got it wrong in the flattering direction.** That attempt kept "agent-operator 1 (the only assayd-code pod)" and made the total 8–9, on the reasoning that the chart renders one *workload*. The row counts **pods**, and the operator renders **two** at the default profile. So the **target** ledger is **9–10** against a budget of **8** — over by one before the gateway's second replica is counted at all.

**Be precise about which ledger is blown.** The *target* above does not fit rule 5 at the default profile. The chart **as rendered today** does: it deploys only the operator, and `TestCorePodBudget` passes at **2/8**. Nothing is over budget now; what is over budget is the system this section describes, if it were built as written — and closing that gap means collapsing a row, raising the budget in an ADR, or making `profile: local`'s single replica the core-tier shape. The gate never read the prose: `TestCorePodBudget` sums `spec.replicas` over the rendered Deployments and StatefulSets, adds one per DaemonSet, and compares against `const budget = 8` (`test/chart/chart_test.go`), so what is enforced is whatever the chart renders. The chart renders no gateway pods: by default no Gateway at all, and with `gateway.managed` only a Gateway object and its Namespace, whose proxy pods the separately installed agentgateway controller creates and the gate does not count (§18).

**Beyond core, as designed**: `plus` adds workflow-operator (a standing controller) + workflow-runtime (which scales 0→N with trigger registrations) — +2, OpenFGA with its co-located ext-authz adapter (+1), model-operator (+1), and optionally Argo and Phoenix. Enterprise adds tenant-operator (+1). Per managed knowledge graph: adapter + backend (2 workload pods). Generative serving adds KServe's `llmisvc` controller at plus tier and **+1 endpoint-picker (EPP) per inference pool** alongside the vLLM serving pods — the same workload category (design 25 A1). A hard-isolated tenant costs ~4–5 pods core-only (NATS, Postgres, Zitadel, OpenObserve and the gateway stay shared), +2–3 at plus.

**The budget is CI-enforced, not aspirational**: one CI step, `make chart`, runs `TestCorePodBudget`, which counts rendered pods, and `TestStatefulDependencyAllowlist`, which checks stateful workloads against a reasoned allowlist, both in `test/chart/chart_test.go` — a PR that adds either fails unless it edits the ledger in the same commit.

Runs on k3d or kind (1.33+; Helm refuses 1.32, ADR-0037): no LoadBalancer requirement, `local-path` storage, no managed-identity deps; sandbox degrades gracefully (`SandboxDowngraded` condition, never silent); named `--profile local` collapses replicas explicitly. CI runs e2e on k3d + kind on code-changing PRs; docs-only PRs skip them. Managed clusters are not tested.

## 18 · Build order

1. **P1 (wks 1–3)**: agent-operator + CLI skeleton + substrate chart. *Demo: two agents from different SDKs collaborate, fully traced.*
2. **P2 (wks 4–6)**: KnowledgeGraph CRD + Graphiti provider + probes. *Demo: swap domains by swapping one CR.*
3. **P3 (wks 7–9)**: EvalSuite + gated rollout + session replay. *The flagship demo.*
4. **P4+**: drift → budgets/governance → App layer → authz. **P5**: modelhub. **ent**: Tenant, compliance.

Discipline: the differentiation only exists once P2/P3 ship — never polish the runtime layer at their expense.

**Status — read this before the build order above.** An earlier version of this line said all five phases were "designed and approved (27/27, each critique-passed)". **That was false and is withdrawn.** It is the same sentence `CLAUDE.md` records as "the first thing every contributor read", and it survived here after being corrected everywhere else. Design 02's own header says it is not approved. Designs 03 and 16 are each approved only in part, which parts `docs/designs/README.md` lists, and each says the rest is not approved and must not be implemented. A design's own Status line is the source of truth and beats any summary — including this one; `docs/designs/README.md` summarises it (ADR-0030 Amendment 1). Every approval the human has given is listed in `docs/designs/README.md`, design 30's first slice (the whole of design 30, 2026-12-07) among them; no design beyond that list is approved by the human. Until 2026-09-23 twenty-three Status lines, 04–15 and 17–27, opened "approved" on the strength of a critique PASS, and the human corrected them that day.

**The build order above is superseded by ADR-0030 and is kept for context, not as a plan.** The delivery commitment is now **one end-to-end slice**, not five phases: a single-team managed-container Agent, one pinned gateway release, one identity mechanism, carried until one agent completes one A2A task and one MCP tool call through the gateway with a disallowed principal failing against a permitted control. Designs **21, 23, 25, 26, 27** and the unimplemented parts of **11–14** and **18–19** are **hypotheses** — research retained, not prerequisites and not supported promises.

**What actually runs today** is narrower than any section above implies: the agent-operator, its CRD, the chart, an agent that answers through a real gateway, an MCP tool call through it, and a principal refused by identity at it. **The policy compiler is two slices deep.** With `gateway.enabled`, an Agent whose auth compiles to API keys — every Agent with `auth: apikey` or no `expose.a2a` — gets, unless `spec.budget` is stored, a per-Agent `<agent>-auth` `AgentgatewayPolicy` (API-key authentication plus one CEL rule admitting the group named for the Agent's namespace), and a **new** one's route is published only after an anonymous request through it gets `401`; `auth: none` compiles to no policy and a marker label, and `oauth` or a stored `spec.budget` is `PolicyCompileFailed`. For each complete `spec.tools` binding of the serving revision, and of a revision at the gate on the tool hosts that the serving one does not use (with `requiresApproval` unset or false), whatever the Agent's auth mode, it also writes a tool route and an `AgentgatewayPolicy` in the Gateway namespace. On a host that the serving revision uses, policy content comes from that revision's binding, so a held candidate's change there takes effect only once that candidate serves. A gated candidate's binding on any other host is published before its evals, with the candidate's own content ([design 39](designs/39-evals-under-own-tool-policy.md)). The current spec can still withdraw the published policy before any promotion: removing the binding or its `backendRef`, or setting `requiresApproval: true`, starts the withdrawal. Omitting `allowedTools` alone does not. In addition, `ToolPolicyApplied=True` reports control-plane convergence, not enforcement on every proxy. That policy holds the tool allowlist and an optional per-minute rate limit, against an administrator-approved `AgentgatewayBackend` (design 30). **That is all it enforces**: no `AgentgatewayBackend` is emitted, no budget is enforced, and agent egress is not restricted, so tool policy governs only calls sent through the gateway. A route published before the compiler, or one whose status was lost (for example by a backup restore), is refused as `Adopt`: no new policy is written and authentication is not guaranteed (`GovernanceSkipped=CompilerUpgradeUnsupported`) until the Agent is deleted and created again, or K2 locks it in place. Editing `spec.expose.a2a.auth` to `apikey` does that only while `status.auth.transaction.refusedMode` is not `apikey` and no `spec.budget` is stored, so an Agent refused while it asked for `apikey` — the default — must be edited to `none`, left until `refusedMode` reads `none`, and only then edited to `apikey`. A `Create` or `Lock` holds at `ProbingAfter`, reason `GatewayAuthPolicy`, while a policy on the assayd Gateway could have answered its probe, or while the Gateway admits ListenerSets or cannot be read. A served API-key Agent beside a Gateway-level policy that could widen or bypass its authentication keeps serving, but reads `GovernanceSkipped=True` and `PolicyApplyIncomplete=True`, reason `GatewayAuthPolicy`, and is `Degraded`. One probe proves one gateway replica (`AuthVerifiedOnOneReplica`). The chart ships no Gateway by default; with `gateway.enabled: true` **and** `gateway.managed: true` and other settings (see `values-quickstart.yaml`), the chart renders one (published charts from 0.6.0). `docs/status.md` carries the current position; `docs/designs/02-agent-crd-operator.md` §5 is the authoritative list of what is stated and not enforced.

## 19 · Risks held honestly

| Risk | Posture |
|---|---|
| OTel GenAI semconv churn | pre-stable and now in an unreleased repo; pin a **commit SHA** (§07), absorb renames in the transform |
| A2A maturity | gateway absorbs protocol quirks in one place |
| kro young | App layer last; plain CRs work without it |
| Rossoctl convergence on security layer | compose it if it stabilizes; assayd's own work is §04+§08+§09 |
| DBOS ceiling | Temporal is the known escape hatch — a wall to hit, not pre-build for |
| Eval-gating idea in the air | **No first-mover window is claimed.** An earlier row here sold 12–18 months; ADR-0006 had already retracted exactly that, recording eval-gating as "**Not a differentiator** — describe it externally as eval-gated progressive delivery in the Flagger/Argo lineage." The roadmap was selling urgency its own decision record rejected. Build order discipline stands on its own merits |
| Two reviews not fully independent | Designs 01 and 02 were critiqued in the session that authored them; both carry the caveat and are flagged for re-critique before implementation |
| Research has a shelf life | Notes are dated 2026-08 and 2026-09 with re-verify dates; pinned versions (the agentgateway floor, the semconv SHA, Unsloth's BuiltinTrainer status) will move. **R1 is not what tracks that, and this row used to say it did**: R1 is the policy-overlap question, and it is CLOSED — see §20, which is the one authority on it. The gateway version was settled separately by ADR-0028 |
| Design ≠ validated | These plans survived adversarial review, not execution. **The gateway half of this row is out of date and is corrected in §20**: policy-overlap behaviour is no longer waiting on a first implementation, and the "reproducing test" this row promised is not owed — R1 was answered from agentgateway's source and closed on 2026-08-27, and `make conformance` plus `make conformance-cluster` now measure the dependency against real gateways. What first implementation still has to test, and no review can: DBOS-in-Job resume and interpreter determinism, neither of which exists in code |
| Zitadel AGPL | used unmodified/self-hosted (fine); Keycloak profile exists for allergic enterprises |
| **agentgateway's steward was never named here** | It is Apache-2.0 and **Linux Foundation-governed, under the Agentic AI Foundation** — co-founded by Anthropic, Block and OpenAI — rather than CNCF. Recorded as a risk **reduced**, not merely a difference: the most load-bearing external dependency in this stack sits in a neutral foundation alongside **MCP**, so the two contracts assayd is least able to replace are governed together. It is also the one dependency not on the CNCF track, and ADR-0015 Amendment 1 makes AAIF assayd's own target for that reason (`research/licensing-open-core-2026-09.md`) |

## 20 · The decision record

Most claims above are backed by an ADR and a design that survived adversarial critique — but **"critique-passed" is not "approved", and no central design is approved whole**: 02 is not approved, and 03 and 16 are approved only in part (`docs/designs/README.md` lists which parts). Surviving a review is evidence about the prose, not about the component. The corpus lives in the repo: [`docs/decisions/`](decisions/) (ADRs; 0020 and 0033 are superseded), [`docs/designs/`](designs/) (component designs, indexed by [`README.md`](designs/README.md), plus `reviews/`) and [`docs/research/`](research/) (dated notes plus the `paper/` set).

### ADRs

Every file in `docs/decisions/` has a row; `test/docs` enforces that. Status is read from each ADR's own `Status` line.

| # | Decision | Status |
|---|---|---|
| 0001 | Neutral codename; rename before release | accepted; Amendment 1 (2026-09-09) records the rename to **assayd** as done |
| 0002 | The lightweight doctrine (six rules) | accepted |
| 0003 | Open standards only; thin bindings | accepted |
| 0004 | Postgres + NATS; DBOS not Temporal | accepted |
| 0005 | The domain is a versioned KG contract | accepted |
| 0006 | Eval-gated progressive delivery | accepted; **context corrected 2026-08-22** — the first-mover window it had claimed is retracted (§16, §19) |
| 0007 | Drift is a controller concern | accepted |
| 0008 | The extension pattern charter | accepted |
| 0009 | Connectors — MCP-only agent-facing | accepted |
| 0010 | Identity slot; Zitadel default | accepted |
| 0011 | Three authz layers; ReBAC slot | accepted |
| 0012 | No mesh in core; ambient profile | accepted |
| 0013 | Layered tenancy; Tenant CR fan-out | accepted |
| 0014 | Compliance as profiles; HIPAA first | accepted; Amendment 1 (2026-09-04) |
| 0015 | Apache 2.0 core; open-core by component | accepted; Amendment 1 (2026-09-10) — SSO moves to the free core, foundation target is AAIF |
| 0016 | Apps are shippable products; BFF-less | accepted |
| 0017 | `kgp/v1alpha1` — the KG provider contract | accepted; amended 2026-08-22 (6 query + 7 admin tools) |
| 0018 | FalkorDB managed default (SSPL caveat) | accepted |
| 0019 | Agent revisions, card SoT, materialization | accepted |
| 0020 | Policy compiler: fail-closed, two-tier budgets | **superseded by ADR-0028** (2026-08-27). Content frozen; cite the live one |
| 0021 | `receipt/v1` — derived identity, tenant streams | accepted |
| 0022 | P1 infrastructure (designs 05–10) | accepted |
| 0023 | P2 knowledge layer (designs 11–15, 19) | accepted |
| 0024 | P3 semantic admission (designs 16–18) | accepted; Amendment 1 (2026-09-14) — the human approved design 16's **first slice** only |
| 0025 | P4 governance (designs 20–24) | accepted |
| 0026 | P5 + enterprise (designs 25–27) | accepted; Amendment 1 (2026-09-04); **Amendment 2 (2026-09-23) withdraws its "27/27 approved · implementation may begin" consequence** |
| 0027 | CRD ergonomics: nesting must discriminate | accepted, r2 after an independent critique returned REVISE |
| 0028 | The policy compiler binds agentgateway v1.4.1, proves convergence rather than enforcement, and publishes no budget bound | accepted 2026-08-27, **supersedes ADR-0020**; Amendment 1 the same day — decision 3 was written before the execution spike and the spike refuted it |
| 0029 | An Agent's workload and revision material live in an operator-owned run namespace | accepted 2026-09-04 |
| 0030 | Narrow delivery to one end-to-end slice; the other designs become hypotheses | accepted 2026-09-05. **This is the ADR that governs what may be claimed anywhere in this document**; **Amendment 1 (2026-09-23)** — a design's own Status line, not the README, is the source of truth for its status; **build steps (5) and (6) superseded by ADR-0036** |
| 0031 | Gate surface — resources, rollback, and where external Agents' resources live | accepted 2026-09-05; two of its three are contracts design 02 still owes |
| 0032 | A tool allowlist is required, not optional — the mistake is rejected at apply time | accepted 2026-09-10 |
| 0033 | Slice auth: API keys per Agent, no live tightening | **superseded by ADR-0034** (2026-09-11). Content frozen |
| 0034 | Slice auth follows the current spec and narrows in place only on a probe | accepted 2026-09-11, **supersedes ADR-0033**; Amendments 1–6 (2026-09-11 → 2026-09-15) |
| 0035 | NFR-2 allowlist: two substrates, one sink, one set of keys | accepted 2026-09-29; Amendment 1 (2026-09-30) |
| 0036 | assayd is the gate and policy layer; lightweight design track; designs 03 and 16 frozen | accepted 2026-12-05; **supersedes ADR-0030's build steps (5) and (6)** |
| 0037 | The Kubernetes floor is 1.33, and a CI lane measures it | accepted 2026-12-11; supersedes the 1.30 floor, including design 16 §1.1 Q6 (c)'s |
| 0038 | Service account tokens identify an Agent to its tools until SPIRE is built | accepted 2026-12-24; interim, opt-in; does not supersede ADR-0010 |

### Designs by phase

| Phase | Designs |
|---|---|
| **P1** | 02 agent-operator · 03 policy compiler · 04 receipt tap · 05 directory · 06 identity · 07 chart + CI · 08 CLI · 09 SDK templates · 10 observability |
| **P2** | 01 kgp contract · 11 Connector · 12 ontology/v1 · 13 Graphiti adapter · 14 ingestion + extraction QA · 15 probe engine · 19 knowledge patterns |
| **P3** | 16 EvalSuite + gate controller · 17 session replay · 18 pack format + installer |
| **P4** | 20 drift controllers · 21 workflow-operator · 22 loop governance · 23 App layer · 24 AuthzProvider |
| **P5 / ent** | 25 model-operator · 26 Tenant CR · 27 compliance packs |

### Open items carried into implementation

**"The design phase is complete" is what this line used to open with, and it is withdrawn.** It was never true in the sense it invited — design 02 is not approved by its own header, and designs 03 and 16 are approved only in part — and ADR-0030 then narrowed delivery to one end-to-end slice and demoted five designs to hypotheses. The design phase produced a corpus, not a finished plan. Five items below were deliberately carried forward rather than closed on paper; two have since closed, and the rows say so:

| Item | Nature |
|---|---|
| **~~Research item R1~~ — CLOSED 2026-08-27, by source** | Same-level conflicts iterate a randomly-seeded `HashSet`, so the winning policy varies **per replica and per restart** while both report `Accepted`+`Attached`. Worse than "not crisply documented": it is nondeterministic by construction. One-concern-per-policy is therefore **load-bearing**, not a diffability preference, and needs no reproducing test (`research/agentgateway-v1.4.1-2026-08.md` §7) |
| **~~Re-critique of designs 01 and 02~~ — CLOSED 2026-08-22** | Both independently re-critiqued: `01: PASS — 1 outstanding`, `02: PASS — 2 outstanding`, all three residuals since cleared. The exercise justified itself — designs that had passed self-review yielded one blocker and 19 findings |
| **Pinned third-party versions** | **agentgateway is settled and was wrong**: there is no 2.x — the compiler's floor is **v1.4.1** (ADR-0028), and the old note cited a stale docs path that still returns HTTP 200. **A floor is not the only version that runs, and naming it alone read as though it were.** Two releases are exercised, on purpose: `hack/conformance-cluster.sh` provisions `AGW_VERSION` (**1.4.1**) for design 03's cases — the release the design is pinned to — and `SLICE_AGW_VERSION` (**1.8.1**) for the slice cases, and `hack/e2e.sh` runs the operator's own e2e on **1.8.1**. ADR-0030 holds design 03 closed until the v1.4.1 spike is re-run against 1.5.0, which added `maxConcurrentRequests`, absent in 1.4.1 and bearing directly on the unbounded-concurrency result that voided the budget ceiling. Virtual models (`AgentgatewayModel`) are **experimental and off by default**, so nothing may treat them as stable. Still moving: the semconv commit SHA, Unsloth's BuiltinTrainer status, and the **`LLMInferenceService` / `InferencePool` contracts** (the fastest mover — llm-d went v0.5→v0.6 in two months) will all move; research notes carry re-verify dates |
| **Design 18's `skills` facet has no declared format** | Under ADR-0003 that is an invented standard by omission. **Agent Skills** (agentskills.io — Anthropic-originated, released open, adopted by ~45 clients including Cursor, Copilot, VS Code, Gemini CLI, Codex, OpenHands, Goose, Spring AI, Pulumi, Snowflake) specifies exactly this unit, and its progressive-disclosure tiers map onto design 18 §4's existing indexing rule. Proposed binding in `research/agent-skills-standard-2026-08.md`; needs an ADR and a design 18 amendment **before** design 18 is implemented, since the later cost is a pack-format migration |
| **Partly execution-validated (2026-08-29)** | Gateway policy behaviour **is** now measured, not assumed: `make conformance` pins the dependency's schema from the digest-vendored chart, and `make conformance-cluster` measures apply/attach status, negative burst, the unit enum, the inert-route 500 and NACK-retains-old-config against a real **v1.4.1** gateway (`research/agentgateway-v1.4.1-spike.md`), plus the slice cases against a real **v1.8.1** one — the same script provisions both, and the row above says why. Still unvalidated by execution: DBOS-in-Job resume, interpreter determinism, and every mechanism in designs 02/03's amendment set, none of which exists in code |

### Process note

Each design ran draft → independent adversarial critique → revision → re-critique. **The last step was not approval.** A design that survived that loop was critique-PASSED, not approved: the human's approvals, by design and part, are listed in `docs/designs/README.md`. An earlier version of this sentence ended "→ approval", and twenty-three Status lines said "approved" on the same reading until the human corrected them on 2026-09-23. Roughly 150 findings were raised and fixed, including **three blockers** that would otherwise have shipped as real defects: a **circular revision hash** (a content hash depending on a value only knowable after the workload it identifies had run), **non-deterministic receipt IDs** (which silently defeated the dedup audit integrity rests on), and — the most security-relevant — **non-atomic policy apply**, which left fail-open windows where a route could serve traffic before its auth and rate-limit policies were accepted; that one produced ADR-0020's fail-closed apply ordering (ADR-0020 is itself now superseded by ADR-0028, which found the barrier it specified proved parsing rather than attachment). Where a design amended another, the delta is recorded as a numbered amendment in the amended design — design 02 carries **seventy-seven**, A1–A77, the tip dated 2026-09-22. This sentence read “eleven (A1–A11)” for as long as design 02 has had sixty-five more, and then “seventy-six, A1–A76” after A77 merged, which is what a hand-maintained count does.
