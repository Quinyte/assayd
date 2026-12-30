# Design 02 A94 implementation review — PR #428 (2026-12-30)

- **Scope:** PR #428 at `85f98ebdfcca86c1ad24d6a346e24c93d6bbfc1c`, the Pod start diagnostics of A94 (#411).
- **Independent critic:** a separate GPT/Codex-family review of the implementation. The reported verdict was **REVISE**. This is the implementer's record of the finding and local verification, not a new independent review or a PASS verdict.

## MAJOR — A serving revision's Pod diagnosis disappears under an auth hold

`internal/controller/agent_controller.go:1410–1421`: the I1 rollout arm writes a literal serving message instead of using `servingMessage`. If a new available candidate is held by uncompilable auth input while one replica of the active revision cannot start, A94's diagnosis is absent.

Reproducing the full reconcile in envtest showed why changing the literal alone is insufficient: the subsequent gateway aggregation (`withholdReady`) replaces the entire Ready message. Design 03 §3.3.1 requires `Ready=False/AuthInputAbsent` and phase Degraded in that case; neither should be changed. The fix applies `servingMessage` in the I1 arm and preserves just the A94 suffix when gateway aggregation replaces an otherwise-True Ready message. The auth reason and its original explanation still lead; promotion, routing, the auth policy, phase and other conditions are unchanged.

The regression extends `TestEveryServingMessageSaysWhyAReplicaDoesNotComeUp` to the real reconciler's I1 path with a served revision and a held candidate. It checks the original Ready status/reason and exact message, addition of one diagnosis only while a serving replica is unavailable, no status churn on retry, clearing of the diagnosis with recovery, and continued hold of the candidate. The original controller failed at the missing suffix.

**Mutation checks (Kubernetes 1.36.2 envtest API server):** independently restoring the literal in the I1 arm, discarding the suffix at gateway aggregation, and replacing the auth explanation instead of appending to it each compiled and failed the auth-hold row at the expected message assertion. Restored controller source from backup and byte-compared it before deleting the backup. Envtest uses a real API server but no kubelet; these are simulated Pod/Deployment status transitions, not a real-cluster Pod lifecycle claim.

Independent re-review and full CI of the resulting head remain owed.

## Follow-up independent review of `0fac76bf2eb8aa300fabd0d12712d9f8b55c1e14`

The fresh independent review returned **REVISE**, reporting two MAJORs and one MINOR below. The implementer reproduced each against the exact reviewed head. No independent PASS is claimed.

### MAJOR — A name-resolved candidate can omit the A94 window

`internal/controller/agent_controller.go:1014, 2421`, `internal/controller/podcause.go:328`. The label-selected sweep can omit a desired Deployment that the name-based convergence path nevertheless validates by its existing provenance rules. Without template/stamp drift, convergence made no write, and promotion could use a count from before the window was installed.

The window-only write is now shared by the sweep and that already-validated fallback. An admitted pin still resolves through the same retained set; a missing ownership label does not make an inadmissible pin admissible. The window-only refusal behavior is unchanged, and a real template repair still reports a refused write as before.

Envtest reproduced premature promotion before the fix and the lack of a window-write attempt on the refusal row. The new regression covers both missing discovery labels separately, checks the original template and metadata remain unchanged, confirms two passes cannot promote on the stale count, then supplies a count from the new generation and observes promotion. On an intentionally refused window-only write, the existing A94 exception still allows promotion.

### MAJOR — One live Deployment must supply both provenance and availability

`internal/controller/podcause.go:361`. The new A94 live-read promotion guard read the generation/availability from the fresh object, but the expected Agent UID and full revision digest had been checked against the earlier cached object. A disagreement between those views could approve a count supplied by the wrong object. This is a gap at the A94 fresh-read boundary, not a change to the existing shared availability predicate or the ownership model.

The fresh read now checks both identity marks against the expected revision before accepting its count. Two full-reconcile envtest overlays independently reproduce and pin the mismatches. The gate continues to hold the current active revision; missing/read-error behavior and generation/availability requirements stay unchanged.

### MINOR — The upgrade snapshot could discount a concurrent spec change

`hack/upgrade-test.sh:1104,1293,2070` and the shared 0.8 workload snapshot. Subtracting one generation for the expected window write did not establish that the same write changed nothing else. The mocked existing 0.9 unchanged check incorrectly passed a simultaneous replicas change before the fix.

The three snapshots now compare Deployment UID and the adjusted generation plus the sorted normalized Deployment spec with only `minReadySeconds` excluded. The existing window-presence witness remains required. Mocked 0.8, 0.9 and 0.10 paths check a window-only update is accepted and an unrelated spec change in the same generation is rejected. No real-cluster upgrade was run locally.

### Verification

The added controller tests run the full reconcile against Kubernetes 1.36.2 envtest (the API server is real but the Deployment/Pod status is injected). Restoring the original window fallback behavior, removing either fresh identity mark, turning the window-only refusal into a rejected converge, and dropping the spec from the upgrade snapshot each failed at the expected assertion. Both discovery-label fallback arms are individually mutation-checked. Mutated files were restored from backup, byte-compared, and the final source retested. Full CI and fresh independent review of the resulting head remain owed.

