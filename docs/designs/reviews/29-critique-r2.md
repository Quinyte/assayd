# Design 29 critique round 2

**Verdict:** REVISE. Second and final round under ADR-0036, so the scope is cut.

## Findings

1. **BLOCKER:** option A names a route the stock chart will not admit. The `http` listener selects assayd run namespaces, and admission reserves its routes for the operator and `admission.extraOperators`. Use the `tools` listener instead, with an authorized route writer, a non-serving hostname and a route scoped to the agent's JSON-RPC path. The cross-namespace Service reference needs a `ReferenceGrant` from the kagent namespace.
2. **MAJOR:** "attributed" and "mutation-checked" name outcomes, not checks. The draft already required a completed JSON-RPC result; what was missing was concrete attribution. With the upstream identity held fixed and valid, removing only group authorization must let the wrong-group key succeed while anonymous still gets 401. Then removing API-key authentication must let the anonymous gateway caller succeed.
3. **MAJOR:** A replaces the gating promise rather than delivering it. The owner decision must cover roadmap §1 as well as §2.7 and WS-5. B must keep the agentgateway guide in scope. C adds controller work and still provides no gate.

## The critic's proposed scope cut, adopted

Keep A and B only. A is one manually configured, route-scoped JSON-RPC example plus the real-cluster row, with no `spec.external` work, no card-discovery promise, no revision gate, and no protection for direct controller access.
