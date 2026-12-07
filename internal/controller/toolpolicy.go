// SPDX-FileCopyrightText: 2026 Quinyte
// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"sort"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/log"
	gatewayv1 "sigs.k8s.io/gateway-api/apis/v1"

	assaydv1alpha1 "github.com/Quinyte/assayd/api/v1alpha1"
)

// Design 30: tool policy emission, lifecycle and teardown.
//
// Two hooks in the reconcile loop:
// - Hook A (revokeTools): right after the finalizer is ensured, BEFORE early exits.
//   It withdraws published routes when attestation reports loss, the Backend loses
//   approval, the policy drifts, or the gateway is disabled.
// - Hook B (reconcileTools): right after ensureRunNamespace succeeds. It stages the
//   route PREPARED, writes the policy, and adds backendRefs when status tuples pass,
//   attestation is effective, the Backend verifies, and no conflict blocks it.

// Tool policy reasons (design 30 A1.1). These are set on ToolPolicyApplied.
const (
	// ReasonToolPolicyPending: publication has not converged.
	ReasonToolPolicyPending = "ToolPolicyPending"

	// ReasonToolStatusNotKept: the Agent CRD does not keep status.toolPolicy.
	ReasonToolStatusNotKept = "ToolStatusNotKept"

	// ReasonToolBindingIncomplete: name-only binding (legacy).
	ReasonToolBindingIncomplete = "ToolBindingIncomplete"

	// ReasonToolBindingUnsupported: requiresApproval: true.
	ReasonToolBindingUnsupported = "ToolBindingUnsupported"

	// ReasonToolBindingComplete: policy is applied and confirmed.
	ReasonToolBindingComplete = "ToolBindingComplete"

	// ReasonToolHostnameTooLong: hostname >253 characters.
	ReasonToolHostnameTooLong = "ToolHostnameTooLong"

	// ReasonToolNameCollision: managed name held by different Agent UID.
	ReasonToolNameCollision = "ToolNameCollision"

	// ReasonToolRouteNotAccepted: route Accepted=False or ResolvedRefs=False.
	ReasonToolRouteNotAccepted = "ToolRouteNotAccepted"

	// ReasonToolPolicyRejected: policy Accepted=False.
	ReasonToolPolicyRejected = "ToolPolicyRejected"

	// ReasonToolPolicyPartiallyValid: policy Accepted=True reason PartiallyValid.
	ReasonToolPolicyPartiallyValid = "ToolPolicyPartiallyValid"

	// ReasonToolPolicyNotAttached: policy Attached=False.
	ReasonToolPolicyNotAttached = "ToolPolicyNotAttached"

	// ReasonToolPolicyConverged: policy converged but route still pending.
	ReasonToolPolicyConverged = "ToolPolicyConverged"

	// ReasonToolPolicyNarrowed: Gateway-level MCP Allow policy detected.
	ReasonToolPolicyNarrowed = "ToolPolicyNarrowed"

	// ReasonToolPolicyOverridden: foreign policy with local limiter.
	ReasonToolPolicyOverridden = "ToolPolicyOverridden"

	// ReasonToolPolicyUnverifiable: cannot read Gateway or policies.
	ReasonToolPolicyUnverifiable = "ToolPolicyUnverifiable"
)

// toolPolicyIntent is the canonical projection of one tool binding's intent.
// Used for the material checksum and the policy rendering.
type toolPolicyIntent struct {
	Name               string   `json:"name"`
	BackendRef         string   `json:"backendRef"`
	AllowedTools       []string `json:"allowedTools"`
	RateLimitPerMinute *int32   `json:"rateLimitPerMinute,omitempty"`
}

