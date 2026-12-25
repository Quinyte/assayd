# Design 32 critique, round 2 of 2 (2026-12-24)

A second independent reviewer checked round 1's answers in the text and the source, then attacked the revision. **Verdict: REVISE** (1 BLOCKER, 5 MAJOR, 6 MINOR). It found that the method holds, and that every fix is a clause, a stated limit or a corrected row. This was the last round ADR-0036 allows, so **the edits below have had no independent review.**

| # | Severity | Finding | Answer in the revision |
|---|---|---|---|
| B1 | BLOCKER | An `Override` authorization policy on the route itself, newer than ours, also removes the rule. The text named only the Gateway and its listener. Confirmed in the 1.8.1 source. | §4 names the route too. C10 adds the case. |
| M1 | MAJOR | If the token check that wins trusts the cluster's own issuer with another audience or none, issuer and subject both match, and a token sent to another service opens the route. | Measured on the proxy: admitted without an audience clause, 403 with it. §3 adds the clause. C9 adds the case. |
| M2 | MAJOR | Promotion can leave the old, unchecked policy published while the operator is stopped or cannot confirm admission or the other policies. Opting in with no keys was not covered. | §4 states the limit, and withdraws the unchecked route when there are no keys. |
| M3 | MAJOR | Writing keys in place conflicts with the recorded checksum of the whole policy. | Cut. §4: a rotation withdraws and republishes the route, and interrupts tools briefly. C7 records how long. |
| M4 | MAJOR | C8's policy could not trigger the withdrawal it was there to catch. | C8 uses an `Override` policy and removes it before opting in. |
| M5 | MAJOR | No row tested the issuer condition or the report. | C9 tests issuer, audience and report, each with a falsifier. |
| m1–m6 | MINOR | Outage times in Q3; going back to v0.8.0; one route and not the MCP server; two §4 claims with no row; the ServiceAccount's name; three statements in the note. | Corrected or stated in §6, §7, C12, §3 and the note. The checksum and version are in the note's text and not in its log. |
