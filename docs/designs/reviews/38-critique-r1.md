# Design 38 critique, round 1 of 2 (2026-12-26)

An independent reviewer read the page cold, checked it against the code, and ran a throwaway build of §2 with seven probes in envtest (Kubernetes 1.36.2). The reviewer is the same kind of model as the author with a fresh context, which is a weaker independence than another model or a person. **Verdict: REVISE** (0 BLOCKER, 5 MAJOR, 9 MINOR). The core holds and was built: the pass can be read from `status.eval`, the Secret can be compared in the Agent's namespace, and a refused pin can go through the gateway step.

| # | Severity | Finding | Answer in the revision |
|---|---|---|---|
| M1 | MAJOR | §1 and R6 spoke of an API-key group removed from the spec. No such field exists. Measured on main: under a refused pin a missing `-auth` policy is not written again, and an edit from `none` to `apikey` is ignored, while `Ready` and the auth conditions read as before. | §1 and R6 use those two cases. |
| M2 | MAJOR | "Its Service is sound" is not what A86's check does. It skips a missing Service, and an active revision that the current spec mints, which is the ordinary case of a mistyped pin. Measured: `Ready=True` over a headless and a deleted Service. | §2 says the check must cover both. R5 has the cases. §7 says the active revision's own objects are not repaired. |
| M3 | MAJOR | "A pin that already serves is not checked again" would also drop today's material check. Measured: a lost copy went unreported. | §2: only the two new rules skip it. R7 covers it. |
| M4 | MAJOR | The list of what comes back unchecked left out the tool rate limit and `callerAuth`, and the owner was not asked whether Secrets are enough. | The table names them. Q4 is new. No check is added. |
| M5 | MAJOR | Q1 understated its cost: after a gate is added there is no rollback target until two revisions have passed. Two earlier decisions of the owner change without saying so. | Q1 rewritten. The header, Q1 and Q5 name design 16's Q5 and A22.17. |
| m1 | MINOR | "Remove `spec.gates` and then pin" lets a held, failed candidate promote in between (measured). The shipped messages say the same. | §2: leave the pin in place and remove the gate. The shipped messages are reworded in the build. |
| m2 | MINOR | Putting an old Secret value back can make the pinned revision the one the spec mints, which is refused. | §2 says to clear the pin then. |
| m3 | MINOR | No reason was given for a Secret that cannot be read, or a dropped Secret's missing copy. | §2: `ReleasePinUnresolvable` for both, as the material check does today. The reviewer suggested returning the read error instead. |
| m4 | MINOR | The admitted rows did not say that the two older refusals still apply. | §2 and R2. |
| m5 | MINOR | A restored Agent has a new UID, so its old Deployments are not its own and the backup case cannot arise. | Cut. |
| m6 | MINOR | The gateway step can ask to be looked at sooner than 5 minutes. | §2. |
| m7 | MINOR | `Progressing` kept saying a revision was rolling out (measured). | §2 and R5. |
| m8 | MINOR | A pass against any suite the Agent has used counts, and the condition that says so was not named. | §2 and Q2. |
| m9 | MINOR | The list of tests and documents that change was short, and `readyFollowsCarriedAdvice` can go. | §3. |

Checked by the reviewer and holding. Run: moving the ungated check earlier broke only the test that pins the old order; the recorded candidate was not disturbed; two mutants, each dropping one of the older refusals, were killed by existing tests. Read, not run: the eviction argument, the failed-read cases, and design 37's D6. Tests that need `helm` could not run, the full suite was not run on main for comparison, and R8 was not attempted.
