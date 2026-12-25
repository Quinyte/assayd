# Caller identity measurements: agentgateway 1.8.1 proxy

Can the pinned gateway tell one Agent's tool calls from another's by a Kubernetes service account token? Measured before design 32 relies on it (#81).

- **Date:** 2026-12-24
- **agentgateway:** the `agentgateway-linux-amd64` binary from the v1.8.1 GitHub release. Its SHA-256 matches the published checksum (`69ed119d…b191`); it reports version 1.8.1, revision `b22a72a`.
- **Kubernetes:** k3s v1.35.5, one node, in a container. Its tokens, issuer, public keys, kubelet refresh and key rotation are the real ones.
- **MCP server:** `test/mcpserver` at `ffc0d6b`, tools `echo_text` and `delete_everything`.
- **Raw output:** [`caller-identity-agw-1.8.1-2026-12.log`](caller-identity-agw-1.8.1-2026-12.log). `ok` marks a row whose expected answer was written down before the run.

**Scope: the proxy, not the controller.** The proxy ran from a config file. The release does not publish the controller as a binary, and its image could not be pulled where this ran. So these results say what the proxy does with a rule once it has it. They do not say how the controller translates an `AgentgatewayPolicy`, what status it reports, which of two policies it orders first, or what `Override` does. Design 32 §5 owes those. One run per row, one proxy.

## Fixture

One route for one Agent, with the tool allowlist as `Require` (as design 30 emits it), and in front of it:
- a strict JWT check with the cluster's issuer, the Agent's tool host as the audience, and the cluster's public keys inline;
- an HTTP `require` rule on `jwt.iss` and `jwt.sub` (the last run adds the audience).

The callers are Pods that run as non-root, with `automountServiceAccountToken: false` and one projected token volume. They read the token from its file and send it as `Authorization: Bearer`.

## I1: who gets through

| Caller | Answer |
|---|---|
| The right Agent, right audience | 200; sees only `echo_text`, and can call it |
| The right Agent, unlisted tool | refused by the allowlist, as before |
| No token | 401 |
| Another ServiceAccount, same namespace, **same audience** | 403 |
| The same ServiceAccount name in another namespace | 403 |
| The right Agent's token for another audience, or for the API server | 401 |
| Not a token; an unknown key; a known key ID with the wrong key | 401 |
| Another Agent, or no token, on the right Agent's live MCP session | 403, 401 |
| No `exp`, no `aud`, no `iss`, or another issuer | 401 |
| No `sub`, or a `sub` that only starts with ours | 403 |
| A token that lists two audiences, one of them ours | 200 |

**Controls.** With no check configured, both callers are admitted (design 30 Q1). Dropping the subject rule admits the other ServiceAccount. Changing the route's audience refuses the right token and admits the other one.

**The token does not reach the MCP server** when the check is on. With no check on the route, an `Authorization` header is passed through.

**Refused callers spend none of the rate limit.** With a limit of three, six refused calls left all three for the right Agent.

**The token does not appear in the proxy's log.** The `sub` claim does.

## I2: expiry

The proxy accepts a token for a grace period after it expires: 58 seconds past expiry was accepted, 62 was refused. A token not valid for another 30 seconds was accepted, and one not valid for another 90 was refused. No setting for this was found in 1.8.1.

**A real token, left to expire.** A 10-minute token copied out of its Pod was refused 61 seconds after expiry. The Pod's own file kept working throughout: the kubelet had replaced the token 520 seconds after issuing it.

## I3: key rotation

**A real rotation.** The cluster's signing key was rotated with k3s's own procedure, which keeps the old key published. The API server then listed both keys and signed new tokens with the new one.

| Keys the gateway holds | Token from the old key | Token from the new key |
|---|---|---|
| old only | 200 | **401** |
| old and new | 200 | 200 |
| new only | 401 | 200 |

The proxy was not restarted. The first row is the gap design 32's re-read has to close: the API server starts signing with a new key before the gateway knows it.

Across 20 key-set changes under load, all 796 requests signed by the key that stayed in the set got 200.

## I4: beside another policy

| Other policy | Our rule | Result |
|---|---|---|
| Gateway-level `allow: true` | `require` | other Agent 403 |
| Gateway-level `allow: true` | the same rule as `allow` | **other Agent 200** |
| `allow: true` on the same route | `require` | other Agent 403 |
| Gateway-level permissive token check | strict, on the route | no token 401, other Agent 403 |
| A token check in the Gateway phase | strict, on the route | everyone 401, because the first check removes the token |

**Two policies that set the token check on one route: one is dropped and the proxy logs nothing about it.** When the other one won, our Agent got 401. A token from the other policy's issuer, claiming our subject, was refused with 403 by the issuer test in our rule. **Without the issuer test it was admitted.**

When the other one trusted the cluster's own issuer and named no audience, our Agent's token for a different service **was admitted** by an issuer-and-subject rule. Adding `"<audience>" in jwt.aud` to the rule refused it with 403 and still admitted the right token.

**Not measured: `inheritance: Override`.** A config file cannot express it. In the 1.8.1 source (`store/binds.rs`), an `Override` authorization policy at the Gateway, or a newer one on the route itself, stops the route's rule from being added, and 1.5.0 was measured to do that for API keys ([`agentgateway-gateway-level-authorization-merge-2026-09.md`](agentgateway-gateway-level-authorization-merge-2026-09.md)).

**Verdict:** the rule must be `Require`, and must test the issuer and the audience as well as the subject.

## I5: a deleted Pod

The gateway still accepted a deleted Pod's token, because it checks the signature and not the API server. It would do so until the token expires. The API server's TokenReview, asked every 3 seconds, still said yes 9 seconds after the deletion and no at 12. A token it had not been asked about before the deletion was refused at once.

The Kubernetes API itself refused the token (401), because its audience is the tool host.

## I6: the file

With `runAsUser` set for the Pod, the token file belongs to that user, mode `0600`. With no `runAsUser`, it belongs to root, mode `0644`, and the image's own non-root user could read it. assayd's Pods set `runAsNonRoot` and no `runAsUser`, so the second case is theirs.
