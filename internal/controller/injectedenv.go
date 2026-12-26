// SPDX-FileCopyrightText: 2026 Quinyte
// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"strings"

	corev1 "k8s.io/api/core/v1"
)

// InjectedEnvPrefix is reserved to the operator. Design 02 §11 has always said
// this design owns the injected env contract and design 09 says templates
// "consume, never define" it — but nothing reserved the namespace, so a user
// could set ASSAYD_GATEWAY_URL in spec.runtime.env and Kubernetes would keep the
// LAST duplicate in the container. That is a redirect of the agent's egress
// away from the chokepoint every guarantee in this platform is enforced at,
// written by the person the chokepoint constrains. Admission now rejects the
// prefix (A65); injection appends after user env as defence in depth, so the
// operator's value wins even if a path ever reached here without admission.
const InjectedEnvPrefix = "ASSAYD_"

// EnvGatewayURL is the base URL of the agentgateway an agent's egress traverses.
const EnvGatewayURL = "ASSAYD_GATEWAY_URL"

// EnvToolHost is the Host header to use with ASSAYD_GATEWAY_URL for MCP tool calls
// (design 30). It is the managed hostname <agent>.<namespace>.tools.<suffix>.
const EnvToolHost = "ASSAYD_TOOL_HOST"

// EnvToolTokenFile is the path of the token to send with every tool call
// (design 32). It is set only for an Agent whose binding sets callerAuth. The
// kubelet replaces the file, so an agent reads it for each request.
const EnvToolTokenFile = "ASSAYD_TOOL_TOKEN_FILE"

// EnvAgentGatewayURL and EnvAgentTokenDir are what an Agent needs to call the
// Agents in its spec.agents (design 37). The URL is the serving listener's:
// ASSAYD_GATEWAY_URL is the tools listener, where no Agent answers. The directory
// holds one file for each called Agent. Its name is the Host to send, and its
// content is the bearer token. The kubelet replaces the files.
const (
	EnvAgentGatewayURL = "ASSAYD_AGENT_GATEWAY_URL"
	EnvAgentTokenDir   = "ASSAYD_AGENT_TOKEN_DIR"
)

// toolBindingEnv is the name of a tool variable for a binding with this
// hostPrefix (design 35). Two prefixes cannot give one name, because a DNS label
// has neither upper case nor an underscore.
func toolBindingEnv(name, hostPrefix string) string {
	return name + "_" + strings.ToUpper(strings.ReplaceAll(hostPrefix, "-", "_"))
}

// injectedEnv returns the operator-owned variables for one workload.
//
// **Only what has a producer is injected.** Design 02 §11 names three variables
// and design 09's reference loop consumes them, but two have nothing to produce
// a value from today and this function does not invent one:
//
//   - ASSAYD_KG_ENDPOINTS would carry the resolved endpoint per knowledge
//     binding. There is no KnowledgeGraph CR in any design to resolve one from
//     — design 01 is the KnowledgeGraphProvider protocol and design 13 the
//     Graphiti adapter; neither declares the kind. Owed there.
//   - ASSAYD_NATS_URL is the JetStream task store that makes replicas>1 safe.
//     No NATS ships in the chart at all, so there is no address and no
//     credential. Owed to design 07.
//
// Injecting a placeholder for either would be worse than omitting it: an agent
// that reads an address and fails to connect looks like an outage, while an
// agent that finds the variable absent can take its documented fallback. Design
// 02 §5 carries both as unavailable, and TaskStateUnverified is the condition
// that already exists to say so for the second.
//
// **These are not revision material, and that is a decision rather than an
// oversight (A65).** The values are operator-owned, identical for every Agent
// in the cluster, and not something a user can set. A gate exists to stop a
// user publishing capability an evaluation never saw; an administrator moving
// the cluster's gateway is a cluster operation, and gating it would make every
// Agent in the cluster mint a candidate simultaneously and wait for an eval —
// during an infrastructure migration, which is the worst moment to freeze every
// rollout. Stated as an exception in the same terms as runtime.resources: the
// gate covers named release material and capability configuration, and this is
// neither.
func injectedEnv(cfg InjectedEnvConfig) []corev1.EnvVar {
	var out []corev1.EnvVar
	if cfg.GatewayURL != "" {
		out = append(out, corev1.EnvVar{Name: EnvGatewayURL, Value: cfg.GatewayURL})
	}
	// Design 30: ASSAYD_TOOL_HOST is injected only when the gateway URL is set
	// and the tool binding is complete. It is rendered from revision intent.
	if cfg.GatewayURL != "" && cfg.ToolHost != "" {
		out = append(out, corev1.EnvVar{Name: EnvToolHost, Value: cfg.ToolHost})
	}
	if cfg.ToolTokenFile != "" {
		out = append(out, corev1.EnvVar{Name: EnvToolTokenFile, Value: cfg.ToolTokenFile})
	}
	for _, tool := range cfg.PrefixedTools {
		out = append(out, corev1.EnvVar{Name: toolBindingEnv(EnvToolHost, tool.HostPrefix), Value: tool.Host})
		if tool.TokenFile != "" {
			out = append(out, corev1.EnvVar{Name: toolBindingEnv(EnvToolTokenFile, tool.HostPrefix), Value: tool.TokenFile})
		}
	}
	if len(cfg.AgentHosts) > 0 {
		out = append(out,
			corev1.EnvVar{Name: EnvAgentGatewayURL, Value: cfg.AgentGatewayURL},
			corev1.EnvVar{Name: EnvAgentTokenDir, Value: agentTokenMountDir})
	}
	return out
}

