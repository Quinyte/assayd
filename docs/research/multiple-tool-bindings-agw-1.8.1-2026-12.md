# Several tool bindings per Agent: agentgateway 1.8.1 proxy

Can one Agent have two tool bindings, each on its own host, without either reaching the other's server or tools? Measured before design 35 relies on it (#316).

- **Date:** 2026-12-25
- **agentgateway:** the `agentgateway-linux-amd64` binary from the v1.8.1 GitHub release. Its SHA-256 matches the published checksum (`69ed119d…b191`); it reports version 1.8.1, revision `b22a72a`.
- **MCP servers:** two copies of `test/mcpserver` at `185ee1a`, tools `echo_text` and `delete_everything`. A small forwarder in front of each records what reached it.
- **API server:** envtest 1.36.2 and 1.33.0, for M6 only.
- **Raw output:** [`multiple-tool-bindings-agw-1.8.1-2026-12.log`](multiple-tool-bindings-agw-1.8.1-2026-12.log). `ok` marks a row whose expected answer was written down before the run.

**Scope: the proxy, not the controller, and not the operator.** The proxy ran from a config file, in stateless MCP mode, on one machine. The controller's image could not be pulled where this ran. So these results say what the proxy does with two routes once it has them. They do not say how the controller translates two `AgentgatewayPolicy` objects, and no operator code ran. Tokens were signed by a key made for the test, not by a cluster. One proxy, one run of the final script.

## Fixture

Two routes on one listener. Binding A is `agent-a.team.tools.test` to server A and allows `echo_text`. Binding B is `tickets.agent-a.team.tools.test` to server B and allows `delete_everything`. Both servers offer both tools, so only the allowlists tell them apart. Each allowlist is one `require` rule, the form design 30's policy asks for.

## M1: two hosts, two allowlists

| Call | Answer |
|---|---|
| List tools on A, on B | `echo_text` only; `delete_everything` only |
| Each host's own tool | 200, from that host's server |
| Each host's call to the other's tool | 400, and it reaches neither server |
| A third host under the same Agent | 404 |

**Control.** With both tools allowed on B, B runs `echo_text`.

## M2: one binding taken away

| State | That host | The other host |
|---|---|---|
| B's route has no backend | 500, reaches neither server | A runs its tool and refuses B's |
| B's route deleted | 404, also for a tool A allows | the same |
| A's route deleted instead | 404 | B runs its tool |

## M3: the model not chosen, one host with a path per binding

Server A at `/`, as today, and server B at `/tickets`, both allowing `echo_text`. While its route has no backend, a call to `/tickets` gets 500. **Once that route is deleted, the same call is answered by server A.**

## M4: one token per host

Each route has a strict JWT check with its own host as the audience, and a rule on issuer, subject and audience. The subject is the same for both.

| Call | Answer |
|---|---|
| A's token on A, B's on B | 200, and neither server is sent the token |
| A's token on B, B's on A, no token | 401 |
| Only A has the check: no token on B, no token on A | 200, 401 |
| Only A has the check: A's token sent to B by mistake | **server B receives it** |

The last row matters because server B could then use that token on A.

## M5: one rate limit per binding

Three `tools/call` allowed on each route. The limiter is conditional on `tools/call`, as design 30's is, but it has no `source.address` key and refills every 600 seconds, where the operator's is per source and per minute. Five calls on A: three reach the server. Then five on B: three reach the server, so A's use did not count. **Control:** one route that carries both hosts gives three on A and then none on B. **A call over the limit is answered 200 with `isError: true`**, so a test that looks at HTTP codes alone misses it. The first version of this script did.

## M6: the CRD rules, and a Pod with two tokens

The Agent CRD was edited in a scratch copy: a `hostPrefix` field, at most 8 bindings, and design 35 §3's three list rules. Both API servers accept the CRD, admit every valid shape tried, including today's lone name-only binding, and refuse each invalid one by the rule meant for it.

**A CEL rule that binding names must be unique is refused by both**, for its estimated cost: `name` has no maximum length. Marking the list as keyed by `name` is accepted by both and refuses a repeated name. Design 35 does not use it: Kubernetes advises against changing an existing list to a keyed one, and names need not be unique once hosts do not come from them.

**A Pod with two service account token sources is accepted**, one at `token` and one at `bindings/p1`. So is a Pod with both at the same path, so acceptance says nothing about what the kubelet writes. No kubelet ran.

## Not measured

- Anything through the agentgateway controller: policy status, attachment, or two policies converging separately.
- Any operator behaviour: publishing, withdrawing, status, upgrade or downgrade.
- The token files in a running Pod.
- More than two bindings at once, stateful MCP sessions, or more than one proxy.
