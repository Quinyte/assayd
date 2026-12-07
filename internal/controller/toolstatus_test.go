// SPDX-FileCopyrightText: 2026 Quinyte
// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"testing"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	gatewayv1 "sigs.k8s.io/gateway-api/apis/v1"
)

func gwConfigForTest() GatewayConfig {
	return GatewayConfig{
		Enabled:        true,
		Name:           "test-gw",
		Namespace:      "gw-ns",
		HostnameSuffix: "test.local",
	}
}

func sectionPtr(s string) *gatewayv1.SectionName {
	sn := gatewayv1.SectionName(s)
	return &sn
}

func groupPtr(g string) *gatewayv1.Group {
	gr := gatewayv1.Group(g)
	return &gr
}

func kindPtr(k string) *gatewayv1.Kind {
	kd := gatewayv1.Kind(k)
	return &kd
}

func nsPtr(n string) *gatewayv1.Namespace {
	ns := gatewayv1.Namespace(n)
	return &ns
}

// makeToolRouteWithSpec creates a test HTTPRoute with both spec and status.
func makeToolRouteWithSpec(gw GatewayConfig, generation int64, parents []gatewayv1.RouteParentStatus) *gatewayv1.HTTPRoute {
	return &gatewayv1.HTTPRoute{
		ObjectMeta: metav1.ObjectMeta{
			Name:       "test-route",
			Namespace:  gw.Namespace,
			Generation: generation,
		},
		Spec: gatewayv1.HTTPRouteSpec{
			CommonRouteSpec: gatewayv1.CommonRouteSpec{
				ParentRefs: []gatewayv1.ParentReference{{
					Group:       groupPtr(gatewayv1.GroupName),
					Kind:        kindPtr("Gateway"),
					Name:        gatewayv1.ObjectName(gw.Name),
					Namespace:   nsPtr(gw.Namespace),
					SectionName: sectionPtr(ToolsListenerName),
				}},
			},
		},
		Status: gatewayv1.HTTPRouteStatus{
			RouteStatus: gatewayv1.RouteStatus{
				Parents: parents,
			},
		},
	}
}

// Test matrix row: "Route Accepted=True reason Accepted (not Valid)"
// Killing mutation: Accept reason Valid
func TestCheckToolRouteStatus_RequiresReasonAccepted(t *testing.T) {
	gw := gwConfigForTest()

	// A route with Accepted=True reason "Valid" should NOT converge
	// Note: status does NOT have sectionName (1.8.1 strips it)
	route := makeToolRouteWithSpec(gw, 1, []gatewayv1.RouteParentStatus{{
		ParentRef: gatewayv1.ParentReference{
			Group:     groupPtr(gatewayv1.GroupName),
			Kind:      kindPtr("Gateway"),
			Name:      gatewayv1.ObjectName(gw.Name),
			Namespace: nsPtr(gw.Namespace),
			// No sectionName in status - 1.8.1 strips it
		},
		ControllerName: AgentgatewayControllerName,
		Conditions: []metav1.Condition{
			{Type: "Accepted", Status: metav1.ConditionTrue, Reason: "Valid", ObservedGeneration: 1},
			{Type: "ResolvedRefs", Status: metav1.ConditionTrue, Reason: "ResolvedRefs", ObservedGeneration: 1},
		},
	}})

	got := CheckToolRouteStatus(route, gw)
	if got == ToolRouteConverged {
		t.Fatalf("route with Accepted reason 'Valid' should NOT converge; design 30 requires reason 'Accepted'")
	}

	// A route with the correct reason "Accepted" should converge
	route.Status.Parents[0].Conditions[0].Reason = "Accepted"
	got = CheckToolRouteStatus(route, gw)
	if got != ToolRouteConverged {
		t.Fatalf("route with Accepted reason 'Accepted' should converge, got %s", got)
	}
}

