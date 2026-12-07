// SPDX-FileCopyrightText: 2026 Quinyte
// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"testing"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	gatewayv1 "sigs.k8s.io/gateway-api/apis/v1"
)

func makeTestGateway(name, namespace string, listeners []gatewayv1.Listener) *gatewayv1.Gateway {
	return &gatewayv1.Gateway{
		ObjectMeta: metav1.ObjectMeta{
			Name:      name,
			Namespace: namespace,
			Labels:    map[string]string{"role": "serving"},
		},
		Spec: gatewayv1.GatewaySpec{
			Listeners: listeners,
		},
	}
}

func makeTestPolicy(name, namespace string, spec map[string]any) unstructured.Unstructured {
	return unstructured.Unstructured{
		Object: map[string]any{
			"apiVersion": "agentgateway.dev/v1alpha1",
			"kind":       "AgentgatewayPolicy",
			"metadata": map[string]any{
				"name":      name,
				"namespace": namespace,
			},
			"spec": spec,
		},
	}
}

func gwPolicyTarget(gwName string) map[string]any {
	return map[string]any{
		"targetRefs": []any{
			map[string]any{
				"group": gatewayv1.GroupName,
				"kind":  "Gateway",
				"name":  gwName,
			},
		},
	}
}

func routePolicyTarget(routeName string) map[string]any {
	return map[string]any{
		"targetRefs": []any{
			map[string]any{
				"group": gatewayv1.GroupName,
				"kind":  "HTTPRoute",
				"name":  routeName,
			},
		},
	}
}

// Test: nil Gateway returns Unverifiable
func TestCheckToolConflicts_NilGatewayUnverifiable(t *testing.T) {
	gwConfig := GatewayConfig{Name: "test-gw", Namespace: "gw-ns"}
	result := CheckToolConflicts(nil, gwConfig, nil, true, "", "", "", nil)

	if !result.Unverifiable {
		t.Fatal("nil Gateway should return Unverifiable")
	}
	if !result.HasConflict() {
		t.Fatal("Unverifiable should report as HasConflict")
	}
}

// Test: list failure (policiesListed=false) returns Unverifiable
// Mutation: treat failure as empty → FAIL
func TestCheckToolConflicts_ListFailureUnverifiable(t *testing.T) {
	gw := makeTestGateway("test-gw", "gw-ns", []gatewayv1.Listener{
		{Name: "tools", Port: 8080},
	})
	gwConfig := GatewayConfig{Name: "test-gw", Namespace: "gw-ns"}

	// policiesListed=false indicates list failure
	result := CheckToolConflicts(gw, gwConfig, nil, false, "", "", "", nil)

	if !result.Unverifiable {
		t.Fatal("list failure (policiesListed=false) should return Unverifiable")
	}
}

// Test: empty list (policiesListed=true with nil slice) returns clean
func TestCheckToolConflicts_EmptyListClean(t *testing.T) {
	gw := makeTestGateway("test-gw", "gw-ns", []gatewayv1.Listener{
		{Name: "tools", Port: 8080},
	})
	gwConfig := GatewayConfig{Name: "test-gw", Namespace: "gw-ns"}

	// policiesListed=true with empty slice is a successful empty list
	result := CheckToolConflicts(gw, gwConfig, []unstructured.Unstructured{}, true, "", "", "", nil)

	if result.Unverifiable {
		t.Fatal("empty list (policiesListed=true) should NOT be Unverifiable")
	}
	if result.HasConflict() {
		t.Fatal("empty list should have no conflicts")
	}
}

// Test matrix row: "Include unconditional local limits"
// Killing mutation: Check conditional only
func TestCheckToolConflicts_UnconditionalLocalLimit(t *testing.T) {
	gw := makeTestGateway("test-gw", "gw-ns", []gatewayv1.Listener{
		{Name: "tools", Port: 8080},
	})
	gwConfig := GatewayConfig{Name: "test-gw", Namespace: "gw-ns"}

	// Policy with unconditional local rate limit targeting the Gateway
	spec := gwPolicyTarget("test-gw")
	spec["traffic"] = map[string]any{
		"rateLimit": map[string]any{
			"local": map[string]any{
				"requests": int64(10),
				"unit":     "Minutes",
			},
		},
	}
	policy := makeTestPolicy("foreign-limiter", "gw-ns", spec)

	result := CheckToolConflicts(gw, gwConfig, []unstructured.Unstructured{policy}, true, "managed-policy", "agent-uid", "managed-route", nil)

	if !result.HasOverride() {
		t.Fatal("unconditional local rate limit should be detected as overriding")
	}
}

