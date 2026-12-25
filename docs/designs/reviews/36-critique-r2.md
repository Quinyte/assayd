# Design 36 critique, round 2 of 2 (2026-12-25)

A second independent reviewer read the revised page cold, then round 1's record. They built a throwaway version of slice 1, ran three probes on the real API server for the rollout slice 2 would sit on, and ran the proxy lab again. **Verdicts: slice 1 PASS** (0 BLOCKER, 0 MAJOR, 9 MINOR). **Slice 2 REVISE** (0 BLOCKER, 3 MAJOR, 6 MINOR).

This was the last round ADR-0036 item 2 allows, so **slice 2 is cut**. The page now holds slice 1 as its §2, and §4 lists what a later attempt must answer. No reviewer has read the page since that edit.

**Slice 2, cut.**

| # | Severity | Finding | Where it went |
|---|---|---|---|
| M1 | MAJOR | "The serving revision" is two things during a promotion: `status.activeRevision` and the revision the live A2A route names. Keeping routes by the first cuts off a revision that still takes traffic; by the second, one just promoted (run on today's code). | §4 |
| M2 | MAJOR | "No further case is claimed" was not true. The operator strips the route first and writes status last, and some errors write none. The status read `True` with the route stripped (run on today's code). | §4 |
| M3 | MAJOR | A candidate that opts out is evaluated, with no tools. If its suite needs one it is stuck, and the downgrade steps wait for it. | §4 |
| m10–m15 | MINOR | The new reason's exact place among the gate's rows; the shared route after opting in; a prepared route with no record; slice 1's sentence beside a pin to an opted-in revision; a row with no falsifier; the paragraph on design 35. | Gone with the slice. The first three are for a later attempt. |

**Slice 1, answered in the page.**

| # | Finding | Answer |
|---|---|---|
| m1 | The second sentence had no row, and nothing tested its absence. | S2, S3. |
| m2 | "Or the opt-in" cannot be tested when this slice ships alone. | Gone with slice 2. |
| m3 | `EvalPassed` is set in two places. | §2 and S1 name both. |
| m4 | `Ready` reuses the gate's message and would say it twice (run). | §2: `GatesPassed` only. S3. |
| m5 | A failed first revision was not told the way out. | In the second sentence. |
| m6 | `docs/reference/conditions.md` was not listed, and one line of `docs/agent-contract.md` is wrong for a first revision. | §2 "Docs". |
| m7 | The table left out `ToolPolicyApplied=False` during a first run. | §1. |
| m8 | "A wrong allowlist passes" should be "can pass". | §1. |
| m9 | The sentence does not come from the spec alone. | §2 names all three sources. |

Round 1's answers on slice 1 hold. Of those on slice 2, the reviewer found that m5's does not, and that M4, M6, m2, m3 and m8 hold only in part.

Checked and holding: both sentences were true in every state tried or read, including a promotion whose route has not moved yet; publishing without a gate and then adding it works, from the code; every row of P1 to P6 gave the same answer again. Not run: the full test suite, e2e, `EvalPairAlreadyFailed`, or any build of slice 2.
