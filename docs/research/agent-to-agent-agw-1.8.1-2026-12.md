# Agent-to-Agent caller measurements: agentgateway 1.8.1 proxy

Can one route of an Agent admit both callers with an API key and other Agents with a Kubernetes service account token? If not, does a second route work? Measured before design 37 relies on it (#342).

- **Date:** 2026-12-25
- **agentgateway:** the `agentgateway-linux-amd64` binary from the v1.8.1 GitHub release, SHA-256 `69ed119d…b191`, the same file as in [the tool caller measurements](caller-identity-agw-1.8.1-2026-12.md).
- **Raw output:** [`agent-to-agent-agw-1.8.1-2026-12.log`](agent-to-agent-agw-1.8.1-2026-12.log). `ok` marks a row whose expected answer was written down before the run. The rows of P1 and P2 were recorded, not predicted. Port numbers were cut from the log.

**Scope: the proxy, not the controller, and not Kubernetes.** The proxy ran from a config file. The tokens carry the claims of Kubernetes tokens but were signed by a test key. Real Kubernetes tokens, their expiry and a real key rotation were measured on the same binary for design 32. So these results do not say how the controller translates an `AgentgatewayPolicy`, what status it reports, or what `Override` does. One proxy, one run per row.

## P1: one route, both credentials in `Authorization`

`apiKey` and `jwtAuth` on one route, with a rule that admits either the right key group or the right token. Two ways of writing the rule gave the same answers.

| Mode of both checks | Right key | Right agent token | No credential | Wrong credential |
|---|---|---|---|---|
| Strict | **401** | **401** | 401 | 401 |
| Optional | **401** | 200 | **403** | 401; 403 for a good token of an Agent not on the list |
| Permissive | 200 | 200 | **403** | **403** |

- Strict means both are required.
- With Optional, a key is refused because the token check reads the same header and finds no token in it.
- Permissive admits both, and leaves the rule as the only guard. A caller with no credential gets 403. The operator accepts an Agent's API-key policy only when a call with no key gets **401** (design 03), so this fails its check.

## P2: one route, the token in a header of its own

| Key check | Token check | Right key | Right agent token | No credential |
|---|---|---|---|---|
| Strict | Strict | 401 | 401 | 401 |
| Strict | Optional | 200 | 401 | 401 |
| Optional | Optional | 200 | 200 | **403** |

Admitting both again needs a weaker key check, and changes the answer to a caller with no credential.

## P3: one address, two routes

Two routes on one hostname, each with one strict check. A request header chooses the second.

| Caller | Without the header | With it |
|---|---|---|
| Right key | 200 | 401 |
| Listed agent token | 401 | 200 |
| An Agent not on the list | | 403 |
| No credential | 401 | 401 |

**So two routes are needed, not two addresses.** Both ways of choosing the second route work.

## A1 and A2: a second address for agents

A second route on the same listener, with the same backend and its own hostname. It has a strict token check, and a `require` rule on the issuer, a list of two subjects, and the audience. The API-key route stays as the operator writes it today.

| Caller | Agents address | API-key address |
|---|---|---|
| Either listed Agent, right audience | 200 | 401 |
| An Agent not on the list, right audience | 403 | |
| A called Agent with no agents route | 404 | |
| A listed name in another run namespace | 403 | |
| A subject that only starts with a listed one | 403 | |
| A listed Agent's token for another Agent, or for a tool host | 401 | |
| No token; not a token; an unknown signing key; expired 2 minutes ago | 401 | |
| The right API key | 401 | 200 |
| A key of another group | | 403 |
| No credential | 401 | 401 |

The called agent receives no `Authorization` header from an admitted Agent.

**Controls.** Without the rule, an Agent that is not on the list is admitted. With the token check changed to another audience, the rule still refuses that audience's token (403).

## A3 and A4: what a refused caller and the log say

- No token: `401`, `www-authenticate: Bearer`, body `authentication failed`.
- Wrong audience: `401`, and the same header with `error="invalid_token"`.
- Not on the list: `403`, body `authorization failed`. Nothing says which list or why.
- The proxy's log line for a 403 names the caller in `jwt.sub`. The token does not appear in the log.

## A6: telling the called agent who called

A header set from `jwt.sub` reaches the agent, and replaces one the caller sent. Without that setting, a header of the same name sent by the caller reaches the agent unchanged.

## A7: withdrawing the route

While the agents route has no backend, a new call to it gets 500 and the API-key address still answers 200. A stream that was already open ran to its end: when the route was withdrawn and published again, and when its caller was taken off the list. **Removing a caller stops its new calls, not one already running.**

## A8: a long list

A rule with 64 subjects, each with a 52-character Agent name (the CRD's limit) in a 63-character run namespace, is 10,044 characters and works. The policy CRD's limit for one expression is 16,384.

## What A2A 1.0 says

Read on 2026-12-25 in the [specification](https://a2a-protocol.org/latest/specification/), whose latest released version was 1.0.0.

- **§7:** "Identity information is handled at the protocol layer, not within A2A semantics."
- **§7.3:** the client learns the accepted schemes from the card, gets credentials by a process outside A2A, and sends them in protocol headers with every request.
- **§7.5:** the server authorizes by the authenticated identity and its own policies, and how is left to the implementation.
- **§3.3.2:** a server must reject missing or invalid credentials (its example is HTTP 401) and return an authorization error when the client lacks permission (403).
- **§13.1:** operations that access or list tasks must be limited to what the authenticated caller may see.

Nothing in it defines how one agent proves to another which agent it is.
