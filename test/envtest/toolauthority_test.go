// SPDX-FileCopyrightText: 2026 Quinyte
// SPDX-License-Identifier: Apache-2.0

package envtest

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	admissionv1 "k8s.io/api/admissionregistration/v1"
	corev1 "k8s.io/api/core/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/types"
	utilyaml "k8s.io/apimachinery/pkg/util/yaml"

	"github.com/Quinyte/assayd/internal/controller"
)

// Design 30: tool authority verification tests.
//
// P1-7: The authority envtests start from the chart's RENDERED objects:
// render the chart, apply BOTH policies and BOTH bindings plus the expected
// ConfigMap, verify effective first. Each negative case changes exactly one
// field. Forbidden is REAL: impersonate a user with no RBAC on
// validatingadmissionpolicies and bindings.
//
// The synthesized tests below are UNIT TESTS of the mapping logic only.
// They test the verifier's response to various policy/binding states without
// relying on chart rendering. The rendered-object tests are in
// TestAuthorityWithRenderedObjects.

// createExpectedConfigMap creates the expected specs ConfigMap for authority verification.
// NOTE: This is for unit testing the mapping logic. See TestAuthorityWithRenderedObjects
// for tests using chart-rendered objects.
func createExpectedConfigMap(t *testing.T, ctx context.Context, ns string) {
	t.Helper()

	// Build expected specs that match what we'll create as policies/bindings.
	backendsPolicySpec := map[string]any{
		"failurePolicy": "Fail",
		"matchConstraints": map[string]any{
			"resourceRules": []any{
				map[string]any{
					"apiGroups":   []any{"agentgateway.dev"},
					"resources":   []any{"agentgatewaybackends"},
					"apiVersions": []any{"*"},
					"operations":  []any{"CREATE", "UPDATE"},
				},
			},
		},
		"validations": []any{
			map[string]any{
				"expression": "true",
			},
		},
	}

	backendsBindingSpec := map[string]any{
		"policyName":        controller.BackendsPolicyName,
		"validationActions": []any{"Deny"},
	}

	toolObjectsPolicySpec := map[string]any{
		"failurePolicy": "Fail",
		"matchConstraints": map[string]any{
			"namespaceSelector": map[string]any{
				"matchExpressions": []any{
					map[string]any{
						"key":      "kubernetes.io/metadata.name",
						"operator": "In",
						"values":   []any{suiteGatewayNamespace},
					},
				},
			},
			"resourceRules": []any{
				map[string]any{
					"apiGroups":   []any{"gateway.networking.k8s.io"},
					"resources":   []any{"httproutes", "grpcroutes"},
					"apiVersions": []any{"*"},
					"operations":  []any{"CREATE", "UPDATE"},
				},
				map[string]any{
					"apiGroups":   []any{"agentgateway.dev"},
					"resources":   []any{"agentgatewaypolicies"},
					"apiVersions": []any{"*"},
					"operations":  []any{"CREATE", "UPDATE"},
				},
			},
		},
		"validations": []any{
			map[string]any{
				"expression": "true",
			},
		},
	}

	toolObjectsBindingSpec := map[string]any{
		"policyName":        controller.ToolObjectsPolicyName,
		"validationActions": []any{"Deny"},
	}

	bpJSON, _ := json.Marshal(backendsPolicySpec)
	bbJSON, _ := json.Marshal(backendsBindingSpec)
	tpJSON, _ := json.Marshal(toolObjectsPolicySpec)
	tbJSON, _ := json.Marshal(toolObjectsBindingSpec)

	cm := &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{
			Namespace: ns,
			Name:      controller.ToolAdmissionExpectedConfigMap,
		},
		Data: map[string]string{
			"assayd-gateway-backends.policy":  string(bpJSON),
			"assayd-gateway-backends.binding": string(bbJSON),
			"assayd-tool-objects.policy":      string(tpJSON),
			"assayd-tool-objects.binding":     string(tbJSON),
		},
	}
	if err := k8s.Create(ctx, cm); err != nil {
		t.Fatalf("create expected ConfigMap: %v", err)
	}
	t.Cleanup(func() { _ = k8s.Delete(context.Background(), cm) })
}

