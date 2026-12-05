# Changelog

All notable changes to assayd are documented in this file.

The format follows [Keep a Changelog](https://keepachangelog.com/en/1.1.0/),
and this project adheres to [Semantic Versioning](https://semver.org/spec/v2.0.0.html).

## [Unreleased]

<!-- WS-6 owns the v0.6.0 entry. -->

## [0.5.0] - 2026-11-05

The EvalSuite gate: a revision earns its traffic.

### Added

- **EvalSuite CRD** — one to twenty cases per suite, each one message with a `contains` or `equals` expectation and an optional `task_completion` threshold. Admission refuses malformed suites and a second gate on one Agent. ([#103])
- **Eval controller** beside the Agent reconciler sends cases as A2A `SendMessage` to the candidate revision's own Service (not through the gateway, no credential). Each case is claimed in `status.eval` before it is sent. ([#112])
- **Promotion only on a `Passed` verdict** for the candidate's full digest. A failing case holds the candidate at zero traffic; a revision+suite pair in `status.eval.failed[]` is never re-run. ([#110])
- **Pin rule (Q5)** — `spec.release.targetRevisionDigest` pins a retained revision past the gate, reported as `GatesBypassed=PinnedRollback`. ([#119])
- **Admission policy for EvalSuite writers** (`assayd-evalsuite-writers`) restricts who may send a namespace's held candidate its cases. ([#125])
- **Gate waiting states** named in `status.eval.blocked` with four reasons, plus `GatesPassed` reasons including `ActiveRevisionPassUnrecorded`, `EvalCandidateUnaddressable`, and `NoGatesDeclared`. ([#118], [#123], [#133], [#138])
- **Gateway auth reporting** — a served Agent whose route the Gateway stops accepting reads `Ready=False`, phase `Degraded`, reason `ServingRouteNotAccepted`. Traffic is not withdrawn. ([#52])
- **Policy-half reporting** says which of the Gateway's answers fired, hedging where agentgateway 1.5.0's `PartiallyValid` cannot be attributed. ([#55])
- **Empty key source detection** — a served API-key Agent whose key source holds no key reads `Ready=False`, reason `ApiKeySourceEmpty`. Only `data` entries count; agentgateway 1.5.0 does not read `binaryData`. ([#71], [#73])
- Every Agent announces `ImageSignatureUnverified`: the operator does not verify image signatures. ([#76])

### Changed

- A candidate the current spec no longer produces is held, pinned or not. After a missing env source or a lasting run-namespace fault, the Agent re-checks every 5 minutes instead of waiting for its next event. ([#144], [#149])
- Read-failure messages name the error's class, not its raw text, so a varying transport error no longer rewrites status every pass. ([#160])
- A revision Service the operator owns is converged or replaced; a foreign one is refused. ([#54])

### Fixed

- Responder and mcpserver fixtures' unit tests now run in `make test` and CI. ([#150])

## [0.4.1] - 2026-09-16

A fix for a defect in v0.4.0: an Agent could be recorded as API-key enforced on evidence its policy never produced.

### Fixed

- **No Lock credits a 401 on a route the Gateway has not reported.** A pass that finds otherwise sends no probe and ends; the deadline message names the generation the Gateway last reported for. ([#48])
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

- The card fetch and the auth probe go only to the revision's Service and refuse redirects. An agent can no longer steer either request at another host. ([#38])

## [0.3.0] - 2026-09-14

The gateway authenticates every Agent the operator publishes (design 03's first slice).

### Added

- **The operator writes and verifies each Agent's auth policy** (`<agent>-auth`): one `AgentgatewayPolicy` with API-key authentication, plus a CEL rule admitting the namespace group. ([#27]–[#31])
- **Create transaction** — a new Agent's route is published only after an anonymous request through it gets `401`. ([#30])
- **Lock transaction** — a served `auth: none` Agent edited to `apikey` is locked in place and trusted only after its answer goes `200` → `401`. Also applies when an adopted Agent's owner edits it to `apikey`. ([#31])
- Deleted route or policy is re-created from recorded state; the route is never published without a verified policy. ([#31])
- Gateway-level auth policies are detected and hold new Agents; a policy that could widen an already-served Agent turns it ungoverned and pages. ([#35])
- `ForeignTrafficPolicy` reports a policy on the route that the operator did not emit. ([#31])
- Admission reserves `AgentgatewayPolicy` authorship and API-key `ConfigMap`s in run namespaces to the operator and listed administrators. ([#29])
- Envtest reruns three times nightly to verify isolation. ([#33])

### Changed

- With `gateway.enabled: true`, an Agent with no `expose` block now gets API-key authentication. `auth: none` opts out. ([#27])
- `gateway.servingUrl` is required when `gateway.enabled` is true. ([#27])
- `expose.a2a.auth` is required; `spec.budget` is refused at admission. ([#27])

## [0.2.1] - 2026-09-11

A fully attested re-release; use this instead of v0.2.0.

### Added

- An agent completes a task by calling an MCP tool through the gateway. The operator injects `ASSAYD_GATEWAY_URL` from the chart's `gateway.url` value. ([#12])

### Fixed

- The release workflow no longer fails when a GitHub Release already exists for the tag. ([#16])
- The e2e harness no longer fails intermittently on "registry already exists". ([#14])

### Changed

- `docs/supply-chain.md` describes what is actually published. ([#13])

## [0.2.0] - 2026-09-11

The first release under the assayd name.

### Added

- **The operator emits each Agent's serving `HTTPRoute`** when `gateway.enabled: true`. One route per Agent, in `assayd-run-<namespace>`, pointing at the serving revision's Service. Drift-corrected and collision-checked; the finalizer revokes it. ([#6])
- An agent completes a real A2A task through the gateway. The e2e fixture implements A2A 1.0 `SendMessage` on the HTTP+JSON binding. ([#10])
- Gateway path measured on k3d against agentgateway 1.5.0: a disallowed principal gets `403` while a permitted one gets `200`, under a hand-authored API-key and CEL policy. ([#6], [#10])
- MCP tool call goes through the gateway with a tool allowlist filtering `tools/list`. ([#10])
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

Initial release. An agent answers a request; nothing is enforced at the gateway.

### Added

- **Agent CRD** (`agents.assayd.dev/v1alpha1`) with revision hashing and rollout.
- **Helm chart** with the operator, RBAC, and admission policies.
- **Operator** reconciles Agents: Deployment, Service, revision Services, card fetch.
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
[#123]: https://github.com/Quinyte/assayd/pull/123
[#125]: https://github.com/Quinyte/assayd/pull/125
[#133]: https://github.com/Quinyte/assayd/pull/133
[#138]: https://github.com/Quinyte/assayd/pull/138
[#144]: https://github.com/Quinyte/assayd/pull/144
[#149]: https://github.com/Quinyte/assayd/pull/149
[#150]: https://github.com/Quinyte/assayd/pull/150
[#160]: https://github.com/Quinyte/assayd/pull/160
