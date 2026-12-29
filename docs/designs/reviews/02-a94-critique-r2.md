# Design 02 amendment A94 critique, round 2 of 2 (2026-12-28)

A second independent reviewer read the text that answered round 1, without being told of that round, and ran its own cases on the real cluster. **Verdict: REVISE** (1 BLOCKER, 4 MAJOR, 6 MINOR). The approach holds, it said, and no redesign was asked for. The author changed the prototype for findings 1 to 4, 7 and 8, and ran the cases of findings 1 to 3 and 5 again on the cluster (section H of `docs/research/pod-start-failures-2026-12.md`). **This was the last round that the track allows, so the edits below had no independent review.**

| # | Severity | Finding | Answer |
|---|---|---|---|
| 1 | BLOCKER | A count of restarts never goes down. A healthy Pod that had restarted twice was blamed when another Pod of its revision could not be scheduled, and nothing would have cleared it (run). | A container that has run for 10 seconds or more has no fault. Run again: the message stayed clean |
| 2 | MAJOR | If the API server refuses the window's write on an older revision's Deployment, the whole Agent stopped with nothing in its status (run). | A refused window write is logged and passed over, on any revision, so that it takes no healthy Agent out of `Ready` and refuses no rollback. The reviewer wanted `WorkloadRejected` on the current and the pinned one. The text gives the reason for the other choice, and says that only the log tells |
| 3 | MAJOR | With two replicas, one of which stops after longer runs, the sentence came and went on every restart (run). | The serving revision's message leaves out a container whose last run was 10 seconds or more. Run again: no write |
| 4 | MAJOR | Two Pods with different reasons of the same kind had no fixed order in the text, and Pods are listed in random order. The prototype did sort them. | The order is in the text, with a test |
| 5 | MAJOR | The window is not a full 10 seconds. A container that exits after 9.4 s was promoted over a healthy one (run). | "About 10 seconds" throughout, and the 9 to 10 seconds are explained. Run again for a first version |
| 6 | MINOR | A pass that ends in an error writes no status, so the old sentence stays. | Said |
| 7 | MINOR | Two serving messages have other words than "is serving". | Both named |
| 8 | MINOR | On upgrade, a count from before the window could promote. Read, not run. | A promotion waits until the Deployment controller has seen the last write. Also read, not run |
| 9 | MINOR | The new, broken Pod of a changed serving revision gets requests while it runs. | Said |
| 10 | MINOR | A count in the research page's table B was one too high. | Corrected |
| 11 | MINOR | A container that cannot be created, with a registry that fails now and then, moves between two sentences. | Stated as a limit |

**Checked and found right, by its runs or in the code:** the quotes of today's code and of §3.3; that `list` and `watch` are enough and that the reach is described honestly; that the count holds through running, stopped and waiting for one Pod; the research page's times against its log; and that every piece of evidence that roadmap item 4 asks for has a planned test or document.