// Test matrix row: "Route ResolvedRefs=True required"
// Killing mutation: Skip ResolvedRefs
func TestCheckToolRouteStatus_RequiresResolvedRefs(t *testing.T) {
	gw := gwConfigForTest()

	// Missing ResolvedRefs condition
	route := makeToolRouteWithSpec(gw, 1, []gatewayv1.RouteParentStatus{{
		ParentRef: gatewayv1.ParentReference{
			Group:     groupPtr(gatewayv1.GroupName),
			Kind:      kindPtr("Gateway"),
			Name:      gatewayv1.ObjectName(gw.Name),
			Namespace: nsPtr(gw.Namespace),
		},
		ControllerName: AgentgatewayControllerName,
		Conditions: []metav1.Condition{
			{Type: "Accepted", Status: metav1.ConditionTrue, Reason: "Accepted", ObservedGeneration: 1},
			// No ResolvedRefs
		},
	}})

	got := CheckToolRouteStatus(route, gw)
	if got == ToolRouteConverged {
		t.Fatalf("route without ResolvedRefs should NOT converge")
	}

	// ResolvedRefs=False
	route.Status.Parents[0].Conditions = append(route.Status.Parents[0].Conditions,
		metav1.Condition{Type: "ResolvedRefs", Status: metav1.ConditionFalse, Reason: "BackendNotFound", ObservedGeneration: 1})
	got = CheckToolRouteStatus(route, gw)
	if got != ToolRouteNotAccepted {
		t.Fatalf("route with ResolvedRefs=False should be ToolRouteNotAccepted, got %s", got)
	}
}

// Test: 1.8.1 strips sectionName from status - verify from SPEC
func TestCheckToolRouteStatus_VerifiesSectionNameFromSpec(t *testing.T) {
	gw := gwConfigForTest()

	// Route with wrong sectionName in SPEC
	route := &gatewayv1.HTTPRoute{
		ObjectMeta: metav1.ObjectMeta{
			Name:       "test-route",
			Namespace:  gw.Namespace,
			Generation: 1,
		},
		Spec: gatewayv1.HTTPRouteSpec{
			CommonRouteSpec: gatewayv1.CommonRouteSpec{
				ParentRefs: []gatewayv1.ParentReference{{
					Group:       groupPtr(gatewayv1.GroupName),
					Kind:        kindPtr("Gateway"),
					Name:        gatewayv1.ObjectName(gw.Name),
					Namespace:   nsPtr(gw.Namespace),
					SectionName: sectionPtr("http"), // Wrong section
				}},
			},
		},
		Status: gatewayv1.HTTPRouteStatus{
			RouteStatus: gatewayv1.RouteStatus{
				Parents: []gatewayv1.RouteParentStatus{{
					ParentRef: gatewayv1.ParentReference{
						Group:     groupPtr(gatewayv1.GroupName),
						Kind:      kindPtr("Gateway"),
						Name:      gatewayv1.ObjectName(gw.Name),
						Namespace: nsPtr(gw.Namespace),
					},
					ControllerName: AgentgatewayControllerName,
					Conditions: []metav1.Condition{
						{Type: "Accepted", Status: metav1.ConditionTrue, Reason: "Accepted", ObservedGeneration: 1},
						{Type: "ResolvedRefs", Status: metav1.ConditionTrue, Reason: "ResolvedRefs", ObservedGeneration: 1},
					},
				}},
			},
		},
	}

	got := CheckToolRouteStatus(route, gw)
	if got == ToolRouteConverged {
		t.Fatalf("route with wrong sectionName in SPEC should NOT converge")
	}
}

