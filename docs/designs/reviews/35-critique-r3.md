# Design 35 critique, round 3 (2026-12-25)

ADR-0036 item 2 allows two rounds, and round 2 ended in REVISE. On 2026-12-25 the owner allowed one more round, on the answers to round 2 only, with #316 to be cut if it found a major problem.

A third independent reviewer read the page at 8517133 and the code before reading round 2, then ran a throwaway two-binding prototype in envtest on Kubernetes 1.36.2. **Verdict: REVISE** (0 BLOCKER, 1 MAJOR, 4 MINOR). The reviewer did not fault the model, and says no fix needs a new mechanism.

That met the owner's condition for the cut. Later the same day the owner chose to fix the findings for v0.9.0 instead, and to have a fourth round (ADR-0036 Amendment 6). Every finding is answered in the page, as the last column says.

| # | Severity | Finding | The reviewer's smallest fix | Answer in the page |
|---|---|---|---|---|
| M1 | MAJOR | §4 "Independence" and T12 miss a line that breaks the rule. A pass first checks and withdraws (`revokeTools`), then publishes (`reconcileTools`), and publishing runs only `if r.Gateway.Enabled && !toolRetry` (`agent_controller.go:538`). An error in the first step for one binding sets that flag, so publishing is skipped for **every** binding. Run: with one binding's recorded route replaced by one with another UID, a promotion that narrowed the other binding's allowlist left the wider one forwarding after 12 passes, and a rollback pin left a binding forwarding that should have been withdrawn. An implementation can meet T12, falsifier included, and still do this. | Say in §4 that an error while checking or withdrawing one binding must not skip publishing for the others. In T12 fail each binding once by a lost approval and once by an error in the checking step, and pin back as well. Add the falsifier "skip publishing for every binding when one binding's check errors". With the condition removed, the prototype came out right, and 14 existing tool tests still passed. | §4 "Independence" and T12, as proposed. |
| m2 | MINOR | No row protects the longer object name. With today's 10-digit name, T13 stays green (run). | A unit row for the 26 digits, with today's helper as falsifier. | T14. |
| m3 | MINOR | Cut to 29, a prefixed name can still equal the unprefixed name of another Agent, when the first Agent's name has 29 characters or more. Computed, not run: 0.23% per target and attacker namespace. It fails closed. | Cut to 28: a prefixed name is then at most 62 characters and a cut unprefixed one always 63. | §3 "Gateway objects" cuts to 28. T14. |
| m4 | MINOR | "Nothing is withdrawn" when a prefix changes hands is true of an exchange, and not when a prefix is left with no binding (run). An implementation that matches the serving content by `name` would pass every row (read). | Say that such a prefix is withdrawn. Add an exchange to T8. | §4 "Changing a `hostPrefix`", and T8. |
| m5 | MINOR | After an exchange the condition is `True` while both hosts still reach the old servers (run). Today's single binding does the same when it is repointed. | Say that "applied" means the serving revision's content. | §4 "Condition". The message also names the Backend each host reaches. |

Also read, not run: `finalizeToolRoute` returns as soon as one route is waiting, so a plain loop there would leave a second route forwarding while the first is held up. T9 does not hold one up. Answered in §4, "Everything that reads the one record", and in T9.

Outside the scope: today, if a published tool route is replaced by one with another UID, every pass errors and the new route is not withdrawn. Only the operator's own identity can make such a route.

**Round 2's answers.** M1 (name), M2 (rollback pin, for a healthy Agent), m4, m5 and m7: answered. M3 (one failure must not end the pass) and m6 (a prefix that changes hands): partly.

Not run: Kubernetes 1.33, the end-to-end tests, a real gateway.
