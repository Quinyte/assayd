# Message length measurements for design 28

Measured on commit `44fad3d` (2026-12).

## Methodology

Counts extracted with grep and sed; runtime message lengths estimated by static
expansion of format strings and constants in the source. 200 characters is a
readability target, not an API limit.

## XValidation messages (`api/v1alpha1/*.go`)

Extracted with:
```bash
grep -rhn 'message=' api/v1alpha1/*.go | grep -v '_test.go' | \
  sed -n 's/.*message="\([^"]*\)".*/\1/p' | \
  while read -r m; do echo "${#m}|$m"; done | sort -t'|' -k1 -rn
```

| Chars | Location | First 80 chars |
|-------|----------|----------------|
| 537 | agent_types.go:99 | spec.runtime.env[].valueFrom.resourceFieldRef is not supported. It reads a resou… |
| 440 | agent_types.go:207 | spec.card.path is a path on the agent's own Service, not a URL: start it with '/… |
| 382 | agent_types.go:100 | spec.runtime.env may not set a name beginning with ASSAYD_. That prefix is the o… |
| 355 | agent_types.go:121 | spec.runtime.image must be a lowercase OCI reference pinned by a sha256 digest: … |
| 250 | agent_types.go:345 | a models-narrowed entry is not enforceable on azureopenai unless azureopenai.dep… |
| 239 | agent_types.go:318 | arm azureopenai requires spec.llm…azureopenai (endpoint, and deploymentName wh… |
| 210 | agent_types.go:18 | spec.budget is not enforced yet: no gateway rate limit and no spend backstop exi… |
| 199 | agent_types.go:101 | spec.runtime.envFrom may not use a prefix beginning with ASSAYD_: it is the oper… |
| 190 | agent_types.go:481 | spec.expose.a2a.auth is required and has no default: set apikey (keys in the gro… |
| 180 | agent_types.go:86 | spec.gates holds at most one gate in this release (design 16 §1.1): a candidate … |

**Summary:** 32 messages total; 7 over 200 chars; max 537.

## Chart admission `message:` fields

Extracted with:
```bash
grep -n 'message:' charts/assayd/templates/admission.yaml | \
  sed -n 's/.*message: "\(.*\)"/\1/p' | \
  while read -r m; do echo "${#m}|$m"; done | sort -t'|' -k1 -rn
```

| Chars | Line | First 80 chars |
|-------|------|----------------|
| 357 | 392 | the assayd operator sends the cases of an EvalSuite, unauthenticated, to the hel… |
| 341 | 166 | the assayd Gateway's serving listener … is the assayd operators' alone… |
| 235 | 169 | a tool route on the assayd Gateway must list its hostnames, and none may match a… |
| 194 | 326 | ConfigMaps labelled assayd.dev/api-keys in assayd run namespaces mint gateway pr… |
| 192 | 163 | routes attaching to the assayd Gateway are authored by the assayd operator, and … |
| 125 | 58 | assayd.dev namespace labels and the assayd.dev/binding-nonce annotation are rese… |
| 101 | 248 | AgentgatewayPolicies in assayd run namespaces are authored by the assayd operato… |

**Summary:** 7 messages total; 3 over 200 chars; max 357.

## Chart admission `messageExpression:` (CEL)

One expression at admission.yaml:391, EvalSuite writer denial.

Static portion (excluding `request.namespace` interpolations): **368 chars**.
With a 63-character namespace: **~517 chars**.

## Runtime condition messages (operator output)

These are dynamically composed from constants in `internal/controller/`.
Lengths estimated by static expansion of the longest branches.

| Producer | Branch | Estimated chars | Governing clause |
|----------|--------|-----------------|------------------|
| `policyBrokenMessage` | `clausePartlyValid` | ~1,578 | design 03 A83 |
| `policyBrokenMessage` | held report | ~976 | design 03 A83 |
| `missingPolicyRouteNote` | clause-5 wait | ~636 | design 16 §1.1 |
| `evalRunningMessage` | normal | ~352 | design 16 §1.1 |
| `routeHedge` | unknown route | ~504 | design 03 A84–A85 |
| `policyBrokenTail` (suffix) | all | ~172 | design 03 A80 |

## Tests asserting message content

```bash
grep -rn 'strings.Contains.*Message' test/envtest/*.go \
  internal/controller/*_test.go | wc -l
```

**Result:** 214 assertions.

Key pinning tests:
- `test/envtest/authserved_test.go:431–456` — clausePartlyValid identifying text
- `test/envtest/authserved_test.go:1108–1124` — held report note
- `test/envtest/authgate_test.go` — route note assertions
- `internal/controller/authserved_unit_test.go` — unit message table

## Frozen design text governing messages

Design 03 (frozen per ADR-0036 §3):
- `03-policy-compiler.md:~1943–1950`: held key-source lead and marker
- §3.3.3 tables: reason × route-reading cells
- A77–A90 amendments: verbatim message wording

Design 16 (frozen per ADR-0036 §3):
- `16-evalsuite.md:~193–197`: no-single-backendRef diagnosis, exit conditions
- §1.1 message specifications
