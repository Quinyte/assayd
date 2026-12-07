# Design 30 — tool policy evidence and test matrix (2026-12)

Companion to `docs/designs/30-native-tool-policy.md`. Evidence claims and the full test matrix live here to keep the design itself to one page.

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

## Pre-code gate

The gate measurement runs on branch `ws2b-tool-policy-gate` and writes `docs/research/tool-policy-gate-agw-1.8.1-2026-12.md`. It confirms:

- **G1**: Isolation via `action: Require` — opposite allowlists on two routes; each route's allowlist blocks the other's tools.
- **G2**: Backendless staging status — a PREPARED route (no `backendRefs`) shows `Accepted=True`, `ResolvedRefs=True` at current generation; the policy shows `Attached=True`.
- **G3**: Inherited Allow can't widen Require — a Gateway-level Allow does not let tools through that the route-level Require blocks. MCP Override rejected by CRD validation.
- **G4**: Throttle response — fresh buckets, five successes then a throttle on BOTH routes, in both exhaustion orders, and from a second source.
- **G5**: Traffic Override — a Gateway-level traffic policy with Override changes the limiter while the route policy stays attached.

Detection and withdrawal (operator conditions) move to post-code tests.

**If any gate check fails, STOP for an owner decision.**

## Test matrix

Each row: behaviour | layer | killing mutation (must change PRODUCT CODE, not fixtures).

### Admission and destination

| Behaviour | Layer | Killing mutation |
|---|---|---|
| Admission policy AND binding live-read on every pass | envtest | Read only at startup |
| Policy CEL covers create/update of agentgatewaybackends | envtest | Accept any CEL |
| No-op policy rejected | envtest | Accept policy by name only |
| Withdraw if authority lost | envtest | Continue publishing |
| Backend missing → refused | envtest | Remove existence check |
| Backend in wrong namespace → refused | envtest | Remove namespace check |
| Backend unlabelled → refused | envtest | Remove label check |
| Backend unreadable → `ToolBackendUnreadable` | envtest | Remove error handling |
| Non-MCP Backend → `ToolBackendNotApproved` | envtest | Remove `spec.mcp` check |
| Backend with `selector` → refused | envtest | Allow selector |
| Backend with `backendRef` → refused | envtest | Allow backendRef |
| Backend with >1 static target → refused | envtest | Allow multiple targets |
| Tool hostname >253 chars → refused | envtest | Allow any length |
| Tool hostname reservation on old object | envtest | Check new only |
| Tool hostname reservation on new object | envtest | Check old only |
| Managed route/policy name reservation | envtest | No reservation |
| UID verified before write | envtest | Skip UID check |
| Drifted policy → withdraw | envtest | Ignore drift |

### Staging and status

| Behaviour | Layer | Killing mutation |
|---|---|---|
| Route created PREPARED (no backendRefs) | envtest | Create with backendRef |
| Policy written before backendRef added | envtest | Write policy after route published |
| Require BOTH `Accepted=True` AND `ResolvedRefs=True` | envtest | Accept one alone |
| Backend added only after policy `Attached=True` | envtest | Skip attachment check |
| Status matched by Gateway, controller, generation | envtest | Match by name only |
| `action: Require` compiled (not Allow) | envtest | Use Allow action |
| ListenerSets disallowed (refuse to publish) | envtest | Allow ListenerSets |
| Conflicting Gateway limiter → `ToolPolicyOverridden` | envtest | Ignore Gateway policies |
| Fail closed on unreadable Gateway/policies | envtest | Fail open |

### Revocation and withdrawal

