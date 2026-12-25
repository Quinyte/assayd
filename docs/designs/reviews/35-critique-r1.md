# Design 35 critique, round 1 of 2 (2026-12-25)

An independent reviewer read the page cold and checked it against the code, the API server and the 1.8.1 proxy in a copy of the repository. **Verdict: REVISE** (0 BLOCKER, 4 MAJOR, 7 MINOR). The model, one host per binding, stands. No finding added a mechanism.

| # | Severity | Finding | Answer in the revision |
|---|---|---|---|
| M1 | MAJOR | The digest sorts bindings by `name` alone, and two may share a name, so reordering such a list makes a new revision (run). T7 would not have caught it. | §3 "API" sorts by `name`, then `hostPrefix`. T7 uses two equal names. |
| M2 | MAJOR | The condition looked only at bindings in the spec, so it could read `True` while a removed binding's withdrawal was stalled. Today that report is kept. | §4 "Condition" also needs no record of a removed binding. T2 asserts it. |
| M3 | MAJOR | The way back to v0.8.0 cut off the remaining tool: the serving revision's intent is still in the new format, which v0.8.0 cannot read. | §4 "Going back" also waits for the revision without prefixes to be promoted. |
| M4 | MAJOR | Falsifiers that could not fail their row: T1 did not say which server ran the tool; T6's mutation leaves two separate limits; T12's survives if the last binding is the failing one; T8 and T9 did not reach the watches or the retention of recorded intents. | T1, T6, T8, T9 and T12 rewritten. T6's new falsifier was run on the proxy. |
| m5 | MINOR | The reason for not taking the host from `name` was wrong: only a CEL uniqueness rule is refused, and a list keyed by `name` is accepted (run). | §2 gives the real reason. The note's M6 has both, run again here. |
| m6 | MINOR | The 8-binding maximum cannot carry a message of ours. | §3, T11. |
| m7 | MINOR | Two prefixes with the same hash are easy to find (1.2 seconds), today's owner check misses them, and no row tested the new comparison. | §3 "Gateway objects" says so, and T13 is new. |
| m8 | MINOR | No reason was named for a binding that is not in the serving revision yet. Today's would name the wrong cause. | §4 "Adding a binding": `ToolPolicyPending`. |
| m9 | MINOR | The list of readers left out the early return and the retry that finishes a withdrawal. | §4. T9 covers an Agent whose bindings all have prefixes. |
| m10 | MINOR | The upgrade script refuses any changed CRD line, and this replaces a rule. | T3. |
| m11 | MINOR | The note called its limiter the same as design 30's. It has no source key and another interval. | The note's M5. |

Checked by the reviewer and holding, run: M1 to M5 give the same output again; the list rules fit the cost budget on both API servers; a stored incomplete binding still takes an unrelated edit; with distinct names, order is not in the digest. Read, not run: the admission policy covers the new hosts and names as it is; hosts of two Agents cannot be equal; a lone binding's digest and intent keep their bytes; v0.8.0 leaves prefixed routes forwarding.