## Follow-up independent review of `72a92dfc517a6b974de563751600e166560d2854`

**Verdict: REVISE** on one MAJOR. The implementer reproduced it against the exact reviewed head. No independent PASS is claimed.

### MAJOR — The fresh availability count can still be about a windowless Deployment

`internal/controller/podcause.go:366–381`. The fresh-read guard checked identity, generation and count, but did not check the persisted readiness window itself. The cached and live views can differ; a successful window update can also be changed by admission. The initial code promoted in both cases, even though the full live object's generation and count were current.

The fresh read now requires the actual ten-second window except when this reconcile received a genuine API rejection of the window-only update for the same Deployment UID and generation. The exception remains local to the pass, and a later write to that object supersedes it. No other revision's refusal or earlier pass's refusal excuses a missing window. A live disagreement holds promotion and schedules a retry, preserving the old active revision and existing conditions/reasons. The A94 exception for an intentionally rejected window-only write, pin resolution and ordinary template-repair refusal semantics are unchanged.

The full-reconcile envtest regressions exercise stale live window absence, an accepted write whose mutation is forwarded to the actual API server, recovery only after a post-repair count, the bona fide refusal exception, and refusal mismatches (object, generation, another revision). They also cover a prior-pass refusal followed by an accepted-but-erased write and same-pass supersession of a refusal by a later accepted write through both name fallback and combined template convergence. The initial implementation failed the live-window and accepted-write rows, and the refusal-mismatch rows. No real kubelet or cluster promotion is implied by these injected status transitions.

**Mutation evidence:** independently removing the live-window guard, treating an accepted write as a refusal, ignoring the refusal's object or generation, omitting the bona fide exception, keeping stale refusal evidence across either later write, or dropping the retry each compiled and failed at the expected semantic assertion (eight killed). Both modified controller files were restored from backup and byte-compared. Full CI and fresh independent review remain owed.

## Follow-up independent review of `70dfe740056f372f5e35f1b7b0698653f21fc853`

**Verdict: REVISE** on one MAJOR. The implementer reproduced this against the exact reviewed head. No independent PASS is claimed.

### MAJOR — A candidate's eval can use a count from before its readiness-window write

`internal/controller/evalcontroller.go:258`, `internal/controller/sendpredicates.go:224–237`. A candidate can retain its card when the readiness window is written and the Deployment controller has yet to observe that new generation. The evaluator's cached availability predicate did not distinguish the count from before the write. Full-reconcile envtest reproduced sending the first eval case and sending a second case in an already-started run in this state.

The evaluator now uses the uncached availability predicate and requires the observed Deployment generation to cover the live generation. Identity (Agent UID and full revision digest), generation and available count come from the same live object. A lagged or missing count pauses; missing objects pause and read errors still return errors. The Agent reconciler's ordinary serving-availability read and its separate strict promotion/window-refusal guard are unchanged. No case-claim, gate/auth or route semantics are changed.

**Deliberate limit and owner-design question:** A94 §4 says that if the window-only write is refused the revision is not held to the window, and only the log records that refusal. The evaluator is a separate reconciler: it has no current-pass refusal proof, and the Agent reconciler's pass-local evidence is not shared. The evaluator therefore still accepts a settled available count from a windowless Deployment, including the bona fide refusal case pinned by the regression. It cannot tell that from unexplained removal or admission mutation of the window; this change does **not** prevent the evaluator from sending in those settled-windowless cases. Making that distinction would require a durable, trustworthy refusal record or a changed controller authority boundary, not approved by A94 (which adds no status field/condition and says only the log records refusal). That is a question for the owner before extending the send gate, not a silent schema change or evaluator write in this PR. The Agent's promotion guard continues to require its own genuine matching refusal evidence.

The new regressions exercise run start and resume with the actual API server and the existing A2A stub (no real kubelet), recovery after a count covering the new generation, independent live-reader overlays for identity, generation, available count, absence and API error, and the allowed refusal path through eval and promotion. The baseline stale-count rows sent too early, and the baseline cached reader ignored the live overlays.

**Mutation evidence:** removing settled-generation validation, reading from the cached client, removing either identity mark, and making the evaluator unconditionally require the persisted window each independently compiled and failed the expected full-reconcile assertion (five killed). The modified controller files were restored from backup and byte-compared. Full CI and independent review of the resulting head remain owed.

## Follow-up independent review of `7dfa5430ba6264ef10315dbd563da92e84c1e18d`

The fifth reviewer ran the targeted envtest cases on this exact head and killed the settled-generation mutation. It reported one remaining in-scope documentation MINOR.

### MINOR — User-facing readiness wording omits the window exception and rounding

`docs/compatibility.md:41`, `CHANGELOG.md:22` and `docs/troubleshooting.md:91` overstate A94 §4: the normal readiness window does not apply when the API server refuses the window-only write, and a Pod exiting near the 9–10 second boundary can fall on either side of the count. The three pages now describe the expected window, genuine logged refusal and the whole-second rounding limit. No controller behavior or design policy changes.
