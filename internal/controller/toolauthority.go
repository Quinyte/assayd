// SPDX-FileCopyrightText: 2026 Quinyte
// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"reflect"
	"sort"

	admissionv1 "k8s.io/api/admissionregistration/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// Design 30 and design 07 A8/A9: verify the EXACT effective #176 policy and binding
// assayd-gateway-backends, and PR1's assayd-tool-objects.
//
// The operator verifies:
// - The correct policyName.
// - No matchResources narrowing on the binding.
// - validationActions: [Deny].
// - The writer-validation expression matches the expected digest.
//
// The operator cannot know the rendered backendWriters, so it uses a
// chart-rendered operator flag --tool-admission-digest that contains the digest
// of the rendered validations of both policies.

const (
	// BackendsPolicyName is the admission policy that reserves Backend writes.
	BackendsPolicyName = "assayd-gateway-backends"

	// ToolObjectsPolicyName is the admission policy that reserves managed tool
	// routes and policies in the Gateway namespace.
	ToolObjectsPolicyName = "assayd-tool-objects"

	// ToolAdmissionDigestFlagName is the operator flag that holds the digest of
	// the rendered validations.
	ToolAdmissionDigestFlagName = "--tool-admission-digest"
)

// ToolAuthorityVerifierImpl verifies the admission policies and bindings.
type ToolAuthorityVerifierImpl struct {
	uncached client.Reader
	gateway  GatewayConfig

	// expectedDigest is the digest the operator was started with, from
	// --tool-admission-digest. Empty means the flag was not set.
	expectedDigest string
}

// NewToolAuthorityVerifier creates a new verifier.
func NewToolAuthorityVerifier(uncached client.Reader, gateway GatewayConfig, expectedDigest string) *ToolAuthorityVerifierImpl {
	return &ToolAuthorityVerifierImpl{
		uncached:       uncached,
		gateway:        gateway,
		expectedDigest: expectedDigest,
	}
}

// VerifyAuthority checks whether the tool admission policies and bindings are
// effective. It returns the assayd-gateway-backends binding's UID on success.
//
// Design 30 says: "verify the EXACT supported policy and EFFECTIVE binding:
// correct policyName, match scope with no matchResources narrowing (a narrowed
// Deny binding still passes a name-only check), validationActions: [Deny], and
// the writer-validation expression."
func (v *ToolAuthorityVerifierImpl) VerifyAuthority(ctx context.Context) (types.UID, bool, error) {
	// If no expectedDigest configured, we cannot verify.
	if v.expectedDigest == "" {
		return "", false, nil
	}

	// Verify assayd-gateway-backends.
	backendBinding, backendEffective, err := v.verifyPolicyAndBinding(ctx, BackendsPolicyName)
	if err != nil {
		return "", false, err
	}
	if !backendEffective {
		return "", false, nil
	}

	// Verify assayd-tool-objects.
	_, toolObjectsEffective, err := v.verifyPolicyAndBinding(ctx, ToolObjectsPolicyName)
	if err != nil {
		return "", false, err
	}
	if !toolObjectsEffective {
		return "", false, nil
	}

	// Compute digest of both policies' validations and compare.
	digest, err := v.computeValidationsDigest(ctx)
	if err != nil {
		return "", false, err
	}
	if digest != v.expectedDigest {
		return "", false, nil
	}

	return backendBinding.UID, true, nil
}

// verifyPolicyAndBinding verifies a single policy and its binding.
// Returns the binding and whether it's effective.
func (v *ToolAuthorityVerifierImpl) verifyPolicyAndBinding(ctx context.Context, policyName string) (
	*admissionv1.ValidatingAdmissionPolicyBinding, bool, error) {

	// Read the policy.
	policy := &admissionv1.ValidatingAdmissionPolicy{}
	if err := v.uncached.Get(ctx, types.NamespacedName{Name: policyName}, policy); err != nil {
		if apierrors.IsNotFound(err) {
			return nil, false, nil
		}
		if apierrors.IsForbidden(err) {
			return nil, false, err
		}
		return nil, false, err
	}

	// Read the binding.
	binding := &admissionv1.ValidatingAdmissionPolicyBinding{}
	if err := v.uncached.Get(ctx, types.NamespacedName{Name: policyName}, binding); err != nil {
		if apierrors.IsNotFound(err) {
			return nil, false, nil
		}
		if apierrors.IsForbidden(err) {
			return nil, false, err
		}
		return nil, false, err
	}

	// Verify the binding names this policy.
	if binding.Spec.PolicyName != policyName {
		return nil, false, nil
	}

	// Verify validationActions is [Deny].
	if !reflect.DeepEqual(binding.Spec.ValidationActions, []admissionv1.ValidationAction{admissionv1.Deny}) {
		return nil, false, nil
	}

	// Verify no matchResources narrowing.
	// Design 30: "match scope with no matchResources narrowing (a narrowed Deny
	// binding still passes a name-only check)".
	if binding.Spec.MatchResources != nil {
		// Check for namespaceSelector narrowing.
		if binding.Spec.MatchResources.NamespaceSelector != nil {
			if len(binding.Spec.MatchResources.NamespaceSelector.MatchLabels) > 0 ||
				len(binding.Spec.MatchResources.NamespaceSelector.MatchExpressions) > 0 {
				return nil, false, nil
			}
		}
		// Check for objectSelector narrowing.
		if binding.Spec.MatchResources.ObjectSelector != nil {
			if len(binding.Spec.MatchResources.ObjectSelector.MatchLabels) > 0 ||
				len(binding.Spec.MatchResources.ObjectSelector.MatchExpressions) > 0 {
				return nil, false, nil
			}
		}
		// Check for resourceRules narrowing.
		if len(binding.Spec.MatchResources.ResourceRules) > 0 {
			return nil, false, nil
		}
		// Check for excludeResourceRules.
		if len(binding.Spec.MatchResources.ExcludeResourceRules) > 0 {
			return nil, false, nil
		}
	}

	return binding, true, nil
}

// computeValidationsDigest computes a digest of both policies' validations.
// This is compared against the chart-rendered digest.
func (v *ToolAuthorityVerifierImpl) computeValidationsDigest(ctx context.Context) (string, error) {
	var expressions []string

	for _, policyName := range []string{BackendsPolicyName, ToolObjectsPolicyName} {
		policy := &admissionv1.ValidatingAdmissionPolicy{}
		if err := v.uncached.Get(ctx, types.NamespacedName{Name: policyName}, policy); err != nil {
			return "", err
		}
		for _, v := range policy.Spec.Validations {
			expressions = append(expressions, v.Expression)
		}
	}

	// Sort for determinism.
	sort.Strings(expressions)

	// Compute SHA-256 digest.
	h := sha256.New()
	for _, e := range expressions {
		h.Write([]byte(e))
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

// NilAuthorityVerifier is a no-op verifier for when tool admission is not configured.
type NilAuthorityVerifier struct{}

// VerifyAuthority always returns not effective for the nil verifier.
func (NilAuthorityVerifier) VerifyAuthority(ctx context.Context) (types.UID, bool, error) {
	return "", false, nil
}

// ErrToolAdmissionForbidden indicates the operator lacks permission to read the policies.
var ErrToolAdmissionForbidden = errors.New("forbidden to read tool admission policies")
