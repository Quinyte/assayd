# Design 32: check which Agent is calling a tool

- **Status**: **The first slice was approved by the human on 2026-12-24 (ADR-0036 Amendment 3).** The first slice is the whole of this document as merged with that amendment. Two critique rounds. **Built** ([ADR-0038](../decisions/0038-service-account-tokens-for-tool-callers.md)), off by default. The human's approvals, by design and part, are listed in `docs/designs/README.md`.
- **Phase**: P1 · **Size**: M · **Issue**: [#81](https://github.com/Quinyte/assayd/issues/81) (the caller half; direct egress is [#296](https://github.com/Quinyte/assayd/issues/296)) · **Date**: 2026-12-24
- **Charter**: slow plane. The operator writes Kubernetes objects and gateway policy; agentgateway does the checking. No Pods, primitives or stateful dependencies are added.

## 1. Problem

Design 30 limits **which tools** a tool route allows. It does not check **who is calling** (design 30 Q1): any Pod that reaches the gateway and knows an Agent's tool host gets that Agent's tools.

## 2. Decision

**Use Kubernetes service account tokens.** Each opted-in Agent runs as its own ServiceAccount. Kubernetes puts a short-lived token, made out to that Agent's tool host, in a file in the Pod. The agent sends it with every tool call. The gateway refuses every other caller on that Agent's route.

The alternatives:
- **SPIFFE/SPIRE** is what ADR-0010 and FR-30 name, and a client certificate, unlike a token, cannot be copied off the wire and reused. But the chart installs no SPIRE. It needs a server, a node agent, a stored signing key (ADR-0035) and a SPIFFE-aware client in every agent.
- **Asking the API server about each token** also catches a deleted Pod. It puts a new assayd service on the path of every tool call.
- **API keys per Agent** do not expire, and assayd would have to store and rotate them.

ADR-0010 keeps SPIRE as the workload identity authority. The approval accepts service account tokens for tool calls until SPIRE is built, recorded in a new ADR when the code lands. FR-30 stays unmet.

**Measured first**, on the released 1.8.1 proxy with real tokens: [`caller-identity-agw-1.8.1-2026-12.md`](../research/caller-identity-agw-1.8.1-2026-12.md). That run had no agentgateway controller, so §5 owes every result again through the operator's own policy.

## 3. Interfaces

**API:** `spec.tools[].callerAuth: ServiceAccountToken`, optional. Absent means today's behaviour, and is left out of both the revision digest and the recorded tool intent, so an upgrade changes neither. Setting it makes a new revision. The serving revision's recorded intent carries the field to the policy.

**In the run namespace**, for an opted-in Agent only:
- a ServiceAccount of its own, `assayd-agent-<Agent name>`, with no RoleBinding, created before the Deployment. The operator refuses to adopt one it did not create, and keeps it until the Agent is deleted, so a rollback still works;
- a read-only projected volume with one token: audience `<agent>.<namespace>.tools.<suffix>` (the value of `ASSAYD_TOOL_HOST`), `expirationSeconds: 3600`. `automountServiceAccountToken` stays `false`;
- `ASSAYD_TOOL_TOKEN_FILE`, the path of that file.

**The agent** reads the file **for each request** and sends `Authorization: Bearer <token>`. Kubernetes replaces the file before the token expires, so a value read once at start stops working.

**On the Agent's tool policy**, under `traffic`, beside the tool allowlist:
- `jwtAuthentication`: `Strict`, one provider: the cluster's issuer, that audience, and the cluster's public keys inline;
- `authorization`: `Require` `jwt.iss == "<issuer>" && jwt.sub == "system:serviceaccount:<run namespace>:<ServiceAccount>" && "<audience>" in jwt.aud`.

It must be `Require`, because rules from other policies add up and an `Allow` elsewhere would admit a caller ours does not. It must repeat the issuer and the audience, because another policy can replace the token check on the route. A subject test alone would then trust that policy's issuer, and without the audience a token this Agent sent to some other service would open its tools. Both were measured.

**Public keys.** The operator reads the issuer and keys from the API server (`/.well-known/openid-configuration`, `/openid/v1/jwks`) every 60 seconds, once per install. It refuses an empty issuer, an empty key set or a symmetric key.

**RBAC** adds, cluster-wide like the operator's other rules, `get`, `create` and `delete` on `serviceaccounts`, and `get` on those two URLs. It does not add `serviceaccounts/token`: the operator never holds an Agent's token.

## 4. Behaviour

- **Publishing.** The policy is attached before the route gets its backend, as in design 30. Until the keys have been read once, an opted-in Agent has no route, and a route published without the check is withdrawn: `ToolPolicyApplied=False`, reason `ToolCallerKeysUnavailable`. If a later read fails, or the operator restarts and cannot read them, a route already published with the check keeps the keys in its policy and the condition says so.
- **Key rotation.** A changed key set is a policy change like any other: the route is withdrawn and published again, so **every rotation interrupts that Agent's tools briefly**. Changing keys in place was cut, because the operator checks its whole policy against a recorded checksum. A token signed by a new key is refused until the next read reaches the gateway. A **removed** key stays trusted until then too, and for as long as the operator is down.
- **Promotion.** The check follows the serving revision, so promoting an opted-in revision cuts off tools for the previous one's Pods, and rolling back to a revision without the field removes the check. **It starts after the switch, not with it.** Agent traffic moves first, and the old unchecked route is withdrawn on a later pass. It stays open while the operator is stopped, or cannot confirm the tool listener's admission or the other policies; except when stopped, the operator reports `ToolPolicyApplied=False`.
- **The gate does not test this.** A candidate's evals run under the serving revision's policy (design 30's accepted limit). An agent that never sends its token passes them, is promoted, and then loses its tools.
- **Status.** The `ToolPolicyApplied` message names the ServiceAccount being checked, or says `the caller is not checked`. The second also shows an upgrade that skipped the CRD step, where the API server drops the new field.
- **Other policies**, checked only when the serving revision is opted in. An HTTP authorization policy with `inheritance: Override` on the Gateway, its `tools` listener **or this route** can remove our rule, so the route is withdrawn with `ToolPolicyOverridden`. Any other policy that sets a token check on this route is reported and not withdrawn: if it wins, our rule still refuses every token but this Agent's own.

## 5. Evidence owed before this is called done

Each row runs through the operator's own policy and the real controller, in `test/e2e` unless it says otherwise.

| # | Assertion | Falsifier (a mutation that must fail the row) |
|---|---|---|
| C1 | The right Agent lists and calls its allowed tool, an unlisted tool is still refused, and the MCP server receives no token | Name another ServiceAccount in the rule; set `preserveToken` |
| C2 | Another Agent's Pod, holding a token with **this** Agent's audience, gets 403. So does the same ServiceAccount name in another namespace | Drop `authorization` |
| C3 | A Pod with no token gets 401 | `Permissive` and no `authorization` |
| C4 | The Agent's token for another audience, or for the API server, gets 401 | Drop `audiences` |
| C5 | A real 10-minute token gets 401 once it is 60 seconds past expiry, the gateway's fixed allowance. No operator setting can break this, so its control is an unexpired token getting 200 | — |
| C6 | The reference responder uses a token file that was replaced after it started (unit test). The kubelet replacing a **one-hour** token is not run | Cache the first read |
| C7 | On a throwaway cluster, rotate the signing key: a new-key token is admitted, a removed key's token gets 401, and the length of the interruption is recorded | Stop the re-read; append keys and never drop one |
| C8 | Upgrade from the published v0.8.0 (`hack/upgrade-test.sh`) with a live tool Agent **and** a Gateway-level `Override` authorization policy that admits it: same revision, Pod UIDs, policy and working tools. Then remove that policy and opt in: C1 to C3 hold | Put the absent field in the digest; run the new policy check on Agents that did not opt in |
| C9 | With a plain Gateway-level `Allow`, the right Agent gets 200 and another Agent 403. With an older token check on the route, first from a foreign issuer and then from the cluster's issuer with no audience, a token carrying our subject but not our issuer or audience gets 403, and the policy is reported | Change `Require` to `Allow`; drop the issuer; drop the audience; drop the report |
| C10 | With an `Override` authorization policy on the Gateway, and then a newer one on the route, the route is withdrawn. What the gateway does without the withdrawal is recorded with the operator stopped | Remove the check for either target |
| C11 | A non-root container with no `runAsUser` reads the token file | Mode `0600` |
| C12 | envtest: a ServiceAccount someone else made is refused; with no keys, an unchecked route is withdrawn on opting in; a failed re-read, and a restart with no keys in memory, keep a checked route and say so; rolling back removes the check; status says `not checked` without the field; recorded intent carries the field | Adopt it; leave it published; withdraw; keep the check; drop the message; drop the field from the intent |

## 6. Questions for the owner, each decided as recommended on 2026-12-24

- **Q1: which method?** Service account tokens now, SPIRE later. They need nothing installed.
- **Q2: on by default?** No, opt-in for v0.9. An agent that does not send the token loses its tools, so turning it on for everyone breaks every existing Agent.
- **Q3: how long does a token last?** One hour, fixed. Kubernetes renews at about 80% of the lifetime, so in the worst case tools survive about 12 minutes of API server outage. Ten minutes, the shortest allowed, limits a stolen token more and survives about 2.

## 7. What it does NOT do (to be stated in the install, status and agent-contract text)

- **It needs a change in the agent**, so FR-1's "no agent-code changes" does not hold for it. A client with one fixed header value is not enough.
- **The token is a bearer secret, and the `tools` listener is plain HTTP.** Whoever copies it can act as that Agent until it expires, up to an hour plus 60 seconds. Deleting the Pod does not stop it. Neither does deleting the Agent, if one of the same name is made again.
- **It trusts the run namespace.** Anyone who can create Pods or request tokens there can act as its Agents (ADR-0029's boundary).
- **Opt in without changing `backendRef` in the same revision.** Until promotion, the candidate's calls go through the serving revision's policy, which passes the token on to the old MCP server. That server could use it on this Agent's route.
- An opted-in agent cannot send its own `Authorization` header to the MCP server.
- **It protects one Agent's route, not the MCP server.** If an Agent that has not opted in uses the same server, its route is still open to any Pod.
- It does not survive going back to v0.8.0, which ignores the field and publishes the route without the check.
- It does not stop an agent going around the gateway (#296), or say which user an agent acts for.
- `ToolPolicyApplied=True` is still a control-plane report, not proof that every proxy applied the policy.

**Reusable for Agent-to-Agent identity** (its own design, later): the per-Agent ServiceAccount, the key re-read, and the issuer, subject and audience rule. That design needs a token for the called Agent's audience, and a way to say which Agents may call.

## 8. Amendments

**A1 (2026-12-24, from the code review of #359).** §4 as written promised two bounds that a stopped pass does not keep. A pass stops early while a referenced ConfigMap or Secret of the current spec cannot be resolved, and before A1 it then left an opted-in Agent's old keys in place for as long as that lasted.
- **Key rotation:** the pass over the recorded publication now compares the policy's keys with the last good read, and withdraws the route when they differ. The route comes back once a full pass can publish the new keys. A removed key still stays trusted while the operator is down, or cannot read the keys or the tool admission authority.
- **Promotion:** the old unchecked route also stays open while the current spec cannot be resolved after the switch. `ToolPolicyApplied` then stays `True` and says `the caller is not checked`.
- **Publishing:** the note that the keys are not fresh is added by a full pass only.

**A2 (2026-12-28, [#375](https://github.com/Quinyte/assayd/issues/375), design 39).** §4's "The gate does not test this" now holds only on a host that the serving revision uses. On any other, such as every host of a first revision, the candidate's evals meet its own check, and an agent that never sends its token fails a case that needs the tool.
