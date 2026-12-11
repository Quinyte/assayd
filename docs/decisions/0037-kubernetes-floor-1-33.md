# ADR-0037: the Kubernetes floor is 1.33, and a CI lane measures it

- **Status**: accepted · 2026-12-11 · decided by the project owner on 2026-12-11, choosing among three options put to them while working on [#134](https://github.com/Quinyte/assayd/issues/134). Supersedes the 1.30 floor stated in `charts/assayd/Chart.yaml` since chart 0.4.x and in design 16 §1.1's Q6 (c). Design 16 is frozen (ADR-0036 item 3), so its text is not edited; this ADR is the record.

## Context

The chart declared `kubeVersion: ">=1.30.0-0"`. Nothing measured that floor: CI ran Kubernetes 1.35 on k3d and kind (#134). Trying to measure it found two facts.

1. **The tested gateway stack does not install on 1.30.** Gateway API v1.6.0's standard CRDs, which the e2e and the quickstart install and which `test/envtest` loads from the pinned module, include a `TLSRoute` validation rule that calls the CEL function `isIP()`. The 1.30 API server refuses the CRD: `undeclared reference to 'isIP'`. Measured with envtest's kube-apiserver v1.30.0. The same CRDs install on v1.31.0 and v1.32.0. That is CRD installation only; agentgateway and the rest of the stack were not run there. assayd's own CRDs do not use `isIP`.
2. **The v0.6.0 transition rules depend on validation ratcheting.** The Agent CRD's rules for `spec.knowledge`, `spec.llm`, `spec.loop` and the DNS-1035 name use `optionalOldSelf`. `CRDValidationRatcheting` is beta, on by default, in 1.30–1.32, and GA from 1.33. On 1.30–1.32 the release notes had to carry a feature-gate caveat.

Also, kind v0.31.0, the kind release CI pins, publishes no 1.30 node image.

## Options put to the owner

- **(a)** Raise the floor to 1.31, the oldest API server measured to admit the Gateway API v1.6.0 CRDs. The ratcheting caveat stays for 1.31–1.32.
- **(b)** Raise the floor to 1.33, where ratcheting is GA. The feature-gate caveat disappears.
- **(c)** Keep 1.30 for an install without the gateway and state 1.31 for the gateway path. Two floors, two lanes.

## Decision

**(b).** The chart declares `kubeVersion: ">=1.33.0-0"`. CI measures the floor on every code change with two jobs:

- `envtest (Kubernetes 1.33)` runs the whole envtest suite against kube-apiserver 1.33.x. It checks the version of the binary it runs, and fails unless the `assayd-evalsuite-writers` admission row (T61) and the CRD ratcheting rows report `PASS`.
- `e2e (k3d, Kubernetes 1.33)` runs the whole e2e suite, gateway stack included, on k3s v1.33 pinned by digest. It fails unless the cluster reports 1.33 and T62 and the native tool-policy row report `PASS`.

`make chart-conform` also validates the rendered chart against the 1.33 schemas.

## Consequences

- **A breaking change for clusters on 1.30–1.32.** Helm refuses to install or upgrade the chart there. The changelog and the next release notes say so. No assayd API changes.
- The `CRDValidationRatcheting` caveat leaves the install and upgrade docs.
- Design 16 §1.1's Q6 (c) says "(c)'s minimum Kubernetes version is the chart's floor, 1.30". That sentence is superseded here and not edited, because design 16 is frozen. Q6 (c)'s admission policy still needs ValidatingAdmissionPolicy, which is GA from 1.30, so the decision itself holds at 1.33.
- Design 02 A76's ratcheting paragraph names 1.30 as the oldest cluster the chart admits. Design 02 is not frozen, but that paragraph is a dated measurement record; it is read with this ADR.
- The floor moves only by a new ADR, with a CI lane at the new floor in the same change.
- Kubernetes upstream support windows were not measured for this decision, and this ADR claims nothing about them.
