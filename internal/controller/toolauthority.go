// SPDX-FileCopyrightText: 2026 Quinyte
// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"

	admissionv1 "k8s.io/api/admissionregistration/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// Design 30: verify the EXACT effective #176 policy and binding
// assayd-gateway-backends, and PR1's assayd-tool-objects.
//
// The operator reads expected specs from ConfigMap assayd-tool-admission-expected
// in its namespace. The chart renders both the actual VAPs/bindings and their
// expected JSON from the SAME helpers, so the two cannot drift.

const (
	// BackendsPolicyName is the admission policy that reserves Backend writes.
	BackendsPolicyName = "assayd-gateway-backends"

	// ToolObjectsPolicyName is the admission policy that reserves managed tool
	// routes and policies in the Gateway namespace.
	ToolObjectsPolicyName = "assayd-tool-objects"

	// ToolAdmissionExpectedConfigMap is the ConfigMap holding expected specs.
	ToolAdmissionExpectedConfigMap = "assayd-tool-admission-expected"
)

// ToolAuthorityOutcome is the result of an authority check.
type ToolAuthorityOutcome int

const (
	// ToolAuthorityEffective: the authority is effective.
	ToolAuthorityEffective ToolAuthorityOutcome = iota

	// ToolAuthorityNotEffective: the authority is absent or differs from expected.
	ToolAuthorityNotEffective

	// ToolAuthorityUnreadable: a read error occurred (e.g. Forbidden).
	ToolAuthorityUnreadable

	// ToolAuthorityUnconfigured: the expected ConfigMap is absent or unparsable.
	// This blocks publication but does NOT bump epoch or enter loss.
	ToolAuthorityUnconfigured
)

// ToolAuthorityVerifierImpl verifies the admission policies and bindings.
type ToolAuthorityVerifierImpl struct {
	uncached          client.Reader
	gateway           GatewayConfig
	operatorNamespace string
}

// NewToolAuthorityVerifier creates a new verifier.
func NewToolAuthorityVerifier(uncached client.Reader, gateway GatewayConfig, operatorNamespace string) *ToolAuthorityVerifierImpl {
	return &ToolAuthorityVerifierImpl{
		uncached:          uncached,
		gateway:           gateway,
		operatorNamespace: operatorNamespace,
	}
}

// VerifyAuthority checks whether the tool admission policies and bindings are
// effective. It returns the assayd-gateway-backends binding's UID on success.
//
// Design 30: "verify the EXACT supported policy and EFFECTIVE binding:
// correct policyName, match scope with no matchResources narrowing (a narrowed
// Deny binding still passes a name-only check), validationActions: [Deny], and
// the writer-validation expression."
func (v *ToolAuthorityVerifierImpl) VerifyAuthority(ctx context.Context) (types.UID, bool, error) {
	// Read the expected specs ConfigMap.
	expected, outcome := v.readExpectedSpecs(ctx)
	if outcome != ToolAuthorityEffective {
		switch outcome {
		case ToolAuthorityUnconfigured:
			// Return no error for unconfigured - attestation runnable handles it
			return "", false, nil
		case ToolAuthorityUnreadable:
			return "", false, fmt.Errorf("failed to read expected specs ConfigMap")
		}
		return "", false, nil
	}

	// Verify assayd-gateway-backends.
	backendBindingUID, outcome := v.verifyPolicyAndBinding(ctx, BackendsPolicyName, expected)
	if outcome != ToolAuthorityEffective {
		if outcome == ToolAuthorityUnreadable {
			return "", false, fmt.Errorf("failed to read %s", BackendsPolicyName)
		}
		return "", false, nil
	}

	// Verify assayd-tool-objects.
	_, outcome = v.verifyPolicyAndBinding(ctx, ToolObjectsPolicyName, expected)
	if outcome != ToolAuthorityEffective {
		if outcome == ToolAuthorityUnreadable {
			return "", false, fmt.Errorf("failed to read %s", ToolObjectsPolicyName)
		}
		return "", false, nil
	}

	return backendBindingUID, true, nil
}

// expectedSpecs holds the parsed expected specs from the ConfigMap.
type expectedSpecs struct {
	policies map[string]map[string]any
	bindings map[string]map[string]any
}