// Test: status without sectionName (the real 1.8.1 shape) works
func TestCheckToolRouteStatus_StatusWithoutSectionName(t *testing.T) {
	gw := gwConfigForTest()

	// Correct SPEC, status without sectionName (1.8.1 shape)
	route := makeToolRouteWithSpec(gw, 1, []gatewayv1.RouteParentStatus{{
		ParentRef: gatewayv1.ParentReference{
			Group:     groupPtr(gatewayv1.GroupName),
			Kind:      kindPtr("Gateway"),
			Name:      gatewayv1.ObjectName(gw.Name),
			Namespace: nsPtr(gw.Namespace),
			// NO sectionName - this is the 1.8.1 shape
		},
		ControllerName: AgentgatewayControllerName,
		Conditions: []metav1.Condition{
			{Type: "Accepted", Status: metav1.ConditionTrue, Reason: "Accepted", ObservedGeneration: 1},
			{Type: "ResolvedRefs", Status: metav1.ConditionTrue, Reason: "ResolvedRefs", ObservedGeneration: 1},
		},
	}})

	got := CheckToolRouteStatus(route, gw)
	if got != ToolRouteConverged {
		t.Fatalf("route with correct SPEC and status without sectionName should converge, got %s", got)
	}
}

// Test: a CURRENT Accepted=False with stale ResolvedRefs is a refusal
func TestCheckToolRouteStatus_CurrentAcceptedFalseWithStaleResolvedRefs(t *testing.T) {
	gw := gwConfigForTest()

	route := makeToolRouteWithSpec(gw, 2, []gatewayv1.RouteParentStatus{{
		ParentRef: gatewayv1.ParentReference{
			Group:     groupPtr(gatewayv1.GroupName),
			Kind:      kindPtr("Gateway"),
			Name:      gatewayv1.ObjectName(gw.Name),
			Namespace: nsPtr(gw.Namespace),
		},
		ControllerName: AgentgatewayControllerName,
		Conditions: []metav1.Condition{
			{Type: "Accepted", Status: metav1.ConditionFalse, Reason: "NoMatchingParent", ObservedGeneration: 2}, // current
			{Type: "ResolvedRefs", Status: metav1.ConditionTrue, Reason: "ResolvedRefs", ObservedGeneration: 1},  // stale
		},
	}})

	got := CheckToolRouteStatus(route, gw)
	if got != ToolRouteNotAccepted {
		t.Fatalf("CURRENT Accepted=False with stale ResolvedRefs should be ToolRouteNotAccepted, got %s", got)
	}
}

// Test matrix row: "Status matched by Gateway, controller, generation"
// Killing mutation: Match by name only
func TestCheckToolRouteStatus_RequiresMatchByGatewayControllerGeneration(t *testing.T) {
	gw := gwConfigForTest()

	// Stale generation
	route := makeToolRouteWithSpec(gw, 2, []gatewayv1.RouteParentStatus{{
		ParentRef: gatewayv1.ParentReference{
			Group:     groupPtr(gatewayv1.GroupName),
			Kind:      kindPtr("Gateway"),
			Name:      gatewayv1.ObjectName(gw.Name),
			Namespace: nsPtr(gw.Namespace),
		},
		ControllerName: AgentgatewayControllerName,
		Conditions: []metav1.Condition{
			{Type: "Accepted", Status: metav1.ConditionTrue, Reason: "Accepted", ObservedGeneration: 1}, // stale
			{Type: "ResolvedRefs", Status: metav1.ConditionTrue, Reason: "ResolvedRefs", ObservedGeneration: 1},
		},
	}})

	got := CheckToolRouteStatus(route, gw)
	if got == ToolRouteConverged {
		t.Fatalf("route with stale observedGeneration should NOT converge")
	}

	// Wrong controller
	route = makeToolRouteWithSpec(gw, 1, []gatewayv1.RouteParentStatus{{
		ParentRef: gatewayv1.ParentReference{
			Group:     groupPtr(gatewayv1.GroupName),
			Kind:      kindPtr("Gateway"),
			Name:      gatewayv1.ObjectName(gw.Name),
			Namespace: nsPtr(gw.Namespace),
		},
		ControllerName: "other-controller",
		Conditions: []metav1.Condition{
			{Type: "Accepted", Status: metav1.ConditionTrue, Reason: "Accepted", ObservedGeneration: 1},
			{Type: "ResolvedRefs", Status: metav1.ConditionTrue, Reason: "ResolvedRefs", ObservedGeneration: 1},
		},
	}})

	got = CheckToolRouteStatus(route, gw)
	if got == ToolRouteConverged {
		t.Fatalf("route with wrong controller should NOT converge")
	}
}

