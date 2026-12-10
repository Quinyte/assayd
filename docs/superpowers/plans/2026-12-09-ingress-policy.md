# Operator-managed ingress NetworkPolicy implementation plan

**Goal:** Deliver #78 without changing the default tier or introducing egress policy.

**Architecture:** Reconcile a single namespace-owned ingress policy under the existing run-namespace lock. Helm passes the operator selector and an explicit Gateway dataplane selector, and grants only the verbs used. Separately measure enforcement on k3d.

**Spec:** `docs/designs/07-umbrella-chart-ci.md` A10; `docs/roadmap/v0.6.md` WS-2c.

## Controller and chart

- [ ] Write red chart and envtest cases for false-by-default rendering, invalid or empty selectors, exact namespace-and-Pod peers, create/drift, collision refusal, and no write when disabled. Exercise a failed API write and verify convergence stops with a visible condition.
- [ ] Wire Helm and operator startup validation. Add a live NetworkPolicy read/update helper under the proven run-namespace lock, sharing the existing error/status path. Restrict optional RBAC by verb and fixed resource name where Kubernetes permits it.
- [ ] Run the targeted chart and envtest cases and regenerate any reference changes. Document control-plane vs CNI guarantees and disablement.

## k3d evidence

- [ ] Keep ordinary e2e on the default opt-out install. Enable the chart flag only for the ingress scenario on k3d, using the running proxy's stable Pod labels. Invoke `TestTheGatewayIsTheOnlyWayIn` on that install and ensure the flag cannot silently skip it.
- [ ] Replace hand-authored policy with read-only verification of the operator-owned object. Assert Gateway traffic and fresh card registration, plus both an ordinary source and a wrong Pod in an allowed namespace being refused. Preserve live reachability controls rather than treating an HTTP error as a blocked connection. Kind must report the axis unverified.
- [ ] Verify focused mutations including both allowed peers, no policy, and namespace-only peer widening. Run local gates, independent review, and both CI e2e lanes before merge.
