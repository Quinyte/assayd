# assayd

assayd is a small Kubernetes operator that holds a new agent version until it passes its evals, and turns the same Agent spec into gateway access and tool policy.

> **Pre-1.0.** Read [what assayd does and does not do today](https://github.com/Quinyte/assayd/blob/main/docs/status.md) before you rely on it.

## What you get

- **An `Agent` resource** for a container that speaks A2A. The operator deploys it and gives each version its own revision.
- **An eval gate**, for an Agent that declares one. A new revision answers the cases in an `EvalSuite`, and takes traffic only after it passes. The cases are text matches. The [exceptions](https://github.com/Quinyte/assayd/blob/main/docs/status.md#gate-exceptions) are listed.
- **Gateway policy**, when you turn the gateway on. The operator writes agentgateway policy for API keys, allowed groups, an MCP tool allowlist and an optional rate limit.

## Before you install

- Kubernetes 1.33 or later.
- For the gateway, install the Gateway API CRDs, agentgateway and its CRDs first. This chart installs none of them.

Follow the [install guide](https://github.com/Quinyte/assayd/blob/main/docs/install.md). It covers verifying the chart's signature, the gateway settings and a first Agent.

## What to know first

- **The gateway is off by default.** With `gateway.enabled: false`, the operator adds no authentication and no tool policy.
- **Calls around the gateway are not controlled.** An agent can call a tool directly, and by default its Pods can be reached directly too.
- **`helm upgrade` does not update the CRDs.** Apply them yourself before each [upgrade](https://github.com/Quinyte/assayd/blob/main/docs/install.md#6-upgrading).

Every setting is described in [values.yaml](https://github.com/Quinyte/assayd/blob/main/charts/assayd/values.yaml). Report a problem in [GitHub issues](https://github.com/Quinyte/assayd/issues), and a vulnerability as [SECURITY.md](https://github.com/Quinyte/assayd/blob/main/SECURITY.md) says.