// Test matrix row: "Include conditional local limits"
// Killing mutation: Check unconditional only
func TestCheckToolConflicts_ConditionalLocalLimit(t *testing.T) {
	gw := makeTestGateway("test-gw", "gw-ns", []gatewayv1.Listener{
		{Name: "tools", Port: 8080},
	})
	gwConfig := GatewayConfig{Name: "test-gw", Namespace: "gw-ns"}

	// Policy with conditional local rate limit
	spec := gwPolicyTarget("test-gw")
	spec["traffic"] = map[string]any{
		"rateLimit": map[string]any{
			"conditional": []any{
				map[string]any{
					"condition": `mcp.methodName == "tools/call"`,
					"policy": map[string]any{
						"local": map[string]any{
							"requests": int64(5),
							"unit":     "Minutes",
						},
					},
				},
			},
		},
	}
	policy := makeTestPolicy("foreign-limiter", "gw-ns", spec)

	result := CheckToolConflicts(gw, gwConfig, []unstructured.Unstructured{policy}, true, "managed-policy", "agent-uid", "managed-route", nil)

	if !result.HasOverride() {
		t.Fatal("conditional local rate limit should be detected as overriding")
	}
}

// Test matrix row: "Check unset phase"
// Killing mutation: Require explicit phase
func TestCheckToolConflicts_UnsetPhase(t *testing.T) {
	gw := makeTestGateway("test-gw", "gw-ns", []gatewayv1.Listener{
		{Name: "tools", Port: 8080},
	})
	gwConfig := GatewayConfig{Name: "test-gw", Namespace: "gw-ns"}

	// Policy with no phase set (defaults to unset)
	spec := gwPolicyTarget("test-gw")
	spec["traffic"] = map[string]any{
		"rateLimit": map[string]any{
			"local": map[string]any{"requests": int64(10)},
		},
		// No "phase" field
	}
	policy := makeTestPolicy("foreign-limiter", "gw-ns", spec)

	result := CheckToolConflicts(gw, gwConfig, []unstructured.Unstructured{policy}, true, "managed-policy", "agent-uid", "managed-route", nil)

	if !result.HasOverride() {
		t.Fatal("policy with unset phase should be detected as overriding")
	}
}

// Test matrix row: "Check PostRouting phase"
// Killing mutation: Skip PostRouting
func TestCheckToolConflicts_PostRoutingPhase(t *testing.T) {
	gw := makeTestGateway("test-gw", "gw-ns", []gatewayv1.Listener{
		{Name: "tools", Port: 8080},
	})
	gwConfig := GatewayConfig{Name: "test-gw", Namespace: "gw-ns"}

	// Policy with PostRouting phase
	spec := gwPolicyTarget("test-gw")
	spec["traffic"] = map[string]any{
		"phase": "PostRouting",
		"rateLimit": map[string]any{
			"local": map[string]any{"requests": int64(10)},
		},
	}
	policy := makeTestPolicy("foreign-limiter", "gw-ns", spec)

	result := CheckToolConflicts(gw, gwConfig, []unstructured.Unstructured{policy}, true, "managed-policy", "agent-uid", "managed-route", nil)

	if !result.HasOverride() {
		t.Fatal("policy with PostRouting phase should be detected as overriding")
	}
}

// Test: PreRouting phase does NOT override
func TestCheckToolConflicts_PreRoutingPhaseDoesNotOverride(t *testing.T) {
	gw := makeTestGateway("test-gw", "gw-ns", []gatewayv1.Listener{
		{Name: "tools", Port: 8080},
	})
	gwConfig := GatewayConfig{Name: "test-gw", Namespace: "gw-ns"}

	// Policy with PreRouting phase
	spec := gwPolicyTarget("test-gw")
	spec["traffic"] = map[string]any{
		"phase": "PreRouting",
		"rateLimit": map[string]any{
			"local": map[string]any{"requests": int64(10)},
		},
	}
	policy := makeTestPolicy("foreign-limiter", "gw-ns", spec)

	result := CheckToolConflicts(gw, gwConfig, []unstructured.Unstructured{policy}, true, "managed-policy", "agent-uid", "managed-route", nil)

	if result.HasOverride() {
		t.Fatal("policy with PreRouting phase should NOT be detected as overriding")
	}
}