// Test: nil route returns pending
func TestCheckToolRouteStatus_NilRoute(t *testing.T) {
	gw := gwConfigForTest()
	got := CheckToolRouteStatus(nil, gw)
	if got != ToolRoutePending {
		t.Fatalf("nil route should return ToolRoutePending, got %s", got)
	}
}

// Test: converging route with all conditions met
func TestCheckToolRouteStatus_Converged(t *testing.T) {
	gw := gwConfigForTest()
	route := makeToolRouteWithSpec(gw, 1, []gatewayv1.RouteParentStatus{{
		ParentRef: gatewayv1.ParentReference{
			Group:     groupPtr(gatewayv1.GroupName),
			Kind:      kindPtr("Gateway"),
			Name:      gatewayv1.ObjectName(gw.Name),
			Namespace: nsPtr(gw.Namespace),
		},
		ControllerName: AgentgatewayControllerName,
		Conditions: []metav1.Condition{
			{Type: "Accepted", Status: metav1.ConditionTrue, Reason: "Accepted", ObservedGeneration: 1},
			{Type: "ResolvedRefs", Status: metav1.ConditionTrue, Reason: "ResolvedRefs", ObservedGeneration: 1},
		},
	}})

	got := CheckToolRouteStatus(route, gw)
	if got != ToolRouteConverged {
		t.Fatalf("fully compliant route should converge, got %s", got)
	}
}

// makePolicyUnstructured creates an unstructured AgentgatewayPolicy for testing.
func makePolicyUnstructured(generation int64, ancestors []map[string]any) *unstructured.Unstructured {
	// Convert to []any for proper unstructured storage
	ancestorSlice := make([]any, len(ancestors))
	for i, a := range ancestors {
		ancestorSlice[i] = a
	}
	return &unstructured.Unstructured{
		Object: map[string]any{
			"apiVersion": "agentgateway.dev/v1alpha1",
			"kind":       "AgentgatewayPolicy",
			"metadata": map[string]any{
				"name":       "test-policy",
				"namespace":  "gw-ns",
				"generation": generation,
			},
			"status": map[string]any{
				"ancestors": ancestorSlice,
			},
		},
	}
}

// Test matrix row: "Policy Accepted=True reason Valid"
// Killing mutation: Accept other reasons
func TestCheckToolPolicyStatus_RequiresReasonValid(t *testing.T) {
	gw := gwConfigForTest()

	// Policy with Accepted=True but reason "PartiallyValid"
	policy := makePolicyUnstructured(1, []map[string]any{{
		"ancestorRef": map[string]any{
			"group":     gatewayv1.GroupName,
			"kind":      "Gateway",
			"name":      gw.Name,
			"namespace": gw.Namespace,
		},
		"controllerName": AgentgatewayControllerName,
		"conditions": []any{
			map[string]any{"type": "Accepted", "status": "True", "reason": "PartiallyValid", "observedGeneration": int64(1)},
			map[string]any{"type": "Attached", "status": "True", "reason": "Attached", "observedGeneration": int64(1)},
		},
	}})

	got := CheckToolPolicyStatus(policy, gw)
	if got != ToolPolicyPartiallyValid {
		t.Fatalf("policy with Accepted reason 'PartiallyValid' should be ToolPolicyPartiallyValid, got %s", got)
	}
}

// Test matrix row: "Policy Attached=True required"
// Killing mutation: Skip attachment check
func TestCheckToolPolicyStatus_RequiresAttached(t *testing.T) {
	gw := gwConfigForTest()

	// Policy with Attached=False
	policy := makePolicyUnstructured(1, []map[string]any{{
		"ancestorRef": map[string]any{
			"group":     gatewayv1.GroupName,
			"kind":      "Gateway",
			"name":      gw.Name,
			"namespace": gw.Namespace,
		},
		"controllerName": AgentgatewayControllerName,
		"conditions": []any{
			map[string]any{"type": "Accepted", "status": "True", "reason": "Valid", "observedGeneration": int64(1)},
			map[string]any{"type": "Attached", "status": "False", "reason": "TargetNotFound", "observedGeneration": int64(1)},
		},
	}})

	got := CheckToolPolicyStatus(policy, gw)
	if got != ToolPolicyNotAttached {
		t.Fatalf("policy with Attached=False should be ToolPolicyNotAttached, got %s", got)
	}
}

