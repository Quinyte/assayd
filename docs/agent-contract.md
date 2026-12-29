# The agent contract

What a container must do to run as an assayd Agent, and what the operator gives it. Each rule below is read from the operator's code or the Agent CRD, and each says what happens when it is broken.

The reference implementation is `test/responder`, the e2e's agent. It is a test fixture, not design 09's SDK template. The e2e also runs an agent built with Google's ADK, from [examples/google-adk](../examples/google-adk/README.md). Those two are what this contract has been measured against.

See [Calling an MCP tool](#calling-an-mcp-tool) for the agent side and [Approving a tool Backend](install.md#approving-a-tool-backend) for the administrator side.

## The container

| Rule | What happens otherwise |
|---|---|
| **The image is pinned by digest**, lowercase: `<registry>[:port]/<repo>[:tag]@sha256:<64 hex>` (`spec.runtime.image`). | The Agent CRD refuses the object at apply time. |
| **The image is pullable from a registry at every Pod start.** The operator sets `imagePullPolicy: Always`. | The Pod does not start. A locally imported image is not used. |
| **The process runs as a non-root user**, with a read-only root filesystem, every capability dropped, no privilege escalation, and the `RuntimeDefault` seccomp profile. The operator mounts no volume except the tokens described below, for an Agent that asks for them. | The container fails to start, or fails when it writes to disk. The responder declares `USER 65532:65532`. A numeric user lets the kubelet check `runAsNonRoot`. |
| **It serves on one port**, `spec.runtime.port`, `8080` by default. The container port is named `a2a`. The revision's Service publishes the same port, and the Agent's route forwards every path on the Agent's hostname to it. | Nothing reaches the agent. |

**The operator renders no readiness or liveness probe.** A revision counts as available once its Deployment reports an available replica, which is soon after the process starts. The card fetch below then retries until the card answers. The responder's `/healthz` is not used by the operator.

## The Agent Card

The operator reads the card from the container. The container is the source of truth, not anything written in the Agent's spec (ADR-0019).

- **Path**: `GET /.well-known/agent-card.json` on the serving port, or the path in `spec.card.path`. It is only ever a path, and **the Agent CRD refuses anything else at apply time** (design 02 A76): it must start with `/`, use only the unreserved characters (letters, digits, `-`, `.`, `_`, `~`), the sub-delimiters `!$&'()*+,;=`, `:` and `@`, and be at most 1024 characters. A `?`, `#` or `%` is refused because this field is one path and cannot express what you would mean by them: the operator escapes the value into the request URL, so a `?` arrives as a literal `?` **inside the path**, and `/card%20.json` asks you for a path whose name contains `%20`. Everything the rule admits arrives exactly as written. What the rule does **not** refuse: dot segments (`/../../card.json`) and a host-shaped path (`//elsewhere.example.com/card.json`). Neither moves the fetch — the operator writes the revision's own address first — and both are sent as written, so **your own server decides what they mean**: a Go `http.ServeMux` cleans the path and answers `307`, which the operator reports as `Registered=False`, reason `CardRedirected` (below), not as a `404`. An Agent stored before the rule keeps its path, under CRD validation ratcheting, and for that one the old behaviour still holds.
- **Answer directly, with `200`.** Serve the card at the card path itself. The operator does not follow a redirect (`301`, `302`, `303`, `307` or `308`), and it takes no proxy from its environment. A redirect counts as a failed fetch: `Registered=False`, reason `CardRedirected`, with the message `the card path <url> answered <code>, a redirect, and redirects are not followed: the operator reads the card only from the revision's own Service, never from an address the agent names. Serve the card at the path itself. Retrying every 15s; this does not withhold traffic`. It is retried like any other failed fetch.
- **When**: after the revision is available. The operator fetches through the revision's Service, one attempt per reconcile with a 5-second timeout, and retries every 15 seconds until it succeeds.
- **Credentials**: none. Serve the card to anonymous requests. The operator verifies an API-key policy by sending an anonymous `GET` of this path through the gateway and requiring `401`. When it locks a served `auth: none` Agent to `apikey`, it first sends one such request and compares a `200` answer with the card's recorded digest.

The card is A2A **1.0**. The operator checks the following, and reports the outcome as the `Registered` condition:

| Check | `Registered=False` reason |
|---|---|
| The card path answers without a redirect | `CardRedirected` |
| The fetch succeeds | `CardUnreachable` |
| The body is valid JSON | `CardUnparseable` |
| `name` equals the Agent's `metadata.name` | `CardNameMismatch` |
| `supportedInterfaces` is not empty (a v0.x card, with a top-level `url` and `protocolVersion`, fails here) | `CardNoInterfaces` |
| At least one interface has `protocolVersion: "1.0"` | `CardProtocolUnsupported` |

A card that passes is `Registered=True`, reason `CardValidated`, and its SHA-256 over the exact bytes served is recorded in `status.cards`.

**A failed card fetch does not stop the agent from serving.** It is reported as `Registered=False` with one of the reasons above, and retried. Design 02 §3.4 makes an unregistrable card a registration failure, not a serving one.

**Serve the same bytes every time.** The operator keeps re-reading the card. If a revision's card changes without a spec change, `Registered` stays `True` with reason `CardDrifted`. A field that changes per request, such as a timestamp, reads as drift on every fetch.

**Not checked yet**: the card's signature (every Agent carries `CardUnsigned=True`, reason `NoSigningConfigured`), its skills against the Agent's grants, the registration deadline, `supportedInterfaces[].url`, and `protocolBinding`.

## The A2A binding

The operator does not speak A2A on the serving path. It does not inspect requests: the route forwards every path on the Agent's hostname to the agent. So the binding is the agent's choice. Two have been measured end to end through the gateway: HTTP+JSON, the responder's default, and JSON-RPC, from the [Google ADK example](../examples/google-adk/README.md).

The responder implements one method of A2A 1.0's HTTP+JSON binding, `SendMessage`:

| | |
|---|---|
| Request | `POST /message:send` |
| Required header | `A2A-Version: 1.0`. The spec reads a request without it as version 0.3, so the responder refuses it with `400`. |
| Request body | A `SendMessageRequest`: `{"message":{"messageId":"…","role":"ROLE_USER","parts":[{"text":"…"}]}}` |
| Response | A `SendMessageResponse` carrying a task, `Content-Type: application/a2a+json` |
| Card declaration | `supportedInterfaces: [{"url": …, "protocolBinding": "HTTP+JSON", "protocolVersion": "1.0"}]` |

The e2e sends requests with `Content-Type: application/json`, and the responder does not check the request's media type. It implements no other method: no `GetTask`, no streaming, no push notifications.

**An agent with an eval gate needs a binding the eval speaks.** The operator sends an `EvalSuite`'s cases to the candidate itself, one `SendMessage` per case, and speaks two bindings of A2A 1.0 ([design 33](designs/33-jsonrpc-eval-binding.md)):

- It uses the first `HTTP+JSON` 1.0 entry in the card's `supportedInterfaces`, or the first `JSONRPC` 1.0 entry where there is none. A card with neither, such as a gRPC-only one, holds the candidate with `GatesPassed=False`, reason [`EvalBindingUnsupported`](reference/conditions.md#evalbindingunsupported).
- Over HTTP+JSON it posts to the entry's path with `/message:send` appended. Over JSON-RPC it posts a JSON-RPC 2.0 request, method `SendMessage`, to the entry's path exactly as the card writes it.
- The answer has to be a completed task, or a message, in the response to that one request. The eval does not poll, so a task still running when the response arrives fails the case. A JSON-RPC error fails it too, whatever the HTTP status.

With `A2A_BINDING=JSONRPC` the responder serves JSON-RPC at `/rpc` and nothing else. The e2e gates one revision of it that passes and one that is held.

Through the gateway, a caller reaches the agent with the `Host` header `<agent>.<agent-namespace>.<gateway.hostnameSuffix>` (`assayd.internal` by default). Under `auth: apikey`, or with no `expose` block, the caller also sends `Authorization: Bearer <key>`. The gateway checks the key and does not forward a request that fails. By default the agent can still receive an unauthenticated request directly: anything that can reach its revision Service bypasses the gateway. The [opt-in ingress NetworkPolicy](install.md#optional-ingress-networkpolicy) limits that path to configured Gateway and operator Pods on an enforcing CNI. It is not authentication and does not restrict egress. `docs/install.md` walks through the auth smoke test.

## What the operator injects

| Variable | Value | When |
|---|---|---|
| `ASSAYD_GATEWAY_URL` | The chart's `gateway.url`: where an agent sends outbound tool calls through the gateway. | Only when `gateway.url` is set. |
| `ASSAYD_TOOL_HOST` | The Host header to use with `ASSAYD_GATEWAY_URL` for MCP tool calls: `<agent>.<namespace>.tools.<suffix>`. | Only when `gateway.url` is set AND the agent has a complete `spec.tools` binding without a `hostPrefix` (design 30). |
| `ASSAYD_TOOL_TOKEN_FILE` | The path of a file holding the token to send with MCP tool calls. Read it for every request: Kubernetes replaces the token before its hour is up. | Only when `ASSAYD_TOOL_HOST` is set AND the binding sets `callerAuth: ServiceAccountToken` (design 32). |
| `ASSAYD_TOOL_HOST_<PREFIX>` | The same, for the binding with that `hostPrefix`: `<hostPrefix>.<agent>.<namespace>.tools.<suffix>`. `<PREFIX>` is the prefix in upper case, with `-` as `_`: `hostPrefix: ticket-files` gives `ASSAYD_TOOL_HOST_TICKET_FILES`. | Only when `gateway.url` is set AND `spec.tools` has a complete binding with that `hostPrefix` ([design 35](designs/35-multiple-tool-bindings.md)). |
| `ASSAYD_TOOL_TOKEN_FILE_<PREFIX>` | The path of that binding's own token. | Only when `ASSAYD_TOOL_HOST_<PREFIX>` is set AND that binding sets `callerAuth: ServiceAccountToken`. |
| `ASSAYD_AGENT_GATEWAY_URL` | Where to send calls to other Agents: the chart's `gateway.servingUrl`. It is not `ASSAYD_GATEWAY_URL`, whose listener serves only tools. | Only when the chart sets `gateway.enabled` AND the Agent sets `spec.agents` ([design 37](designs/37-agent-to-agent-identity.md)). |
| `ASSAYD_AGENT_TOKEN_DIR` | A directory with one token file for each Agent in `spec.agents`. The file's name is the `Host` to send: `<called agent>.<namespace>.agents.<suffix>`. An agent that lists the directory must follow symbolic links, which is how Kubernetes mounts the files, and skip names that start with `..`. | As `ASSAYD_AGENT_GATEWAY_URL`. |

**The `ASSAYD_` prefix is the operator's.** The Agent CRD refuses a `spec.runtime.env` name, or an `envFrom` prefix, that starts with `ASSAYD_`. The operator also appends its variables after yours, so its value wins in the container either way.

**Nothing restricts where an agent's traffic goes.** `ASSAYD_GATEWAY_URL` tells the agent where the gateway is. It does not stop the agent calling anything else.

Design 02 §11 names two more variables, `ASSAYD_KG_ENDPOINTS` and `ASSAYD_NATS_URL`. Neither is injected: nothing exists yet to produce a value for either. An agent should treat them as absent.

## Calling an MCP tool

Two agents' MCP clients have been measured through the gateway: the responder's `callTool` (`test/responder/main.go`), in `TestAnAgentCompletesATaskByCallingAToolThroughTheGateway`, and Google ADK's, in `TestTheGoogleADKExampleIsGatedPublishedAndHeldToItsTools`. What follows is what the responder does and what the gateway answered.

The responder speaks MCP 2025-06-18. The tool policy was also measured with test clients on agentgateway 1.8.1 ([evidence](research/mcp-2026-07-28-tool-policy-2026-12.md)):

- **2026-07-28:** the list, the refusal and the rate limit hold. This version sends no `initialize`, and repeats the method and tool name in the `Mcp-Method` and `Mcp-Name` headers. `TestOperatorEmittedToolPolicyWithSpecTools` checks it in CI.
- **2025-03-26 and 2025-11-25:** the list and the refusal hold. This was a run by hand.

| | |
|---|---|
| Endpoint | `POST <ASSAYD_GATEWAY_URL>/mcp`, MCP Streamable HTTP |
| `Host` header | `ASSAYD_TOOL_HOST`, the tool route's hostname the operator injects from `spec.tools` (design 30). Format: `<agent>.<namespace>.tools.<suffix>`. The gateway routes on it. The responder reads `ASSAYD_TOOL_HOST` first, then falls back to `MCP_TOOL_HOST` for backward compatibility. |
| Headers | `Content-Type: application/json` and `Accept: application/json, text/event-stream` on every request. `MCP-Protocol-Version` on every request after `initialize`. `Mcp-Session-Id`, echoed from the `initialize` response, when the server issued one. |
| Sequence | `initialize` with `protocolVersion: "2025-06-18"`, then `notifications/initialized`, then `tools/call`. |
| Response | Either JSON or Server-Sent Events, and the client cannot choose. agentgateway answers a successful exchange as SSE, even when the server answered JSON, and answers its own errors as plain JSON. On SSE, take the `data:` event whose `id` matches the request, not the first one. |
| A denied tool | Hidden from `tools/list` and refused on `tools/call` with JSON-RPC error code `-32602` and message `unknown resource`. Neither response names the tool or says an allowlist refused it. |
| Throttled call | HTTP 200 with MCP `result.isError: true` and rate-limit text, not HTTP 429. A refused `tools/call` spends the allowance too. |
| Credentials | None, unless the binding sets `callerAuth: ServiceAccountToken`. Then send `Authorization: Bearer <token>` on **every** request, `initialize` included, with the token read from `ASSAYD_TOOL_TOKEN_FILE` at that moment. No token, an expired one or one for another audience gets `401`. Another caller's valid token gets `403`. The gateway removes the token before it calls the MCP server. |

**`ASSAYD_GATEWAY_URL` unset means no tool calls.** The responder fails the task rather than calling anything else, and a real agent should too: it has no other address the gateway governs. Nothing enforces that, since no egress NetworkPolicy is created.

### When the Agent has several tool bindings (design 35)

Each binding in `spec.tools` has its own host, and behind it its own MCP server, allowlist, rate limit and caller check. New in 0.9.0.

- **Open one MCP connection per binding.** The endpoint is the same for all, `<ASSAYD_GATEWAY_URL>/mcp`; only the `Host` header picks the server. Tool lists are not merged. An agent written for one tool host needs a change to use a second.
- **Send each token only to its own host.** The gateway answers `401` to another binding's token where the host checks callers. Where it does not, the gateway passes the token on, and that MCP server could use it on the first binding until it expires.
- **A host that the serving revision does not use carries a gated candidate's own policy, from before its evals** ([design 39](designs/39-evals-under-own-tool-policy.md)). Without a gate it answers `404` until the revision that adds it is promoted. If a revision changes which server a host in use stands for, its calls during the gate still reach the old one, so add a binding with a new `hostPrefix` rather than repoint one.
- **Your agent may start before its tool host is up.** Its evals wait for the host, but its Pod does not. Connect when a task needs the tool, or try again, rather than once at start.
- **Two bindings may name one MCP server.** The Agent then has both allowlists, each with its own rate limit.

[Several tool servers for one Agent](install.md#several-tool-servers-for-one-agent) has the administrator's side.

### Tool policy limits (design 30)

- **Q1 (per-Agent, not caller isolation):** the policy is per Agent and binding, not per caller. Unless the binding sets `callerAuth`, any Pod that reaches the gateway and knows the host gets that Agent's tool policy. A Pod that calls the MCP server directly bypasses the gateway; no egress NetworkPolicy is created.
- **Q2 (per IP, per proxy):** the rate limiter counts per downstream IP (`source.address`) at each proxy replica. Callers behind one NAT or load balancer share a budget, and replicas count separately.
- **Ungoverned direct egress:** nothing stops an agent calling an MCP server directly ([#296](https://github.com/Quinyte/assayd/issues/296); an administrator can write a policy by hand, see [Restricting agent egress](install.md#restricting-agent-egress-not-managed-by-assayd)). The gateway governs tool calls only when the agent sends them through `ASSAYD_GATEWAY_URL` with the correct `Host`.
- **Evals use a revision's own tool policy only on the hosts that the serving revision does not use** ([design 39](designs/39-evals-under-own-tool-policy.md)): every tool of an Agent's first revision, a binding that a later one adds under a new `hostPrefix`, and the first tool of an Agent that has served without any. On a host in use they reach the serving revision's tools, so a changed list there is tested with the old one. The first tool is not there during the evals if the operator has no record that the serving revision has none. `GatesPassed` states the limit. See [Evals and tools](install.md#evals-and-tools).
- **A revision that has not passed its gate can call its own tools for real** on those hosts, and one that failed keeps them until another replaces it.
- **Publication is verified at the control plane:** `ToolPolicyApplied=True` means the operator verified the intended Backend and current Gateway reports for the route and policy; it does not mean every proxy has applied them. A stripped or absent route likewise does not prove withdrawal at every proxy. The operator-emitted policy was exercised on agentgateway 1.8.1 with one route and a single source IP for the limiter check.

### When the Agent must prove who it is (design 32)

With `callerAuth: ServiceAccountToken`, your agent needs a code change. A client that takes one fixed header value at start is not enough.

- **Read the file for each request.** A value read once stops working within the hour.
- **Do not log the token, and send it only to `ASSAYD_GATEWAY_URL`.** The tools listener is plain HTTP. Whoever copies the token can call this Agent's tools until it expires, up to an hour plus 60 seconds, even after the Pod is gone.
- **The gateway uses `Authorization` for this check**, so your agent cannot send its own `Authorization` header to the MCP server.
- **The eval gate catches a missing token only at a host that the serving revision does not use**, which is every host of a first revision, and only if a case needs the tool. Where the serving revision uses the host, the evals run under its policy. So an agent that never sends its token can pass them, be promoted, and then have no tools, if the revision before it had no such check.
- **The Pod runs as its own ServiceAccount**, not `default`. Image pull secrets attached to `default` stop applying.

[Checking who calls a tool](install.md#checking-who-calls-a-tool) has the administrator's side and the rest of the limits.

## Calling another Agent (design 37)

New in 0.10.0. An Agent that lists others in `spec.agents` gets a token for each, made out to that one Agent. The called Agent must also list the caller, in `spec.expose.a2a.agentCallers`. Both are in the same namespace. The responder does it in `callAgent` (`test/responder/main.go`), and `TestAnAgentCallsAnotherWithOnlyWhatIsInjected` runs it through the real gateway.

| | |
|---|---|
| Endpoint | `ASSAYD_AGENT_GATEWAY_URL` and the called agent's own A2A path. Do not use the URL in its card: the card does not name this address, and the token gets `401` at the other one. |
| `Host` header | The name of the token file in `ASSAYD_AGENT_TOKEN_DIR`: `<called agent>.<namespace>.agents.<suffix>`. |
| Credentials | `Authorization: Bearer <the file's content>`. Read the file for **each** request: Kubernetes replaces the token before its hour is up. |
| `401` | No token, an expired one, or one made out to another host. |
| `403` | The token is good, but the called Agent does not list this one. |
| `404` | The called Agent has no list, does not exist, or has never been published. |
| `500` | The called Agent's route is withdrawn or not ready, for example while its list is being changed. Try again later. |

- **Your agent needs this change.** A client that takes one fixed header value at start stops working within the hour.
- **Do not log a token, and send each only to its own `Host`.** The listener is plain HTTP. Whoever copies a token can call that Agent as this one until it expires, up to an hour plus 60 seconds, even after the Pod is gone.
- **The called agent is not told who called.** The gateway removes the token, and adds nothing in its place. It also says nothing about the user behind the call.
- **During its evals a candidate holds the same tokens**, so its calls reach the real Agents.
- **The Pod runs as its own ServiceAccount**, not `default`. Image pull secrets attached to `default` stop applying.

[An example](../examples/agent-to-agent/README.md) does it in one Python function, on the quickstart's cluster. [Letting Agents call each other](install.md#letting-agents-call-each-other) has the administrator's side and the rest of the limits.

## Sources

| Statement | Where it is enforced |
|---|---|
| Digest-pinned image; `ASSAYD_` prefix refused; default port `8080`; the card path — its default, its grammar and its 1024-character bound; Agent name at most 52 characters | `api/v1alpha1/agent_types.go` (CRD validation and defaults) |
| What the card path admits, what it refuses, that `path: ""` is refused, and that a stored one stays editable | `TestTheCardPathGrammarAndBoundAdmitWhatTheySay`, `TestMistakesAreRejectedWithActionableMessages`, `TestAnEmptyCardPathIsRefused` and `TestAStoredCardPathStaysEditable` in `test/envtest/` |
| A card path that reads as a host does not move the fetch | `TestTheCardPathCannotNameTheHost` and `TestTheProbesCardPathCannotNameTheHost` in `internal/controller/card_test.go` |
| Pull policy, security context, container port, no probes, no volumes except those that hold tokens | `internal/controller/agent_controller.go`, the rendered Deployment |
| Service port | `internal/controller/service.go` |
| Route forwards every path on the Agent's hostname | `internal/controller/httproute.go` |
| Card fetch, checks, reasons, retry interval, timeout | `internal/controller/card.go`, `internal/controller/agent_controller.go` |
| Anonymous probe of the card path | `internal/controller/authprobe.go` |
| Injected variables | `internal/controller/injectedenv.go` |
| The responder's binding | `test/responder/main.go`; A2A 1.0 shapes in `docs/research/a2a-v1.0-card-and-transport-2026-09.md` |
| The MCP call: endpoint, headers, sequence, SSE handling | `callTool` in `test/responder/main.go`; measured through agentgateway 1.8.1 in `test/e2e/mcp_test.go` |
| `ASSAYD_TOOL_HOST` priority over `MCP_TOOL_HOST` | `TestToolHostHeaderPriority` in `test/responder/main_test.go` |
| The token is read from `ASSAYD_TOOL_TOKEN_FILE` for each request | `TestTheToolTokenIsReadForEveryRequest` in `test/responder/main_test.go` |
| Several bindings: each host has its own server, tools, token and rate limit, and removing one leaves the other | `TestSeveralToolBindingsAreKeptApart` and `TestARemovedToolBindingStopsAlone` in `test/e2e/toolbindings_test.go` |
| Calling another Agent: the address, the token files, `401`, `403`, and the token not reaching the called agent | `TestAnAgentCallsAnotherWithOnlyWhatIsInjected` in `test/e2e/agentcalls_test.go` and `TestAnAgentIsCalledOnlyByTheAgentsItLists` in `test/e2e/agentcallers_test.go` |
| `401`, `403` and the token not reaching the MCP server | `TestAnOptedInAgentIsTheOnlyCallerOfItsTools` in `test/e2e/toolcaller_test.go` |
| Denied tool (`-32602 unknown resource`) and removal from `tools/list` | `TestOperatorEmittedToolPolicyWithSpecTools` in `test/e2e/mcp_test.go` |
| Throttled call (`result.isError: true`, rate-limit text) | `TestOperatorEmittedToolPolicyWithSpecTools` in `test/e2e/mcp_test.go` |
