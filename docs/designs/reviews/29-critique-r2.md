# Design 29 critique — round 2

**Verdict:** REVISE (scope cut required — ADR-0036 two-round limit reached)

## Findings

1. **MAJOR:** Option (C) proposes building spec.external policy-layer routing, sized as "larger than WS-5 assumed." This contradicts ADR-0036's lightweight design track: if it still fails after two rounds, cut scope rather than add mechanism. Drop (C).

2. **MAJOR:** Option (A)'s test row asserts HTTP status codes but not a completed JSON-RPC result. The mutation checks do not isolate what each policy layer contributes.

3. **MAJOR:** The design does not specify which listener the route attaches to. The chart's `http` listener is reserved for the operator (admission.yaml:161–169); tool routes use the `tools` listener. A kagent route must use `tools` with a ReferenceGrant.

4. **MAJOR:** The design promises "authentication at the gateway" without stating that kagent's own authentication is upstream. The example must hold a valid upstream identity fixed.

5. **MINOR:** "Direct access to kagent's controller is outside the policy" is stated but not emphasized. This is a governance gap, not a residual.

6. **MINOR:** The roadmap update is implicit. The owner decision must explicitly state what §1, §2.7 and WS-5 say if (A) is taken.

## Scope cut

Per ADR-0036: keep only (A) and (B). Option (A) becomes a manually configured, route-scoped JSON-RPC example on the `tools` listener — no spec.external work, no card-discovery promise, no revision gate, no protection for direct controller access. The test row asserts a completed SendMessage task, not just HTTP 200.
