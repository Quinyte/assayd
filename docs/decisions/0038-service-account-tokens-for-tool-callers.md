# ADR-0038: Kubernetes service account tokens identify an Agent to its tools until SPIRE is built

- **Status**: accepted · 2026-12-24 · decided by the project owner on 2026-12-24, choosing among the methods in [design 32](../designs/32-tool-caller-identity.md) §2 (ADR-0036 Amendment 3). Interim: it ends when the SPIFFE/SPIRE identity of ADR-0010 is built. ADR-0010 is not superseded, and FR-30 stays unmet.

## Context

Design 30 limits which tools an Agent's tool route allows, and leaves open who may call it ([#81](https://github.com/Quinyte/assayd/issues/81)). ADR-0010 names SPIFFE/SPIRE as the workload identity authority, but nothing in assayd installs it. It needs a server, a node agent, a stored signing key (ADR-0035) and a SPIFFE-aware client in every agent.

Kubernetes already gives every Pod an identity, signs short-lived tokens for it, and publishes the public keys. agentgateway 1.8.1 can check such a token on a route.

## Decision

- An Agent that sets `spec.tools[].callerAuth: ServiceAccountToken` runs as its own ServiceAccount and gets a one-hour token made out to its own tool host.
- The gateway checks the token on that Agent's tool route, and refuses every caller but that ServiceAccount.
- It is opt-in. An agent that does not send the token would lose its tools, so turning it on for everyone would break every existing Agent.
- The operator never holds an Agent's token. It reads only the cluster's issuer and public keys, and is not granted `serviceaccounts/token`.

## Consequences

- **A weaker identity than ADR-0010's.** The token is a bearer secret, sent over a plain HTTP listener. A copy works until it expires. A client certificate would not have that weakness.
- **The agent must change**, so FR-1's "no agent-code changes" does not hold for an Agent that opts in.
- **It trusts the run namespace** (ADR-0029). Anyone who can create Pods or request tokens there can act as its Agents.
- The operator's ClusterRole gains `get`, `create` and `delete` on `serviceaccounts`, and `get` on the two key-discovery URLs.
- Moving to SPIRE later adds a value to `callerAuth`, not a new field.
- Agent-to-Agent identity is a separate decision. It may reuse the per-Agent ServiceAccount. (It does: [design 37](../designs/37-agent-to-agent-identity.md), built 2026-12-26.)
