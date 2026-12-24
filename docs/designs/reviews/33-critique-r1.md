# Design 33 critique, round 1 of 2 (2026-12-24)

An independent reviewer, reading cold, checked the draft against the code, the A2A specification at `v1.0.1` and the frameworks' sources, and tried a minimal version of the selection rule in a copy of the repository. **Verdict: REVISE** (0 BLOCKER, 5 MAJOR, 7 MINOR). It found the mechanism sound, and the gaps in the claims, the consequences and the evidence. No mechanism was added in answer.

| # | Severity | Finding | Answer in the revision |
|---|---|---|---|
| M1 | MAJOR | CrewAI's 0.3 card has no `supportedInterfaces`, so it fails registration and reads `EvalAwaitingCard`, not `EvalBindingUnsupported`. | §1 and the research note. |
| M2 | MAJOR | "Google ADK can pass" omits two conditions: the card's name must equal the Agent's, and an ADK name such as `root_agent` never can; and on `a2a-sdk` 0.3.x ADK serves a 0.3 card. | §1, the research note and the amendment state both. |
| M3 | MAJOR | On upgrade, a candidate held today is sent its suite unprompted, and a failure is final for the pair. | §3 "Upgrade" and "Downgrade", §6 question 2, the amendment. |
| M4 | MAJOR | Preferring `HTTP+JSON` over an earlier `JSONRPC` entry departs from A2A §8.3.2. | §2 says so and why. §6 asks the owner to accept it. |
| M5 | MAJOR | "Held" rows pass with the feature deleted. The restart row passes if the binding is re-derived from the card. Four existing rows use a JSON-RPC card as the unusable one. The downgrade claim has no row. | §5: held rows assert the reason, the card changes under the restart in both directions, the fixtures move to gRPC, and a unit row covers the old request. |
| m1 | MINOR | The path's new meaning is recorded nowhere users read. Changing the CRD description changes the CRD bytes that the upgrade test pins. | §4: the CRD is left alone, and `docs/reference/conditions.md` states it. |
| m2 | MINOR | User-facing text that becomes false was not listed. | `internal/refgen/reasons.yaml`, `docs/agent-contract.md` and the refusal messages change with the code. |
| m3 | MINOR | Not every refusal judges a binding. | §3 "Refusals". |
| m4 | MINOR | The well-formed rule and the refusal order were ambiguous. | §2. |
| m5 | MINOR | Only kagent's Python runtime was read. | §1 and the note say so. |
| m6 | MINOR | No issue is named. | None exists. Filing one waits for the owner, and §5 says the ADK work has none. |
| m7 | MINOR | Long for one page. | §4 lost an alternative now covered in §2. |
