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

## Gating conformance measurement

**All checks must pass on a real cluster before any code is written.**

### Setup

Two routes to the SAME Backend, with OPPOSITE allowlists:

- Route A: `allowedTools: ["echo_text"]` with `action: Require` — allows echo_text only
- Route B: `allowedTools: ["delete_everything"]` with `action: Require` — allows delete_everything only

Both carry the same local rate limit: `requests: 5, unit: Minutes, key: source.address`.

**Use fresh buckets.** Each test run uses unique source addresses or waits for bucket expiry.

### Staging (B2 fix)

1. Create routes PREPARED (no `backendRefs`)
2. Write policies targeting the routes
3. Wait for policy `Accepted=True/Valid` AND `Attached=True` at current generation
4. Only then add `backendRefs` to routes
5. Verify routes serve

### Authorization checks

| Route | Method | Tool | Expected | Assertion |
|---|---|---|---|---|
| A | `tools/list` | — | `echo_text` present, `delete_everything` absent | List filtering works |
| A | `tools/call` | `echo_text` | Success | Allowed tool executes |
| A | `tools/call` | `delete_everything` | MCP error | Refused tool blocked (NEGATIVE check) |
| B | `tools/list` | — | `delete_everything` present, `echo_text` absent | Opposite filter |
| B | `tools/call` | `delete_everything` | Success | Allowed tool executes |
| B | `tools/call` | `echo_text` | MCP error | Refused tool blocked (NEGATIVE check) |

**Count MCP setup requests** (`initialize`, `notifications/initialized`) separately from tool calls to verify the throttle targets `tools/call` only.

### Rate limit checks

From one stable source (a single Pod) through one proxy:

1. Make 5 successful `tools/call` requests on route A for `echo_text`
2. Make the 6th request — record the actual throttle response
3. Expected: MCP `result.isError` with HTTP 200 (not HTTP 429)
4. Prove route B still works: `tools/call` for `delete_everything` succeeds
5. Prove A2A control still works: an A2A task through the serving listener completes

### Per-route isolation

Route A limiter exhaustion must NOT affect route B or the A2A control, proving the policy is per-route.

### Override check (BLOCKER fix)

If a Gateway- or listener-level policy with `backend.mcp.authorization` or `traffic.rateLimit` exists:
1. Verify it overrides the route-attached policy
2. Operator must detect this and report `ToolPolicyOverridden`

### Fallback path

If route-attached `backend.mcp.authorization` does NOT enforce:
- The fallback field is `spec.policies.mcp.authorization` on the Backend. The vendored 1.8.1 CRD has no `authorization` under `spec.mcp` (its keys are `failureMode`, `prefixMode`, `sessionRouting`, `targets`); `spec.policies.mcp` carries `authentication`, `authorization` and `guardrails`
- **This is the OWNER's decision**, including how it would track revision intent
- Do not pre-decide it; stop and report

**If either authorization or rate-limit check fails, STOP for an owner decision.**

## Test matrix

Each row: behaviour | layer | killing mutation (must change PRODUCT CODE, not fixtures).

### Admission and destination

| Behaviour | Layer | Killing mutation |
|---|---|---|
| Admission binding effective check | envtest | Remove binding validation in startup |
| Backend missing → refused | envtest | Remove existence check in eligibility |
| Backend in wrong namespace → refused | envtest | Remove namespace check |
| Backend unlabelled → refused | envtest | Remove label check |
| Backend unreadable (error) → `ToolBackendUnreadable` | envtest | Remove error handling branch |
| Non-MCP Backend → `ToolBackendNotApproved` | envtest | Remove `spec.mcp` check |
| Backend with `selector` targets → refused | envtest | Allow selector targets |
| Tool hostname reservation enforced | envtest | Remove hostname admission check |

### Staging and status (BLOCKER fixes)

| Behaviour | Layer | Killing mutation |
|---|---|---|
| Route created PREPARED (no backendRefs) | envtest | Create with backendRef |
| Policy written before backendRef added | envtest | Write policy after route published |
| Backend added only after policy `Accepted=True/Valid` | envtest | Skip policy status check |
| Backend added only after policy `Attached=True` | envtest | Skip attachment check |
| Route spec has exactly one parent (tools listener) | envtest | Accept multiple parents |
| Status matched by Gateway, controller, generation | envtest | Match by name only |
| `ResolvedRefs=True` required before Applied | envtest | Ignore ResolvedRefs |
| Intended backendRef verified before Applied | envtest | Accept any backendRef |
| `action: Require` compiled (not Allow) | envtest | Use Allow action |
| Conflicting Gateway policy → `ToolPolicyOverridden` | envtest | Ignore Gateway policies |
| Conflicting listener limiter → `ToolPolicyOverridden` | envtest | Ignore listener policies |