// Test: skip managed policy by name AND UID
func TestCheckToolConflicts_SkipsManagedPolicy(t *testing.T) {
	gw := makeTestGateway("test-gw", "gw-ns", []gatewayv1.Listener{
		{Name: "tools", Port: 8080},
	})
	gwConfig := GatewayConfig{Name: "test-gw", Namespace: "gw-ns"}

	// Our own managed policy with rate limit
	spec := routePolicyTarget("managed-route")
	spec["traffic"] = map[string]any{
		"rateLimit": map[string]any{
			"conditional": []any{
				map[string]any{
					"condition": `mcp.methodName == "tools/call"`,
					"policy": map[string]any{
						"local": map[string]any{"requests": int64(100)},
					},
				},
			},
		},
	}
	policy := unstructured.Unstructured{
		Object: map[string]any{
			"apiVersion": "agentgateway.dev/v1alpha1",
			"kind":       "AgentgatewayPolicy",
			"metadata": map[string]any{
				"name":      "managed-policy",
				"namespace": "gw-ns",
				"labels": map[string]any{
					LabelAgentUID: "agent-uid",
				},
			},
			"spec": spec,
		},
	}

	result := CheckToolConflicts(gw, gwConfig, []unstructured.Unstructured{policy}, true, "managed-policy", "agent-uid", "managed-route", nil)

	if result.HasOverride() {
		t.Fatal("managed policy should be skipped")
	}
}

// Test: same-name/different-UID policy is NOT skipped
func TestCheckToolConflicts_SameNameDifferentUIDNotSkipped(t *testing.T) {
	gw := makeTestGateway("test-gw", "gw-ns", []gatewayv1.Listener{
		{Name: "tools", Port: 8080},
	})
	gwConfig := GatewayConfig{Name: "test-gw", Namespace: "gw-ns"}

	// Policy with same name but different UID
	spec := routePolicyTarget("managed-route")
	spec["traffic"] = map[string]any{
		"rateLimit": map[string]any{
			"local": map[string]any{"requests": int64(5)},
		},
	}
	policy := unstructured.Unstructured{
		Object: map[string]any{
			"apiVersion": "agentgateway.dev/v1alpha1",
			"kind":       "AgentgatewayPolicy",
			"metadata": map[string]any{
				"name":      "managed-policy",
				"namespace": "gw-ns",
				"labels": map[string]any{
					LabelAgentUID: "DIFFERENT-UID", // Different UID
				},
			},
			"spec": spec,
		},
	}

	result := CheckToolConflicts(gw, gwConfig, []unstructured.Unstructured{policy}, true, "managed-policy", "agent-uid", "managed-route", nil)

	if !result.HasOverride() {
		t.Fatal("same-name/different-UID policy should NOT be skipped")
	}
}

// Test: foreign policy targeting the managed route
func TestCheckToolConflicts_ForeignPolicyTargetingRoute(t *testing.T) {
	gw := makeTestGateway("test-gw", "gw-ns", []gatewayv1.Listener{
		{Name: "tools", Port: 8080},
	})
	gwConfig := GatewayConfig{Name: "test-gw", Namespace: "gw-ns"}

	// Foreign policy targeting our managed route
	spec := routePolicyTarget("managed-route")
	spec["traffic"] = map[string]any{
		"rateLimit": map[string]any{
			"local": map[string]any{"requests": int64(5)},
		},
	}
	policy := makeTestPolicy("foreign-route-limiter", "gw-ns", spec)

	result := CheckToolConflicts(gw, gwConfig, []unstructured.Unstructured{policy}, true, "managed-policy", "agent-uid", "managed-route", nil)

	if !result.HasOverride() {
		t.Fatal("foreign policy targeting managed route should be detected as overriding")
	}
}

