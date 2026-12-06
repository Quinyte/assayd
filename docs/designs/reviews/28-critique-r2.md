# Design 28 critique round 2

**Verdict:** REVISE. Second and final round under ADR-0036, so the scope is cut.

## Findings

1. **BLOCKER:** the condition cap is still unenforced. Nothing distinguishes new messages from existing ones, and nothing measures composed `Condition.Message` output; removing a condition exception cannot fail the proposed CEL-only test.
2. **BLOCKER:** the six-row table is not an exception inventory. The frozen held `ApiKeySourceEmpty` message on the no-policy branch (320 characters, pinned by `authkeysource_test.go`) is missing, and so is `routeRefusedMessage` (438 characters before the diagnosis). The 636-character clause-5 sample comes from `decideGate`, not `missingPolicyRouteNote`.
3. **MAJOR:** "before the carry comparison" does not say what is formatted. Appending to an already-carried message before the suffix check hides the note and re-triggers the append (status churn). There is no repeated-reconcile test pinning one link, one note and no status write.
4. **MAJOR:** the admission test budgets the source text, not what users see. A 200-character literal can emit 389 characters after three 63-character namespace substitutions. The admission file, the fragment mapping and the check on emitted links are unspecified.
5. **MAJOR:** the appendix reproduces its claims only in part. The EvalSuite expression is 405 characters of source, 328 of literal output and 517 after expansion. The runtime rows omit their inputs, so they are samples.
6. **MINOR:** still about 75 lines and 640 words.

## The critic's proposed scope cut

Ship CRD `XValidation` messages only. Cap the decoded messages in both generated CRD sets, excluding one verified, release-pinned link to an existing rule heading. Keep the current fact assertions, and require a mutation that lengthens a real rule message to fail. Record the deferred surfaces under #202.

## What the design adopted

That scope, with one further cut that the design made, not the critic: **no link at all**. The critic recommended checking for existing tagged field anchors; the design drops links rather than build or verify that mapping in v0.6.
