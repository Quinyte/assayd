# Design 34 critique, round 2 of 2 (2026-12-25)

A second independent reviewer read the revised draft, the note and the round 1 record against the source, and ran no tests. **Verdict: REVISE** (0 BLOCKER, 5 MAJOR, 8 MINOR). It found the decision sound: compare, report, and leave the route and the object alone. Every MAJOR was in text that round 1's answers had added.

This is the last round ADR-0036 item 2 allows. The answers below cut or tighten that text and add no mechanism. **No reviewer has read them.**

| # | Severity | Finding | Answer in the final text |
|---|---|---|---|
| M1 | MAJOR | Of three ways out when this build does not render the recorded digest, only one works in every state. Putting the object back fails after a restore under a new UID, and running the old operator does not repair an object without its label. | Cut to the one that works: delete the Agent, then the object, then create the Agent again. |
| M2 | MAJOR | "A failing pass must not clear it" had no end, so the report could stand over an absent object. | §2 lists what clears it. E5 tests the absent object. |
| M3 | MAJOR | A kept message could carry the previous build's advice to delete, across the very upgrade that makes deleting unsafe. | §2: the way out is worked out again on every pass. E6 tests it. |
| M4 | MAJOR | On a failing pass `ForeignTrafficPolicy` is not raised, so leaving the object to that report would bring back the false all-clear. | §2: only when that pass raises it. E6 includes the state. |
| M5 | MAJOR | An unresolved env source returns before today's carry-over runs, and E6 could pass without finding it. | E6 names that exit. |
| m1–m3 | MINOR | The 5-minute figure was stated as a bound; writes need the same identity as deletes; the rank was stated against one reason only. | §2 corrected. |
| m4–m6 | MINOR | No row for putting the object back or for recreating the Agent; E8 and E6 lacked a falsifier. | E5, E6 and E8 changed. |
| m7 | MINOR | Q1 left out two costs. | Both added. |
| m8 | MINOR | The README row cited this file before it existed. | Added in the same commit. |

The first way out (a digest this build renders), the claim that nothing is written back otherwise, and the claim that no status field is needed were checked in the source and stand. The last holds only while this reason leads `GovernanceSkipped`, which is what the rank gives.
