# Design 30 — tool policy evidence and test matrix (2026-12)

Companion to `docs/designs/30-native-tool-policy.md`. Evidence claims and the full test matrix live here to keep the design itself to one page.

## v0.6 Backend shape

ONE measured shape only: one literal-host `static` Streamable HTTP target, `sessionRouting: Stateless`. The gate (#267) measures exactly this shape.

## CRD validation evidence

Extracted from `test/conformance/testdata/agentgateway-crds-1.8.1.tgz`:

| Claim | Rule | Permits |
|---|---|---|
| `backend.mcp` on HTTPRoute target | `backend.mcp may not be used with a Service target` | Non-Service targets |
| `traffic` on HTTPRoute target | `the 'traffic' field can only target a Gateway, ListenerSet, GRPCRoute, HTTPRoute, or InferencePool` | HTTPRoute |
| `backend` + `traffic` together | No rule forbids it | Permitted |
| `action: Require` | CRD enum `["Allow","Deny","Require"]` | Supported for cumulative membership |
| `strategy.inheritance` | Only on traffic-only policies | MCP auth cannot inherit Override |
| CEL string max length | `maxLength: 16384` | Bounds membership expression |
| `sessionRouting` | Enum `["Stateless","Stateful"]`, default Stateful | Must specify Stateless |

## Pre-code gate (#267)

PR #267 measures the v0.6 shape (literal-host static Streamable HTTP, `sessionRouting: Stateless`):

- **G1**: Isolation via `action: Require` — opposite allowlists on two routes; each route's allowlist blocks the other's tools.
- **G2**: Backendless staging — a PREPARED route (no `backendRefs`) shows route `Accepted=True` reason `Accepted` AND `ResolvedRefs=True` at current generation; the policy shows `Accepted=True/Valid` plus `Attached=True`. (Rework asserts the route's two current conditions.)
- **G3**: Inherited Allow can't widen Require — a Gateway-level Allow does not let tools through that the route-level Require blocks.
- **G4**: Throttle — fresh buckets, five successes then a sixth throttle on BOTH routes, in both exhaustion orders, plus a second source.
- **G5**: Traffic Override — a Gateway-level traffic policy with Override changes the limiter while the route policy stays attached.

**Throttle contract:** HTTP 200 with MCP `result.isError: true` and rate-limit text, not 429.

**If any gate check fails, STOP for an owner decision.**

## Test matrix

Each row: behaviour | layer | killing mutation (must change PRODUCT CODE, not fixtures).

### Admission and destination

| Behaviour | Layer | Killing mutation |
|---|---|---|
| Exact policy AND binding verified (not just name) | envtest | Accept by name only |
| No `matchResources` narrowing on binding | envtest | Accept narrowed binding |
| Verify writer-validation expression | envtest | Skip expression check |
| Verify #79 reservations | envtest | Skip reservation check |
| Recheck after authority change | envtest | Check only at startup |
| Approval label must equal the full published token (`<binding UID>-<epoch>`) | envtest | Compare the UID part only (an approval with any epoch publishes) |
| An UNREADABLE binding (Forbidden, timeout) keeps the token, withdraws nothing, publishes nothing new, reports `ToolAdmissionUnverifiable` | envtest | Treat an unreadable binding as loss (the token is removed and published routes are withdrawn) |
| OBSERVED loss withdraws published routes and removes the token; after repair a fresh epoch is written before the token is published, and the old approval reads `ToolBackendNotReattested` | envtest | Republish the old epoch after repair (the old approval still publishes) |
| Operator restart after `lossPending` is written but before withdrawal finishes, then an in-place repair keeping the binding UID: withdrawal completes and the old approval stays `ToolBackendNotReattested` | envtest | Write `lossPending` after withdrawal instead of before (the restarted operator republishes the old token) |
| A pre-existing foreign policy targeting the managed route with a local limiter blocks publication (`ToolPolicyOverridden`) | envtest | Match only Gateway-level policies (the foreign route policy is ignored) |
| A Gateway-level MCP `Allow` policy on the `tools` listener is reported as `ToolPolicyNarrowed`, and the route is not withdrawn | envtest | Skip `backend.mcp.authorization` policies in the conflict list (no report) |
| Two Agents in the SAME namespace whose names differ only after character 46 get distinct managed names | unit | Hash `<namespace>/<truncated name>` instead of the full name |
| A managed name held by an object with a different Agent UID is refused (`ToolNameCollision`) and never adopted | envtest | Skip the UID check on the existing object |
| Backend missing → refused | envtest | Remove existence check |
| Backend in wrong namespace → refused | envtest | Remove namespace check |
| Backend unlabelled → refused | envtest | Remove label check |
| Non-MCP Backend → `ToolBackendNotApproved` | envtest | Remove `spec.mcp` check |
| `selector` target → refused | envtest | Allow selector |
| `backendRef` target → refused | envtest | Allow backendRef |
| >1 static target → refused | envtest | Allow multiple |
| `sessionRouting: Stateful` → refused | envtest | Allow Stateful |
| Tool hostname >253 chars → refused | envtest | Allow any length |
| Collision-safe naming (ns-hash suffix) | envtest | Use agent name only |
| Policy `targetSelectors` reserved | envtest | Reserve only `targetRefs` |
| UID verified before write | envtest | Skip UID check |
| Drifted policy → withdraw | envtest | Ignore drift |

### Staging and status

| Behaviour | Layer | Killing mutation |
|---|---|---|
| Route created PREPARED (no backendRefs) | envtest | Create with backendRef |
| Route `Accepted=True` reason `Accepted` (not `Valid`) | envtest | Accept reason `Valid` |
| Route `ResolvedRefs=True` required | envtest | Skip ResolvedRefs |
| Sole `tools` parent verified from live spec | envtest | Accept multiple parents |
| Policy `Accepted=True` reason `Valid` | envtest | Accept other reasons |
| Policy `Attached=True` required | envtest | Skip attachment check |
| Refuse `PartiallyValid` | envtest | Accept PartiallyValid |
| Status matched by Gateway, controller, generation | envtest | Match by name only |
| `ToolPolicyApplied=True` only after Backend confirmed in live spec; `False` with its reason before | envtest | Report `True` before confirmation |
| `action: Require` compiled | envtest | Use Allow action |
| ListenerSets disallowed | envtest | Allow ListenerSets |

### Limiter override detection

| Behaviour | Layer | Killing mutation |
|---|---|---|
| Reuse Gateway target matcher | envtest | Separate implementation |
| Include unconditional local limits | envtest | Check conditional only |
| Include conditional local limits | envtest | Check unconditional only |
| Check unset phase | envtest | Require explicit phase |
| Check `PostRouting` phase | envtest | Skip PostRouting |
| Requeue on Gateway label change | envtest | Watch policies only |
| Requeue on listener change | envtest | Watch policies only |
| Withdraw on POTENTIAL conflict | envtest | Require proven conflict |
| `ToolPolicyUnverifiable` for unreadable config | envtest | Use `ToolPolicyOverridden` |
| `ToolPolicyOverridden` for proven override | envtest | Use `ToolPolicyUnverifiable` |

### Revocation and withdrawal

| Behaviour | Layer | Killing mutation |
|---|---|---|
| Spec change precedence: cleared binding withdraws | envtest | Honour committed intent |
| Spec change precedence: disabled gateway withdraws | envtest | Honour committed intent |
| Pin with cleared binding stays withdrawn | envtest | Publish from pin |
| Index PUBLISHED Backend from live spec/status | envtest | Use only current spec |
| Retain intent until withdrawal | envtest | Clear on spec change |
| Revocation runs BEFORE early exits | envtest | Move after env-resolution |
| Withdrawal: live stripped spec required | envtest | Accept any spec |
| Withdrawal: conditions AT that generation | envtest | Accept any generation |
| Or withdrawal: live absence | envtest | Require stripped spec |
| Neither proves proxy withdrawal (documented) | — | — |
| Withdrawal idempotent | envtest | Restart on retry |
| Restart mid-withdrawal continues | envtest | Restart from beginning |
| Equivalent spec edit: no restart | envtest | Restart on every edit |
| Steady-state: binding removed → withdrawn | envtest | Keep route |
| Steady-state: gateway disabled → withdrawn | envtest | Keep route |

### Publication coordinates

| Behaviour | Layer | Killing mutation |
|---|---|---|
| Coordinates persisted before forwarding | envtest | Persist after forwarding |
| Coordinates include namespace, names, UIDs | envtest | Omit field |
| Cleanup works when gateway disabled | envtest | Require enabled |
| Cleanup works after gateway.namespace change | envtest | Use current config |

### Serving revision selection

| Behaviour | Layer | Killing mutation |
|---|---|---|
| Intent from committed serving route's revision | envtest | Use desired revision |
| Tools withdrawn during mismatch | envtest | Use pre-reconcile status |

### Material and GC

| Behaviour | Layer | Killing mutation |
|---|---|---|
| ConfigMap-specific branch in GC predicate | envtest | Reuse `-env-N` branch |
| Authoritative checksum in status keyed by digest | envtest | Use ConfigMap only |
| ConfigMap annotation verifies contents | envtest | Skip verification |
| Read-back before publication | envtest | Publish without read-back |
| Refuse if read-back lacks marker | envtest | Publish anyway |
| Keep verified serving digest until withdrawal | envtest | Follow active/candidate only |
| Keep published intent until withdrawal | envtest | Sweep with revision |
| Prune status markers with retired material | envtest | Keep indefinitely |

### Digest projection

| Behaviour | Layer | Killing mutation |
|---|---|---|
| `backendRef.name` in digest | unit | Omit |
| sorted `allowedTools` in digest | unit | Omit or unsort |
| `rateLimitPerMinute` in digest | unit | Omit |

### API validation

| Behaviour | Layer | Killing mutation |
|---|---|---|
| >1 binding refused | admission | Remove validation |
| Legacy Name-only → `ToolBindingIncomplete` | envtest | Silently ignore |
| Empty `allowedTools` → refused | admission | Allow empty |
| `requiresApproval: true` → `ToolBindingUnsupported` | envtest | Silently ignore |
| `rateLimitPerMinute` min 1 | admission | Allow 0 |
| `rateLimitPerMinute` max 10000 | admission | Allow unbounded |
| CEL string ≤16384 chars | admission | No limit |
| Rendered limiter uses `traffic.rateLimit.conditional[].policy.local` | unit | Use wrong field |
| Rendered limiter uses `source.address` | unit | Use wrong key |

### Teardown

| Behaviour | Layer | Killing mutation |
|---|---|---|
| Route deleted first | envtest | Reverse order |
| Live absence verified before policy delete | envtest | Delete without verification |
| Absent CRD → skip | envtest | Treat as read error |
| Failed read → retry | envtest | Treat as absent |

### E2E

| Behaviour | Layer | Killing mutation |
|---|---|---|
| Allowlist via operator's route | e2e | Rendered expression (product code) |
| Rate-limit boundary (G4 shape) | e2e | Limiter config (product code) |

## Work estimate

- **Size:** M (narrowed to one Backend shape)
- **PRs:** ~3-4
  1. #176 admission rules (prerequisite): Backend reservation, label reservation
  2. #79 admission: hostname reservation, managed route/policy reservation, re-attestation
  3. API + revision projection + material: `spec.tools` validation, digest fields, intent records
  4. Route/policy emission + status + tests: staging, revocation, e2e migration
