# Design 37 critique, round 2 of 2 (2026-12-25)

A second independent reviewer checked the revision against the source and round 1, and reran the newest measurements. **Verdict: REVISE** (0 BLOCKER, 3 MAJOR, 5 MINOR). Its summary: three sentences that are wrong or unsafe to build from, none needing new mechanism. ADR-0036 allows no third round, so scope was cut and the sentences corrected. **The edits below have had no independent review.**

**Cut:** the condition no longer compares the called Agent's list with the calling Agents' lists. It names who may call and nothing else.

| # | Severity | Finding | Answer in the revision |
|---|---|---|---|
| M1 | MAJOR | "To admit Agents only, issue no key" leaves every API-key Agent in the namespace `Ready=False`. | §7 says so, and says to write one key and give it to nobody. |
| M2 | MAJOR | Q3 told the owner that the gate would slow a removal. It would not: the policy follows the current spec either way, and A25's cost is a revision and an eval for each edit. | Q3 and §4 restated. |
| M3 | MAJOR | "Rendered by the same function, with a list" would change the rule of every existing tool policy, and an upgrade would briefly withdraw those tool routes. No row would catch it. | §3: a tool policy's rule stays byte for byte. D8 has an Agent that uses `callerAuth`, and a falsifier for it. |
| m1 | MINOR | Turning the gateway off was not specified for a published route. | §4: it is withdrawn, as a tool route is. D11 covers it. |
| m2 | MINOR | A list on an external Agent was silent. | §3: the CRD refuses both lists there. D11 covers it. |
| m3 | MINOR | The note about other Agents goes stale when they change. | Cut, as above. |
| m4 | MINOR | The effect on `Ready` was not stated. | §3: none. |
| m5 | MINOR | Still longer than design 32, and two arguments are made twice. | The repeats were cut. It is still longer than one page. |

Round 1's findings were judged answered, except M2, m6 and m9, which M2, m1, m2 and m5 above continue.

**Changed after the reviews (2026-12-25), and not independently reviewed.** §4 named only a Gateway-level `Override` policy. Design 32 §4 covers one on the Gateway, its listener or the route itself, and nothing makes the agents route different. §4 now names the same three places, and D9 has the route case, as design 32's C10 does.
