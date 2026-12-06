# Design 28: Condition and CEL message cap

- **Status**: not approved — proposed for the lightweight design track (ADR-0036 §2). The human's approvals, by design and part, are listed in `docs/designs/README.md`.
- **Phase**: P1 · **Size**: S · **Author**: WS-4b · **Date**: 2026-12

## 1. Problem, measured

Condition messages and CEL validation messages in assayd can grow beyond what a user can read in a terminal or kubectl output.  The readability limit is about 200 characters, not the Kubernetes API's 32 KiB limit.

**Inventory and measurements** (from a script run against the codebase):

| Source | Count | Min | Median | P90 | Max | >200 chars |
|--------|-------|-----|--------|-----|-----|------------|
| XValidation (`api/v1alpha1/*.go`) | 32 | 9 | 87 | 239 | 537 | 4 |
| Chart admission `message:` | 7 | 101 | 192 | 341 | 357 | 3 |
| `internal/refgen/reasons.yaml` | 91 reasons | — | — | — | — | (messages built dynamically) |
| Controller `Message:` patterns | ~200 call sites | — | — | — | — | (many fmt.Sprintf) |
| Tests asserting `strings.Contains(…Message…)` | 214 | — | — | — | — | — |

The four XValidation messages over 200 characters:

1. `resourceFieldRef` refusal: 537 chars
2. OCI image digest format: 355 chars
3. `azureopenai` model-narrowed entry: 250 chars
4. `azureopenai` arm requirement: 239 chars

The three chart admission messages over 200 characters all explain who may write what, citing design sections (Q6, A6.15).

## 2. Constraints

**(a) Designs 03 and 16 are frozen (ADR-0036 §3).** Both specify message wording verbatim in some places (§5 tables, §8.1 test assertions, A77–A90 amendments).  Grep for quoted message fragments shows ~15 places where designs name message text that tests assert.  Under the freeze, amending that text requires a separate one-page design — this one — not new amendments to 03 or 16.

**Messages that MAY change without amending frozen text**: messages the designs specify by *reason* (e.g. "`AuthPolicyNotAttached`'s message says X") rather than by *literal substring*; messages the designs do not specify at all (refgen reasons whose only text is in `reasons.yaml`).

**Messages that MUST stay or be recorded as exceptions**: any literal substring a test already asserts (214 assertions), any `§8.1 case N` row whose mutation-check requires a specific string.

**(b) Rule 8 — a shortened message still names the real cause.**  A lead sentence and an anchor is acceptable only if the lead sentence alone identifies the problem.

**(c) The status-write-thrash lesson (design 03 A81/A90).**  A varying message rewrites status every pass.  The cap and any anchor must be deterministic: computed from the same inputs every pass, never from timestamps or error text that changes.

**(d) The Kubernetes size limit is not the issue.**  `ConditionMessageMax` (32 KiB) is already enforced (`agent_controller.go:2609`); a message that hits it is truncated with a marker.  This design is about *readability*, not API rejection.

## 3. Decision proposal

### Cap rule

| Rule | Value |
|------|-------|
| Soft cap | ~200 characters of *user-facing lead* |
| What counts | The first sentence: the problem and the principal remedy or action |
| What may exceed it | A generated anchor pointing to `docs/reference/conditions.md#<reason>`, plus any reason-name or revision-digest suffix the message already carries |

### Where the long text goes

Move detailed explanation to `docs/reference/conditions.md`, which is generated from `internal/refgen/reasons.yaml`.  The anchor format is `See https://assayd.dev/docs/reference/conditions#<reason>`.

**Why anchors cannot rot:** `cmd/refgen` generates `conditions.md` from `reasons.yaml` joined with the code.  A reason in the code with no YAML entry fails `make reference` and therefore `make verify`.  An anchor pointing to a nonexistent heading would be a stale reason name, which the same check catches.

### Options

| Option | Description | Trade-off |
|--------|-------------|-----------|
| **(A) Cap + anchor (recommended)** | Shorten the lead sentence to ~200 chars; append a stable anchor.  Test assertions stay on the lead sentence or the reason name, not the full message. | Work: rewrite 7+ long messages.  Risk: a future edit could break a test's substring. |
| **(B) Cap only, no anchor** | Same rewrite, no anchor.  Readers must find the docs themselves. | Simpler but less discoverable. |
| **(C) Record exceptions, do not shorten** | Leave long messages alone; list them as `> 200` exceptions with a reason in a table in this design or in `reasons.yaml`. | No code change; readability stays poor for the worst cases. |

**Recommendation: (A).**

### Enforcement

Add a test `TestConditionMessagesAreShortEnoughOrExcepted` in `test/docs/`:

1. Parse every XValidation `message=` and chart admission `message:`.
2. Measure length; fail on any >200 that is not in a checked-in exception list.
3. The exception list is in `internal/refgen/reasons.yaml` or a parallel file, stating the reason (e.g. "frozen design text").

Mutation-check: delete the exception list; the test must fail on the known long messages.

### Migration order

1. Write this design; get approval (≤2 critique rounds).
2. Add the enforcement test, with current long messages as exceptions.
3. For each exception, shorten the lead and append the anchor, then remove the exception.  Update any test substring assertions to match the new lead.
4. Leave frozen-specified messages as exceptions if shortening would contradict approved design text; record them here.

## 4. What this does NOT do

- Change the Kubernetes API limit or the existing truncation marker.
- Reword any message that the frozen text of designs 03 or 16 specifies by literal substring — those stay as exceptions unless a separate one-page design amends the specific wording.
- Build an alerting or paging mechanism (design 10 is out of scope for v0.6).
- Touch `reasons.yaml`'s prose fields (`state`, `operator`, `traffic`), which are reference documentation, not condition messages.

---

## Open questions for the owner

1. **Frozen-text exceptions**: should this design list them in a table, or should they remain implicit (any substring a 03/16 test asserts)?
2. **Anchor format**: `See https://assayd.dev/docs/…` assumes a docs site; until that exists, should the anchor be a relative path (`docs/reference/conditions.md#…`) or omitted?
3. **Chart admission messages**: the longest (357 chars, EvalSuite writer) names a remedy and cites Q6.  Shorten it, or record it as an exception?
