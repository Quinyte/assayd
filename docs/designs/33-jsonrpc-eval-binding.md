# Design 33: evals over A2A's JSON-RPC binding

- **Status**: **The first slice was approved by the human on 2026-12-24 (ADR-0036 Amendment 2).** The first slice is the whole of this document as merged with that amendment. Two critique rounds. The human's approvals, by design and part, are listed in `docs/designs/README.md`.
- **Phase**: P1 · **Size**: S · **Date**: 2026-12-24 · **Issue**: [#337](https://github.com/Quinyte/assayd/issues/337)
- **Track**: ADR-0036 item 2. Design 16 is frozen (item 3), so this is its own page. ADR-0036 Amendment 2 puts it in scope.
- **Charter**: slow plane only. No pod, primitive, CRD field or dependency is added.

## 1. Problem

The eval client speaks one binding, `HTTP+JSON` 1.0 (design 16 §1.1 step 2). A gated agent whose card declares only `JSONRPC` is held under `EvalBindingUnsupported`, however good its answers. Google ADK's `to_a2a` serves such a card.

This design does not reach every framework that offers JSON-RPC ([`docs/research/a2a-jsonrpc-frameworks-2026-12.md`](../research/a2a-jsonrpc-frameworks-2026-12.md)):

| Framework | With this design |
|---|---|
| Google ADK 2.17.1 on `a2a-sdk` 1.x (tested on 1.4.1; on 0.3.x its card does not register) | **Can pass**, if its card registers. The card's `name` must equal the Agent's, and ADK's default card uses the ADK agent's name, which cannot hold a hyphen. An Agent name can hold no underscore or capital. So the name is one lowercase word, or the author passes ADK an `agent_card` |
| fasta2a 2.1.1 | **Still held.** Once its card carries the Agent's name, the reason becomes `TaskNotCompleted`: it answers `TASK_STATE_SUBMITTED` at once, where A2A §3.2.2 says the operation must wait |
| kagent 1.1.1 | **Still not gated.** Its Python runtime serves gRPC only on the Pod. Its JSON-RPC endpoint is one shared controller, not a revision's Service (design 29) |
| CrewAI 1.15.54 | **Still held** under `EvalAwaitingCard`. It serves an A2A 0.3 card, which does not register (`CardNoInterfaces`) |

## 2. Decision

For a JSON-RPC run only, this replaces the join in design 16 §1.1 step 2 and the request in step 5, and puts an envelope around step 6's answer. The rest of §1.1's behaviour applies unchanged: the digest match, the candidate's own Service address, the claim before the send, at most one send per case, no redirect, no proxy, the 1 MiB and timeout bounds, and what is recorded.

**Which interface.** The first `HTTP+JSON` 1.0 entry, as today. Only a card with no such entry falls to its first `JSONRPC` 1.0 entry. A refused entry is still never passed over for a later one. This departs from A2A §8.3.2, which tells a client to prefer the earlier of the entries it supports: a card listing `JSONRPC` first is still evaluated on `HTTP+JSON`. Following the order would move agents that pass today to another endpoint.

**Which path.** The JSON-RPC entry meets today's refusals in today's order: a URL that does not parse, a query or fragment, a path outside the allowlist, a tenant. Its path is then used **exactly as the card wrote it**, with nothing trimmed or appended; an empty path is `/`. ADK answers `307` for `/sub-agent/` when it serves `/sub-agent`, and the eval follows no redirect. Last come the suffix refusal below, the 1024-character bound and the leading `/`.

**How a run remembers its binding.** `status.eval.endpointPath` already fixes a run's endpoint, and now its binding: a path ending in `/message:send` is `HTTP+JSON`, any other is `JSONRPC`. Every path recorded before this change ends that way, because step 2 appends it. A JSON-RPC entry whose own path ends in `/message:send` is refused under `EvalBindingUnsupported`, so the two never meet.

**The request.** `POST`, `Content-Type: application/json`, `A2A-Version: 1.0`, and the body `{"jsonrpc":"2.0","id":<fresh string>,"method":"SendMessage","params":<the SendMessageRequest step 5 sends>}`.

**The answer.** A well-formed answer has status `200` and a UTF-8 JSON body with no duplicate key, whose `jsonrpc` is `"2.0"`, whose `id` is the string sent, and which holds exactly one of `result` and `error`. A `null` member counts as absent, as it does today.

| Answer | Outcome |
|---|---|
| not well-formed, or an `error` | `ProtocolError`. `a2a-sdk` sends its errors with status `200`, so the status alone does not show one |
| a `result` | step 6's table, with `result` in place of the body |

## 3. Failure modes and security

- **Upgrade.** A run in progress resumes on `HTTP+JSON`. A candidate held today for its binding is sent its suite when the operator is upgraded, with whatever model spend and tool calls its cases cause. It takes traffic if it passes. If it fails, that is **final for the revision and suite**, and a new revision or an edited suite is what runs again. Release notes must say this.
- **Downgrade during a JSON-RPC run.** The older operator posts the old request to the recorded path. The remaining cases should fail, with the same finality. A JSON-RPC envelope has no top-level `task` or `message`, so it cannot be read as a pass.
- **What a card can now choose.** The eval's `POST` could only reach a path ending in `/message:send`. Now it can reach any admitted path. It still goes only to the candidate's own Service, and carries no credential.
- **Refusals.** All are `EvalBindingUnsupported`. The message names the binding judged, both when the card declares neither, and none when the interfaces do not decode.

## 4. Alternatives rejected

- **A `status.eval.binding` field.** Helm does not upgrade CRDs. On a CRD not yet updated, the existing `EvalRecordNotKept` check would hold every gated candidate, `HTTP+JSON` ones included, until the CRD is applied. `make upgrade-test` also holds the CRDs identical to v0.6.0's. For the same reason the field's description is left alone, and `internal/refgen/reasons.yaml`, the source of `docs/reference/conditions.md`, states what the path means. `docs/agent-contract.md` and design 02 §5's binding row change with the code.
- **Polling `GetTask` after an unfinished answer.** It would admit fasta2a, at the cost of a second method, a poll loop inside the case timeout and a rule for a restart in the middle, to accept an answer A2A does not allow.

## 5. Evidence required

Each row is mutation-checked. "Held" alone proves nothing, because today's operator holds these agents, so every held row asserts `GatesPassed=False/EvalFailed` and the case's own reason.

- **Unit**: the selection order; each refusal on a JSON-RPC entry; the path kept as written; the two bindings told apart for every admitted path; the request bytes; every envelope fault; an `error` with status `200`; a failed task; good and bad answers; and that today's request and scoring, against a JSON-RPC server, do not pass.
- **envtest**: a JSON-RPC-only candidate is promoted on good answers, and held for `Mismatch`, `ProtocolError` and `TaskNotCompleted`. A restarted controller resumes on the recorded binding **although the card now declares the other one**, in both directions.
- **e2e, on k3d**: `test/responder` in a JSON-RPC-only mode, one good revision and one bad. The kind lane runs no responder test (design 02 §5).
- **Existing rows** that use a JSON-RPC-only card as the unusable one, design 16's exempt-`Lock` row among them, move to a gRPC-only card. That row's "for example only a JSON-RPC 1.0 interface" is superseded here. All other `HTTP+JSON` rows pass unchanged.
- **Against ADK**: the client's own code against a running ADK server, recorded in the research note. ADK in CI is separate work ([#338](https://github.com/Quinyte/assayd/issues/338)).

## 6. Owner decisions (2026-12-24)

Both were decided as recommended.

1. **This design is accepted, with its departure from A2A §8.3.2, and so is ADR-0036 Amendment 2.**
2. **Polling is left out, so fasta2a agents stay held.** If polling came later, a pair that had already failed would still need a new revision or an edited suite.
