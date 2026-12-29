# assayd

**assayd is a small Kubernetes operator that holds a new agent version until it passes its evals, and turns the same Agent spec into gateway access and tool policy.**

You write a suite of checks and set it as a gate on your A2A agent. When you change the agent, assayd runs the checks against the new version first. If they pass, it takes over. If they fail, it is held, and the version already serving stays in place.

With the gateway enabled, assayd also turns the Agent's settings into [agentgateway](https://github.com/agentgateway/agentgateway) policy: API keys, group access, an MCP tool allowlist and an optional rate limit.

[![License](https://img.shields.io/badge/license-Apache--2.0-blue.svg)](LICENSE)

> **Pre-1.0.** Checks are text matches today, a gated agent has to offer [A2A 1.0 over HTTP+JSON or JSON-RPC](docs/agent-contract.md), and assayd does not restrict what an agent reaches outside the gateway. [What assayd does and does not do today](docs/status.md) covers the limits and the exceptions to the gate.

## Quickstart

Try it on your laptop. You don't need a model API key. This brings up a local kind cluster with a gated agent answering through the gateway, then applies a bad revision and shows it being held:

```bash
# Prerequisites: Git, Docker, kind, kubectl, helm, jq, openssl, curl, make, Bash
git clone https://github.com/Quinyte/assayd.git
cd assayd
make quickstart
```

It takes about 1 m 20 s – 1 m 45 s on a laptop. At the end you see a `200` with `echo: hello` through the gateway and a held bad revision.

Then run an agent of your own. It is one small Python file, and one command builds it, has assayd check it and asks it a question:

```bash
./examples/try.sh examples/my-agent
```

[Your own agent](examples/my-agent/README.md) goes on from there: break it, see it held, and make it yours.

```bash
make quickstart-clean   # delete the cluster and state
```

For production installs, see [docs/install.md](docs/install.md).

## What the gateway policy covers

- **Access:** API-key authentication and group authorization. An attributable anonymous 401 shows only that the replica that answered refused unauthenticated access.
- **Tools:** the allowlist and rate limit apply to each complete `spec.tools` binding of the serving revision, and of a version at the gate on the tool hosts that the serving one does not use, with `requiresApproval` unset or false, and only against an approved Backend. They cover only calls sent through the gateway.
- **Status:** the operator reads Accepted/Attached status from the gateway. `ToolPolicyApplied=True` reports control-plane convergence, not enforcement on every proxy.

## What assayd does NOT try to be

An agent framework or LLM runtime, a sandbox, an identity system, or an agent registry. Good open-source projects exist for each (kagent, Agent Sandbox, SPIFFE/SPIRE, agent registries), and assayd will integrate with them rather than rebuilding them.

**What assayd does not do yet:**
- canary rollouts;
- LLM-based judges;
- dataset-based evaluation;
- budget enforcement (`spec.budget` is refused at admission);
- restricting an agent's direct egress, so a tool call that bypasses the gateway is not governed.

More exclusions are in [docs/roadmap/v0.11.md §5](docs/roadmap/v0.11.md#5-out-of-scope-for-v011). The Kubernetes floor is 1.33 ([compatibility](docs/compatibility.md)).

## Links

| Doc | What |
|---|---|
| [docs/status.md](docs/status.md) | What assayd does and does not do today, pending work |
| [docs/install.md](docs/install.md) | Installing with a gateway, API keys, CRD upgrades, and approving MCP tool Backends |
| [docs/troubleshooting.md](docs/troubleshooting.md) | Conditions and their causes |
| [examples/](examples/) | Where to start: see a bad version held, run your own agent, give one tools, then have one ask another |
| [examples/my-agent/](examples/my-agent/) | Your own agent on the quickstart's cluster, from one small Python file |
| [examples/google-adk/](examples/google-adk/) | A Google ADK agent behind the gate, with one tool allowed and one refused |
| [examples/agent-to-agent/](examples/agent-to-agent/) | One agent asks another, which lists who may ask it |
| [CONTRIBUTING.md](CONTRIBUTING.md) | Your first PR in 30 minutes, DCO |
| [docs/roadmap/v0.11.md](docs/roadmap/v0.11.md) | The active v0.11.0 roadmap; [v0.10.md](docs/roadmap/v0.10.md) is complete |
| [docs/architecture.md](docs/architecture.md#the-app-cr--whole-products-not-just-plumbing) | Full architecture (canonical) |
| [SECURITY.md](SECURITY.md) | Security policy and what is NOT yet enforced |

## Licence

Apache-2.0 — see [LICENSE](LICENSE). Contributions are under the [DCO](CONTRIBUTING.md#sign-your-commits-dco); there is no CLA.