// readExpectedSpecs reads and parses the expected specs ConfigMap.
func (v *ToolAuthorityVerifierImpl) readExpectedSpecs(ctx context.Context) (*expectedSpecs, ToolAuthorityOutcome) {
	cm := &corev1.ConfigMap{}
	key := types.NamespacedName{
		Namespace: v.operatorNamespace,
		Name:      ToolAdmissionExpectedConfigMap,
	}

	if err := v.uncached.Get(ctx, key, cm); err != nil {
		if apierrors.IsNotFound(err) {
			return nil, ToolAuthorityUnconfigured
		}
		if apierrors.IsForbidden(err) {
			return nil, ToolAuthorityUnreadable
		}
		return nil, ToolAuthorityUnreadable
	}

	specs := &expectedSpecs{
		policies: make(map[string]map[string]any),
		bindings: make(map[string]map[string]any),
	}

	// Parse each expected spec.
	policyNames := []string{BackendsPolicyName, ToolObjectsPolicyName}
	for _, name := range policyNames {
		policyKey := name + ".policy"
		bindingKey := name + ".binding"

		policyJSON, ok := cm.Data[policyKey]
		if !ok {
			return nil, ToolAuthorityUnconfigured
		}
		var policySpec map[string]any
		if err := json.Unmarshal([]byte(policyJSON), &policySpec); err != nil {
			return nil, ToolAuthorityUnconfigured
		}
		specs.policies[name] = policySpec

		bindingJSON, ok := cm.Data[bindingKey]
		if !ok {
			return nil, ToolAuthorityUnconfigured
		}
		var bindingSpec map[string]any
		if err := json.Unmarshal([]byte(bindingJSON), &bindingSpec); err != nil {
			return nil, ToolAuthorityUnconfigured
		}
		specs.bindings[name] = bindingSpec
	}

	return specs, ToolAuthorityEffective
}

// verifyPolicyAndBinding verifies a single policy and its binding.
func (v *ToolAuthorityVerifierImpl) verifyPolicyAndBinding(ctx context.Context, policyName string, expected *expectedSpecs) (
	types.UID, ToolAuthorityOutcome) {

	// Read the policy.
	policy := &admissionv1.ValidatingAdmissionPolicy{}
	if err := v.uncached.Get(ctx, types.NamespacedName{Name: policyName}, policy); err != nil {
		if apierrors.IsNotFound(err) {
			return "", ToolAuthorityNotEffective
		}
		if apierrors.IsForbidden(err) {
			return "", ToolAuthorityUnreadable
		}
		return "", ToolAuthorityUnreadable
	}

	// Read the binding.
	binding := &admissionv1.ValidatingAdmissionPolicyBinding{}
	if err := v.uncached.Get(ctx, types.NamespacedName{Name: policyName}, binding); err != nil {
		if apierrors.IsNotFound(err) {
			return "", ToolAuthorityNotEffective
		}
		if apierrors.IsForbidden(err) {
			return "", ToolAuthorityUnreadable
		}
		return "", ToolAuthorityUnreadable
	}

	// Get expected specs.
	expectedPolicy := expected.policies[policyName]
	expectedBinding := expected.bindings[policyName]

	// Convert live policy spec to map for comparison.
	livePolicy, err := policyToMap(policy)
	if err != nil {
		return "", ToolAuthorityNotEffective
	}

	// Convert live binding spec to map for comparison.
	liveBinding, err := bindingToMap(binding)
	if err != nil {
		return "", ToolAuthorityNotEffective
	}

	// SUBSET equality: every field in expected must equal the live field.
	if !isSubset(expectedPolicy, livePolicy) {
		return "", ToolAuthorityNotEffective
	}
	if !isSubset(expectedBinding, liveBinding) {
		return "", ToolAuthorityNotEffective
	}

	// Explicit narrowing refusals for binding:
	// - matchResources present means narrowing
	if binding.Spec.MatchResources != nil {
		if hasMatchResourcesNarrowing(binding.Spec.MatchResources) {
			return "", ToolAuthorityNotEffective
		}
	}

	// - validationActions must be exactly [Deny]
	if !reflect.DeepEqual(binding.Spec.ValidationActions, []admissionv1.ValidationAction{admissionv1.Deny}) {
		return "", ToolAuthorityNotEffective
	}

	// Explicit narrowing refusals for policy:
	// - matchConditions present when expected has none
	expectedMC, _ := expectedPolicy["matchConditions"]
	if len(policy.Spec.MatchConditions) > 0 && expectedMC == nil {
		return "", ToolAuthorityNotEffective
	}

	// - paramKind present when expected has none (policy-level)
	expectedPK, _ := expectedPolicy["paramKind"]
	if policy.Spec.ParamKind != nil && expectedPK == nil {
		return "", ToolAuthorityNotEffective
	}

	// - paramRef present when expected has none (binding-level)
	expectedPR, _ := expectedBinding["paramRef"]
	if binding.Spec.ParamRef != nil && expectedPR == nil {
		return "", ToolAuthorityNotEffective
	}

	// - failurePolicy differs (we keep it explicit in expected)
	expectedFP, hasFP := expectedPolicy["failurePolicy"]
	if hasFP {
		liveFP := "Fail" // default
		if policy.Spec.FailurePolicy != nil {
			liveFP = string(*policy.Spec.FailurePolicy)
		}
		if expectedFP != liveFP {
			return "", ToolAuthorityNotEffective
		}
	}

	return binding.UID, ToolAuthorityEffective
}