// createMatchingPolicies creates policies/bindings that match the expected ConfigMap.
func createMatchingPolicies(t *testing.T, ctx context.Context) {
	t.Helper()

	failurePolicy := admissionv1.Fail

	// Create assayd-gateway-backends policy
	bp := &admissionv1.ValidatingAdmissionPolicy{
		ObjectMeta: metav1.ObjectMeta{Name: controller.BackendsPolicyName},
		Spec: admissionv1.ValidatingAdmissionPolicySpec{
			FailurePolicy: &failurePolicy,
			MatchConstraints: &admissionv1.MatchResources{
				ResourceRules: []admissionv1.NamedRuleWithOperations{
					{
						RuleWithOperations: admissionv1.RuleWithOperations{
							Rule: admissionv1.Rule{
								APIGroups:   []string{"agentgateway.dev"},
								Resources:   []string{"agentgatewaybackends"},
								APIVersions: []string{"*"},
							},
							Operations: []admissionv1.OperationType{admissionv1.Create, admissionv1.Update},
						},
					},
				},
			},
			Validations: []admissionv1.Validation{{Expression: "true"}},
		},
	}
	if err := k8s.Create(ctx, bp); err != nil {
		t.Fatalf("create backends policy: %v", err)
	}
	t.Cleanup(func() { _ = k8s.Delete(context.Background(), bp) })

	// Create assayd-gateway-backends binding
	bb := &admissionv1.ValidatingAdmissionPolicyBinding{
		ObjectMeta: metav1.ObjectMeta{Name: controller.BackendsPolicyName},
		Spec: admissionv1.ValidatingAdmissionPolicyBindingSpec{
			PolicyName:        controller.BackendsPolicyName,
			ValidationActions: []admissionv1.ValidationAction{admissionv1.Deny},
		},
	}
	if err := k8s.Create(ctx, bb); err != nil {
		t.Fatalf("create backends binding: %v", err)
	}
	t.Cleanup(func() { _ = k8s.Delete(context.Background(), bb) })

	// Create assayd-tool-objects policy
	tp := &admissionv1.ValidatingAdmissionPolicy{
		ObjectMeta: metav1.ObjectMeta{Name: controller.ToolObjectsPolicyName},
		Spec: admissionv1.ValidatingAdmissionPolicySpec{
			FailurePolicy: &failurePolicy,
			MatchConstraints: &admissionv1.MatchResources{
				NamespaceSelector: &metav1.LabelSelector{
					MatchExpressions: []metav1.LabelSelectorRequirement{
						{Key: "kubernetes.io/metadata.name", Operator: metav1.LabelSelectorOpIn, Values: []string{suiteGatewayNamespace}},
					},
				},
				ResourceRules: []admissionv1.NamedRuleWithOperations{
					{
						RuleWithOperations: admissionv1.RuleWithOperations{
							Rule: admissionv1.Rule{
								APIGroups:   []string{"gateway.networking.k8s.io"},
								Resources:   []string{"httproutes", "grpcroutes"},
								APIVersions: []string{"*"},
							},
							Operations: []admissionv1.OperationType{admissionv1.Create, admissionv1.Update},
						},
					},
					{
						RuleWithOperations: admissionv1.RuleWithOperations{
							Rule: admissionv1.Rule{
								APIGroups:   []string{"agentgateway.dev"},
								Resources:   []string{"agentgatewaypolicies"},
								APIVersions: []string{"*"},
							},
							Operations: []admissionv1.OperationType{admissionv1.Create, admissionv1.Update},
						},
					},
				},
			},
			Validations: []admissionv1.Validation{{Expression: "true"}},
		},
	}
	if err := k8s.Create(ctx, tp); err != nil {
		t.Fatalf("create tool-objects policy: %v", err)
	}
	t.Cleanup(func() { _ = k8s.Delete(context.Background(), tp) })

	// Create assayd-tool-objects binding
	tb := &admissionv1.ValidatingAdmissionPolicyBinding{
		ObjectMeta: metav1.ObjectMeta{Name: controller.ToolObjectsPolicyName},
		Spec: admissionv1.ValidatingAdmissionPolicyBindingSpec{
			PolicyName:        controller.ToolObjectsPolicyName,
			ValidationActions: []admissionv1.ValidationAction{admissionv1.Deny},
		},
	}
	if err := k8s.Create(ctx, tb); err != nil {
		t.Fatalf("create tool-objects binding: %v", err)
	}
	t.Cleanup(func() { _ = k8s.Delete(context.Background(), tb) })
}

// TestAuthorityMissingPolicyNotEffective verifies that a missing policy returns
// not effective.
// MUTATION: allow missing policy → this FAILS
func TestAuthorityMissingPolicyNotEffective(t *testing.T) {
	ctx := context.Background()
	ns := newNamespace(t)
	gateway := controller.GatewayConfig{Namespace: suiteGatewayNamespace, Name: suiteGatewayName}

	// Create expected ConfigMap but no policies
	createExpectedConfigMap(t, ctx, ns)

	verifier := controller.NewToolAuthorityVerifier(k8s, gateway, ns)

	result := verifier.VerifyAuthority(ctx)
	if result.Outcome == controller.ToolAuthorityEffective {
		t.Error("missing policy should return not effective")
	}
}

