# Design 39 critique, round 1 of 2 (2026-12-28)

An independent reviewer read the first version cold, with the code, and ran probes on the real API server against a copy of the throwaway version. That version had two steps: the first revision's policy on the Agent's own host while nothing serves, and an opt-in host per revision (`spec.tools[].hostScope: Revision`). **Verdicts: step 1 REVISE** (0 BLOCKER, 5 MAJOR). **Step 2 REVISE** (0 BLOCKER, 4 MAJOR). One more MAJOR was about both.

**The host per revision is cut.** M1 showed that step 1's rule, stated per host, also covers a tool that a later revision adds. A changed list can then be evaluated through a new `hostPrefix`. What step 2 would still add is not worth its cost before someone asks for it. It is in the page's §6.

**Step 1, answered in the page.**

| # | Severity | Finding | Answer |
|---|---|---|---|
| M1 | MAJOR | The rule covered only an Agent with nothing serving. The same rule per host covers a binding with a new `hostPrefix` too, with no new field (run). | §2 states the rule per host |
| M2 | MAJOR | The wait had no stated scope. After a lost status it held a candidate for ever (run). | §2: only for hosts that the rule gives to the candidate. E5 |
| M3 | MAJOR | The eval controller read the route and not the policy. With the policy deleted, a case ran and passed (run). | §2 reads both. E4. Run again: no case was sent |
| M4 | MAJOR | With an API key, the default, the tools went away from the promotion until some passes after the A2A address opened. With `oauth` they did not come back (run). | §2: the serving revision keeps its tools while no A2A route is published. E1, E6. Run again for both |
| M5 | MAJOR | Design 36's notice became false, and its advice harmful (run). | §2 says what replaces it. E10 |
| M10 | MAJOR | "It does not trust a status record" was not true: the revision and the objects' UIDs are only in the record. | §3 says what each source is for |
| m1–m3, m5, m7–m9 | MINOR | An administrator's change strips a route too; the new reason's place among the gate's; removing the gate; a failed candidate keeps its tools; missing evidence rows; claims wider than the log; a wrong attribution. | §2 to §5 and the research note |

**Step 2, cut.**

| # | Severity | Finding |
|---|---|---|
| M6 | MAJOR | A candidate that failed its gate kept a live host with the refused list while its Deployment was retained (run). |
| M7 | MAJOR | After a lost status, a revision's route outlived its Deployment, and would outlive the Agent (first part run). A later attempt must find such routes by the Agent-UID label. |
| M8 | MAJOR | The page's wording held a shared-host candidate for ever. |
| M9 | MAJOR | The page did not say what `ToolPolicyApplied` reports for many hosts: an old revision's trouble would mark a healthy one as failing, or be silent. |
| m4, m6, m10 | MINOR | A reason given for a new status list was wrong; rollback to a revision that had not opted in; no object names. |
