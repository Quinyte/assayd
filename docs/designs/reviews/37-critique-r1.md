# Design 37 critique, round 1 of 2 (2026-12-25)

An independent reviewer, working from the text and the source without the author's notes, reviewed the first draft and its measurement note, and reran part of the measurements. **Verdict: REVISE** (1 BLOCKER, 7 MAJOR, 9 MINOR). The main claims were checked in the source, or run, before the revision answered them.

| # | Severity | Finding | Answer in the revision |
|---|---|---|---|
| B1 | BLOCKER | The calling Agent was told to use `ASSAYD_GATEWAY_URL`, which is the tools listener. The agents route is on the serving listener, so every call would get 404. | §3: a new variable carries `gateway.servingUrl`. D1 uses only the injected values. |
| M1 | MAJOR | "One address cannot admit both" is false. One **route** cannot. Two routes on one address, the second chosen by a header, work with both checks strict. | Rerun and added to the note (P3). §2 gives the real reason for a second address, and Q2 puts the choice to the owner. |
| M2 | MAJOR | A list that changes in place departs from the owner's decision in design 02 A25, and the draft did not say so. | §4 and Q3 name A25 and what the departure costs. |
| M3 | MAJOR | A removed caller stays admitted while the called Agent's current spec cannot be resolved, as design 32 found in its A1. | §4: the early pass compares the recorded policy with the current list and keys. D11 covers it. |
| M4 | MAJOR | A restart that cannot read the keys would have withdrawn every agents route. | §3 adds the status record. §4 keeps the recorded keys. D11 covers it. |
| M5 | MAJOR | The most common refusal, a called Agent with no list, answers 404 and was not in the table. | §4 adds it, and says that the calling Agent's status shows nothing. The note measures it. |
| M6 | MAJOR | Two falsifiers could not fail their rows, and nothing covered `Require`, the issuer or the audience in the rule. | D6 and D8 changed. The rule is rendered by design 32's function, whose C9 covers those clauses. |
| M7 | MAJOR | "The list makes no revision" is false for an Agent with no `expose` block, which must add one. | §3 states it. |
| m1–m3 | MINOR | The note's longest-name figure, one cell of its first table, and an unlabelled edit to the log. | Measured again at the real limits; the cell and the label corrected. |
| m4–m8 | MINOR | "Hold no token" overstated; image pull secrets; external Agents, a disabled gateway and long hosts; the missing-CRD signal; no row for the reported policy. | Each stated in §3, §4 or §7, or added to D9. |
| m9 | MINOR | Longer than one page. | §7 refers to design 32 for the limits they share. |
| — | — | Not verified by the reviewer: the A2A quotations, whose site it could not reach. | The author read them at the source. The note now records them, with the date. |