// Test matrix row: "Refuse PartiallyValid"
// Killing mutation: Accept PartiallyValid
func TestCheckToolPolicyStatus_RefusesPartiallyValid(t *testing.T) {
	gw := gwConfigForTest()

	policy := makePolicyUnstructured(1, []map[string]any{{
		"ancestorRef": map[string]any{
			"group":     gatewayv1.GroupName,
			"kind":      "Gateway",
			"name":      gw.Name,
			"namespace": gw.Namespace,
		},
		"controllerName": AgentgatewayControllerName,
		"conditions": []any{
			map[string]any{"type": "Accepted", "status": "True", "reason": "PartiallyValid", "observedGeneration": int64(1)},
			map[string]any{"type": "Attached", "status": "True", "reason": "Attached", "observedGeneration": int64(1)},
		},
	}})

	got := CheckToolPolicyStatus(policy, gw)
	if got == ToolPolicyConverged {
		t.Fatalf("policy with PartiallyValid should NOT converge")
	}
	if got != ToolPolicyPartiallyValid {
		t.Fatalf("policy with PartiallyValid should be ToolPolicyPartiallyValid, got %s", got)
	}
}

// Test: policy with Accepted=False
func TestCheckToolPolicyStatus_Rejected(t *testing.T) {
	gw := gwConfigForTest()

	policy := makePolicyUnstructured(1, []map[string]any{{
		"ancestorRef": map[string]any{
			"group":     gatewayv1.GroupName,
			"kind":      "Gateway",
			"name":      gw.Name,
			"namespace": gw.Namespace,
		},
		"controllerName": AgentgatewayControllerName,
		"conditions": []any{
			map[string]any{"type": "Accepted", "status": "False", "reason": "Invalid", "observedGeneration": int64(1)},
			map[string]any{"type": "Attached", "status": "False", "reason": "NotAccepted", "observedGeneration": int64(1)},
		},
	}})

	got := CheckToolPolicyStatus(policy, gw)
	if got != ToolPolicyRejected {
		t.Fatalf("policy with Accepted=False should be ToolPolicyRejected, got %s", got)
	}
}

// Test: nil policy returns pending
func TestCheckToolPolicyStatus_NilPolicy(t *testing.T) {
	gw := gwConfigForTest()
	got := CheckToolPolicyStatus(nil, gw)
	if got != ToolPolicyPending {
		t.Fatalf("nil policy should return ToolPolicyPending, got %s", got)
	}
}

// Test: converging policy with all conditions met
func TestCheckToolPolicyStatus_Converged(t *testing.T) {
	gw := gwConfigForTest()

	policy := makePolicyUnstructured(1, []map[string]any{{
		"ancestorRef": map[string]any{
			"group":     gatewayv1.GroupName,
			"kind":      "Gateway",
			"name":      gw.Name,
			"namespace": gw.Namespace,
		},
		"controllerName": AgentgatewayControllerName,
		"conditions": []any{
			map[string]any{"type": "Accepted", "status": "True", "reason": "Valid", "observedGeneration": int64(1)},
			map[string]any{"type": "Attached", "status": "True", "reason": "Attached", "observedGeneration": int64(1)},
		},
	}})

	got := CheckToolPolicyStatus(policy, gw)
	if got != ToolPolicyConverged {
		t.Fatalf("fully compliant policy should converge, got %s", got)
	}
}

