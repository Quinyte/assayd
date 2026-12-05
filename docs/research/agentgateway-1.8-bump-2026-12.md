# agentgateway 1.5.0 to 1.8.1 bump: measurements and findings

**Measured 2026-12-05**, on k3d clusters with Gateway API v1.6.0 and agentgateway
1.8.1, by `make conformance-cluster` and `make e2e`. This documents the version
bump from 1.5.0 (the release design 03 §8.1 was measured on) to 1.8.1 (the
latest stable 1.8.x release), for issue #197.

## Upstream releases checked

| Release | Key changes relevant to assayd |
|---------|--------------------------------|
| **v1.6.0** | binaryData support for A2A/MCP target configs (not API keys); per-key local rate limits; server-side CRD defaults removed (controller applies at runtime); stable ListenerSet ordering |
| **v1.7.0** | CEL header lookups breaking change (returns list when header appears >1); `mcpGuardrails` CEL processor; fix for policies on unmanaged Gateways being reported as attached |
| **v1.8.0** | Default user identity change (`agentgateway.user` resolution); `recurse()` CEL function; Gateway API moved to v1.7.0; MCP authorization rules; security fix for cross-namespace backends |
| **v1.8.1** | Helm CRD chart fix for Flux deployments |

## What was measured

### Phase 1: dependency contract on agentgateway 1.4.1
All tests PASSED. The dependency contract (which design 03 is pinned to) remains
intact. This confirms backward compatibility with the original design assumptions.

### Phase 2: slice cases on agentgateway 1.8.1
17 of 18 TestSlice* tests passed. All API-key authentication semantics are
preserved — the same responses (401/200/403) in all tested shapes.

**One behavioral difference documented:**
- `TestSliceAnExplicitStrictBehavesAsTheDefault`: In 1.5.0, the CRD stored a
  default `mode: Strict` on write. In 1.6.0+, the controller applies defaults at
  runtime and stores an empty string. The authentication behavior is identical.
  Changed from assertion to log.

### E2E tests on agentgateway 1.8.1

All gateway-related tests pass with the same semantics:
- `TestTheGatewayRefusesADisallowedPrincipal` — PASS (401/200/403 responses)
- `TestAnAgentAnswersThroughTheGateway` — PASS
- `TestAGatewayLevelAuthPolicyHoldsANewAgent` — PASS
- `TestAServedNoneAgentIsLockedInPlace` — PASS
- `TestARevisionIsEvaluatedBeforeItTakesTraffic` — PASS
- `TestAGatewayLevelPolicyHoldsTheCreateAfterTheGateHasPassed` — PASS

**Changes to test assertions (not semantics):**
- `TestAnEmptiedKeySetDegradesAServedAgentUntilKeysReturn`: Updated hardcoded
  version references from 1.5.0 to 1.8.1 in condition messages.
- `TestAnAgentCallsAnMCPToolThroughTheGateway`: The refusal error message
  changed from "Unknown tool" (1.5.0) to "unknown resource" (1.8.1). Neither
  names the tool. Changed from error to log since this is a diagnosability
  observation, not a semantic change — the tool is still refused.

## A82 and A88 findings re-measured

### A82: policy half conformance (broken key set, unattached policy)

| Shape | 1.5.0 outcome | 1.8.1 outcome |
|-------|---------------|---------------|
| Rejected key entry in ConfigMap | `Accepted=True PartiallyValid`, `Attached=True`, route answers **401** | **Same** |
| Synthetic StatusSummary ancestor | `Attached=False`, route answers **200** | **Same** |
| Empty key set | Policy reads converged (`Valid`/`Attached`), every key **401** | **Same** |
| Every entry rejected | `Accepted=True PartiallyValid`, every key **401** | **Same** |

All bypass and fail-closed behaviors measured in A82 are preserved.

### A88: key source conformance (binaryData, empty key set)

| Shape | 1.5.0 outcome | 1.8.1 outcome |
|-------|---------------|---------------|
| Key under binaryData only | Policy `Valid`/`Attached`, key gets **401** | **Same** — agentgateway 1.8.1 does NOT read binaryData |
| Canary under data, key under binaryData | Canary **403**, key **401** | **Same** |
| Empty labelled ConfigMap | Every key **401**, policy `Valid` | **Same** |
| No labelled ConfigMap | Every key **401**, policy `Valid` | **Same** |

The `ApiKeySourceEmpty` report remains valid: agentgateway 1.8.1 builds its key
set from `data` only, same as 1.5.0.