// Test: targetSelectors conflict only when labels match managed route
func TestCheckToolConflicts_TargetSelectorMatchesLabels(t *testing.T) {
	gw := makeTestGateway("test-gw", "gw-ns", []gatewayv1.Listener{
		{Name: "tools", Port: 8080},
	})
	gwConfig := GatewayConfig{Name: "test-gw", Namespace: "gw-ns"}

	// Policy with targetSelector that matches our route's labels
	spec := map[string]any{
		"targetSelectors": []any{
			map[string]any{
				"group":       gatewayv1.GroupName,
				"kind":        "HTTPRoute",
				"matchLabels": map[string]any{"app": "myagent"},
			},
		},
		"traffic": map[string]any{
			"rateLimit": map[string]any{
				"local": map[string]any{"requests": int64(5)},
			},
		},
	}
	policy := makeTestPolicy("selector-limiter", "gw-ns", spec)

	// Our managed route has label app: myagent
	routeLabels := map[string]string{"app": "myagent"}

	result := CheckToolConflicts(gw, gwConfig, []unstructured.Unstructured{policy}, true, "managed-policy", "agent-uid", "managed-route", routeLabels)

	if !result.HasOverride() {
		t.Fatal("targetSelector matching route labels should be detected as overriding")
	}
}

// Test: targetSelectors does NOT conflict when labels don't match
func TestCheckToolConflicts_TargetSelectorNoMatchLabels(t *testing.T) {
	gw := makeTestGateway("test-gw", "gw-ns", []gatewayv1.Listener{
		{Name: "tools", Port: 8080},
	})
	gwConfig := GatewayConfig{Name: "test-gw", Namespace: "gw-ns"}

	// Policy with targetSelector that does NOT match our route's labels
	spec := map[string]any{
		"targetSelectors": []any{
			map[string]any{
				"group":       gatewayv1.GroupName,
				"kind":        "HTTPRoute",
				"matchLabels": map[string]any{"app": "other-app"},
			},
		},
		"traffic": map[string]any{
			"rateLimit": map[string]any{
				"local": map[string]any{"requests": int64(5)},
			},
		},
	}
	policy := makeTestPolicy("selector-limiter", "gw-ns", spec)

	// Our managed route has label app: myagent (not "other-app")
	routeLabels := map[string]string{"app": "myagent"}

	result := CheckToolConflicts(gw, gwConfig, []unstructured.Unstructured{policy}, true, "managed-policy", "agent-uid", "managed-route", routeLabels)

	if result.HasOverride() {
		t.Fatal("targetSelector NOT matching route labels should NOT be detected as overriding")
	}
}

// Test: empty matchLabels selects everything
func TestCheckToolConflicts_EmptyMatchLabelsSelectsAll(t *testing.T) {
	gw := makeTestGateway("test-gw", "gw-ns", []gatewayv1.Listener{
		{Name: "tools", Port: 8080},
	})
	gwConfig := GatewayConfig{Name: "test-gw", Namespace: "gw-ns"}

	// Policy with empty matchLabels (matches everything)
	spec := map[string]any{
		"targetSelectors": []any{
			map[string]any{
				"group":       gatewayv1.GroupName,
				"kind":        "HTTPRoute",
				"matchLabels": map[string]any{}, // Empty matches all
			},
		},
		"traffic": map[string]any{
			"rateLimit": map[string]any{
				"local": map[string]any{"requests": int64(5)},
			},
		},
	}
	policy := makeTestPolicy("selector-limiter", "gw-ns", spec)

	routeLabels := map[string]string{"app": "myagent"}

	result := CheckToolConflicts(gw, gwConfig, []unstructured.Unstructured{policy}, true, "managed-policy", "agent-uid", "managed-route", routeLabels)

	if !result.HasOverride() {
		t.Fatal("empty matchLabels should select all routes")
	}
}

// Test: selector with empty-valued key does NOT match route lacking that key
// Mutation: drop presence check → FAIL
func TestCheckToolConflicts_SelectorEmptyValueRequiresKeyPresence(t *testing.T) {
	gw := makeTestGateway("test-gw", "gw-ns", []gatewayv1.Listener{
		{Name: "tools", Port: 8080},
	})
	gwConfig := GatewayConfig{Name: "test-gw", Namespace: "gw-ns"}

	// Selector wants key "env" with empty value
	spec := map[string]any{
		"targetSelectors": []any{
			map[string]any{
				"group":       gatewayv1.GroupName,
				"kind":        "HTTPRoute",
				"matchLabels": map[string]any{"env": ""}, // Empty value
			},
		},
		"traffic": map[string]any{
			"rateLimit": map[string]any{
				"local": map[string]any{"requests": int64(5)},
			},
		},
	}
	policy := makeTestPolicy("selector-limiter", "gw-ns", spec)

	// Route does NOT have key "env" at all
	routeWithoutKey := map[string]string{"app": "myagent"}
	result := CheckToolConflicts(gw, gwConfig, []unstructured.Unstructured{policy}, true, "managed-policy", "agent-uid", "managed-route", routeWithoutKey)

	if result.HasOverride() {
		t.Fatal("selector with empty value should NOT match route lacking that key")
	}

	// Route HAS key "env" set to ""
	routeWithEmptyKey := map[string]string{"app": "myagent", "env": ""}
	result = CheckToolConflicts(gw, gwConfig, []unstructured.Unstructured{policy}, true, "managed-policy", "agent-uid", "managed-route", routeWithEmptyKey)

	if !result.HasOverride() {
		t.Fatal("selector with empty value SHOULD match route with that key set to empty")
	}
}