// Test: stale observedGeneration returns pending
func TestCheckToolPolicyStatus_StaleGeneration(t *testing.T) {
	gw := gwConfigForTest()

	policy := makePolicyUnstructured(2, []map[string]any{{
		"ancestorRef": map[string]any{
			"group":     gatewayv1.GroupName,
			"kind":      "Gateway",
			"name":      gw.Name,
			"namespace": gw.Namespace,
		},
		"controllerName": AgentgatewayControllerName,
		"conditions": []any{
			map[string]any{"type": "Accepted", "status": "True", "reason": "Valid", "observedGeneration": int64(1)}, // stale
			map[string]any{"type": "Attached", "status": "True", "reason": "Attached", "observedGeneration": int64(2)},
		},
	}})

	got := CheckToolPolicyStatus(policy, gw)
	if got == ToolPolicyConverged {
		t.Fatalf("policy with stale Accepted observedGeneration should NOT converge")
	}
}

// Test: synthetic StatusSummary with Attached=False (only used as fallback)
func TestCheckToolPolicyStatus_SyntheticNotAttached(t *testing.T) {
	gw := gwConfigForTest()

	// Only synthetic ancestor with Attached=False
	policy := makePolicyUnstructured(1, []map[string]any{{
		"ancestorRef": map[string]any{
			"group": "agentgateway.dev",
			"kind":  "StatusSummary",
			"name":  "StatusSummary",
		},
		"controllerName": AgentgatewayControllerName,
		"conditions": []any{
			map[string]any{"type": "Attached", "status": "False", "reason": "NoTargets", "observedGeneration": int64(1)},
		},
	}})

	got := CheckToolPolicyStatus(policy, gw)
	if got != ToolPolicyNotAttached {
		t.Fatalf("synthetic Attached=False should be ToolPolicyNotAttached, got %s", got)
	}
}

// Test: synthetic Attached=False BEFORE a healthy real ancestor gives healthy
func TestCheckToolPolicyStatus_SyntheticBeforeRealAncestor(t *testing.T) {
	gw := gwConfigForTest()

	// Synthetic ancestor with Attached=False FIRST, then healthy real ancestor
	policy := makePolicyUnstructured(1, []map[string]any{
		{
			"ancestorRef": map[string]any{
				"group": "agentgateway.dev",
				"kind":  "StatusSummary",
				"name":  "StatusSummary",
			},
			"controllerName": AgentgatewayControllerName,
			"conditions": []any{
				map[string]any{"type": "Attached", "status": "False", "reason": "NoTargets", "observedGeneration": int64(1)},
			},
		},
		{
			"ancestorRef": map[string]any{
				"group":     gatewayv1.GroupName,
				"kind":      "Gateway",
				"name":      gw.Name,
				"namespace": gw.Namespace,
			},
			"controllerName": AgentgatewayControllerName,
			"conditions": []any{
				map[string]any{"type": "Accepted", "status": "True", "reason": "Valid", "observedGeneration": int64(1)},
				map[string]any{"type": "Attached", "status": "True", "reason": "Attached", "observedGeneration": int64(1)},
			},
		},
	})

	got := CheckToolPolicyStatus(policy, gw)
	if got != ToolPolicyConverged {
		t.Fatalf("synthetic before real ancestor: should use real ancestor and converge, got %s", got)
	}
}

// Test: reversed order - real ancestor BEFORE synthetic, same result
func TestCheckToolPolicyStatus_RealAncestorBeforeSynthetic(t *testing.T) {
	gw := gwConfigForTest()

	// Real ancestor FIRST, then synthetic with Attached=False
	policy := makePolicyUnstructured(1, []map[string]any{
		{
			"ancestorRef": map[string]any{
				"group":     gatewayv1.GroupName,
				"kind":      "Gateway",
				"name":      gw.Name,
				"namespace": gw.Namespace,
			},
			"controllerName": AgentgatewayControllerName,
			"conditions": []any{
				map[string]any{"type": "Accepted", "status": "True", "reason": "Valid", "observedGeneration": int64(1)},
				map[string]any{"type": "Attached", "status": "True", "reason": "Attached", "observedGeneration": int64(1)},
			},
		},
		{
			"ancestorRef": map[string]any{
				"group": "agentgateway.dev",
				"kind":  "StatusSummary",
				"name":  "StatusSummary",
			},
			"controllerName": AgentgatewayControllerName,
			"conditions": []any{
				map[string]any{"type": "Attached", "status": "False", "reason": "NoTargets", "observedGeneration": int64(1)},
			},
		},
	})

	got := CheckToolPolicyStatus(policy, gw)
	if got != ToolPolicyConverged {
		t.Fatalf("real ancestor before synthetic: should use real ancestor and converge, got %s", got)
	}
}

