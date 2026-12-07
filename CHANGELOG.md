# Changelog

All notable changes to assayd are documented in this file.

The format follows [Keep a Changelog](https://keepachangelog.com/en/1.1.0/),
and this project adheres to [Semantic Versioning](https://semver.org/spec/v2.0.0.html).

## [Unreleased]

### Added

- **Tool destination authority and re-attestation** (design 30, #79 PR3). The operator verifies the admission policies that reserve Backend writes (`assayd-gateway-backends`, `assayd-tool-objects`) and manages an attestation token in `ConfigMap/assayd-tool-attestation`. An `AgentgatewayBackend` must carry the label `assayd.dev/tool-backend: <token>` to be approved; the token is `<binding UID>-<epoch>` where the epoch is refreshed after any observed authority loss. Three outcomes: effective (publish), unreadable (hold, leave epoch unchanged, report `ToolAdmissionUnverifiable`), or observed loss (set `lossPending`, remove token, report `ToolAdmissionNotEffective`, block until withdrawal verified). Backend refusals: missing, wrong namespace, non-MCP, selector, backendRef, >1 target, Stateful routing → `ToolBackendNotApproved`; wrong token → `ToolBackendNotReattested`; read error → `ToolBackendUnreadable`. **Install note:** only `admission.backendWriters` identities may write Backends in the Gateway namespace; assayd does not verify this RBAC. See [docs/install.md § Approving a tool Backend](docs/install.md#approving-a-tool-backend). ([#79](https://github.com/Quinyte/assayd/issues/79))
- **Native tool policy (design 30, #79 PR5).** An Agent with `spec.tools[].backendRef`, `allowedTools` and `rateLimitPerMinute` triggers the operator to emit an HTTPRoute and AgentgatewayPolicy in the Gateway namespace, enforcing a tool allowlist and rate limit on MCP calls. The operator injects `ASSAYD_TOOL_HOST` (the tool route's hostname) alongside `ASSAYD_GATEWAY_URL`. The agent sends tool calls to `<ASSAYD_GATEWAY_URL>/mcp` with `Host: <ASSAYD_TOOL_HOST>`. A denied tool is hidden from `tools/list` and refused on `tools/call` with `-32602 unknown resource`. Throttled calls return HTTP 200 with MCP `result.isError: true` and rate-limit text. `ToolPolicyApplied=True` indicates the policy has converged. **Limits:** per-Agent policy, not caller isolation; rate limit counts per downstream IP, per proxy; policy takes effect after publication converges; direct egress bypasses the gateway. See [docs/agent-contract.md § Calling an MCP tool](docs/agent-contract.md#calling-an-mcp-tool) and [docs/install.md § Approving a tool Backend](docs/install.md#approving-a-tool-backend). ([#79](https://github.com/Quinyte/assayd/issues/79))
- **`assayd-tool-objects` reserves managed tool routes and policies** in the Gateway namespace to operators. Covers:
  - hostnames ending in `.tools.<suffix>` (HTTPRoute and GRPCRoute);
  - managed name shapes `<prefix>-<hash>-tools` and the `assayd.dev/agent-uid` label (HTTPRoute and AgentgatewayPolicy);
  - policy `targetRefs` and `targetSelectors` aimed at managed HTTPRoutes, checking both old and new objects so retargeting away is refused.
  DELETE remains RBAC's; recreation comes with #79 PR5's reconciler (no timing guarantee). **Upgrade note:** existing objects are not re-validated until their next update. ([#79](https://github.com/Quinyte/assayd/issues/79))
- **`admission.backendWriters` reserves AgentgatewayBackend writes**, closing the gap where an `AgentgatewayBackend`'s static host could name an Agent's revision Service. Routes in run namespaces are now refused to non-operators. **Upgrade note:** existing Backends and routes are not re-validated until their next update. ([#176](https://github.com/Quinyte/assayd/issues/176))

### Changed

- **Agent names must now be DNS-1035 labels** (lowercase, starts with letter, ends alphanumeric) in addition to the 52-character length cap. A dotted name like `example.agent` would make the derived Service name invalid. The rule is a transition rule (`optionalOldSelf=true`): an Agent stored before the rule can still be finalized and deleted, since `metadata.name` is immutable and only creates are checked. **Requires CRDValidationRatcheting on Kubernetes 1.30–1.32** (default on; GA from 1.33). ([#237](https://github.com/Quinyte/assayd/issues/237))
- **`spec.knowledge`, `spec.llm` and `spec.loop` are now refused at admission.** Nothing enforces these fields — design 01's KnowledgeGraph binding, design 20's model routing, design 03's egress policy, and design 22's re-entry guard do not exist — so an admitted value is a declaration the developer believes in and nothing applies. `spec.runtime.sandbox` keeps its announced downgrade (`SandboxDowngraded`). **Upgrade note:** the rules take effect when the CRD is applied (`kubectl apply -f config/crd/` or manually applying the chart's `crds/` directory); `helm upgrade` does not update `crds/`. The rules are transition rules (`optionalOldSelf=true`): an existing Agent stored with these fields before the CRD update can still receive status writes, spec edits (including to the refused fields themselves), and finalization; adding a refused field to an existing Agent that never had it is refused. **Requires CRDValidationRatcheting:** this feature gate must be enabled on Kubernetes 1.30–1.32 (default on; GA from 1.33). With the gate disabled, the API server rejects the CRD itself. ([#201](https://github.com/Quinyte/assayd/issues/201))

### Fixed

- **Prod-profile operator upgrades no longer stall.** The operator Deployment under the `prod` profile (2 replicas) now uses `RollingUpdate` with `maxUnavailable: 100%`. Kubernetes may scale every old pod down without waiting for a replacement, so the old leader can leave and a new pod can take the lease once it is released or expires; a replacement can start while an old pod is still terminating. Cost: a short reconciliation pause during upgrades; agents keep serving. Note: `helm --wait` does not prove the operator is ready under the prod profile (its Ready threshold for the Deployment, `replicas − maxUnavailable`, is zero, and other resources can still make it time out); use the wait snippet in install.md. ([#229](https://github.com/Quinyte/assayd/issues/229))
- **Mutable revision material is made immutable in place, not deleted and recreated.** Kubernetes allows setting `immutable: true` on update; only the reverse is forbidden. The old code deleted the object and returned an error so the next pass would recreate it, opening a window in which a replacement Pod could not read the copy. ([#237](https://github.com/Quinyte/assayd/issues/237))

<!-- WS-6 owns the v0.6.0 entry. -->

## [0.5.0] - 2026-11-05

The EvalSuite gate: a revision earns its traffic.

### Added

- **EvalSuite CRD** — one to twenty cases per suite, each one message with a `contains` or `equals` expectation and an optional `task_completion` threshold. Admission refuses malformed suites and a second gate on one Agent. ([#103])
- **Eval controller** beside the Agent reconciler sends cases as A2A `SendMessage` to the candidate revision's own Service (not through the gateway, no credential). Each case is claimed in `status.eval` before it is sent. ([#112])
- **Promotion only on a `Passed` verdict** for a gated, unpinned candidate's full digest, with the EvalSuite CRD installed. An Agent with no gate, and a rollback pin the gate admits, promote without one; with the CRD absent, a gated Agent promotes without evaluation under `GatesSkipped=True/EvalSuiteCRDAbsent`. A failing case holds the candidate at zero traffic; a revision+suite pair in `status.eval.failed[]` is never re-run. ([#110])
- **Pin rule (Q5)** — `spec.release.targetRevisionDigest` pins a retained revision past the gate, reported as `GatesBypassed=PinnedRollback`; while the gate is enforced, it refuses a pin to the current candidate or to a revision recorded as failed against the current suite. ([#119])
- **Admission policy for EvalSuite writers** (`assayd-evalsuite-writers`) restricts who may send a namespace's held candidate its cases. ([#125])
- **Gate waiting states** named in `status.eval.blocked` with four reasons, plus `GatesPassed` reasons including `EvalCandidateUnaddressable` and `NoGatesDeclared`. ([#118], [#142], [#138])
- **`ActiveRevisionPassUnrecorded` condition** (reason `NoPassedVerdictRecorded`), set while the gate is enforced, when the active revision has no recorded `Passed` verdict. ([#148])
- **Gateway auth reporting** — a served Agent whose route the Gateway explicitly reports `Accepted=False` or `ResolvedRefs=False` at the route's current generation reads `Ready=False`, phase `Degraded`, reason `ServingRouteNotAccepted`. Missing or stale Gateway status raises nothing. Traffic is not withdrawn. ([#52])
- **Policy-half reporting** says which of the Gateway's answers fired, hedging where agentgateway 1.5.0's `PartiallyValid` cannot be attributed. ([#55])
- **Empty key source detection** — a served API-key Agent whose key source holds no key reads `Ready=False`, reason `ApiKeySourceEmpty`. Only `data` entries count; agentgateway 1.5.0 does not read `binaryData`. ([#71], [#73])
- Every Agent announces `ImageSignatureUnverified`: the operator does not verify image signatures. ([#76])

### Changed

- A candidate the current spec no longer produces is held, pinned or not. After a missing env source or a lasting run-namespace fault, the Agent re-checks every 5 minutes instead of waiting for its next event. ([#163], [#149])
- EvalSuite, eval-record and pin read-failure messages name the error's class, not its raw text, so a varying transport error no longer rewrites status every pass. ([#160])
- A revision Service the operator owns is converged or replaced; a foreign one is refused. ([#54])

### Fixed

- Responder and mcpserver fixtures' unit tests now run in `make test` and CI. ([#150])

## [0.4.1] - 2026-09-16

A fix for a defect in v0.4.0: an Agent could be recorded as API-key enforced on evidence its policy never produced.

### Fixed

- **No Lock credits a 401 on a route the Gateway has not reported.** A Lock's `ProbingAfter` stage is gated on `Accepted=True` AND `ResolvedRefs=True` at the route's current generation; `ProbingBefore` is not gated. A pass that finds otherwise sends no probe and ends; the deadline message names the generation the Gateway last reported for. ([#48])
- A Lock that re-creates a missing policy re-points its route at `status.activeRevision` when that revision has a recorded card. ([#48])
- Attribution is narrowed to the route's single `backendRef`; a route carrying any other number is unattributable. ([#48])
- `spec.card.path` is a bounded path: values with query strings, fragments or escapes are refused at admission. ([#46])

## [0.4.0] - 2026-09-15

MCP tool routes have an owner; the operator's outbound requests stay where they were sent.

### Added

- **`admission.toolRouteWriters`** names the users and groups who may publish MCP tool routes. The serving listener stays the operator's; tool route hostnames may not intersect Agent serving hosts. ([#39])
- Docs carry the user path end to end: install, API keys, CRD upgrade, agent contract, and the MCP walkthrough. ([#37], [#42])

### Changed

- A non-lowercase `gateway.hostnameSuffix` is refused by the chart at render and by the operator at startup. ([#39])

### Fixed

- The card fetch goes to the revision's Service; the auth probe goes to the configured Gateway serving URL. Both refuse redirects. An agent can no longer steer either request at another host. ([#38])

## [0.3.0] - 2026-09-14

The gateway authenticates API-key Agents the operator publishes through the Create transaction (design 03's first slice).

### Added

- **The operator writes and verifies the auth policy of an API-key Agent it publishes by `Create` or locks by `Lock`** (`<agent>-auth`): one `AgentgatewayPolicy` with API-key authentication, plus a CEL rule admitting the namespace group. `auth: none` is published at once with no probe. A route published before the compiler is refused as `Adopt` and gets no policy. ([#27]–[#31])
- **Create transaction** — a new API-key Agent's route is published only after an anonymous request through the Gateway gets an attributable `401`. ([#30])
- **Lock transaction** — a served `auth: none` Agent edited to `apikey` is locked in place and trusted only after an anonymous request through its route gets an attributable `401`. A refused `Adopt` is locked the same way only when its recorded `refusedMode` is not already `apikey`: the owner edits `auth` to `none`, waits for `refusedMode` to read `none`, then edits it to `apikey`. ([#31])
- Deleted route is re-created from recorded state. A deleted policy is re-written without withdrawing the route; the route stays published while the policy is recovered, and nothing bounds when enforcement returns (the write can fail, and a written policy must still converge at the Gateway). ([#31])
- Gateway-level auth policies are detected and hold new API-key Agents; a policy that could widen an already-served API-key Agent sets `GovernanceSkipped=True` and `PolicyApplyIncomplete=True`, both reason `GatewayAuthPolicy`. ([#35])
- `ForeignTrafficPolicy` reports a policy on the route that the operator did not emit. ([#31])
- Admission reserves `AgentgatewayPolicy` authorship and API-key `ConfigMap`s in run namespaces to the operator and listed administrators. ([#29])
- Envtest reruns three times nightly to verify isolation. ([#33])

### Changed

- With `gateway.enabled: true`, an Agent with no `expose` block now gets API-key authentication. `auth: none` opts out and publishes unauthenticated. ([#27])
- `gateway.servingUrl` is required when `gateway.enabled` is true. ([#27])
- `expose.a2a.auth` is required; `spec.budget` is refused at admission. ([#27])
- Existing routes can remain unauthenticated under a refused Adopt (routes published before the compiler, or whose status was lost). ([#31])

## [0.2.1] - 2026-09-11

A fully attested re-release; use this instead of v0.2.0.

### Added

- An e2e fixture completes a task by calling an MCP tool through the gateway. The operator injects `ASSAYD_GATEWAY_URL` only when `gateway.url` is set. ([#12])

### Fixed

- The release workflow no longer fails when a GitHub Release already exists for the tag. ([#16])
- The e2e harness no longer fails intermittently on "registry already exists". ([#14])

### Changed

- `docs/supply-chain.md` describes what is actually published. ([#13])

## [0.2.0] - 2026-09-11

The first release under the assayd name.

### Added

- **The operator emits each Agent's serving `HTTPRoute`** when `gateway.enabled: true`. One route per Agent, in `assayd-run-<namespace>`, pointing at the serving revision's Service. Drift-corrected and collision-checked; the finalizer revokes it. ([#6])
- **A Service per revision**, so a Pod can finally be reached. ([commit 30bfae1])
- **The operator fetches the card** the container serves and validates it. ([commit b8124b6])
- An e2e fixture completes a real A2A task through the gateway (A2A 1.0 `SendMessage` on the HTTP+JSON binding). ([commit 2eb2577], [#10])
- Gateway path measured on k3d against agentgateway 1.5.0: a disallowed principal gets `403` while a permitted one gets `200`, under a hand-authored API-key and CEL policy. ([#6])
- MCP tool call goes through the gateway with a hand-authored tool allowlist filtering `tools/list`. ([commit dabf9f3])
- CODEOWNERS and a PR template that asks for evidence.
- SECURITY.md names Quinyte as the CRA entity.

### Changed

- The API group is `assayd.dev`; the module is `github.com/Quinyte/assayd`.
- `plume-operator` and `charts/plume` packages are deleted; everything ships as `assayd-operator` and `charts/assayd`.

## [0.1.1] - 2026-08-25

Fixes for the first release and CI stabilization.

### Fixed

- Install paths the self-hosted detour left behind. Registry paths are lowercased; an OCI repo name cannot be "Quinyte".
- The e2e runner's kubeconfig assumption.
- Cross-compile the multi-arch image instead of emulating it.

### Changed

- CI reverted to GitHub-hosted runners.
- CLAUDE.md rewritten: it said the opposite of what is true.

## [0.1.0] - 2026-08-23

Initial release under the `plume.dev/v1alpha1` API group. The e2e ran `registry.k8s.io/pause`: it verified that a workload starts (`TestWorkloadActuallyRuns`), not A2A or gateway behaviour.

### Added

- **Agent CRD** (`agents.plume.dev/v1alpha1`) with revision hashing and rollout.
- **Helm chart** with the operator, RBAC, and admission policies.
- **Operator** reconciles Agents to Deployments.
- Release images are cosign-signed (keyless) and carry an SPDX SBOM.
- CI runs on k3d and kind; pinned supply chain.
- Docs: architecture, designs, ADRs, diagrams.

[Unreleased]: https://github.com/Quinyte/assayd/compare/v0.5.0...HEAD
[0.5.0]: https://github.com/Quinyte/assayd/compare/v0.4.1...v0.5.0
[0.4.1]: https://github.com/Quinyte/assayd/compare/v0.4.0...v0.4.1
[0.4.0]: https://github.com/Quinyte/assayd/compare/v0.3.0...v0.4.0
[0.3.0]: https://github.com/Quinyte/assayd/compare/v0.2.1...v0.3.0
[0.2.1]: https://github.com/Quinyte/assayd/compare/v0.2.0...v0.2.1
[0.2.0]: https://github.com/Quinyte/assayd/compare/v0.1.1...v0.2.0
[0.1.1]: https://github.com/Quinyte/assayd/compare/v0.1.0...v0.1.1
[0.1.0]: https://github.com/Quinyte/assayd/releases/tag/v0.1.0

[#6]: https://github.com/Quinyte/assayd/pull/6
[#10]: https://github.com/Quinyte/assayd/pull/10
[#12]: https://github.com/Quinyte/assayd/pull/12
[#13]: https://github.com/Quinyte/assayd/pull/13
[#14]: https://github.com/Quinyte/assayd/pull/14
[#16]: https://github.com/Quinyte/assayd/pull/16
[#27]: https://github.com/Quinyte/assayd/pull/27
[#28]: https://github.com/Quinyte/assayd/pull/28
[#29]: https://github.com/Quinyte/assayd/pull/29
[#30]: https://github.com/Quinyte/assayd/pull/30
[#31]: https://github.com/Quinyte/assayd/pull/31
[#33]: https://github.com/Quinyte/assayd/pull/33
[#35]: https://github.com/Quinyte/assayd/pull/35
[#37]: https://github.com/Quinyte/assayd/pull/37
[#38]: https://github.com/Quinyte/assayd/pull/38
[#39]: https://github.com/Quinyte/assayd/pull/39
[#42]: https://github.com/Quinyte/assayd/pull/42
[#46]: https://github.com/Quinyte/assayd/pull/46
[#48]: https://github.com/Quinyte/assayd/pull/48
[#52]: https://github.com/Quinyte/assayd/pull/52
[#54]: https://github.com/Quinyte/assayd/pull/54
[#55]: https://github.com/Quinyte/assayd/pull/55
[#71]: https://github.com/Quinyte/assayd/pull/71
[#73]: https://github.com/Quinyte/assayd/pull/73
[#76]: https://github.com/Quinyte/assayd/pull/76
[#103]: https://github.com/Quinyte/assayd/pull/103
[#110]: https://github.com/Quinyte/assayd/pull/110
[#112]: https://github.com/Quinyte/assayd/pull/112
[#118]: https://github.com/Quinyte/assayd/pull/118
[#119]: https://github.com/Quinyte/assayd/pull/119
[#125]: https://github.com/Quinyte/assayd/pull/125
[#138]: https://github.com/Quinyte/assayd/pull/138
[#142]: https://github.com/Quinyte/assayd/pull/142
[#148]: https://github.com/Quinyte/assayd/pull/148
[#149]: https://github.com/Quinyte/assayd/pull/149
[#150]: https://github.com/Quinyte/assayd/pull/150
[#160]: https://github.com/Quinyte/assayd/pull/160
[#163]: https://github.com/Quinyte/assayd/pull/163
[commit 30bfae1]: https://github.com/Quinyte/assayd/commit/30bfae1
[commit b8124b6]: https://github.com/Quinyte/assayd/commit/b8124b6
[commit 2eb2577]: https://github.com/Quinyte/assayd/commit/2eb2577
[commit dabf9f3]: https://github.com/Quinyte/assayd/commit/dabf9f3
[#201]: https://github.com/Quinyte/assayd/issues/201
