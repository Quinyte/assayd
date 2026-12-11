# Design 31 critique, round 2 of 2 (2026-12-11)

An independent reviewer on a different model family (GPT) reviewed the revision. **Verdict: REVISE** (0 BLOCKER, 3 MAJOR, 3 MINOR). The design failed its second round, so **the scope is cut** as ADR-0036 item 2 and roadmap v0.7 item 7 require. The owner chose this on 2026-12-11 over a narrow exception: #289 ships documentation, and the code is deferred.

**Round 1.**
- **Closed:** #1 (the DNS-confounded destination), #4 (the merge with the built-in selector, and NodeLocal DNSCache), #5 (the disablement warning), #6 (the exact policy shape), #7 and #8.
- **Partly closed:**
  - #2: the probe still has to be run from the responder's own Pod network namespace, and each whole-rule mutation has to be rendered by the operator so that reconciliation cannot undo it.
  - #3: the topology claim is still stronger than anything the operator enforces.

**Round-2 findings, unanswered because the scope is cut.** These are what a future design must answer:

| # | Severity | Finding |
|---|---|---|
| 1 | MAJOR | §2's "supported topology" is a prerequisite that only the administrator verifies; nothing enforces it as a boundary. `gateway.url` may be empty. Whether an external address is matched as the Gateway Pod depends on where the CNI evaluates traffic relative to address translation. |
| 2 | MAJOR | A sibling probe Pod can be denied while the responder itself still reaches the MCP fixture, for example through another additive policy. The direct differential must run from the responder's own Pod against the same ready MCP Pod. |
| 3 | MAJOR | Kubernetes RBAC cannot restrict `create` by `resourceNames`. So while ingress is enabled, an operator that has opted out of egress still holds `create` and could write `assayd-egress`. Promise only that the reconciler makes no egress writes, and pin the case where one policy is on and the other off. |
| 4 | MINOR | Attempting the two policies independently needs one coordinator at both `ensureRunNamespace` call sites and on the existing-bound material-failure path. It must be tested in both directions. |
| 5 | MINOR | `dns.podLabels: {}` does not clear an earlier user override, because Helm merges values files. The default has to apply only when the merged map is empty. |
| 6 | MINOR | At about 1,260 words the design is longer than one page. Inherit from A10 by reference instead. |

Verification the reviewer reported: `make docs` and `make chart` pass. Two `helm template` renders with layered values files showed that a second map merges keys and that a later `{}` does not clear them. No cluster enforcement run was made.