// TestAuthorityMissingBindingNotEffective verifies that a missing binding returns
// not effective even if the policy exists.
// MUTATION: allow missing binding → this FAILS
func TestAuthorityMissingBindingNotEffective(t *testing.T) {
	ctx := context.Background()
	ns := newNamespace(t)
	gateway := controller.GatewayConfig{Namespace: suiteGatewayNamespace, Name: suiteGatewayName}

	createExpectedConfigMap(t, ctx, ns)

	// Create only the policies, not bindings
	failurePolicy := admissionv1.Fail
	for _, policyName := range []string{controller.BackendsPolicyName, controller.ToolObjectsPolicyName} {
		policy := &admissionv1.ValidatingAdmissionPolicy{
			ObjectMeta: metav1.ObjectMeta{Name: policyName},
			Spec: admissionv1.ValidatingAdmissionPolicySpec{
				FailurePolicy: &failurePolicy,
				MatchConstraints: &admissionv1.MatchResources{
					ResourceRules: []admissionv1.NamedRuleWithOperations{
						{RuleWithOperations: admissionv1.RuleWithOperations{
							Rule:       admissionv1.Rule{APIGroups: []string{"agentgateway.dev"}, Resources: []string{"agentgatewaybackends"}, APIVersions: []string{"*"}},
							Operations: []admissionv1.OperationType{admissionv1.Create, admissionv1.Update},
						}},
					},
				},
				Validations: []admissionv1.Validation{{Expression: "true"}},
			},
		}
		if err := k8s.Create(ctx, policy); err != nil {
			t.Fatalf("create policy %s: %v", policyName, err)
		}
		t.Cleanup(func() { _ = k8s.Delete(context.Background(), policy) })
	}

	verifier := controller.NewToolAuthorityVerifier(k8s, gateway, ns)

	result := verifier.VerifyAuthority(ctx)
	if result.Outcome == controller.ToolAuthorityEffective {
		t.Error("missing binding should return not effective")
	}
}

// TestAuthorityWrongValidationActionsNotEffective verifies that a binding with
// wrong validationActions returns not effective.
// MUTATION: skip validationActions check → this FAILS
func TestAuthorityWrongValidationActionsNotEffective(t *testing.T) {
	ctx := context.Background()
	ns := newNamespace(t)
	gateway := controller.GatewayConfig{Namespace: suiteGatewayNamespace, Name: suiteGatewayName}

	createExpectedConfigMap(t, ctx, ns)

	// Create policies and bindings with Warn instead of Deny
	failurePolicy := admissionv1.Fail
	for _, policyName := range []string{controller.BackendsPolicyName, controller.ToolObjectsPolicyName} {
		policy := &admissionv1.ValidatingAdmissionPolicy{
			ObjectMeta: metav1.ObjectMeta{Name: policyName},
			Spec: admissionv1.ValidatingAdmissionPolicySpec{
				FailurePolicy: &failurePolicy,
				MatchConstraints: &admissionv1.MatchResources{
					ResourceRules: []admissionv1.NamedRuleWithOperations{
						{RuleWithOperations: admissionv1.RuleWithOperations{
							Rule:       admissionv1.Rule{APIGroups: []string{"agentgateway.dev"}, Resources: []string{"agentgatewaybackends"}, APIVersions: []string{"*"}},
							Operations: []admissionv1.OperationType{admissionv1.Create, admissionv1.Update},
						}},
					},
				},
				Validations: []admissionv1.Validation{{Expression: "true"}},
			},
		}
		if err := k8s.Create(ctx, policy); err != nil {
			t.Fatalf("create policy %s: %v", policyName, err)
		}
		t.Cleanup(func() { _ = k8s.Delete(context.Background(), policy) })

		binding := &admissionv1.ValidatingAdmissionPolicyBinding{
			ObjectMeta: metav1.ObjectMeta{Name: policyName},
			Spec: admissionv1.ValidatingAdmissionPolicyBindingSpec{
				PolicyName:        policyName,
				ValidationActions: []admissionv1.ValidationAction{admissionv1.Warn}, // Wrong!
			},
		}
		if err := k8s.Create(ctx, binding); err != nil {
			t.Fatalf("create binding %s: %v", policyName, err)
		}
		t.Cleanup(func() { _ = k8s.Delete(context.Background(), binding) })
	}

	verifier := controller.NewToolAuthorityVerifier(k8s, gateway, ns)

	result := verifier.VerifyAuthority(ctx)
	if result.Outcome == controller.ToolAuthorityEffective {
		t.Error("Warn validationActions should return not effective")
	}
}

// TestAuthorityNarrowedBindingNotEffective verifies that a binding with
// matchResources narrowing returns not effective.
// MUTATION: skip narrowing check → this FAILS
func TestAuthorityNarrowedBindingNotEffective(t *testing.T) {
	ctx := context.Background()
	ns := newNamespace(t)
	gateway := controller.GatewayConfig{Namespace: suiteGatewayNamespace, Name: suiteGatewayName}

	createExpectedConfigMap(t, ctx, ns)
	createMatchingPolicies(t, ctx) // Creates policies

	// Now delete the bindings and recreate with narrowing
	for _, name := range []string{controller.BackendsPolicyName, controller.ToolObjectsPolicyName} {
		binding := &admissionv1.ValidatingAdmissionPolicyBinding{}
		binding.Name = name
		_ = k8s.Delete(ctx, binding)
	}

	// Create bindings with narrowing
	for _, policyName := range []string{controller.BackendsPolicyName, controller.ToolObjectsPolicyName} {
		binding := &admissionv1.ValidatingAdmissionPolicyBinding{
			ObjectMeta: metav1.ObjectMeta{Name: policyName},
			Spec: admissionv1.ValidatingAdmissionPolicyBindingSpec{
				PolicyName:        policyName,
				ValidationActions: []admissionv1.ValidationAction{admissionv1.Deny},
				MatchResources: &admissionv1.MatchResources{
					NamespaceSelector: &metav1.LabelSelector{
						MatchLabels: map[string]string{"narrow": "me"}, // Narrowing!
					},
				},
			},
		}
		if err := k8s.Create(ctx, binding); err != nil {
			t.Fatalf("create binding %s: %v", policyName, err)
		}
		t.Cleanup(func() { _ = k8s.Delete(context.Background(), binding) })
	}

	verifier := controller.NewToolAuthorityVerifier(k8s, gateway, ns)

	result := verifier.VerifyAuthority(ctx)
	if result.Outcome == controller.ToolAuthorityEffective {
		t.Error("narrowed binding should return not effective")
	}
}

