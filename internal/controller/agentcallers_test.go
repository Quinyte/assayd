// SPDX-FileCopyrightText: 2026 Quinyte
// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"context"
	"fmt"
	"reflect"
	"strings"
	"testing"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"
	gatewayv1 "sigs.k8s.io/gateway-api/apis/v1"

	assaydv1alpha1 "github.com/Quinyte/assayd/api/v1alpha1"
)

func agentListing(namespace, name string, callers ...string) *assaydv1alpha1.Agent {
	a := &assaydv1alpha1.Agent{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: namespace, UID: "uid-1"}}
	if len(callers) > 0 {
		p := &assaydv1alpha1.ExposeProtocol{Auth: "apikey"}
		for _, c := range callers {
			p.AgentCallers = append(p.AgentCallers, assaydv1alpha1.AgentCaller{Name: c})
		}
		a.Spec.Expose = &assaydv1alpha1.ExposeSpec{A2A: p}
	}
	return a
}

// The largest policy the CRD admits, with every name at its limit, fits what
// agentgateway's own CRD admits.
func TestTheLongestCallerListFitsThePolicyCRD(t *testing.T) {
	names := make([]string, 0, 64)
	for i := range 64 {
		names = append(names, strings.Repeat("a", 50)+fmt.Sprintf("%02d", i))
	}
	agent := agentListing(strings.Repeat("n", 63), strings.Repeat("c", 52), names...)
	r := &AgentReconciler{Gateway: gwConfigForTest()}
	policy := r.agentsPolicyFor(agent, RunNamespaceName(agent.Namespace), "route-name",
		ToolCallerKeySet{Issuer: testIssuer, JWKS: testJWKS})
	validateAgainstSchema(t, loadAgentgatewayPolicyCRDSchema(t), policy)
	rules, _, _ := unstructured.NestedStringSlice(policy.Object, "spec", "traffic", "authorization", "policy", "matchExpressions")
	if len(rules) != 1 || strings.Count(rules[0], "system:serviceaccount:") != 64 {
		t.Errorf("the rule does not hold every caller: %v", rules)
	}
	// Its keys are read back whole: a restart republishes with them.
	if got := callerKeysIn(policy); got != (ToolCallerKeySet{Issuer: testIssuer, JWKS: testJWKS}) {
		t.Errorf("the policy's keys read back as %+v", got)
	}
}

func TestWhichPoliciesConflictWithTheAgentsRoute(t *testing.T) {
	gwConfig := gwConfigForTest()
	section := gatewayv1.SectionName(GatewayListenerName)
	gw := &gatewayv1.Gateway{ObjectMeta: metav1.ObjectMeta{Name: gwConfig.Name, Namespace: gwConfig.Namespace, Labels: map[string]string{"gw": "1"}}}
	gw.Spec.Listeners = []gatewayv1.Listener{{Name: section, Port: 80, Protocol: "HTTP"}, {Name: ToolsListenerName, Port: 8081, Protocol: "HTTP"}}
	route := &gatewayv1.HTTPRoute{ObjectMeta: metav1.ObjectMeta{Name: "a-agents", Namespace: "run", Labels: map[string]string{LabelAgent: "a"}}}
	own := NewAgentgatewayPolicy()
	own.SetNamespace("run")
	own.SetName("a-agents")

	policy := func(ns string, spec map[string]any) unstructured.Unstructured {
		p := NewAgentgatewayPolicy()
		p.SetNamespace(ns)
		p.SetName("p")
		p.Object["spec"] = spec
		return *p
	}
	onGateway := []any{map[string]any{"group": gatewayv1.GroupName, "kind": "Gateway", "name": gwConfig.Name}}
	onListener := func(name string) []any {
		return []any{map[string]any{"group": gatewayv1.GroupName, "kind": "Gateway", "name": gwConfig.Name, "sectionName": name}}
	}
	onRoute := []any{map[string]any{"group": gatewayv1.GroupName, "kind": "HTTPRoute", "name": route.Name}}
	override := map[string]any{"inheritance": "Override"}
	authz := map[string]any{"authorization": map[string]any{}}
	with := func(field string, more ...string) map[string]any {
		m := map[string]any{field: map[string]any{}}
		for _, phase := range more {
			m["phase"] = phase
		}
		return m
	}

	const nothing, overrides, checks = "", "overrides", "checks"
	for name, tc := range map[string]struct {
		p    unstructured.Unstructured
		want string
	}{
		"an Override authorization on the Gateway": {policy(gw.Namespace, map[string]any{"targetRefs": onGateway, "strategy": override, "traffic": authz}), overrides},
		"on the serving listener":                  {policy(gw.Namespace, map[string]any{"targetRefs": onListener(GatewayListenerName), "strategy": override, "traffic": authz}), overrides},
		"on the tools listener":                    {policy(gw.Namespace, map[string]any{"targetRefs": onListener(ToolsListenerName), "strategy": override, "traffic": authz}), nothing},
		"on the route":                             {policy("run", map[string]any{"targetRefs": onRoute, "strategy": override, "traffic": authz}), overrides},
		"on the route by its labels": {policy("run", map[string]any{"targetSelectors": []any{map[string]any{"group": gatewayv1.GroupName, "kind": "HTTPRoute",
			"matchLabels": map[string]any{LabelAgent: "a"}}}, "strategy": override, "traffic": authz}), overrides},
		"on a route of that name elsewhere":       {policy("other", map[string]any{"targetRefs": onRoute, "strategy": override, "traffic": authz}), nothing},
		"on a Gateway of that name elsewhere":     {policy("run", map[string]any{"targetRefs": onGateway, "strategy": override, "traffic": authz}), nothing},
		"before routing, which cannot override":   {policy(gw.Namespace, map[string]any{"targetRefs": onGateway, "strategy": override, "traffic": with("authorization", "PreRouting")}), nothing},
		"an authorization without Override":       {policy("run", map[string]any{"targetRefs": onRoute, "traffic": authz}), nothing},
		"an API-key check on the Gateway":         {policy(gw.Namespace, map[string]any{"targetRefs": onGateway, "traffic": with("apiKeyAuthentication")}), checks},
		"a password check on the route":           {policy("run", map[string]any{"targetRefs": onRoute, "traffic": with("basicAuthentication")}), checks},
		"an external check on the Gateway":        {policy(gw.Namespace, map[string]any{"targetRefs": onGateway, "traffic": with("extAuth")}), checks},
		"a token check on the Gateway":            {policy(gw.Namespace, map[string]any{"targetRefs": onGateway, "traffic": with("jwtAuthentication")}), nothing},
		"a token check there before routing":      {policy(gw.Namespace, map[string]any{"targetRefs": onGateway, "traffic": with("jwtAuthentication", "PreRouting")}), checks},
		"a token check there with Override":       {policy(gw.Namespace, map[string]any{"targetRefs": onGateway, "strategy": override, "traffic": with("jwtAuthentication")}), checks},
		"another token check on the route":        {policy("run", map[string]any{"targetRefs": onRoute, "traffic": with("jwtAuthentication")}), checks},
		"a rate limit with Override on the route": {policy("run", map[string]any{"targetRefs": onRoute, "strategy": override, "traffic": with("rateLimit")}), nothing},
	} {
		gotOver, gotChecks := agentCallersConflicts(gw, []unstructured.Unstructured{*own, tc.p}, own, route, "a.ns.agents.test.local")
		var wantOver, wantChecks []string
		switch tc.want {
		case overrides:
			wantOver = []string{tc.p.GetNamespace() + "/p"}
		case checks:
			wantChecks = []string{tc.p.GetNamespace() + "/p"}
		}
		if !reflect.DeepEqual(gotOver, wantOver) || !reflect.DeepEqual(gotChecks, wantChecks) {
			t.Errorf("%s: overriding %v, checks %v; want %v and %v", name, gotOver, gotChecks, wantOver, wantChecks)
		}
	}
	// Its own policy is no conflict, whatever it holds.
	own.Object["spec"] = map[string]any{"targetRefs": onRoute, "strategy": override, "traffic": authz}
	if over, checks := agentCallersConflicts(gw, []unstructured.Unstructured{*own}, own, route, "h"); over != nil || checks != nil {
		t.Errorf("the operator's own policy conflicts with itself: %v, %v", over, checks)
	}
}

