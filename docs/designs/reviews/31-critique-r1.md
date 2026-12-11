# Design 31 critique, round 1 of 2 (2026-12-11)

An independent reviewer on a different model family (GPT) reviewed the first draft. **Verdict: REVISE** (2 BLOCKER, 4 MAJOR, 2 MINOR). Its guidance: keep model (c), and tighten the supported topology, the disablement warning and the differential tests, rather than adding runtime probes or components. The revision answers every finding as follows.

| # | Severity | Finding | Answer in the revision |
|---|---|---|---|
| 1 | BLOCKER | E1 dialled the MCP Service by name and E4 a Pod IP. A DNS failure could pass for E1's denial, and the two rows did not show a transition on the same path. Kube-router matches a literal Pod IP in an `ipBlock`. That is not a portable promise about Pod or Service CIDRs. | §5: every row uses fresh connections to the same ready MCP Pod IP, from a probe in the responder's run namespace. The ClusterIP limit is stated. |
| 2 | BLOCKER | "Drop the peer" is not a valid falsifier. An empty `to` matches every destination, and the operator can repair a live edit before the probe runs. For E2, the same responder should still answer A2A while MCP fails. The reviewer read k3s's kube-router as seeing the post-DNAT proxy Pod IP on egress, which is unmeasured here. | §5: falsifiers remove the whole rule, in a mutation run on a disposable cluster. E2 requires that A2A and DNS still work when MCP fails. The k3s version is recorded. |
| 3 | MAJOR | The matrix holds only if the operator and the Gateway run outside the selected namespaces. `gateway.url` can point at an external load balancer. Caller probes must stay outside the run namespace. Reuse A10's card and eval checks, and publish a new API-key route. | §2 "Supported topology". §5 adds the A10 checks and the route publish. |
| 4 | MAJOR | Helm merges maps, so a DNS label override with a different key keeps `k8s-app` and selects nothing. NodeLocal DNSCache is host-networked. | §3: `podLabels: {}` means the default, and an override replaces it whole. §7 marks NodeLocal DNSCache unverified. |
| 5 | MAJOR | A retained egress policy can block agents after management is turned off. | §4: a NOTES warning and an operator startup log line, with the removal command. A retained policy is not reported as observed. |
| 6 | MAJOR | Unspecified defaults: `policyTypes` must be exactly `[Egress]`, and the CIDR rule must be omitted when the list is empty. Copying A10's early return lets an ingress collision block egress. | §2 and §4: exact `policyTypes`, the CIDR rule omitted when empty, the two policies attempted independently. Envtest rows for each. |
| 7 | MINOR | `--gateway-pod-labels` is validated and emitted only for ingress. Name both listeners. `/0` is a guard against mistakes, not a bound. List more limits. | §3 and §7. |
| 8 | MINOR | Missing a `docs/designs/README.md` row and a charter line. | Both added. |

Verification the reviewer reported: a read-only cluster check confirmed the k3s CoreDNS selector (`k8s-app: kube-dns` in `kube-system`) and the Gateway Service's ClusterIP. Kind's kubeadm CoreDNS manifest uses the same label. No egress enforcement run was made.
