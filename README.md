# assayd

**assayd is a Kubernetes-native gate and policy layer for A2A agents.** For each new candidate revision of an Agent under an enforced gate, it runs the revision's EvalSuite and promotes only on a passing verdict — see [docs/status.md](docs/status.md) for the exceptions. When the gateway is enabled, it compiles the Agent's declared intent into gateway policy. Today that intent is API-key authentication and group authorization, plus an MCP tool allowlist and an optional per-minute rate limit. The tool policy applies to the serving revision's complete `spec.tools` binding, with `requiresApproval` unset or false, and only against an approved Backend. The operator reads Accepted/Attached status from the gateway. Separately, an attributable anonymous 401 shows only that the replica that answered refused unauthenticated access. `ToolPolicyApplied=True` reports control-plane convergence, not enforcement on every proxy, and tool policy covers only calls sent through the gateway.

[![License](https://img.shields.io/badge/license-Apache--2.0-blue.svg)](LICENSE)

> **Pre-1.0.** See [What assayd does and does not do today](docs/status.md) before assuming a capability.

## Quickstart

Bring up assayd on a local kind cluster with a gated agent answering through the gateway and a bad revision held:

```bash
# Prerequisites: Docker, kind, kubectl, helm, jq, openssl, curl, make, Bash
# Run from the checkout root
make quickstart
```

It takes about 1 m 20 s – 1 m 45 s on a laptop. At the end you see a `200` with `echo: hello` through the gateway and a held bad revision.

```bash
make quickstart-clean   # delete the cluster and state
```

For production installs, see [docs/install.md](docs/install.md).

## What assayd does NOT try to be

An agent framework or LLM runtime, a sandbox, an identity system, or an agent registry. Good open-source projects exist for each (kagent, Agent Sandbox, SPIFFE/SPIRE, agent registries), and assayd will integrate with them rather than rebuilding them.

**What assayd does not do yet:**
- canary rollouts;
- LLM-based judges;
- dataset-based evaluation;
- budget enforcement (`spec.budget` is refused at admission);
- restricting an agent's direct egress, so a tool call that bypasses the gateway is not governed.

More exclusions are in [docs/roadmap/v0.7.md §5](docs/roadmap/v0.7.md#5-out-of-scope-for-v07). The Kubernetes floor is 1.33 ([compatibility](docs/compatibility.md)).

## Links

| Doc | What |
|---|---|
| [docs/status.md](docs/status.md) | What assayd does and does not do today, pending work |
| [docs/install.md](docs/install.md) | Installing with a gateway, API keys, CRD upgrades, and approving MCP tool Backends |
| [docs/troubleshooting.md](docs/troubleshooting.md) | Conditions and their causes |
| [examples/](examples/) | The quickstart's echo agent step by step |
| [CONTRIBUTING.md](CONTRIBUTING.md) | Your first PR in 30 minutes, DCO |
| [docs/roadmap/v0.8.md](docs/roadmap/v0.8.md) | The proposed next roadmap (v0.8.0); [v0.7.md](docs/roadmap/v0.7.md) is complete |
| [docs/architecture.md](docs/architecture.md#the-app-cr--whole-products-not-just-plumbing) | Full architecture (canonical) |
| [SECURITY.md](SECURITY.md) | Security policy and what is NOT yet enforced |

## Licence

Apache-2.0 — see [LICENSE](LICENSE). Contributions are under the [DCO](CONTRIBUTING.md#sign-your-commits-dco); there is no CLA.
