# What agent frameworks send on A2A's JSON-RPC binding

Read and measured 2026-12-24, for design 33. Framework versions are the newest on PyPI that day. The A2A specification is `a2aproject/A2A` at tag `v1.0.1`, `docs/specification.md`.

## What the specification requires

- **§9.1**: JSON-RPC 2.0 over HTTP(S), `Content-Type: application/json` for requests and responses, method names in PascalCase.
- **§9.2, §3.6.1**: service parameters travel as HTTP headers. A client must send `A2A-Version`; an empty value means 0.3.
- **§9.4.1**: `SendMessage`. `params` is a `SendMessageRequest`, `result` a `SendMessageResponse`. The request goes to the interface's `url` itself, with no suffix.
- **§8.3.2**: a client selects the first transport it supports, preferring earlier entries. Design 33 departs from this, and says why.
- **§9.5**: an error is the JSON-RPC `error` object.
- **§3.2.2**: with `return_immediately` unset, the operation must wait until the task reaches a terminal or an interrupted state.

## Google ADK: works

`google-adk` 2.17.1 on `a2a-sdk` 1.4.1, an agent named `demo` wrapped by `to_a2a` with a stub model, run locally. The requests were sent with `curl` in the shape design 33 gives.

| Request | Answer |
|---|---|
| the card | one interface: `protocolBinding` `JSONRPC`, `protocolVersion` `1.0`, `url` with no trailing `/` |
| `SendMessage` to `/` | `200`, `result.task` with `TASK_STATE_COMPLETED` and the answer in `artifacts[].parts[].text`; `id` echoed |
| the same, the model raising an error | `200`, `result.task` with `TASK_STATE_FAILED` |
| the same, without `A2A-Version` | `200`, `error.code` `-32009` |
| an unknown method | `200`, `error.code` `-32601` |
| `POST /message:send` | `404` |
| with `rpc_path="/sub-agent"`: `POST /sub-agent` | `200` |
| with `rpc_path="/sub-agent"`: `POST /sub-agent/` | `307` |

`a2a-sdk` answers every JSON-RPC error with HTTP `200`, so a client that reads only the status misses them.

assayd's own eval client was then run against the same servers, choosing the path from the card each served:

| Agent | Path chosen | Right answer | Wrong answer | Model raising an error |
|---|---|---|---|---|
| ADK, default path | `/` | passes | `Mismatch` | `TaskNotCompleted` |
| ADK, `rpc_path="/sub-agent"` | `/sub-agent` | passes | `Mismatch` | `TaskNotCompleted` |
| `fasta2a` 2.1.1 | `/` | `TaskNotCompleted` | `TaskNotCompleted` | `TaskNotCompleted` |

That run was by hand, with no cluster: nothing in CI runs ADK.

Two things stop an ADK agent before its evals, both read in source:

- **The name.** `to_a2a` builds a card whose `name` is the ADK agent's name, which `BaseAgent.validate_name` requires to be a Python identifier, so it has no hyphen. assayd registers a card only if its `name` equals the Agent's, and an Agent's name matches `^[a-z]([a-z0-9-]*[a-z0-9])?$`, so it has no underscore or capital. `root_agent` can never match. A lowercase word such as `demo` can, and so can any name when the author passes `to_a2a` an `agent_card`.
- **The SDK.** ADK 2.17.1 accepts `a2a-sdk>=0.3.4,<2`. On 0.3.x it builds a 0.3 card, which assayd does not register.

## fasta2a: declares it, does not wait

`fasta2a` 2.1.1, run locally. It declares `JSONRPC` 1.0 and accepts `SendMessage`, and answers at once with `TASK_STATE_SUBMITTED`. Its `TaskManager.send_message` starts the task and returns it without waiting, whatever `return_immediately` says. Its default card name is `My Agent` (`fasta2a/applications.py`), which can never equal an Agent's name, so the author must set one before the card registers at all.

## kagent: gRPC on the Pod

`kagent-core` and `kagent-adk` 1.1.1, read and not run. Only the Python runtime was read. Its `A2AServer` serves gRPC only on the agent's Pod. JSON-RPC is served by kagent's shared controller (design 29 §1), which is not a revision's Service.

## CrewAI: A2A 0.3

`crewai` 1.15.54, read and not run. It pins `a2a-sdk~=0.3.10` and declares protocol version `0.3.0` by default, in the 0.3 card shape. That shape has no `supportedInterfaces`, so assayd refuses the card at registration (`CardNoInterfaces`) and its eval never starts.
