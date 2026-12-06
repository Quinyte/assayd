# agentgateway 1.5.0 to 1.8.1 bump: measurements and findings

**Measured 2026-12-05**, on k3d clusters with Gateway API v1.6.0 and agentgateway
1.8.1, by `make conformance-cluster` and `make e2e`. This documents the version
bump from 1.5.0 (the release design 03 §8.1 was measured on) to 1.8.1 (the
latest stable 1.8.x release), for issue #197.

## Upstream releases checked

| Release | Key changes relevant to assayd | PR/Issue |
|---------|--------------------------------|----------|
| **v1.6.0** | JWT validation options (`validation.requiredClaims`); runtime `Allow` default; ListenerSet status decoupling; server-side CRD defaults removed (controller applies at runtime) | [#3381](https://github.com/agentgateway/agentgateway/pull/3381), [#3457](https://github.com/agentgateway/agentgateway/pull/3457), [#3516](https://github.com/agentgateway/agentgateway/pull/3516), [#3652](https://github.com/agentgateway/agentgateway/pull/3652) |
| **v1.7.0** | CEL header lookups breaking change (returns list when header appears >1); `mcpGuardrails` CEL processor; AgentgatewayModel/AgentgatewayBackend ancestor matching and order fix; conflicted-listener exclusion from xDS; invalid OAuth configuration reports `Accepted=False` (fail-closed); MCP error redaction (no internal details in responses); **API-key source sorting for xDS stability** ([#3885](https://github.com/agentgateway/agentgateway/pull/3885)) | [#3990](https://github.com/agentgateway/agentgateway/pull/3990), [#4046](https://github.com/agentgateway/agentgateway/pull/4046), [#3762](https://github.com/agentgateway/agentgateway/pull/3762), [#3885](https://github.com/agentgateway/agentgateway/pull/3885) |
| **v1.8.0** | Default user identity change (`agentgateway.user` resolution); `recurse()` CEL function; Gateway API moved to v1.7.0; **standalone MCP endpoints with `mcpAuthorization.rules`** (see note below); path normalization (`frontendPolicies.http.normalize`); security fix for stateful MCP sessions retaining backend credentials across routes (CVSS 4.2); **delegated-route ResolvedRefs fix** ([#4353](https://github.com/agentgateway/agentgateway/pull/4353), [#4352](https://github.com/agentgateway/agentgateway/issues/4352)); **NACK guard** ([#4550](https://github.com/agentgateway/agentgateway/pull/4550)): controller rejects diagnostic feedback for unwatched xDS resource types | [#4253](https://github.com/agentgateway/agentgateway/pull/4253), [#4353](https://github.com/agentgateway/agentgateway/pull/4353), [#4550](https://github.com/agentgateway/agentgateway/pull/4550) |
| **v1.8.1** | Helm CRD chart fix for Flux deployments | — |

**Note on MCP authorization:** 1.8.0's standalone `mcpAuthorization.rules` is for standalone config
(the `mcp:` block in YAML config files). Kubernetes deployments use an `AgentgatewayPolicy`
targeting an `AgentgatewayBackend` with `spec.backend.mcp.authorization.policy.matchExpressions`
(see `test/e2e/mcp_test.go` ~519). This predates 1.8.0 and is what the e2e currently tests.

**Note on delegated-route ResolvedRefs:** [#4353](https://github.com/agentgateway/agentgateway/pull/4353)
fixes [#4352](https://github.com/agentgateway/agentgateway/issues/4352): delegated child routes
now report their real `ResolvedRefs` status rather than hard-coding `True`. This does not affect
assayd, which emits no delegated routes.

**Note on NACK guard:** [#4550](https://github.com/agentgateway/agentgateway/pull/4550) rejects
diagnostic feedback (NACKs) for resource types that have no watch on that connection. Without
this guard, a spurious NACK before any response could block later acknowledgements. This does
not affect assayd, which does not emit xDS resources outside the controller's watch.

## What was measured

### Phase 1: dependency contract on agentgateway 1.4.1
All tests PASSED. The dependency contract (which design 03 is pinned to) remains
intact. This confirms backward compatibility with the original design assumptions.

### Phase 2: slice cases on agentgateway 1.8.1
All 18 TestSlice* tests passed. Outside the duplicate-hash case below, every tested
shape gives the same responses (401/200/403) as on 1.5.0.

**One behavioral difference documented:**
- `TestSliceAnExplicitStrictBehavesAsTheDefault`: In 1.5.0, the CRD stored a
  default `mode: Strict` on write. In 1.6.0+, the controller applies defaults at
  runtime and stores an empty string. The authentication behavior is identical.
  The test now asserts that 1.6.0+ stores empty (not changed to log — the
  assertion was updated to expect the new behavior).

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
  changed from "Unknown tool: delete_everything" (1.5.0) to "unknown resource"
  (1.8.1). The error no longer names the tool — this is 1.7.0's error redaction
  change. The test now asserts the exact 1.8.1 behavior.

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

## Duplicate-hash delta: 1.5.0 nondeterministic, 1.8.1 deterministic

**Measured with `TestSliceDuplicateHashBehavior` on k3d.**

When the same API-key hash appears in multiple ConfigMaps with different groups,
§3.4.4 says "one of the two groups" wins. The measured behavior:

| Release | Outcome | Stability |
|---------|---------|-----------|
| **1.5.0** | Across 28 writes, ConfigMap "a" won 3 times (~11%), "b" won 25 times (~89%). | Stable within each write; nondeterministic across writes |
| **1.8.1** | Across 28 writes, ConfigMap "b" won all 28. | Deterministic |

**Upstream [#3885](https://github.com/agentgateway/agentgateway/pull/3885)** (`xds: sort policies for stability`, merged in v1.7.0)
adds deterministic ordering to prevent spurious xDS reconnects. The
`traffic_plugin.go` change specifically stabilizes API-key source and entry
ordering. This makes duplicate-hash resolution deterministic — the hash in a
ConfigMap whose name sorts last wins.

**Design impact**: §3.4.4's "one of the two groups" claim is deterministic on
1.8.1, and `TestSliceADuplicateKeyHashIsNotRefused` pins the measured winner
(`conf-dup-b`, 28 of 28 writes) for that release only. The owner decided in
#197 (2026-12-06, option a) to accept the bump: a duplicate hash is an
administrator error, and the winner is not a contract assayd offers.

## WS-2b dependency: native tool allowlist and rate limit

agentgateway 1.8.x provides native support for:
- **MCP authorization rules on standalone endpoints** (1.8.0): `mcpAuthorization.rules`
  on the standalone `mcp:` config block with allow/deny CEL expressions
- **MCP authorization on Kubernetes backends** (pre-1.8.0): an `AgentgatewayPolicy` targeting an
  `AgentgatewayBackend`, with `spec.backend.mcp.authorization.policy.matchExpressions` — this is
  what the e2e tests
- **Per-client MCP tool rate limits** (1.8.0): documented example for per-client
  limiting
- **Local rate limits with CEL-derived keys** (1.6.0): per-user/per-key buckets

The tool allowlist the e2e currently uses (an `AgentgatewayPolicy` targeting the
`AgentgatewayBackend`, with `spec.backend.mcp.authorization.policy.matchExpressions`) works on
1.8.1. WS-2b can emit these native objects.

## New CRD fields in 1.8.1 not in 1.5.0

The following fields exist in agentgateway 1.8.1's `AgentgatewayPolicy` CRD that
were not in 1.5.0:
- `backend.authorization`
- `backend.sessionAffinity`
- `traffic.compression`

Since design 03's field table is frozen, these are not classified. At runtime,
unclassified fields default to "counts" (conservative — holds auth transactions
when present in Gateway-level policies, and probe attribution CANNOT BE
ESTABLISHED for a 401 while such a policy exists).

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
At runtime, any field not in `harmlessPolicyFields`, `authenticationFields`, or
`classifiedCountingFields` defaults to "counts" — the most conservative classification,
which holds -auth transactions when the field is set on a Gateway-level policy.

**Product code message change (within this bump, no design 03 text edited):** When a
Gateway-level policy counts ONLY due to unclassified fields, the GatewayAuthPolicy hold
and served-Agent report now say "CANNOT BE ESTABLISHED" rather than asserting the
policy can answer the probe or widen the route. This is a truthful hedge: design 03's
field table does not cover these fields, so whether they can answer a 401 or widen
authentication is genuinely unknown. The reason remains `GatewayAuthPolicy` and the
conservative hold is unchanged. Classified counting fields (like `traffic.authorization`)
retain the original assertion message.

A one-page design per ADR-0036 is needed to classify them as harmless or as
authentication-only.

The vendored CRD chart `agentgateway-crds-1.8.1.tgz` is added to `test/conformance/testdata`
with digest `99037d75baaaeecd81665e9c7df8a55961ee93bda395ac2c4e6badb7de12263f`.

## Changes made

| File | Change |
|------|--------|
| `hack/lib.sh` | `AGW_VERSION` 1.5.0 → 1.8.1; now the only default, read by `hack/e2e.sh` and `hack/quickstart.sh` |
| `hack/conformance-cluster.sh` | `SLICE_AGW_VERSION` 1.5.0 → 1.8.1 |
| `internal/controller/authkeysource.go` | Version references 1.5.0 → 1.8.1 |
| `internal/controller/authkeysource_unit_test.go` | Version references 1.5.0 → 1.8.1 |
| `api/v1alpha1/agent_types.go` | Version reference in KeySourceEmpty comment |
| `config/crd/assayd.dev_agents.yaml` | Regenerated |
| `charts/assayd/crds/assayd.dev_agents.yaml` | Copied from config/crd |
| `docs/reference/conditions.md` | Regenerated |
| `docs/reference/crd-agent.md` | Regenerated |
| `internal/controller/authabove_test.go` | 1.8.1 vendored; `conservativelyCountsFields` added for new fields; error message updated to state probe attribution cannot be established |
| `test/conformance/testdata/` | Added `agentgateway-crds-1.8.1.tgz` |
| `test/conformance/slice_cluster_test.go` | CRD default assertion: now asserts empty stored value on 1.6.0+; added error check before reading stdout |
| `test/e2e/mcp_test.go` | Asserts exact 1.8.1 error message (`unknown resource`) |
| `AGENTS.md`, `CLAUDE.md` | Updated MCP refusal message wording |

## Conclusion

**No authentication or authorization semantic changes outside the duplicate-hash case.**
All request outcomes (401/200/403) are identical between 1.5.0 and 1.8.1 in every
measured shape, EXCEPT the duplicate-hash delta: when the same hash appears in two
ConfigMaps with different groups, 1.5.0's nondeterminism could change group assignment
between writes of the key sources, so the same key could move between 200 and 403 from one write to the next. Within one write the outcome was stable. 1.8.1 is
deterministic: the same ConfigMap wins every time.

**Owner decision [#197](https://github.com/Quinyte/assayd/issues/197) (2026-12-06, option a):**
A duplicate API-key hash across key sources is an administrator error, not a
supported configuration. The conformance case now asserts the deterministic winner.

Changes in 1.6.0–1.8.1 that this measurement covers:
- Server-side CRD defaults removed (cosmetic)
- Error message wording changed (1.7.0 error redaction)
- Three new policy fields added (not classified; default to conservative)
- binaryData NOT read for API keys (unchanged)
- Duplicate-hash resolution now deterministic ([#3885](https://github.com/agentgateway/agentgateway/pull/3885))
- All A82/A88 conformance shapes preserved

## Owner decision (#197, 2026-12-06): option (a)

The owner decided option (a): accept the bump; a duplicate API-key hash across
key sources is an administrator error, not a supported configuration.

The conformance case `TestSliceADuplicateKeyHashIsNotRefused` now asserts the
winner measured on agentgateway 1.8.1: the source that sorts last by
namespace/name wins (upstream #3885). Both `ConfigMap`s are in `sliceNS`, so
`conf-dup-b` won every write (28 of 28). The assertion pins that release only;
a later release is re-measured, not assumed.