// TestAuthorityMissingExpectedConfigMapUnconfigured verifies that a missing
// expected ConfigMap returns not effective (unconfigured state).
// MUTATION: treat unconfigured as loss → this FAILS
func TestAuthorityMissingExpectedConfigMapUnconfigured(t *testing.T) {
	ctx := context.Background()
	ns := newNamespace(t) // No expected ConfigMap created
	gateway := controller.GatewayConfig{Namespace: suiteGatewayNamespace, Name: suiteGatewayName}

	verifier := controller.NewToolAuthorityVerifier(k8s, gateway, ns)

	result := verifier.VerifyAuthority(ctx)
	// Missing expected ConfigMap should return Unconfigured, not Unreadable or NotEffective.
	if result.Outcome != controller.ToolAuthorityUnconfigured {
		t.Errorf("outcome = %d, want ToolAuthorityUnconfigured (%d)", result.Outcome, controller.ToolAuthorityUnconfigured)
	}
}

// TestAuthorityValidPoliciesReturnEffective verifies that valid policies and
// bindings matching the expected specs return effective and the binding UID.
func TestAuthorityValidPoliciesReturnEffective(t *testing.T) {
	ctx := context.Background()
	ns := newNamespace(t)
	gateway := controller.GatewayConfig{Namespace: suiteGatewayNamespace, Name: suiteGatewayName}

	createExpectedConfigMap(t, ctx, ns)
	createMatchingPolicies(t, ctx)

	verifier := controller.NewToolAuthorityVerifier(k8s, gateway, ns)

	result := verifier.VerifyAuthority(ctx)
	if result.Outcome != controller.ToolAuthorityEffective {
		t.Errorf("valid policies should return effective, got outcome %d", result.Outcome)
	}
	if result.BindingUID == "" {
		t.Error("effective result should have binding UID")
	}

	// Verify the UID is the backends binding's UID
	var bb admissionv1.ValidatingAdmissionPolicyBinding
	if err := k8s.Get(ctx, types.NamespacedName{Name: controller.BackendsPolicyName}, &bb); err != nil {
		t.Fatalf("get binding: %v", err)
	}
	if result.BindingUID != bb.UID {
		t.Errorf("UID = %s, want %s", result.BindingUID, bb.UID)
	}

	t.Logf("positive test: binding UID = %s", result.BindingUID)
}

// TestAuthorityExpressionMismatchNotEffective verifies that a validation expression
// that doesn't match expected returns not effective.
// MUTATION: skip subset check → this FAILS
func TestAuthorityExpressionMismatchNotEffective(t *testing.T) {
	ctx := context.Background()
	ns := newNamespace(t)
	gateway := controller.GatewayConfig{Namespace: suiteGatewayNamespace, Name: suiteGatewayName}

	createExpectedConfigMap(t, ctx, ns)

	// Create policies with different expression than expected
	failurePolicy := admissionv1.Fail
	bp := &admissionv1.ValidatingAdmissionPolicy{
		ObjectMeta: metav1.ObjectMeta{Name: controller.BackendsPolicyName},
		Spec: admissionv1.ValidatingAdmissionPolicySpec{
			FailurePolicy: &failurePolicy,
			MatchConstraints: &admissionv1.MatchResources{
				ResourceRules: []admissionv1.NamedRuleWithOperations{
					{RuleWithOperations: admissionv1.RuleWithOperations{
						Rule:       admissionv1.Rule{APIGroups: []string{"agentgateway.dev"}, Resources: []string{"agentgatewaybackends"}, APIVersions: []string{"*"}},
						Operations: []admissionv1.OperationType{admissionv1.Create, admissionv1.Update},
					}},
				},
			},
			Validations: []admissionv1.Validation{{Expression: "false"}}, // Different!
		},
	}
	if err := k8s.Create(ctx, bp); err != nil {
		t.Fatalf("create policy: %v", err)
	}
	t.Cleanup(func() { _ = k8s.Delete(context.Background(), bp) })

	bb := &admissionv1.ValidatingAdmissionPolicyBinding{
		ObjectMeta: metav1.ObjectMeta{Name: controller.BackendsPolicyName},
		Spec: admissionv1.ValidatingAdmissionPolicyBindingSpec{
			PolicyName:        controller.BackendsPolicyName,
			ValidationActions: []admissionv1.ValidationAction{admissionv1.Deny},
		},
	}
	if err := k8s.Create(ctx, bb); err != nil {
		t.Fatalf("create binding: %v", err)
	}
	t.Cleanup(func() { _ = k8s.Delete(context.Background(), bb) })

	verifier := controller.NewToolAuthorityVerifier(k8s, gateway, ns)

	result := verifier.VerifyAuthority(ctx)
	if result.Outcome == controller.ToolAuthorityEffective {
		t.Error("expression mismatch should return not effective")
	}
}