// policyToMap converts a policy spec to a map for comparison.
func policyToMap(policy *admissionv1.ValidatingAdmissionPolicy) (map[string]any, error) {
	// Marshal to JSON and back to get a map representation.
	data, err := json.Marshal(policy.Spec)
	if err != nil {
		return nil, err
	}
	var m map[string]any
	if err := json.Unmarshal(data, &m); err != nil {
		return nil, err
	}
	return m, nil
}

// bindingToMap converts a binding spec to a map for comparison.
func bindingToMap(binding *admissionv1.ValidatingAdmissionPolicyBinding) (map[string]any, error) {
	// Marshal to JSON and back to get a map representation.
	data, err := json.Marshal(binding.Spec)
	if err != nil {
		return nil, err
	}
	var m map[string]any
	if err := json.Unmarshal(data, &m); err != nil {
		return nil, err
	}
	return m, nil
}

// isSubset checks if every field in expected equals the corresponding field in live.
// API server defaults in live that aren't in expected are ignored.
func isSubset(expected, live map[string]any) bool {
	for k, ev := range expected {
		lv, ok := live[k]
		if !ok {
			return false
		}
		if !valuesEqual(ev, lv) {
			return false
		}
	}
	return true
}

// valuesEqual recursively compares expected and live values.
// For maps: every key in expected must equal the corresponding key in live.
// For slices: must have same length and elements at each index must be equal.
// For primitives: must be equal (with number type normalization).
func valuesEqual(expected, live any) bool {
	if expected == nil && live == nil {
		return true
	}
	if expected == nil || live == nil {
		return false
	}

	switch ev := expected.(type) {
	case map[string]any:
		lv, ok := live.(map[string]any)
		if !ok {
			return false
		}
		return isSubset(ev, lv)

	case []any:
		lv, ok := live.([]any)
		if !ok {
			return false
		}
		if len(ev) != len(lv) {
			return false
		}
		for i := range ev {
			if !valuesEqual(ev[i], lv[i]) {
				return false
			}
		}
		return true

	case float64:
		// JSON numbers are float64; compare with tolerance for int-like values
		switch lv := live.(type) {
		case float64:
			return ev == lv
		case int:
			return ev == float64(lv)
		case int64:
			return ev == float64(lv)
		}
		return false

	case string:
		lv, ok := live.(string)
		return ok && ev == lv

	case bool:
		lv, ok := live.(bool)
		return ok && ev == lv

	default:
		return reflect.DeepEqual(expected, live)
	}
}

// hasMatchResourcesNarrowing checks if matchResources contains any narrowing.
func hasMatchResourcesNarrowing(mr *admissionv1.MatchResources) bool {
	if mr.NamespaceSelector != nil {
		if len(mr.NamespaceSelector.MatchLabels) > 0 ||
			len(mr.NamespaceSelector.MatchExpressions) > 0 {
			return true
		}
	}
	if mr.ObjectSelector != nil {
		if len(mr.ObjectSelector.MatchLabels) > 0 ||
			len(mr.ObjectSelector.MatchExpressions) > 0 {
			return true
		}
	}
	if len(mr.ResourceRules) > 0 {
		return true
	}
	if len(mr.ExcludeResourceRules) > 0 {
		return true
	}
	return false
}

// NilAuthorityVerifier is a no-op verifier for when tool admission is not configured.
type NilAuthorityVerifier struct{}

// VerifyAuthority always returns not effective for the nil verifier.
func (NilAuthorityVerifier) VerifyAuthority(ctx context.Context) (types.UID, bool, error) {
	return "", false, nil
}

// ErrToolAdmissionForbidden indicates the operator lacks permission to read the policies.
var ErrToolAdmissionForbidden = errors.New("forbidden to read tool admission policies")