// InjectedEnvConfig is what the operator knows that an Agent does not. It is
// operator configuration, not spec: a flag on the operator, so one cluster has
// one answer and no Agent can disagree with it.
type InjectedEnvConfig struct {
	// GatewayURL is empty when no gateway is installed — the chart defaults
	// gateway.enabled to false and ships no agentgateway subchart (design 07
	// §3). Empty means the variable is not set at all.
	GatewayURL string
	// ToolHost is the Host header for MCP tool calls (design 30). It is set
	// per-Agent from the tool binding: <agent>.<namespace>.tools.<suffix>.
	// Empty when the binding is incomplete or no gateway is installed.
	// Mints with the revision because it is rendered from revision intent.
	ToolHost string
	// ToolTokenFile is where the Agent's tool token is mounted (design 32). It
	// is set per-Agent, only beside a ToolHost and only with callerAuth.
	ToolTokenFile string
	// PrefixedTools is the same for each binding with a hostPrefix (design 35),
	// in hostPrefix order.
	PrefixedTools []InjectedTool
	// AgentGatewayURL is the serving listener's address, and AgentHosts are the
	// hosts of the Agents this one calls, sorted (design 37). Both are set
	// per-Agent, only with spec.agents and only with the gateway enabled.
	AgentGatewayURL string
	AgentHosts      []string
}

// InjectedTool is what an Agent is told about one binding with a hostPrefix.
type InjectedTool struct {
	HostPrefix string
	// Host is the Host header for this binding's calls.
	Host string
	// TokenFile is where its token is mounted, or "" without callerAuth.
	TokenFile string
}

// agentTokens lists the tokens in the directory EnvAgentTokenDir names.
func (cfg InjectedEnvConfig) agentTokens() []callerToken {
	tokens := make([]callerToken, 0, len(cfg.AgentHosts))
	for _, host := range cfg.AgentHosts {
		tokens = append(tokens, callerToken{audience: host, path: host})
	}
	return tokens
}

// toolTokens lists the tokens that the tool variables above point at.
func (cfg InjectedEnvConfig) toolTokens() []callerToken {
	var tokens []callerToken
	if cfg.ToolTokenFile != "" {
		tokens = append(tokens, callerToken{audience: cfg.ToolHost, path: toolTokenPath("")})
	}
	for _, tool := range cfg.PrefixedTools {
		if tool.TokenFile != "" {
			tokens = append(tokens, callerToken{audience: tool.Host, path: toolTokenPath(tool.HostPrefix)})
		}
	}
	return tokens
}

// withInjectedEnv appends the operator's variables after the user's. Order is
// the mechanism: the kubelet resolves duplicates last-wins, so appending is
// what makes the operator authoritative.
func withInjectedEnv(user []corev1.EnvVar, cfg InjectedEnvConfig) []corev1.EnvVar {
	inj := injectedEnv(cfg)
	if len(inj) == 0 {
		return user
	}
	return append(append(make([]corev1.EnvVar, 0, len(user)+len(inj)), user...), inj...)
}
