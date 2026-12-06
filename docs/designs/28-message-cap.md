# Design 28: CRD validation message cap

- **Status**: not approved — proposed, scope cut after two critique rounds (ADR-0036); the original scope failed — see `reviews/28-critique-r1.md`, `reviews/28-critique-r2.md`. The human's approvals, by design and part, are listed in `docs/designs/README.md`.
- **Phase**: P1 · **Size**: S · **Author**: WS-4b · **Date**: 2026-12

## Decision

**v0.6 caps CRD `XValidation` messages at 200 Unicode characters.**

The cap applies to the **decoded** `message` field of every `x-kubernetes-validations` rule in **both** generated CRD sets (`config/crd/` and `charts/assayd/crds/`). 200 characters is a readability choice; the Kubernetes API limit (32 KiB) is not the concern.

**No link is appended.** The generated CRD reference (`docs/reference/crd-agent.md`, `crd-evalsuite.md`) lists rules under "Every validation rule" but has no per-rule anchors, so a link would point to the section, not the rule. A terse message naming the field and the constraint is more useful than a generic section link.

## Enforcement

A test in `test/docs/` (reached by `make test` and CI):

1. Parses both `config/crd/*.yaml` and `charts/assayd/crds/*.yaml`.
2. Extracts every `x-kubernetes-validations[].message`.
3. Fails on any message over 200 Unicode characters.

**Mutation evidence** (required in the implementation PR): lengthening a real rule's message to 201+ characters must fail the test.

**Existing fact assertions on messages stay.** Tests that assert message substrings (`strings.Contains`) are not removed; they pin the content, not the length.

**Exception.** The `spec.budget` refusal message (210 chars) is specified verbatim in frozen design 03 §3.1 (ADR-0036 froze designs 03 and 16), so the enforcement test excepts it by its exact text.

## Measurements

In each generated CRD set (`config/crd/`, and the byte-identical copy `make verify` places in `charts/assayd/crds/`), 8 of 37 `x-kubernetes-validations` messages exceed 200 characters today (max 537; the 7 of 32 Go markers expand to 8 of 37 because one 239-character rule appears twice). See `docs/research/message-lengths-2026-12.md` for the full table.

## Deferred, not done

The following are recorded as remaining work under #202, not claimed complete by this design:

1. **Runtime condition messages.** Frozen designs 03 and 16 specify many verbatim (e.g. `clausePartlyValid` ~1,578 chars, an unjudged held policy report ~976 chars). The carry-suffix interaction (`authtxn.go:569`) makes appending a link unsafe. Composed-output measurement against final `status.conditions[].message` is needed before any cap can be proposed.

2. **Chart admission messages and `messageExpression`.** The EvalSuite denial expression is 405 chars source, 328 chars literal output, 517 chars after namespace expansion. Rendered length depends on request fields; a static cap does not apply cleanly.

## What it does NOT do

- Cap runtime condition messages.
- Cap chart admission `message:` or `messageExpression`.
- Add links to any message (no per-rule anchors exist).
- Change `ConditionMessageMax` (32 KiB truncation).
