# Design 36 critique, round 1 of 2 (2026-12-25)

An independent reviewer read the page cold and checked it against the code and the 1.8.1 proxy in a copy of the repository. **Verdict: REVISE** (0 BLOCKER, 7 MAJOR, 9 MINOR), for both slices. The model, one host per revision, stands. Section and row numbers below are those of the text round 2 read; slice 2 was cut after it. The revision answers mostly by cutting: the presence request and the withdrawal on failure are gone.

| # | Severity | Finding | Answer in the revision |
|---|---|---|---|
| M1 | MAJOR | Slice 1's message could be worked out only on the pass that promotes. `GatesPassed` is rewritten on every pass, and nothing in status says what tools the run had. | §2: one fixed sentence, from the spec alone. S1 reads it again after another pass and a restart. |
| M2 | MAJOR | The message was wrong for an opted-in binding, an incomplete one and a disabled gateway, misleading when the binding had not changed, and silent about the first revision that fails. | §2 lists when it appears and the four reasons that carry it. |
| M3 | MAJOR | The presence `GET` cannot tell a published route from a withdrawn one when the caller check is on: both answer 401 (run). | The `GET` and its owner question are cut. The case was measured here too (P6), and §4 gives it as the reason. |
| M4 | MAJOR | The send predicate had no writer, no record both controllers could read, and no place among the gate's reasons. | §2: the Agent reconciler records convergence, both read that field, and the reason comes after the failed ones. |
| M5 | MAJOR | A failed candidate lost its route, so an edit to the suite, the documented way on, would wait for tools for ever. | §2: a failed candidate keeps its route. T5. |
| M6 | MAJOR | `ToolPolicyApplied` could read `True` while a retired revision's route was still forwarding. | §2: it also needs no retired record. T7 holds a withdrawal back. |
| M7 | MAJOR | Each promotion takes the tools from tasks still running on the old revision. The page said today does the same, and it does not. | §3 says so, Q2 counts it as a cost, and T4 asserts it. No drain is added. |
| m1 | MINOR | "At most two routes" did not follow from the text. | The bound is gone. A candidate waits for every retired record. |
| m2 | MINOR | Holds that last were not listed. | The field needs a complete binding. §3 lists the rest. |
| m3 | MINOR | Rows that could not fail, or passed for another reason. No row for the attestation check, a rollback, or a restart. | T2, T3 and T5 to T7 rewritten. The lag is a measurement and not a row. T9 covers attestation. |
| m4 | MINOR | The reason given for a longer hash in the object name did not hold. | §2: a readable name, and the collision check as today. |
| m5 | MINOR | Removing the field was not enough before a downgrade. | §3: also wait for the promotion and for an empty list. |
| m6 | MINOR | The old-CRD text claimed a message that does not exist and a case that cannot arise. | One sentence. |
| m7 | MINOR | The page left out that D2 puts it after design 35, and that approval needs ADR amendments. | The header says both. |
| m8 | MINOR | Small overclaims: "cannot pass" below a threshold of 1, "never changes", "the longest form". | Corrected in §1, §2 and the note. |
| m9 | MINOR | Long for a one-page design. | Mechanism was cut. The text is not shorter, because the failure cases above had to be stated. |

Checked by the reviewer and holding. Run: on the bare proxy a wildcard route answers for a candidate's host, and the chart's admission policy refuses such routes on assayd's Gateway. Read, not run: §1's table agrees with the code; the opt-in can be left out of the digest when absent, as `callerAuth` is; admission already covers the new hosts and names; two routes of one Agent are not in conflict; only the last paragraph of §2 and T8 depend on design 35. No Go test was run in this round.