// Test: explicit empty group "" means core API, not Gateway API
func TestCheckToolPolicyStatus_ExplicitEmptyGroupRejected(t *testing.T) {
	gw := gwConfigForTest()

	// Ancestor with explicit empty group "" (core API, not Gateway)
	policy := makePolicyUnstructured(1, []map[string]any{{
		"ancestorRef": map[string]any{
			"group":     "",
			"kind":      "Gateway",
			"name":      gw.Name,
			"namespace": gw.Namespace,
		},
		"controllerName": AgentgatewayControllerName,
		"conditions": []any{
			map[string]any{"type": "Accepted", "status": "True", "reason": "Valid", "observedGeneration": int64(1)},
			map[string]any{"type": "Attached", "status": "True", "reason": "Attached", "observedGeneration": int64(1)},
		},
	}})

	got := CheckToolPolicyStatus(policy, gw)
	// Explicit empty group is core API, not Gateway API, so this ancestor doesn't match
	if got == ToolPolicyConverged {
		t.Fatalf("ancestor with explicit empty group should NOT match Gateway API")
	}
}

// Test: a CURRENT Accepted=False with stale Attached is a rejection
func TestCheckToolPolicyStatus_CurrentAcceptedFalseWithStaleAttached(t *testing.T) {
	gw := gwConfigForTest()

	policy := makePolicyUnstructured(2, []map[string]any{{
		"ancestorRef": map[string]any{
			"group":     gatewayv1.GroupName,
			"kind":      "Gateway",
			"name":      gw.Name,
			"namespace": gw.Namespace,
		},
		"controllerName": AgentgatewayControllerName,
		"conditions": []any{
			map[string]any{"type": "Accepted", "status": "False", "reason": "Invalid", "observedGeneration": int64(2)}, // current
			map[string]any{"type": "Attached", "status": "True", "reason": "Attached", "observedGeneration": int64(1)}, // stale
		},
	}})

	got := CheckToolPolicyStatus(policy, gw)
	if got != ToolPolicyRejected {
		t.Fatalf("CURRENT Accepted=False with stale Attached should be ToolPolicyRejected, got %s", got)
	}
}

// Test: other non-Valid reasons are pending, not PartiallyValid
func TestCheckToolPolicyStatus_OtherNonValidReasonsArePending(t *testing.T) {
	gw := gwConfigForTest()

	// A hypothetical "SomeOtherReason" that isn't Valid or PartiallyValid
	policy := makePolicyUnstructured(1, []map[string]any{{
		"ancestorRef": map[string]any{
			"group":     gatewayv1.GroupName,
			"kind":      "Gateway",
			"name":      gw.Name,
			"namespace": gw.Namespace,
		},
		"controllerName": AgentgatewayControllerName,
		"conditions": []any{
			map[string]any{"type": "Accepted", "status": "True", "reason": "SomeOtherReason", "observedGeneration": int64(1)},
			map[string]any{"type": "Attached", "status": "True", "reason": "Attached", "observedGeneration": int64(1)},
		},
	}})

	got := CheckToolPolicyStatus(policy, gw)
	// Design 30 only enumerates PartiallyValid; other non-Valid reasons get pending
	if got == ToolPolicyPartiallyValid {
		t.Fatalf("non-PartiallyValid reason should NOT be ToolPolicyPartiallyValid")
	}
	if got == ToolPolicyConverged {
		t.Fatalf("non-Valid reason should NOT converge")
	}
}

