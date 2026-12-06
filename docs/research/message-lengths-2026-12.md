# Message length measurements for design 28

Measured on commit `6e057aa` (2026-12).

## XValidation messages (`config/crd/*.yaml`, `charts/assayd/crds/*.yaml`)

Extracted with:
```bash
yq -r '.. | .["x-kubernetes-validations"]? // empty | .[] | .message' \
  config/crd/*.yaml charts/assayd/crds/*.yaml | \
  while read -r m; do printf "%d\t%s\n" "${#m}" "$m"; done | sort -rn
```

| Chars | Message (first 80 chars) |
|-------|--------------------------|
| 537 | spec.runtime.env[].valueFrom.resourceFieldRef is not supported. It reads a resou… |
| 440 | spec.card.path is a path on the agent's own Service, not a URL: start it with '/… |
| 382 | spec.runtime.env may not set a name beginning with ASSAYD_. That prefix is the o… |
| 355 | spec.runtime.image must be a lowercase OCI reference pinned by a sha256 digest: … |
| 250 | a models-narrowed entry is not enforceable on azureopenai unless azureopenai.dep… |
| 239 | arm azureopenai requires spec.llm…azureopenai (endpoint, and deploymentName wh… |
| 210 | spec.budget is not enforced yet: no gateway rate limit and no spend backstop exi… |

**Summary:** 32 messages total; 7 over 200 chars; max 537.

Both CRD sets (`config/crd/` and `charts/assayd/crds/`) are byte-identical; `make manifests` generates them.

## Chart admission messages (deferred)

Extracted with:
```bash
grep -E '^\s+message:' charts/assayd/templates/admission.yaml | \
  sed 's/.*message: "\(.*\)"/\1/' | \
  while read -r m; do printf "%d\t%s\n" "${#m}" "$m"; done | sort -rn
```

| Chars | Message (first 80 chars) |
|-------|--------------------------|
| 357 | the assayd operator sends the cases of an EvalSuite, unauthenticated, to the hel… |
| 341 | the assayd Gateway's serving listener … is the assayd operators' alone… |
| 235 | a tool route on the assayd Gateway must list its hostnames, and none may match a… |

**Summary:** 7 messages total; 3 over 200 chars; max 357.

## Chart admission `messageExpression` (deferred)

One expression at `admission.yaml:391` (EvalSuite writer denial):

| Measure | Chars |
|---------|-------|
| Source (CEL expression) | 405 |
| Literal output (empty namespace) | 328 |
| Expanded (63-char namespace) | 517 |

## Runtime condition messages (deferred, samples)

These are dynamically composed; the following are **samples** with specific inputs, not reproducible counts.

| Producer | Branch | Sample input | Sample chars |
|----------|--------|--------------|--------------|
| `policyBrokenMessage` | `clausePartlyValid` | 1.5.0 PartiallyValid report | ~1,578 |
| `policyBrokenMessage` | held report | unjudged policy (precondition excluded it) | ~976 |
| `decideGate` | clause-5 wait | exemption with carded revision | ~636 |
| `evalRunningMessage` | normal | 3-case suite, case 2 | ~352 |

Frozen designs 03 and 16 specify many of these verbatim; see `docs/designs/28-message-cap.md` §Deferred.