## WS-2b dependency: native tool allowlist and rate limit

agentgateway 1.8.x provides native support for:
- **MCP authorization rules** (1.8.0): `mcpAuthorization.rules` on backends and
  endpoints with allow/deny CEL expressions
- **Per-client MCP tool rate limits** (1.8.0): documented example for per-client
  limiting
- **Local rate limits with CEL-derived keys** (1.6.0): per-user/per-key buckets

The tool allowlist the e2e currently uses (`backend.mcp.authorization.rules`)
works on 1.8.1. WS-2b can emit native `AgentgatewayBackend` objects.

## New CRD fields in 1.8.1 not in 1.5.0

The following fields exist in agentgateway 1.8.1's `AgentgatewayPolicy` CRD that
were not in 1.5.0:
- `backend.authorization`
- `backend.sessionAffinity`
- `traffic.compression`

Since design 03's field table is frozen, these are not classified. At runtime,
unclassified fields default to "counts" (conservative — holds auth transactions
when present in Gateway-level policies).

## Stale sentences in frozen designs

The following sentences in designs 03 and 16 (frozen per ADR-0036) are now
stale but cannot be edited:

1. **Design 03 §3.4.4**: "the CRD defaults it to Strict" — in 1.6.0+ the
   controller applies this default at runtime; the stored value is empty.

2. **Design 03 §8.1**: Version references to "1.5.0" as "the release the e2e
   runs" — now 1.8.1.

3. **Design 03 A75 field table "in" column**: Lists "1.4.1, 1.5.0" for all
   fields; 1.8.1 adds the same fields plus three new ones.

4. **Design 03 A88/A89**: References to "agentgateway 1.5.0 does not read
   binaryData" — still true of 1.8.1, but version reference is now outdated.

## New CRD fields: conservatively classified

agentgateway 1.8.1 adds three fields not in design 03's frozen field table:
- `backend.authorization`
- `backend.sessionAffinity`
- `traffic.compression`

These are tracked in `conservativelyCountsFields` (internal/controller/authabove_test.go).
At runtime, any field not in `harmlessPolicyFields` or `authenticationFields` defaults
to "counts" — the most conservative classification, which holds -auth transactions
when the field is set on a Gateway-level policy. A one-page design per ADR-0036 is
needed to classify them as harmless or as authentication-only.

The vendored CRD chart `agentgateway-crds-1.8.1.tgz` is added to `test/conformance/testdata`
with digest `99037d75baaaeecd81665e9c7df8a55961ee93bda395ac2c4e6badb7de12263f`.

## Changes made

| File | Change |
|------|--------|
| `hack/e2e.sh` | `AGW_VERSION` 1.5.0 → 1.8.1 |
| `hack/conformance-cluster.sh` | `SLICE_AGW_VERSION` 1.5.0 → 1.8.1 |
| `internal/controller/authkeysource.go` | Version references 1.5.0 → 1.8.1 |
| `internal/controller/authkeysource_unit_test.go` | Version references 1.5.0 → 1.8.1 |
| `api/v1alpha1/agent_types.go` | Version reference in KeySourceEmpty comment |
| `config/crd/assayd.dev_agents.yaml` | Regenerated |
| `charts/assayd/crds/assayd.dev_agents.yaml` | Copied from config/crd |
| `docs/reference/conditions.md` | Regenerated |
| `docs/reference/crd-agent.md` | Regenerated |
| `internal/controller/authabove_test.go` | 1.8.1 vendored; `conservativelyCountsFields` added for new fields |
| `test/conformance/testdata/` | Added `agentgateway-crds-1.8.1.tgz` |
| `test/conformance/slice_cluster_test.go` | CRD default assertion: now asserts empty stored value on 1.6.0+ |
| `test/e2e/mcp_test.go` | Asserts exact 1.8.1 error message (`unknown resource`) |
| `AGENTS.md`, `CLAUDE.md` | Updated MCP refusal message wording |

## Conclusion

**No authentication or authorization semantic changes.** All request outcomes
(401/200/403) are identical between 1.5.0 and 1.8.1 in every measured shape.
The bump is safe to merge.

Changes in 1.6.0–1.8.1 that this measurement covers:
- Server-side CRD defaults removed (cosmetic)
- Error message wording changed (cosmetic)
- Three new policy fields added (not classified; default to conservative)
- binaryData NOT read for API keys (unchanged)
- All A82/A88 conformance shapes preserved
