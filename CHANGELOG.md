# Changelog

All notable changes to assayd are documented in this file.

The format follows [Keep a Changelog](https://keepachangelog.com/en/1.1.0/),
and this project adheres to [Semantic Versioning](https://semver.org/spec/v2.0.0.html).

## [Unreleased]

<!-- Nothing yet. -->

## [0.11.0]

A gated Agent can be evaluated with its own tools on unused tool hosts, its status names supported Pod startup failures, and rollback pins can serve across changes to Secret and ConfigMap references. The Kubernetes floor stays at 1.33; the operator needs one new cluster-wide read-only permission. See [release notes](docs/release-notes/v0.11.0.md) for upgrade steps, limitations and disclosed gaps.

### Added

- **Run an agent of your own on the quickstart's cluster with one command.** `./examples/try.sh FOLDER` builds the folder's image, gives it to assayd, waits for the verdict and asks the agent a question through the gateway. A version that answers wrong is held, and the script shows the question it got wrong while the version before it still answers. [`examples/my-agent`](examples/my-agent/README.md) is a small Python agent to start from. The script works only with the cluster `make quickstart` creates. ([#400](https://github.com/Quinyte/assayd/issues/400))

- **Give an agent tools on the quickstart's cluster with two commands.** `./examples/google-adk/tool-server.sh` starts the example's tool server and approves it, and `./examples/try.sh examples/google-adk` runs an agent built with Google's ADK that may use one of its two tools. [The page](examples/google-adk/README.md) then has you ask for both tools, and allow the second one. `make quickstart` now lets the cluster's administrator approve tool servers. The steps for a cluster of your own moved to [`own-cluster.md`](examples/google-adk/own-cluster.md), and `suite.yaml` is now the first part of `agent.yaml`. ([#404](https://github.com/Quinyte/assayd/issues/404))

- **See one agent ask another on the quickstart's cluster with one command.** `./examples/agent-to-agent/run.sh` starts three agents. `orders` lists `helpdesk` in `spec.expose.a2a.agentCallers`, so `helpdesk` gets an answer from it, and `newsletter` is refused. [The page](examples/agent-to-agent/README.md) then has you let `newsletter` in, and has an agent of your own ask `orders`. It also says what the list does not protect. ([#413](https://github.com/Quinyte/assayd/issues/413))

- **An Agent's status says why its Pods do not start.** It names the image that cannot be pulled, or the container that cannot be created or keeps stopping, and the reason, for example `the image registry.example/a@sha256:… cannot be pulled (ImagePullBackOff)`. The sentence is part of the message of `WorkloadNotAvailable`, `WorkloadUnavailable` and `CandidateNotAvailable`, and of `Ready` when a serving version has a replica that does not come up. It does not change on every retry, shows no raw error text, and goes away once the cause is fixed. [Troubleshooting](docs/troubleshooting.md#an-agents-pods-do-not-start) says what to check for each cause, and which causes are not named. **The operator needs a new permission for this: `list` and `watch` on `pods`, read only, in the whole cluster.** ([#411](https://github.com/Quinyte/assayd/issues/411))

### Changed

- **A new version normally takes over after about 10 seconds of running.** Before, one ready instant was enough, so a version that exited a second after it started replaced a healthy one. With the readiness window in place, a new version takes over about 10 seconds later, a gated one starts its evals that much later, and an Agent whose only Pod is lost reads `Ready=False` for up to 10 seconds more. A version that exits near the 9–10 second boundary may still take over, because Kubernetes counts from whole-second timestamps. The operator sets `minReadySeconds: 10` on the Deployments you already have, and no Pod restarts for it. If the API server refuses that window-only write, the operator logs the refusal and the revision is not held to the window. ([#411](https://github.com/Quinyte/assayd/issues/411))
- **[`examples/README.md`](examples/README.md) is now the place to start.** It puts the examples in the order to learn them: see a bad version held, run an agent of your own, then give an agent tools. The echo agent has a page of its own, [`examples/echo.md`](examples/echo.md), which CI follows on the quickstart's cluster. `make quickstart` now ends by saying why the echo agent reads `Held`. ([#402](https://github.com/Quinyte/assayd/issues/402))
- **A new version is tested with its own tools.** Before, an Agent's first version had no tools at all while its tests ran, and a later one had those of the version it would replace, so a wrong allowlist could pass and a right one could fail. Now a gated revision's evals run under its own allowlist, Backend and caller check on every tool host that the serving revision does not use: every tool of a first revision, a binding that a later one adds under a new `hostPrefix`, and the first tool of an Agent that serves without any. Three things to know. A revision that has not passed yet can call those tools for real, and one that failed keeps them until another replaces it. A revision whose tools cannot come up waits, with the new reason `EvalWaitingForTools`; before, it was evaluated without them. A changed list on a tool in use is still tested with the old list. The first tool of an Agent that serves without any is still not there during its evals if the operator has no record that the serving revision has none: `status.toolIntentChecksums` now holds `none` for such a revision, and [the page](docs/install.md#the-first-tool-of-an-agent-that-serves-without-any) says when it does not and what to do. `GatesPassed` states the limit. **On upgrade**, no Pod or revision changes, and a run in progress goes on with the tools. See [Evals and tools](docs/install.md#evals-and-tools). ([#375](https://github.com/Quinyte/assayd/issues/375), [#410](https://github.com/Quinyte/assayd/issues/410), [design 39](docs/designs/39-evals-under-own-tool-policy.md))
- **A rollback works after the spec's list of Secrets and ConfigMaps has changed.** Before, a pin was refused with `ReleasePinUnresolvable` once the spec had gained or replaced a Secret or a ConfigMap, or dropped one that was not the last in the operator's sorted list, even if everything the old revision reads was still there. Now only what the old revision reads counts: a copy that is gone, or a Secret value that has changed, still refuses the pin. **On upgrade**, a pin that was refused only for this reason takes effect with no edit, and the Agent's calls go to the pinned revision. [Rollback pins](docs/compatibility.md#rollback-pins) says how to find one before you upgrade. ([#412](https://github.com/Quinyte/assayd/issues/412))
- **An Agent keeps its tools while its A2A address is not published.** Before, they were withdrawn with it, for example while a first revision's API-key check was still being verified. Now the serving revision keeps the tools it already has and is given no new ones. Removing the binding, losing the Backend's approval or turning the gateway off still cuts them. ([#375](https://github.com/Quinyte/assayd/issues/375))
- **`make quickstart` also starts a local image registry.** It is a Docker container named `<cluster>-registry`, reachable only from your machine on the first free port from 5001 to 5010. `make quickstart-clean` removes it. A cluster made before this change has none: run `make quickstart-clean` and `make quickstart` again to use `examples/try.sh`.

### Fixed

- **Reject stale published-release instructions before package writes.** The publisher checks the target tag against the same install, upgrade, verification and smoke recipe compiler used by the read-only verifier, and checks its changelog and supported upgrade pair. The read-only verifier still verifies the actual published artifacts and exercises its cluster rows.

- **Editing an Agent no longer interrupts its tools when the edit lands in the middle of the operator's work.** The operator took the serving revision's tool routes down for a moment, about half a second when it was seen, because it compared the edited Agent with the copy it was working on. It now leaves the routes as they are and decides on its next pass. ([#375](https://github.com/Quinyte/assayd/issues/375))

## [0.11.0-rc.2]

The second candidate for v0.11.0 prepares the exact tagged install and verification recipes and the upgrade from v0.10.0. It does not replace v0.10.0 as the latest stable release. The v0.11.0-rc.1 tag has signed packages but did not pass the release verifier and has no GitHub Release from that workflow; do not install it. See [candidate notes](docs/release-notes/v0.11.0-rc.2.md).

### Added

- **Run an agent of your own on the quickstart's cluster with one command.** `./examples/try.sh FOLDER` builds the folder's image, gives it to assayd, waits for the verdict and asks the agent a question through the gateway. A version that answers wrong is held, and the script shows the question it got wrong while the version before it still answers. [`examples/my-agent`](examples/my-agent/README.md) is a small Python agent to start from. The script works only with the cluster `make quickstart` creates. ([#400](https://github.com/Quinyte/assayd/issues/400))

- **Give an agent tools on the quickstart's cluster with two commands.** `./examples/google-adk/tool-server.sh` starts the example's tool server and approves it, and `./examples/try.sh examples/google-adk` runs an agent built with Google's ADK that may use one of its two tools. [The page](examples/google-adk/README.md) then has you ask for both tools, and allow the second one. `make quickstart` now lets the cluster's administrator approve tool servers. The steps for a cluster of your own moved to [`own-cluster.md`](examples/google-adk/own-cluster.md), and `suite.yaml` is now the first part of `agent.yaml`. ([#404](https://github.com/Quinyte/assayd/issues/404))

- **See one agent ask another on the quickstart's cluster with one command.** `./examples/agent-to-agent/run.sh` starts three agents. `orders` lists `helpdesk` in `spec.expose.a2a.agentCallers`, so `helpdesk` gets an answer from it, and `newsletter` is refused. [The page](examples/agent-to-agent/README.md) then has you let `newsletter` in, and has an agent of your own ask `orders`. It also says what the list does not protect. ([#413](https://github.com/Quinyte/assayd/issues/413))

- **An Agent's status says why its Pods do not start.** It names the image that cannot be pulled, or the container that cannot be created or keeps stopping, and the reason, for example `the image registry.example/a@sha256:… cannot be pulled (ImagePullBackOff)`. The sentence is part of the message of `WorkloadNotAvailable`, `WorkloadUnavailable` and `CandidateNotAvailable`, and of `Ready` when a serving version has a replica that does not come up. It does not change on every retry, shows no raw error text, and goes away once the cause is fixed. [Troubleshooting](docs/troubleshooting.md#an-agents-pods-do-not-start) says what to check for each cause, and which causes are not named. **The operator needs a new permission for this: `list` and `watch` on `pods`, read only, in the whole cluster.** ([#411](https://github.com/Quinyte/assayd/issues/411))

### Changed

- **A new version normally takes over after about 10 seconds of running.** Before, one ready instant was enough, so a version that exited a second after it started replaced a healthy one. With the readiness window in place, a new version takes over about 10 seconds later, a gated one starts its evals that much later, and an Agent whose only Pod is lost reads `Ready=False` for up to 10 seconds more. A version that exits near the 9–10 second boundary may still take over, because Kubernetes counts from whole-second timestamps. The operator sets `minReadySeconds: 10` on the Deployments you already have, and no Pod restarts for it. If the API server refuses that window-only write, the operator logs the refusal and the revision is not held to the window. ([#411](https://github.com/Quinyte/assayd/issues/411))
- **[`examples/README.md`](examples/README.md) is now the place to start.** It puts the examples in the order to learn them: see a bad version held, run an agent of your own, then give an agent tools. The echo agent has a page of its own, [`examples/echo.md`](examples/echo.md), which CI follows on the quickstart's cluster. `make quickstart` now ends by saying why the echo agent reads `Held`. ([#402](https://github.com/Quinyte/assayd/issues/402))
- **A new version is tested with its own tools.** Before, an Agent's first version had no tools at all while its tests ran, and a later one had those of the version it would replace, so a wrong allowlist could pass and a right one could fail. Now a gated revision's evals run under its own allowlist, Backend and caller check on every tool host that the serving revision does not use: every tool of a first revision, a binding that a later one adds under a new `hostPrefix`, and the first tool of an Agent that serves without any. Three things to know. A revision that has not passed yet can call those tools for real, and one that failed keeps them until another replaces it. A revision whose tools cannot come up waits, with the new reason `EvalWaitingForTools`; before, it was evaluated without them. A changed list on a tool in use is still tested with the old list. The first tool of an Agent that serves without any is still not there during its evals if the operator has no record that the serving revision has none: `status.toolIntentChecksums` now holds `none` for such a revision, and [the page](docs/install.md#the-first-tool-of-an-agent-that-serves-without-any) says when it does not and what to do. `GatesPassed` states the limit. **On upgrade**, no Pod or revision changes, and a run in progress goes on with the tools. See [Evals and tools](docs/install.md#evals-and-tools). ([#375](https://github.com/Quinyte/assayd/issues/375), [#410](https://github.com/Quinyte/assayd/issues/410), [design 39](docs/designs/39-evals-under-own-tool-policy.md))
- **A rollback works after the spec's list of Secrets and ConfigMaps has changed.** Before, a pin was refused with `ReleasePinUnresolvable` once the spec had gained or replaced a Secret or a ConfigMap, or dropped one that was not the last in the operator's sorted list, even if everything the old revision reads was still there. Now only what the old revision reads counts: a copy that is gone, or a Secret value that has changed, still refuses the pin. **On upgrade**, a pin that was refused only for this reason takes effect with no edit, and the Agent's calls go to the pinned revision. [Rollback pins](docs/compatibility.md#rollback-pins) says how to find one before you upgrade. ([#412](https://github.com/Quinyte/assayd/issues/412))
- **An Agent keeps its tools while its A2A address is not published.** Before, they were withdrawn with it, for example while a first revision's API-key check was still being verified. Now the serving revision keeps the tools it already has and is given no new ones. Removing the binding, losing the Backend's approval or turning the gateway off still cuts them. ([#375](https://github.com/Quinyte/assayd/issues/375))
- **`make quickstart` also starts a local image registry.** It is a Docker container named `<cluster>-registry`, reachable only from your machine on the first free port from 5001 to 5010. `make quickstart-clean` removes it. A cluster made before this change has none: run `make quickstart-clean` and `make quickstart` again to use `examples/try.sh`.

### Fixed

- **Reject stale published-release instructions before package writes.** The publisher checks the target tag against the same install, upgrade, verification and smoke recipe compiler used by the read-only verifier, and checks its changelog and supported upgrade pair. The read-only verifier still verifies the actual published artifacts and exercises its cluster rows.

- **Editing an Agent no longer interrupts its tools when the edit lands in the middle of the operator's work.** The operator took the serving revision's tool routes down for a moment, about half a second when it was seen, because it compared the edited Agent with the copy it was working on. It now leaves the routes as they are and decides on its next pass. ([#375](https://github.com/Quinyte/assayd/issues/375))

## [0.10.0]

An Agent can say which other Agents may call it, a rollback is checked before it is served, and an Agent that is deleted and created again gets its tools back. The minor bump signals new Agent fields and rollback pins that are newly refused. The operator's permissions, the admission policies and the Kubernetes floor are unchanged from v0.9.0. See [release notes](docs/release-notes/v0.10.0.md).

### Added

- **An Agent can say which other Agents may call it.** `spec.expose.a2a.agentCallers` names up to 64 Agents of the same namespace. The operator then publishes a second address for the Agent, `<agent>.<namespace>.agents.<suffix>`, where the gateway admits only their Kubernetes ServiceAccount tokens, made out to that address. The new condition `AgentCallersApplied` names the Agents that may call. API-key callers keep the address, policy and keys they have. The calling Agent names up to 16 Agents in `spec.agents`. Its Pods then run as their own ServiceAccount, with a one-hour token for each called Agent in the directory `ASSAYD_AGENT_TOKEN_DIR`, to send to `ASSAYD_AGENT_GATEWAY_URL`. The calling agent has to send the token, so it needs a code change. An Agent that sets neither field gets no new object and no new revision. **Before going back to an older operator, remove both fields:** it would leave the second address in place with its last list. See [Letting Agents call each other](docs/install.md#letting-agents-call-each-other) for the setup and its limits. ([design 37](docs/designs/37-agent-to-agent-identity.md), [#342](https://github.com/Quinyte/assayd/issues/342), [#382](https://github.com/Quinyte/assayd/issues/382))

### Changed

- **A rollback is checked before it is served.** On an Agent with a gate, `spec.release.targetRevisionDigest` now needs a recorded `Passed` verdict for that revision, against any suite; without one the pin is refused with `PinnedRevisionNotEligible`. On every Agent, a pin to a revision that reads a Secret value which has changed since is refused with the new reason `PinnedSecretChanged`, so that a rollback does not bring back a key you rotated. The message names the way out. **On upgrade**, an Agent already serving by a pin keeps serving it. A new pin to a revision from before the gate, or from before a rotation, is refused. See [compatibility](docs/compatibility.md#rollback-pins) and [design 38](docs/designs/38-rollback-check.md). ([#178](https://github.com/Quinyte/assayd/issues/178))
- **The e2e also runs on Kubernetes 1.37.** A new CI job, `e2e (k3d, Kubernetes 1.37)`, runs the whole k3d e2e suite, gateway included, on k3s 1.37, next to the lanes on 1.33 and 1.35. The rendered chart is also checked against the 1.37 schemas. The floor stays at 1.33. See [compatibility](docs/compatibility.md). ([#384](https://github.com/Quinyte/assayd/issues/384))

### Fixed

- **A refused rollback pin no longer freezes the Agent.** Before, `Ready` stayed as an earlier fault left it, a deleted auth policy was not written again, and an edit from `auth: none` to `apikey` did nothing while the pin stood. Now `Ready` says whether the active revision serves, its route and auth policy follow the spec, and every refusal is looked at again within 5 minutes. **On upgrade**, a change to `apikey` that waited behind a refused pin takes effect. ([#161](https://github.com/Quinyte/assayd/issues/161))
- **A published tool route replaced by another object with the same name is withdrawn or reported.** Before, the operator took the replacement for someone else's: it stayed in place and could still send calls to the tool, even after the binding was removed. Now a replacement that carries this Agent's UID label is withdrawn, then published again or deleted with its binding or its Agent. Any other object is never changed or deleted. `ToolPolicyApplied` reads `False` while it is there, normally with `ToolNameCollision`, and names it. If you delete the Agent or change `gateway.namespace` meanwhile, the object stays and a Warning Event on the Agent says so, or only the operator's log if the Agent's whole namespace is being deleted. With the chart's admission policies in force, only the operator, or an identity in `admission.extraOperators`, can make such a replacement. ([#383](https://github.com/Quinyte/assayd/issues/383))
- **An Agent that is deleted and created again gets its tools back.** Before, if its namespace had another Agent, deleting an Agent left the ConfigMap that records its tools. The same Agent, created again unchanged, refused that ConfigMap: `ToolPolicyApplied` stayed `False` with `ToolPolicyUnverifiable`, and its tool routes were not published. Now the ConfigMap is deleted with the Agent, and one that v0.9.0 or earlier left is taken over if its labels and content are what the operator would write, but for the old Agent's UID. **On upgrade**, an Agent stuck this way recovers by itself if its spec has not changed since. If it has, or a rollback pin stands, its tools come back when the new revision is promoted, or when you put the old spec back and remove the pin. On an older operator, delete the ConfigMap that the condition names. A ConfigMap that is refused is now looked at again within a minute. See [design 30 A3](docs/designs/30-native-tool-policy.md). ([#394](https://github.com/Quinyte/assayd/issues/394))

## [0.10.0-rc.1]

The first release candidate for v0.10.0. An Agent can say which other Agents may call it, a rollback is checked before it is served, and an Agent that is deleted and created again gets its tools back. The Agent CRD has new fields. The operator's permissions and the admission policies are the same as in v0.9.0. See [release notes](docs/release-notes/v0.10.0-rc.1.md). This is not the stable v0.10.0 release.

### Added

- **An Agent can say which other Agents may call it.** `spec.expose.a2a.agentCallers` names up to 64 Agents of the same namespace. The operator then publishes a second address for the Agent, `<agent>.<namespace>.agents.<suffix>`, where the gateway admits only their Kubernetes ServiceAccount tokens, made out to that address. The new condition `AgentCallersApplied` names the Agents that may call. API-key callers keep the address, policy and keys they have. The calling Agent names up to 16 Agents in `spec.agents`. Its Pods then run as their own ServiceAccount, with a one-hour token for each called Agent in the directory `ASSAYD_AGENT_TOKEN_DIR`, to send to `ASSAYD_AGENT_GATEWAY_URL`. The calling agent has to send the token, so it needs a code change. An Agent that sets neither field gets no new object and no new revision. **Before going back to an older operator, remove both fields:** it would leave the second address in place with its last list. See [Letting Agents call each other](docs/install.md#letting-agents-call-each-other) for the setup and its limits. ([design 37](docs/designs/37-agent-to-agent-identity.md), [#342](https://github.com/Quinyte/assayd/issues/342), [#382](https://github.com/Quinyte/assayd/issues/382))

### Changed

- **A rollback is checked before it is served.** On an Agent with a gate, `spec.release.targetRevisionDigest` now needs a recorded `Passed` verdict for that revision, against any suite; without one the pin is refused with `PinnedRevisionNotEligible`. On every Agent, a pin to a revision that reads a Secret value which has changed since is refused with the new reason `PinnedSecretChanged`, so that a rollback does not bring back a key you rotated. The message names the way out. **On upgrade**, an Agent already serving by a pin keeps serving it. A new pin to a revision from before the gate, or from before a rotation, is refused. See [compatibility](docs/compatibility.md#rollback-pins) and [design 38](docs/designs/38-rollback-check.md). ([#178](https://github.com/Quinyte/assayd/issues/178))
- **The e2e also runs on Kubernetes 1.37.** A new CI job, `e2e (k3d, Kubernetes 1.37)`, runs the whole k3d e2e suite, gateway included, on k3s 1.37, next to the lanes on 1.33 and 1.35. The rendered chart is also checked against the 1.37 schemas. The floor stays at 1.33. See [compatibility](docs/compatibility.md). ([#384](https://github.com/Quinyte/assayd/issues/384))

### Fixed

- **A refused rollback pin no longer freezes the Agent.** Before, `Ready` stayed as an earlier fault left it, a deleted auth policy was not written again, and an edit from `auth: none` to `apikey` did nothing while the pin stood. Now `Ready` says whether the active revision serves, its route and auth policy follow the spec, and every refusal is looked at again within 5 minutes. ([#161](https://github.com/Quinyte/assayd/issues/161))
- **A published tool route replaced by another object with the same name is withdrawn or reported.** Before, the operator took the replacement for someone else's: it stayed in place and could still send calls to the tool, even after the binding was removed. Now a replacement that carries this Agent's UID label is withdrawn, then published again or deleted with its binding or its Agent. Any other object is never changed or deleted. `ToolPolicyApplied` reads `False` while it is there, normally with `ToolNameCollision`, and names it. If you delete the Agent or change `gateway.namespace` meanwhile, the object stays and a Warning Event on the Agent says so, or only the operator's log if the Agent's whole namespace is being deleted. With the chart's admission policies in force, only the operator, or an identity in `admission.extraOperators`, can make such a replacement. ([#383](https://github.com/Quinyte/assayd/issues/383))
- **An Agent that is deleted and created again gets its tools back.** Before, if its namespace had another Agent, deleting an Agent left the ConfigMap that records its tools. The same Agent, created again unchanged, refused that ConfigMap: `ToolPolicyApplied` stayed `False` with `ToolPolicyUnverifiable`, and its tool routes were not published. Now the ConfigMap is deleted with the Agent, and one that v0.9.0 or earlier left is taken over if its labels and content are what the operator would write, but for the old Agent's UID. **On upgrade**, an Agent stuck this way recovers by itself if its spec has not changed since. If it has, or a rollback pin stands, its tools come back when the new revision is promoted, or when you put the old spec back and remove the pin. On an older operator, delete the ConfigMap that the condition names. A ConfigMap that is refused is now looked at again within a minute. See [design 30 A3](docs/designs/30-native-tool-policy.md). ([#394](https://github.com/Quinyte/assayd/issues/394))

## [0.9.0]

An Agent can use several MCP servers and be the only caller of its tools, the eval gate reaches agents that speak only JSON-RPC, and an auth policy changed under a served route is reported. The minor bump signals new Agent fields, new operator permissions and a new way for an Agent to read `Ready=False`. The Kubernetes floor is unchanged from v0.8.0. See [release notes](docs/release-notes/v0.9.0.md).

### Added

- **A [Google ADK example](examples/google-adk/README.md).** An agent built with Google's Agent Development Kit, with its default A2A settings, passes the gate, is published, makes one tool call the gateway allows and one it refuses. A stand-in model answers, so it needs no model API key. The k3d e2e runs it from the example's own manifests. ([#338](https://github.com/Quinyte/assayd/issues/338))
- **An [example EvalSuite with several checks](examples/multi-check-suite.yaml).** Four cases, two with `contains` and two with `equals`, for the echo example. The echo agent passes all four and the example's bad revision fails all four. ([#345](https://github.com/Quinyte/assayd/issues/345))
- **An Agent can be the only caller of its tools.** Set `callerAuth: ServiceAccountToken` on a `spec.tools` binding and the operator runs that Agent as its own ServiceAccount, puts a one-hour token in a file named by `ASSAYD_TOOL_TOKEN_FILE`, and has the gateway refuse every other caller on that Agent's tool route. Off by default. The agent must send the token, so it needs a code change. The operator needs `get`, `create` and `delete` on `serviceaccounts`, and `get` on `/.well-known/openid-configuration` and `/openid/v1/jwks`. The chart grants them. If you manage the operator's ClusterRole yourself, add them before you upgrade: deleting any Agent now looks for its ServiceAccount. See [Checking who calls a tool](docs/install.md#checking-who-calls-a-tool) for the setup and its limits. ([#81](https://github.com/Quinyte/assayd/issues/81))
- **An Agent can use several MCP servers.** `spec.tools` takes up to 8 bindings. One may keep the Agent's own tool host; each other one sets a `hostPrefix` and gets a host, route, allowlist, rate limit and caller check of its own. The agent finds them in `ASSAYD_TOOL_HOST_<PREFIX>` and `ASSAYD_TOOL_TOKEN_FILE_<PREFIX>`. Removing a binding withdraws that one at once and leaves the others. `ToolPolicyApplied` is `True` only when every binding is applied, and names the ones that are not. The agent opens one connection per binding, so it needs a code change to use a second. **Before going back to 0.8.0**, remove every binding with a `hostPrefix` and wait for the revision without them to serve. See [Several tool servers for one Agent](docs/install.md#several-tool-servers-for-one-agent). ([#316](https://github.com/Quinyte/assayd/issues/316))
- **The tool allowlist and rate limit are tested on MCP 2026-07-28.** The e2e lists, calls and is refused tools as a client on that version, through the policy the operator emits. The operator and the policy did not change. See [design 30 A2](docs/designs/30-native-tool-policy.md). ([#339](https://github.com/Quinyte/assayd/issues/339))
- **An eval gate can evaluate an agent that speaks only A2A's JSON-RPC binding.** The eval takes the card's first `HTTP+JSON` 1.0 interface, as before, and the first `JSONRPC` 1.0 one where the card has none. A JSON-RPC error, a response to another request and a task that did not complete each fail the case. Requests to agents with an `HTTP+JSON` 1.0 interface are unchanged. **On upgrade**, a candidate held with `EvalBindingUnsupported` for having only a JSON-RPC interface is sent its suite automatically, with whatever model spend and tool calls its cases cause. It is promoted if it passes. If it fails it is held with `EvalFailed`, which is final for that revision and suite: a new revision or an edited suite is what runs again. An agent that answers with a task still running is held, because the eval does not poll. See [design 33](docs/designs/33-jsonrpc-eval-binding.md) and the [agent contract](docs/agent-contract.md#the-a2a-binding). ([#337](https://github.com/Quinyte/assayd/issues/337))
- **A served auth policy that is no longer the one recorded is reported.** Where an Agent served with API keys has an `<agent>-auth` object that differs from the one `status.auth` records, and the operator may not put it back, `PolicyApplyIncomplete`, `GovernanceSkipped`, `Ready=False` and `Degraded` carry the new reason `AuthPolicyNotAsServed`. The message says whether deleting the object is the way out. The route keeps serving, and may be open without authentication until a person acts. **On upgrade**, an Agent whose policy was changed this way before the upgrade stops reading `Ready=True`. See [design 34](docs/designs/34-auth-policy-not-as-served.md). ([#93](https://github.com/Quinyte/assayd/issues/93))

### Changed

- **`GatesPassed` says that evals do not use a revision's own tool policy.** Where the gateway is enabled and any of the Agent's tool bindings is complete, the message ends with what an eval can reach: at most the tools of the revision serving at the time. While no revision serves, it adds how to publish one whose suite needs a tool, unevaluated. Text only: no verdict, promotion or route changes. See [Evals and tools](docs/install.md#evals-and-tools). ([#317](https://github.com/Quinyte/assayd/issues/317))
- **The Agent CRD gains `spec.tools[].hostPrefix` and `status.toolPolicies`**, and its rule for at most one binding is replaced by rules for several. Apply the CRDs before the chart upgrade. An Agent with one binding keeps its revision, its Pods, its tool route and its policy. ([#316](https://github.com/Quinyte/assayd/issues/316))
- **The Agent CRD gains `spec.tools[].callerAuth`.** Apply the CRDs before the chart upgrade, as before. An API server with the older CRD drops the field, and the Agent's status then says `the caller is not checked`. An Agent that does not set the field keeps its revision, its Pods and its tool policy. ([#81](https://github.com/Quinyte/assayd/issues/81))
- **The tested Gateway API version is v1.7.1**, from v1.6.3, still the standard channel and with agentgateway 1.8.1 unchanged. The e2e, the quickstart, the conformance clusters and the install guide all install it. The v1.7.1 bundle's own admission policy refuses Gateway API CRDs older than v1.7.0, so returning to an earlier bundle means removing that policy first. Its HTTPRoute and GRPCRoute schemas also refuse two rules with the same `name` in one route. Upstream v1.7.1 fixes a security issue in the experimental `ExternalAuth` route filter, which assayd neither installs nor writes.
- **A release describes its chart to [Artifact Hub](https://artifacthub.io).** The chart has a README, and annotations that name its CRDs and operator image. A release candidate is marked as a prerelease. After the GitHub Release exists, the workflow also pushes the file that claims the listing. See [supply chain](docs/supply-chain.md).
- **The [kagent guide](docs/guides/kagent.md) is measured on kagent v1.1.1**, from v1.0.1, on Kubernetes 1.35 and 1.37. All six policy checks gave the same results as before.

### Fixed

- **`ForeignTrafficPolicy` no longer says to delete an Agent's own auth policy where nothing would be written back.** After an operator upgrade that renders another policy than the one recorded, a status restored under another UID, a refused `Adopt`, or an edit from `runtime` to `external`, the message now says not to delete it on its own, and gives the way out that works. Where a delete is the way out, it says to fix any other failure the Agent reports first. The report is also no longer dropped while an env source does not resolve, or after that edit. ([#365](https://github.com/Quinyte/assayd/issues/365))
- **`make quickstart` stops before it creates anything when Docker is not running**, or cannot be reached, and prints Docker's own error. Before, it left a state directory that the next run refused. ([#347](https://github.com/Quinyte/assayd/issues/347))
- The kagent guide's wrong-group check sent no key, so it returned `401` where the guide expects `403`. It now sends the wrong group's key.
- **A release run no longer stops at the first refused read of public Release metadata.** Both checks that read it anonymously ask again after a timeout, an HTTP 403 or 429, or a server error. They wait a minute, or until GitHub's hourly limit resets or for the seconds it asks if that is longer, with at most three attempts and 65 minutes of waiting. Every attempt that is retried or given up on is logged with GitHub's status and rate-limit headers, or as a timeout. Every other answer still fails at once, and a tag or digest mismatch is never retried. See [supply chain](docs/supply-chain.md). ([#341](https://github.com/Quinyte/assayd/issues/341))

## [0.9.0-rc.2]

The second release candidate for v0.9.0. It corrects the release check that stopped v0.9.0-rc.1. The operator, the chart's templates and the CRDs are the same as in v0.9.0-rc.1, whose entry below lists the changes since v0.8.0. See [release notes](docs/release-notes/v0.9.0-rc.2.md). This is not the stable v0.9.0 release.

### Fixed

- **The release gate reads the operator's current log for a refused workload.** The Kubernetes 1.33 check waited for a line that the operator had reworded, so the v0.9.0-rc.1 release run stopped there. A test now gives the check what a running operator logs and reports.

## [0.9.0-rc.1]

The first release candidate for v0.9.0. An Agent can use several MCP servers and be the only caller of its tools, the eval gate reaches agents that speak only JSON-RPC, and an auth policy changed under a served route is reported. The Agent CRD and the operator's permissions change. See [release notes](docs/release-notes/v0.9.0-rc.1.md). This is not the stable v0.9.0 release. The tag exists, but its release run stopped at the Kubernetes 1.33 check, so it has no GitHub prerelease.

### Added

- **A [Google ADK example](examples/google-adk/README.md).** An agent built with Google's Agent Development Kit, with its default A2A settings, passes the gate, is published, makes one tool call the gateway allows and one it refuses. A stand-in model answers, so it needs no model API key. The k3d e2e runs it from the example's own manifests. ([#338](https://github.com/Quinyte/assayd/issues/338))
- **An [example EvalSuite with several checks](examples/multi-check-suite.yaml).** Four cases, two with `contains` and two with `equals`, for the echo example. The echo agent passes all four and the example's bad revision fails all four. ([#345](https://github.com/Quinyte/assayd/issues/345))
- **An Agent can be the only caller of its tools.** Set `callerAuth: ServiceAccountToken` on a `spec.tools` binding and the operator runs that Agent as its own ServiceAccount, puts a one-hour token in a file named by `ASSAYD_TOOL_TOKEN_FILE`, and has the gateway refuse every other caller on that Agent's tool route. Off by default. The agent must send the token, so it needs a code change. The operator needs `get`, `create` and `delete` on `serviceaccounts`, and `get` on `/.well-known/openid-configuration` and `/openid/v1/jwks`. The chart grants them. If you manage the operator's ClusterRole yourself, add them before you upgrade: deleting any Agent now looks for its ServiceAccount. See [Checking who calls a tool](docs/install.md#checking-who-calls-a-tool) for the setup and its limits. ([#81](https://github.com/Quinyte/assayd/issues/81))
- **An Agent can use several MCP servers.** `spec.tools` takes up to 8 bindings. One may keep the Agent's own tool host; each other one sets a `hostPrefix` and gets a host, route, allowlist, rate limit and caller check of its own. The agent finds them in `ASSAYD_TOOL_HOST_<PREFIX>` and `ASSAYD_TOOL_TOKEN_FILE_<PREFIX>`. Removing a binding withdraws that one at once and leaves the others. `ToolPolicyApplied` is `True` only when every binding is applied, and names the ones that are not. The agent opens one connection per binding, so it needs a code change to use a second. **Before going back to 0.8.0**, remove every binding with a `hostPrefix` and wait for the revision without them to serve. See [Several tool servers for one Agent](docs/install.md#several-tool-servers-for-one-agent). ([#316](https://github.com/Quinyte/assayd/issues/316))
- **The tool allowlist and rate limit are tested on MCP 2026-07-28.** The e2e lists, calls and is refused tools as a client on that version, through the policy the operator emits. The operator and the policy did not change. See [design 30 A2](docs/designs/30-native-tool-policy.md). ([#339](https://github.com/Quinyte/assayd/issues/339))
- **An eval gate can evaluate an agent that speaks only A2A's JSON-RPC binding.** The eval takes the card's first `HTTP+JSON` 1.0 interface, as before, and the first `JSONRPC` 1.0 one where the card has none. A JSON-RPC error, a response to another request and a task that did not complete each fail the case. Requests to agents with an `HTTP+JSON` 1.0 interface are unchanged. **On upgrade**, a candidate held with `EvalBindingUnsupported` for having only a JSON-RPC interface is sent its suite automatically, with whatever model spend and tool calls its cases cause. It is promoted if it passes. If it fails it is held with `EvalFailed`, which is final for that revision and suite: a new revision or an edited suite is what runs again. An agent that answers with a task still running is held, because the eval does not poll. See [design 33](docs/designs/33-jsonrpc-eval-binding.md) and the [agent contract](docs/agent-contract.md#the-a2a-binding). ([#337](https://github.com/Quinyte/assayd/issues/337))
- **A served auth policy that is no longer the one recorded is reported.** Where an Agent served with API keys has an `<agent>-auth` object that differs from the one `status.auth` records, and the operator may not put it back, `PolicyApplyIncomplete`, `GovernanceSkipped`, `Ready=False` and `Degraded` carry the new reason `AuthPolicyNotAsServed`. The message says whether deleting the object is the way out. The route keeps serving, and may be open without authentication until a person acts. **On upgrade**, an Agent whose policy was changed this way before the upgrade stops reading `Ready=True`. See [design 34](docs/designs/34-auth-policy-not-as-served.md). ([#93](https://github.com/Quinyte/assayd/issues/93))

### Changed

- **`GatesPassed` says that evals do not use a revision's own tool policy.** Where the gateway is enabled and any of the Agent's tool bindings is complete, the message ends with what an eval can reach: at most the tools of the revision serving at the time. While no revision serves, it adds how to publish one whose suite needs a tool, unevaluated. Text only: no verdict, promotion or route changes. See [Evals and tools](docs/install.md#evals-and-tools). ([#317](https://github.com/Quinyte/assayd/issues/317))
- **The Agent CRD gains `spec.tools[].hostPrefix` and `status.toolPolicies`**, and its rule for at most one binding is replaced by rules for several. Apply the CRDs before the chart upgrade. An Agent with one binding keeps its revision, its Pods, its tool route and its policy. ([#316](https://github.com/Quinyte/assayd/issues/316))
- **The Agent CRD gains `spec.tools[].callerAuth`.** Apply the CRDs before the chart upgrade, as before. An API server with the older CRD drops the field, and the Agent's status then says `the caller is not checked`. An Agent that does not set the field keeps its revision, its Pods and its tool policy. ([#81](https://github.com/Quinyte/assayd/issues/81))
- **The tested Gateway API version is v1.7.1**, from v1.6.3, still the standard channel and with agentgateway 1.8.1 unchanged. The e2e, the quickstart, the conformance clusters and the install guide all install it. The v1.7.1 bundle's own admission policy refuses Gateway API CRDs older than v1.7.0, so returning to an earlier bundle means removing that policy first. Its HTTPRoute and GRPCRoute schemas also refuse two rules with the same `name` in one route. Upstream v1.7.1 fixes a security issue in the experimental `ExternalAuth` route filter, which assayd neither installs nor writes.
- **A release describes its chart to [Artifact Hub](https://artifacthub.io).** The chart has a README, and annotations that name its CRDs and operator image. A release candidate is marked as a prerelease. After the GitHub Release exists, the workflow also pushes the file that claims the listing. See [supply chain](docs/supply-chain.md).
- **The [kagent guide](docs/guides/kagent.md) is measured on kagent v1.1.1**, from v1.0.1, on Kubernetes 1.35 and 1.37. All six policy checks gave the same results as before.

### Fixed

- **`ForeignTrafficPolicy` no longer says to delete an Agent's own auth policy where nothing would be written back.** After an operator upgrade that renders another policy than the one recorded, a status restored under another UID, a refused `Adopt`, or an edit from `runtime` to `external`, the message now says not to delete it on its own, and gives the way out that works. Where a delete is the way out, it says to fix any other failure the Agent reports first. The report is also no longer dropped while an env source does not resolve, or after that edit. ([#365](https://github.com/Quinyte/assayd/issues/365))
- **`make quickstart` stops before it creates anything when Docker is not running**, or cannot be reached, and prints Docker's own error. Before, it left a state directory that the next run refused. ([#347](https://github.com/Quinyte/assayd/issues/347))
- The kagent guide's wrong-group check sent no key, so it returned `401` where the guide expects `403`. It now sends the wrong group's key.
- **A release run no longer stops at the first refused read of public Release metadata.** Both checks that read it anonymously ask again after a timeout, an HTTP 403 or 429, or a server error. They wait a minute, or until GitHub's hourly limit resets or for the seconds it asks if that is longer, with at most three attempts and 65 minutes of waiting. Every attempt that is retried or given up on is logged with GitHub's status and rate-limit headers, or as a timeout. Every other answer still fails at once, and a tag or digest mismatch is never retried. See [supply chain](docs/supply-chain.md). ([#341](https://github.com/Quinyte/assayd/issues/341))

## [0.8.0]

Closes two in-scope security gaps and gates publication on verifying the release as a consumer would. The minor bump signals that v0.8.0 refuses operations v0.7.0 admitted, and that deleting an Agent now takes longer. The CRDs and the Kubernetes floor are unchanged from v0.7.0. See [release notes](docs/release-notes/v0.8.0.md).

### Changed

- **Breaking: the run-namespace reservations also cover `DELETE`.** Each of the chart's six reservation policies holds a delete to the same writers as a create or update. Objects in a terminating namespace, and the garbage collector deleting an owned dependent, stay admitted. An `UPDATE` that brings an object into a reservation while it keeps an existing ownerReference is refused. See [design 07 A11](docs/designs/07-umbrella-chart-ci.md) and the [newly refused operations](docs/compatibility.md#admission). ([#177](https://github.com/Quinyte/assayd/issues/177))
- **Deleting an Agent withdraws its route and drains its Pods before teardown.** The operator waits for agentgateway to confirm the withdrawal, deletes the revision Deployments in the foreground, and waits for the serving revisions' Pods for up to `operator.drainDeadline` (`--drain-deadline`, default `5m`, `0` to `1h`). `Ready` reports `Draining` and `DrainDeadlineExceeded`. A withdrawal that is not confirmed within 2 minutes sets `Degraded=True` with `FinalizationStalled`, and `WithdrawalConfirmed` clears it. Agent Pods restart once on upgrade, because their termination grace is now the deadline plus 30 seconds. The operator needs `get`/`list` on `replicasets` and `create`/`patch` on `events.k8s.io` events, which the chart grants. See [design 02 A88](docs/designs/02-agent-crd-operator.md). ([#183](https://github.com/Quinyte/assayd/issues/183))
- **Publication is gated on checking the release as a consumer would.** Before creating a GitHub Release, the release workflow binds the tag to the exact chart and image digests it published, verifies their signatures, the SBOM and public provenance, and on Linux/amd64 runs the below-floor refusal, a Kubernetes 1.33 smoke install and an upgrade from v0.7.0. Public tags are resolved through Git, and verified inputs are kept apart from live Kubernetes scratch. ([#315](https://github.com/Quinyte/assayd/issues/315))
- **The install guide pins the newest published chart, and a docs test holds it there.** It documents matching the published digest, keeping the same verified archive for the upgrade, and configuring the Backend writer identity. ([#313](https://github.com/Quinyte/assayd/issues/313), [#314](https://github.com/Quinyte/assayd/issues/314))

## [0.8.0-rc.2]

The second release candidate for v0.8.0. It carries the two remaining in-scope security fixes and the release gate fix, so the gate runs on a real tag before the stable release. See [release notes](docs/release-notes/v0.8.0-rc.2.md). This is not the stable v0.8.0 release.

### Changed

- **Breaking: the run-namespace reservations also cover `DELETE`.** Each of the chart's six reservation policies holds a delete to the same writers as a create or update. Objects in a terminating namespace, and the garbage collector deleting an owned dependent, stay admitted. An `UPDATE` that brings an object into a reservation while it keeps an existing ownerReference is refused. See [design 07 A11](docs/designs/07-umbrella-chart-ci.md) and the [newly refused operations](docs/compatibility.md#admission). ([#177](https://github.com/Quinyte/assayd/issues/177))
- **Deleting an Agent withdraws its route and drains its Pods before teardown.** The operator waits for agentgateway to confirm the withdrawal, deletes the revision Deployments in the foreground, and waits for the serving revisions' Pods for up to `operator.drainDeadline` (`--drain-deadline`, default `5m`, `0` to `1h`). `Ready` reports `Draining` and `DrainDeadlineExceeded`. A withdrawal that is not confirmed within 2 minutes sets `Degraded=True` with `FinalizationStalled`, and `WithdrawalConfirmed` clears it. Agent Pods restart once on upgrade, because their termination grace is now the deadline plus 30 seconds. The operator needs `get`/`list` on `replicasets` and `create`/`patch` on `events.k8s.io` events, which the chart grants. See [design 02 A88](docs/designs/02-agent-crd-operator.md). ([#183](https://github.com/Quinyte/assayd/issues/183))
- **The release gate passes on the exact tag.** Public tags are resolved through Git, verified inputs are kept apart from live Kubernetes scratch, and the MCP smoke check accepts an explicit, matching route status scope. The finalizer no longer leaves private scratch behind when it refuses. ([#315](https://github.com/Quinyte/assayd/issues/315))

## [0.8.0-rc.1]

A release candidate for the published-artifact verification gate. See [release notes](docs/release-notes/v0.8.0-rc.1.md). This is not the stable v0.8.0 release. The tag exists, but its release run stopped at the gate, so no rc.1 prerelease or artifacts were published.

### Changed

- Before creating a GitHub Release, the release workflow checks the exact tag and published digests, verifies public provenance, and runs below-floor, Kubernetes 1.33 smoke, and previous-release upgrade checks on Linux/amd64. ([#315](https://github.com/Quinyte/assayd/issues/315))
- The install guide pins the candidate chart and documents matching the published digest, retaining the same verified archive for upgrade, and configuring the Backend writer identity. ([#313](https://github.com/Quinyte/assayd/issues/313), [#314](https://github.com/Quinyte/assayd/issues/314))

## [0.7.0]

A hardening release: the Kubernetes floor moves to 1.33, every non-transient refused workload write is reported, and CI measures more of what v0.6.0 claims. See [docs/release-notes/v0.7.0.md](docs/release-notes/v0.7.0.md).

### Added

- **The cluster conformance suite runs in CI.** `make conformance-cluster` (`.github/workflows/conformance-cluster.yml`) runs weekly, by hand, and on pull requests that change the pin files it names (the pin scripts, `go.mod`, `test/conformance/`). It is not a required check. ([#179](https://github.com/Quinyte/assayd/issues/179))
- **Chart upgrade test from v0.6.0 with gateway and tool binding**: `make upgrade-test` now includes TEST 6, which installs the published chart 0.6.0 by OCI digest with a gated Agent served under API-key policy and a complete `spec.tools` binding, then upgrades to the checkout's chart and asserts that the revision digest is unchanged, the Gateway serves an authenticated A2A task and refuses anonymous traffic, and `ToolPolicyApplied=True` holds after HEAD repairs a deleted tool route. It also runs the upgrade on a separate install without the CRD apply step and verifies the same outcome while the CRDs are byte-identical. ([#288](https://github.com/Quinyte/assayd/issues/288))

### Changed

- **Gateway API v1.6.3** replaces v1.6.0 in the tested stack (`hack/lib.sh`, `go.mod`). The standard CRD schemas are unchanged; 1.6.1–1.6.3 changed conformance tests and one description. ([#179](https://github.com/Quinyte/assayd/issues/179))
- **The release workflow verifies its own artifacts against the exact tag identity**: `…/release.yml@refs/tags/v<version>`, the identity consumers are told to verify, instead of a regexp that matched any ref. ([#184](https://github.com/Quinyte/assayd/issues/184))
- **Breaking: the chart's Kubernetes floor is now 1.33** (`kubeVersion: ">=1.33.0-0"`), up from 1.30. Helm refuses to install or upgrade on 1.30–1.32. On 1.30 the Gateway API CRDs do not install: this was measured with v1.6.0, and v1.6.3's standard CRDs are schema-identical. From 1.33, validation ratcheting, which the Agent CRD's transition rules rely on, is GA. CI now runs envtest and the full k3d e2e on Kubernetes 1.33. See [ADR-0037](docs/decisions/0037-kubernetes-floor-1-33.md). ([#134](https://github.com/Quinyte/assayd/issues/134))
- **The runtime base images pin `distroless/static-debian12:nonroot` by tag and digest**, so dependency updates track `:nonroot` and not `:latest`, which runs as root. The digest is unchanged.

### Fixed

- **Every non-transient refused Deployment create or update is reported as `WorkloadRejected`**, not only an `Invalid` one. Before, other refusals, such as a `Forbidden` from RBAC, an admission policy or a webhook, wrote no status. Transient errors still return for retry. The one exception is a `Forbidden` create carrying `NamespaceTerminatingCause` that a live read confirms: it reads `Pending/RunNamespaceUnavailable`. Contributed by Akshat Bhaskar ([@aksbhaskar](https://github.com/aksbhaskar), #275), carried into #311. ([#91](https://github.com/Quinyte/assayd/issues/91))
- **The conformance suite's ancestor answers are cross-checked against the controller's `PolicyReport`**. Contributed by Akshat Bhaskar (#268). ([#180](https://github.com/Quinyte/assayd/issues/180))
- **Test and harness reliability:**
  - an envtest write-count baseline race ([#253](https://github.com/Quinyte/assayd/issues/253));
  - authority tests that left a deny-all admission policy behind ([#300](https://github.com/Quinyte/assayd/issues/300));
  - `internal/refgen` running close to the race-build timeout ([#299](https://github.com/Quinyte/assayd/issues/299));
  - waiting for the Gateway's data-plane Deployment after `Programmed` (#310).
- **The install guide's published-chart path installs, upgrades and verifies chart 0.6.0**, and covers what native tool policy needs on a bring-your-own Gateway ([#290](https://github.com/Quinyte/assayd/issues/290)). It states that assayd writes no egress policy ([#289](https://github.com/Quinyte/assayd/issues/289)).

## [0.6.0]

The first usable release: quickstart, native tool policy, opt-in ingress isolation, and the contributor surface. See [docs/release-notes/v0.6.0.md](docs/release-notes/v0.6.0.md) for the full notes.

### Added

- **Quickstart.** `make quickstart` brings up a kind cluster with Gateway API, agentgateway, and the chart, deploys an echo agent, and shows the eval gate holding a bad revision. The quickstart CI lane checks both outcomes. ([#193](https://github.com/Quinyte/assayd/issues/193), [#196](https://github.com/Quinyte/assayd/issues/196))
- **Native tool policy** (design 30). An Agent with a complete `spec.tools` binding triggers the operator to emit HTTPRoute and AgentgatewayPolicy in the Gateway namespace. `rateLimitPerMinute` is optional. A denied tool is hidden from `tools/list` and refused on `tools/call`; calls beyond the rate limit return an error. Limits: per-Agent policy, not caller isolation; direct egress bypasses the gateway. ([#79](https://github.com/Quinyte/assayd/issues/79))
- **Tool destination authority and re-attestation.** The operator verifies admission policies that reserve Backend writes and manages an attestation token. See [docs/install.md § Approving a tool Backend](docs/install.md#approving-a-tool-backend). ([#79](https://github.com/Quinyte/assayd/issues/79))
- **Admission reserves Backend and route writes.** `admission.backendWriters` controls `AgentgatewayBackend` creates and protected updates in every namespace. A separate reservation restricts routes in managed run namespaces to the operator. Managed tool routes and their policies are reserved in the Gateway namespace; deletions remain governed by RBAC. ([#176](https://github.com/Quinyte/assayd/issues/176), [#79](https://github.com/Quinyte/assayd/issues/79))
- **Opt-in ingress NetworkPolicy** (`gateway.ingressPolicy.enabled`). Requires an enforcing CNI. The policy does not restrict egress. ([#78](https://github.com/Quinyte/assayd/issues/78))
- **Chart-managed Gateway** (`gateway.managed: true`) in the checkout chart. The published 0.5.0 chart does not support this. ([#80](https://github.com/Quinyte/assayd/issues/80))
- **agentgateway 1.8.1 and Gateway API v1.6.0**, pinned in `hack/lib.sh`. ([#197](https://github.com/Quinyte/assayd/issues/197))
- **kagent governance guide** ([docs/guides/kagent.md](docs/guides/kagent.md)): API-key auth and group authz on one kagent route via administrator-authored HTTPRoute; no revision gating. ([#84](https://github.com/Quinyte/assayd/issues/84))
- **agentgateway diagnostics guide** ([docs/guides/agentgateway.md](docs/guides/agentgateway.md)).
- **golangci-lint, govulncheck, dependabot** in CI. ([#188](https://github.com/Quinyte/assayd/issues/188))
- **Chart upgrade test** covering the CRD-not-updated defect. ([#114](https://github.com/Quinyte/assayd/issues/114))
- **Contributor surface:** `CONTRIBUTING.md` with a "first PR in 30 minutes" path, `CHANGELOG.md` back-filled to v0.1.0, issue templates, ten `good first issue` candidates. ([#198](https://github.com/Quinyte/assayd/issues/198), [#199](https://github.com/Quinyte/assayd/issues/199), [#200](https://github.com/Quinyte/assayd/issues/200))
- **Shorter condition and CRD validation messages** with links to reference documentation (design 28). ([#202](https://github.com/Quinyte/assayd/issues/202))
- **docs/compatibility.md** documenting API versioning, deprecation policy, and the compatibility matrix.

### Changed

- **`spec.knowledge`, `spec.llm` and `spec.loop` are now refused at admission.** Nothing enforces these fields. The rules are transition rules (`optionalOldSelf=true`): existing Agents can still be edited. **Upgrade note:** rules take effect when the CRD is applied; `helm upgrade` does not update CRDs. Requires CRDValidationRatcheting on Kubernetes 1.30–1.32. ([#201](https://github.com/Quinyte/assayd/issues/201))
- **New Agents can declare at most one `spec.tools` binding.** A legacy name-only binding is still accepted but does not publish native tool policy. ([#79](https://github.com/Quinyte/assayd/issues/79))
- **Agent names must now be DNS-1035 labels** (lowercase, starts with letter, ends alphanumeric). Existing Agents are exempt under CRD validation ratcheting. ([#237](https://github.com/Quinyte/assayd/issues/237))
- **Prod-profile operator rollouts avoid the old leader-readiness deadlock.** `maxSurge: 0` and `maxUnavailable: 100%` let old pods exit at the cost of a brief reconciliation pause. Check readiness explicitly after upgrading. ([#229](https://github.com/Quinyte/assayd/issues/229))
- **Reconcile split into phase functions** (`internal/controller/agent_controller.go`), no behaviour change. ([#203](https://github.com/Quinyte/assayd/issues/203))
- **AGENTS.md and CLAUDE.md restructured** into short sections; status narrative moved to docs/status.md. ([#204](https://github.com/Quinyte/assayd/issues/204))

### Fixed

- **Go 1.27.5 and `golang.org/x/net` v0.64.0** address advisories reported by the vulnerability gate. ([#285](https://github.com/Quinyte/assayd/pull/285))
- **Unavailable candidate material can hold promotion without stopping serving convergence.** This applies to a new unpinned candidate when the operator verifies an available active revision; it is not a guarantee of traffic reachability. ([#282](https://github.com/Quinyte/assayd/pull/282))
- **Mutable revision material is made immutable in place**, not deleted and recreated. ([#237](https://github.com/Quinyte/assayd/issues/237))

## [0.5.0] - 2026-11-05

The EvalSuite gate: a revision earns its traffic.

### Added

- **EvalSuite CRD** — one to twenty cases per suite, each one message with a `contains` or `equals` expectation and an optional `task_completion` threshold. Admission refuses malformed suites and a second gate on one Agent. ([#103])
- **Eval controller** beside the Agent reconciler sends cases as A2A `SendMessage` to the candidate revision's own Service (not through the gateway, no credential). Each case is claimed in `status.eval` before it is sent. ([#112])
- **Promotion only on a `Passed` verdict** for a gated, unpinned candidate's full digest, with the EvalSuite CRD installed. An Agent with no gate, and a rollback pin the gate admits, promote without one; with the CRD absent, a gated Agent promotes without evaluation under `GatesSkipped=True/EvalSuiteCRDAbsent`. A failing case holds the candidate at zero traffic; a revision+suite pair in `status.eval.failed[]` is never re-run. ([#110])
- **Pin rule (Q5)** — `spec.release.targetRevisionDigest` pins a retained revision past the gate, reported as `GatesBypassed=PinnedRollback`; while the gate is enforced, it refuses a pin to the current candidate or to a revision recorded as failed against the current suite. ([#119])
- **Admission policy for EvalSuite writers** (`assayd-evalsuite-writers`) restricts who may send a namespace's held candidate its cases. ([#125])
- **Gate waiting states** named in `status.eval.blocked` with four reasons, plus `GatesPassed` reasons including `EvalCandidateUnaddressable` and `NoGatesDeclared`. ([#118], [#142], [#138])
- **`ActiveRevisionPassUnrecorded` condition** (reason `NoPassedVerdictRecorded`), set while the gate is enforced, when the active revision has no recorded `Passed` verdict. ([#148])
- **Gateway auth reporting** — a served Agent whose route the Gateway explicitly reports `Accepted=False` or `ResolvedRefs=False` at the route's current generation reads `Ready=False`, phase `Degraded`, reason `ServingRouteNotAccepted`. Missing or stale Gateway status raises nothing. Traffic is not withdrawn. ([#52])
- **Policy-half reporting** says which of the Gateway's answers fired, hedging where agentgateway 1.5.0's `PartiallyValid` cannot be attributed. ([#55])
- **Empty key source detection** — a served API-key Agent whose key source holds no key reads `Ready=False`, reason `ApiKeySourceEmpty`. Only `data` entries count; agentgateway 1.5.0 does not read `binaryData`. ([#71], [#73])
- Every Agent announces `ImageSignatureUnverified`: the operator does not verify image signatures. ([#76])

### Changed

- A candidate the current spec no longer produces is held, pinned or not. After a missing env source or a lasting run-namespace fault, the Agent re-checks every 5 minutes instead of waiting for its next event. ([#163], [#149])
- EvalSuite, eval-record and pin read-failure messages name the error's class, not its raw text, so a varying transport error no longer rewrites status every pass. ([#160])
- A revision Service the operator owns is converged or replaced; a foreign one is refused. ([#54])

### Fixed

- Responder and mcpserver fixtures' unit tests now run in `make test` and CI. ([#150])

## [0.4.1] - 2026-09-16

A fix for a defect in v0.4.0: an Agent could be recorded as API-key enforced on evidence its policy never produced.

### Fixed

- **No Lock credits a 401 on a route the Gateway has not reported.** A Lock's `ProbingAfter` stage is gated on `Accepted=True` AND `ResolvedRefs=True` at the route's current generation; `ProbingBefore` is not gated. A pass that finds otherwise sends no probe and ends; the deadline message names the generation the Gateway last reported for. ([#48])
- A Lock that re-creates a missing policy re-points its route at `status.activeRevision` when that revision has a recorded card. ([#48])
- Attribution is narrowed to the route's single `backendRef`; a route carrying any other number is unattributable. ([#48])
- `spec.card.path` is a bounded path: values with query strings, fragments or escapes are refused at admission. ([#46])

## [0.4.0] - 2026-09-15

MCP tool routes have an owner; the operator's outbound requests stay where they were sent.

### Added

- **`admission.toolRouteWriters`** names the users and groups who may publish MCP tool routes. The serving listener stays the operator's; tool route hostnames may not intersect Agent serving hosts. ([#39])
- Docs carry the user path end to end: install, API keys, CRD upgrade, agent contract, and the MCP walkthrough. ([#37], [#42])

### Changed

- A non-lowercase `gateway.hostnameSuffix` is refused by the chart at render and by the operator at startup. ([#39])

### Fixed

- The card fetch goes to the revision's Service; the auth probe goes to the configured Gateway serving URL. Both refuse redirects. An agent can no longer steer either request at another host. ([#38])

## [0.3.0] - 2026-09-14

The gateway authenticates API-key Agents the operator publishes through the Create transaction (design 03's first slice).

### Added

- **The operator writes and verifies the auth policy of an API-key Agent it publishes by `Create` or locks by `Lock`** (`<agent>-auth`): one `AgentgatewayPolicy` with API-key authentication, plus a CEL rule admitting the namespace group. `auth: none` is published at once with no probe. A route published before the compiler is refused as `Adopt` and gets no policy. ([#27]–[#31])
- **Create transaction** — a new API-key Agent's route is published only after an anonymous request through the Gateway gets an attributable `401`. ([#30])
- **Lock transaction** — a served `auth: none` Agent edited to `apikey` is locked in place and trusted only after an anonymous request through its route gets an attributable `401`. A refused `Adopt` is locked the same way only when its recorded `refusedMode` is not already `apikey`: the owner edits `auth` to `none`, waits for `refusedMode` to read `none`, then edits it to `apikey`. ([#31])
- Deleted route is re-created from recorded state. A deleted policy is re-written without withdrawing the route; the route stays published while the policy is recovered, and nothing bounds when enforcement returns (the write can fail, and a written policy must still converge at the Gateway). ([#31])
- Gateway-level auth policies are detected and hold new API-key Agents; a policy that could widen an already-served API-key Agent sets `GovernanceSkipped=True` and `PolicyApplyIncomplete=True`, both reason `GatewayAuthPolicy`. ([#35])
- `ForeignTrafficPolicy` reports a policy on the route that the operator did not emit. ([#31])
- Admission reserves `AgentgatewayPolicy` authorship and API-key `ConfigMap`s in run namespaces to the operator and listed administrators. ([#29])
- Envtest reruns three times nightly to verify isolation. ([#33])

### Changed

- With `gateway.enabled: true`, an Agent with no `expose` block now gets API-key authentication. `auth: none` opts out and publishes unauthenticated. ([#27])
- `gateway.servingUrl` is required when `gateway.enabled` is true. ([#27])
- `expose.a2a.auth` is required; `spec.budget` is refused at admission. ([#27])
- Existing routes can remain unauthenticated under a refused Adopt (routes published before the compiler, or whose status was lost). ([#31])

## [0.2.1] - 2026-09-11

A fully attested re-release; use this instead of v0.2.0.

### Added

- An e2e fixture completes a task by calling an MCP tool through the gateway. The operator injects `ASSAYD_GATEWAY_URL` only when `gateway.url` is set. ([#12])

### Fixed

- The release workflow no longer fails when a GitHub Release already exists for the tag. ([#16])
- The e2e harness no longer fails intermittently on "registry already exists". ([#14])

### Changed

- `docs/supply-chain.md` describes what is actually published. ([#13])

## [0.2.0] - 2026-09-11

The first release under the assayd name.

### Added

- **The operator emits each Agent's serving `HTTPRoute`** when `gateway.enabled: true`. One route per Agent, in `assayd-run-<namespace>`, pointing at the serving revision's Service. Drift-corrected and collision-checked; the finalizer revokes it. ([#6])
- **A Service per revision**, so a Pod can finally be reached. ([commit 30bfae1])
- **The operator fetches the card** the container serves and validates it. ([commit b8124b6])
- An e2e fixture completes a real A2A task through the gateway (A2A 1.0 `SendMessage` on the HTTP+JSON binding). ([commit 2eb2577], [#10])
- Gateway path measured on k3d against agentgateway 1.5.0: a disallowed principal gets `403` while a permitted one gets `200`, under a hand-authored API-key and CEL policy. ([#6])
- MCP tool call goes through the gateway with a hand-authored tool allowlist filtering `tools/list`. ([commit dabf9f3])
- CODEOWNERS and a PR template that asks for evidence.
- SECURITY.md names Quinyte as the CRA entity.

### Changed

- The API group is `assayd.dev`; the module is `github.com/Quinyte/assayd`.
- `plume-operator` and `charts/plume` packages are deleted; everything ships as `assayd-operator` and `charts/assayd`.

## [0.1.1] - 2026-08-25

Fixes for the first release and CI stabilization.

### Fixed

- Install paths the self-hosted detour left behind. Registry paths are lowercased; an OCI repo name cannot be "Quinyte".
- The e2e runner's kubeconfig assumption.
- Cross-compile the multi-arch image instead of emulating it.

### Changed

- CI reverted to GitHub-hosted runners.
- CLAUDE.md rewritten: it said the opposite of what is true.

## [0.1.0] - 2026-08-23

Initial release under the `plume.dev/v1alpha1` API group. The e2e ran `registry.k8s.io/pause`: it verified that a workload starts (`TestWorkloadActuallyRuns`), not A2A or gateway behaviour.

### Added

- **Agent CRD** (`agents.plume.dev/v1alpha1`) with revision hashing and rollout.
- **Helm chart** with the operator, RBAC, and admission policies.
- **Operator** reconciles Agents to Deployments.
- Release images are cosign-signed (keyless) and carry an SPDX SBOM.
- CI runs on k3d and kind; pinned supply chain.
- Docs: architecture, designs, ADRs, diagrams.

[Unreleased]: https://github.com/Quinyte/assayd/compare/v0.11.0...HEAD
[0.11.0]: https://github.com/Quinyte/assayd/compare/v0.10.0...v0.11.0
[0.11.0-rc.2]: https://github.com/Quinyte/assayd/compare/v0.10.0...v0.11.0-rc.2
[0.10.0]: https://github.com/Quinyte/assayd/compare/v0.9.0...v0.10.0
[0.10.0-rc.1]: https://github.com/Quinyte/assayd/compare/v0.9.0...v0.10.0-rc.1
[0.9.0]: https://github.com/Quinyte/assayd/compare/v0.8.0...v0.9.0
[0.9.0-rc.2]: https://github.com/Quinyte/assayd/compare/v0.8.0...v0.9.0-rc.2
[0.9.0-rc.1]: https://github.com/Quinyte/assayd/compare/v0.8.0...v0.9.0-rc.1
[0.8.0]: https://github.com/Quinyte/assayd/compare/v0.7.0...v0.8.0
[0.8.0-rc.2]: https://github.com/Quinyte/assayd/compare/v0.7.0...v0.8.0-rc.2
[0.8.0-rc.1]: https://github.com/Quinyte/assayd/compare/v0.7.0...v0.8.0-rc.1
[0.7.0]: https://github.com/Quinyte/assayd/compare/v0.6.0...v0.7.0
[0.6.0]: https://github.com/Quinyte/assayd/compare/v0.5.0...v0.6.0
[0.5.0]: https://github.com/Quinyte/assayd/compare/v0.4.1...v0.5.0
[0.4.1]: https://github.com/Quinyte/assayd/compare/v0.4.0...v0.4.1
[0.4.0]: https://github.com/Quinyte/assayd/compare/v0.3.0...v0.4.0
[0.3.0]: https://github.com/Quinyte/assayd/compare/v0.2.1...v0.3.0
[0.2.1]: https://github.com/Quinyte/assayd/compare/v0.2.0...v0.2.1
[0.2.0]: https://github.com/Quinyte/assayd/compare/v0.1.1...v0.2.0
[0.1.1]: https://github.com/Quinyte/assayd/compare/v0.1.0...v0.1.1
[0.1.0]: https://github.com/Quinyte/assayd/releases/tag/v0.1.0

[#6]: https://github.com/Quinyte/assayd/pull/6
[#10]: https://github.com/Quinyte/assayd/pull/10
[#12]: https://github.com/Quinyte/assayd/pull/12
[#13]: https://github.com/Quinyte/assayd/pull/13
[#14]: https://github.com/Quinyte/assayd/pull/14
[#16]: https://github.com/Quinyte/assayd/pull/16
[#27]: https://github.com/Quinyte/assayd/pull/27
[#28]: https://github.com/Quinyte/assayd/pull/28
[#29]: https://github.com/Quinyte/assayd/pull/29
[#30]: https://github.com/Quinyte/assayd/pull/30
[#31]: https://github.com/Quinyte/assayd/pull/31
[#33]: https://github.com/Quinyte/assayd/pull/33
[#35]: https://github.com/Quinyte/assayd/pull/35
[#37]: https://github.com/Quinyte/assayd/pull/37
[#38]: https://github.com/Quinyte/assayd/pull/38
[#39]: https://github.com/Quinyte/assayd/pull/39
[#42]: https://github.com/Quinyte/assayd/pull/42
[#46]: https://github.com/Quinyte/assayd/pull/46
[#48]: https://github.com/Quinyte/assayd/pull/48
[#52]: https://github.com/Quinyte/assayd/pull/52
[#54]: https://github.com/Quinyte/assayd/pull/54
[#55]: https://github.com/Quinyte/assayd/pull/55
[#71]: https://github.com/Quinyte/assayd/pull/71
[#73]: https://github.com/Quinyte/assayd/pull/73
[#76]: https://github.com/Quinyte/assayd/pull/76
[#103]: https://github.com/Quinyte/assayd/pull/103
[#110]: https://github.com/Quinyte/assayd/pull/110
[#112]: https://github.com/Quinyte/assayd/pull/112
[#118]: https://github.com/Quinyte/assayd/pull/118
[#119]: https://github.com/Quinyte/assayd/pull/119
[#125]: https://github.com/Quinyte/assayd/pull/125
[#138]: https://github.com/Quinyte/assayd/pull/138
[#142]: https://github.com/Quinyte/assayd/pull/142
[#148]: https://github.com/Quinyte/assayd/pull/148
[#149]: https://github.com/Quinyte/assayd/pull/149
[#150]: https://github.com/Quinyte/assayd/pull/150
[#160]: https://github.com/Quinyte/assayd/pull/160
[#163]: https://github.com/Quinyte/assayd/pull/163
[commit 30bfae1]: https://github.com/Quinyte/assayd/commit/30bfae1
[commit b8124b6]: https://github.com/Quinyte/assayd/commit/b8124b6
[commit 2eb2577]: https://github.com/Quinyte/assayd/commit/2eb2577
[commit dabf9f3]: https://github.com/Quinyte/assayd/commit/dabf9f3
[#201]: https://github.com/Quinyte/assayd/issues/201
