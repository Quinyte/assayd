# Design 31: opt-in egress NetworkPolicy for managed run namespaces

- **Status**: **not approved — failed two critique rounds, and the scope was cut** (ADR-0036 item 2; [`reviews/31-critique-r1.md`](reviews/31-critique-r1.md), [`reviews/31-critique-r2.md`](reviews/31-critique-r2.md)). On 2026-12-11 the owner cut #289 to documentation and deferred the code to [#296](https://github.com/Quinyte/assayd/issues/296). **Nothing in this design is built.** It is kept as the starting point for #296, which must first answer round 2's findings. The human's approvals, by design and part, are listed in `docs/designs/README.md`.
- **Phase**: P1 · **Size**: S · **Issue**: [#289](https://github.com/Quinyte/assayd/issues/289) (egress half of #81) · **Date**: 2026-12-11
- **Charter**: slow plane. The operator reconciles one native `NetworkPolicy` (a Resource primitive) per run namespace. No pods, primitives or stateful dependencies are added.

## 1. Problem

Native tool policy (design 30) applies only to calls an agent sends through the gateway. Nothing stops an agent Pod from calling an MCP server, or anything else, directly. The opt-in ingress policy (design 07 A10, #78) has no egress rules. The release notes, `docs/agent-contract.md` and design 30 Q1 all state this limit.

## 2. Decision (the owner's model (c), 2026-12-11)

An **opt-in** `NetworkPolicy/assayd-egress` in each proven operator-owned run namespace. Its `podSelector` is empty, its `policyTypes` is exactly `[Egress]`, and it allows egress only to:

1. **The Gateway's dataplane Pods.** The peer is a `namespaceSelector` on `kubernetes.io/metadata.name=<gateway.namespace>` plus a `podSelector` on the Gateway Pod labels. There is no port filter, as in A10's ingress peer.
2. **Cluster DNS.** The peer is a `namespaceSelector` on the configured namespace plus a `podSelector` on the configured labels, on ports 53/UDP and 53/TCP.
3. **An administrator-declared CIDR allowlist.** One rule with an `ipBlock` peer per entry and no port filter. The rule is **omitted** when the list is empty, because an empty `to` would allow every destination.

This is A5.4's egress matrix without NATS, which has no producer today (design 02 A65); a deployment that needs NATS lists its CIDR.

**Supported topology.** The operator and the Gateway run outside managed run namespaces. The operator's card reads and evals, and its auth probe, originate in the operator, so the agent sends only replies to them, and replies need no rule. `gateway.url` must be the in-cluster Service of the Gateway's `tools` listener. An external load balancer address is not a Gateway Pod and is refused unless listed as a CIDR. Any direct provider or A2A dependency also needs a CIDR.

## 3. Interfaces

**Values.** All of these are per install. Nothing is per Agent, because an Agent author must not be able to widen egress (§6 Q1).

```yaml
gateway:
  egressPolicy:
    enabled: false
    dns:
      namespace: kube-system
      podLabels: {}          # empty means the default {k8s-app: kube-dns}; a non-empty map replaces it whole
    allowedCIDRs: []
```

The `{}` default exists because Helm merges maps. If the chart set `k8s-app` as a default value, an override using a different key would keep `k8s-app` alongside it, select zero Pods and break DNS silently.

**Gateway Pod labels** are `gateway.ingressPolicy.gatewayPodLabels`, reused (§6 Q2). The chart validates them, and emits `--gateway-pod-labels`, when **either** policy is enabled. They must match the dataplane Pods behind both the serving listener and the tools listener.

**Render-time validation** fails the render unless:
- `gateway.enabled` is set;
- the Gateway Pod labels are non-empty;
- the DNS namespace is non-empty;
- every CIDR parses as IPv4 or IPv6, with a prefix length that is not 0.

Refusing `/0` guards against an accidental input. It is not a bound on how broad the union of the entries may be.

**Operator flags** mirror the values and are re-validated at start: `--egress-policy-enabled`, `--egress-dns-namespace`, `--egress-dns-pod-labels`, `--egress-allowed-cidrs`. **RBAC** adds `get` and `update` on `networkpolicies` with `resourceNames: [assayd-egress]`, and `create` when either policy is on. There is no `delete`. **Status** uses `RunNamespaceUnavailable` with two new reasons, `EgressPolicyCollision` and `EgressPolicyUnverifiable`.

## 4. Behaviour

- The operator ensures the policy beside `assayd-ingress`, under the run-namespace lock and before workload convergence. It reads the policy live, and verifies the Namespace UID before and after a create. It never adopts a policy that lacks the Namespace owner UID. It repairs the exact owned spec.
- **The two policies are attempted independently.** A collision or API failure on one is reported and does not skip the other. The run namespace is still reported unavailable if either fails, as today.
- **Disabling retains the policy**, as A10 does for ingress. Removing a policy behind the administrator's back would silently reopen egress. The operator stops writing the policy and loses permission to. Because a retained egress policy can still block agents, **both the Helm upgrade output (NOTES) and an operator startup log line say**: "egress policy management is off; previously written `assayd-egress` policies may still restrict egress". Both give the removal command. Nothing reports a retained policy as observed.

## 5. Proposed evidence (not built; for #296)

**A k3d e2e egress phase** runs in `hack/e2e.sh` after the ingress phase, on a disposable cluster. Probes that check egress run **in the responder's run namespace**. Ordinary caller probes stay outside it. Every connection is fresh and uses `probeSettled`'s delay. The phase records the k3s version. Its rows:

| # | Assertion | Falsifier (a mutation run on a disposable cluster that removes the **whole rule**, not just its peer) |
|---|---|---|
| E1 | A direct TCP connection to the **same ready MCP Pod IP** is refused | Without `assayd-egress`, the same connection succeeds |
| E2 | The published responder completes a tool call through the Gateway Service URL, and answers an ordinary A2A request | With the Gateway rule removed, a fresh MCP call fails while A2A ingress and DNS still work |
| E3 | The probe resolves the Gateway Service name through its configured resolver (stock CoreDNS) | With the DNS rule removed, resolution fails |
| E4 | With that Pod IP listed as a `/32` (or `/128`) CIDR, the E1 connection succeeds | With the entry removed, it is refused again |

The phase also re-runs A10's fresh card and eval checks, and publishes a new API-key route, with egress on. On kind the axis is reported **unverified**, not passed. E4 relies on kube-router matching a literal Pod IP in an `ipBlock`, which k3s does. Service-CIDR or ClusterIP matching is not promised; the docs say to list Pod or external CIDRs.

**envtest:** creation, an exact spec (`[Egress]` only, no CIDR rule when the list is empty), the owner reference, drift repair, a collision, disabling (no write, policy retained), the API-failure reason, and an ingress collision not blocking egress. Each row has a falsifier. **chart:** the validation refusals, including `/0`, a bad CIDR, and DNS labels not merged with their defaults; the exact render; RBAC; the NOTES warning.

## 6. Open questions for the owner, each with a recommendation

- **Q1:** a per-install CIDR allowlist, not per Agent. A per-Agent list would let an author widen egress.
- **Q2:** reuse `gatewayPodLabels`, so one key defines which Pods are the Gateway.
- **Q3:** refuse `/0` as an accidental-input guard only.

## 7. What it does NOT do (to be stated in the install, status and agent-contract text)

- It narrows the bypass and does not close it. It is opt-in and needs an enforcing CNI. NetworkPolicy is additive, and `allowedCIDRs` is a hole the administrator chooses.
- It does no FQDN filtering and no per-caller isolation (design 30 Q1). It does not authenticate the tool call, the other half of #81.
- It makes no guarantee about connections already established when the policy lands, host-network Pods, traffic to the Pod's own node, or NodeLocal DNSCache. With NodeLocal DNSCache, E3 is unverified.
- It covers only managed run namespaces. A policy's presence is not evidence that it is enforced; only the k3d phase measures that.
