# Design 30 critique round 7

**Verdict:** REVISE (2 P0, 3 PARTIAL), edit-level. The one-shape, control-plane-only scope is sound; #267's rerun remains a separate gate.

Reviewed head `940d845`. D = `docs/designs/30-native-tool-policy.md`, E = `docs/research/30-tool-policy-evidence-2026-12.md`.

## Round 6 disposition

- **RESOLVED:** B1 (route `Accepted=True/Accepted` and `ResolvedRefs=True`), B2 (exact policy, non-narrowed `Deny` binding), B3 (stripped live spec plus current status, or live absence; neither proves proxy withdrawal), M1 (both limiter forms and phases, watches, fail-closed detection), M5 (removal and disable win over a pin), M8 and M10 (retain committed digest and intent until withdrawal), M9 (persist coordinates before forwarding), the throttle and Host-header contract.
- **PENDING-GATE:** B4 (the published #267 head `0212eac3` still uses a selector, `tool_policy_cluster_test.go:109-122`), M2 (G2 must assert both current route conditions before the backendRef is added), M4 (G4 both exhaustion orders and a second source).
- **PARTIAL M3, D:22.** `52 + 1 + 10 + 6 = 69`. Cap the prefix at 46 and hash the full namespace/name so truncation does not collapse distinct names.
- **PARTIAL M6, D:26-30.** The design dropped the explicit publication barrier. Say *only then add `backendRefs`*, after both status tuples match the configured Gateway, controller and each object's current generation.
- **PARTIAL M7, D:10,16-18.** A pre-creation object cannot predict the server-generated UID; 36 characters is a valid label value. Helm upgrades patch and keep the UID; an administrator's delete and recreate changes it and requires re-approval.

## New findings

- **P0, D:16-18.** A binding UID identifies the object, not uninterrupted enforcement. Admission consumes informer state (`policy_source.go:172-210`), and an in-place weakening and repair keeps the UID, so a label written during either gap can be accepted afterward. Require RBAC to fence Backend writes to reserved writers in publishing namespaces through install and repair; withdraw on authority loss; require fresh attestation after an unfenced gap.
- **P0, D:22,34.** The CREATE/UPDATE reservations leave pre-existing policies untouched. An older same-route limiter can win while the managed policy still reports attached (`binds.rs:1001-1021,1053-1065`). Extend the live conflict check to foreign policies targeting the managed route or rule, by ref or selector; add a pre-existing-policy test.

## Disposition (commit `a2c76d2`)

- M3: a 46-character prefix plus a 10-character hash of the full `<namespace>/<name>`.
- M6: the barrier is explicit in the staging section.
- M7 and P0-1: the approval token is the binding UID plus an operator-kept epoch, bumped whenever a pass finds authority not effective, with routes withdrawn on authority loss. A gap the operator never observes is stated as residue; the install docs require the RBAC fence, and assayd does not check it.
- P0-2: foreign policies targeting the managed route or rule join the conflict check, with an envtest row.

## Round 8 (narrow, on `a2c76d2`): REVISE, edit-level

- **P0:** a timed-out or forbidden read is not observed loss: fail closed and retry with an unreadable reason, epoch unchanged; on confirmed loss withdraw once and remove the token; after recovery persist a fresh epoch before republishing, so a label written during the gap cannot match.
- **P0:** `<uid>-<epoch>` leaves 26 characters: specify a bounded encoding and publish the full token at `ConfigMap/<operator namespace>/assayd-tool-attestation`, `data.token`. `backendWriters` grants no RBAC, so document named `get` access, operator-only mutation, and the unchecked Gateway-namespace Backend write fence, which neither #264 nor #266 documents.
- **P1:** the foreign-policy scope is the Gateway namespace, listed live and unfiltered; 1.8.1's `targetRefs` and `targetSelectors` are namespace-local.
- **P1:** a 10-hex digest can collide: say collision-resistant and refuse a name held by a different Agent UID.
- **P1:** test full-token equality, an unreadable pass preserving the token, confirmed loss invalidating the old one after repair, and same-namespace names that differ only after character 46.

All five are taken in the round-8 edit commit.

## Round 9 (narrow, on `39d634d`): REVISE, edit-level

- **P0:** a restart between withdrawal and clearing the token, followed by an in-place repair, could accept the old approval. Record pending loss and clear the token atomically before withdrawal; retry withdrawal across restarts; persist a fresh epoch before republishing.
- **P0:** "if verification fails" assigned `ToolAdmissionNotEffective` to a timeout; refer to the three outcomes instead.
- **P1:** the RBAC fence sentence contradicted itself; the #79 implementation PR must document it, and assayd does not verify it.
- **P1:** the unreadable-pass mutation predicted an epoch change the design does not make; it now fails on token removal or withdrawal, and a restart-then-same-UID-repair row is added.

All four are taken in the round-9 edit commit.

## Round 10 (narrow, on `902c4ef`): REVISE, edit-level

- **P0:** a repair could clear `lossPending` before an interrupted withdrawal finished. While it is set, withdrawal is finished and verified first, even if authority recovered or is unreadable, and only then one write rotates the epoch and clears it.
- **P0:** deleting the ConfigMap erased the pending marker. A `NotFound` read recreates it with `lossPending: "true"` and no token, and blocks publication.
- **P1:** the operator's ConfigMap RBAC and the planned named `get` must be stated: install RBAC reserves mutation and deletion of the ConfigMap to the operator.

All three are taken verbatim in the round-10 edit commit, which also adds #267's measured `static.port` requirement.

## Round 11 (narrow, on `3f93675`): the round-10 findings are closed; one P0 declined

- **P0, declined:** the operator observes a loss, stops before persisting `lossPending`, and restarts after a same-UID repair, so an old approval still matches. The proposed fix, blocking publication and rotating the token on every start or leader takeover, would invalidate every approval on every restart, upgrade and leader change. The sequence is indistinguishable from a gap the operator never observed, which the design already states as residue with the RBAC fence as the control. The design now names this case as part of that residue and says why rotation on start is not done.
