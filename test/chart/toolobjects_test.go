// SPDX-FileCopyrightText: 2026 Quinyte
// SPDX-License-Identifier: Apache-2.0

package chart

import (
	"reflect"
	"sort"
	"strings"
	"testing"
)

// Design 07 A9: assayd-tool-objects reserves managed tool routes and policies
// in the Gateway namespace to operators. What the rule DOES for each identity
// is measured against a real API server in test/envtest (admission_toolobjects_test.go);
// this pins what the chart says.

func toolObjectsPolicy(t *testing.T, args ...string) map[string]any {
	t.Helper()
	p := byName(render(t, args...), "ValidatingAdmissionPolicy")["assayd-tool-objects"]
	if p == nil {
		t.Fatal("the chart renders no ValidatingAdmissionPolicy assayd-tool-objects (design 07 A9)")
	}
	return p
}

// TestToolObjectsPolicySelectsGatewayNamespace verifies that assayd-tool-objects
// is scoped to the Gateway namespace using the kubernetes.io/metadata.name
// selector, and that it respects both the default (empty gateway.namespace,
// falling back to the release namespace) and an explicit value.
// Also verifies the binding: policyName, validationActions, and no narrowing.
func TestToolObjectsPolicySelectsGatewayNamespace(t *testing.T) {
	checkBinding := func(t *testing.T, name string, args ...string) {
		t.Helper()
		docs := render(t, args...)
		bind := byName(docs, "ValidatingAdmissionPolicyBinding")["assayd-tool-objects"]
		if bind == nil {
			t.Fatalf("%s: no binding", name)
		}
		bindSpec := dig(bind, "spec")

		// policyName must be assayd-tool-objects
		if pn := toStr(bindSpec["policyName"]); pn != "assayd-tool-objects" {
			t.Errorf("%s: binding policyName = %q, want assayd-tool-objects", name, pn)
		}

		// validationActions must be [Deny]
		if got := toStrings(bindSpec["validationActions"]); !reflect.DeepEqual(got, []string{"Deny"}) {
			t.Errorf("%s: binding validationActions = %v, want [Deny]", name, got)
		}

		// No narrowing matchResources (or if present, no namespaceSelector that narrows)
		// MUTATION: add matchResources.namespaceSelector to binding → this FAILS
		if mr := dig(bindSpec, "matchResources"); len(mr) > 0 {
			if ns := dig(mr, "namespaceSelector"); len(ns) > 0 {
				t.Errorf("%s: binding has narrowing matchResources.namespaceSelector: %v", name, ns)
			}
		}
	}

	// Default: gateway.namespace is empty, falls back to the release namespace
	// which is "assayd-system" by default.
	t.Run("default", func(t *testing.T) {
		docs := render(t)
		pol := byName(docs, "ValidatingAdmissionPolicy")["assayd-tool-objects"]
		spec := dig(pol, "spec")
		sel := dig(dig(spec, "matchConstraints"), "namespaceSelector")
		matchExpressions := toList(sel["matchExpressions"])

		var nameValues []string
		for _, expr := range matchExpressions {
			em, _ := expr.(map[string]any)
			if em["key"] == "kubernetes.io/metadata.name" && em["operator"] == "In" {
				nameValues = toStrings(em["values"])
			}
		}
		if !reflect.DeepEqual(nameValues, []string{"assayd-system"}) {
			t.Errorf("default gateway namespace selector values: %v, want [assayd-system]", nameValues)
		}

		checkBinding(t, "default")
	})

	// Explicit: gateway.namespace set to a custom value
	t.Run("explicit", func(t *testing.T) {
		args := []string{"--set", "gateway.namespace=my-gateway-ns"}
		docs := render(t, args...)
		pol := byName(docs, "ValidatingAdmissionPolicy")["assayd-tool-objects"]
		spec := dig(pol, "spec")
		sel := dig(dig(spec, "matchConstraints"), "namespaceSelector")
		matchExpressions := toList(sel["matchExpressions"])

		var nameValues []string
		for _, expr := range matchExpressions {
			em, _ := expr.(map[string]any)
			if em["key"] == "kubernetes.io/metadata.name" && em["operator"] == "In" {
				nameValues = toStrings(em["values"])
			}
		}
		if !reflect.DeepEqual(nameValues, []string{"my-gateway-ns"}) {
			t.Errorf("explicit gateway.namespace selector values: %v, want [my-gateway-ns]", nameValues)
		}

		checkBinding(t, "explicit", args...)
	})
}

