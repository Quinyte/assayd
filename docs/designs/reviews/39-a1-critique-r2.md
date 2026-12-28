# Design 39 amendment A1 critique, round 2 of 2 (2026-12-28)

A second independent reviewer read the text that answered round 1, without being told of that round, and ran its own probes on the real API server. **Verdict: REVISE** (0 BLOCKER, 1 MAJOR, 6 MINOR), with no redesign asked for. The author ran the probes for findings 1 to 3 again, with the same results. This was the last round that the track allows, so the edits below had no independent review.

| # | Severity | Finding | Answer |
|---|---|---|---|
| 1 | MAJOR | The way out is false for a revision that has already **passed** without its tool: the pass is used again, and it is promoted with no case sent (run). | The way out now says to change the suite or the spec after any verdict |
| 2 | MINOR | With decision 2, the candidate that is not given the host is evaluated without it, and that verdict is final (run). `GatesPassed` would then claim too much. | Decision 2 says so, and the active revision counts as serving in that sentence. Holding the evals instead would be new behaviour, and is not proposed |
| 3 | MINOR | Decision 2 did not say what an unreadable record of the active revision means (run). | It counts as using the host. E16 |
| 4 | MINOR | The list of uncovered cases left out a pass that stops early because something the Agent reads is missing. | Added |
| 5 | MINOR | The field's own description becomes untrue. | Named |
| 6 | MINOR | The suite count was wrong, and the suite had not run with decision 2. | All 816 tests ran with every change |
| 7 | MINOR | Still long. | One alternative cut |

**Checked and found right, by its runs:** decision 2 never holds a candidate for ever and takes no host from a revision that has it today; a rollback whose route write is refused never had two lists on one host; an API-key Agent whose A2A route is not published yet is covered; the defect behind decision 2 is real, for a first tool and for a new `hostPrefix`. It found no way to record `none` wrongly.

**Read, not run:** the separate route for agent callers (design 37) can go on naming a revision whose host has since gone to a candidate, if only the write to that route fails. A1 does not cover this.
