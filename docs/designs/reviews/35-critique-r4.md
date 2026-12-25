# Design 35 critique, round 4 (2026-12-25)

ADR-0036 Amendment 6 records why there is a fourth round. A fourth independent reviewer read the whole page at a3f740c, wrote down a view before opening rounds 1 to 3, then built a throwaway operator for several bindings from the page and ran it in envtest on Kubernetes 1.36.2, and in part on 1.33.0. **Verdict: PASS** (0 BLOCKER, 0 MAJOR, 3 MINOR). An implementation that follows the page came out right in every case tried.

| # | Severity | Finding | Answer in the page |
|---|---|---|---|
| m1 | MINOR | T9 does not say to hold each route in turn. With the binding handled last held up, a finalizer that stops at the first waiting route passes the row (run). | T9: "either route's". |
| m2 | MINOR | §4 and T9 speak only of a route that is held up. The finalizer also returns when one route's read or delete errors, so a loop could still leave the other forwarding while that lasts (read). | §4 "Everything that reads the one record", T9 and its falsifier add the error. |
| m3 | MINOR | "`False` until promoted" does not hold when the same edit names an `envFrom` source that does not exist: the pass stops before the tool steps, and the old `True` stays with an older `observedGeneration` (run). Nothing forwards wrongly, and an edited lone binding goes stale the same way today. | §4 "Condition" says so. |

**Round 3's findings.** All five are answered. With T12's new falsifier put into the prototype, the old, wider allowlist still stood after five passes, so the row catches it. A prefixed name is at most 62 characters, and a cut name without a prefix always 63, computed for Agent names of 1 to 63 characters.

**Run on the prototype, and right:** publishing, reordering, adding and removing bindings; each binding failing before and after a promotion; a rollback pin; an exchange of prefixes; the finalizer with each route held; a lost approval while a held candidate names another Backend; no new attestation while a route recorded only in `status.toolPolicies` forwards. Today's one-binding tests passed on it, apart from the one for the rule that this design replaces and two that fail on that machine without the prototype too, because its stand-in for `helm` renders no policy.

**Not checked:** a real gateway or its controller, the end-to-end tests, a real upgrade or downgrade, token files in a running Pod, T13 against the chart's policy, T10 with an older CRD, and key rotation with several bindings. No reviewer has read the answers to this round's three findings.
