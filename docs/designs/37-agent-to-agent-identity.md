# Design 37: which Agents may call an Agent

- **Status**: **The first slice was approved by the human on 2026-12-25 (ADR-0036 Amendment 4)**, to be built in v0.10. The first slice is the whole of this document as merged with that amendment. Two critique rounds; the edits that answer the second had no independent review. Both sides are built ([#382](https://github.com/Quinyte/assayd/issues/382)); the upgrade evidence (§5 D8) is TEST 7 of `hack/upgrade-test.sh`. Where each row is measured, and three corrections to this text, are in A3. The human's approvals, by design and part, are listed in `docs/designs/README.md`.
- **Phase**: P1 · **Size**: M · **Issue**: [#342](https://github.com/Quinyte/assayd/issues/342) · **Date**: 2026-12-25
- **Track**: ADR-0036 item 2. Designs 03 and 16 are frozen (item 3), so this is its own page.
- **Charter**: slow plane. The operator writes Kubernetes objects and gateway policy; agentgateway does the checking. No Pods, primitives or stateful dependencies are added.

## 1. Problem

An Agent that calls another Agent through the gateway must hold an API key. The gateway admits any key whose group is the called Agent's namespace, so it cannot tell which Agent is calling, or refuse one Agent and admit another. An administrator has to create, hand out and rotate those keys.

A2A 1.0 leaves this to the platform: a caller sends HTTP credentials and the server must refuse bad ones, but nothing says how one agent proves which agent it is ([what the spec says](../research/agent-to-agent-agw-1.8.1-2026-12.md#what-a2a-10-says)).

## 2. Decision

**Reuse design 32's Kubernetes service account tokens, on a second route with its own address.** The called Agent lists the Agents that may call it. Each calling Agent gets a one-hour token made out to that one called Agent. The gateway admits only listed Agents at the called Agent's **agents host**. Callers with API keys keep the address and policy they use today.

**Why a second route.** Measured on the 1.8.1 proxy ([note](../research/agent-to-agent-agw-1.8.1-2026-12.md)): one route admits both kinds of caller only when both checks are weakened to optional or permissive. A caller with no credential then gets 403, and the operator accepts an API-key policy only when that caller gets 401. A second route keeps both checks strict and leaves frozen design 03's policy alone.

**Why its own address.** The second route could also share today's address and be chosen by a request header (measured, works). With its own address, one name is the host, the token's audience and the token file's name. The owner chose the second address (Q2).

The alternatives to tokens:
- **An API key for each calling Agent** needs nothing new at the gateway, but keys do not expire, and assayd would have to store and rotate them.
- **SPIFFE/SPIRE** stays the long-term authority (ADR-0010, ADR-0038). A client certificate cannot be copied and reused like a token, but nothing in assayd installs SPIRE.
- **Design 06's token exchange** also carries the user behind a call. It needs an identity provider, and is not approved.

## 3. Interfaces

**The called Agent:** `spec.expose.a2a.agentCallers`, an optional list of 1 to 64 `{name}`. Each names an Agent **in the same namespace**. The CRD refuses it unless `auth` is `apikey`: with `none` anyone may call already, and `oauth` does not compile yet.

**The calling Agent:** `spec.agents`, an optional list of 1 to 16 `{name}`: the Agents it calls, in the same namespace. The CRD refuses both lists with `spec.external`, which has no Pod and no route. Both are lists of objects so that a namespace can be added later. An Agent may not name itself.

**Revisions.** `spec.agents` changes the Pod, so it makes a new revision, like `spec.tools`. `agentCallers` itself does not (§4). But an Agent with no `expose` block, which means API keys, must add the block with `auth: apikey` to hold the list, and adding the block does make a gated revision once. Absent, both fields are left out of the revision digest.

**In the calling Agent's Pod**, when `spec.agents` is set and the gateway is on:
- it runs as its own ServiceAccount, `assayd-agent-<name>`, the one design 32 creates, under the same rules;
- one read-only projected volume holds a token for each entry of `spec.agents`: audience `<called agent>.<namespace>.agents.<suffix>`, `expirationSeconds: 3600`. **The file's name is that host**;
- `ASSAYD_AGENT_TOKEN_DIR` is the volume's directory;
- `ASSAYD_AGENT_GATEWAY_URL` is the chart's `gateway.servingUrl`, the listener that serves Agents. The existing `ASSAYD_GATEWAY_URL` is the tools listener, where this route cannot attach.

To call an Agent, the agent sends the request to `ASSAYD_AGENT_GATEWAY_URL` with the `Host` header set to the file's name and `Authorization: Bearer <the file's content>`. It reads the file for each request.

**For the called Agent**, in its run namespace on the serving listener: a route for the host above, to the same Service as the Agent's own route, and one `AgentgatewayPolicy` for it. The policy is design 32's caller check, rendered by the same function, with a list of subjects in place of one: `jwt.sub in [<the listed Agents' ServiceAccounts>]`. The issuer, the audience and `Require` stay as they are there. **A tool policy's own rule stays byte for byte as it is**, because the operator withdraws a tool route whose policy no longer matches.

The names use a new concern, `agents`, in the operator's naming rule. Agent names contain no dots, so this host cannot be another Agent's address. The chart's admission policies already reserve routes on that listener, and gateway policies in run namespaces, to the operator. The keys come from design 32's re-read. No new RBAC is needed.

**Status of the called Agent:** a condition, `AgentCallersApplied`, present while the list is set, and after that until its route and policy are gone. It names the Agents that may call, and like `ToolPolicyApplied` it never changes `Ready`. Beside it is a record of the published route and policy (names, UIDs, checksum), like `status.toolPolicy`.

## 4. Behaviour

- **Publishing.** As in design 32: the route is created with no backend, the policy is attached and confirmed from the gateway's own status, and only then does the route get its backend. Until the keys have been read once, nothing is published: `AgentCallersApplied=False`, reason `CallerKeysUnavailable`. After a restart that cannot read them, a published route keeps the keys in its recorded policy, and the condition says so.
- **The list follows the Agent's current spec**, not a revision, as its API-key policy does (ADR-0034 F2). An edit takes effect without a new revision, and a rollback does not bring back a caller that was removed. Design 02 A25 also makes every other `expose` field part of the gated revision; this list is not (Q3).
- **Any policy change withdraws the route first**, then publishes it again. So an edit to the list or a rotation of the cluster's keys briefly interrupts **every** calling Agent of that Agent. API-key callers are not affected.
- **When the pass stops early**, because the called Agent's current spec names a Secret that is missing for example, the recorded policy is still compared with the current list and keys, and a difference withdraws the route (design 32 A1). While the operator is stopped, the old list and keys stay in force.
- **Removing a caller stops its new calls once the proxy has applied the change.** A stream that is already open runs on (measured on the proxy alone).
- **Promotion and rollback.** The route points at the serving revision and moves after the Agent's own route, so for a moment the two can serve different revisions.
- **Removing the list** deletes the route, then the policy. Deleting the Agent withdraws both of its routes before its Pods go. With the gateway disabled nothing is published, a published agents route is withdrawn as a tool route is, and the condition says so. A host longer than 253 characters is refused in the condition, as for tools.
- **Other policies**, covered in the same three places as design 32 §4. An HTTP authorization policy with `inheritance: Override` on the Gateway, its serving listener **or this route** can remove our rule, so the route is withdrawn with reason `AgentCallersOverridden`. Any other policy there that adds a credential check can refuse listed callers, so it is reported and not withdrawn.

**How a refused call is reported:**

| Who | What they see |
|---|---|
| The calling agent | `401`: no token, or one that is expired or made out to another host. `403`: a good token from an Agent that is not on the list. `404`: the called Agent has no list, does not exist, or has never been published. `500`: the route has no backend, because it is withdrawn or its check is not confirmed yet |
| The gateway's log | The refused caller's ServiceAccount, for a `403` |
| `AgentCallersApplied` on the called Agent | Which Agents may call |

assayd does not count refused calls. **A mismatch between the two lists shows in no status**: it shows only as the `403` or `404` that the calls get, or as a listed Agent that holds no token. Comparing the lists was cut, because the answer goes stale whenever the other Agent changes.

**Agents that exist today** set neither field and get no new object, no restart and no change to their address, policy or keys. The CRD has to be applied by hand on upgrade, as always. Until it is, the API server drops both fields: a called Agent then shows no `AgentCallersApplied`, and a calling Agent's Pod gets no token directory. **Remove both fields before going back to an older operator**, which would leave the agents route in place with its last list and never clean it up.

## 5. Evidence owed before this is called done

Every row is measured since 2026-12-26; A3 says where. Before the build, only the proxy was, from a config file with tokens signed by a test key. Each row below runs through the operator's own policy and the real controller, in `test/e2e` unless it says otherwise.

| # | Assertion | Falsifier (a mutation that must fail the row) |
|---|---|---|
| D1 | A listed Agent's Pod, using only its injected variables and mounted token, gets 200 from another Agent, and the called agent receives no token | Inject the tools listener's URL; name another ServiceAccount in the rule; set `preserveToken` |
| D2 | An Agent that is not listed gets 403 with a token for the **right** audience | Drop `authorization` |
| D3 | A listed Agent's token for another Agent, for its own tool host, or for the API server gets 401. No token gets 401 | Drop `audiences`; `Permissive` with no rule |
| D4 | At the API-key address, an Agent with a list still answers 200 to a right key and 401 to none, and an agent token gets 401. The right key gets 401 at the agents host | Put both checks on one route |
| D5 | Removing one of two callers: its new calls get 403, the other's get 200, and the called Agent keeps its revision and Pod UIDs. The length of the interruption is recorded | Put the list in the digest; render the policy from the serving revision |
| D6 | Promote and roll back the called Agent under calls: the agents host follows the serving revision. After a rollback, a caller removed before it still gets 403 | Leave the route on the first revision; take the list from the revision |
| D7 | On a throwaway cluster, rotate the signing key: a new-key token is admitted, and a removed key's token gets 401 | Stop the re-read |
| D8 | Upgrade from the published release before this one, with two live Agents, one of them using `callerAuth`: same revisions, Pod UIDs, routes and policies, and no `AgentCallersApplied`. Then set both fields: D1 to D3 hold | Put the absent fields in the digest; render a tool policy's one subject as a list |
| D9 | With an `Override` authorization policy on the Gateway, and then a newer one on the agents route, that route is withdrawn; with a Gateway-level API-key check, it is reported. Design 32's C9 covers `Require`, the issuer and the audience, because the same function renders them | Remove the check for either target; remove the report |
| D10 | An Agent with both `callerAuth` and `spec.agents` mounts both kinds of token under one ServiceAccount, and each works only at its own host | Give both volumes one audience |
| D11 | envtest: no keys, no published route; a restart with no keys keeps a published one; a removed caller withdraws the route while the current spec cannot be resolved; turning the gateway off withdraws a published one; removing the list, and deleting the Agent, remove the route and the policy; a list with `auth: none` or `spec.external` is refused | Publish first; withdraw at restart; skip the early comparison; leave it published; leave the objects; drop either rule |

## 6. Questions for the owner, each decided as recommended on 2026-12-25

- **Q1: which method?** The service account tokens already chosen for tool calls, until SPIRE is built. One method, one key re-read, nothing to install.
- **Q2: a second address, or a marker header on today's address?** A second address. A header would suit a client that follows the called Agent's card, but forgetting it turns a good call into a `401` that looks like a bad key.
- **Q3: should a list edit also make a gated revision, as every other `expose` field does (design 02 A25)?** No. The policy follows the current spec either way, so an edit takes effect equally fast. A revision would only add an eval run and a rollout of the called Agent, whose Pod does not change. Either way, a removal that a proxy failed to apply still reads `AgentCallersApplied=True`. That gap is why the owner chose A25.
- **Q4: same namespace only?** Yes, for the first version. An Agent in another namespace keeps using an API key. Admitting it by token needs proof that its run namespace is the operator's own and not one somebody made under the same name.
- **Q5: should the called agent be told who called?** Not in the first version. The gateway can set a header (measured), but anything that reaches the Pod directly could forge it.
- **Q6: when to build?** v0.10. This rests on all of design 32, which has not been in a release yet.

## 7. What it does NOT do (to be stated in the install, status and agent-contract text)

Design 32 §7's limits hold here too: a bearer token over plain HTTP that works for up to an hour plus 60 seconds after it is copied, trust in the run namespace, a change in the calling agent (so FR-1 does not hold for it), a Pod that goes around the gateway, and a condition that is a control-plane report. So does the move off the `default` ServiceAccount, whose image pull secrets stop applying. Beyond those:

- **It does not close the API-key address.** A calling Agent that also holds a key still gets in there. There is no Agents-only setting: with no key in the namespace, every API-key Agent there reads `Ready=False`, `ApiKeySourceEmpty`. To admit Agents only, write one key and give it to nobody.
- **A client that follows the called Agent's card uses the wrong address.** The card names one URL, assayd does not rewrite it, and a token sent to the API-key address gets 401.
- **The called agent is not told which Agent called**, so it cannot limit tasks to the caller that made them, as A2A §13.1 asks. API-key callers are in the same position today.
- **It says nothing about the user behind a call** or a chain of Agents. That is design 06.
- **An Agent that is deleted and made again under the same name is the same caller.**
- **A calling Agent's candidate revision holds the same tokens while its evals run**, so its calls reach the real called Agents.

## 8. Amendments

**A1 (2026-12-26, from the code review of the called side).** Three cases that §4 left open:
- **A policy that the Gateway stops accepting** withdraws a published agents route, with reason `AgentCallersPolicyRefused`. §4 confirms the policy before publishing and does not say what happens when the Gateway refuses it later. The proxy may then no longer check the callers, so the route does not stay up on it. While the Gateway has only not reported yet, the route stays.
- **Removing the list waits for the Gateway's report only while one can come.** The operator takes the backend off the route first. It then waits while the Gateway exists, can be read, is not being deleted, and has neither reported on the route nor refused it, and while the route still names the serving listener. After that it deletes the route, then the policy. So a Gateway object whose controller is stopped does hold up the removal, with the condition saying so; the route has no backend meanwhile. When an Agent is deleted, the wait is the one for its own route.
- **An Agent deleted without its finalizer leaves its agents route**, with its old list. The next Agent of that name withdraws or removes it on the first pass that can read and write it, whether or not it lists anyone and whether or not its own spec can be resolved. Until that read succeeds it is retried. An Agent with a list reports it in `AgentCallersApplied`; one without a list has no such condition, so there only the operator's log says so. If no such Agent is created, or it is deleted before that pass, the route stays, as the earlier Agent's own route does.

**A2 (2026-12-26, from the code review of the calling side).** Two consequences of §3 that it does not state:
- **An entry whose host is longer than 253 characters gets no token.** The called Agent cannot have a route at such a host, and says so in `AgentCallersApplied` if it has a list. The calling Agent has no condition for it: its directory lacks the file, and if no entry fits it gets neither variable and keeps the `default` ServiceAccount. It takes a very long hostname suffix.
- **Changing the chart's `gateway.servingUrl` restarts the Pods of every Agent with `spec.agents`**, in place, with no new revision and no eval, because the URL is one of their variables. So does changing the hostname suffix, which is in every host. `gateway.url` and `ASSAYD_GATEWAY_URL` have always behaved this way.

**A3 (2026-12-26, from measuring every row and claim of this page).** Where each row of §5 is measured, with the operator's own policy and the real controller:

| Row | Where |
|---|---|
| D1, D10 | `TestAnAgentCallsAnotherWithOnlyWhatIsInjected` (`test/e2e`) |
| D2 to D6, D9 | `TestAnAgentIsCalledOnlyByTheAgentsItLists` (`test/e2e`). An expired token is in `TestAnOptedInAgentIsTheOnlyCallerOfItsTools`, which already waits for one |
| D7 | `TestAnOptedInAgentSurvivesATokenKeyChange` (`test/e2e`). It restarts the node, and so the operator, so the re-read by itself is a unit test: `TestToolCallerKeyReaderReadsAgainOnItsInterval` |
| D8 | TEST 7 of `hack/upgrade-test.sh`, from v0.9.0. The caller's own Pod makes the call with its mounted token, and the called Agent says that it was sent none. TEST 6, from v0.8.0, leaves the older CRDs in place and shows that they drop both new fields |
| D11 | `agentcallers_test.go`, `agentcallers_admission_test.go` and `agentcalls_test.go` (`test/envtest`) |

`TestWhatTheAgentsAddressAnswersAtItsEdges` (`test/e2e`) measures what §3, §4 and §7 say outside those rows, and `TestAnAgentCallsAnotherWithOnlyWhatIsInjected` has a version that its gate holds make a call.

Three statements were wrong or incomplete, and are corrected above. The behaviour did not change:
- §3 said that `AgentCallersApplied` is present only while the list is set. It also stays until the route and policy of a removed list are gone.
- §4 said that a caller gets `500` while the route is withdrawn. It also gets it while a new route waits for its check to be confirmed. That is put together from two measurements: the new route has no backend until then (`TestListedAgentsGetARouteOfTheirOwnOnlyOnceItsCheckIsInForce`, `test/envtest`), and the proxy answers `500` on a route with no backend (D5). An Agent held back before it ever had a route answers `404`.
- §5 still said that only the proxy had been measured.

Not measured:
- A stream. The call that outlives its caller's removal is one held request.
- More than one replica of the proxy, in CI. `TestAnAgentIsCalledOnlyByTheAgentsItLists` passed once by hand with two, and both served its calls. The operator's own check still sees only one.
- The old keys while the operator is stopped. The old list was measured.
- What §4 and §7 state as absences, such as no status that compares the two lists, and a called agent that is not told who called.
