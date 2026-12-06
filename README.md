# assayd

**assayd is a Kubernetes-native gate and policy layer for A2A agents.** For each new candidate revision of an Agent under an enforced gate, it runs the revision's EvalSuite and promotes only on a passing verdict — see [docs/status.md](docs/status.md) for the exceptions. When the gateway is enabled, it compiles the Agent's declared intent — today, API-key authentication and group authorization — into gateway policy; it reads Accepted/Attached status from the gateway, and separately, an attributable anonymous 401 shows only that unauthenticated access was refused by the replica that answered.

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

**What v0.6 defers:** canary rollouts, LLM-based judges, dataset-based evaluation, budget enforcement (`spec.budget` is refused at admission). Additional exclusions in [docs/roadmap/v0.6.md §5](docs/roadmap/v0.6.md#5-out-of-scope-for-v06).

## Links

| Doc | What |
|---|---|
| [docs/status.md](docs/status.md) | What assayd does and does not do today, pending work |
| [docs/install.md](docs/install.md) | Installing with a gateway, API keys, CRD upgrades |
| [docs/troubleshooting.md](docs/troubleshooting.md) | Conditions and their causes; publishing an MCP tool behind the gateway |
| [examples/](examples/) | The quickstart's echo agent step by step |
| [CONTRIBUTING.md](CONTRIBUTING.md) | Your first PR in 30 minutes, DCO |
| [docs/roadmap/v0.6.md](docs/roadmap/v0.6.md) | The active roadmap |
| [docs/architecture.md](docs/architecture.md#the-app-cr--whole-products-not-just-plumbing) | Full architecture (canonical) |
| [SECURITY.md](SECURITY.md) | Security policy and what is NOT yet enforced |

## Licence

Apache-2.0 — see [LICENSE](LICENSE). Contributions are under the [DCO](CONTRIBUTING.md#sign-your-commits-dco); there is no CLA.