// Test: Gateway-level MCP Allow is detected as narrowing
func TestCheckToolConflicts_GatewayMCPAuthorizationNarrowing(t *testing.T) {
	gw := makeTestGateway("test-gw", "gw-ns", []gatewayv1.Listener{
		{Name: "tools", Port: 8080},
	})
	gwConfig := GatewayConfig{Name: "test-gw", Namespace: "gw-ns"}

	// Gateway-level MCP authorization policy
	spec := gwPolicyTarget("test-gw")
	spec["backend"] = map[string]any{
		"mcp": map[string]any{
			"authorization": map[string]any{
				"action": "Allow",
				"policy": map[string]any{
					"matchExpressions": []any{`mcp.tool.name == "some_tool"`},
				},
			},
		},
	}
	policy := makeTestPolicy("gw-mcp-allow", "gw-ns", spec)

	result := CheckToolConflicts(gw, gwConfig, []unstructured.Unstructured{policy}, true, "managed-policy", "agent-uid", "managed-route", nil)

	if !result.HasNarrowing() {
		t.Fatal("Gateway-level MCP authorization should be detected as narrowing")
	}
}

// Test: ListenerSets admitted
func TestCheckToolConflicts_ListenerSetsAdmitted(t *testing.T) {
	from := gatewayv1.NamespacesFromAll
	gw := &gatewayv1.Gateway{
		ObjectMeta: metav1.ObjectMeta{Name: "test-gw", Namespace: "gw-ns"},
		Spec: gatewayv1.GatewaySpec{
			Listeners: []gatewayv1.Listener{{Name: "tools", Port: 8080}},
			AllowedListeners: &gatewayv1.AllowedListeners{
				Namespaces: &gatewayv1.ListenerNamespaces{From: &from},
			},
		},
	}
	gwConfig := GatewayConfig{Name: "test-gw", Namespace: "gw-ns"}

	result := CheckToolConflicts(gw, gwConfig, nil, true, "", "", "", nil)

	if result.ListenerSetsAdmitted == "" {
		t.Fatal("ListenerSets should be reported as admitted when from: All")
	}
	if result.ListenerSetsAdmitted != "All" {
		t.Errorf("ListenerSetsAdmitted = %q, want %q", result.ListenerSetsAdmitted, "All")
	}
}

// Test: no ListenerSets when from: None
func TestCheckToolConflicts_NoListenerSetsWhenFromNone(t *testing.T) {
	from := gatewayv1.NamespacesFromNone
	gw := &gatewayv1.Gateway{
		ObjectMeta: metav1.ObjectMeta{Name: "test-gw", Namespace: "gw-ns"},
		Spec: gatewayv1.GatewaySpec{
			Listeners: []gatewayv1.Listener{{Name: "tools", Port: 8080}},
			AllowedListeners: &gatewayv1.AllowedListeners{
				Namespaces: &gatewayv1.ListenerNamespaces{From: &from},
			},
		},
	}
	gwConfig := GatewayConfig{Name: "test-gw", Namespace: "gw-ns"}

	result := CheckToolConflicts(gw, gwConfig, nil, true, "", "", "", nil)

	if result.ListenerSetsAdmitted != "" {
		t.Fatalf("ListenerSets should NOT be reported when from: None, got %q", result.ListenerSetsAdmitted)
	}
}