// Test: policy ancestor from WRONG controller with perfect tuple → not converged
// Mutation: drop policy-controller check → FAIL
func TestCheckToolPolicyStatus_WrongControllerNotConverged(t *testing.T) {
	gw := gwConfigForTest()

	// Policy with correct Gateway tuple but WRONG controller
	policy := makePolicyUnstructured(1, []map[string]any{{
		"ancestorRef": map[string]any{
			"group":     gatewayv1.GroupName,
			"kind":      "Gateway",
			"name":      gw.Name,
			"namespace": gw.Namespace,
		},
		"controllerName": "wrong-controller/not-agentgateway", // WRONG
		"conditions": []any{
			map[string]any{"type": "Accepted", "status": "True", "reason": "Valid", "observedGeneration": int64(1)},
			map[string]any{"type": "Attached", "status": "True", "reason": "Attached", "observedGeneration": int64(1)},
		},
	}})

	got := CheckToolPolicyStatus(policy, gw)
	if got == ToolPolicyConverged {
		t.Fatalf("policy with wrong controller should NOT converge")
	}
	// Should be pending (no matching ancestor)
	if got != ToolPolicyPending {
		t.Errorf("policy with wrong controller should be pending, got %s", got)
	}
}

// Test: route with CURRENT Accepted=True/Accepted and STALE ResolvedRefs=True → pending
// Mutation: drop ResolvedRefs generation check → FAIL
func TestCheckToolRouteStatus_CurrentAcceptedStaleResolvedRefs(t *testing.T) {
	gw := gwConfigForTest()

	// Route at generation 2, Accepted is current, ResolvedRefs is stale
	route := makeToolRouteWithSpec(gw, 2, []gatewayv1.RouteParentStatus{{
		ParentRef: gatewayv1.ParentReference{
			Group:     groupPtr(gatewayv1.GroupName),
			Kind:      kindPtr("Gateway"),
			Name:      gatewayv1.ObjectName(gw.Name),
			Namespace: nsPtr(gw.Namespace),
		},
		ControllerName: AgentgatewayControllerName,
		Conditions: []metav1.Condition{
			{Type: "Accepted", Status: metav1.ConditionTrue, Reason: "Accepted", ObservedGeneration: 2},         // CURRENT
			{Type: "ResolvedRefs", Status: metav1.ConditionTrue, Reason: "ResolvedRefs", ObservedGeneration: 1}, // STALE
		},
	}})

	got := CheckToolRouteStatus(route, gw)
	if got == ToolRouteConverged {
		t.Fatalf("route with CURRENT Accepted but STALE ResolvedRefs should NOT converge")
	}
	if got != ToolRoutePending {
		t.Errorf("route with stale ResolvedRefs should be pending, got %s", got)
	}
}

// Test: result String methods
func TestResultStrings(t *testing.T) {
	routeCases := []struct {
		result ToolRouteResult
		want   string
	}{
		{ToolRouteConverged, "Converged"},
		{ToolRoutePending, "ToolPolicyPending"},
		{ToolRouteNotAccepted, "ToolRouteNotAccepted"},
	}
	for _, tc := range routeCases {
		if got := tc.result.String(); got != tc.want {
			t.Errorf("ToolRouteResult(%d).String() = %q, want %q", tc.result, got, tc.want)
		}
	}

	policyCases := []struct {
		result ToolPolicyResult
		want   string
	}{
		{ToolPolicyConverged, "Converged"},
		{ToolPolicyPending, "ToolPolicyPending"},
		{ToolPolicyRejected, "ToolPolicyRejected"},
		{ToolPolicyPartiallyValid, "ToolPolicyPartiallyValid"},
		{ToolPolicyNotAttached, "ToolPolicyNotAttached"},
	}
	for _, tc := range policyCases {
		if got := tc.result.String(); got != tc.want {
			t.Errorf("ToolPolicyResult(%d).String() = %q, want %q", tc.result, got, tc.want)
		}
	}
}