// TestAuthorityMatchConditionsAddedNotEffective verifies that adding matchConditions
// to a policy (when expected has none) returns not effective.
// MUTATION: skip matchConditions check → this FAILS
func TestAuthorityMatchConditionsAddedNotEffective(t *testing.T) {
	ctx := context.Background()
	ns := newNamespace(t)
	gateway := controller.GatewayConfig{Namespace: suiteGatewayNamespace, Name: suiteGatewayName}

	createExpectedConfigMap(t, ctx, ns)
	createMatchingPolicies(t, ctx)

	// Now modify the backends policy to add matchConditions
	var bp admissionv1.ValidatingAdmissionPolicy
	if err := k8s.Get(ctx, types.NamespacedName{Name: controller.BackendsPolicyName}, &bp); err != nil {
		t.Fatalf("get policy: %v", err)
	}

	bp.Spec.MatchConditions = []admissionv1.MatchCondition{
		{Name: "cond", Expression: "true"},
	}
	if err := k8s.Update(ctx, &bp); err != nil {
		t.Fatalf("update policy: %v", err)
	}

	verifier := controller.NewToolAuthorityVerifier(k8s, gateway, ns)

	result := verifier.VerifyAuthority(ctx)
	if result.Outcome == controller.ToolAuthorityEffective {
		t.Error("added matchConditions should return not effective")
	}
}

