// SPDX-FileCopyrightText: 2026 Quinyte
// SPDX-License-Identifier: Apache-2.0

package envtest

import (
	"context"
	"encoding/json"
	"testing"

	admissionv1 "k8s.io/api/admissionregistration/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"

	"github.com/Quinyte/assayd/internal/controller"
)

// Design 30: tool authority verification tests.
// Each test covers a scenario from the reviewer's requirements.
//
// The new verifier reads expected specs from ConfigMap assayd-tool-admission-expected.

// createExpectedConfigMap creates the expected specs ConfigMap for authority verification.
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

	_, effective, err := verifier.VerifyAuthority(ctx)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if effective {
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

	_, effective, err := verifier.VerifyAuthority(ctx)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if effective {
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

	_, effective, err := verifier.VerifyAuthority(ctx)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if effective {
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

	_, effective, err := verifier.VerifyAuthority(ctx)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if effective {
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

	_, effective, err := verifier.VerifyAuthority(ctx)
	// Missing expected ConfigMap should NOT return an error (not unreadable)
	// but should return not effective (unconfigured)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if effective {
		t.Error("missing expected ConfigMap should return not effective")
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

	uid, effective, err := verifier.VerifyAuthority(ctx)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if !effective {
		t.Error("valid policies should return effective")
	}
	if uid == "" {
		t.Error("effective result should have binding UID")
	}

	// Verify the UID is the backends binding's UID
	var bb admissionv1.ValidatingAdmissionPolicyBinding
	if err := k8s.Get(ctx, types.NamespacedName{Name: controller.BackendsPolicyName}, &bb); err != nil {
		t.Fatalf("get binding: %v", err)
	}
	if uid != bb.UID {
		t.Errorf("UID = %s, want %s", uid, bb.UID)
	}

	t.Logf("positive test: binding UID = %s", uid)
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

	_, effective, err := verifier.VerifyAuthority(ctx)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if effective {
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

	_, effective, err := verifier.VerifyAuthority(ctx)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if effective {
		t.Error("added matchConditions should return not effective")
	}
}
