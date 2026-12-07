# Design 30 — tool policy evidence and test matrix (2026-12)

Companion to `docs/designs/30-native-tool-policy.md`. Evidence claims and the full test matrix live here to keep the design itself to one page.

## CRD validation evidence

Extracted from `test/conformance/testdata/agentgateway-crds-1.8.1.tgz`:

| Claim | Rule | Permits |
|---|---|---|
| `backend.mcp` on HTTPRoute target | `backend.mcp may not be used with a Service target` | Non-Service targets |
| `traffic` on HTTPRoute target | `the 'traffic' field can only target a Gateway, ListenerSet, GRPCRoute, HTTPRoute, or InferencePool` | HTTPRoute |
| `backend` + `traffic` together | No rule forbids it | Permitted |

## Gating conformance measurement

**All three checks must pass on a real cluster before any code is written.**

### Setup

Two routes to the SAME Backend, with OPPOSITE allowlists:

- Route A: `allowedTools: ["echo_text"]` — allows echo_text, refuses delete_everything
- Route B: `allowedTools: ["delete_everything"]` — allows delete_everything, refuses echo_text

Both carry the same local rate limit: `requests: 5, unit: Minutes, key: source.address`.

### Authorization checks

| Route | Method | Tool | Expected | Assertion |
|---|---|---|---|---|
| A | `tools/list` | — | `echo_text` present, `delete_everything` absent | List filtering works |
| A | `tools/call` | `echo_text` | Success | Allowed tool executes |
| A | `tools/call` | `delete_everything` | MCP error | Refused tool blocked |
| B | `tools/list` | — | `delete_everything` present, `echo_text` absent | Opposite filter |
| B | `tools/call` | `delete_everything` | Success | Allowed tool executes |
| B | `tools/call` | `echo_text` | MCP error | Refused tool blocked |

### Rate limit checks

From one stable source (a single Pod) through one proxy:

1. Exhaust route A: 6 rapid `tools/call` requests for `echo_text`
2. Record the actual throttle response (expected: MCP `result.isError` with HTTP 200, not 429)
3. Prove route B still works: `tools/call` for `delete_everything` succeeds
4. Prove A2A control still works: an A2A task through the serving listener completes

### Per-route isolation

The route A limiter exhaustion must NOT affect route B or the A2A control, proving the policy is per-route, not shared.

### Fallback path

If route-attached `backend.mcp.authorization` does NOT enforce, use admin per-Agent Backends with `spec.mcp.authorization` inline. A `backendWriter` provisions the Backend. The route-attached `traffic.rateLimit` is retained and re-measured.

**If either authorization or rate-limit check fails, STOP for an owner decision.**

## Test matrix

Each row: behaviour | layer | killing mutation (must change product code, not fixtures).

### Destination authority

| Behaviour | Layer | Killing mutation |
|---|---|---|
| Backend missing → refused | envtest | Remove existence check in eligibility |
| Backend in wrong namespace → refused | envtest | Remove namespace check |
| Backend unlabelled → refused | envtest | Remove label check |
| Backend unreadable (error) → `ToolBackendUnreadable` | envtest | Remove error handling branch |
| Admission blocks non-allowlisted Backend writer | envtest | Remove admission rule |
| Admission blocks opt-in label by non-writer | envtest | Remove label reservation |

### Revocation

| Behaviour | Layer | Killing mutation |
|---|---|---|
| Backend deleted → route withdrawn | envtest | Remove Backend watch reconcile |
| Backend unlabelled → route withdrawn | envtest | Remove label-loss detection |
| Same-name replacement (UID differs) → withdraw + re-publish | envtest | Remove UID check in status |
| Active material names deleted Backend → withdrawn | envtest | Use only current spec, not material |
| Pinned material names deleted Backend → withdrawn | envtest | Skip pinned material check |
| Live recheck on every pass | envtest | Cache eligibility across passes |

### Publication order

| Behaviour | Layer | Killing mutation |
|---|---|---|
| Route created PREPARED (no backendRefs) | envtest | Create with backendRef |
| Backend added only after policy `Accepted=True/Valid` | envtest | Skip policy status check |
| Backend added only after policy `Attached=True` | envtest | Skip attachment check |
| Allowlist change → withdraw, update, re-publish | envtest | In-place update |
| Backend change → withdraw, update, re-publish | envtest | In-place update |

### Revision intent

| Behaviour | Layer | Killing mutation |
|---|---|---|
| `backendRef.name` in revision digest | unit | Remove field from projection |
| `allowedTools` in revision digest | unit | Remove field from projection |
| `rateLimitPerMinute` in revision digest | unit | Remove field from projection |
| `ASSAYD_TOOL_HOST` from intent, not live eligibility | envtest | Render from live check |
| Empty `allowedTools` → refused at admission | admission | Remove validation |
| `requiresApproval: true` → condition, not silent | envtest | Silently ignore field |

### Material

| Behaviour | Layer | Killing mutation |
|---|---|---|
| Tool intent immutable record created | envtest | Skip record creation |
| Record verified against full digest | envtest | Skip digest verification |
| Pre-upgrade absence → emit nothing, report reason | envtest | Treat as loss |
| Lost material → withdrawn, reported | envtest | Treat as absence |
| Select by `status.activeRevision`, not spec | envtest | Use spec.release.targetRevisionDigest |
| Held candidate sees old policy | envtest | Apply candidate's intent |

### Route identity and teardown

| Behaviour | Layer | Killing mutation |
|---|---|---|
| Admission blocks non-operator route writes (managed labels) | envtest | Remove admission rule |
| Admission blocks non-operator route deletes | envtest | Remove delete protection |
| Admission blocks non-operator policy writes | envtest | Remove admission rule |
| Collision-safe name: UID label check before write | envtest | Accept any matching name |
| Route deleted first, before policy | envtest | Reverse deletion order |
| Live absence verified before policy delete | envtest | Delete without verification |
| Cleanup runs with gateway disabled | envtest | Skip cleanup when disabled |
| Cleanup runs with run-namespace gone | envtest | Require run-namespace |

### Status

| Behaviour | Layer | Killing mutation |
|---|---|---|
| Match exact Gateway name | envtest | Accept any Gateway |
| Match `tools` listener | envtest | Accept any listener |
| Match agentgateway controller | envtest | Accept any controller |
| Explicit `Accepted=False` → `ToolRouteNotAccepted` | envtest | Treat as pending |
| Explicit `ResolvedRefs=False` → reason in message | envtest | Ignore field |
| Stale evidence → `ToolPolicyPending` | envtest | Report as healthy |
| Synthetic-only `Attached=False` → `ToolPolicyNotAttached` | envtest | Treat as pending |
| Serving digest in message | envtest | Omit digest |
| `ToolBackendUnreadable` vs `ToolBackendNotApproved` | envtest | Conflate reasons |

### E2E

| Behaviour | Layer | Killing mutation |
|---|---|---|
| Allowlist via operator's route (replaces hand-authored ~117, ~305) | e2e | Revert to hand-authored |
| Rate-limit boundary with A2A control | e2e | Disable rate limit |
| Isolation: second Agent's route on same Backend | e2e | Use shared policy |

## Work estimate

- **Size:** M (medium)
- **PRs:** ~3-4
  1. #176 admission rules (prerequisite)
  2. API + revision projection + material
  3. Route/policy emission + status
  4. E2E migration + conformance