### Revocation and withdrawal

| Behaviour | Layer | Killing mutation |
|---|---|---|
| Backend deleted → route withdrawn | envtest | Remove Backend watch reconcile |
| Backend unlabelled → route withdrawn | envtest | Remove label-loss detection |
| Revocation runs BEFORE early exits | envtest | Move revocation after env-resolution |
| Same-name replacement (UID differs) → withdraw + re-publish | envtest | Remove UID check in status |
| Active material names deleted Backend → withdrawn | envtest | Use only current spec |
| Pinned material names deleted Backend → withdrawn | envtest | Skip pinned material check |
| Withdrawal idempotent (no restart on retry) | envtest | Reset state on each reconcile |
| Equivalent allowlist edit → no restart | envtest | Restart on any status event |
| Wait for route generation before policy change | envtest | Change policy immediately |
| Limiter-only change triggers withdrawal cycle | envtest | In-place limiter update |

### Serving revision selection (MAJOR fix)

| Behaviour | Layer | Killing mutation |
|---|---|---|
| Intent from committed serving route's revision | envtest | Use desired revision |
| Tools withdrawn during route/status mismatch | envtest | Use pre-reconcile status |

### Material and GC

| Behaviour | Layer | Killing mutation |
|---|---|---|
| Tool intent record created (`-tools-0` name) | envtest | Skip record creation |
| Record has format marker annotation | envtest | Omit marker |
| Record verified against full digest | envtest | Skip digest verification |
| Status checksum distinguishes deleted from pre-upgrade | envtest | Use only ConfigMap presence |
| Pre-upgrade absence → emit nothing, `ToolIntentAbsent` | envtest | Treat as loss |
| Lost material → withdrawn, `ToolIntentLost` | envtest | Treat as absence |
| GC sweep accepts `-tools-0` names | envtest | Only accept `-env-N` |

### API validation

| Behaviour | Layer | Killing mutation |
|---|---|---|
| >1 binding refused (XValidation) | admission | Remove maxItems/XValidation |
| Legacy Name-only → `ToolBindingIncomplete` | envtest | Silently ignore |
| Empty allowedTools → refused at admission | admission | Allow empty |
| `requiresApproval: true` → `ToolBindingUnsupported` | envtest | Silently ignore |
| `rateLimitPerMinute` min 1 | admission | Allow 0 |
| `rateLimitPerMinute` max 10000 | admission | Allow unbounded |
| Rendered allowlist expression correct | unit | Change CEL expression (product code) |
| Rendered limiter value correct | unit | Change limiter config (product code) |
| Rendered targetRef correct | unit | Change targetRef group/kind (product code) |

### Teardown

| Behaviour | Layer | Killing mutation |
|---|---|---|
| Route deleted first, before policy | envtest | Reverse deletion order |
| Live absence verified before policy delete | envtest | Delete without verification |
| Absent CRD on gateway-free install → skip | envtest | Treat as read error |
| Failed read → retry (not wedge) | envtest | Treat as absent |
| Cleanup runs with gateway disabled | envtest | Skip cleanup when disabled |
| Cleanup runs with run-namespace gone | envtest | Require run-namespace |

### E2E

| Behaviour | Layer | Killing mutation |
|---|---|---|
| Allowlist via operator's route | e2e | Rendered allowlist expression (product code) |
| Rate-limit boundary with A2A control | e2e | Limiter config (product code) |
| Isolation: second Agent's route on same Backend | e2e | Use shared policy (product code) |
| Test uses `requireGateway()` or alias | e2e | Hardcoded namespace |
| Unmanaged-writer positive control preserved | e2e | Remove writer test |

## Work estimate

- **Size:** M (medium)
- **PRs:** ~3-4
  1. #176 admission rules (prerequisite): Backend reservation, label reservation, hostname reservation, binding check
  2. API + revision projection + material: `spec.tools` validation, digest fields, intent records
  3. Route/policy emission + status: staging, revocation, status matching
  4. E2E migration + conformance: test updates, gate measurements