// TestAuthorityWithRenderedObjects uses the chart's RENDERED objects to verify
// authority. P1-7: start from rendered objects, verify effective first, each
// negative case changes exactly one field.
func TestAuthorityWithRenderedObjects(t *testing.T) {
	ctx := context.Background()
	ns := newNamespace(t)
	gateway := controller.GatewayConfig{Namespace: suiteGatewayNamespace, Name: suiteGatewayName}

	// Get rendered objects from the chart.
	docs := renderedAdmission(t, "--set", "gateway.enabled=true",
		"--set", "gateway.name="+suiteGatewayName,
		"--set", "gateway.namespace="+suiteGatewayNamespace,
		"--set", "gateway.servingUrl=http://"+suiteGatewayName+"."+suiteGatewayNamespace+".svc")

	// Apply the policies and bindings.
	for _, name := range []string{controller.BackendsPolicyName, controller.ToolObjectsPolicyName} {
		pol := docs["ValidatingAdmissionPolicy/"+name]
		bind := docs["ValidatingAdmissionPolicyBinding/"+name]
		if pol == nil || bind == nil {
			t.Fatalf("chart does not render policy and binding %s", name)
		}
		if err := k8s.Create(ctx, pol); err != nil {
			t.Fatalf("create policy %s: %v", name, err)
		}
		t.Cleanup(func() { _ = k8s.Delete(context.Background(), pol) })
		if err := k8s.Create(ctx, bind); err != nil {
			t.Fatalf("create binding %s: %v", name, err)
		}
		t.Cleanup(func() { _ = k8s.Delete(context.Background(), bind) })
	}

	// Create the expected ConfigMap from rendered chart too.
	docsAll := renderedAdmissionAll(t, "--set", "gateway.enabled=true",
		"--set", "gateway.name="+suiteGatewayName,
		"--set", "gateway.namespace="+suiteGatewayNamespace,
		"--set", "gateway.servingUrl=http://"+suiteGatewayName+"."+suiteGatewayNamespace+".svc")
	expectedCM := docsAll["ConfigMap/assayd-tool-admission-expected"]
	if expectedCM == nil {
		t.Fatal("chart does not render assayd-tool-admission-expected ConfigMap")
	}
	// Set the namespace to our test namespace.
	expectedCM.SetNamespace(ns)
	if err := k8s.Create(ctx, expectedCM); err != nil {
		t.Fatalf("create expected ConfigMap: %v", err)
	}
	t.Cleanup(func() { _ = k8s.Delete(context.Background(), expectedCM) })

	verifier := controller.NewToolAuthorityVerifier(k8s, gateway, ns)

	// requireEffective fails the case unless the rendered objects read
	// effective right now: a negative case whose restore failed would
	// otherwise make every later case pass for the wrong reason.
	requireEffective := func(t *testing.T) {
		t.Helper()
		if got := verifier.VerifyAuthority(ctx).Outcome; got != controller.ToolAuthorityEffective {
			t.Fatalf("baseline is not effective (outcome %d); an earlier case did not restore", got)
		}
	}
	// narrowPolicy edits one field of the live backends policy, asserts the
	// verifier reads it as not effective, then restores the spec and asserts
	// the baseline again.
	narrowPolicy := func(t *testing.T, what string, edit func(*admissionv1.ValidatingAdmissionPolicy)) {
		t.Helper()
		requireEffective(t)
		var p admissionv1.ValidatingAdmissionPolicy
		if err := k8s.Get(ctx, types.NamespacedName{Name: controller.BackendsPolicyName}, &p); err != nil {
			t.Fatalf("get policy: %v", err)
		}
		orig := p.Spec.DeepCopy()
		edit(&p)
		if err := k8s.Update(ctx, &p); err != nil {
			t.Fatalf("%s: update policy: %v", what, err)
		}
		if got := verifier.VerifyAuthority(ctx).Outcome; got != controller.ToolAuthorityNotEffective {
			t.Errorf("%s: the verifier read a narrowed policy as effective", what)
		}
		var cur admissionv1.ValidatingAdmissionPolicy
		if err := k8s.Get(ctx, types.NamespacedName{Name: controller.BackendsPolicyName}, &cur); err != nil {
			t.Fatalf("%s: re-get policy: %v", what, err)
		}
		cur.Spec = *orig
		if err := k8s.Update(ctx, &cur); err != nil {
			t.Fatalf("%s: restore policy: %v", what, err)
		}
		requireEffective(t)
	}

	// POSITIVE TEST: rendered objects should read effective.
	t.Run("effective", func(t *testing.T) {
		result := verifier.VerifyAuthority(ctx)
		if result.Outcome != controller.ToolAuthorityEffective {
			t.Errorf("outcome = %d, want ToolAuthorityEffective; rendered objects should be effective", result.Outcome)
		}
		if result.BindingUID == "" {
			t.Error("effective result should have binding UID")
		}
	})

	// NEGATIVE TESTS: each changes exactly one field.
	t.Run("failurePolicy Ignore", func(t *testing.T) {
		requireEffective(t)
		// Get the backends policy and change failurePolicy to Ignore.
		var bp admissionv1.ValidatingAdmissionPolicy
		if err := k8s.Get(ctx, types.NamespacedName{Name: controller.BackendsPolicyName}, &bp); err != nil {
			t.Fatalf("get policy: %v", err)
		}
		origFP := bp.Spec.FailurePolicy
		ignore := admissionv1.Ignore
		bp.Spec.FailurePolicy = &ignore
		if err := k8s.Update(ctx, &bp); err != nil {
			t.Fatalf("update policy: %v", err)
		}
		defer func() {
			bp.Spec.FailurePolicy = origFP
			_ = k8s.Update(ctx, &bp)
		}()

		result := verifier.VerifyAuthority(ctx)
		if result.Outcome != controller.ToolAuthorityNotEffective {
			t.Error("failurePolicy: Ignore should return not effective")
		}
	})

	t.Run("validationActions Warn", func(t *testing.T) {
		requireEffective(t)
		var bb admissionv1.ValidatingAdmissionPolicyBinding
		if err := k8s.Get(ctx, types.NamespacedName{Name: controller.BackendsPolicyName}, &bb); err != nil {
			t.Fatalf("get binding: %v", err)
		}
		orig := bb.Spec.ValidationActions
		bb.Spec.ValidationActions = []admissionv1.ValidationAction{admissionv1.Warn}
		if err := k8s.Update(ctx, &bb); err != nil {
			t.Fatalf("update binding: %v", err)
		}
		defer func() {
			bb.Spec.ValidationActions = orig
			_ = k8s.Update(ctx, &bb)
		}()

		result := verifier.VerifyAuthority(ctx)
		if result.Outcome != controller.ToolAuthorityNotEffective {
			t.Error("validationActions: [Warn] should return not effective")
		}
	})

	t.Run("binding matchResources added", func(t *testing.T) {
		requireEffective(t)
		var bb admissionv1.ValidatingAdmissionPolicyBinding
		if err := k8s.Get(ctx, types.NamespacedName{Name: controller.BackendsPolicyName}, &bb); err != nil {
			t.Fatalf("get binding: %v", err)
		}
		orig := bb.Spec.MatchResources
		bb.Spec.MatchResources = &admissionv1.MatchResources{
			NamespaceSelector: &metav1.LabelSelector{
				MatchLabels: map[string]string{"narrow": "me"},
			},
		}
		if err := k8s.Update(ctx, &bb); err != nil {
			t.Fatalf("update binding: %v", err)
		}
		defer func() {
			bb.Spec.MatchResources = orig
			_ = k8s.Update(ctx, &bb)
		}()

		result := verifier.VerifyAuthority(ctx)
		if result.Outcome != controller.ToolAuthorityNotEffective {
			t.Error("binding matchResources added should return not effective")
		}
	})

	t.Run("binding policyName changed", func(t *testing.T) {
		requireEffective(t)
		var bb admissionv1.ValidatingAdmissionPolicyBinding
		if err := k8s.Get(ctx, types.NamespacedName{Name: controller.BackendsPolicyName}, &bb); err != nil {
			t.Fatalf("get binding: %v", err)
		}
		orig := bb.Spec.PolicyName
		bb.Spec.PolicyName = "different-policy"
		if err := k8s.Update(ctx, &bb); err != nil {
			t.Fatalf("update binding: %v", err)
		}
		defer func() {
			bb.Spec.PolicyName = orig
			_ = k8s.Update(ctx, &bb)
		}()

		result := verifier.VerifyAuthority(ctx)
		if result.Outcome != controller.ToolAuthorityNotEffective {
			t.Error("binding policyName changed should return not effective")
		}
	})

	t.Run("policy matchConditions added", func(t *testing.T) {
		requireEffective(t)
		var bp admissionv1.ValidatingAdmissionPolicy
		if err := k8s.Get(ctx, types.NamespacedName{Name: controller.BackendsPolicyName}, &bp); err != nil {
			t.Fatalf("get policy: %v", err)
		}
		orig := bp.Spec.MatchConditions
		bp.Spec.MatchConditions = []admissionv1.MatchCondition{{Name: "cond", Expression: "true"}}
		if err := k8s.Update(ctx, &bp); err != nil {
			t.Fatalf("update policy: %v", err)
		}
		defer func() {
			bp.Spec.MatchConditions = orig
			_ = k8s.Update(ctx, &bp)
		}()

		result := verifier.VerifyAuthority(ctx)
		if result.Outcome != controller.ToolAuthorityNotEffective {
			t.Error("policy matchConditions added should return not effective")
		}
	})

	t.Run("policy paramKind added", func(t *testing.T) {
		requireEffective(t)
		var bp admissionv1.ValidatingAdmissionPolicy
		if err := k8s.Get(ctx, types.NamespacedName{Name: controller.BackendsPolicyName}, &bp); err != nil {
			t.Fatalf("get policy: %v", err)
		}
		orig := bp.Spec.ParamKind
		bp.Spec.ParamKind = &admissionv1.ParamKind{APIVersion: "v1", Kind: "ConfigMap"}
		if err := k8s.Update(ctx, &bp); err != nil {
			t.Fatalf("update policy: %v", err)
		}
		defer func() {
			bp.Spec.ParamKind = orig
			_ = k8s.Update(ctx, &bp)
		}()

		result := verifier.VerifyAuthority(ctx)
		if result.Outcome != controller.ToolAuthorityNotEffective {
			t.Error("policy paramKind added should return not effective")
		}
	})

	t.Run("excludeResourceRules added", func(t *testing.T) {
		narrowPolicy(t, "excludeResourceRules", func(p *admissionv1.ValidatingAdmissionPolicy) {
			p.Spec.MatchConstraints.ExcludeResourceRules = append(p.Spec.MatchConstraints.ExcludeResourceRules,
				admissionv1.NamedRuleWithOperations{RuleWithOperations: admissionv1.RuleWithOperations{
					Operations: []admissionv1.OperationType{admissionv1.Create},
					Rule: admissionv1.Rule{APIGroups: []string{"agentgateway.dev"}, APIVersions: []string{"*"},
						Resources: []string{"agentgatewaybackends"}},
				}})
		})
	})
	t.Run("matchConstraints namespaceSelector added", func(t *testing.T) {
		narrowPolicy(t, "namespaceSelector", func(p *admissionv1.ValidatingAdmissionPolicy) {
			p.Spec.MatchConstraints.NamespaceSelector = &metav1.LabelSelector{MatchLabels: map[string]string{"only": "here"}}
		})
	})
	t.Run("matchConstraints objectSelector added", func(t *testing.T) {
		narrowPolicy(t, "objectSelector", func(p *admissionv1.ValidatingAdmissionPolicy) {
			p.Spec.MatchConstraints.ObjectSelector = &metav1.LabelSelector{MatchLabels: map[string]string{"only": "this"}}
		})
	})
	t.Run("validation expression edited", func(t *testing.T) {
		narrowPolicy(t, "validation expression", func(p *admissionv1.ValidatingAdmissionPolicy) {
			p.Spec.Validations[0].Expression = "true"
		})
	})
	t.Run("variable edited", func(t *testing.T) {
		narrowPolicy(t, "variable", func(p *admissionv1.ValidatingAdmissionPolicy) {
			if len(p.Spec.Variables) == 0 {
				t.Fatal("the rendered backends policy declares no variables to edit")
			}
			p.Spec.Variables[0].Expression = "true"
		})
	})
	t.Run("binding matchResources {} added", func(t *testing.T) {
		requireEffective(t)
		var bb admissionv1.ValidatingAdmissionPolicyBinding
		if err := k8s.Get(ctx, types.NamespacedName{Name: controller.BackendsPolicyName}, &bb); err != nil {
			t.Fatalf("get binding: %v", err)
		}
		orig := bb.Spec.DeepCopy()
		bb.Spec.MatchResources = &admissionv1.MatchResources{}
		if err := k8s.Update(ctx, &bb); err != nil {
			t.Fatalf("update binding: %v", err)
		}
		if got := verifier.VerifyAuthority(ctx).Outcome; got != controller.ToolAuthorityNotEffective {
			t.Errorf("an added empty matchResources read as %d, want ToolAuthorityNotEffective", got)
		}
		var cur admissionv1.ValidatingAdmissionPolicyBinding
		if err := k8s.Get(ctx, types.NamespacedName{Name: controller.BackendsPolicyName}, &cur); err != nil {
			t.Fatalf("re-get binding: %v", err)
		}
		cur.Spec = *orig
		if err := k8s.Update(ctx, &cur); err != nil {
			t.Fatalf("restore binding: %v", err)
		}
		requireEffective(t)
	})
	t.Run("expected spec is JSON null", func(t *testing.T) {
		requireEffective(t)
		var cm corev1.ConfigMap
		key := types.NamespacedName{Namespace: ns, Name: controller.ToolAdmissionExpectedConfigMap}
		if err := k8s.Get(ctx, key, &cm); err != nil {
			t.Fatalf("get expected ConfigMap: %v", err)
		}
		k := controller.BackendsPolicyName + ".policy"
		orig := cm.Data[k]
		cm.Data[k] = "null"
		if err := k8s.Update(ctx, &cm); err != nil {
			t.Fatalf("update expected ConfigMap: %v", err)
		}
		if got := verifier.VerifyAuthority(ctx).Outcome; got != controller.ToolAuthorityUnconfigured {
			t.Errorf("a null expected spec read as %d, want ToolAuthorityUnconfigured", got)
		}
		if err := k8s.Get(ctx, key, &cm); err != nil {
			t.Fatalf("re-get expected ConfigMap: %v", err)
		}
		cm.Data[k] = orig
		if err := k8s.Update(ctx, &cm); err != nil {
			t.Fatalf("restore expected ConfigMap: %v", err)
		}
		requireEffective(t)
	})
	// Every case above checks the baseline before it edits; this catches a
	// failed restore in the last of them.
	t.Run("baseline restored", func(t *testing.T) { requireEffective(t) })
}

