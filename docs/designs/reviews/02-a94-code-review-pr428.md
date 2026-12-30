# Design 02 A94 implementation review — PR #428 (2026-12-30)

- **Scope:** PR #428 at `85f98ebdfcca86c1ad24d6a346e24c93d6bbfc1c`, the Pod start diagnostics of A94 (#411).
- **Independent critic:** a separate GPT/Codex-family review of the implementation. The reported verdict was **REVISE**. This is the implementer's record of the finding and local verification, not a new independent review or a PASS verdict.

## MAJOR — A serving revision's Pod diagnosis disappears under an auth hold

`internal/controller/agent_controller.go:1410–1421`: the I1 rollout arm writes a literal serving message instead of using `servingMessage`. If a new available candidate is held by uncompilable auth input while one replica of the active revision cannot start, A94's diagnosis is absent.

Reproducing the full reconcile in envtest showed why changing the literal alone is insufficient: the subsequent gateway aggregation (`withholdReady`) replaces the entire Ready message. Design 03 §3.3.1 requires `Ready=False/AuthInputAbsent` and phase Degraded in that case; neither should be changed. The fix applies `servingMessage` in the I1 arm and preserves just the A94 suffix when gateway aggregation replaces an otherwise-True Ready message. The auth reason and its original explanation still lead; promotion, routing, the auth policy, phase and other conditions are unchanged.

The regression extends `TestEveryServingMessageSaysWhyAReplicaDoesNotComeUp` to the real reconciler's I1 path with a served revision and a held candidate. It checks the original Ready status/reason and exact message, addition of one diagnosis only while a serving replica is unavailable, no status churn on retry, clearing of the diagnosis with recovery, and continued hold of the candidate. The original controller failed at the missing suffix.

**Mutation checks (Kubernetes 1.36.2 envtest API server):** independently restoring the literal in the I1 arm, discarding the suffix at gateway aggregation, and replacing the auth explanation instead of appending to it each compiled and failed the auth-hold row at the expected message assertion. Restored controller source from backup and byte-compared it before deleting the backup. Envtest uses a real API server but no kubelet; these are simulated Pod/Deployment status transitions, not a real-cluster Pod lifecycle claim.

Independent re-review and full CI of the resulting head remain owed.
