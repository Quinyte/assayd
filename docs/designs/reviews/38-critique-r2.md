# Design 38 critique, round 2 of 2 (2026-12-26)

A second independent reviewer read the page cold, formed a view against the code, and only then read round 1. It ran five probes and one mutant in envtest, on main and on round 1's throwaway build with `Progressing` added. As in round 1, the reviewer is the same kind of model as the author with a fresh context. **Verdict: PASS** (0 BLOCKER, 0 MAJOR, 10 MINOR). Round 1's five MAJOR findings are closed. The ten were then answered in the text, and **no reviewer has read the page since those edits**.

| # | Severity | Finding | Answer in the revision |
|---|---|---|---|
| 1 | MINOR | A pin whose ConfigMap copy is gone is admitted when the spec no longer names that ConfigMap, and reads `Ready` (measured on main). | §2 and R3: any copy the Deployment reads must exist. ConfigMap contents are still not compared. |
| 2 | MINOR | `GatesPassed` stays behind `status.eval` while a pin is refused (measured, as on main). | Stated in §7. |
| 3 | MINOR | `Progressing` with the refusal's reason can outlive the pin when the next pass ends early (measured). | §2 and R5: the first pass without a refused pin drops it. |
| 4 | MINOR | The phase can be `Pending` when the gateway step sets it (measured). | §2. |
| 5 | MINOR | The Service check's message gives a remedy that cannot work under a refused pin. | §2: it says to clear the pin. |
| 6 | MINOR | One half of R7 could not fail for a revision with a recorded pass (mutant run). R3 and R5 had assertions with no falsifier, and removing the gate with the pin kept had no row. | R1, R3, R5 and R7. |
| 7 | MINOR | The list of what changes left out the field's own description and its generated copies. | §3. |
| 8 | MINOR | Design 02 §3.3 accepts that a rollback can bring back a rotated credential, and the owner was not told that this reverses it. | §3 and Q3. |
| 9 | MINOR | Q1 did not say that a revision whose evals never finished is refused too. | Q1. |
| 10 | MINOR | The pin has to be cleared after restoring a value only on a gated Agent (measured). | §2. |

Checked by the reviewer and holding. Run: leaving the pin in place and removing `spec.gates` works for the revision the spec mints, for a failed one, and for one from before the gate, and the held candidate does not get through. Read, not run: the `ReleasePinUnresolvable` cases, the eviction argument, the correction to design 16 A26.7, Q1's two-revisions cost, and the order with design 37. R8 and the full test suite were not run.
