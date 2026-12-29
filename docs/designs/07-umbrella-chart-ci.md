# Design 07: Umbrella chart, profiles, e2e CI

- **Status**: **not approved by the human** — critique PASS at r2 (reviews/07-review.md) · ADR-0022 · amendments A1–A6 below; A5 (2026-09-03), A6 (2026-09-09), A6.10 (2026-09-10), A6.11, A6.12 and A6.13 (2026-09-11), A6.14 (2026-09-12), A6.15 (2026-09-14), A6.16 and A6.17 (2026-12-05), A7 and A8 (2026-12-07), A9 (#79 PR1), A11 (2026-12-24, #177) not yet critiqued · **Corrected 2026-09-23 by the human's decision**: until then this line opened "approved". The human has not approved any part of this design; a critique PASS is evidence about the prose, not an approval. The human's approvals, by design and part, are listed in `docs/designs/README.md`.
- **Phase**: P1 · **Size**: M · **Date**: 2026-08-20
- **ADRs**: 0002 (rules 5/6), 0012 (ambient profile), NFR-1/3/7/8 · interfaces: every P1 design (it packages them)

## 1. Purpose & scope

The single `helm install assayd` that stands up the core on anything from a laptop kind cluster to a prod fleet — plus the CI that makes NFR-3 ("runs anywhere") enforced rather than aspirational. In scope: chart structure, tiers, profiles, dependency handling, upgrade/versioning discipline, the e2e matrix. Out of scope: app-level packs (design 18 installs those).

## 2. Doctrine & charter gates

- **Plane**: slow (distribution of the engine). **Pods**: none of its own — it *is* the §17 budget's ledger: the chart renders exactly the budgeted set, and a CI check counts rendered pods against NFR-1 (a PR that adds a pod fails CI unless the budget doc changes in the same PR — the "written justification" gate made mechanical).
- **Stateful deps / disk**: CI checks rendered manifests against an **explicit versioned allowlist with reasons** (`stateful-allowlist.yaml`: `postgres`, `nats` — substrate (rule 2); `openobserve` — observability sink, not substrate; anything else fails). Adding an entry means touching the allowlist file in the same PR — the justify-in-PR property, made passable by the chart's own baseline (r1 f1). **SPIRE server's datastore points at the platform Postgres** (supported upstream) — one less PVC (r1 f1).
  *Note (2026-09-29): superseded in part by ADR-0035, which the human decided on 2026-09-29; the bullet above is kept, not rewritten. The allowlist lives in the Go test, not in a `stateful-allowlist.yaml`. It matches an object on Helm's `# Source:` path, kind and name, not a name. Its entries are substrate (Postgres, NATS JetStream), sink (OpenObserve, on the `openobserve-standalone` chart) or key material (SPIRE's CA signing keys), and a new entry needs an amendment to ADR-0035, not only an allowlist edit. "One less PVC" is false at spire 0.30.2's defaults: pointing the datastore at Postgres leaves the PVC that holds the CA keys, which ADR-0035 D2 admits as key material. The replacement test was owed, and was built on 2026-09-30 (ADR-0035 Consequences, *Built*).*
- **Charter line (r1 f8)**: slow-plane distribution; primitives Resource (rendered CRs/manifests) + Artifact (the chart itself as signed OCI); the chart *ships* sockets, defines none.

## 3. Chart structure

```
charts/assayd/                    # umbrella
  Chart.yaml                     # pinned dependency versions (renovate-managed)
  values.yaml                    # tier: core; profile: prod (defaults)
  values-local.yaml              # --profile local
  charts/                        # vendored/pinned subcharts
    agent-operator (ours)        # + CRDs, admission policies, receipt-tap mode config
    agentgateway                 # pinned ≥ the OSS token-exchange release (design 06/research)
                                 # gated by dependencies[].condition: gateway.enabled (design 03 A8)
    spire (server+agent+csi+controller-manager)
    zitadel                      # on platform Postgres (own database); keycloak/ alt-profile
    nats                         # JetStream, accounts template
    postgres                     # CloudNativePG (r1 f3: bitnami free images discontinued; CNPG is the arm)
    openobserve
  templates/                     # cross-cutting: NetworkPolicies, ClusterSPIFFEID,
                                 # bootstrap Jobs (identity, streams/KV, pricing CM), budget-ledger test hook
```

- **Tiers (NFR-7)**: `tier: core | plus` — plus adds Argo Workflows, Phoenix, OpenFGA, eval runner images. **Core-tier gating contract (r1 f2)**: the gates-required admission rule applies **iff the EvalSuite CRD is installed**; on core-only installs rollouts proceed with a loud `GatesSkipped=True` condition (NFR-8 — visible, never silent), and prod-profile installs *warn at install time* that semantic admission is off. **Tier downgrade pre-hook refuses while any Agent is `Held`/`Canary`** (same spirit as the contract pre-hook). Recorded as design 02 §11 A4. Removal otherwise clean (pre-delete hooks verify no orphans).
- **Profiles**: `prod` (default; replicas, anti-affinity, PDBs) · `local` (single replica everything, `local-path` storage, NodePort/default gateway class, sandbox-fallback expected — the honest mode of NFR-8) · `ambient` (adds ztunnel-only overlay per ADR-0012) · IdP profile switch `idp: zitadel | keycloak | byo` (byo = discovery URL + pre-provisioned creds).
- **CRDs**: shipped in the chart's `crds/` (install) + a `assayd upgrade crds` step for upgrades (Helm's CRD-upgrade gap handled explicitly, not silently).

**Two chart mechanisms design 03 depends on, owed here (A1, 2026-08-26).** Design 03 §3.1/§5 and design 02 A15/A18 make `Ready`, `GovernanceSkipped` and the whole compile/don't-compile decision turn on them, and **neither exists** in `charts/assayd/` today:

- **`gateway.enabled`** — the agentgateway subchart's `dependencies[].condition`, so the declared switch *is* the install and the two cannot diverge by typo. `Chart.yaml` has no `dependencies:` block yet, so **P1 ships `gateway.enabled: false` explicitly** rather than inheriting a core-tier default; design 03 §3.1's table then puts every P1 Agent in the declared-off row instead of the broken-install row. The operator needs the matching input.
- **`NOTES.txt`** — `charts/assayd/templates/` has none. It is one of the two legs of `GovernanceSkipped`'s NFR-8 loudness claim (the other is the per-Agent condition), so it must state, when `gateway.enabled` is false, that agents are running **ungoverned**: no budgets, no authn, no tool filtering at the gateway.

Both were asserted in the present tense by design 03 before this amendment, which is rule 7 — a bound stated that nothing enforces. They are recorded here because this design owns the chart.

**A third, from design 02 A21 (2026-08-26)**: `charts/assayd/` ships **no admission policy of any kind**, while design 02 §6 listed cosign verification among its enforced admission rules. Digest-pinning is now CEL on the Agent schema, but **signature verification is not CEL-expressible** and is decided by A2 below. Until it lands, no image signature is verified anywhere in this platform, and design 02 §5 says so.

## 4. Versioning & upgrade discipline

- Chart version = platform version (semver). Subchart bumps are renovate PRs that must pass the full matrix.
- **Contract compatibility gate (r1 f9)**: the chart writes a `assayd-contracts` ConfigMap at install — the ledger of **every** shipped socket contract (`kgp/v1alpha1`, `idp/v1alpha1`, `receipt/v1`, `ontology/v1`, `pack/v1`, `gateway-filter/v1`, `template/v1`, `knowledge-pattern/v1`, `evalrunner/v1`, `evalreport/v1`, semconv SHA — designs 16/18 note); the `helm upgrade` pre-hook and `assayd doctor` both read it and block/flag a >1-version jump (N/N−1 made operational).
- Rollback: `helm rollback` restores the engine; CRs/GitOps state re-converge. **CRDs are never rolled back** (r1 f6): the co-versioning rule is that CRD schema changes are additive within N/N−1, so operator N−1 tolerates CRD N; the operator's version guard checks both directions.
- **The chart holds itself to the platform's supply-chain bar (r1 f7)**: published as a cosign-signed OCI chart, all images pinned by digest, SBOM attached — the same admission story agents get.

## 5. e2e CI (the NFR-3 enforcement)

Matrix on every merge (GitHub Actions):

| Axis | Values |
|---|---|
| Distro | **k3d**, **kind** (required) · **minikube + k3s** weekly (scheduled; k3s is doctrine-named — r1 f4) |
| Profile | local (both) · prod-shape on kind (replicas>1 where core allows) |
| Tier | core · core+plus (k3d only, time budget) |

Scenario per cell (the P1 demo, mechanized): install → deploy two sample agents from two SDK templates → A2A collaboration through the gateway → assert: receipts on the stream with correct principal chain; directory entries; SVIDs issued; `SandboxDowngraded` present (no gVisor in CI) and *only* that condition degraded; budget 429 on a driven overrun; teardown clean (no orphaned resources — namespace diff check). Plus the **budget-ledger check** — counting rule (r1 f5): sum of `spec.replicas` over rendered Deployments/StatefulSets at `prod` profile core tier, DaemonSets counted as 1 logical each, Jobs/CronJobs excluded; compared against the ledger table in `weight-budget.yaml` (the §17 table as data) — and the **stateful-allowlist check**, as separate fast jobs. Target wall-clock ≤ 20 min for the required cells (parallel).

## 6. Failure modes

| Failure | Behavior |
|---|---|
| Distro quirk (gateway class, storage class) | Profile knobs, not code branches; CI cell failure names the axis |
| Subchart upstream breaking change | Pinned versions; renovate PR fails matrix before merge |
| Partial install (hook failure) | Hooks idempotent; `helm upgrade` re-run converges; install status surfaced as a `assayd doctor` check (design 08) |
| CRD upgrade skew | Explicit `assayd upgrade crds` step; operator refuses to run against older CRD schema (version guard) |

## 7. Testing

The chart *is* tested by §5. Additionally: `helm template` golden snapshots per profile/tier (diff review on every chart PR), lint, kubeconform against pinned k8s versions (n, n-1, n-2).

## 8. Decisions for async review

- **D1 — The weight budget is CI-enforced** (rendered-pod count + stateful-dep grep fail PRs) — doctrine rule 5 as a merge gate, not a document.
- **D2 — Contract-version pre-hook makes N/N−1 operational** at upgrade time.
- **D3 — minikube is weekly, not per-merge** (k3d+kind cover the API surface; minikube exists to catch VM-driver quirks at lower cost). NFR-3 wording stays satisfied: the chart is identical; only CI cadence differs.

## 9. Resulting ADRs

Folded into ADR-0022 (P1 infrastructure) after critique PASS.

## A2 (2026-08-28, from `reviews/03-codex-review-r4.md` MAJOR 17) — the verifier is Sigstore policy-controller, required not bundled, and its absence is loud

"Sigstore **or** Kyverno" is not a design. They are different controllers with different pods, lifecycles and outage behaviour, and a `verifyImages` binding without its engine verifies nothing.

