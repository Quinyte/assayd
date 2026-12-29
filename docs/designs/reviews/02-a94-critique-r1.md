# Design 02 amendment A94 critique, round 1 of 2 (2026-12-28)

An independent reviewer read the first text of A94, then numbered A93, cold, with the code and the Kubernetes sources, and ran the throwaway prototype on a real cluster. **Verdict: REVISE** (2 BLOCKER, 6 MAJOR, 8 MINOR). It found that `list` and `watch` are enough, that the watch's filter misses no change, that a forged Pod's image name is never shown, and that adding `minReadySeconds` on upgrade is safe for the progress deadline.

| # | Severity | Finding | Answer |
|---|---|---|---|
| 1 | BLOCKER | The text's rule for a crash held only while the container was not running, so the sentence would have come and gone 8 to 9 times per Pod. The prototype did something else. | The count of stops is defined exactly, and the sentence stays through running, stopped and waiting |
| 2 | BLOCKER | A crashing container whose registry then fails moved between two sentences (run: 7 writes in 146 s). So did two of the pull reasons, and a stop whose reason alternates. | Stops are judged first. The four pull reasons that become `ImagePullBackOff` share one sentence. A changing stop reason is stated as one write per stop |
| 3 | MAJOR | With the 10-second window, a changed memory limit that breaks the serving revision said nothing at all, and the old Pod served for ever. | The serving revision's `Ready` message gains the sentence. Section G of the research page |
| 4 | MAJOR | `Ready` and `Progressing` keep their last message when a pass stops early, so the sentence could outlive its cause. | Each pass takes it off first |
| 5 | MAJOR | Older revisions kept for a rollback did not get the window, so a rollback to one that crashes was promoted (run). | Every revision Deployment gets it |
| 6 | MAJOR | §3.3 was misquoted. | Quoted as it stands |
| 7 | MAJOR | No test covered the manager's own cache options. | Added to the list |
| 8 | MAJOR | A Pod that has ended for good, an evicted one, could name a cause that is over. | Not read |
| 9 | MINOR | The research page called Agent events status writes. | Corrected |
| 10 | MINOR | One claim there was not in the log. | Marked as seen at the time |
| 11 | MINOR | The Deployment watch still wakes a pass on a restart. | Said |
| 12 | MINOR | A permission taken away while the operator runs leaves the last sentence. | Listed as not covered |
| 13 | MINOR | An image that a webhook rewrites is not the one named. | Listed as not covered |
| 14 | MINOR | The window also delays a gated candidate's evals. | Added to the cost |
| 15 | MINOR | `CandidateNotAvailable` was described with another message's words. | Corrected |
| 16 | MINOR | "Not written again" had no length of time in the test. | At least two more restarts |