// renderedAdmissionAll renders the chart and returns ALL objects, including ConfigMaps.
func renderedAdmissionAll(t *testing.T, helmArgs ...string) map[string]*unstructured.Unstructured {
	t.Helper()
	args := append([]string{"template", "assayd", filepath.Join("..", "..", "charts", "assayd"), "--set", "operator.image.tag=envtest"}, helmArgs...)
	out, err := exec.Command("helm", args...).Output()
	if err != nil {
		t.Fatalf("helm template: %v", err)
	}
	docs := map[string]*unstructured.Unstructured{}
	dec := utilyaml.NewYAMLOrJSONDecoder(bytes.NewReader(out), 4096)
	for {
		var m map[string]any
		if err := dec.Decode(&m); errors.Is(err, io.EOF) {
			break
		} else if err != nil {
			t.Fatalf("decode the rendered chart: %v", err)
		}
		if m == nil {
			continue
		}
		u := &unstructured.Unstructured{Object: m}
		docs[u.GetKind()+"/"+u.GetName()] = u
	}
	return docs
}

// TestAuthorityUnreadableWithImpersonation tests real Forbidden by impersonating
// a user with no RBAC on validatingadmissionpolicies and bindings.
// P1-7: Forbidden must be REAL.
func TestAuthorityUnreadableWithImpersonation(t *testing.T) {
	ctx := context.Background()
	ns := newNamespace(t)
	gateway := controller.GatewayConfig{Namespace: suiteGatewayNamespace, Name: suiteGatewayName}

	// Create the expected ConfigMap.
	createExpectedConfigMap(t, ctx, ns)

	// Create the policies/bindings so they exist.
	createMatchingPolicies(t, ctx)

	// The user may read the expected ConfigMap and nothing else, so the
	// Forbidden comes from the policy read, not the ConfigMap read.
	const user = "assayd-envtest-expected-cm-reader"
	role := &rbacv1.Role{
		ObjectMeta: metav1.ObjectMeta{Name: "expected-cm-reader", Namespace: ns},
		Rules: []rbacv1.PolicyRule{{APIGroups: []string{""}, Resources: []string{"configmaps"},
			ResourceNames: []string{controller.ToolAdmissionExpectedConfigMap}, Verbs: []string{"get"}}},
	}
	if err := k8s.Create(ctx, role); err != nil {
		t.Fatalf("create role: %v", err)
	}
	rb := &rbacv1.RoleBinding{
		ObjectMeta: metav1.ObjectMeta{Name: "expected-cm-reader", Namespace: ns},
		RoleRef:    rbacv1.RoleRef{APIGroup: "rbac.authorization.k8s.io", Kind: "Role", Name: role.Name},
		Subjects:   []rbacv1.Subject{{Kind: "User", Name: user}},
	}
	if err := k8s.Create(ctx, rb); err != nil {
		t.Fatalf("create rolebinding: %v", err)
	}
	impersonatingClient := as(t, user)
	var probe corev1.ConfigMap
	deadline := time.Now().Add(10 * time.Second)
	for {
		err := impersonatingClient.Get(ctx, types.NamespacedName{Namespace: ns, Name: controller.ToolAdmissionExpectedConfigMap}, &probe)
		if err == nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("the reader cannot read the expected ConfigMap, so this test would not reach the policy read: %v", err)
		}
		time.Sleep(200 * time.Millisecond)
	}

	verifier := controller.NewToolAuthorityVerifier(impersonatingClient, gateway, ns)

	result := verifier.VerifyAuthority(ctx)
	if result.Outcome != controller.ToolAuthorityUnreadable {
		t.Errorf("outcome = %d, want ToolAuthorityUnreadable for user with no RBAC", result.Outcome)
	}
}