// Test: HasConflict reports correctly
func TestToolConflictResult_HasConflict(t *testing.T) {
	cases := []struct {
		name   string
		result ToolConflictResult
		want   bool
	}{
		{"no conflicts", ToolConflictResult{}, false},
		{"override", ToolConflictResult{OverridingPolicies: []string{"p1"}}, true},
		{"narrowing", ToolConflictResult{NarrowingPolicies: []string{"p1"}}, true},
		{"listenersets", ToolConflictResult{ListenerSetsAdmitted: "All"}, true},
		{"unverifiable", ToolConflictResult{Unverifiable: true}, true},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := tc.result.HasConflict(); got != tc.want {
				t.Errorf("HasConflict() = %v, want %v", got, tc.want)
			}
		})
	}
}

// Test: hasLocalRateLimit helper
func TestHasLocalRateLimit(t *testing.T) {
	cases := []struct {
		name string
		spec map[string]any
		want bool
	}{
		{
			name: "unconditional local",
			spec: map[string]any{
				"traffic": map[string]any{
					"rateLimit": map[string]any{
						"local": map[string]any{"requests": int64(10)},
					},
				},
			},
			want: true,
		},
		{
			name: "conditional local",
			spec: map[string]any{
				"traffic": map[string]any{
					"rateLimit": map[string]any{
						"conditional": []any{
							map[string]any{
								"policy": map[string]any{
									"local": map[string]any{"requests": int64(5)},
								},
							},
						},
					},
				},
			},
			want: true,
		},
		{
			name: "no rate limit",
			spec: map[string]any{
				"traffic": map[string]any{},
			},
			want: false,
		},
		{
			name: "global rate limit (not local)",
			spec: map[string]any{
				"traffic": map[string]any{
					"rateLimit": map[string]any{
						"global": map[string]any{"name": "my-limiter"},
					},
				},
			},
			want: false,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			p := makeTestPolicy("test", "ns", tc.spec)
			if got := hasLocalRateLimit(&p); got != tc.want {
				t.Errorf("hasLocalRateLimit() = %v, want %v", got, tc.want)
			}
		})
	}
}

// Test: phaseAllowsOverride helper
func TestPhaseAllowsOverride(t *testing.T) {
	cases := []struct {
		name  string
		phase string
		want  bool
	}{
		{"unset", "", true},
		{"PostRouting", "PostRouting", true},
		{"PreRouting", "PreRouting", false},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			spec := map[string]any{}
			if tc.phase != "" {
				spec["traffic"] = map[string]any{"phase": tc.phase}
			}
			p := makeTestPolicy("test", "ns", spec)
			if got := phaseAllowsOverride(&p); got != tc.want {
				t.Errorf("phaseAllowsOverride() = %v, want %v", got, tc.want)
			}
		})
	}
}

// Test: hasMCPAuthorization helper
func TestHasMCPAuthorization(t *testing.T) {
	cases := []struct {
		name string
		spec map[string]any
		want bool
	}{
		{
			name: "has mcp authorization",
			spec: map[string]any{
				"backend": map[string]any{
					"mcp": map[string]any{
						"authorization": map[string]any{"action": "Allow"},
					},
				},
			},
			want: true,
		},
		{
			name: "no mcp authorization",
			spec: map[string]any{
				"backend": map[string]any{
					"mcp": map[string]any{},
				},
			},
			want: false,
		},
		{
			name: "no backend",
			spec: map[string]any{},
			want: false,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			p := makeTestPolicy("test", "ns", tc.spec)
			if got := hasMCPAuthorization(&p); got != tc.want {
				t.Errorf("hasMCPAuthorization() = %v, want %v", got, tc.want)
			}
		})
	}
}