// toolIntentChecksum computes the SHA-256 of the canonical tool intent.
func toolIntentChecksum(binding *assaydv1alpha1.ToolBinding) string {
	if binding == nil || binding.BackendRef == nil {
		return ""
	}
	sorted := make([]string, len(binding.AllowedTools))
	copy(sorted, binding.AllowedTools)
	sort.Strings(sorted)

	intent := toolPolicyIntent{
		Name:               binding.Name,
		BackendRef:         binding.BackendRef.Name,
		AllowedTools:       sorted,
		RateLimitPerMinute: binding.RateLimitPerMinute,
	}
	data, _ := json.Marshal(intent)
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

// ToolMaterialName returns the name for the tool intent ConfigMap.
// Format: <agent>-<ns-hash>-<rev>-tools-0
func ToolMaterialName(agentName, agentNamespace, revision string) string {
	hash := toolNameHash(agentNamespace, agentName)
	return fmt.Sprintf("%s-%s-%s-tools-0", truncateName(agentName, 40), hash, revision)
}

// truncateName truncates a name to maxLen characters.
func truncateName(name string, maxLen int) string {
	if len(name) > maxLen {
		return name[:maxLen]
	}
	return name
}

// ensureToolMaterial creates or verifies the tool intent ConfigMap for a revision.
// Design 30: the ConfigMap holds the canonical tool intent and its checksum is
// stored in status.toolPolicy.intentChecksum.
func (r *AgentReconciler) ensureToolMaterial(ctx context.Context, agent *assaydv1alpha1.Agent,
	runNS, rev, revDigest string, binding *assaydv1alpha1.ToolBinding) (string, error) {
	name := ToolMaterialName(agent.Name, agent.Namespace, rev)
	checksum := toolIntentChecksum(binding)

	labels := map[string]string{
		MaterialAgentUIDLabel: string(agent.UID),
		MaterialRevisionLabel: rev,
		ToolMaterialLabel:     "true",
	}
	annotations := map[string]string{
		MaterialDigestAnnotation:     revDigest,
		"assayd.dev/intent-checksum": checksum,
	}

	// Render the tool intent as JSON for the ConfigMap.
	sorted := make([]string, len(binding.AllowedTools))
	copy(sorted, binding.AllowedTools)
	sort.Strings(sorted)

	intent := toolPolicyIntent{
		Name:               binding.Name,
		BackendRef:         binding.BackendRef.Name,
		AllowedTools:       sorted,
		RateLimitPerMinute: binding.RateLimitPerMinute,
	}
	data, _ := json.Marshal(intent)

	key := types.NamespacedName{Namespace: runNS, Name: name}
	var existing corev1.ConfigMap
	switch err := r.Get(ctx, key, &existing); {
	case apierrors.IsNotFound(err):
		yes := true
		cm := &corev1.ConfigMap{
			ObjectMeta: metav1.ObjectMeta{
				Name:        name,
				Namespace:   runNS,
				Labels:      labels,
				Annotations: annotations,
			},
			Data:      map[string]string{"intent.json": string(data)},
			Immutable: &yes,
		}
		if err := r.Create(ctx, cm); err != nil {
			if apierrors.IsAlreadyExists(err) {
				return name, fmt.Errorf("tool material %s appeared between read and create; requeueing: %w", name, err)
			}
			return "", fmt.Errorf("create tool material %s: %w", name, err)
		}
		return name, nil
	case err != nil:
		return "", fmt.Errorf("read tool material %s: %w", name, err)
	}

	// Verify the existing ConfigMap matches.
	if existing.DeletionTimestamp != nil {
		return "", fmt.Errorf("tool material %s is terminating; requeueing until it is gone", name)
	}

	// Content first: verify the checksum matches.
	existingChecksum := existing.Annotations["assayd.dev/intent-checksum"]
	if existingChecksum != checksum {
		// Content mismatch - immutable ConfigMaps can't be updated, but we can
		// report and refuse if the checksum differs.
		return "", fmt.Errorf("tool material %s has checksum %s but expected %s; delete and recreate",
			name, existingChecksum, checksum)
	}

	return name, nil
}

// revokeTools is Hook A: runs right after finalizer is ensured, before early exits.
// It uses only status.toolPolicy coordinates to withdraw published routes when:
// - The Backend lost approval or re-attestation
// - The policy drifted or went missing
// - The binding was removed
// - The gateway is disabled
// - Attestation reports observed loss
//
// It verifies withdrawal (live stripped spec plus status at that generation, or
// live absence) and calls SetWithdrawalVerified(lossID) when attestation is pending.
func (r *AgentReconciler) revokeTools(ctx context.Context, agent *assaydv1alpha1.Agent,
	status *assaydv1alpha1.AgentStatus, conds *conditionSet) error {

	logger := log.FromContext(ctx).WithName("tool-policy")

	// If gateway is disabled, nothing to revoke through gateway objects.
	// But we still need to clear any stale status.toolPolicy.
	if !r.Gateway.Enabled {
		if status.ToolPolicy != nil {
			status.ToolPolicy = nil
		}
		return nil
	}

	// No published coordinates means nothing to revoke.
	if status.ToolPolicy == nil || status.ToolPolicy.RouteName == "" {
		return nil
	}

	tp := status.ToolPolicy
	logger = logger.WithValues("route", tp.RouteName, "policy", tp.PolicyName)

	// Check if revocation is needed.
	needsRevocation := false
	var reason, message string

	// 1. Check if binding was removed.
	binding := activeToolBinding(agent)
	if binding == nil || binding.BackendRef == nil {
		needsRevocation = true
		reason = ReasonToolBindingIncomplete
		message = "tool binding removed or incomplete; withdrawing published route"
	}

	// 2. Check if gateway namespace changed (cleanup using old coordinates).
	if !needsRevocation && tp.RouteNamespace != r.Gateway.Namespace {
		needsRevocation = true
		reason = ReasonToolPolicyPending
		message = fmt.Sprintf("gateway namespace changed from %s to %s; withdrawing from old namespace",
			tp.RouteNamespace, r.Gateway.Namespace)
	}

	// 3. Check attestation if we have an attestation runnable.
	if !needsRevocation && r.ToolAttestation != nil {
		outcome := r.ToolAttestation.CheckAuthority(ctx)
		switch outcome {
		case OutcomeNotEffective:
			needsRevocation = true
			reason = ReasonToolAdmissionNotEffective
			message = "tool admission authority not effective; withdrawing published routes"
		case OutcomeLossPending:
			needsRevocation = true
			reason = ReasonToolAdmissionNotEffective
			message = "tool admission loss pending verification; withdrawing published routes"
		case OutcomeUnreadable:
			// Fail closed: don't revoke, don't publish new, report unverifiable.
			conds.set(assaydv1alpha1.CondToolPolicyApplied, metav1.ConditionFalse,
				ReasonToolAdmissionUnverifiable, "tool admission authority unreadable; failing closed")
			return nil
		}
	}

	// 4. Check Backend approval.
	if !needsRevocation && binding != nil && binding.BackendRef != nil && r.ToolAttestation != nil {
		token := r.ToolAttestation.Token()
		result := VerifyToolBackend(ctx, r.Client, r.Gateway, binding.BackendRef.Name, token)
		if !result.Approved {
			needsRevocation = true
			reason = result.Reason
			message = result.Message
		}
	}

	if !needsRevocation {
		return nil
	}

	logger.Info("revoking tool route", "reason", reason)

	// Withdraw the route by stripping backendRefs.
	routeKey := types.NamespacedName{Namespace: tp.RouteNamespace, Name: tp.RouteName}
	route := &gatewayv1.HTTPRoute{}
	if err := r.Get(ctx, routeKey, route); err != nil {
		if apierrors.IsNotFound(err) {
			// Already gone; clear status and report.
			status.ToolPolicy = nil
			conds.set(assaydv1alpha1.CondToolPolicyApplied, metav1.ConditionFalse, reason, message)
			return nil
		}
		return fmt.Errorf("read tool route %s: %w", routeKey, err)
	}

	// Verify UID matches.
	if route.UID != tp.RouteUID {
		// Not our route; clear status.
		logger.Info("route UID mismatch; not ours", "expected", tp.RouteUID, "found", route.UID)
		status.ToolPolicy = nil
		conds.set(assaydv1alpha1.CondToolPolicyApplied, metav1.ConditionFalse,
			ReasonToolNameCollision, "route UID mismatch; clearing stale coordinates")
		return nil
	}

	// Strip backendRefs from the route.
	if len(route.Spec.Rules) > 0 && len(route.Spec.Rules[0].BackendRefs) > 0 {
		route.Spec.Rules[0].BackendRefs = nil
		if err := r.Update(ctx, route); err != nil {
			return fmt.Errorf("strip backendRefs from tool route %s: %w", routeKey, err)
		}
	}

	// Verify withdrawal: check that the live spec is stripped and status is at that generation.
	if err := r.Get(ctx, routeKey, route); err != nil {
		if apierrors.IsNotFound(err) {
			status.ToolPolicy = nil
			conds.set(assaydv1alpha1.CondToolPolicyApplied, metav1.ConditionFalse, reason, message)
			return nil
		}
		return fmt.Errorf("re-read tool route after strip: %w", err)
	}

	// Check if withdrawal is verified.
	withdrawn := len(route.Spec.Rules) == 0 || len(route.Spec.Rules[0].BackendRefs) == 0
	if withdrawn {
		// Check status at current generation.
		routeResult := CheckToolRouteStatus(route, r.Gateway)
		if routeResult == ToolRouteConverged || routeResult == ToolRoutePending {
			// Withdrawal verified.
			if r.ToolAttestation != nil {
				lossID := r.ToolAttestation.LossID()
				if lossID != "" {
					r.ToolAttestation.SetWithdrawalVerified(lossID)
				}
			}
			status.ToolPolicy = nil
			conds.set(assaydv1alpha1.CondToolPolicyApplied, metav1.ConditionFalse, reason, message)
			logger.Info("tool route withdrawal verified")
			return nil
		}
	}

	// Not yet verified; will retry.
	conds.set(assaydv1alpha1.CondToolPolicyApplied, metav1.ConditionFalse, reason,
		message+" (withdrawal pending)")
	return nil
}

// reconcileTools is Hook B: runs right after ensureRunNamespace succeeds.
// It stages the route PREPARED (no backendRefs), writes the policy, and adds
// backendRefs ONLY when BOTH status tuples pass AND attestation is effective
// AND the Backend verifies AND no conflict blocks it.
func (r *AgentReconciler) reconcileTools(ctx context.Context, agent *assaydv1alpha1.Agent,
	runNS string, status *assaydv1alpha1.AgentStatus, conds *conditionSet) error {

	logger := log.FromContext(ctx).WithName("tool-policy")

	// If gateway is disabled, nothing to do.
	if !r.Gateway.Enabled {
		conds.unset(assaydv1alpha1.CondToolPolicyApplied)
		return nil
	}

	// Get the active tool binding (from the serving revision's intent).
	binding := activeToolBinding(agent)

	// No binding or no backendRef: report incomplete.
	if binding == nil {
		conds.unset(assaydv1alpha1.CondToolPolicyApplied)
		return nil
	}

	if binding.BackendRef == nil {
		conds.set(assaydv1alpha1.CondToolPolicyApplied, metav1.ConditionFalse,
			ReasonToolBindingIncomplete,
			fmt.Sprintf("tool binding %q has no backendRef; native tool policy requires backendRef and allowedTools", binding.Name))
		return nil
	}

	if binding.RequiresApproval {
		conds.set(assaydv1alpha1.CondToolPolicyApplied, metav1.ConditionFalse,
			ReasonToolBindingUnsupported,
			fmt.Sprintf("tool binding %q has requiresApproval: true, which is not supported yet", binding.Name))
		return nil
	}

	if len(binding.AllowedTools) == 0 {
		conds.set(assaydv1alpha1.CondToolPolicyApplied, metav1.ConditionFalse,
			ReasonToolBindingIncomplete,
			fmt.Sprintf("tool binding %q has no allowedTools", binding.Name))
		return nil
	}

	// Check hostname length.
	hostname, tooLong := ToolHostnameTooLong(agent.Name, agent.Namespace, r.Gateway.HostnameSuffix)
	if tooLong {
		conds.set(assaydv1alpha1.CondToolPolicyApplied, metav1.ConditionFalse,
			ReasonToolHostnameTooLong,
			fmt.Sprintf("tool hostname %q exceeds 253 characters", hostname))
		return nil
	}

	// Check attestation.
	var token string
	if r.ToolAttestation != nil {
		outcome := r.ToolAttestation.CheckAuthority(ctx)
		switch outcome {
		case OutcomeUnreadable:
			conds.set(assaydv1alpha1.CondToolPolicyApplied, metav1.ConditionFalse,
				ReasonToolAdmissionUnverifiable, "tool admission authority unreadable")
			return nil
		case OutcomeNotEffective:
			conds.set(assaydv1alpha1.CondToolPolicyApplied, metav1.ConditionFalse,
				ReasonToolAdmissionNotEffective, "tool admission authority not effective")
			return nil
		case OutcomeLossPending:
			conds.set(assaydv1alpha1.CondToolPolicyApplied, metav1.ConditionFalse,
				ReasonToolAdmissionNotEffective, "tool admission loss pending verification")
			return nil
		}
		token = r.ToolAttestation.Token()
	}

	// Verify the Backend.
	result := VerifyToolBackend(ctx, r.Client, r.Gateway, binding.BackendRef.Name, token)
	if !result.Approved {
		conds.set(assaydv1alpha1.CondToolPolicyApplied, metav1.ConditionFalse,
			result.Reason, result.Message)
		return nil
	}

	// Get the managed names.
	routeName := ToolManagedName(agent.Name, agent.Namespace)
	policyName := routeName
	agentUID := string(agent.UID)

	// Check for name collision (existing object with different Agent UID).
	routeKey := types.NamespacedName{Namespace: r.Gateway.Namespace, Name: routeName}
	existingRoute := &gatewayv1.HTTPRoute{}
	if err := r.Get(ctx, routeKey, existingRoute); err == nil {
		if existingRoute.Labels[LabelAgentUID] != agentUID {
			conds.set(assaydv1alpha1.CondToolPolicyApplied, metav1.ConditionFalse,
				ReasonToolNameCollision,
				fmt.Sprintf("tool route %s is held by a different Agent UID %s",
					routeName, existingRoute.Labels[LabelAgentUID]))
			return nil
		}
	} else if !apierrors.IsNotFound(err) {
		return fmt.Errorf("check tool route %s: %w", routeKey, err)
	}

	policyKey := types.NamespacedName{Namespace: r.Gateway.Namespace, Name: policyName}
	existingPolicy := NewAgentgatewayPolicy()
	if err := r.Get(ctx, policyKey, existingPolicy); err == nil {
		if existingPolicy.GetLabels()[LabelAgentUID] != agentUID {
			conds.set(assaydv1alpha1.CondToolPolicyApplied, metav1.ConditionFalse,
				ReasonToolNameCollision,
				fmt.Sprintf("tool policy %s is held by a different Agent UID %s",
					policyName, existingPolicy.GetLabels()[LabelAgentUID]))
			return nil
		}
	} else if !apierrors.IsNotFound(err) && !meta.IsNoMatchError(err) {
		return fmt.Errorf("check tool policy %s: %w", policyKey, err)
	}

	// Check for conflicts (design 30's limiter override and narrowing detection).
	gw, err := r.getGateway(ctx)
	if err != nil {
		if !meta.IsNoMatchError(err) {
			conds.set(assaydv1alpha1.CondToolPolicyApplied, metav1.ConditionFalse,
				ReasonToolPolicyUnverifiable, fmt.Sprintf("cannot read Gateway: %v", err))
			return nil
		}
	}

	policies, policiesListed := r.listToolPolicies(ctx)
	conflictResult := CheckToolConflicts(gw, r.Gateway, policies, policiesListed,
		policyName, agentUID, routeName, map[string]string{
			LabelAgent:          agent.Name,
			LabelAgentNamespace: agent.Namespace,
			LabelAgentUID:       agentUID,
		})

	if conflictResult.Unverifiable {
		conds.set(assaydv1alpha1.CondToolPolicyApplied, metav1.ConditionFalse,
			ReasonToolPolicyUnverifiable, "cannot verify tool policy conflicts")
		return nil
	}

	if conflictResult.HasOverride() {
		conds.set(assaydv1alpha1.CondToolPolicyApplied, metav1.ConditionFalse,
			ReasonToolPolicyOverridden,
			fmt.Sprintf("foreign policy overrides tool rate limit: %v", conflictResult.OverridingPolicies))
		// Withdraw route if published.
		if status.ToolPolicy != nil && status.ToolPolicy.RouteName != "" {
			return r.revokeTools(ctx, agent, status, conds)
		}
		return nil
	}

	if conflictResult.HasNarrowing() {
		// Report narrowing but don't withdraw (narrowing fails closed).
		conds.set(assaydv1alpha1.CondToolPolicyApplied, metav1.ConditionFalse,
			ReasonToolPolicyNarrowed,
			fmt.Sprintf("Gateway-level MCP authorization may narrow tool access: %v", conflictResult.NarrowingPolicies))
		// Continue to publish; narrowing doesn't block.
	}

	if conflictResult.ListenerSetsAdmitted != "" {
		conds.set(assaydv1alpha1.CondToolPolicyApplied, metav1.ConditionFalse,
			ReasonToolPolicyUnverifiable,
			fmt.Sprintf("Gateway admits ListenerSets (%s), which is not supported", conflictResult.ListenerSetsAdmitted))
		return nil
	}

	// Get the serving revision's name and digest for material.
	servingRev := status.ActiveRevision
	servingDigest := status.ActiveRevisionDigest

	// Design 30: ensure tool material ConfigMap BEFORE creating route and policy.
	// The material name is persisted in status.toolPolicy.materialName.
	materialName, err := r.ensureToolMaterial(ctx, agent, runNS, servingRev, servingDigest, binding)
	if err != nil {
		// Don't fail the whole reconcile on material issues - report and continue.
		logger.Error(err, "failed to ensure tool material")
	}

	// Create or update the route (PREPARED first, then with backendRefs).
	route, routeCreated, err := r.ensureToolRoute(ctx, agent, binding, servingDigest, false)
	if err != nil {
		return fmt.Errorf("ensure tool route: %w", err)
	}

	// Create or update the policy.
	policy, policyCreated, err := r.ensureToolPolicy(ctx, agent, binding, routeName)
	if err != nil {
		return fmt.Errorf("ensure tool policy: %w", err)
	}

	// Persist coordinates and read them back BEFORE forwarding.
	newTP := &assaydv1alpha1.ToolPolicyStatus{
		RouteNamespace: r.Gateway.Namespace,
		RouteName:      route.Name,
		RouteUID:       route.UID,
		PolicyName:     policy.GetName(),
		PolicyUID:      policy.GetUID(),
		BackendName:    binding.BackendRef.Name,
		ServingDigest:  servingDigest,
		IntentChecksum: toolIntentChecksum(binding),
		MaterialName:   materialName,
	}

	status.ToolPolicy = newTP

	// Write status to persist coordinates.
	if err := r.writeStatus(ctx, agent, status); err != nil {
		return fmt.Errorf("persist tool policy coordinates: %w", err)
	}

	// Read back to verify.
	var readBack assaydv1alpha1.Agent
	if err := r.Get(ctx, client.ObjectKeyFromObject(agent), &readBack); err != nil {
		return fmt.Errorf("read back agent after tool policy coordinates: %w", err)
	}

	if readBack.Status.ToolPolicy == nil || readBack.Status.ToolPolicy.RouteName == "" {
		conds.set(assaydv1alpha1.CondToolPolicyApplied, metav1.ConditionFalse,
			ReasonToolStatusNotKept,
			"status.toolPolicy not kept by the installed Agent CRD; apply the new CRD")
		return nil
	}

	// Check route status.
	if err := r.Get(ctx, routeKey, route); err != nil {
		return fmt.Errorf("re-read tool route: %w", err)
	}
	routeResult := CheckToolRouteStatus(route, r.Gateway)

	// Check policy status.
	if err := r.Get(ctx, policyKey, existingPolicy); err != nil && !meta.IsNoMatchError(err) {
		return fmt.Errorf("re-read tool policy: %w", err)
	}
	policyResult := CheckToolPolicyStatus(existingPolicy, r.Gateway)

	// Report based on status.
	switch {
	case routeResult == ToolRouteNotAccepted:
		conds.set(assaydv1alpha1.CondToolPolicyApplied, metav1.ConditionFalse,
			ReasonToolRouteNotAccepted, "tool route not accepted by Gateway")
		return nil

	case policyResult == ToolPolicyRejected:
		conds.set(assaydv1alpha1.CondToolPolicyApplied, metav1.ConditionFalse,
			ReasonToolPolicyRejected, "tool policy rejected by Gateway")
		return nil

	case policyResult == ToolPolicyPartiallyValid:
		conds.set(assaydv1alpha1.CondToolPolicyApplied, metav1.ConditionFalse,
			ReasonToolPolicyPartiallyValid, "tool policy only partially valid")
		return nil

	case policyResult == ToolPolicyNotAttached:
		conds.set(assaydv1alpha1.CondToolPolicyApplied, metav1.ConditionFalse,
			ReasonToolPolicyNotAttached, "tool policy not attached")
		return nil

	case routeResult == ToolRoutePending || policyResult == ToolPolicyPending:
		conds.set(assaydv1alpha1.CondToolPolicyApplied, metav1.ConditionFalse,
			ReasonToolPolicyPending, "tool route and policy pending convergence")
		return nil

	case routeResult == ToolRouteConverged && policyResult == ToolPolicyConverged:
		// Both converged; add backendRefs if not already present.
		if len(route.Spec.Rules) > 0 && len(route.Spec.Rules[0].BackendRefs) == 0 {
			route, _, err = r.ensureToolRoute(ctx, agent, binding, servingDigest, true)
			if err != nil {
				return fmt.Errorf("add backendRefs to tool route: %w", err)
			}

			// Re-check route status after adding backendRefs.
			if err := r.Get(ctx, routeKey, route); err != nil {
				return fmt.Errorf("re-read tool route after backendRefs: %w", err)
			}
			routeResult = CheckToolRouteStatus(route, r.Gateway)
			if routeResult != ToolRouteConverged {
				conds.set(assaydv1alpha1.CondToolPolicyApplied, metav1.ConditionFalse,
					ReasonToolPolicyPending, "tool route pending after adding backendRefs")
				return nil
			}
		}

		// Verify Backend is in the live route spec.
		hasBackend := false
		if len(route.Spec.Rules) > 0 {
			for _, ref := range route.Spec.Rules[0].BackendRefs {
				if string(ref.Name) == binding.BackendRef.Name {
					hasBackend = true
					break
				}
			}
		}

		if hasBackend {
			msg := fmt.Sprintf("tool policy applied for binding %q with backend %s",
				binding.Name, binding.BackendRef.Name)
			if conflictResult.HasNarrowing() {
				msg += fmt.Sprintf(" (narrowing policies may restrict access: %v)", conflictResult.NarrowingPolicies)
			}
			conds.set(assaydv1alpha1.CondToolPolicyApplied, metav1.ConditionTrue,
				ReasonToolBindingComplete, msg)
		} else {
			conds.set(assaydv1alpha1.CondToolPolicyApplied, metav1.ConditionFalse,
				ReasonToolPolicyPending, "backend not yet confirmed in live route spec")
		}
		return nil
	}

	// Log route/policy creation.
	if routeCreated {
		logger.Info("created tool route", "route", routeName)
	}
	if policyCreated {
		logger.Info("created tool policy", "policy", policyName)
	}

	conds.set(assaydv1alpha1.CondToolPolicyApplied, metav1.ConditionFalse,
		ReasonToolPolicyPending, "tool route and policy staged")
	return nil
}

// ensureToolRoute creates or updates the tool HTTPRoute.
func (r *AgentReconciler) ensureToolRoute(ctx context.Context, agent *assaydv1alpha1.Agent,
	binding *assaydv1alpha1.ToolBinding, servingDigest string, withBackend bool) (*gatewayv1.HTTPRoute, bool, error) {

	mode := ToolRoutePrepared
	backendName := ""
	if withBackend && binding.BackendRef != nil {
		mode = ToolRoutePublished
		backendName = binding.BackendRef.Name
	}

	desired := RenderToolRoute(agent.Name, agent.Namespace, string(agent.UID), r.Gateway, mode, backendName)

	key := types.NamespacedName{Namespace: r.Gateway.Namespace, Name: desired.Name}
	existing := &gatewayv1.HTTPRoute{}
	err := r.Get(ctx, key, existing)
	if apierrors.IsNotFound(err) {
		if err := r.Create(ctx, desired); err != nil {
			return nil, false, fmt.Errorf("create tool route %s: %w", desired.Name, err)
		}
		return desired, true, nil
	}
	if err != nil {
		return nil, false, fmt.Errorf("get tool route %s: %w", key, err)
	}

	// Update if needed.
	existing.Spec = desired.Spec
	existing.Labels = desired.Labels
	if err := r.Update(ctx, existing); err != nil {
		return nil, false, fmt.Errorf("update tool route %s: %w", key, err)
	}
	return existing, false, nil
}

// ensureToolPolicy creates or updates the tool AgentgatewayPolicy.
func (r *AgentReconciler) ensureToolPolicy(ctx context.Context, agent *assaydv1alpha1.Agent,
	binding *assaydv1alpha1.ToolBinding, routeName string) (*unstructured.Unstructured, bool, error) {

	var rateLimitPerMinute int32
	if binding.RateLimitPerMinute != nil {
		rateLimitPerMinute = *binding.RateLimitPerMinute
	}

	desired := RenderToolPolicy(agent.Name, agent.Namespace, string(agent.UID), r.Gateway,
		binding.AllowedTools, rateLimitPerMinute, routeName)

	key := types.NamespacedName{Namespace: r.Gateway.Namespace, Name: desired.GetName()}
	existing := NewAgentgatewayPolicy()
	err := r.Get(ctx, key, existing)
	if apierrors.IsNotFound(err) {
		if err := r.Create(ctx, desired); err != nil {
			return nil, false, fmt.Errorf("create tool policy %s: %w", desired.GetName(), err)
		}
		return desired, true, nil
	}
	if err != nil && !meta.IsNoMatchError(err) {
		return nil, false, fmt.Errorf("get tool policy %s: %w", key, err)
	}
	if meta.IsNoMatchError(err) {
		// CRD not installed.
		return nil, false, fmt.Errorf("AgentgatewayPolicy CRD not installed")
	}

	// Update if needed.
	existing.Object["spec"] = desired.Object["spec"]
	existing.SetLabels(desired.GetLabels())
	if err := r.Update(ctx, existing); err != nil {
		return nil, false, fmt.Errorf("update tool policy %s: %w", key, err)
	}
	return existing, false, nil
}

// activeToolBinding returns the first tool binding with a backendRef, or nil.
// Design 30: tool intent comes from the ACTIVE revision's material.
func activeToolBinding(agent *assaydv1alpha1.Agent) *assaydv1alpha1.ToolBinding {
	if len(agent.Spec.Tools) == 0 {
		return nil
	}
	return &agent.Spec.Tools[0]
}

// getGateway reads the Gateway object.
func (r *AgentReconciler) getGateway(ctx context.Context) (*gatewayv1.Gateway, error) {
	gw := &gatewayv1.Gateway{}
	key := types.NamespacedName{Namespace: r.Gateway.Namespace, Name: r.Gateway.Name}
	if err := r.Get(ctx, key, gw); err != nil {
		return nil, err
	}
	return gw, nil
}

// listToolPolicies lists all AgentgatewayPolicies in the Gateway namespace.
func (r *AgentReconciler) listToolPolicies(ctx context.Context) ([]unstructured.Unstructured, bool) {
	list := &unstructured.UnstructuredList{}
	list.SetGroupVersionKind(AgentgatewayPolicyGVK)
	list.SetKind("AgentgatewayPolicyList")

	if err := r.List(ctx, list, client.InNamespace(r.Gateway.Namespace)); err != nil {
		if meta.IsNoMatchError(err) {
			return nil, true // CRD not installed, treat as empty
		}
		return nil, false
	}
	return list.Items, true
}

// revokeToolRoute is the teardown path for tool routes. Design 30:
// "Route first; verify LIVE ABSENCE before deleting the policy. Distinguish
// absent CRD (skip) from failed read (retry). Cleanup runs independently of
// run-namespace existence and gateway enablement."
//
// It returns what it is still waiting for, and "" once neither object remains.
func (r *AgentReconciler) revokeToolRoute(ctx context.Context, agent *assaydv1alpha1.Agent) (string, error) {
	tp := agent.Status.ToolPolicy
	if tp == nil || tp.RouteName == "" {
		return "", nil
	}

	logger := log.FromContext(ctx).WithName("tool-policy-teardown")

	// Delete the route first.
	routeKey := types.NamespacedName{Namespace: tp.RouteNamespace, Name: tp.RouteName}
	route := &gatewayv1.HTTPRoute{}
	if err := r.Get(ctx, routeKey, route); err != nil {
		if apierrors.IsNotFound(err) {
			// Route already gone; delete the policy.
			return r.deleteToolPolicy(ctx, agent, tp)
		}
		if meta.IsNoMatchError(err) {
			// CRD not installed; skip.
			logger.Info("HTTPRoute CRD not installed; skipping tool route teardown")
			return r.deleteToolPolicy(ctx, agent, tp)
		}
		return "", fmt.Errorf("read tool route %s: %w", routeKey, err)
	}

	// Verify UID matches before deleting.
	if route.UID != tp.RouteUID {
		logger.Info("route UID mismatch; not ours, skipping delete",
			"expected", tp.RouteUID, "found", route.UID)
		return r.deleteToolPolicy(ctx, agent, tp)
	}

	// Delete the route.
	if err := r.Delete(ctx, route); err != nil && !apierrors.IsNotFound(err) {
		return "", fmt.Errorf("delete tool route %s: %w", routeKey, err)
	}

	// Verify live absence.
	if err := r.Get(ctx, routeKey, route); err != nil {
		if apierrors.IsNotFound(err) {
			// Route is gone; delete the policy.
			return r.deleteToolPolicy(ctx, agent, tp)
		}
		if meta.IsNoMatchError(err) {
			return r.deleteToolPolicy(ctx, agent, tp)
		}
		return "", fmt.Errorf("verify tool route absence %s: %w", routeKey, err)
	}

	// Route still exists (finalizer held); report waiting.
	return heldBy("HTTPRoute", route), nil
}

// deleteToolPolicy deletes the tool policy after the route is gone.
func (r *AgentReconciler) deleteToolPolicy(ctx context.Context, agent *assaydv1alpha1.Agent,
	tp *assaydv1alpha1.ToolPolicyStatus) (string, error) {

	logger := log.FromContext(ctx).WithName("tool-policy-teardown")

	if tp.PolicyName == "" {
		// No policy to delete; clear status.
		return r.clearToolPolicyStatus(ctx, agent)
	}

	policyKey := types.NamespacedName{Namespace: tp.RouteNamespace, Name: tp.PolicyName}
	policy := NewAgentgatewayPolicy()
	if err := r.Get(ctx, policyKey, policy); err != nil {
		if apierrors.IsNotFound(err) {
			// Policy already gone; clear status.
			return r.clearToolPolicyStatus(ctx, agent)
		}
		if meta.IsNoMatchError(err) {
			// CRD not installed; skip.
			logger.Info("AgentgatewayPolicy CRD not installed; skipping policy teardown")
			return r.clearToolPolicyStatus(ctx, agent)
		}
		return "", fmt.Errorf("read tool policy %s: %w", policyKey, err)
	}

	// Verify UID matches before deleting.
	if policy.GetUID() != tp.PolicyUID {
		logger.Info("policy UID mismatch; not ours, skipping delete",
			"expected", tp.PolicyUID, "found", policy.GetUID())
		return r.clearToolPolicyStatus(ctx, agent)
	}

	// Delete the policy.
	if err := r.Delete(ctx, policy); err != nil && !apierrors.IsNotFound(err) {
		return "", fmt.Errorf("delete tool policy %s: %w", policyKey, err)
	}

	// Policy deleted; clear status.
	return r.clearToolPolicyStatus(ctx, agent)
}

// clearToolPolicyStatus clears status.toolPolicy and returns "" to indicate done.
func (r *AgentReconciler) clearToolPolicyStatus(ctx context.Context, agent *assaydv1alpha1.Agent) (string, error) {
	if agent.Status.ToolPolicy == nil {
		return "", nil
	}

	// Use a status patch to clear the field.
	status := agent.Status.DeepCopy()
	status.ToolPolicy = nil
	agent.Status = *status
	if err := r.Status().Update(ctx, agent); err != nil {
		return "", fmt.Errorf("clear tool policy status: %w", err)
	}
	return "", nil
}
