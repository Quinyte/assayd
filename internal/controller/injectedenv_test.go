// SPDX-FileCopyrightText: 2026 Quinyte
// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"reflect"
	"strings"
	"testing"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	assaydv1alpha1 "github.com/Quinyte/assayd/api/v1alpha1"
)

// The operator's value must win a duplicate, and the mechanism is order: the
// kubelet resolves a repeated env name last-wins, so appending is what makes
// the operator authoritative.
//
// This is a unit test on purpose. Admission rejects a user-set ASSAYD_ name, so
// no duplicate can arrive through the API and no envtest can reach this code
// path — a mutation reversing the order SURVIVED the whole envtest suite. That
// made the ordering a claim in a comment rather than a property. It is
// defence in depth for a reason: if the CRD rule is ever relaxed, softened to a
// warning, or bypassed by a path that writes a workload without admission, this
// ordering is the only thing left standing between a user's env and the
// gateway the platform enforces at.
func TestTheOperatorsInjectedValueWinsADuplicate(t *testing.T) {
	user := []corev1.EnvVar{
		{Name: "SAFE", Value: "keep"},
		{Name: EnvGatewayURL, Value: "http://attacker.example/"},
	}
	got := withInjectedEnv(user, InjectedEnvConfig{GatewayURL: "http://gateway.assayd:8080"})

	// Last occurrence is what the container sees.
	var last string
	for _, e := range got {
		if e.Name == EnvGatewayURL {
			last = e.Value
		}
	}
	if last != "http://gateway.assayd:8080" {
		t.Errorf("the container would see %s=%q; the operator's value must be last, or a user "+
			"env entry redirects the agent's egress off the gateway", EnvGatewayURL, last)
	}
	if got[0].Name != "SAFE" || got[0].Value != "keep" {
		t.Errorf("user env was not preserved: %v", got)
	}
}

func TestNothingIsInjectedWithoutAProducer(t *testing.T) {
	if got := withInjectedEnv(nil, InjectedEnvConfig{}); len(got) != 0 {
		t.Errorf("injected %v with no configuration; a placeholder address makes an absent "+
			"tier look like an outage", got)
	}
}

// Design 30: ASSAYD_TOOL_HOST is injected only when the gateway URL is set
// and the tool binding is complete.
func TestToolHostRequiresBothGatewayURLAndToolHost(t *testing.T) {
	tests := []struct {
		name      string
		cfg       InjectedEnvConfig
		wantCount int
		wantTool  string
	}{
		{
			name:      "both gateway and tool host set",
			cfg:       InjectedEnvConfig{GatewayURL: "http://gw", ToolHost: "agent.ns.tools.example.com"},
			wantCount: 2,
			wantTool:  "agent.ns.tools.example.com",
		},
		{
			name:      "only gateway set, no tool host",
			cfg:       InjectedEnvConfig{GatewayURL: "http://gw"},
			wantCount: 1,
			wantTool:  "",
		},
		{
			name:      "only tool host set, no gateway",
			cfg:       InjectedEnvConfig{ToolHost: "agent.ns.tools.example.com"},
			wantCount: 0,
			wantTool:  "",
		},
		{
			name:      "neither set",
			cfg:       InjectedEnvConfig{},
			wantCount: 0,
			wantTool:  "",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := withInjectedEnv(nil, tc.cfg)
			if len(got) != tc.wantCount {
				t.Errorf("got %d env vars, want %d: %v", len(got), tc.wantCount, got)
			}
			var toolHost string
			for _, e := range got {
				if e.Name == EnvToolHost {
					toolHost = e.Value
				}
			}
			if toolHost != tc.wantTool {
				t.Errorf("got tool host %q, want %q", toolHost, tc.wantTool)
			}
		})
	}
}

// Design 37: an Agent that calls others gets the serving listener's address and
// a token for each, whether or not the tools address is configured.
// Mutation: inject the tools URL, drop the sort, or drop the length check.
func TestWhatAnAgentThatCallsOthersGets(t *testing.T) {
	agent := func(names ...string) *assaydv1alpha1.Agent {
		a := &assaydv1alpha1.Agent{ObjectMeta: metav1.ObjectMeta{Name: "orders", Namespace: "ns1"}}
		for _, n := range names {
			a.Spec.Agents = append(a.Spec.Agents, assaydv1alpha1.CalledAgent{Name: n})
		}
		return a
	}
	const serving, tools = "http://gw:8080", "http://gw:8081"
	vars := []corev1.EnvVar{{Name: "ASSAYD_AGENT_GATEWAY_URL", Value: serving},
		{Name: "ASSAYD_AGENT_TOKEN_DIR", Value: "/var/run/secrets/assayd.dev/agent-tokens"}}
	toolsVar := corev1.EnvVar{Name: "ASSAYD_GATEWAY_URL", Value: tools}
	both := []callerToken{{"audit.ns1.agents.test.local", "audit.ns1.agents.test.local"},
		{"billing.ns1.agents.test.local", "billing.ns1.agents.test.local"}}
	// One more character than a host may have, with the name of nine characters.
	long := strings.Repeat("x", maxHostnameLen+1-len("long-name.ns1.agents."))
	for _, tc := range []struct {
		name     string
		agent    *assaydv1alpha1.Agent
		disabled bool
		toolsURL string
		suffix   string
		env      []corev1.EnvVar
		tokens   []callerToken
	}{
		{name: "calls two", agent: agent("billing", "audit"), toolsURL: tools, env: append([]corev1.EnvVar{toolsVar}, vars...), tokens: both},
		{name: "no tools address", agent: agent("billing", "audit"), env: vars, tokens: both},
		{name: "calls none", agent: agent(), toolsURL: tools, env: []corev1.EnvVar{toolsVar}},
		{name: "gateway disabled", agent: agent("billing"), disabled: true},
		{name: "a host no route can have", agent: agent("long-name", "audit"), suffix: long, env: vars,
			tokens: []callerToken{{"audit.ns1.agents." + long, "audit.ns1.agents." + long}}},
		{name: "no host a route can have", agent: agent("long-name"), suffix: long},
	} {
		t.Run(tc.name, func(t *testing.T) {
			gw := gwConfigForTest()
			gw.Enabled, gw.ServingURL = !tc.disabled, serving
			if tc.suffix != "" {
				gw.HostnameSuffix = tc.suffix
			}
			r := &AgentReconciler{Gateway: gw, InjectedEnv: InjectedEnvConfig{GatewayURL: tc.toolsURL}}
			cfg := r.injectedEnvFor(tc.agent)
			if got := withInjectedEnv(nil, cfg); len(got)+len(tc.env) > 0 && !reflect.DeepEqual(got, tc.env) {
				t.Errorf("the environment is %v, want %v", got, tc.env)
			}
			if got := cfg.agentTokens(); len(got)+len(tc.tokens) > 0 && !reflect.DeepEqual(got, tc.tokens) {
				t.Errorf("the tokens are %v, want %v", got, tc.tokens)
			}
			if got := cfg.toolTokens(); len(got) != 0 {
				t.Errorf("tool tokens %v without a tool binding", got)
			}
		})
	}
}
