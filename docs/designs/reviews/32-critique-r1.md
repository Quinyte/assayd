# Design 32 critique, round 1 of 2 (2026-12-24)

An independent reviewer, working from the text and the source without the author's notes, reviewed the first draft and its measurement note. **Verdict: REVISE** (2 BLOCKER, 7 MAJOR, 7 MINOR). The main claims were checked in the source before the revision answered them.

| # | Severity | Finding | Answer in the revision |
|---|---|---|---|
| B1 | BLOCKER | The wider policy conflict check ran for every tool Agent, and an override result withdraws the route. An install with an unrelated Gateway-level policy would lose its tool routes on upgrade. | §4: the new check runs only for an opted-in serving revision. C8 upgrades with such a policy present. |
| B2 | BLOCKER | "Rules from other policies add up" is false for a Gateway policy with `inheritance: Override`, which removes the route's rule. | §4: that case withdraws the route. C10 covers it. The note says it was not measured on 1.8.1. |
| M1 | MAJOR | Any policy change withdraws the route first, so every key rotation would interrupt tools. | §4: a change to the key set alone is written in place. C7 asserts no refusal for an unchanged key. |
| M2 | MAJOR | A removed key stays trusted while the operator is down, so rotation does not fail closed. Restart behaviour was not stated. | §4 states both. C12 covers the failed re-read. |
| M3 | MAJOR | C9 could pass because the operator had withdrawn the route. | A plain `Allow` no longer withdraws. C9 also asserts that the right Agent gets 200. |
| M4 | MAJOR | A candidate's token could reach the old MCP server and open the new one's route if `backendRef` changes too. | §7: opt in without changing `backendRef`. |
| M5 | MAJOR | A candidate that never sends its token passes the gate and then loses its tools. | §4 says so. |
| M6 | MAJOR | No row tested an agent re-reading the file, and C5's falsifier was a control. | C6 is a responder test with a real falsifier. C5 is labelled as a control. The untested one-hour refresh is stated. |
| M7 | MAJOR | Four statements in the note had no line in the log. | Rerun and added to the log. The deleted-Pod timing was corrected from the rerun. |
| m1–m6 | MINOR | Plain HTTP listener; the recorded intent as carrier; both sides of Q3; ServiceAccount lifetime; cluster-wide RBAC; C12's falsifiers unnamed. | Each stated in §3, §4, §6 or §7, and named in C12. |
| m7 | MINOR | Longer than one page. | Options table and duplicated text cut. The evidence table grew by a row. Still longer than design 31. (Round 2 then cut the in-place key change that M1 led to.) |
