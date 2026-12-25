# Design 35 critique, round 2 of 2 (2026-12-25)

A second independent reviewer read the revised page cold, formed findings against the code, and only then read round 1. **Verdict: REVISE** (0 BLOCKER, 3 MAJOR, 4 MINOR). **This was the last round ADR-0036 item 2 allows, so the design did not pass.** The model, one host per binding, was not faulted. The edits below have had no independent review.

| # | Severity | Finding | Answer in the revision |
|---|---|---|---|
| M1 | MAJOR | A prefix is free text over a 40-bit hash, so an Agent of the same name in another namespace could search for one that takes this Agent's object name (about 6 hours on 4 CPUs, estimated from a measured hash rate). While that object exists, the victim gets `ToolNameCollision`. It could hit a one-binding Agent. | §3 "Gateway objects": a prefixed name carries 26 hex digits and still fits the reserved pattern. The name comparison round 1 added, and its row, are cut. T13 now tests the admission claim. |
| M2 | MAJOR | Nothing said, and no row tested, that a published binding is withdrawn when a newly serving revision lacks it and the spec still has it, as after a rollback pin. With today's withdrawal taken out of the code, the route forwarded on (run, envtest). | §4 "What is published" says it. T2 pins back and has the falsifier. |
| M3 | MAJOR | A pass that stops at the first failing binding met every row, and would leave another binding's old, wider allowlist forwarding after a promotion. | §4 "Independence" says a failure does not end the pass. T12 promotes a narrower allowlist while the other binding fails. |
| m4 | MINOR | "Adding a binding" and "Condition" gave two reasons for one state, when the serving revision recorded no tools. | §4 "Adding a binding". |
| m5 | MINOR | The path alternative was also rejected for sharing one token audience, which is not inherent. | §2: the sentence is cut. The measured fall-through is reason enough. |
| m6 | MINOR | "Changing a prefix" was wrong when another binding takes the old prefix in the same edit. | §4. |
| m7 | MINOR | T4 could be met with only the binding without a prefix opted in, the easy case. | T4 names the prefixed one. |

Round 1's eleven answers were checked and are in the page. Two were found incomplete: m7's (M1 here) and M4's T12 (M3 here). m8's introduced m4 here.

Checked by the reviewer and holding, run: reordering two bindings of one name changes today's digest, and of two names does not; today's rollback pin withdraws a lone binding. Read, not run: the host and label claims; a sibling binding's policy is not taken for a foreign one; a promotion republishes every route; the way back to v0.8.0; the list of readers of the one record; the measurement note's tables match its log.
