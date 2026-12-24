# Design 33 critique, round 2 of 2 (2026-12-24)

A second independent reviewer read the revised page cold, checked round 1's answers in the text, and ran the selection rule and the downgrade claim in a copy of the repository. **Verdict: PASS** (0 BLOCKER, 0 MAJOR, 5 MINOR). All five were wording and are fixed. No mechanism changed.

| # | Severity | Finding | Answer |
|---|---|---|---|
| m1 | MINOR | The reason given for rejecting a `status.eval.binding` field was false: a hold for a pruned field exists already, `EvalRecordNotKept`. | §4 gives the real cost: that hold would stop every gated candidate until the CRD is applied. |
| m2 | MINOR | fasta2a's default card name, `My Agent`, can never equal an Agent's name, and §1 did not say so. | §1's row. |
| m3 | MINOR | "The message names the binding judged" is untrue when the interfaces do not decode. | §3 "Refusals". |
| m4 | MINOR | The page named only a generated file, and missed `docs/agent-contract.md` and design 02 §5's binding row. | §4. |
| m5 | MINOR | The `a2a-sdk` 0.3.x condition was only implied in §1. | §1's row. |

Checked by the reviewer and holding: the split between the two bindings by path, on the wire; a JSON-RPC envelope read by the older operator is `ProtocolError`; the two `internal/controller` rows that use a JSON-RPC-only card as the unusable one do break, and the envtest ones were found by reading, not run.
