# Design 28: Condition and CEL message cap

- **Status**: not approved — proposed for the lightweight design track (ADR-0036 §2). The human's approvals, by design and part, are listed in `docs/designs/README.md`.
- **Phase**: P1 · **Size**: S · **Author**: WS-4b · **Date**: 2026-12

## 1. Problem

Condition messages and CEL validation messages exceed what a user reads in a terminal. 200 Unicode characters is a readability choice, not an API limit.

**Measurements** (commit `44fad3d`; reproducible counts in `docs/research/message-lengths-2026-12.md`):

- **XValidation:** 7/32 over 200 chars (max 537)
- **Chart admission `message:`:** 3/7 over 200 chars (max 357)
- **Chart `messageExpression`:** 1, static 368 chars (517 with 63-char namespace)
- **Runtime condition messages:** longest ~1,578 chars (`clausePartlyValid`)

## 2. Constraints

**(a) Frozen designs protect facts.** Design 03 and 16 are frozen (ADR-0036 §3). They specify message wording verbatim — the held key-source lead (03 ~1943–1950), the `PartiallyValid` branch diagnosis (03 A83), the no-single-backendRef note (16 ~193–197). Shortening those breaks approved text. 214 tests assert message substrings.

**(b) Rule 8 — a shortened message still names the real cause.** `AuthPolicyNotAttached` covers four clauses; `clausePartlyValid`'s identifying text starts after char 1,100. Branch-specific diagnosis cannot be replaced with a generic lead.

**(c) No status thrash.** A deterministic URL appended after the held-report note defeats the carry guard (`authtxn.go:569`, `agent_controller.go:1696`): +230 chars per pass. Links must run BEFORE the carry comparison, not after.

**(d) No published URL target yet.** The docs site is not deployed; `refgen` checks headings in generated pages, not emitted messages. CEL rules have no reason anchors.

## 3. Scope cut for v0.6

| What | Cap | Notes |
|------|-----|-------|
| **New** condition messages (not frozen-specified) | 200 chars lead + link | Link appended before carry comparison |
| **XValidation messages** (static) | 200 chars + link | 7 messages rewritten |
| **Chart admission `message:`** (static) | 200 chars + link | 3 messages rewritten |
| **Chart `messageExpression`** | 200 chars static + link | 1 expression rewritten |
| **Frozen-specified condition messages** | **excepted** | Listed in exception table below |
| **Non-frozen long condition messages where facts cannot fit** | **excepted** | Listed in exception table |

**Link format** (until docs site is live):
```
https://github.com/Quinyte/assayd/blob/v<version>/docs/reference/conditions.md#<reason>
```
For admission rules, a separate anchor file is generated.

## 4. Exception table

Each exception lists the producer, branch, governing frozen clause, and existing test. Deleting an entry must fail on that emitted message.

| Producer | Branch | Chars | Governing clause | Test |
|----------|--------|-------|------------------|------|
| `policyBrokenMessage` | `clausePartlyValid` | ~1,578 | design 03 A83 | `authserved_test.go:431–456` |
| `policyBrokenMessage` | held report | ~976 | design 03 A83 | `authserved_test.go:1108–1124` |
| `routeHedge` | unknown route | ~504 | design 03 A84–A85 | `authserved_test.go` |
| `policyBrokenTail` | all clauses | ~172 | design 03 A80 | `authserved_unit_test.go` |
| `missingPolicyRouteNote` | clause-5 wait | ~636 | design 16 §1.1 | `authgate_test.go` |
| `evalRunningMessage` | normal | ~352 | design 16 §1.1 | `evalcontroller_test.go` |

## 5. Enforcement

A test `TestMessageLengthsOrExceptions` in `test/docs/`:
1. Parses XValidation `message=`, chart `message:`, and chart `messageExpression`.
2. Fails on any >200 chars not in the exception table.
3. Mutation-check: delete the exception table → test fails on each excepted producer.

Condition messages are NOT tested here — the excepted ones are protected by their own existing tests; new ones are reviewed.

## 6. What it does NOT do

- Shorten frozen-specified messages — those stay as exceptions.
- Add links to held-report notes (would thrash status).
- Build the docs site or change `refgen`.
- Touch the K8s 32 KiB truncation (`ConditionMessageMax`).

## 7. What remains over the cap

Six condition-message producers, totalling ~4,218 chars of excepted text, stay over 200 chars because frozen designs govern their wording. They are listed in §4 and kept by their existing tests.
