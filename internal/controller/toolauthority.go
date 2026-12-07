// SPDX-FileCopyrightText: 2026 Quinyte
// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"context"
	"encoding/json"
	"errors"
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

// AuthorityVerifyResult is the result of authority verification.
type AuthorityVerifyResult struct {
	// Outcome is the authority check outcome.
	Outcome ToolAuthorityOutcome

	// BindingUID is the UID of the effective binding (only valid when Effective).
	BindingUID types.UID
}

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
// effective. It returns a typed outcome plus the assayd-gateway-backends
// binding's UID on success.
//
// Design 30: "verify the EXACT supported policy and EFFECTIVE binding:
// correct policyName, match scope with no matchResources narrowing (a narrowed
// Deny binding still passes a name-only check), validationActions: [Deny], and
// the writer-validation expression."
func (v *ToolAuthorityVerifierImpl) VerifyAuthority(ctx context.Context) AuthorityVerifyResult {
	// Read the expected specs ConfigMap.
	expected, outcome := v.readExpectedSpecs(ctx)
	if outcome != ToolAuthorityEffective {
		return AuthorityVerifyResult{Outcome: outcome}
	}

	// Verify assayd-gateway-backends.
	backendBindingUID, outcome := v.verifyPolicyAndBinding(ctx, BackendsPolicyName, expected)
	if outcome != ToolAuthorityEffective {
		return AuthorityVerifyResult{Outcome: outcome}
	}

	// Verify assayd-tool-objects.
	_, outcome = v.verifyPolicyAndBinding(ctx, ToolObjectsPolicyName, expected)
	if outcome != ToolAuthorityEffective {
		return AuthorityVerifyResult{Outcome: outcome}
	}

	return AuthorityVerifyResult{
		Outcome:    ToolAuthorityEffective,
		BindingUID: backendBindingUID,
	}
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
// P0-2: Use DEEP EQUALITY, not subset. Normalize only known API server defaults.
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

	// P0-2: DEEP EQUALITY with normalization of known API server defaults.
	// Normalize removes fields from live that equal their default value AND
	// are absent from expected. Any extra field in live fails closed.
	normalizedPolicy := normalizePolicy(livePolicy, expectedPolicy)
	normalizedBinding := normalizeBinding(liveBinding, expectedBinding)

	if !deepEqual(expectedPolicy, normalizedPolicy) {
		return "", ToolAuthorityNotEffective
	}
	if !deepEqual(expectedBinding, normalizedBinding) {
		return "", ToolAuthorityNotEffective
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

// normalizePolicy removes API server defaults from live that are absent from expected.
// P0-2: Only normalize fields that are ABSENT from expected AND equal their default.
// Anything extra that is not a known default makes it not effective (fail closed).
func normalizePolicy(live, expected map[string]any) map[string]any {
	result := make(map[string]any)
	for k, v := range live {
		result[k] = v
	}

	// Known VAP spec defaults that the API server adds:
	// - failurePolicy: "Fail"
	// - matchPolicy: "Equivalent"
	// - auditAnnotations: [] (empty slice)
	// - matchConditions: [] (empty slice)
	// - matchConstraints.namespaceSelector: empty
	// - matchConstraints.objectSelector: empty
	// - matchConstraints.resourceRules[].scope: "*"

	if _, inExpected := expected["failurePolicy"]; !inExpected {
		if fp, ok := result["failurePolicy"].(string); ok && fp == "Fail" {
			delete(result, "failurePolicy")
		}
	}

	if _, inExpected := expected["matchPolicy"]; !inExpected {
		if mp, ok := result["matchPolicy"].(string); ok && mp == "Equivalent" {
			delete(result, "matchPolicy")
		}
	}

	if _, inExpected := expected["auditAnnotations"]; !inExpected {
		if aa, ok := result["auditAnnotations"].([]any); ok && len(aa) == 0 {
			delete(result, "auditAnnotations")
		}
	}

	if _, inExpected := expected["matchConditions"]; !inExpected {
		if mc, ok := result["matchConditions"].([]any); ok && len(mc) == 0 {
			delete(result, "matchConditions")
		}
	}

	// Normalize matchConstraints defaults.
	if mc, ok := result["matchConstraints"].(map[string]any); ok {
		expectedMC, _ := expected["matchConstraints"].(map[string]any)
		result["matchConstraints"] = normalizeMatchConstraints(mc, expectedMC)
	}

	return result
}

// normalizeMatchConstraints removes API server defaults from matchConstraints.
func normalizeMatchConstraints(live, expected map[string]any) map[string]any {
	if expected == nil {
		expected = map[string]any{}
	}
	result := make(map[string]any)
	for k, v := range live {
		result[k] = v
	}

	// Empty namespaceSelector: remove if not in expected.
	if _, inExpected := expected["namespaceSelector"]; !inExpected {
		if ns, ok := result["namespaceSelector"].(map[string]any); ok && isEmptySelector(ns) {
			delete(result, "namespaceSelector")
		}
	}

	// Empty objectSelector: remove if not in expected.
	if _, inExpected := expected["objectSelector"]; !inExpected {
		if os, ok := result["objectSelector"].(map[string]any); ok && isEmptySelector(os) {
			delete(result, "objectSelector")
		}
	}

	// matchPolicy defaults to "Equivalent": remove if not in expected.
	if _, inExpected := expected["matchPolicy"]; !inExpected {
		if mp, ok := result["matchPolicy"].(string); ok && mp == "Equivalent" {
			delete(result, "matchPolicy")
		}
	}

	// Normalize resourceRules: scope defaults to "*".
	if rules, ok := result["resourceRules"].([]any); ok {
		expectedRules, _ := expected["resourceRules"].([]any)
		result["resourceRules"] = normalizeResourceRules(rules, expectedRules)
	}

	return result
}

// normalizeResourceRules removes scope: "*" defaults from resource rules.
func normalizeResourceRules(live, expected []any) []any {
	result := make([]any, len(live))
	for i, rule := range live {
		var expectedRule map[string]any
		if i < len(expected) {
			expectedRule, _ = expected[i].(map[string]any)
		}
		if ruleMap, ok := rule.(map[string]any); ok {
			normalized := make(map[string]any)
			for k, v := range ruleMap {
				normalized[k] = v
			}
			// scope defaults to "*": remove if not in expected.
			if expectedRule == nil {
				expectedRule = map[string]any{}
			}
			if _, inExpected := expectedRule["scope"]; !inExpected {
				if scope, ok := normalized["scope"].(string); ok && scope == "*" {
					delete(normalized, "scope")
				}
			}
			result[i] = normalized
		} else {
			result[i] = rule
		}
	}
	return result
}

// normalizeBinding removes API server defaults from binding spec.
func normalizeBinding(live, expected map[string]any) map[string]any {
	result := make(map[string]any)
	for k, v := range live {
		result[k] = v
	}

	// Known VAP binding spec defaults:
	// - matchResources: empty

	if _, inExpected := expected["matchResources"]; !inExpected {
		if mr, ok := result["matchResources"].(map[string]any); ok && isEmptyMatchResources(mr) {
			delete(result, "matchResources")
		}
	}

	return result
}

// isEmptySelector checks if a label selector is empty (all fields nil or empty).
func isEmptySelector(s map[string]any) bool {
	if len(s) == 0 {
		return true
	}
	for k, v := range s {
		switch k {
		case "matchLabels":
			if m, ok := v.(map[string]any); !ok || len(m) > 0 {
				return false
			}
		case "matchExpressions":
			if a, ok := v.([]any); !ok || len(a) > 0 {
				return false
			}
		default:
			return false
		}
	}
	return true
}

// isEmptyMatchResources checks if matchResources is effectively empty.
func isEmptyMatchResources(mr map[string]any) bool {
	if len(mr) == 0 {
		return true
	}
	for k, v := range mr {
		switch k {
		case "namespaceSelector", "objectSelector":
			if s, ok := v.(map[string]any); !ok || !isEmptySelector(s) {
				return false
			}
		case "resourceRules", "excludeResourceRules":
			if a, ok := v.([]any); !ok || len(a) > 0 {
				return false
			}
		case "matchPolicy":
			if mp, ok := v.(string); !ok || mp != "Equivalent" {
				return false
			}
		default:
			return false
		}
	}
	return true
}

// deepEqual compares two maps for exact equality.
// P0-2: Both must have the same keys with the same values.
func deepEqual(expected, live map[string]any) bool {
	if len(expected) != len(live) {
		return false
	}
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
		return deepEqual(ev, lv)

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
		// JSON numbers are float64; compare with tolerance for int-like values.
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

// NilAuthorityVerifier is a no-op verifier for when tool admission is not configured.
type NilAuthorityVerifier struct{}

// VerifyAuthority always returns unconfigured for the nil verifier.
func (NilAuthorityVerifier) VerifyAuthority(ctx context.Context) AuthorityVerifyResult {
	return AuthorityVerifyResult{Outcome: ToolAuthorityUnconfigured}
}

// ErrToolAdmissionForbidden indicates the operator lacks permission to read the policies.
var ErrToolAdmissionForbidden = errors.New("forbidden to read tool admission policies")