func TestWhichAgentsAGatewayOrPolicyChangeReaches(t *testing.T) {
	recorded := agentListing("ns1", "recorded")
	recorded.Status.AgentCallers = &assaydv1alpha1.AgentCallersStatus{RouteName: "r"}
	exposed := agentListing("ns1", "exposed", "x")
	exposed.Spec.Expose.A2A.AgentCallers = nil
	r := &AgentReconciler{Gateway: gwConfigForTest(), Client: fake.NewClientBuilder().WithScheme(testScheme()).WithObjects(
		agentListing("ns1", "plain"), exposed, agentListing("ns1", "lists", "x"), recorded, agentListing("ns2", "elsewhere", "x"),
	).WithStatusSubresource().Build()}
	names := func(got []client.ObjectKey) string {
		var out []string
		for _, k := range got {
			out = append(out, k.Name)
		}
		return strings.Join(out, ",")
	}
	keys := func(o client.Object, m func(context.Context, client.Object) []reconcile.Request) string {
		var out []client.ObjectKey
		for _, q := range m(context.Background(), o) {
			out = append(out, q.NamespacedName)
		}
		return names(out)
	}

	policy := NewAgentgatewayPolicy()
	policy.SetNamespace(r.Gateway.Namespace)
	policy.SetName("p")
	for _, field := range []string{"authorization", "jwtAuthentication", "apiKeyAuthentication", "basicAuthentication", "extAuth"} {
		policy.Object["spec"] = map[string]any{"traffic": map[string]any{field: map[string]any{}}}
		if got := keys(policy, r.foreignPolicyToAgents); got != "lists,recorded,elsewhere" {
			t.Errorf("a Gateway policy with %s reaches %q", field, got)
		}
	}
	policy.SetNamespace(RunNamespaceName("ns1"))
	if got := keys(policy, r.runNamespacePolicyToAgents); got != "lists,recorded" {
		t.Errorf("a policy in ns1's run namespace reaches %q", got)
	}
	policy.SetNamespace("ns1")
	if got := keys(policy, r.runNamespacePolicyToAgents); got != "" {
		t.Errorf("a policy outside every run namespace reaches %q", got)
	}
}

// What is remembered of an Agent goes with it, or it would pile up for as long as
// the operator runs.
func TestAnAgentThatIsGoneIsForgotten(t *testing.T) {
	r := &AgentReconciler{}
	r.noLeftAgentsRoute.Store(types.UID("uid-1"), true)
	r.forgetDrainEvents("uid-1")
	if _, kept := r.noLeftAgentsRoute.Load(types.UID("uid-1")); kept {
		t.Error("the operator still remembers an Agent that is gone")
	}
}