| Behaviour | Layer | Killing mutation |
|---|---|---|
| Index PUBLISHED Backend from route/status | envtest | Use only current spec |
| Retain intent until withdrawal | envtest | Clear on spec change |
| Revocation runs BEFORE early exits | envtest | Move after env-resolution |
| Backend deleted → route withdrawn | envtest | Remove Backend watch |
| Backend unlabelled → route withdrawn | envtest | Remove label-loss detection |
| Withdrawal idempotent (no restart on retry) | envtest | Reset state on retry |
| Equivalent allowlist edit → no restart | envtest | Restart on any event |
| Require observedGeneration at stripped gen | envtest | Accept any generation |
| Require no backendRef in status before policy change | envtest | Change policy immediately |
| Or require live absence | envtest | Accept NotFound only |
| Restart mid-withdrawal → continues | envtest | Restart from beginning |
| Equivalent spec edit → no withdrawal | envtest | Withdraw on every edit |
| Steady-state withdrawal (binding removed) | envtest | Keep route serving |
| Steady-state withdrawal (gateway disabled) | envtest | Keep route serving |

### Serving revision selection

| Behaviour | Layer | Killing mutation |
|---|---|---|
| Intent from committed serving route's revision | envtest | Use desired revision |
| Tools withdrawn during route/status mismatch | envtest | Use pre-reconcile status |

### Material and GC

| Behaviour | Layer | Killing mutation |
|---|---|---|
| Tool intent record created (`-tools-0` name) | envtest | Skip record creation |
| ConfigMap-specific branch in GC predicate | envtest | Reuse `-env-N` branch |
| Authoritative checksum in status (keyed by digest) | envtest | Use ConfigMap only |
| ConfigMap annotation verifies contents | envtest | Skip content verification |
| Read-back before publication | envtest | Publish without read-back |
| Refuse if read-back lacks marker | envtest | Publish anyway |
| Both sweeps keep retained records | envtest | Sweep all |
| Both sweeps remove retired ones | envtest | Keep all |
| Pre-upgrade absence → `ToolIntentAbsent` | envtest | Treat as loss |
| Lost material → `ToolIntentLost` | envtest | Treat as absence |

### Digest projection

| Behaviour | Layer | Killing mutation |
|---|---|---|
| backendRef.name in digest | unit | Omit from projection |
| sorted allowedTools in digest | unit | Omit or unsorted |
| rateLimitPerMinute in digest | unit | Omit from projection |
| Per-field mutation tests | unit | No mutations |

### API validation

| Behaviour | Layer | Killing mutation |
|---|---|---|
| >1 binding refused (XValidation) | admission | Remove validation |
| Legacy Name-only → `ToolBindingIncomplete` | envtest | Silently ignore |
| Empty allowedTools → refused | admission | Allow empty |
| `requiresApproval: true` → `ToolBindingUnsupported` | envtest | Silently ignore |
| `rateLimitPerMinute` min 1 | admission | Allow 0 |
| `rateLimitPerMinute` max 10000 | admission | Allow unbounded |
| CEL string ≤16384 chars | admission | No limit |
| Rendered allowlist expression correct | unit | Change CEL (product code) |
| Rendered limiter uses `traffic.rateLimit.conditional[].policy.local` | unit | Use wrong field |
| Rendered limiter uses `source.address` | unit | Use wrong key |

### Teardown

| Behaviour | Layer | Killing mutation |
|---|---|---|
| Route deleted first, before policy | envtest | Reverse order |
| Live absence verified before policy delete | envtest | Delete without verification |
| Absent CRD → skip cleanup | envtest | Treat as read error |
| Failed read → retry | envtest | Treat as absent |
| Cleanup with gateway disabled | envtest | Skip cleanup |
| Cleanup with run-namespace gone | envtest | Require run-namespace |

### Harness and E2E

| Behaviour | Layer | Killing mutation |
|---|---|---|
| `hack/e2e.sh` tools listener `from: Same` | e2e | Separate namespace |
| Unmanaged-writer positive control | e2e | Remove writer test |
| `requireGateway()` or alias in tests | e2e | Hardcoded namespace |
| Allowlist via operator's route | e2e | Rendered expression (product code) |
| Rate-limit boundary | e2e | Limiter config (product code) |

## Work estimate

- **Size:** M (medium)
- **PRs:** ~3-4
  1. #176 admission rules (prerequisite): Backend reservation, label reservation
  2. #79 admission: hostname reservation, managed route/policy reservation
  3. API + revision projection + material: `spec.tools` validation, digest fields, intent records
  4. Route/policy emission + status + tests: staging, revocation, e2e migration
