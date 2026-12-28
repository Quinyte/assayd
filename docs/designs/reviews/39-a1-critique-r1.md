# Design 39 amendment A1 critique, round 1 of 2 (2026-12-28)

An independent reviewer read the first text of A1 cold, with the code, and ran probes on the real API server against a copy of the throwaway version. **Verdict: REVISE** (0 BLOCKER, 5 MAJOR, 7 MINOR). It found no way for `none` to be recorded for a revision with tools. The author ran the probes for the five MAJOR findings again, with the same results.

| # | Severity | Finding | Answer |
|---|---|---|---|
| 1 | MAJOR | The list of uncovered Agents missed a revision from before the upgrade that a later pin brings back (run). Three other sentences were false because of it. | The list is now a rule: what this operator has seen in the spec without a pin. E14 |
| 2 | MAJOR | The way out does not work for a revision that has already failed, unless its suite or spec changes too (run). The author's own run had changed the suite, and the note did not say so. | The page and the note say it |
| 3 | MAJOR | **With §2 alone, and more so with A1, a host of the active revision can carry the next candidate's list**: the A2A route's write is refused at a promotion, and the spec is edited again (run). It lasts until one pass after the write works. | Decision 2, E16. Tried in both cases: no host carried the new list |
| 4 | MAJOR | One failed API read makes "every host counts as used" send the case without its tool (run). | A defect of the throwaway version. §2 wants the route read before each claim, and a failed read is not a read. The author saw the same for a first revision, with §2 alone. The build of #375 already plans to send nothing on a failed read, so A1 adds no rule. The note records it |
| 5 | MAJOR | A1-Q2 said that the operator tells the user about every uncovered case. After a lost status it says nothing (run). | Corrected |
| 6 | MINOR | "On every pass" is not true: a pass that stops early writes nothing (run). | "In a pass that gets that far" |
| 7 | MINOR | E15 had a falsifier that nothing catches, and none for clean-up or for `ToolPolicyApplied`. | E15 rewritten |
| 8 | MINOR | The digest comparison was oversold. | Shortened |
| 9 | MINOR | Reading the serving Deployment was not named as an alternative. | Added, then cut in round 2 for length. It names no tool host when the gateway was off either, and the operator does not go by a Deployment for what a revision is |
| 10 | MINOR | §2's third paragraph and §8's first point would be left false. | Named |
| 11 | MINOR | Too long for the track. | Cut, but decision 2 took the room: it is still over a page |
| 12 | MINOR | The fourth case was run only with no `backendRef`. | The page names only that one |
