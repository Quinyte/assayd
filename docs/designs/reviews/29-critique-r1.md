# Design 29 critique round 1

**Verdict:** REVISE. Four BLOCKERs and two MAJORs.

## Findings

1. **BLOCKER:** policy-only does not meet WS-5's "gating a kagent-managed A2A agent". The eval controller skips Agents without `spec.runtime` (`internal/controller/evalcontroller.go`). Evaluating kagent's live endpoint and then flipping a route does not bind the verdict to the revision served, because kagent selects its own latest successful revision. The owner must choose between a governance-only guide using existing gateway configuration (recommended) and deferring WS-5.
2. **BLOCKER:** the proposed client contract is wrong. kagent v1.0.1 serves cards and JSON-RPC under its controller's authentication, and its card advertises JSON-RPC and gRPC, not the HTTP+JSON binding assayd evaluates. An assayd API key is not kagent authorization. The design must pin the release, specify the upstream identity, protocol and card URL, and limit the policy claim to traffic through the configured route.
3. **BLOCKER:** routing. `HTTPRoute.backendRefs` cannot name an HTTPS URL, and assayd renders a revision Service reference (`internal/controller/httproute.go`). Gateway acceptance alone does not prove auth enforcement. `spec.external` routing is new policy-layer behaviour, not a small reuse: it needs an authorized backend, a protected run-namespace lifecycle (ADR-0031 decision 3), a bounded card-fetch destination and policy verification before publication.
4. **BLOCKER:** pointing `spec.runtime.image` at a kagent BYO digest does not make it gateable. The BYO contract requires private A2A gRPC and kagent TaskStore integration, so an image serving both contracts would be a port, not a kagent-managed deployment. Drop it as a WS-5 mechanism.
5. **MAJOR:** the test plan. Envtest has no gateway data plane, and a mock cannot prove kagent interop. JSON-RPC can return an error inside an HTTP 200. Use a real pinned kagent Agent; assert a completed task and result; attribute the 401 and 403 to the configured policy, with mutation checks. If `spec.external` ships, it must report `GatesSkipped=True/ExternalAgentNotGated` or reject declared gates.
6. **MAJOR:** not one page (about 1,040 words). Card fetch and OAuth are not first-order owner decisions.
