# Design 34 critique, round 1 of 2 (2026-12-25)

An independent reviewer, working from the text and the source without the author's notes, reviewed the first draft and its measurement note. It read code and ran no tests. **Verdict: REVISE** (1 BLOCKER, 5 MAJOR, 9 MINOR). It found the comparison, the report-only choice and the claims about today's behaviour to be right. The blocker and M2's claim about rollouts were then measured, and M1 was checked in the source.

| # | Severity | Finding | Answer in the revision |
|---|---|---|---|
| B1 | BLOCKER | "Delete the object, and the operator writes its own" is unsafe when this build does not render the recorded digest. Nothing is written back, so the advice would leave the route with no policy. | Measured, and true. §2 gives two recoveries, and the message must say which applies. E5 pins it. |
| M1 | MAJOR | A pass that fails inside the auth step was not covered. Following `ForeignTrafficPolicy` there would clear the report, and a lasting error would bring back the false all-clear. | §2: a failing pass never clears it. E6 covers a lost race and a lasting write error. |
| M2 | MAJOR | "The eval gate is unchanged" hid that clause 5 does not run for these Agents and that new revisions are still promoted. | §3 and Q1 say that rollouts continue. Measured. |
| M3 | MAJOR | A new CRD default would report re-asserted Agents too, and envtest guards only the 1.4.1 CRD. | §3 says so. E8 checks an untouched Agent on the supported release. |
| M4 | MAJOR | E6 asked for an order against `AuthPolicyMissing` that no state can show. | Removed. E2 tests the order that can happen. |
| M5 | MAJOR | E4 would pass over the blocker. | E4 is limited to a digest this build renders. E5 covers the other case. |
| m1 | MINOR | `Ready` and `Degraded` keep another reason when one already holds them. | §2 says so. |
| m2 | MINOR | The reason given for the ranking was wrong for a changed object that is still there. | §2 gives the right one, and says which reason leads. |
| m3–m5 | MINOR | The delay after a delete, `extraOperators`, and the attributed `401` were missing or loose. | §2 states each. |
| m6–m7 | MINOR | E7's falsifier could pass on a 15-second requeue, and E1's could not break two of its assertions. | Both rows changed. |
| m8 | MINOR | The note said every object matched the record before the change. Row 7 did not. | Corrected, with what row 7 does and does not show. |
| m9 | MINOR | Longer than one page. | Two alternatives and the detail about timing were cut. The answers to B1 and M1 added text, so it is still longer than design 33. |

The reviewer also noted that the shipped `ForeignTrafficPolicy` message gives the same unsafe advice in the same upgrade case. That is outside this design and is reported to the owner separately.
