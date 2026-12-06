# Design 28 critique round 2

**Verdict:** REVISE (scope cut required per ADR-0036)

## Findings

1. **BLOCKER** — exception table still untestable; deleting an entry does not fail on its message because no test reads the table
2. **BLOCKER** — enforcement test still not specified precisely; "static messages only" leaves composed condition output unchecked
3. **MAJOR** — link format assumes per-rule anchors that don't exist in generated reference
4. **MAJOR** — appendix measurements incorrect; EvalSuite expression is 405 chars source, 328 literal, 517 expanded
5. **MINOR** — runtime rows labelled "estimated" but presented as exact

## Recommended scope cut

v0.6 caps ONLY CRD XValidation messages (decoded, both generated sets, 200 chars, no link since no per-rule headings). Runtime condition messages and chart admission messages deferred to post-v0.6 work on #202.