// TestToolObjectsPolicyMatchesCorrectResources verifies the policy matches
// HTTPRoutes, GRPCRoutes and AgentgatewayPolicies.
func TestToolObjectsPolicyMatchesCorrectResources(t *testing.T) {
	def := toolObjectsPolicy(t)
	spec := dig(def, "spec")

	var resources []string
	for _, r := range toList(dig(spec, "matchConstraints")["resourceRules"]) {
		rm, _ := r.(map[string]any)
		resources = append(resources, toStrings(rm["resources"])...)
	}
	sort.Strings(resources)
	want := []string{"agentgatewaypolicies", "grpcroutes", "httproutes"}
	if !reflect.DeepEqual(resources, want) {
		t.Errorf("assayd-tool-objects matches %v, want %v", resources, want)
	}
}

// TestToolObjectsPolicyAdmitsOperator verifies the policy admits the operator.
func TestToolObjectsPolicyAdmitsOperator(t *testing.T) {
	def := toolObjectsPolicy(t)
	operator := variable(t, def, "operator")
	if !strings.Contains(operator, `"`+operatorSA+`"`) {
		t.Errorf("the tool-objects reservation does not admit the operator: %s", operator)
	}
}

// TestToolObjectsPolicyChecksOldObject verifies the policy checks both old and
// new objects for targetRefs and targetSelectors.
func TestToolObjectsPolicyChecksOldObject(t *testing.T) {
	def := toolObjectsPolicy(t)

	// targetsManagedRoute checks new object
	targets := variable(t, def, "targetsManagedRoute")
	if !strings.Contains(targets, "object.spec.targetRefs") {
		t.Errorf("targetsManagedRoute does not check new object: %s", targets)
	}

	// targetedManagedRoute checks old object
	targeted := variable(t, def, "targetedManagedRoute")
	if !strings.Contains(targeted, "oldObject") {
		t.Errorf("targetedManagedRoute does not check old object: %s", targeted)
	}

	// selectorCouldMatchManaged checks new object
	selector := variable(t, def, "selectorCouldMatchManaged")
	if !strings.Contains(selector, "object.spec.targetSelectors") {
		t.Errorf("selectorCouldMatchManaged does not check new object: %s", selector)
	}

	// selectorMatchedManaged checks old object
	selectorMatched := variable(t, def, "selectorMatchedManaged")
	if !strings.Contains(selectorMatched, "oldObject") {
		t.Errorf("selectorMatchedManaged does not check old object: %s", selectorMatched)
	}
}

// TestToolObjectsPolicyUidLabelCheckPresence verifies the UID label check
// compares key PRESENCE as well as value.
func TestToolObjectsPolicyUidLabelCheckPresence(t *testing.T) {
	def := toolObjectsPolicy(t)

	// Should have newHasUidLabel and oldHasUidLabel variables
	newHas := variable(t, def, "newHasUidLabel")
	oldHas := variable(t, def, "oldHasUidLabel")

	if !strings.Contains(newHas, "in object.metadata.labels") {
		t.Errorf("newHasUidLabel does not check key presence: %s", newHas)
	}
	if !strings.Contains(oldHas, "in oldObject.metadata.labels") {
		t.Errorf("oldHasUidLabel does not check key presence: %s", oldHas)
	}

	// uidLabelTouched should compare both presence and value
	touched := variable(t, def, "uidLabelTouched")
	if !strings.Contains(touched, "newHasUidLabel") || !strings.Contains(touched, "oldHasUidLabel") {
		t.Errorf("uidLabelTouched does not compare key presence: %s", touched)
	}
}

// TestToolObjectsPolicyGatesKinds verifies name and UID checks are gated to
// the correct kinds (HTTPRoute and AgentgatewayPolicy, not GRPCRoute).
func TestToolObjectsPolicyGatesKinds(t *testing.T) {
	def := toolObjectsPolicy(t)

	// isManagedName should be gated
	isManagedName := variable(t, def, "isManagedName")
	if !strings.Contains(isManagedName, "HTTPRoute") || !strings.Contains(isManagedName, "AgentgatewayPolicy") {
		t.Errorf("isManagedName not gated to correct kinds: %s", isManagedName)
	}
	if strings.Contains(isManagedName, "GRPCRoute") {
		t.Errorf("isManagedName should not include GRPCRoute (covered by hostname check only): %s", isManagedName)
	}

	// newHasUidLabel should be gated
	newHas := variable(t, def, "newHasUidLabel")
	if !strings.Contains(newHas, "HTTPRoute") || !strings.Contains(newHas, "AgentgatewayPolicy") {
		t.Errorf("newHasUidLabel not gated to correct kinds: %s", newHas)
	}
}
