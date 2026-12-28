# Design 39 critique, round 2 of 2 (2026-12-28)

A second independent reviewer read the page cold, with the code, and only then read round 1. It ran its own tests on a copy of the throwaway version, on a real API server with no gateway. **Verdict: REVISE** (0 BLOCKER, 5 MAJOR, 11 MINOR). It found no state in which the rule gives the serving revision a wrong list. In two states the page said that a candidate was held, and cases were sent without its tools.

This was the last round that ADR-0036 item 2 allows, so nothing was added to the design to answer it. One claim was cut to what holds (M1), two checks that the page already promised were made to do what it said (M2, M5), and the rest is said plainly. **No reviewer has read the answers.** The runs behind M2 and M5 were repeated and are in the research note, under T.

| # | Severity | Finding | Answer |
|---|---|---|---|
| M1 | MAJOR | An Agent that already serves without tools is not covered: its first tool is evaluated silently without it (run). | **Scope cut.** §2 and §8 say so, S6 records it, and `GatesPassed` keeps today's sentence there (E10). Q4 asks the owner whether the build should cover it, with a review of its own |
| M2 | MAJOR | A candidate whose own tool intent could not be recorded was evaluated without tools, and failed for good (run). | §2: the candidate's hosts come from its spec, so it waits. E4. Run again: no case was sent |
| M3 | MAJOR | The `hostPrefix` steps cut the old host at once and break a rollback, and the page did not say so (run). | §2 gives the steps with both, and the token variable. E11 |
| M4 | MAJOR | The new `GatesPassed` sentence was not true in every state. | §2: a limit that holds for older passes too, and today's sentence where the rule gives nothing. E10 |
| M5 | MAJOR | A route pointed at another Backend passed the live check, and a changed or unapproved Backend was not disclosed (run). | §2: the route is compared with what the operator would write. Run again: no case was sent. §3 says that the Backend is not read |
| m1 | MINOR | A refused write to the A2A route at a promotion takes the candidate's host away for some passes (run). | §3, E6 |
| m2 | MINOR | The hold could not name the cause, and the ways out were missing (run). | §2 points to `ToolPolicyApplied`; §4 gives the ways out |
| m3, m4 | MINOR | `ToolPolicyApplied` changes meaning, and designs 30 and 35 are amended without saying so. | Header and §2 |
| m5–m7 | MINOR | A removed binding still cuts the serving revision's host; removing the gate touches later revisions too; a second state with `oauth` does not recover (run). | §3, §4, §8 |
| m8, m9 | MINOR | S1 claimed more than its log, and three evidence rows would have misjudged. | §5: S1, E1 to E3 |
| m10 | MINOR | The new exposure was understated. | §4 |
| m11 | MINOR | Unclear sentences, and an object that is not the operator's at the A2A route's name switches the rule off (run). | §2 to §4, §8 |

The reviewer checked and found right: S2, S3 and S4 against the log; two candidates in turn; a pin beside a failed candidate; a lost status; that a downgrade needs nothing; that no document promises tools being withdrawn as a security cut-off; and leaving out the host per revision. It did not check a real gateway or tool call, `callerAuth` under the rule, an Agent deleted and made again, or the full test suite.