// Test: targetsHTTPRouteByNameOrLabels helper
func TestTargetsHTTPRouteByNameOrLabels(t *testing.T) {
	cases := []struct {
		name        string
		spec        map[string]any
		routeName   string
		routeLabels map[string]string
		want        bool
	}{
		{
			name: "targets by name",
			spec: map[string]any{
				"targetRefs": []any{
					map[string]any{"group": gatewayv1.GroupName, "kind": "HTTPRoute", "name": "my-route"},
				},
			},
			routeName:   "my-route",
			routeLabels: nil,
			want:        true,
		},
		{
			name: "targets different route",
			spec: map[string]any{
				"targetRefs": []any{
					map[string]any{"group": gatewayv1.GroupName, "kind": "HTTPRoute", "name": "other-route"},
				},
			},
			routeName:   "my-route",
			routeLabels: nil,
			want:        false,
		},
		{
			name: "selector matches labels",
			spec: map[string]any{
				"targetSelectors": []any{
					map[string]any{
						"group":       gatewayv1.GroupName,
						"kind":        "HTTPRoute",
						"matchLabels": map[string]any{"app": "myapp"},
					},
				},
			},
			routeName:   "my-route",
			routeLabels: map[string]string{"app": "myapp"},
			want:        true,
		},
		{
			name: "selector does not match labels",
			spec: map[string]any{
				"targetSelectors": []any{
					map[string]any{
						"group":       gatewayv1.GroupName,
						"kind":        "HTTPRoute",
						"matchLabels": map[string]any{"app": "other"},
					},
				},
			},
			routeName:   "my-route",
			routeLabels: map[string]string{"app": "myapp"},
			want:        false,
		},
		{
			name: "selector with no matchLabels matches all",
			spec: map[string]any{
				"targetSelectors": []any{
					map[string]any{
						"group": gatewayv1.GroupName,
						"kind":  "HTTPRoute",
						// No matchLabels field
					},
				},
			},
			routeName:   "my-route",
			routeLabels: map[string]string{"app": "myapp"},
			want:        true,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			p := makeTestPolicy("test", "ns", tc.spec)
			if got := targetsHTTPRouteByNameOrLabels(&p, tc.routeName, tc.routeLabels); got != tc.want {
				t.Errorf("targetsHTTPRouteByNameOrLabels() = %v, want %v", got, tc.want)
			}
		})
	}
}

// Test: labelsMatchRoute requires key presence
// Mutation: drop presence check → FAIL
func TestLabelsMatchRoute_KeyPresenceRequired(t *testing.T) {
	// Selector wants key "env" with value ""
	want := map[string]any{"env": ""}

	// Route lacks the key entirely
	haveWithoutKey := map[string]string{"app": "myapp"}
	if labelsMatchRoute(want, haveWithoutKey) {
		t.Fatal("selector {env: ''} should NOT match route lacking key 'env'")
	}

	// Route has the key set to ""
	haveWithEmptyKey := map[string]string{"env": ""}
	if !labelsMatchRoute(want, haveWithEmptyKey) {
		t.Fatal("selector {env: ''} SHOULD match route with {env: ''}")
	}

	// Route has the key set to non-empty
	haveWithNonEmptyKey := map[string]string{"env": "prod"}
	if labelsMatchRoute(want, haveWithNonEmptyKey) {
		t.Fatal("selector {env: ''} should NOT match route with {env: 'prod'}")
	}
}

// A Gateway-kind selector requiring key: "" must not select a Gateway that
// lacks the key: targetsGateway's shared labelsMatch reads an absent label as
// "", so the tool path filters selectors by key presence first.
func TestCheckToolConflicts_GatewaySelectorEmptyValueRequiresKeyPresence(t *testing.T) {
	gwConfig := GatewayConfig{Name: "test-gw", Namespace: "gw-ns"}
	spec := map[string]any{
		"targetSelectors": []any{
			map[string]any{
				"group":       gatewayv1.GroupName,
				"kind":        "Gateway",
				"matchLabels": map[string]any{"env": ""},
			},
		},
		"traffic": map[string]any{
			"rateLimit": map[string]any{
				"local": []any{map[string]any{"requests": int64(5), "unit": "Minutes"}},
			},
		},
	}
	policy := makeTestPolicy("gw-selector-limiter", "gw-ns", spec)

	gw := makeTestGateway("test-gw", "gw-ns", []gatewayv1.Listener{{Name: "tools", Port: 8080}})
	gw.Labels = map[string]string{"app": "gateway"}
	if got := CheckToolConflicts(gw, gwConfig, []unstructured.Unstructured{policy}, true,
		"managed-policy", "agent-uid", "managed-route", map[string]string{"app": "myagent"}); got.HasOverride() {
		t.Fatal("a Gateway selector requiring env=\"\" selected a Gateway that has no env label")
	}

	gw.Labels = map[string]string{"app": "gateway", "env": ""}
	if got := CheckToolConflicts(gw, gwConfig, []unstructured.Unstructured{policy}, true,
		"managed-policy", "agent-uid", "managed-route", map[string]string{"app": "myagent"}); !got.HasOverride() {
		t.Fatal("a Gateway selector requiring env=\"\" did not select a Gateway labelled env=\"\"")
	}
}