- **Which**: **Sigstore policy-controller**, pinned. It is purpose-built for this one check; Kyverno is a general policy engine whose other capabilities assayd does not need and whose pods it would still pay for. Doctrine rule 1 (bind, don't build) and rule 5 (the ≤8-pod core budget, CI-enforced) point the same way.
- **Bundled?** **No — an external prerequisite, verified by preflight.** The chart does **not** declare a Helm dependency: a Helm dependency *is* installation, and saying "declares the dependency" while also saying "does not install" was a contradiction (A3, corrected). What the chart ships is a **preflight check** — a compatible version range, the Ready webhook, the namespace opt-in and a matching enforce-mode policy — which fails install under a compliance profile and raises `ImageSignatureUnverified` at core.
- **The pods are not free, and the ledger says so.** An earlier draft called the cost zero. It is zero *to assayd's* ≤8-pod core budget and not zero to the operator: policy-controller runs its own webhook and controller pods. **The compliance profile's documented weight includes them**, marked as required-but-not-owned, because a profile that is only cheap by moving pods outside the ledger is not cheap. And an organisation standardised on Kyverno **is** forced to run a second engine — that is a real cost of this choice, stated rather than elided; it is a doctrine trade (one purpose-built verifier over a general engine assayd would not otherwise use), not a free lunch.
- **Tier**: optional at `core`, **mandatory under any compliance profile** (ADR-0014). A profile that turns PHI redaction on while leaving image provenance unverified is not a compliance posture.
- **Presence is not enforcement, and the check is on the latter (A3).** policy-controller enforces **per namespace**, only where the namespace opts in with `policy.sigstore.dev/include=true`, and only against a matching `ClusterImagePolicy` in enforce mode. An installed, healthy controller therefore proves nothing about the namespace an Agent's workload actually runs in. The **effective enforcement contract** is what is verified, every element of it: a pinned compatible version · a Ready webhook with `failurePolicy: Fail` · the workload namespace carrying the opt-in label · a matching `ClusterImagePolicy` in **enforce** mode naming the required signing identity/authority · a defined no-match behaviour.
- **Any element absent or unverifiable**: at core, every Agent carries **`ImageSignatureUnverified`** — the platform states plainly that digests are pinned and signatures are not checked, rather than implying provenance it does not have. Under a compliance profile, **install fails**. A profile that passes because a controller exists, while the workload namespace was never opted in, is worse than no check: it reports provenance verified when nothing verified it.
  - **Built of this bullet (design 02 A78, the human's decision of 2026-09-29)**: the core-tier announcement only. From each exit that builds a pass's conditions, an Agent carries `ImageSignatureUnverified=True`, reason `SignatureVerificationNotBuilt`, whose message says whether a digest actually pins the image, read from the spec. It is set because assayd verifies no signature and checks none of this bullet's elements, which is the "unverifiable" arm, not because a preflight found an element absent: no preflight, no compliance-profile install failure and no verifier exists in assayd. **It does not detect a verifier installed outside assayd** — a namespace labelled `policy.sigstore.dev/include=true` under an administrator's own policy-controller, or a Kyverno `verifyImages` rule — so it reads `True` whether or not one exists, and its message says exactly that.
- **Verifier installed but unavailable**: its own `failurePolicy: Fail` denies workload admission, so the failure is toward denial. assayd adds no second timeout on top; it surfaces the condition.
- **BYO scope**: the binding covers the namespaces assayd creates workloads in. Images outside that scope are not assayd's to vouch for, and this says so rather than implying platform-wide coverage.

**Owed**: the pinned version and the namespace-selector shape. The integration test must admit a **signed** fixture and reject an **unsigned** one **in the exact namespace an Agent workload uses** — testing it anywhere else would pass while the enforcement gap this amendment describes was live.

**This is a recommendation taken on doctrine, not a measured result** — it should be confirmed before design 07 is implemented, since it binds a third-party controller.

## A4 (2026-09-01) — the operator's rolling update must retire the old pod first

- The operator Deployment sets `strategy: RollingUpdate` with **`maxSurge: 0`, `maxUnavailable: 1`** — the old pod must go away before the new one starts, and that ordering is required rather than preferred. `cmd/operator`'s `readyz` check waits on `mgr.Elected()`, so with the default rolling update Kubernetes creates the new pod first, it cannot become ready until it holds the leader lease, and the old pod holds that lease and cannot be terminated until the new pod is ready. **Every upgrade of this operator deadlocked** until the rollout timed out. Measured on a real cluster on 2026-09-01, and it had been invisible for a specific reason worth recording: `hack/e2e.sh` reused one image tag with `pullPolicy: Never`, so `helm upgrade` saw an unchanged pod template and never rolled the pod at all. The operator under test had been running for **nine days** while every e2e run reported green against it. The tag is now unique per run, and `TestTheOperatorUnderTestIsTheOneJustBuilt` compares the deployed image to the one the run built, so a stale pod can never again look like a passing suite.

## A5 (2026-09-03, from design 02 A42/A44/A59/A60, design 03 A44, Codex r8 BLOCKERs 7–8) — what the chart ships for the operator-owned run namespace, and what it cannot

Design 02 A42 moves every Agent's workload, Service, routes and revision material out of the Agent's namespace into `assayd-run-<agent-namespace>`, a namespace the operator creates. Five things about that move were owed to this design because this design owns the chart. Each is answered below, and each answer states what is rendered **today** — which for most of them is nothing, because the subcharts that would carry the object do not exist yet (A1). Rule 7 of `AGENTS.md`: a bound the chart does not render is not a bound.

### A5.1 The chart renders nothing per run namespace — the operator does

A Helm chart renders at install time; run namespaces are created at reconcile time, one per namespace that ever holds an Agent. So **no object that must exist per run namespace can be a chart template**: not the NetworkPolicy, not the Pod Security labels, not a ResourceQuota. The operator materializes all of them (design 02 §3.2, A60), and the chart's part is to supply the **shape** through values and to grant the **RBAC** the operator needs to do so. Every "the chart ships X into the run namespace" sentence in earlier text is therefore wrong in the same way, and this amendment is where that is corrected.

### A5.2 `ClusterSPIFFEID` — the template, the selectors, and why the selector is the security boundary

When the SPIRE subchart lands, `templates/` renders exactly one platform-owned `ClusterSPIFFEID` (design 02 §3.5):

```yaml
apiVersion: spire.spiffe.io/v1alpha1
kind: ClusterSPIFFEID
metadata: {name: assayd-agent}
spec:
  spiffeIDTemplate: "spiffe://{{ .TrustDomain }}/agent/{{ index .PodMeta.Labels \"assayd.dev/agent-namespace\" }}/{{ index .PodMeta.Labels \"assayd.dev/agent\" }}"
  namespaceSelector:
    matchLabels: {assayd.dev/pods-by: agent-operator}
    matchExpressions:
      - {key: assayd.dev/tenant-sync, operator: DoesNotExist}
  podSelector:
    matchExpressions:
      - {key: assayd.dev/agent-namespace, operator: Exists}
      - {key: assayd.dev/agent, operator: Exists}
```

Three facts, verified against spire-controller-manager v0.7.0 and recorded in `docs/research/tenant-namespace-primitives-2026-09.md`:

- **`index` is mandatory.** The template engine is Go `text/template` with no functions added; `{{ .PodMeta.Labels "key" }}` does not parse and the webhook rejects it. Design 02 A59 wrote that form and A60 corrects it; this is the rendered one.
- **An absent label yields an empty segment, and an empty segment yields no SVID.** `index` returns `""` on a missing key; go-spiffe rejects `…/agent//x`; the controller logs a render failure, counts it in `status.stats.podEntryRenderFailures`, and creates no entry. That is fail-closed, but only because each label is a **whole** segment — so the `podSelector` above additionally requires both labels to exist, and any future edit that prefixes a segment with a literal must keep that invariant.
- **The `namespaceSelector` is the boundary, and it is a different label from the listener's.** The namespace segment is a label the Pod's creator chooses, so *anyone who can create a Pod in a selected namespace can claim any agent's identity in any tenant*. The selector therefore admits only namespaces labelled `assayd.dev/pods-by: agent-operator` — a label that certifies one property, that nothing but the operator creates Pods there — and **not** `assayd.dev/run-namespace`, which the Gateway listener selects on (A5.3) and which design 26 A1 also stamps on a vCluster's host sync namespace, where every Pod is created by vCluster on behalf of a tenant who chooses its labels. Reusing the listener label there would have let a hard-mode tenant Pod labelled `agent-namespace: team-a` be issued a soft-mode tenant's identity in the host trust domain; the critique caught it. The `tenant-sync` `DoesNotExist` clause is the belt: the tenant-operator stamps `assayd.dev/tenant-sync` on every sync namespace, so even a mislabelled one is excluded. **Neither label is a proof by itself** — a label is writable by whoever can create or update the namespace — so both are reserved to the operator identities by the admission policy in A5.9, and the operator refuses to create run namespaces while that policy is absent. The cross-family review was right that a split without a reservation fixes selector conflation and not provenance. The chart renders **no Role or RoleBinding granting Pod `create` in a `pods-by: agent-operator` namespace**, and the read-only RoleBinding design 02 §3.2 owes for `kubectl logs` must never carry a write verb — pinned by a chart test that fails on any verb outside `get`/`list`/`watch`, owed with the RoleBinding. Widening the selector — to `All`, or to tenant namespaces — silently turns every tenant's Pod-create grant into cross-tenant impersonation. The per-namespace hardening design 02 §3.5 records (one `ClusterSPIFFEID` per run namespace, namespace as a literal) is the answer if that boundary ever has to move.

**Today**: the chart carries no SPIRE subchart and renders no `ClusterSPIFFEID`; no Agent has an SVID; design 02 §5's `IdentityIssued=False` row is the state of every Agent on every install. The object above is the one the subchart must render, in the future tense, and the e2e that proves an Agent in `team-a` gets `…/agent/team-a/<name>` from a Pod in `assayd-run-team-a` is owed with it.

### A5.3 The Gateway listener admits run namespaces by label

When the agentgateway subchart lands (`gateway.enabled: true`), the chart's `Gateway` carries, on every listener that serves Agent routes:

```yaml
allowedRoutes:
  namespaces:
    from: Selector
    selector:
      matchLabels: {assayd.dev/run-namespace: "true"}
```

Gateway API v1.6.1: `from` is one of `All | Selector | Same` (default `Same`), and `selector` is required with `Selector`. A route in a namespace the listener does not admit is rejected, which is how design 03 A44 found that leaving the default would wedge every moved route. A route's `parentRef` to a Gateway in the chart's namespace **needs no `ReferenceGrant`** — the specification exempts Gateway–route attachment; only `backendRef`s and Secret references need one — so this selector is the whole of the cross-namespace consent the move needs. The gateway-scoped tracing policy stays in the Gateway's own namespace (design 03 §3.2).

An admitted namespace is not a route-authoring grant: A5.9's second policy admits an `HTTPRoute` whose `parentRefs` name the assayd Gateway only from the operator's identity, so a principal who somehow held rights in a run namespace still could not attach an ungoverned route. *(Narrowed by A6.15 to the serving listener `http`: on the Gateway's other listeners, `admission.toolRouteWriters` may also write a route, with hostnames no Agent's serving host can match.)*

**Today**: `gateway.enabled` is `false` and there is no Gateway (A1). Nothing is rendered.
*Note (2026-12-05): narrowed by A6.16 — with `gateway.managed: true` the chart renders a Gateway and its namespace; the agentgateway subchart is still not bundled.*

### A5.4 The default-deny NetworkPolicy — operator-materialized, and absent at P1 on purpose

Design 02 §6 requires every Agent Pod to run under a default-deny NetworkPolicy whose only egress is the gateway. The chart has never rendered one, in any namespace; design 02 A42 named that gap and this amendment decides how it closes:

- **Who**: the operator, into each run namespace, at creation and on every reconcile (A5.1 says why it cannot be the chart).
- **Shape**: a **traffic matrix**, not a slogan, because "egress to the gateway only" as first written blocked two paths assayd itself requires (the cross-family review's finding). Ingress: the gateway's Pods, **and the operator's Pods** — the operator fetches the candidate's Agent Card in-cluster before registration (design 02 §3.4) and is not a gateway Pod; the eval runner's candidate-only route (design 16) arrives through the gateway and needs no rule of its own. Egress: the gateway's Pods; DNS; **and the tenant's NATS endpoint**, because the reference SDK's shared A2A task store (design 09) connects to JetStream directly through `ASSAYD_NATS_URL`, and agentgateway does not proxy NATS. Each peer is a `namespaceSelector` plus `podSelector` from values — a `NetworkPolicyPeer` can name Pods, namespaces or an `ipBlock`, and **never a Service**, so "the cluster DNS Service" is not a shape the API accepts; DNS is the `kube-dns` Pods in `kube-system` on TCP and UDP 53, with the label values supplied per distribution and validated at render. A policy that forgets DNS is a policy that blocks everything and looks like "the gateway is down"; one that forgets the operator makes every candidate fail registration and looks like a card bug.
- **When**: only with `gateway.enabled: true`. With the gateway off, "egress to the gateway only" is **no egress**, and every P1 Agent would lose the direct provider access the declared-ungoverned tier promises it. So at P1 **no NetworkPolicy is applied anywhere**, `GovernanceSkipped=GatewayDisabled` is on every Agent (design 03 §3.1), and the `NOTES.txt` A1 owes states it alongside "no budgets, no authn, no tool filtering".
- **Enforcement is the CNI's, not Kubernetes'.** A NetworkPolicy on a cluster whose CNI does not implement the API is accepted and does nothing. k3s enables a network-policy controller by default; kind's default CNI does not. The e2e matrix must therefore assert enforcement on k3d and must **not** claim it on kind, and a run that cannot observe a blocked connection reports the axis as unverified rather than green. The k3d cell proves the two required paths **with enforcement on** — a card registration and a shared-task round trip — and a negative control to a forbidden destination; deleting either allow rule must fail it.

**Today**: nothing is rendered or materialized. The control is decorative in every namespace, exactly as design 02 A42 said, and remains so until the gateway ships.

### A5.5 Pod Security, ResourceQuota and LimitRange are mirrored by the operator

The chart's own namespace runs `pod-security.kubernetes.io/enforce: restricted` (`templates/namespace.yaml`) and that does not follow a Pod into a run namespace. Design 02 A44/A60 make the operator mirror the source namespace's six Pod Security labels and every `ResourceQuota` and `LimitRange`. The chart's part is RBAC (A5.7). The rendered Agent Pod satisfies `restricted` **by construction** — the operator renders the whole security context itself (non-root, `RuntimeDefault` seccomp, no privilege escalation, all capabilities dropped, no volumes) and the Agent spec exposes none of it — so a tenant enforcing `restricted` gets Pods that admit, and a Pod Security rejection is reachable only through a future change: a new spec field, or a `-version` pin older than a field the operator uses. If it happens, **the operator does not see it**: the rejection lands on the ReplicaSet controller's Pod create, the Deployment is accepted, no Pod appears, and the reason is a `FailedCreate` event on the ReplicaSet. The Agent reports only `Ready=False, WorkloadNotAvailable`. That is an NFR-8 gap, stated: the operator does not watch ReplicaSet events today, and the fix — surfacing `FailedCreate` as a condition — is owed to design 02 §5.

### A5.6 Sigstore policy-controller opts in the run namespace, not the Agent's

A2/A3 say the verifier enforces per namespace, only where `policy.sigstore.dev/include=true` is set, and that the effective-enforcement check must run "in the exact namespace an Agent workload uses". Under A42 that namespace is the **run namespace**. So under a compliance profile the operator stamps the opt-in label on every run namespace it creates, and the preflight in A3 checks run namespaces — a check that passed on `team-a` while Pods ran unverified in `assayd-run-team-a` would be the exact false positive A3 warns about. The chart's part is the profile flag that tells the operator to stamp it.

**Today**: no verifier is bound (A2) and the operator stamps nothing.

### A5.7 RBAC — the escalations, named

The operator's `ClusterRole` (`files/operator-rules.yaml`, generated from the reconciler's markers and held equal by `TestChartRBACMatchesGeneratedRules`) grows by the following, and each is a real widening to say out loud rather than bury in a generated file:

| Grant | Why | What bounds it |
|---|---|---|
| `namespaces`: `get`, `list`, `watch`, `create`, `update`, `delete` | create and label run namespaces; **delete** them when their last Agent goes | RBAC cannot restrict a dynamic name, so all three write verbs are cluster-wide. The code writes — labels, annotations, or deletion — only to a namespace whose name has the `assayd-run-` shape **and** whose UID matches the operator's binding record (design 02 A60); everything else is refused and logged. Unbounded `update` would otherwise let one bug relabel a tenant namespace as SPIFFE-selected |
| `pods`: `list`, `watch` | the status says why a revision's Pods do not start (design 02 A94, 2026-12-29, #411) | read only, and **cluster-wide**: run namespaces are named at run time and RBAC cannot select by label. The operator's watch asks only for Pods that carry `assayd.dev/agent-uid`, and keeps no spec, environment or error text of them. That is its own code, and RBAC does not enforce it. `get` is not granted, nor any subresource |
| `pods/log`: `get` | `assayd logs` streams a run-namespace Pod's logs under the operator's credentials after a `SubjectAccessReview` for the caller (design 02 §3.2, *Read access*) | **not granted now**; lands with design 08's `assayd logs` |
| `validatingadmissionpolicies`, `validatingadmissionpolicybindings` (`admissionregistration.k8s.io`): `get` | the operator checks that A5.9's policies exist before creating a run namespace and fail-closes if not | `get` only, through the uncached API reader — no informer on admission kinds is ever started |
| `configmaps`, `secrets`: `+update` | the binding record is compare-and-swapped, and A57's metadata repair already needed it — `repairMetadata` calls `Update` and the shipped role grants no `update` on either kind, so restamping a copy's labels is Forbidden on a real cluster while green in envtest, which runs as admin. Inferred from the role, and to be confirmed with `kubectl auth can-i` against the deployed chart when A42's e2e runs | the operator never updates a user's object; every `Update` is on a name of the operator's own shape |
| `resourcequotas`, `limitranges`: `get`, `list`, `watch`, `create`, `update`, `delete` | mirroring (A5.5) | mirrors are named `assayd-mirror-<name>` — truncate-and-hashed past 253 characters by design 03 §3.2's rule — in run namespaces only; the name is the deletion authority |
| `networkpolicies` (`networking.k8s.io`): `get`, `list`, `watch`, `create`, `update`, `patch`, `delete` | A5.4, when the gateway ships | not granted until the operator materializes one; a verb granted ahead of the code that uses it is rule 7 in RBAC form |

The `ClusterRole` today grants none of these. They land with the A42 implementation and the generated file, not before.

### A5.9 The admission policies that make the labels the operator's (ADR-0029)

*Note (2026-12-24): [A11](#a11-2026-12-24-177--the-reservations-cover-delete) extends to DELETE the policies here that reserve an object, and the ones A6.10, A6.14, A6.15, A8 and A9 add (#177, the owner's D3). Since A11 these resources are reserved for `DELETE` as well as for writes: HTTPRoutes and GRPCRoutes attached to the assayd Gateway (`assayd-gateway-routes`), HTTPRoutes and GRPCRoutes in run namespaces (`assayd-run-namespace-routes`), AgentgatewayPolicies in run namespaces (`assayd-gateway-policies`), ConfigMaps labelled `assayd.dev/api-keys` in run namespaces (`assayd-api-keys`), the managed tool routes and policies in the Gateway namespace (`assayd-tool-objects`) and AgentgatewayBackends (`assayd-gateway-backends`). `assayd-namespace-labels` and `assayd-evalsuite-writers` are not among them. The text below is kept, not rewritten.*

The binding record (design 02 A60) proves which namespace the operator created, and none of the three things that act on run-namespace labels reads it: SPIRE selects on `assayd.dev/pods-by`, the Gateway admits on `assayd.dev/run-namespace`, the operator's Namespace reconciler keys on both. A label is writable by whoever can create or update the namespace. So the chart reserves them. Two `ValidatingAdmissionPolicy` objects and their bindings, cluster-scoped and static, so the chart can render them today; `ValidatingAdmissionPolicy` is GA from Kubernetes 1.30, which is `Chart.yaml`'s floor *(ADR-0037, 2026-12-11: the chart's floor is now 1.33, which still includes it.)*:

```yaml
apiVersion: admissionregistration.k8s.io/v1
kind: ValidatingAdmissionPolicy
metadata: {name: assayd-namespace-labels}
spec:
  failurePolicy: Fail
  matchConstraints:
    resourceRules:
      - {apiGroups: [""], apiVersions: [v1], operations: [CREATE, UPDATE],
         resources: [namespaces, namespaces/status, namespaces/finalize]}   # both subresources write metadata too
  variables:
    - name: reserved
      expression: "['assayd.dev/pods-by', 'assayd.dev/run-namespace', 'assayd.dev/tenant-sync', 'assayd.dev/agent-namespace', 'assayd.dev/owned-by']"
    - name: touched
      expression: >-
        variables.reserved.exists(k,
          (has(object.metadata.labels) && k in object.metadata.labels ? object.metadata.labels[k] : '') !=
          (oldObject != null && has(oldObject.metadata.labels) && k in oldObject.metadata.labels ? oldObject.metadata.labels[k] : ''))
        || ((has(object.metadata.annotations) && 'assayd.dev/binding-nonce' in object.metadata.annotations ? object.metadata.annotations['assayd.dev/binding-nonce'] : '') !=
            (oldObject != null && has(oldObject.metadata.annotations) && 'assayd.dev/binding-nonce' in oldObject.metadata.annotations ? oldObject.metadata.annotations['assayd.dev/binding-nonce'] : ''))
  validations:
    - expression: "!variables.touched || request.userInfo.username in ['system:serviceaccount:assayd-system:assayd-agent-operator']"
      message: "assayd.dev namespace labels and the binding nonce are reserved to the assayd operators"
```

The permitted identities are rendered **into** the expression from values — the operator's own ServiceAccount always, plus `admission.extraOperators`, which is where the tenant-operator goes when the enterprise module is installed (the only hard-mode writer of `run-namespace` and `tenant-sync` on a sync namespace, design 26 A1). Not a params ConfigMap: the first draft read them from one with `parameterNotFoundAction: Deny`, and the code review showed that deleting it — `kubectl delete ns assayd-system` with the policies still bound — denied every namespace create and update in the cluster. The second policy matches `HTTPRoute` creates and updates and denies any whose `parentRefs` name the assayd Gateway unless the requester is a permitted identity, so a namespace the listener admits is not a grant to author routes into it; a `parentRef` without a namespace refers to the **route's** namespace (Gateway API), so the expression resolves it as `request.namespace` rather than skipping it. *(A6.15 amends the second policy: the operator's alone on the serving listener `http`; on any other listener, `admission.toolRouteWriters` too. A no-op `UPDATE` is no longer a write, so the garbage collector can finish a foreground delete, and the old object is judged as well as the new one.)*

**The operator fail-closes on their absence, by name.** At startup it logs their absence, and on every reconcile it checks that both policies and bindings exist; if not, `RunNamespaceUnavailable=LabelAuthorityAbsent` on the Agent and no namespace is created, clearing when they appear. Presence is what is checked — a policy of the right name that validated nothing would pass — so the content is this chart's responsibility and the chart test pins it. `failurePolicy: Fail` means an unavailable admission chain denies the write rather than admitting it.

**Today**: the policies render (`templates/admission.yaml`), the operator fail-closes without them, and the e2e proves a cluster-admin identity outside the list cannot create a `pods-by`-labelled namespace. The chart test refuses to ship without them, without the subresources, or with a params object.

### A5.8 Weight budget and stateful allowlist

Unchanged. Nothing here adds a pod or a disk; the run namespace holds the same Agent Pods that ran in the tenant namespace before.

**Owed**: the SPIRE and agentgateway subcharts that would render A5.2 and A5.3; `NOTES.txt` (A1) gaining the NetworkPolicy sentence; the e2e cell that proves NetworkPolicy enforcement on k3d and reports it unverified on kind; A5.9's policies and their negative e2e, with the A42 implementation. **(Two of these are discharged — see A6.5 and A6.6. The list is left as written, because an amendment is a record; A6 carries what changed.)**

## A6 (2026-09-09) — the gateway path was authored and executed, and three things in A5 were wrong

ADR-0030 step 3 says: *first author and execute the exact resources; then encode that mapping.* This amendment is the first half. `hack/e2e.sh` now installs Gateway API v1.6.0 and agentgateway 1.5.0 on k3d, creates the Gateway, and `TestAnAgentAnswersThroughTheGateway` sends a request that an agent answers **through it**. Everything below was measured on that cluster, not derived.

### A6.1 The gateway RBAC has landed, ahead of the compiler and by one kind

A5.7's table lists no gateway kind, and the sentence under it — "The `ClusterRole` today grants none of these. They land with the A42 implementation and the generated file, not before" — **is now false for four of its six rows.** `namespaces`, `validatingadmissionpolicies`/`validatingadmissionpolicybindings`, `configmaps`/`secrets` `+update`, and `resourcequotas`/`limitranges` all shipped with A42. Only `pods/log` and `networkpolicies` are still ungranted, and each is still correctly so. Read that sentence as scoped to those two.

The table gains one row:

| Grant | Why | What bounds it |
|---|---|---|
| `httproutes` (`gateway.networking.k8s.io`): `get`, `list`, `watch`, `create`, `update`, `patch`, `delete`; `httproutes/status`: `get` | a route in the run namespace is what puts an agent behind the Gateway | routes are authored into `assayd-run-` namespaces only, and A5.9's policy independently refuses any author but the operator. `AgentgatewayBackend` and `AgentgatewayPolicy` are **not** granted: they land with the compiler that emits them, and a verb granted ahead of its code is rule 7 in RBAC form |

*(The "What bounds it" cell is narrowed by A6.15: A5.9's policy refuses any author but the operator on the serving listener `http`, and admits `admission.toolRouteWriters` on the Gateway's other listeners.)*

**This gap was invisible from either side.** A5.9's policy names the operator's ServiceAccount and therefore *permitted* it to author routes; the API server then refused the same request for want of RBAC. Neither half was wrong on its own and the path did not work — the admission reservation and the RBAC grant had simply never both existed at once. It surfaced only because a test finally sent traffic.

### A6.2 The reservation compared against the wrong namespace, and failed open

`assayd-gateway-routes` decided whether a route targets the assayd Gateway by comparing the `parentRef`'s namespace to **`.Values.namespace`** — the namespace the *operator* runs in. The Gateway's namespace is a different thing, and design 03 §3.2 already said so: gateway-scoped resources live in "the gateway's own namespace".

Moving the Gateway out of `assayd-system` made `targetsAssayd` false, the policy matched nothing, and an ordinary test identity attached a route to the Gateway. **The failure is silent and in the permissive direction** — no error, no event; the route is simply accepted, and a principal who can author one publishes an ungoverned path to a workload, which is the whole thing A5.9 exists to prevent.

The chart gains `gateway.namespace`, defaulting to **`.Values.namespace`** — the namespace the operator runs in, `assayd-system` by default — so a single-namespace install is unchanged, and the CEL compares against that. It is **not** the Helm release namespace: `hack/e2e.sh` installs the release into `default` while the operator runs in `assayd-system`, and an earlier version of this sentence called it "the release namespace", which is the very conflation this amendment exists to correct. `hack/e2e.sh` sets it on **every** distro, including those that install no Gateway, so the rendered policy always names the namespace a Gateway would occupy rather than falling back to the operator's.
*Note (2026-12-05): with `gateway.managed: true` (A6.16) the chart requires an explicit `gateway.namespace` distinct from the operator's, because the two have incompatible PSA labels (baseline vs restricted, measured on kind).*

### A6.3 agentgateway's proxy cannot run in the namespace this chart hardens

`charts/assayd/templates/namespace.yaml` enforces PodSecurity `restricted` on `assayd-system`. agentgateway v1.5.0's generated proxy pod sets no `seccompProfile`, so with the Gateway in `assayd-system` the data-plane Deployment was created and its ReplicaSet could never produce a pod:

```
violates PodSecurity "restricted:latest": seccompProfile (pod or container
"agentgateway" must set securityContext.seccompProfile.type to "RuntimeDefault" or "Localhost")
```

It is the **only** field it fails on, and assayd cannot supply it by configuring the vendor: `AgentgatewayParameters` v1alpha1's `.spec.deployment` overrides `metadata` — labels and annotations — and there is no pod `securityContext` anywhere in that CRD's schema. So the Gateway gets its own namespace at `baseline`, which the proxy does satisfy, and `assayd-system` stays `restricted`. This is design 03 §3.2's shape rather than a workaround for it, but the constraint is real and belongs in the record: **the chart cannot host the agentgateway data plane in `assayd-system` at any PSA level it is willing to run there.**

### A6.4 `Programmed=True` is not "the gateway can serve"

The harness waited on the Gateway's `Programmed` condition and got `True` — with a `LoadBalancer` Service whose EndpointSlice was empty, because the pod above never existed. The test then failed on a connection refused the harness had already reported as healthy. It now waits on the data-plane Deployment's rollout as well. Any future readiness check on a Gateway should do the same: `Programmed` describes the control plane's acceptance of the object, not the existence of anything serving it.

### A6.5 What A5.9 owed, and what is still owed

The negative e2e A5.9 owed now exists, in both halves: `TestNamespaceLabelsAreReservedToTheOperator` for the label policy, and `TestAnAgentAnswersThroughTheGateway`'s negative control for the route policy — which asserts the refusal names `assayd-gateway-routes`, because "it was refused" is not evidence about which rule refused it. That control is not decorative: it is what caught A6.2.

**Still owed, and not narrowed by this amendment**: the chart ships no Gateway (`gateway.enabled` defaults to `false` and is read by nothing), so the Gateway in the e2e is created by the harness. The **operator does not emit routes** — the test authors one while impersonating the operator's ServiceAccount, which proves the identity reservation and the RBAC grant and proves nothing about a compiler that does not exist. `AgentgatewayBackend`, `AgentgatewayPolicy` and the SPIRE subchart all still stand where A5 left them. (`NOTES.txt` and the NetworkPolicy enforcement cell no longer do — A6.9 and A6.6.)
*Note (2026-12-05): narrowed by A6.16 — with `gateway.managed: true` the chart renders the Gateway object; the e2e still creates its own because `hack/e2e.sh` does not use the managed flag.*

### A6.6 The network-rules leg: A5.4's ingress half, executed by hand

Governance at the gateway is theatre while the gateway is bypassable, and until now this repository proved the opposite of what it wanted: `TestAnAgentAnswersARequestThroughItsRevisionService` reaches an agent from an ordinary namespace with no gateway involved. `TestTheGatewayIsTheOnlyWayIn` closes that, and is the first time this project has measured **ADR-0030's stop criterion for the slice — a disallowed principal failing against a permitted control.**

**This does not implement A5.4, and A5.4's "Today: nothing is rendered or materialized" still stands.** The policy is authored by the test, held for the length of one test, and deleted on the way out; the operator materializes nothing, and the `ClusterRole` still grants no `networkpolicies` — rule 7 held, no verb ahead of its code. Only the **ingress** half is exercised. The egress matrix (gateway, DNS, the tenant's NATS endpoint) is untouched, because no agent in this suite talks to JetStream and a rule nothing crosses is a rule nothing tests.

**A5.4's CNI claim is now measured rather than cited.** On k3d/k3s v1.33.6: a cross-namespace request went `200` → `000` under a deny-all ingress policy, and with one namespace allow-listed that namespace got `200` while another got `000` at the same moment. `hack/e2e.sh` exports `ASSAYD_E2E_NETPOL_ENFORCED` on the k3d lane only; elsewhere the test **skips with the axis reported unverified**, which is A5.4's own instruction and the only honest result on a CNI that accepts the policy and ignores it.

**A5.4 asks for a negative control and does not say how to build one that works.** This is the gap worth adding, because the obvious construction is wrong. k3s programs a NetworkPolicy's allow rules from the **source Pod's address**, so a Pod that connects the instant it starts can be refused before its own rule exists. In the spike behind this test an allow-listed namespace was refused three times running — including under `namespaceSelector: {}`, which permits everything — and was served immediately from a Pod that had been up ten seconds. `httpInCluster` curls on start and hides this behind retries, which is correct for a positive assertion and **silently fatal for a negative one**: a denial measured that way proves the race, not the policy. `probeSettled` therefore waits before connecting. A negative network control written without that settle is the network-layer form of "it was refused" not being evidence about which rule refused.

**A5.4's mutation requirement — "deleting either allow rule must fail it" — was run, not assumed.** Dropping the gateway peer failed the permitted path, with agentgateway itself reporting `upstream call failed: Connect: Connection refused`, so the denial was at the agent rather than the route. Dropping the operator peer failed card registration. Not applying the policy at all returned `code=200` on the direct probe, which is what protects the negative control from passing for the wrong reason. All three killed.

One observation for design 02 and design 10 rather than for here: with the operator peer removed, the Agent reached `phase: Ready` carrying a card entry whose `Digest` was **empty** — a recorded failed attempt, not a registration. A5.4 predicted the shape of this ("looks like a card bug"); a test that broke on the presence of any card entry would have passed straight through it, and this one nearly did.

### A6.7 The identity leg: the gateway refuses a principal

`TestTheGatewayRefusesADisallowedPrincipal` completes ADR-0030 step 3's hand-authored path. The network-rules leg proved the gateway cannot be bypassed, which is a precondition for governance rather than governance itself — with only that policy in place, whatever reaches the gateway is served. This is the other half: a caller presenting a **valid** credential that authenticates it as the wrong principal is refused **by the gateway, on the strength of who it is**, while a permitted principal is served on the same route seconds later.

The mechanism is agentgateway's own, hand-authored: `AgentgatewayPolicy` with `traffic.apiKeyAuthentication` reading a ConfigMap of `sha256:` key hashes with arbitrary `metadata`, and `traffic.authorization` carrying one CEL rule, `apiKey.group == "trusted"`. The policy lives in the run namespace because `targetRefs` "must be in the same namespace as the policy" — which is where design 03 §3.2 already puts it, **for the same reason and not a different one**: its table gives "a policy attaches to a route; they cannot be split across namespaces" (`03:161`). The `ReferenceGrant` argument belongs to the `HTTPRoute` row above it, not to this one; an earlier version of this paragraph attached it here and called design 03's reason unrelated when it is the same constraint measured from the other side.

**Nothing in assayd emits any of this, before or after.** No compiler exists, design 03 stays RE-OPENED, and no `agentgatewaypolicies` RBAC is granted. *(Superseded by A6.14 for the RBAC: the operator now holds `get`, `list`, `watch` and `delete` on them, and still emits none.)* What has changed is that the mapping a compiler will have to produce is now known to be one the gateway honours.

Measured, and each distinction is load-bearing:

| Caller | Result |
|---|---|
| permitted principal (`group: trusted`) | `200`, and the body is the agent's own answer |
| **disallowed principal** (`group: rogue`) — a valid credential | **`403`** |
| no credential | `401` |
| unknown credential | `401` |

**`401` and `403` are different claims and the compiler must not conflate them**, exactly as A6.4's note on `503` versus `429` at the gateway. `401` is "I do not know you"; `403` is "I know you and no". Two mutations establish that the split is real rather than incidental: flipping the rule to permit `rogue` **inverted both outcomes**, so the rule is what decides; and removing `traffic.authorization` while keeping authentication left the anonymous caller at `401` and gave the disallowed principal **`200`**, so the `403` is authorization and not a side effect of authenticating.

Two operational notes for whoever writes the compiler. `Accepted=True` on an `AgentgatewayPolicy` is not enforcement — the policy reaches `Accepted` **and** `Attached` before the proxy applies it, so the test waits for an anonymous request to actually be refused; this is the same shape as A6.4's `Programmed=True` on a Gateway with no endpoints, and it is the second time in this amendment that a control-plane condition described configuration rather than behaviour. And `Attached` must be asserted alongside `Accepted`: a policy whose `targetRefs` name nothing is still valid, enforces nothing, and would leave every refusal below it reading as a success.

### A6.8 The MCP leg: a tool call through the gateway, and an allowlist that filters

`TestAnAgentCallsAnMCPToolThroughTheGateway` closes ADR-0030's last unmet clause. It could not be written before because there was no MCP server anywhere in the repository to call; `test/mcpserver` is one — Streamable HTTP, two tools, built and pushed by `hack/e2e.sh` beside the responder.

**Where the tool server lives, and why not in a run namespace.** A tool is not an agent. It sits in its own namespace behind a **second Gateway listener** (`tools`, port 8081) whose `allowedRoutes` selects on `kubernetes.io/metadata.name` rather than on an `assayd.dev/*` label — those keys are reserved to the operator by A5.9, and a test that minted one would be forging the authority that policy exists to hold. The route is still authored by the operator identity: `assayd-gateway-routes` reserves every route naming this Gateway, and a second listener is not a way around it. *(Superseded by A6.15: that reservation is why no real user could publish a tool. `admission.toolRouteWriters` may now write a route on the `tools` listener, and the e2e authors its tool route as one instead of impersonating the operator.)*

**The allowlist is design 03's `toolAllowlist`, and it is stronger than the design describes.** `AgentgatewayPolicy.backend.mcp.authorization` with `mcp.tool.name == "echo_text"` does not merely refuse the call — **it removes the tool from `tools/list`**. An agent behind the allowlist never learns the other tool exists. Measured both ways: with the rule flipped to the other tool, the listing and both call outcomes inverted.

**A diagnosability trap worth naming before the compiler exists.** A refused tool comes back as JSON-RPC `-32602`, message **`Unknown tool: delete_everything`** — a forbidden tool is indistinguishable from one that was never there. That is right for non-disclosure and wrong for the operator asking why their agent cannot call a tool they can see in the server's own listing. Whatever design 03's compiler emits, `assayd doctor` (design 08) and the conditions in design 10 are the only places that difference can be recovered, because the gateway will not surface it.

**One undocumented requirement cost a debugging cycle and is recorded so it does not cost another.** An MCP target selected by `selector.services` requires the Service port to carry **`appProtocol: agentgateway.dev/mcp`**. Without it the `AgentgatewayBackend` reaches `Accepted=True`, the route resolves `ResolvedRefs=True`, and every request returns `503 mcp: no backends configured` — a backend that looks healthy from every status condition and has no targets. It is not in the CRD schema's descriptions; it is in agentgateway's own docs.

**What this does NOT complete.** ADR-0030's clause is "one agent completes one **A2A task** and one MCP tool call through the gateway". The MCP half is now literal — a real protocol exchange, `initialize`, `tools/list` and `tools/call`, against a server that speaks it. **The A2A half is not.** `test/responder` serves a conformant A2A **card** but answers on `/assayd-test/echo`, which its own source says plainly is not an A2A method: A2A v1.0 defines three bindings and a PascalCase method set, and no binding has that path. So an agent completes a *request* through the gateway, not an *A2A task*, and that remains owed — with the client that will call it, which is **design 08's**: `assayd invoke <agent>` is named there as an "A2A client for testing" (`08:22`) and design 08's own primitives line claims it (`08:14`). Not design 09, which owns the A2A *server* templates, and not design 03; `test/responder`'s source said "design 03's route" and was also wrong. The fixture is not the place to grow a method set.


### A6.9 `NOTES.txt`, owed since A1, and the first thing that reads `gateway.enabled`

A1 named `NOTES.txt` as **one of the two legs of `GovernanceSkipped`'s NFR-8 loudness claim** — the other being the per-Agent condition — and design 03 names it twice more, at §3.1 and §5, as the loud half of the declared-ungoverned tier. It did not exist. So for the whole of P1 the loudness claim rested on one leg, and the chart's own output said nothing about the fact that an agent installed from it is governed by nothing.

`charts/assayd/templates/NOTES.txt` now renders both branches. With `gateway.enabled: false` it states, in the terms A1 and A5.4 require, that agents run ungoverned — no budgets or rate limits, no gateway authn, no tool filtering, **and no NetworkPolicy in any namespace**, which is A5.4's sentence and the one that matters most, because it says the bypass A6.6 measured is open by default. It names the condition to look at and the command to read it. With `gateway.enabled: true` it says the CRDs must be installed separately and that **the policy compiler still does not exist**, so setting the value enforces nothing.

**It is also the first thing in this chart that reads `gateway.enabled` at all.** A6.5 recorded that the value "defaults to `false` and is read by nothing"; a value nothing consumes is a promise with no enforcement, which is the shape rule 8 exists to catch, and it sat that way from A9 (2026-08-26) until now. One consumer is not the gateway wiring — the subchart is still owed — but the flag now changes something observable rather than nothing.

### A6.10 (2026-09-10) — the mapping is encoded, for one resource, and design 03 is still not approved

ADR-0030 step 3 says: *first author and execute the exact resources; then encode that mapping.* A6 was the first half. This is the second, for exactly one resource.

**The operator now emits the revision's serving `HTTPRoute`.** `TestAnAgentAnswersThroughTheGateway` no longer authors a route: it creates an Agent, waits for the object the operator wrote, and sends its request through the Gateway's own Service to the hostname the operator chose. `TestTheOperatorRecreatesARouteThatWasDeleted` deletes that object and asserts a NEW one (different UID) comes back and still carries traffic — a transition, not a value, because a route that merely exists beside a gateway-enabled operator is not evidence the operator made it; this suite hand-authored one for weeks.

**What is emitted, precisely.** One `HTTPRoute` per Agent, named `<agent>-serving` under design 03 §3.2's `<name>-<concern>[-<rev>]` grammar and its 63-character truncate-plus-16-hex rule, in `assayd-run-<agent-namespace>` beside the Service; `parentRef` = the configured Gateway on listener `http`; `hostname` = `<agent>.<agent-namespace>.<suffix>`; one `backendRef` to the ACTIVE revision's Service at weight 100; labels `assayd.dev/agent-uid` and `assayd.dev/revision` plus the Agent's name and namespace; **no ownerReference**, because the Agent is in another namespace and a cross-namespace owner is treated as absent. Deletion is the operator's: a label-and-name sweep every reconcile, and the finalizer revokes the route **before** the workload, which is §3.7's reverse apply order.

**Three decisions this made that no design settles, stated as assayd's rather than the design's.**

- **The route is per AGENT, not per revision, and the deliverable that asked for one per revision was not followed.** Design 03 §3.2 lists "revision weights" as a property of one HTTPRoute and design 20's fallback row shifts `spec.rules[].backendRefs[].weight` on "the serving HTTPRoute", singular — a revision is a backendRef *within* one route. A route per revision has to choose which window to open during a rollout: create-then-delete puts two routes on one hostname and **a listener merges them**, so the revision being rolled out takes a share of production traffic with no weight ever shifted; delete-then-create leaves the hostname unrouted. One object whose backendRef is updated in place has neither, and `TestTheServingRouteFollowsThePromotedRevisionAndDoesNotMultiply` pins it on the route's UID.
- **The hostname is a FLAG, `--gateway-hostname-suffix`, default `assayd.internal`.** No design settles it: §3.2 fixes where the route lives and what names the object and is silent on the host it matches. It is a routing key matched against the `Host` header, not an address — nothing in the chart creates DNS for it, and `values.yaml` says so.
- **`gateway.enabled: true` with the Gateway API CRDs absent makes the operator REFUSE TO START.** §3.1's table asks for `GatewayIncompatible=CRDsAbsent` on each Agent, withholding `Ready`. That is not implemented; what is implemented is the same fail-closed answer one layer earlier and considerably louder. `NOTES.txt` was claiming the condition — a bound no code enforced, rule 7 — and now says what the code does. Registering a cluster-wide HTTPRoute watch against an absent CRD is what would otherwise fail, deep inside the cache and after the process reported healthy. `hack/e2e.sh` consequently installs Gateway API **before** the chart.

**What is NOT emitted, and the sentence A6.5 wrote still stands for all of it.** No `AgentgatewayPolicy`. No `AgentgatewayBackend`. No budget, no rate limit, no gateway authentication, no tool allowlist. `agentgatewaypolicies` and `agentgatewaybackends` remain ungranted in RBAC, correctly, because a verb granted ahead of its code is rule 7 in RBAC form. *(Superseded for `agentgatewaypolicies` by A6.14, which grants the verbs the operator now calls, and no others.)* The weighted two-backend route (`TestWeightZeroActuallyContains`), the MCP tools route and the authorization policy are still hand-authored, because nothing emits those.

**So turning the gateway on publishes a path and enforces nothing, and the Agent says so.** `GovernanceSkipped` stays `True` with the gateway enabled, under reason `PolicyCompilerAbsent`; `GatewayDisabled` is §3.1's own word for the off row. Design 03 §3.1's table pairs the condition only with `gateway.enabled: false` and is silent on the enabled row, which reads as though the flag makes governance real. It does not, and `GovernanceSkipped=False` would be the loud-and-wrong of rule 8 on the exact claim the platform is built on. The condition is classified **normal-true** — owned and sticky — exactly as §3.1 requires, so it flips to `False` rather than vanishing when a compiler finally exists.

**Design 03 remains NOT approved. This encodes a hand-authored proof; it does not implement design 03.** §3.3.1 would in fact *refuse* to emit this route: the A2A serving class names `-auth` as a mandatory concern, its input has no producer until design 06, and an absent mandatory concern is a `PolicyCompileFailed` rather than an omitted policy. That refusal is not implemented, so the emitted route is an **unauthenticated** path to the agent — the same thing the hand-authored route was, now written by the operator instead of a test.

**Two e2e tests moved onto the emitted route rather than authoring their own, and one of them had to.** `TestTheGatewayRefusesADisallowedPrincipal` targets its hand-authored `AgentgatewayPolicy` at the operator's route. Left as it was, its own route would have sat beside the emitted one carrying no policy at all — so the `401` and the `403` would have been measured on one route while an unauthenticated path to the same workload stayed open one hostname over. `TestTheGatewayIsTheOnlyWayIn` moved for the weaker reason that the route it measures should be the one a real install serves. `attachRoute` had no callers left and is deleted.

**Measured, by mutation, on the k3d cluster and against a real API server.** Making the emitter a no-op fails both gateway e2es at the route wait. Rendering `--gateway-enabled=false` into the chart regardless of the value fails them identically, so the chart wiring is load-bearing rather than decorative. Emitting a hostname without the Agent's namespace fails at the assertion that reads the host **off the emitted object** — the first version derived the expected host by calling the operator's own `Hostname()`, which meant a mutation moved the expectation with the code and survived; that trap is now recorded in the helper's comment. At envtest: a no-op emitter, a no-op `assessGovernance`, a sweep that trusts the label instead of the name, and a finalizer that skips the route all fail their tests. Two mutations survived first and made the tests stronger — leaving `kind`/`group` unset on the backendRef produces an Update on **every reconcile of every Agent**, which a `resourceVersion` comparison cannot see because the API server does not bump the version on a no-op write (`countingClient`'s own comment says so, and this is the second time that lesson has been paid for); and comparing `GovernanceSkipped`'s reason against the constant rather than the literal `GatewayDisabled` let a rename pass at every layer at once.

**"Every Agent" needed a test to stay true.** §3.1 puts `GovernanceSkipped` on every Agent, and the reconciler has status paths that build their own condition set — the unresolvable spec, the unresolved env source, the external agent. The condition is *owned*, so a pass that does not assert it CLEARS it: an Agent that went degraded would lose the record of the tier it runs in exactly when someone went looking. That is the same defect the reconciler's own comment records for `SandboxDowngraded` and `GatesSkipped`, one condition later. `TestEveryAgentCarriesTheTierConditionOnEveryStatusPath` pins it, and dropping the assessor from one of those paths fails it.

**The declared-off row is measured too, on the lanes that ship it.** `TestTheDeclaredUngovernedTierEmitsNoRoute` asserts no route in the run namespace and `GovernanceSkipped=True/GatewayDisabled` with `Ready` **not** withheld. It runs where `gateway.enabled` is false — kind, and `ASSAYD_E2E_GATEWAY=0` on k3d — and skips where it is true, because the two rows of §3.1's table cannot both be true of one install.

**The independent review found seven things, and three of them were rules this project has already paid for.** Recorded because the pattern is the finding, not the individual defects.

- **The convergence comparison did not own the fields the writer writes.** `ensureServingRoute` assigns `spec.rules` wholesale, and the comparison looked at hostnames, parentRefs and backendRefs only — so a `RequestMirror` filter or a narrowed path match planted on a converged route by anyone with `httproutes` update in a run namespace was **invisible to the operator forever**: every request to that agent copied elsewhere, or every request but one 404'd, with nothing in the Agent's status saying so. A5.9's admission policy is the defence, and it is the *chart's* — a control this reconciler leaned on and did not itself perform, which is rule 5. Both fields are compared now, and `TestTheOperatorCorrectsDriftOnTheRouteItEmitted` fails when either stops being.
- **The comment defending that comparison was factually wrong**, and it is the reason the gap looked closed: it said an absent `matches` "comes back unchanged". The CRD carries `+kubebuilder:default={{path:{type:"PathPrefix",value:"/"}}}`, so it does not. The code was saved by not looking at the field, not by the reason given for not looking — rule 7 in comment form. `matches` is now rendered explicitly and compared.
- **The route-failure path set `phase: Degraded` without asserting `CondDegraded`** — verbatim the defect recorded two hundred lines above it in the same file, on the `WorkloadUnavailable` branch, with the note that the condition is owned and non-sticky so setting only the phase CLEARS it and design 10 alerts on the condition. An agent unreachable through the Gateway would have paged nobody. A lost race is now separated from a refusal in the same change: an `AlreadyExists` from a stale cache retries without touching `Ready`, because flipping it for informer lag is the other half of the same mistake.
- **The enabled `GovernanceSkipped` message asserted a route that does not exist** for external agents and for every agent in the window before its first promotion — a condition naming a plausible state nobody checked, rule 8, on the one claim the platform is built on. It is worded as a property of the install now.
- **A test comment claimed `assayd-gateway-routes` refuses an ordinary identity's DELETE.** It does not: the policy matches `operations: ["CREATE", "UPDATE"]`, so who may delete a route is an RBAC question and not that policy's. **Whether the reservation should cover DELETE is a real question for A5.9 and is owed**: anyone with `httproutes` delete in a run namespace can currently remove an agent's serving route, and the operator restores it on the next reconcile rather than refusing the delete. The false claim is gone; the question is not settled here.
- **Four new chart args had no chart test.** The mutation this amendment celebrates — rendering `--gateway-enabled=false` regardless of the value — was caught *only* on the k3d e2e lane, which is the expensive gate and the one a contributor does not run. `TestTheGatewayValuesReachTheOperator` and `TestAnUnsetGatewayNamespaceFallsBackToTheOperators` close it, and the second pins A6.2's exact regression from the operator's side: `gateway.namespace` must reach the binary as the same namespace `admission.yaml`'s `$gwNS` renders, fallback included.
- **The stickiness assertion read the map instead of observing `merge()`** — `if !stickyTypes[CondGovernanceSkipped]` compared a map to itself, and **deleting `merge()`'s entire sticky arm left it passing**. That is the ninth-and-tenth test in this repository to pass with its subject deleted, and it was guarding precisely the sentence above about the condition flipping to `False` rather than vanishing. It asserts the transition now, for a normal-true type and an abnormal-true one together.

**Still owed.** The chart ships no Gateway and no agentgateway subchart (A1) — the e2e's Gateway is still the harness's. §3.1's `true → false` transition runs no teardown: with the gateway declared off the operator emits nothing **and sweeps nothing**, so a route left by an install that was once enabled stays until the operator is re-enabled or a human removes it. Route ACCEPTANCE is not read: §3.1 says `Ready` "requires accepted routes" and the operator does not look at route status, so a route the listener rejects still leaves its Agent `Ready`. And `GatewayIncompatible=CRDsAbsent` is owed as the per-Agent form of the refusal above — with the operational cost of the refusal named rather than left to be discovered: it freezes *all* reconciliation and *all* deletion fleet-wide, not only governance. Design 03's §3.1 table has no row for `gateway.enabled: true` and does not carry the `PolicyCompilerAbsent` reason this operator writes; that belongs in design 03 and is not added here, because that document is not this amendment's to edit beyond its Status line. The listener an emitted route attaches to is the hard-coded `http` with no value behind it, and its failure mode is silent (`NoMatchingParent`, 404s, `Ready` unaffected) — `values.yaml` says so beside `gateway.name` rather than the chart pretending to configure it.
*Note (2026-12-05): narrowed by A6.16 — with `gateway.managed: true` the chart renders the Gateway object; the agentgateway subchart is still not bundled and the e2e still uses its own Gateway.*

### A6.11 (2026-09-11) — the second review of A6.10: the route took its port from the wrong revision, and three tests could not fail

A second independent review of A6.10 returned **REVISE**: two blockers, three majors, six minors. It is recorded as its own amendment rather than folded into A6.10, because A6.10 already records the first review and a record is not rewritten.

**The route's port came from the desired spec; its backend came from the serving revision.** The emitter rendered `backendRef.name` from `status.activeRevision` and `backendRef.port` from `agent.Spec.Runtime`. Those describe different revisions for the whole of every rollout. A port is behaviour surface (ADR-0031), so a port edit mints R2 while R1 keeps answering on its old port, and `ensureService` renders only the desired revision's Service, so R1's Service never learns the new port. If R2 never came up — a bad image, a crashloop — the operator rewrote the serving route to `<agent>-R1:<new port>`. R1's Service does not publish that port. Every request through the gateway failed from then on, and nothing said so, because the operator does not read route status. An edit that was never promoted took down the revision that was still healthy. That is the failure the per-revision Service exists to prevent. A pinned rollback across a port change was worse: `ensureService` does not run at all under a pin.

The port is now read off the serving revision's Service, by the port name `a2a` (`servingBackendPort`). A missing Service or a missing port is an error, reported as `RouteApplyFailed` and `Degraded`, and the port is never guessed. `TestAPortChangeThatNeverComesUpDoesNotMoveTheServingRoute` edits the port, leaves R2 unavailable, and asserts that the route still names R1 at the port R1's Service publishes. It then promotes R2 and asserts that the route follows, port included. A unit test asserted the defect as correct: it compared the route's port with the spec while rendering against an unrelated revision. That test is replaced.

**`equalRoute` did not own `backendRefs[].filters` or `backendRefs[].namespace`.** This is the attack the first review caught at `rules[].filters`, one level down. The reviewer reproduced both on unmodified source. A `RequestMirror` on the backendRef survived every reconcile. A `namespace` on the ref also survived: it needs a `ReferenceGrant` nobody wrote, so the agent went off the air while it reported `Ready`. Both fields are compared now. `rules[].retry` and `rules[].sessionPersistence` are not gaps **on the standard channel**, whose CRD does not carry them — and the standard channel is the only one this repository installs or tests (envtest, `hack/e2e.sh`). Nothing requires it, though: an experimental-channel install keeps both fields and neither is compared.

**Three tests could not fail for the reason they claimed.**

- The `Ready=False` assertion on the route-failure path was nested inside `if Ready != True`. So `Ready=True`, the one outcome the test existed to forbid, skipped the check. Deleting the reconciler's `Ready=False` for that path left the test green. The assertion is now one guard.
- The drift test planted a mirror and a narrowed match in one update. The writer replaces `spec.rules` wholesale, so either comparison firing corrected both, and deleting either one left the test green. A6.10 said this pair was killed by mutation, and that was false.
- Nothing pinned the `parentRefs` and `hostnames` comparisons. Deleting either one left the whole envtest suite green.

`TestTheOperatorCorrectsDriftOnEachFieldOfTheRouteItEmitted` replaces the drift test. It has one planted drift per case — six cases when this amendment was written, eight after the re-review below. Each case first asserts that the drift survived the API server, because a field the CRD strips would make the case measure nothing. It then asserts that the whole spec returns to what it was.

**Design 03 §3.2's collision check now exists for routes, and it keys on the Agent's identity.** §3.2 says a name collision is "a compile error naming both inputs, never a silent reuse". Before this change, update authority was looser than delete authority. The sweep required the `agent-uid` label to match before it deleted a route. The converge path rewrote whatever it found under the name. Now a route at an Agent's name that carries another Agent's name or namespace labels is refused and left untouched. The refusal names both Agents and is reported as `RouteApplyFailed` and `Degraded`.

A route whose UID differs but whose name and namespace labels match this Agent belongs to a predecessor, and it is adopted. An Agent deleted while the gateway was declared off sweeps nothing, so refusing that route would block a recreated Agent forever behind a route nothing removes. A route with no `agent-uid` label is also adopted, whatever its other labels say. None of this is evidence against an attacker, because a label needs only `update` to forge. Forging the labels to differ gets a refusal for an Agent whose run namespace the forger can already write. Forging them to match gets an adoption that overwrites the forger's spec. `TestARouteAnotherAgentOwnsIsRefusedNotTakenOver` and `TestAPredecessorsRouteIsAdoptedNotRefused` pin the two halves.

**Removed, because nothing used them.**

- **RBAC:** `httproutes: patch` and `httproutes/status: get`. A6 granted them and no code ever called them: the emitter uses get, list, watch, create, update and delete, and route status is not read. A6.10 cited "a verb granted ahead of its code is rule 7 in RBAC form" for the agentgateway kinds and left these two in place.
- **Code:** `ownedRoutes`' no-matching-kind arm. It was meant to let the finalizer release if Gateway API were uninstalled under a running operator, but it could not fire. It runs only with the gateway enabled, which means `SetupWithManager` had already proved the CRD and started a cache-backed informer, and a `List` against a started informer answers from the cache, not the RESTMapper. Nobody has measured what uninstalling Gateway API under a running operator does; that is owed.

**`NOTES.txt` printed a hostname the operator might not use.** It interpolated `gateway.hostnameSuffix` unconditionally, while `operator.yaml` passes `--gateway-hostname-suffix` only when the value is set. An overlay that cleared the value got `<agent>.<ns>.` in the notes while the binary used `assayd.internal`. The notes now fall back to the same default. No test pins this, because `helm template` does not render `NOTES.txt`.

**Added to A6.10's "Still owed".** Design 10 §5 pages on `GatewayIncompatible=CRDsAbsent`, keyed on the reason. A6.10 made a missing CRD a refusal to start instead of that condition, so the page can never fire until the condition exists. The only signal is the operator pod's own CrashLoop.

**Measured by mutation, against a real API server.** Every mutation below compiles, and each one fails exactly the test named:

| Mutation | Finding | Result |
|---|---|---|
| Render the route's port from `port(agent.Spec.Runtime)` again | B1 | killed: `TestAPortChangeThatNeverComesUpDoesNotMoveTheServingRoute` |
| Stop comparing `backendRefs[].filters` | B2 | killed: only the `rules[].backendRefs[].filters` case |
| Stop comparing `backendRefs[].namespace` | B2 | killed: only the `rules[].backendRefs[].namespace` case |
| Stop comparing `rules[].filters` | M4 | killed: only the `rules[].filters` case |
| `equalMatches` always returns true | M4 | killed: only the `rules[].matches` case |
| `equalParentRef` always returns true | M5 | killed: only the `parentRefs` case |
| Per-hostname comparison never differs | M5 | killed: only the `hostnames` case |
| Drop the route-failure path's `Ready=False` | M3 | killed: `TestARouteThatCannotBeWrittenIsALoudDegradation` |
| Skip `routeCollision` | m9 | killed: `TestARouteAnotherAgentOwnsIsRefusedNotTakenOver` |
| Refuse on any UID mismatch, predecessors included | m9 | killed: `TestAPredecessorsRouteIsAdoptedNotRefused` |

Each drift mutation failed exactly one case, and no other. That is the property the single combined test lacked. The first two M5 mutations deleted the body of the comparison loop, which left the loop variable unused, so they **did not compile**. They are INVALID and prove nothing. They were replaced by the two rows above, which compile.

**The re-review of these fixes found one more gap of B2's class, and one comparison no test pinned.** `equalParentRef` compared five of a ParentReference's six fields, but not `port`, even though `ensureServingRoute` assigns the whole parentRef. A `parentRefs[0].port` planted on the unmodified head survived every reconcile. A parentRef's port must match the listener as well as its `sectionName`, so a wrong port attaches the route to no listener: the agent goes off the air while it reports `Ready`. The drift surviving was measured; the route matching no listener was not measured against a real gateway. Separately, nothing pinned `equalRoute`'s label comparison. Disabling it left every route test green. A route whose `agent-uid` label is edited is skipped by both the sweep and the finalizer, so it would outlive its Agent and keep publishing a hostname that reaches nothing. `port` is compared now. Both fields are cases in the drift table, and the table now asserts the four provenance labels as well as the spec:

| Mutation | Finding | Result |
|---|---|---|
| Stop comparing `parentRefs[].port` | re-review BLOCKER | killed: only the `parentRefs[].port` case |
| Never compare labels | re-review MINOR | killed: only the `metadata.labels[agent-uid]` case |

The same review corrected two sentences above: `retry` and `sessionPersistence` are not gaps only on the standard channel, and adoption is keyed on the `agent-uid` label alone.

### A6.12 (2026-09-11) — the A2A half is literal: an agent completes a `SendMessage` task through the gateway

A6.8 recorded what the MCP leg did not complete. ADR-0030's clause is "one agent completes one **A2A task** and one MCP tool call through the gateway", and A6.8 said the A2A half was not literal: `test/responder` served a conformant card and answered on `/assayd-test/echo`, which is on no A2A binding, so an agent completed a *request* through the gateway and not an *A2A task*. That record stands as what was true on 2026-09-09. This amendment is what changed.

**`test/responder` implements one A2A method, `SendMessage`, on the HTTP+JSON binding its card declares.** The request is `POST /message:send` carrying a `SendMessageRequest`. The response is a `SendMessageResponse` whose oneof carries a `Task` in `TASK_STATE_COMPLETED`. Field names and enum values are those protojson renders from `a2a.proto` @ `v1.0.1`. Every e2e request to an agent now uses it and sends `A2A-Version: 1.0`, and every answer is checked for a completed task — through `completedTask`, or, in the weighted split, by counting a backend only when its answer's state is `TASK_STATE_COMPLETED`. The five gateway tests do this: through the operator's route, after that route is recreated, under the authorization policy, beside the NetworkPolicy, and across the weighted split. So does the revision-Service test. `TestAnAgentAnswersThroughTheGateway` therefore completes an A2A task through the operator-emitted route. That is the A2A half of ADR-0030's clause for a **client**, not for an agent: the clause's subject is "one agent", and the MCP call in `TestAnAgentCallsAnMCPToolThroughTheGateway` (A6.8) is made by the harness's probe Pod, not by the responder, in a separate test against a separate backend. An agent that completes a task *by* calling a tool through the gateway is still owed.

**The state is asserted, not only the echo.** Every test used to pass when the body contained its own words. A 200 carrying any JSON, such as a gateway error page or a different agent's shape, would have passed a test that looked only for the text it sent. `completedTask` requires the oneof to carry a task, and requires that task's state.

**The responder refuses what is not a `SendMessageRequest`.** A body missing `messageId` or `role`, with the agent's role, or with no text part gets a 400. That includes the exact body every e2e sent before this amendment. A fixture that accepted it would let a caller that is not speaking A2A pass. The retired path returns 404, rather than staying beside the real method as a second, non-A2A way to get an answer.

**A6.8 said the fixture is not the place to grow a method set, and that was half right.** The half that stands is that the A2A *client* is design 08's (`assayd invoke`, `08:22`), and this fixture must not become the only thing in the repository that claims to speak A2A. Exactly one method is implemented, and the source enumerates what is not: `GetTask`, `ListTasks`, `CancelTask`, streaming (the card says `streaming: false`), push notifications, the extended card, `tenant`, `configuration`, and the binding's error mapping. Any A2A version but 1.0 is refused: spec §3.6 has a client send `A2A-Version` and an agent read an absent header as 0.3, so the responder refuses an absent or other value with a 400 naming `VersionNotSupportedError`. Answers carry `Content-Type: application/a2a+json`, which the HTTP+JSON binding says they SHOULD. A refusal is a 400 with a plain body, and a test may rely on the status code, not the shape. Two refusals are this fixture's choices rather than the proto's: text is its only input mode, and it holds a client's message to `ROLE_USER`, which the spec defines as a message "from the client to the server" and the proto does not enforce. What overrode the other half is that ADR-0030's stop criterion is literal, and an agent cannot complete an A2A task without a server that speaks A2A. Design 09 owns the real server templates; this fixture is not one.

**The review of this amendment found three things the first version claimed and did not do, and they are fixed rather than softened.** `countBackends` in the weighted-split test grepped only `"agent"` out of each answer, so a responder that never completed a task still passed it — the reviewer measured exactly that, 40 of 40; it now counts a backend only for a completed task and fails on any other. Nothing sent or checked `A2A-Version`, so by the spec's rule every request was a 0.3 request answered in 1.0 shapes; both sides now negotiate 1.0. And the sentence in CLAUDE.md and AGENTS.md said ADR-0030's clause was met, dropping its subject — the MCP call is the harness's, not an agent's; it now says so. Two responder behaviours were unmeasured — that each task gets its own id, and that every text part is echoed — and each has a test now.

**The operator still speaks no A2A.** It reads the card (design 02 A68, A71) and nothing else. Design 02 §5's row is corrected by design 02 A73.

**Measured by mutation.** Every mutation below compiles.

| Mutation (`test/responder`) | Killed by |
|---|---|
| Accept a request with no `messageId` | the `no messageId` case of `TestItRefusesWhatIsNotASendMessageRequest`. The old echo body is still refused under this mutation, because it lacks a `role` too. |
| Skip the `role` check | the `no role` and `the agent's role` cases |
| Answer `"ok"` instead of `TASK_STATE_COMPLETED` | `TestItCompletesASendMessageTask` |
| Encode a bare `Task` instead of the `SendMessageResponse` oneof | `TestItCompletesASendMessageTask` |
| Serve every method, not only POST | `TestItRefusesWhatIsNotASendMessageRequest` (the 405) |
| Drop the caller's `contextId` | `TestItCompletesASendMessageTask` |
| Accept a message with no text part | the `no text part` case |
| `test/responder` answers `TASK_STATE_WORKING`, measured on the e2e (k3d, `E2E_RUN=TestAnAgentAnswersThroughTheGateway$`) | `TestAnAgentAnswersThroughTheGateway` fails at `completedTask` with `the task is "TASK_STATE_WORKING", not TASK_STATE_COMPLETED`, through the gateway and on the operator's route |

**Run on k3d.** `make e2e`: 18 PASS, and the only SKIPs are the sentinel and the declared-off test. `ASSAYD_E2E_GATEWAY=0 make e2e`: 13 PASS, including `TestAnAgentAnswersARequestThroughItsRevisionService`, which completes a task through the revision Service; the gateway tests skip. Both runs exit 0.

**The review's fixes, measured.** Every mutation below compiles.

| Mutation | Killed by |
|---|---|
| `countBackends`'s responder answers `TASK_STATE_WORKING` (e2e, `E2E_RUN=TestWeightZeroActuallyContains$`) | `TestWeightZeroActuallyContains`: answers that identify a backend without completing an A2A task. The reviewer's run of this same mutation **passed, 40 of 40**, before the fix |
| The e2e helper sends no `A2A-Version` (e2e, `E2E_RUN=TestAnAgentAnswersThroughTheGateway$`) | `TestAnAgentAnswersThroughTheGateway` |
| The responder skips the version check | `TestItRefusesAnyVersionButOnePointZero` |
| The responder answers as `application/json` | `TestItCompletesASendMessageTask` |
| Every task gets the same id | `TestEachTaskGetsItsOwnID`. A first version of this mutation did not compile and is INVALID |
| Only the first text part is echoed | `TestEveryTextPartIsEchoed` |

Re-run on k3d after the fixes: `make e2e` 18 PASS, `ASSAYD_E2E_GATEWAY=0 make e2e` 13 PASS, both exit 0.

### A6.13 (2026-09-11) — an agent completes a task by calling a tool through the gateway

A6.12 made the A2A half of ADR-0030's clause literal for a **client**, and said so: the clause's subject is "one **agent**", and the MCP call in `TestAnAgentCallsAnMCPToolThroughTheGateway` was made by the harness's probe Pod, not by an agent. This amendment closes that gap, with test fixtures.

**The agent now makes the tool call itself.** `TestAnAgentCompletesATaskByCallingAToolThroughTheGateway` runs this sequence:

1. A caller sends one `SendMessage` to an agent through the operator's route.
2. The agent's `call_tool` skill makes an MCP `initialize`, `notifications/initialized` and `tools/call` exchange with `test/mcpserver`.
3. That exchange goes through the Gateway's `tools` listener, at the `ASSAYD_GATEWAY_URL` the operator injected.
4. The agent completes the task, and the tool's answer is the task's artifact.

So one agent completes one A2A task *and* one MCP tool call, both through the gateway.

**Two facts show the call went through the gateway and not around it.**

- The agent has no other address for tools. With `ASSAYD_GATEWAY_URL` unset, the skill fails the task instead of falling back; `TestWithNoGatewayTheToolCallFailsRatherThanGoingElsewhere` covers this.
- Once the gateway's allowlist excludes `delete_everything`, the agent's task fails with `TASK_STATE_FAILED`, carrying the gateway's `Unknown tool: delete_everything`. The fixture MCP server answers that tool normally, so the refusal can only be the gateway's. The allowed tool keeps completing.

**`gateway.url` is new in the chart, because `ASSAYD_GATEWAY_URL` was never injected.** The operator has had `--gateway-url` since design 02 §11, but no chart value reached it, so no agent on any install received the variable. Every agent's egress contract was empty. `gateway.url` now renders `--gateway-url` when set and renders nothing when unset. `TestTheGatewayURLReachesTheOperatorOnlyWhenSet` pins both. `hack/e2e.sh` sets it to the Gateway's `tools` listener, and the e2e asserts that the URL the agent reports back is the one the chart was given.

**Still not governed, and still hand-authored.** The MCP backend, its route and the allowlist remain hand-authored, and nothing in assayd emits them. The tool call is unauthenticated at the gateway: no identity is attached to the agent's egress, because design 06 has no implementation. Nothing enforces that an agent's egress goes *only* to the gateway either. No egress NetworkPolicy is materialized, so an agent that knew another address could use it. The fixture simply has no other address.

**Measured by mutation.** Every mutation below compiles.

| Mutation | Killed by |
|---|---|
| The chart stops passing `--gateway-url`, so no gateway is injected (e2e, `E2E_RUN=TestAnAgentCompletesATaskByCallingAToolThroughTheGateway$`) | `TestAnAgentCompletesATaskByCallingAToolThroughTheGateway`: the operator renders no `ASSAYD_GATEWAY_URL` into the workload. **Two first runs of this mutation survived**, and the reason was the mutation harness, not the test. The paragraph below explains |
| `callTool` drops the Host header, so the call reaches no tool route | `TestItCompletesATaskByCallingATool` |
| `callTool` sends `ping` instead of `initialize` | `TestItCompletesATaskByCallingATool` and `TestARefusedToolFailsTheTaskAndSaysWhy`. A first version of this mutation, which skipped the call entirely, did not compile and is INVALID |
| A gateway's JSON-RPC refusal is treated as success | `TestARefusedToolFailsTheTaskAndSaysWhy` |
| With no gateway injected, the call goes ahead anyway | `TestWithNoGatewayTheToolCallFailsRatherThanGoingElsewhere` |

**A mutation survived twice, and the first explanation for it was wrong.** The harness that removed the `--gateway-url` line kept its backup as `charts/assayd/templates/operator.yaml.b`. Helm renders every file under `templates/`, so the unmutated copy was rendered and installed beside the mutated one, and the operator kept the flag. That was confirmed on the cluster: the operator running under the "mutated" image still carried `--gateway-url`. Rendering the mutated chart with no backup present produced no flag. The first explanation recorded was a leftover Pod from the previous run, and that was not the cause. The test was hardened on the strength of that wrong explanation, and the hardening stays because it is defensive, not because it fixed anything. It waits until the previous Agent and all of its workloads are gone before creating a new one, because the same spec mints the same revision name. It also asserts `ASSAYD_GATEWAY_URL` on the Deployment *this* run's operator rendered, before any request is sent. With the backup kept outside the chart, the mutation is killed at that assertion. Mutation harnesses in this repository back up to a sibling file. That is harmless next to Go sources, which ignore the extension, and it is fatal inside `charts/*/templates/`.

**Run on k3d.** `make e2e`: 19 PASS. `ASSAYD_E2E_GATEWAY=0 make e2e`: 13 PASS, with the new test skipping, like every gateway test there. Both exit 0.

**The independent review of this amendment returned APPROVE, and its five minors were fixed rather than left.**

- **The bypass.** The reviewer pointed `gateway.url` straight at the MCP server, bypassing the gateway. The injection check, the `echo_text` completion and the reported URL all still passed. The test failed only at the refusal assertion. So that assertion carries the "through the gateway" claim, and it is specific to agentgateway: the fixture's own reply to an unknown tool is `no such tool`, never `Unknown tool:`.
- **The fake MCP server pinned none of the client's protocol behaviour.** It recorded only path, Host and method, so four mutations of the client survived: dropping `MCP-Protocol-Version`, narrowing `Accept`, dropping the session id, and ignoring `isError`. The fake is now strict:
  - It issues a session id and refuses any request that does not echo it.
  - It refuses a request without `MCP-Protocol-Version` or a two-type `Accept`.
  - It answers `tools/call` as SSE that leads with an empty priming event and a notification before the response, as the spec allows.
  - It covers `isError`, a refused notification, and an un-offered protocol version.
- **The client read the first `data:` line as the answer.** A server that sent a notification first would have completed the task with an empty artifact, a silent wrong success. The client now takes the event whose `id` matches the request.
- **Two other client gaps.** The client ignored a notification's HTTP status, and it adopted whatever `protocolVersion` the server answered. It now requires a 2xx, and it refuses a version it did not offer.
- **The e2e never showed the refused tool working before the allowlist.** It now asks for `delete_everything` through the gateway with no policy in place and requires `TASK_STATE_COMPLETED`. So the later refusal is the allowlist's, not some other gateway behaviour.
- **`values.yaml` overstated what it guarantees.** It said an Agent "cannot point its egress elsewhere". What holds is only that it cannot override the variable, and nothing restricts where egress goes.

| Mutation of the MCP client | Killed by |
|---|---|
| No `MCP-Protocol-Version` header | `TestItCompletesATaskByCallingATool`, `TestARefusedToolFailsTheTaskAndSaysWhy` and the `isError` case |
| `Accept: application/json` only | every tool test |
| Session id not echoed | `TestItCompletesATaskByCallingATool`, `TestARefusedToolFailsTheTaskAndSaysWhy` and the `isError` case |
| `isError` ignored | only the `isError` case |
| The first `data:` line is taken as the answer | `TestItCompletesATaskByCallingATool` and the `isError` case |
| A refused notification is ignored | only the refused-notification case |
| Any server `protocolVersion` is accepted | only the un-offered-version case |

The first four survived before the fake server was made strict, and all seven compile. The first two rows fail the tool tests because the strict fake refuses the request outright.

### A6.14 (2026-09-12) — the chart's half of design 03's first-slice operator wiring

Design 03 A70 implements the operator wiring its first slice needs (03 §1.1). Four parts of it are this design's: two grants, two admission policies, and two values. They are recorded here in this design's terms, because A5.7's RBAC table and A5.9's list of policies no longer describe what the chart renders.

**RBAC (extends A5.7).**

| Grant | Why | Scope |
|---|---|---|
| `agentgatewaypolicies` (`agentgateway.dev`): `get`, `list`, `watch`, `create`, `update`, `delete` | the operator watches each Agent's `<agent>-auth`, writes it through design 03's `Create` (design 03 A71), reads it live there, on teardown and on a NACK, and deletes it after the route | the generated ClusterRole, because run namespaces are created at run time. **No `patch`**: the compiler writes over owned fields, never by server-side apply. *(`create` and `update` added by design 03 A71, with the code that calls them.)* |
| `events` (core): `list`, `watch` | the watch on the gateway's `AgentGatewayNackError` Warning Events (design 03 §3.3) | a Role and RoleBinding in `gateway.namespace`, rendered only with `gateway.enabled`. The ClusterRole keeps `create`, `patch` and nothing more |
| `gateways` (`gateway.networking.k8s.io`): `get`, on `gateway.name` only | design 03 A75 reads the assayd Gateway's labels, listeners and `allowedListeners` before a `401` is credited, and holds when it cannot | a Role and RoleBinding, `-gateway-labels`, in `gateway.namespace` with `resourceNames: [gateway.name]`, rendered only with `gateway.enabled`. Nothing lists or watches Gateways, and nothing reads a ListenerSet. *(Added by design 03 A75.)* |

**Admission (extends A5.9).** Two more policies and bindings are rendered on every install. Each has `failurePolicy: Fail` and its identities inline, and each matches only namespaces labelled `assayd.dev/run-namespace: "true"`, a label A5.9's first policy reserves:

- `assayd-gateway-policies`. A `CREATE` of an `AgentgatewayPolicy`, or an `UPDATE` that changes its `spec` or labels or adds a finalizer or an ownerReference, is admitted only from the identities A5.9's route policy admits: the operator and `admission.extraOperators`. It matches nothing until agentgateway's CRDs are installed.
- `assayd-api-keys`. The same rule applies to a `ConfigMap` carrying `assayd.dev/api-keys`, with any value, on the old object or the new one. The reserved content is `data`, `binaryData`, labels and `immutable`, with any added finalizer or ownerReference, and `admission.apiKeyWriters` is admitted as well as the operators.

An `UPDATE` that changes none of the reserved content is admitted. The garbage collector removes the `foregroundDeletion` and `orphan` finalizers by `UPDATE`, and a first version that refused it left the object Terminating forever. `DELETE` is not matched, as A6.10 records for routes.

**Values.**

- `admission.apiKeyWriters`, with `users` and `groups`, and by default `groups: [system:masters]`. It names who besides the operator may write a key set, which design 03 §3.4.4 says an administrator writes. kubeadm's admin kubeconfig, which kind uses, is in `kubeadm:cluster-admins`, not `system:masters`, and has to be listed.
- `gateway.servingUrl`, rendered as `--gateway-serving-url`: the Gateway's serving listener. The operator validates it when it is set, and nothing reads it until design 03's compiler probes there.

**Measured.** In envtest, against the chart's own rendered policies (`test/envtest/admission_reservation_test.go`). And on k3d (`test/e2e/reservation_test.go`), which also checks both grants by SubjectAccessReview: that `events` cannot be read outside the Gateway's namespace, and that `agentgatewaypolicies` cannot be written.

**Not done.** The chart still ships no Gateway (A1), so `gateway.namespace` names one the harness creates.

### A6.15 (2026-09-14) — tool routes: `admission.toolRouteWriters` may attach off the serving listener (the human's T1)

**Why.** ADR-0030's slice needs one agent to complete an MCP tool call through the gateway. An audit found that no real user could publish the tool. A5.9's `assayd-gateway-routes` reserved every HTTPRoute naming the assayd Gateway to the operator and `admission.extraOperators`, whichever listener it attached to, and nothing in assayd emits a tool route. The e2e got its tool route only by impersonating the operator's ServiceAccount (A6.8, A6.13). `admission.extraOperators` is not a fix: an identity in it can also write the reserved namespace labels (A5.9) and author `AgentgatewayPolicies` in run namespaces (A6.14).

**The decision, the human's (T1, 2026-09-14).** A chart value, `admission.toolRouteWriters`, with `users` and `groups` in the shape of `admission.apiKeyWriters`. The identities it names may create and update HTTPRoutes that name the assayd Gateway, on listeners other than the serving listener `http`. The serving listener stays the operator's. The default is empty, which admits no one but the operator on any listener.

**The rule, exactly** (`charts/assayd/templates/admission.yaml`). The policy matches `CREATE` and `UPDATE` of `httproutes` and, since this amendment, `grpcroutes`. A GRPCRoute attaches to an HTTP listener as an HTTPRoute does, with the same `parentRefs` and `hostnames`, so leaving it out left the serving listener open to anyone who could write one, for every author, before and after T1. The independent review of this amendment found that. A route *names the assayd Gateway* through a `parentRef` whose `name` is `gateway.name` and whose namespace is `gateway.namespace`; a `parentRef` with no namespace means the route's own, as before (A6.2). A *write* is a `CREATE`, or an `UPDATE` that changes the route's `spec`, labels or annotations, or adds a finalizer or an `ownerReference`. Three validations apply, and each refuses with its own message, so a refusal names its fix:

| # | Refuses a write to a route | Unless the author is |
|---|---|---|
| 1 | that names the assayd Gateway, before or after the write | an operator, or in `admission.toolRouteWriters` |
| 2 | with a `parentRef` to the Gateway that names `sectionName: http`, or names no `sectionName`, before or after the write | an operator |
| 3 | naming the Gateway, with no `hostnames`, or with any hostname an Agent's serving host could match | an operator |

"An operator" is the operator's ServiceAccount and `admission.extraOperators`, unchanged. What each `parentRef` shape means for a tool route writer:

| `parentRefs` | Tool route writer |
|---|---|
| `sectionName: tools` | admitted |
| `sectionName: tools`, `port: 8081` | admitted: a port only narrows a named listener |
| no `sectionName` | refused: it attaches to every listener, the serving one included |
| a `port` and no `sectionName` | refused: it attaches to every listener on that port |
| `tools` and `http` | refused |
| `tools`, and another Gateway's `http` | admitted: the other Gateway is not assayd's |
| a bare name, from the Gateway's namespace, on `http` | refused, as with the namespace written out |
| an `UPDATE` from `tools` to `http`, or removing `sectionName` | refused |
| an `UPDATE` moving the operator's serving route to `tools`, or off the Gateway | refused: the old object names `http` |

**The serving listener is a constant, not a value.** It is `http`, the operator's `GatewayListenerName`, because the chart renders no Gateway to read a listener from (A1, and `values.yaml` beside `gateway.name`). The chart test holds the chart's `http` equal to the operator's constant.

**Hostname and port, and why rule 3 exists.** Gateway API hands a request to a listener by port, then by the most specific listener hostname that matches, and only then to the routes attached to that listener. The harness's listeners are on separate ports, `http` on 8080 and `tools` on 8081, so there a tool route cannot receive a request sent to the serving port. A Gateway can, though, carry a second listener on the serving port with a hostname such as `*.assayd.internal`. A request for `pricer.payments.assayd.internal` would then go to that listener, and a tool route there matching the host would take the Agent's traffic, with every caller's API key. It could also answer the policy compiler's anonymous probe with a `401` that is not `<agent>-auth`'s (design 03 §3.3.3). This is the capture set design 03 A75's `capturingListeners` reasons about for policies: a listener on the serving port whose hostname is unset or matches the host. **That capture is argued from Gateway API's listener selection, not measured on agentgateway 1.5.0.** The harness's listeners are on separate ports, so no test here puts two listeners on one. Rule 3 refuses the hosts either way.

The chart cannot read the Gateway's listeners. It renders no Gateway (A1), and a `paramRef` to the Gateway would, while the Gateway is absent, deny every HTTPRoute write in the cluster or skip the policy (A5.9's reason for rendering identities inline). So rule 3 refuses by host instead. The serving hosts are `<agent>.<namespace>.<suffix>`, where the suffix is `gateway.hostnameSuffix`, or the operator's default `assayd.internal` when the value is empty, as `operator.yaml` falls back. The chart refuses to render, and the operator refuses to start with, a suffix that is not a lowercase DNS name, so the rule and the routes compare the same string. A tool route writer's hostnames must all be clear of it. These are refused:

- the suffix itself;
- any name ending in `.<suffix>`, which includes a wildcard below it such as `*.payments.assayd.internal`;
- a wildcard at or above it, such as `*.assayd.internal` or `*.internal`;
- no hostnames at all, which matches every host.

**A defect fixed on the way, for every author.** A5.9's policy judged every `UPDATE` by a non-operator to a route naming the Gateway as a write, including the garbage collector's removal of the `foregroundDeletion` finalizer. So a foreground-deleted route stayed Terminating forever, and with it the teardown of the Agent that waits for it (design 03 A70). This was measured: mutation M13 below restores that shape, and the envtest's garbage-collector case fails. The route reservation now uses the rule the other two reservations already use (A6.14): an `UPDATE` that changes nothing reserved is admitted. What a Terminating route says stays reserved.

**A tightening, for every author.** The old object is judged as well as the new one. Before, only the new object was, so anyone with `update` on httproutes in a run namespace could detach an Agent's serving route from the Gateway, and the operator put it back on its next reconcile (A6.10's drift correction). Now that `UPDATE` is a write to a route that names the Gateway (rule 1), and one on its serving listener (rule 2).

**RBAC is not granted.** The value only lifts the admission refusal. Each identity still needs its own `create` and `update` on httproutes where it writes them, and the listener's `allowedRoutes` must admit that namespace. `values.yaml` and `NOTES.txt` say so. The e2e grants its identity a Role on httproutes in the tools namespace, as an administrator would.

**Measured.**

- envtest (`test/envtest/admission_toolroutes_test.go`), against the chart's own rendered policy, narrowed only by a label on the test's namespaces. `TestAToolRouteWriterAttachesOnlyOffTheServingListener` runs 23 HTTPRoute creates, 4 GRPCRoute creates, 10 updates of a tool route, 4 updates of the operator's routes, and a foreground delete finished by the garbage collector. The identities are a listed user, a member of a listed group, an unlisted identity, a `system:masters` member who is not listed, the operator and the garbage collector. Every refusal is checked against the message of the validation that must make it. `TestWithNoToolRouteWritersOnlyTheOperatorAttachesARoute` renders the default and refuses the same user and group on `tools`.
- chart (`test/chart/toolroutes_test.go`). With the value empty, the rendered writer expression admits nobody, and the operator list is unchanged. With the value set, users land in the user list and groups in the group list, of this policy and no other. The serving listener is the operator's constant, and the suffix follows `gateway.hostnameSuffix`. The policy stays cluster-wide.
- e2e (k3d). `hack/e2e.sh` installs the chart with `admission.toolRouteWriters.users={assayd-e2e-tool-author}`. Both MCP tests author their tool route as that identity, with RBAC on httproutes only (`attachMCPRoute`). `TestTheInstalledRouteReservationKeepsToolRouteWritersOffTheServingListener` refuses the identity on `http`, with no `sectionName`, and with an Agent's host, refuses an unlisted identity on `tools`, and admits the listed one there.

**Measured by mutation.** Every mutation below renders and compiles. Each was backed up outside `charts/`, which A6.13 found necessary, and restored by copy.

| Mutation (`admission.yaml`) | Killed by |
|---|---|
| M1 `toolWriter` admits everyone | envtest: an unlisted identity's route on `tools` is admitted, so both tests' enforcement probes fail; chart: the exact writer expression |
| M2 groups not consulted | envtest: the group member on `tools`; chart |
| M3 users not consulted | envtest: every listed-user case; chart |
| M4 no `sectionName` is not serving | envtest: no `sectionName`, a port and no `sectionName`, another Gateway plus none, the `UPDATE` removing `sectionName` |
| M5 the old object is not judged for rule 2 | envtest: moving the operator's serving route to `tools`, and off the Gateway |
| M6 the new object is not judged for rule 2 | envtest: every create on `http` or without `sectionName` |
| M7 rule 3 always passes | envtest: all six hostname cases |
| M8 no hostnames admitted | envtest: the no-hostnames case, with the field absent |
| M9 a wildcard above the suffix admitted | envtest: `*.internal` |
| M10 a name under the suffix admitted | envtest: the serving host, `*.payments.assayd.internal`, a clear host beside a serving one, the `UPDATE` adding a serving host |
| M11 the suffix itself admitted | envtest: `assayd.internal` |
| M12 `all` becomes `exists` | envtest: a clear host beside a serving one, and the `UPDATE` adding one |
| M13 every `UPDATE` is a write, the rule before A6.15 | envtest: the garbage collector could not finish the foreground delete |
| M14–M17 labels, annotations, an added finalizer, an added `ownerReference` not reserved | envtest: exactly the one matching non-writer `UPDATE` case, each |
| M18 `spec` not reserved | envtest: eight `UPDATE` cases |
| M19 rule 1 ignores the old object | envtest: a non-writer moving a tool route off the Gateway |
| M20 a bare-name `parentRef` not resolved to the route's namespace | envtest: the bare name on `http`; chart |
| M21, M22 the operator not exempt from rule 2, from rule 3 | envtest: the operator's cases |
| M23 the serving listener rendered as `https` | envtest: every `http` case; chart: the constant, and the message |
| M24 `gateway.hostnameSuffix` ignored | chart only: envtest renders the default suffix, so it cannot see this |
| M25 `admission.toolRouteWriters` not rendered | envtest: every listed-identity case; chart |
| M26 rule 3 applied to a route not naming the Gateway | envtest: the control, an unlisted identity's route to another Gateway |
| M27 rule 2 ignores an old `parentRef` with no `sectionName` | envtest: a tool route writer narrowing a route with no `sectionName` onto `tools` |
| M28 `grpcroutes` not matched | envtest: the GRPCRoute cases on `http`, with an Agent's host, and from an unlisted identity; chart |
| M29 an empty `hostnames` list admitted (the `size(...) > 0` clause dropped) | envtest: the case with `hostnames: []` |

**The independent review of this amendment returned REVISE**, with no blocker, one MAJOR and five MINORs. Each is fixed rather than recorded:

- **MAJOR.** The recipe's first draft, `docs/mcp-tools.md`, gave the Gateway's Service as `assayd-gateway.<ns>`. agentgateway names it after the Gateway, `assayd.<ns>`, so a reader copying it would have injected an address that does not resolve into every Agent. The recipe is now `docs/install.md` section 6, which takes the name from the Service's `gateway.networking.k8s.io/gateway-name` label, as `hack/e2e.sh` does.
- **Rule 2's old-object half was untested for a `parentRef` with no `sectionName`.** The reviewer's mutation, M27, survived both envtests. A case narrowing such a route onto `tools` now kills it.
- **GRPCRoutes were not reserved**, as above.
- **The e2e wrote as a freshly bound identity with no wait for RBAC to take effect.** `routeWriterClient` now waits until a SelfSubjectAccessReview allows the write.
- **Design 03's Status line and README row did not name A76**, and `NOTES.txt` printed an empty `groups:` when only users were set. Both are fixed.

**A second independent review, of the recipe as moved into `docs/install.md` section 6 and `docs/agent-contract.md`, returned REVISE**, with one BLOCKER and five MINORs, each fixed:

- **BLOCKER.** The recipe's upgrade from a checkout would have replaced the running operator with the checkout's default image, `ghcr.io/quinyte/assayd-operator:0.1.0`, a tag that is not published. The command now pins the published `0.3.0` operator by digest, and says that no test takes this path: the harness installs from a checkout with an image it builds.
- **An unmeasured claim.** The docs said `Unknown tool: <name>` is also the answer for a tool the server does not have. No test sends one through the gateway, and the fixture answers an unknown tool with `isError` and `no such tool`. The claim is gone.
- The Sources row cited the test that does not assert the literal `Unknown tool`; the recipe's Role lacked the `patch` that `kubectl apply` needs; one expected result could not be seen in the order the recipe runs; and "no one but the operator" left out `admission.extraOperators`. All fixed.

**The review of PR #39 returned APPROVE**, with no blocker, no major and six minors, each fixed:

- **A tool route in a run namespace reaches an Agent with no `<agent>-auth`.** It is recorded under *What stays open* below; mitigation is RBAC and `allowedRoutes` configuration.
- **ListenerSets.** The assayd Gateway's `spec.allowedListeners.namespaces.from` should be unset or `None` (both accepted: absent, `{}`, `from: None`). The reviewer measured an identity in no list admitted with a `parentRef` of kind `ListenerSet`.
- **The hostname suffix's case.** The chart lower-cased `gateway.hostnameSuffix` for rule 3 and the operator did not, and the operator checked only that it was non-empty. So an uppercase suffix made the two compare different strings, and every emitted route failed the HTTPRoute CRD's hostname pattern. This was reproduced first against a real API server: `pricer.<ns>.Agents.Example` was refused (`spec.hostnames[0] ... should match '^(\*\.)?[a-z0-9]...'`), and `NewAgentReconciler` accepted the suffix. Now the chart fails at render (`assayd.validate`), and the operator refuses at startup any suffix that is not a lowercase DNS subdomain, with an error naming the flag and a lowercase example. Rule 3 uses the value as given. The chart test that pinned `Agents.Example` as rendering now pins a lowercase suffix.
- **A group every identity carries**, such as `system:authenticated`, turns `toolRouteWriters` or `apiKeyWriters` off. `values.yaml` and `docs/install.md` now say so.
- **Design 03 §3.2, §6 and A76 said only the operator's ServiceAccount writes on `http`.** `admission.extraOperators` does too, and they say so now.
- **The shared-port capture** is marked as argued from the specification, not measured on agentgateway 1.5.0.

| Mutation | Killed by |
|---|---|
| MA `assayd.validate` accepts any suffix | `TestANonLowercaseHostnameSuffixDoesNotRender`: all four bad suffixes render (`hostname_suffix_test.go:27`) |
| MB the operator accepts any suffix | `TestAnEnabledGatewayWithNoGatewayNamedIsRefused`: the uppercase and trailing-dot cases build (`httproute_test.go:335`) |
| MC the operator refuses every suffix | the same test's control: a lowercase suffix is refused (`httproute_test.go:348`) |

M1–M28 were re-run against the changed template, and every one is still killed. M24 is still killed by the chart alone, now through a lowercase suffix.

**A delta review of PR #39 at `1c527df` returned REQUEST CHANGES**, with one MAJOR and four MINORs, each fixed:

- **MAJOR.** `0.3.0` was the historical recipe pin. Its digest predates the card fetch and auth probe changes in #38, and this amendment's startup suffix refusal. No unreleased build is pinned.
- **The refusals' "such as" hint could repeat the refused value**, for `agents..example` or `Agents_Example`. The chart and the operator now suggest the value trimmed and lower-cased only when that is valid, and `assayd.internal` otherwise.
- **`values.yaml` and `docs/install.md` said a broad group turns the tool route reservation off**, leaving only RBAC. Rules 2 and 3 still apply to every identity, and the text now says so. For `apiKeyWriters` the reservation is the writer check alone, and the text says that.
- **`--set gateway.hostnameSuffix=123` failed the render with `len of type int64`.** The chart now reads the value as its string, in `assayd.validate` and in rule 3, as `operator.yaml` renders it.
- **The chart's refusal said the operator refuses the suffix at startup.** It does only with `gateway.enabled`, and the message now says so. Rule 2's message now names `admission.extraOperators`.

The reviewer's tool raised two items it had not verified. Both were real:

- **`hostnames: []` was pinned by no test.** M8 drops the whole guard and was killed by the case with the field absent. A mutation dropping only `size(...) > 0`, M29, would have survived, because no case set an empty list. One does now.
- **A static `AgentgatewayBackend` can name an Agent's Service.** agentgateway 1.5.0's CRD schema has `spec.static.host`. This is recorded, unmeasured, under *What stays open*; administrators should grant `agentgatewaybackends` only to identities they would trust with direct access to every Agent.

| Mutation | Killed by |
|---|---|
| MD the chart's hint never falls back to the default | `TestANonLowercaseHostnameSuffixDoesNotRender`: the two fallback cases (`hostname_suffix_test.go:47`) |
| ME the chart's hint repeats the refused value | the same test: the four other hint cases |
| MF the operator's hint never falls back | `TestAnEnabledGatewayWithNoGatewayNamedIsRefused`: the two fallback cases (`httproute_test.go:366`) |
| MG `assayd.validate` reads the suffix without `toString` | `TestANumericHostnameSuffixRendersAsItsString`: `123` fails the render (`hostname_suffix_test.go:63`) |
| MH rule 3 reads the suffix without `toString` | the same test: rule 3 renders `h == 123` (`hostname_suffix_test.go:65`) |
| M29 | the empty-list case (`admission_toolroutes_test.go:246`) |

**What stays open.**

- **~~Where a tool route sends traffic is not checked.~~** *(Closed by A8.)* An `AgentgatewayBackend` can name a static host, an Agent's revision Service included. A tool route writer who may also write one in its namespace can publish an Agent on a tool listener with no `<agent>-auth`. A cross-namespace `backendRef` into a run namespace needs a `ReferenceGrant` there, which is RBAC's; a static backend needs none. Within the cluster this adds no reach, because nothing stops a Pod reaching the same Service directly (A5.4). From outside the cluster it can, wherever the Gateway is exposed. ~~No reservation of Backends exists.~~ A8 reserves them to operators and `admission.backendWriters`. The static host is `spec.static.host` in agentgateway 1.5.0's `AgentgatewayBackend` CRD, pinned in `test/conformance/testdata`. That a static backend reaches an Agent's Service is read off that schema, not measured. Administrators should grant `agentgatewaybackends` only to identities they would trust with direct access to every Agent, or list them in `admission.backendWriters`.
- **`TLSRoute`, `TCPRoute` and `UDPRoute` are not reserved.** Each attaches only to a listener of its own protocol, so none can attach to the HTTP serving listener. A listener of one of those protocols on the serving port would be an administrator's choice, and is not measured here. Whether agentgateway 1.5.0 serves a GRPCRoute on an HTTP listener at all is also unmeasured; it is reserved because it could.
- **A route attached through a ListenerSet does not name the Gateway**, so this policy does not see it. A ListenerSet can add a listener on the serving port with the hostname `*.<suffix>`, and the review of PR #39 measured an identity in no list admitted with a `parentRef` of kind `ListenerSet`. Design 03 A75 holds every `-auth` transaction while the Gateway admits ListenerSets; the reservation itself does not. The assayd Gateway's `spec.allowedListeners.namespaces.from` should be unset or `None`. This predates A6.15.
- **Rule 3 trusts that the chart and the operator read the same suffix.** They do, from `gateway.hostnameSuffix`. An operator given a different `--gateway-hostname-suffix` outside the chart is not covered.
- **~~A tool route in a run namespace reaches an Agent with no `<agent>-auth`.~~** *(Closed by A8.)* Suppose a tool route writer also holds `httproutes` RBAC in a run namespace, and a tool listener's `allowedRoutes` selects that namespace, by `from: All` or by a selector that matches it. The writer can create a plain HTTPRoute on that listener, with a hostname rule 3 admits, whose `backendRefs` name an Agent's revision Service in the same namespace. No Backend and no `ReferenceGrant` is involved, and the Agent is reached with no `<agent>-auth` in front of it. ~~Nothing in admission refuses it: the rule reads a route's `parentRefs` and `hostnames`, not its `backendRefs` or its namespace.~~ A8's `assayd-run-namespace-routes` policy refuses non-operator routes in run namespaces.
- **`DELETE` is still RBAC's** (A6.10).

### A6.16 (2026-12-05) — the chart can render the Gateway object (gateway.managed), and the quickstart values

With `gateway.managed: true` (requires `gateway.enabled: true`) the chart renders a Gateway and its namespace. The default is `false`, so the default install is byte-identical to before. The Gateway's shape follows `hack/e2e.sh` for the serving listener: `gatewayClassName: agentgateway`, listener `http` on port 8080 selecting `assayd.dev/run-namespace: "true"`. The `tools` listener (port 8081) differs deliberately: the harness selects a separate `TOOLS_NS` namespace it creates, while the chart uses `allowedRoutes.namespaces.from: Same` — the Gateway's own namespace — because a quickstart install has no separate tools namespace and `Same` is a reasonable default an administrator can override with a custom Gateway. The namespace carries PodSecurity `baseline` because agentgateway v1.5.0's proxy cannot run under `restricted` (A6.3). The Service agentgateway 1.5.0 creates is named after the Gateway (`assayd`, not `assayd-agentgateway`), measured on kind by label `gateway.networking.k8s.io/gateway-name=assayd`.

`gateway.namespace` must be set explicitly when `gateway.managed` is true, must differ from the operator's namespace, and must be a DNS-1123 label that starts with a letter and is not one of `y n yes no on off true false null`; the same rule applies to `gateway.name` and the operator's `namespace`, and each must be a string. The chart refuses anything else at render, because a value YAML would read as a boolean, null or number breaks the templates that render it unquoted (#218). The two namespaces have incompatible PSA labels (baseline vs restricted), measured on kind: placing both in `assayd-system` violates `restricted:latest` on the proxy's `seccompProfile`. `charts/assayd/values-quickstart.yaml` enables both flags and sets `servingUrl` and `url` to the chart Gateway's in-cluster Service, so `helm install --wait` completes on a cluster with Gateway API CRDs and agentgateway already installed, once the operator image is built and loaded. The agentgateway subchart is still not bundled, and `hack/e2e.sh` still creates its own Gateway.

### A6.17 (2026-12-05, #114) — CRD upgrade step is documented `kubectl apply`, not a hook or separate chart

**The gap.** `helm upgrade` never updates a chart's `crds/` directory. An install upgraded from a chart version that lacks newer `status.eval` subfields (like `passed[]`, `blocked`, `cases`) keeps the old schema: the API server prunes those fields without an error, and a verdict or eval record the operator writes is lost. An install upgraded from before the EvalSuite CRD has no EvalSuite kind at all. The gap was measured on 2026-09-12 against `status.auth` (design 03 §3.3) and was confirmed as a defect: an Agent's `-auth` transaction could not keep its record. The e2e harness (`hack/e2e.sh`, lines 552–559) has applied `charts/assayd/crds/` before every install since then, so CI never sees the upgrade path.

**What the operator already reports:**

| Condition | Reason | Trigger | Consequence |
|---|---|---|---|
| `GatesSkipped=True` | `EvalSuiteCRDAbsent` | EvalSuite CRD absent | Rollout proceeds ungated (design 02 §3.3, core tier) |
| `GatesPassed=False` | `EvalRecordNotKept` | Agent CRD lacks `status.eval.passed` or other required subfields | Candidate held at zero traffic; `Ready=True` if an earlier revision serves, else `Ready=False/EvalRecordNotKept` |
| `GatesPassed=False` | `EvalRecordUnverifiable` | Agent CRD read failed and no cached answer exists (not a stale-schema condition) | Candidate held at zero traffic; `Ready=True` if an earlier revision serves, else `Ready=False/EvalRecordUnverifiable` |
| `PolicyApplyIncomplete=True`, `Ready=False` | `AuthRecordNotKept` | Gateway-enabled Create: `status.auth` was written but pruned | Create stops before route write; nothing written to gateway |

Each message names the cause and, where applicable, the `kubectl apply` remedy (`EvalRecordUnverifiable` is a read failure, not a stale schema, so it does not prescribe an apply). The EvalSuite detector caches its answer for the configured discovery interval (default 30 s, `DefaultEvalRecordCheckTTL`); after applying CRDs, trigger a reconcile (e.g., annotate the Agent) after that interval, or restart the operator to refresh at once.

**What is not reported:** Pruning `status.revisionServices` is logged but raises no condition on the normal path (`service.go` lines 406–409); v0.4.1 already carries `status.auth` and `status.eval` (though it lacks newer subfields of `status.eval`), so `AuthRecordNotKept` is not a v0.4.1-to-HEAD issue.

**Options considered:**

1. **(a) Document `kubectl apply` before `helm upgrade`.** This is what the harness does. The user copies the command from `docs/install.md`, which already says this in §4. The command is: `kubectl apply --server-side --force-conflicts -f charts/assayd/crds/`. Cost: one copy-paste per upgrade. Benefit: no RBAC change, no new chart, no hook, no failure mode beyond what apply itself can produce.

2. **(b) A pre-upgrade hook Job that applies CRDs.** This grants the hook's ServiceAccount `create`/`patch`/`update` on `customresourcedefinitions.apiextensions.k8s.io` **cluster-wide** — a CRD decides what the whole cluster admits, which is more authority than the operator holds. Neither rollback nor a failed hook undoes CRD writes already made. Many clusters do not grant CRD write to accounts in a chart's namespace.

3. **(c) A separate CRD-only chart (`assayd-crds`).** Viable for large CRD sets or CRDs shared across releases. assayd has two CRDs, neither shared. A separate chart adds a release to coordinate (the chart and CRD chart versions can diverge) and must not put CRDs back under `crds/`. It solves the same problem as (a) with more moving parts.

**Decision: (a).** The documented step is already in `docs/install.md` §4. It is verified by a test (`hack/upgrade-test.sh`, WS-3e) that upgrades from chart `0.4.1` — which has no EvalSuite CRD and an Agent CRD without `status.eval.passed` — in three variants: (1) without the apply step, asserting `GatesSkipped=True/EvalSuiteCRDAbsent` is reported; (2) with the apply step BEFORE upgrade (the documented path), asserting healthy state; (3) recovery: apply CRDs after upgrade, trigger reconcile after the detector TTL, asserting the transition. A smoke upgrade from `0.5.0` is also run.

**What is not built:**

- An `assayd upgrade crds` CLI command (§3 and §6's row name it, §6 cites design 08, and design 08 is not built).
- An `assayd doctor` check for CRD version skew (§6 names it; design 08 is not built).
- Any hook or separate chart.

Issue #114 tracks this amendment.

### A7 (2026-12-07, #229) — prod profile uses `RollingUpdate` with `maxUnavailable: 100%`

**The gap.** Readiness is gated on leader election: the `reconciling` readyz check waits for `mgr.Elected`. With the prod profile's two replicas and a RollingUpdate strategy (`maxSurge: 0, maxUnavailable: 1`), an upgrade can remove the standby first. The new Pod cannot become Ready while the old leader holds the lease, the unavailable budget is spent, and the rollout stalls with the old operator still reconciling. Which Pod goes first is up to the ReplicaSet controller, so some prod upgrades complete and some silently stall.

**Decision: `strategy: RollingUpdate` with `maxSurge: 0, maxUnavailable: "100%"` for the prod profile.** Kubernetes can scale down all old replicas without waiting for a replacement to be Ready; a replacement can start while an old Pod is terminating and takes the lease once it is released or expires. No rollout can stall with the old leader running.

**Cost:** a short reconciliation pause during an upgrade (typically seconds). Agents keep serving, because the operator is not on the data path.

**Helm `--wait` can return with zero Ready operator Pods.** Helm's `deploymentReady` (Helm v3.19 `pkg/kube/ready.go` lines 290–307) waits for `replicas − MaxUnavailable` pods Ready; `MaxUnavailable` (k8s.io/kubernetes `pkg/controller/deployment/util/deployment_util.go`) computes `2 − 100% → 0`. So Helm's Ready threshold for the operator is zero. Helm still waits for the ReplicaSet and the observed generations to match, and other resources can still block `--wait`; `--atomic` does not roll back merely because no operator Pod became Ready. Use the wait snippet in install.md.

**Why not `Recreate`?** `MaxUnavailable` returns 0 for non-RollingUpdate strategies, so Helm waits for every replica Ready. With leader-gated readiness only one Pod is Ready, so `--wait` times out and `--atomic` rolls back.

**Rejected alternatives:**

- **`strategy: Recreate`.** Breaks Helm `--wait`/`--atomic` as above.
- **`maxUnavailable: 1`.** The original setting; causes the stall.
- **Standby readiness without the lease.** This changes what Ready means: a Ready Pod that is not reconciling. The install docs and wait scripts rely on "Ready = leading and reconciling", and the operator's own liveness/readiness split uses that.
- **A pre-upgrade lease handoff.** Adds machinery (a pre-upgrade hook that patches the lease owner to a non-existent identity, or a sidecar that participates in leader election). The benefit is a shorter pause; the cost is complexity and failure modes.

**Local profile.** Keeps `RollingUpdate` with `maxSurge: 0, maxUnavailable: 1`. Local profile forces `replicas: 1`. The old ReplicaSet is scaled down first, but the replacement can start while the old Pod is still terminating; it takes the lease once the old leader releases it or the lease expires. No rollout can stall on it, because the single replica is the whole Deployment, so the strategy is left as it was.

**Measured.** The chart test `TestOperatorDeploymentStrategyPerProfile` asserts `RollingUpdate` with `maxSurge: 0, maxUnavailable: "100%"` for prod and `maxUnavailable: 1` for local. Mutations: prod `maxUnavailable: 1` → FAIL; `Recreate` → FAIL.

**Live verification.** `hack/upgrade-test.sh` TEST 5 installs the prod profile with two replicas, upgrades to HEAD, and asserts that within a bounded time every operator Pod comes from the new ReplicaSet, exactly one Pod is Ready (the leader), and no Pod from the old ReplicaSet remains.

Issue #229 tracks this amendment.

### A8 (2026-12-07, #176) — AgentgatewayBackend and run-namespace routes reserved to operators

**The gap.** A6.15's "What stays open" named two related gaps, both owed (#176):

1. An `AgentgatewayBackend` can name a static host, an Agent's revision Service included, so a tool route pointing at such a backend reaches the Agent with no `<agent>-auth` in front of it. No reservation of Backends existed.
2. A tool route in a run namespace can reach an Agent's revision Service as a `backendRef` with no cross-namespace `ReferenceGrant`, bypassing the agent's authentication.

**The decision (this amendment).** Close both gaps with admission policies alone:

1. `assayd-gateway-backends` — a new `ValidatingAdmissionPolicy` that reserves `AgentgatewayBackend` CREATE and UPDATE to operators (`admission.extraOperators`) and `admission.backendWriters`. The default `backendWriters.groups` is `["system:masters"]`, mirroring `apiKeyWriters`. The policy is cluster-wide: a backend in any namespace can name a cross-namespace static host. GC finalizer removal is preserved, as the other policies do.

2. `assayd-run-namespace-routes` — a new `ValidatingAdmissionPolicy` that reserves HTTPRoute and GRPCRoute CREATE and UPDATE in run namespaces (selected by `assayd.dev/run-namespace: "true"`) to operators. The existing `assayd-gateway-routes` reads `parentRefs` and `hostnames`; this policy reads the namespace. A tool route writer's routes in a tools namespace are still admitted (by `assayd-gateway-routes`), but not in a run namespace. The operator's own `<agent>-serving` routes are admitted.

**Relation to #79 and design 30.** This amendment ships first. Design 30 (native tool policy, #79), whose approval ADR-0036 Amendment 1 records, relies on this reservation: administrator-authored `AgentgatewayBackend`s in the tools namespace are now reserved to `backendWriters`. The operator's READ-ONLY access to those Backends and its per-Agent routes and policies in the tools namespace are design 30 work, not this amendment. #79 stays in v0.6 by owner exception to ADR-0036; no v0.6 release until both land.

**What is closed:**

- A6.15 line 721: Backends are now reserved; administrators no longer need to rely solely on RBAC.
- A6.15 line 727: Routes in run namespaces are now refused to non-operators.

**What is NOT closed:**

- Design 03's compiler emitting backends or tool routes (not in this slice).
- DELETE: still RBAC's, as for all other reservations (A6.10).
- Existing Backends and routes are not re-validated until their next update.

**Tests.** envtest (`test/envtest/admission_backends_test.go`, `test/envtest/admission_runns_routes_test.go`) against the chart's rendered policies. Readiness is established by prepending a test-only SENTINEL validation as the FIRST validation of the SAME policy under test. The sentinel refuses the user `assayd-envtest-sentinel` with the message `sentinel: <policy name> is live`. The readiness wait requires this EXACT message; any other denial (or none) keeps waiting until the deadline, then fails with "sentinel never observed". Each mutation of a rule is killed at an assertion on that rule's outcome, not at the readiness wait; disabling the sentinel is the one mutation that is killed at readiness, by design. Rows marked † were re-run by the PR's independent review or by the author after it; the rest are the implementer's own runs.

| Policy | Mutation | Killed by | Kind |
|--------|----------|-----------|------|
| `assayd-gateway-backends` | Allow non-writers (`writer=true`) | `TestOnlyOperatorAndBackendWritersCreateBackends`: "intruder created a Backend" † | assertion |
| `assayd-gateway-backends` | Refuse backendWriters (`writer=false`) | `TestOnlyOperatorAndBackendWritersCreateBackends`: "system:masters was refused" | assertion |
| `assayd-gateway-backends` | Drop the touched check | `TestOnlyOperatorAndBackendWritersCreateBackends`: the garbage collector could not finish | assertion |
| `assayd-gateway-backends` | Drop the sentinel | `TestOnlyOperatorAndBackendWritersCreateBackends`: "sentinel never observed" † | readiness |
| `assayd-run-namespace-routes` | Allow non-operators (`operator=true`) | `TestNonOperatorRoutesAreRefusedInRunNamespaces`: "intruder created an HTTPRoute" and "… a GRPCRoute" † | assertion |
| `assayd-run-namespace-routes` | Refuse the operator (`operator=false`) | `TestNonOperatorRoutesAreRefusedInRunNamespaces`: "the operator was refused" | assertion |
| `assayd-run-namespace-routes` | Drop the touched check | `TestNonOperatorRoutesAreRefusedInRunNamespaces`: the garbage collector could not finish | assertion |
| `assayd-run-namespace-routes` | Allow every GRPCRoute UPDATE | `TestRouteUpdateInRunNamespaceIsReserved/GRPCRoute`: "a non-operator updated a GRPCRoute's spec" † | assertion |
| `assayd-run-namespace-routes` | Drop the sentinel | `TestNonOperatorRoutesAreRefusedInRunNamespaces`: "sentinel never observed" † | readiness |
| `assayd-gateway-routes` (control) | Drop `admission.toolRouteWriters` from its render | `TestNonOperatorRoutesAreRefusedInRunNamespaces`: "a toolRouteWriters user was refused from creating an HTTPRoute in a tools namespace" † | assertion |

Chart tests (`test/chart`) verify the new value and policies render correctly.

Issue #176 tracks this amendment.

### A9 (#79 PR1) — managed tool routes and policies reserved to operators

**The gap.** Design 30 (native tool policy) emits `HTTPRoute` and `AgentgatewayPolicy` objects in the Gateway namespace for each Agent's tool policy. These follow a managed naming shape (`<prefix>-<hash>-tools`) and carry the `assayd.dev/agent-uid` label. Without reservation, any identity with RBAC could write objects with these shapes.

**The decision (this amendment).** Close the gap with a new admission policy, `assayd-tool-objects`, scoped to the Gateway namespace (using `kubernetes.io/metadata.name` selector). For non-operators, it refuses CREATE and substantive UPDATE when ANY of these holds, on the old OR the new object:

- (a) an HTTPRoute or GRPCRoute hostname ends in `.tools.<suffix>`, where the suffix is `gateway.hostnameSuffix`;
- (b) an HTTPRoute or AgentgatewayPolicy whose name matches `^[a-z0-9-]{1,46}-[0-9a-f]{10}-tools$` (GRPCRoute is covered by the hostname check only);
- (c) any create, change or removal of the label `assayd.dev/agent-uid` on HTTPRoutes or AgentgatewayPolicies, including key presence vs absence (an empty label value is different from an absent label);
- (d) an AgentgatewayPolicy whose `targetRefs` name an HTTPRoute matching the managed name shape, checking both old and new objects so retargeting away from a managed route is refused;
- (e) an AgentgatewayPolicy whose HTTPRoute `targetSelectors` could select managed routes: any `matchLabels` whose keys are all among the managed-route label keys (`assayd.dev/agent-uid`, `assayd.dev/agent-namespace`, `assayd.dev/agent`), or an empty selector; checking both old and new objects so retargeting away is refused.

The touched check is kept, so the garbage collector's finalizer removal and `/status` writes pass, exactly as A8 does. DELETE stays RBAC's. **Residue:** a non-operator with RBAC can still delete a managed route; PR5 recreates it.

**What is closed:**

- Design 30's "Tool hostname reservation (#79 admission)" and "Managed route and policy identity (#79 admission)".

**What is NOT closed:**

- The operator emitting tool routes and policies (design 30 implementation, not this PR).
- DELETE: still RBAC's, as for all other reservations (A6.10).
- Existing objects are not re-validated until their next update.

**Tests.** envtest (`test/envtest/admission_toolobjects_test.go`) against the chart's rendered policy. Readiness is established by prepending a test-only SENTINEL validation as the FIRST validation of the SAME policy under test. The sentinel refuses the user `assayd-envtest-sentinel` with the message `sentinel: <policy name> is live`. Each mutation of a rule is killed at an assertion on that rule's outcome.

| Policy | Mutation | Killed by | Kind |
|--------|----------|-----------|------|
| `assayd-tool-objects` | Drop managed name check (`isManagedName \|\| wasManagedName`) | `TestToolObjectsManagedNameIsReserved:231`: "intruder created an HTTPRoute with managed name: <nil>" | assertion |
| `assayd-tool-objects` | Drop tools hostname check (`hasToolsHostname \|\| hadToolsHostname`) | `TestToolObjectsToolsHostnameIsReserved:280`: "intruder created an HTTPRoute with tools hostname: <nil>" | assertion |
| `assayd-tool-objects` | Drop uid label check (`uidLabelTouched`) | `TestToolObjectsUidLabelIsReserved:321`: "intruder created an HTTPRoute with agent-uid label: <nil>" | assertion |
| `assayd-tool-objects` | Drop uid label change check (same as above) | `TestToolObjectsUidLabelIsReserved:338`: "intruder changed the agent-uid label: <nil>" | assertion |
| `assayd-tool-objects` | Drop uid label presence check (compare values only) | `TestToolObjectsUidLabelIsReserved:364`: "intruder created an HTTPRoute with empty agent-uid label: <nil>" | assertion |
| `assayd-tool-objects` | Drop targetRefs managed name check (`targetsManagedRoute`) | `TestToolObjectsTargetRefsManagedRouteIsReserved:447`: "intruder created an AgentgatewayPolicy targeting a managed route: <nil>" | assertion |
| `assayd-tool-objects` | Drop targetRefs old-object check (`targetedManagedRoute`) | `TestToolObjectsTargetRefsManagedRouteIsReserved:493`: "intruder retargeted a policy away from a managed route: <nil>" | assertion |
| `assayd-tool-objects` | Drop targetSelectors check (`selectorCouldMatchManaged`) | `TestToolObjectsTargetSelectorsIsReserved:553`: "intruder created an AgentgatewayPolicy with empty selector: <nil>" | assertion |
| `assayd-tool-objects` | Drop managed-keys-only selector check (same as above) | `TestToolObjectsTargetSelectorsIsReserved:584`: "intruder created an AgentgatewayPolicy with managed-keys-only selector: <nil>" | assertion |
| `assayd-tool-objects` | Drop targetSelectors old-object check (`selectorMatchedManaged`) | `TestToolObjectsTargetSelectorsIsReserved:633`: "intruder retargeted a policy away from a managed selector: <nil>" | assertion |
| `assayd-tool-objects` | Drop touched check (`!variables.touched`) | `TestToolObjectsGCFinalizerRemovalAllowed:795`: "the garbage collector could not finish a foreground delete: ...denied request: managed tool routes..." | assertion |
| `assayd-tool-objects` | Drop the sentinel (`prependSentinel` not called) | `TestToolObjectsManagedNameIsReserved` (via `waitForToolObjectsSentinel:111`): "sentinel never observed for policy..." | readiness |

Chart tests (`test/chart/whatruns_test.go`) verify the policy and binding render and are listed.

Issue #79 tracks this work (PR1).

## A10 — v0.6 ingress-only NetworkPolicy (#78)

The owner selected this narrow slice for v0.6. It does not approve the rest of Design 07 or implement A5.4's egress matrix.

- **Opt in:** `gateway.ingressPolicy.enabled: false` by default. Enabling requires `gateway.enabled` and explicit non-empty `gateway.ingressPolicy.gatewayPodLabels` matching the **serving dataplane** Pods in the configured Gateway namespace. The chart derives the operator Pod selector from its own Deployment selector, covering Agent Card reads and direct candidate eval sends from the operator. Each peer combines the namespace-name selector and its Pod selector in the same entry. No port filter: Agent runtime ports are configurable. No egress rules.
- **Materialize:** one `assayd-ingress` policy selecting all Pods in each proven operator-owned run namespace, before workload or route convergence, and reconciled under the namespace lock. Read it live; do not adopt a same-name object without the matching Namespace owner UID. Repair the complete owned spec, without touching other policies. A failed write or foreign name collision stops convergence and is reported, not treated as enforced. Existing traffic is not withdrawn on API errors. No NetworkPolicy watch; managed Agents revisit it on reconcile, including a material failure for an already-bound namespace. That early path does not provision a namespace. Check the live namespace UID and deletion state at the policy write and before proceeding with workloads; these separate API calls do not fence a concurrent namespace replacement.
- **Permissions and disablement:** when enabled, grant only `create`, and `get`/`update` by the fixed policy name. Disabling stops the operator's policy writes and removes those permissions; it does **not** silently open ingress by deleting an existing policy. An administrator may remove the named policies after disabling if direct access is intentional. Namespace deletion removes its namespaced policy. NetworkPolicy is additive: other policies, the CNI, host-network behavior and privileged cluster identities remain the administrator's responsibility. Do not use policy presence as data-plane evidence.
- **Evidence:** chart validates opt-in and renders exact selectors and RBAC; envtest covers creation, drift, name collision and disabled behavior. On k3d, verify direct reachability to the same revision Service before opt-in from each probe namespace, denied direct access after opt-in, continued Gateway traffic, a fresh card fetch, and a candidate eval verdict. On kind's default CNI report enforcement unverified. Keep the ordinary direct-Service tests on the opt-out install.

**Measured:** k3d run `1796890019-54569` on agentgateway 1.8.1 passed `TestTheGatewayIsTheOnlyWayIn` before and after the opt-in upgrade (61.16 s and 70.25 s). The same revision Service returned HTTP `200` to probes from the e2e, Gateway and operator namespaces before opt-in; after opt-in all three probes reported zero TCP connections and curl exit 7, while Gateway traffic and the fresh Agent's card and eval succeeded. The original operator failed the new test at the missing policy assertion. In envtest, suppressing first-create policy convergence failed at the Deployment write; dropping either Pod selector failed exact-spec comparison; removing the ownership check failed the collision condition; skipping repair left drift visible; forcing an identical write was caught by counting update calls, not by comparing resource versions; and ignoring opt-out incorrectly created the policy. Suppressing the material-failure path prevented opt-in creation and left drift unrepaired. Removing a UID refresh allowed policy creation, quota mirroring, or workload convergence past the respective replacement boundary. Moving ingress after quota mirroring left the policy absent when a mirror write failed. Ignoring the ingress retry fell back to the five-minute material retry instead of five seconds; dropping it only when the material retry was zero left a digest error with no scheduled retry. These envtest mutations measure API operations, not CNI enforcement.

## A11 (2026-12-24, #177) — the reservations cover DELETE

**The decision is the owner's, D3** (`docs/roadmap/v0.8.md` §4, recorded on #177 on 2026-12-18): the reservations are extended to `DELETE`. It answers the question A6.10 left owed. Until now, who could delete a reserved object was RBAC's alone, so anyone with `delete` on httproutes, agentgatewaypolicies or configmaps in a run namespace could remove an Agent's serving route, its `<agent>-auth` or its key set. The operator put the first two back on a later pass and said so in status, and the third it only reports (design 03 A86). D3 asks the design to name who keeps the ability, and testing to prove that normal finalization still works. This amendment does both. It moves no rule for `CREATE` or `UPDATE`.

**The rule.** For every reservation below, a `DELETE` is admitted only for an identity that the same policy already admits to write that object. Two exceptions: a `DELETE` in a namespace that is terminating is admitted for anyone, and the garbage collector's `DELETE` of an object that carries an ownerReference is admitted. `deletecollection` is judged item by item, because the API server runs admission for each object it deletes.

**Scope.** D3 names the run-namespace reservations, and B2 names "the routes, and the policy and key reservations". This amendment reads that as every reservation of an object the operator or a writer list owns, so it also covers routes on the assayd Gateway in any namespace, the Gateway namespace's managed tool objects and Backends in any namespace. A reservation that covered `CREATE` and `UPDATE` and left `DELETE` to RBAC would leave the same gap D3 closes, and none of the three has a deleter the rule refuses that it should admit. This reading is the design's, not a decision the owner recorded; a reviewer who reads D3 narrowly should say so on #177.

| Policy | Reserved objects | `DELETE` admitted for |
|--------|------------------|-----------------------|
| `assayd-gateway-routes` | HTTPRoute and GRPCRoute whose `parentRefs` name the assayd Gateway | the operators (A5.9); on a listener other than `http`, also `admission.toolRouteWriters` (A6.15) |
| `assayd-run-namespace-routes` | HTTPRoute and GRPCRoute in run namespaces | the operators (A8) |
| `assayd-gateway-policies` | AgentgatewayPolicy in run namespaces | the operators (design 03 §6) |
| `assayd-api-keys` | ConfigMap labelled `assayd.dev/api-keys` in run namespaces | the operators and `admission.apiKeyWriters` (design 03 §3.4.4) |
| `assayd-tool-objects` | managed tool routes and policies in the Gateway namespace | the operators (A9) |
| `assayd-gateway-backends` | AgentgatewayBackend, in any namespace | the operators and `admission.backendWriters` (A8) |

"The operators" are the operator's ServiceAccount and `admission.extraOperators`, as in A5.9. The policy judges what is deleted by the stored object (`oldObject`), because a `DELETE` carries no new one. So a route detached from the assayd Gateway, a ConfigMap without the label and an unmanaged object in the Gateway namespace are not reserved, and their deletion stays RBAC's.

**Who keeps `DELETE`, named.**

- **The operator.** Its finalizer revokes the serving route before the workload (A6.10), its sweep removes routes it no longer wants, the auth transactions delete a route or policy they wrote (`internal/controller/authtxn.go`), and the tool-policy emitter deletes the managed route and policy it replaced (`internal/controller/toolpolicy.go`). All of these run as the operator's ServiceAccount.
- **The namespace controller, through the terminating-namespace exception.** The operator deletes a run namespace at the end of an Agent's teardown (`internal/controller/runnamespace.go`), and the namespace controller then deletes what is in it. It is admitted because the namespace has a `deletionTimestamp`, which the policy reads from `namespaceObject`. It is not admitted by its username. That name depends on how kube-controller-manager runs: `system:serviceaccount:kube-system:namespace-controller` with `--use-service-account-credentials`, and `system:kube-controller-manager` without it. An identity that can make a namespace terminate can already remove everything in it, so the exception admits nobody new. Admission reads the namespace from the API server's own cache, which may lag the namespace controller's first pass. The namespace controller retries a refused delete.
- **GitOps pruning and delegated cleanup.** The identity that may write a tool route, a key set or a Backend may delete it, so a GitOps controller listed as a writer prunes what it applied. Nothing but the operator may write the operator-only objects, so no GitOps tool has applied one, and none needs to prune one.
- **The garbage collector, for a dependent.** The operator sets no ownerReference on these objects, so it never relies on the garbage collector to delete them. A writer may: adding an ownerReference is a write (design 03 §6), so `apiKeyWriters`, `backendWriters` and `toolRouteWriters` may add one to what they write, and a controller among them commonly does. When the owner goes, the garbage collector deletes the dependent as `system:serviceaccount:kube-system:generic-garbage-collector` with `--use-service-account-credentials`, and as `system:kube-controller-manager` without it. Refusing that would orphan the dependent for good, and hang a foreground delete of its owner. So each policy admits those two usernames for a `DELETE` whose stored object carries an ownerReference (`collected`). **What this delegates:** an ownerReference hands the object's `DELETE` to whoever may delete its owner, so a writer that adds one decides who that is, as it would by granting `delete` itself. Only a writer can add one to a reserved object. **Adoption is refused.** A reference added while the object was not yet reserved would survive the write that makes it reserved, and let whoever owns the owner delete a reservation they could not write. Two reservations have such an entry: a ConfigMap that gains `assayd.dev/api-keys` (`assayd-api-keys`), and a route outside a run namespace that gains a parentRef to the assayd Gateway (`assayd-gateway-routes`). Each refuses, to every identity, an `UPDATE` that enters the reservation while the new object keeps an ownerReference the old one carried (`adoptsOwned`); the writer can drop the reference in the same write, or delete the object and create it reserved. The other four have no such entry: a Backend is reserved from its creation, an object becomes a managed tool object or lands in a run namespace only by the operator's write, and the operator adopts nothing. An identity that can act as kube-controller-manager is a cluster administrator. **Residue:** a reference already on a reserved object when 0.8.0 is installed, by whoever wrote it then, still lets the garbage collector delete the object when that owner goes, as it always could; nothing checks objects retroactively. When the garbage collector finishes a foreground delete, it removes a finalizer with an `UPDATE`, which stays admitted as before.
- **Break-glass.** An administrator who must remove an operator-only object, such as a foreign policy that `ForeignTrafficPolicy` reports, deletes it as the operator (`kubectl --as=system:serviceaccount:<namespace>:<operator>`). That needs `impersonate` RBAC. The other way is to delete the policy's binding. Either way, the audit log names who did it. `system:masters` is not exempt: a ValidatingAdmissionPolicy applies to it too. **The bound this sets:** `cluster-admin` holds `impersonate`, so these reservations do not stop a cluster administrator. They stop an identity whose `delete` right was delegated, through a namespace Role or a narrower ClusterRole, from removing what it was not meant to.

**Not covered, and why.**

- **`assayd-namespace-labels`.** Deleting a run namespace removes everything reserved in it. `namespaces` `delete` is a cluster-scoped grant, and the operator's own teardown and the documented clean-up after `helm uninstall` (`docs/install.md`) both use it. Reserving it would add no protection that the cluster-scoped grant does not already decide. **Residue:** an identity with `delete` on `namespaces` can remove a run namespace and what it serves. That includes a namespaced Role in the run namespace that grants it, which is a delegated grant of the kind D3 is about: such a Role can delete the namespace it is bound in, and `released` then admits every delete in it. Nothing in assayd grants such a Role, and reserving `DELETE` of run namespaces to the operators would close it at the cost of the uninstall clean-up's `kubectl --as`; that is left for a follow-up rather than added here.
- **`assayd-evalsuite-writers`.** It is not a reservation of an object the operator owns, and D3 is about the run-namespace reservations. `DELETE` stays RBAC's.

**What the CEL does on a `DELETE`.** `object` is null. Every variable that a validation reads directly is guarded with `object != null`. A few read `object` unguarded (`addedFinalizer`, `addedOwner`, `hostsClear`) and are safe only because CEL evaluates a variable when it is first used, and on a `DELETE` each is reached only behind `touched`'s `deleting` branch or a short-circuit that is already decided; an edit that reads one of them directly must guard it. Each policy's `touched` is true for a `DELETE` unless the namespace is terminating or the garbage collector removes a dependent. So each existing validation decides a `DELETE` with the writer check it already had. No new validation and no new value are added. The bound that this amendment does not state holds unchanged: an identity that may delete the policy's binding is not stopped by the policy.

**Compatibility.** This newly refuses an operation: a `DELETE` of a reserved object by an identity outside these lists, which RBAC alone used to decide. `docs/compatibility.md` records it, and `docs/install.md` names the writer list that a key-set clean-up needs.

**Supersedes** the sentences "`DELETE` is RBAC's" and "`DELETE` stays RBAC's" in A6.10, A6.14, A6.15, A8 and A9, for the policies in the table. They are kept as written, because an amendment is a record. Design 03 says the same in §6 and A86, and it is frozen (ADR-0036 item 3), so it is not edited. This amendment is what supersedes those sentences there too. A86's detection is unchanged. It still reports a key set that an `admission.apiKeyWriters` identity emptied or deleted. Design 03 §6's "removals are admitted, which is all the garbage collector and the namespace controller do" is superseded the same way: a `DELETE` by either is now admitted by `collected` or `released`, not by the operation.

**Tests.** Measured on 2026-12-24 in envtest (Kubernetes 1.36.2), against the chart's rendered policies, with every RBAC right on the object held by every identity, so each refusal is the policy's (`test/envtest/admission_delete_test.go`, one test per policy):

- For each of the six policies, a `DELETE` by an identity outside its list is refused and leaves the object in place, and a `DELETE` by the operator is admitted. Members of `system:masters` are admitted for key sets and Backends, as `apiKeyWriters` and `backendWriters` default to that group, and refused for an `<agent>-auth` policy.
- For each of the six policies, the garbage collector's `DELETE` of an object with an ownerReference is admitted, its `DELETE` of one without is refused, and a non-writer's `DELETE` of one with is refused. For key sets, `system:kube-controller-manager` is admitted too.
- Adoption: a writer's `UPDATE` that labels an owned ConfigMap as a key set, or attaches an owned route to the assayd Gateway, is refused, and the same `UPDATE` that also drops the reference is admitted.
- `assayd-gateway-routes`: a tool route writer deletes a route on `tools`, and is refused one on `http` or one with no `sectionName`. A route to another Gateway is deleted by anyone with RBAC.
- `assayd-tool-objects`: a managed name, a tools hostname (HTTPRoute and GRPCRoute), the `agent-uid` label, a managed policy name and an unmanaged policy whose `targetRefs` name a managed route are each refused to a non-operator; an unmanaged route, and a policy that targets one, are not.
- An unlabelled ConfigMap, and a route or policy outside a run namespace, are deleted by anyone with RBAC.
- A non-writer's `deletecollection` of key sets is refused, and every key set stays. An administrator's is admitted.
- In each policy's scope, once the namespace has a `deletionTimestamp`, the same non-writer's `DELETE` that was refused before is admitted. In that namespace the same identity is still refused an `UPDATE` of a reserved policy.

The chart test `test/chart/delete_reservation_test.go` pins that every resource rule of the six matches `DELETE`, that `released` reads the namespace's `deletionTimestamp`, that `collected` reads the stored ownerReferences and names the two garbage-collector usernames, and that `assayd-namespace-labels` and `assayd-evalsuite-writers` do not match `DELETE`. The envtest admission tests that existed before pass with their delete sites moved to the operator.

Mutation checks, each applied to both chart templates and restored with `cp`:

| Mutation | Killed by |
|----------|-----------|
| `DELETE` removed from every policy's operations | the chart test, and every refusal row, the `deletecollection` row and each terminating row's first check |
| `touched` without its `deleting` branch | the chart test; the run-namespace, gateway-route and tool-object refusal rows (a CEL error on the null object, not the policy's own denial); the key-set terminating row, which is never released |
| `released` always false | the chart test, and every terminating row |
| `released` without the `deletionTimestamp` test | the chart test, and every live-namespace refusal row |
| the `object != null` guards removed | the rows that must be admitted for key sets, gateway routes and tool objects, and the `agent-uid` row |
| `collected` always false | the chart test, and every garbage-collector row that must be admitted |
| `collected` without the ownerReferences test | the chart test, and every garbage-collector row with no owner |
| `collected` without the username test | the chart test, and every non-writer's row for an owned object |
| `targetedManagedRoute` removed from `isManagedObject` | the tool-objects row for a policy whose `targetRefs` name a managed route |
| the `adoptsOwned` validation removed | the chart test, and both adoption rows |

**Owed to CI.** Docker is not available where this was written, so the k3d and kind lanes run these first in CI:

- `TestDeletingAnAgentRemovesItsReservedObjects` deletes a served API-key Agent and requires its finalizer to complete, which it does only after the operator's deletes of its serving route and `<agent>-auth` are admitted, with the operator's real ServiceAccount against the installed policies.
- `TestDeletingTheLastAgentRemovesItsRunNamespace` first deletes a ConfigMap that owns a key set and requires the real garbage collector to remove the key set, the one check of `collected` against a collector that is not impersonated. It then deletes the last Agent of its own namespace while a key set is still in the run namespace, and requires the run namespace to be gone within three minutes. The finalizer revokes the serving route and `<agent>-auth` itself first, so the key set is what the namespace controller must delete under the terminating-namespace exception, on a real namespace controller whose identity the rule does not name. Both names `collected` admits are measured only by impersonation in envtest; a distribution that runs its garbage collector under a third name would orphan an owned reservation, and this row is what would show it on k3d and kind. Managed clusters are unmeasured.
- `TestTheOperatorRecreatesARouteThatWasDeleted` now requires the harness administrator's delete of the serving route to be refused, by `assayd-gateway-routes` or `assayd-run-namespace-routes`: both cover a route in a run namespace, and the API server reports the first denial in an order it does not fix. It then deletes the route as the operator.
