// SPDX-FileCopyrightText: 2026 Quinyte
// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"reflect"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	gatewayv1 "sigs.k8s.io/gateway-api/apis/v1"

	assaydv1alpha1 "github.com/Quinyte/assayd/api/v1alpha1"
)

const toolIntentFormat = "assayd.dev/tool-intent/v1"

// toolIntentListFormat is the encoding for several bindings, or for one with a
// hostPrefix (design 35).
const toolIntentListFormat = "assayd.dev/tool-intent-list/v1"

func toolPolicySpecChecksum(spec any) (string, error) {
	data, err := json.Marshal(spec)
	if err != nil {
		return "", err
	}
	return fmt.Sprintf("%x", sha256.Sum256(data)), nil
}

// recordedToolPolicyIntact verifies the previously published policy without
// depending on access to candidate material or on a current Gateway report. It
// also returns the keys that policy checks callers with, the zero value if it
// checks none: the recorded policy answers that while a held candidate or a
// rollback makes the spec say something else.
func (r *AgentReconciler) recordedToolPolicyIntact(ctx context.Context, agent *assaydv1alpha1.Agent, tp *assaydv1alpha1.ToolPolicyStatus) (intact bool, callerKeys ToolCallerKeySet, _ error) {
	policy := NewAgentgatewayPolicy()
	key := client.ObjectKey{Namespace: tp.RouteNamespace, Name: tp.PolicyName}
	if err := r.reader().Get(ctx, key, policy); err != nil {
		if apierrors.IsNotFound(err) {
			return false, ToolCallerKeySet{}, nil
		}
		return false, ToolCallerKeySet{}, fmt.Errorf("read recorded tool policy %s: %w", key, err)
	}
	checksum, err := toolPolicySpecChecksum(policy.Object["spec"])
	if err != nil {
		return false, ToolCallerKeySet{}, fmt.Errorf("fingerprint recorded tool policy %s: %w", key, err)
	}
	return policy.GetUID() == tp.PolicyUID && policy.GetDeletionTimestamp() == nil &&
			policy.GetLabels()[LabelAgentUID] == string(agent.UID) && checksum == tp.PolicySpecChecksum,
		callerKeysIn(policy), nil
}

// toolGatewayCanReport uses the parent named by the recorded route. An
// obsolete Gateway may be absent or outside this install's Gateway RBAC.
// Either case permits requesting deletion, never assuming route absence.
func (r *AgentReconciler) toolGatewayCanReport(ctx context.Context, route *gatewayv1.HTTPRoute) (bool, error) {
	parents := route.Spec.ParentRefs
	if len(parents) != 1 || !hasSoleParentInSpec(route, GatewayConfig{Namespace: route.Namespace, Name: string(parents[0].Name)}, ToolsListenerName) {
		return false, nil
	}
	var gw gatewayv1.Gateway
	err := r.reader().Get(ctx, client.ObjectKey{Namespace: route.Namespace, Name: string(parents[0].Name)}, &gw)
	if apierrors.IsNotFound(err) || apierrors.IsForbidden(err) || meta.IsNoMatchError(err) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("read recorded tool route parent Gateway: %w", err)
	}
	if !gw.DeletionTimestamp.IsZero() {
		return false, nil
	}
	for _, listener := range gw.Spec.Listeners {
		if string(listener.Name) == ToolsListenerName {
			return true, nil
		}
	}
	return false, nil
}

// checkRecordedToolForwarding checks the live route before candidate material
// is resolved. Staging repeats the conflict check against its own intended route.
func (r *AgentReconciler) checkRecordedToolForwarding(ctx context.Context, agent *assaydv1alpha1.Agent, hostPrefix string,
	tp *assaydv1alpha1.ToolPolicyStatus, callerKeys ToolCallerKeySet, conds *conditionSet,
) error {
	key := client.ObjectKey{Namespace: tp.RouteNamespace, Name: tp.RouteName}
	var route gatewayv1.HTTPRoute
	if err := r.reader().Get(ctx, key, &route); err != nil {
		if apierrors.IsNotFound(err) {
			return nil
		}
		return fmt.Errorf("read recorded tool route %s: %w", key, err)
	}
	if route.UID != tp.RouteUID {
		return fmt.Errorf("recorded tool route %s now has a different UID", key)
	}
	if !routePublished(&route) {
		return nil
	}
	uid := string(agent.UID)
	expected := renderToolBindingRoute(agent, hostPrefix, r.Gateway, ToolRoutePublished, tp.BackendName)
	expected.Spec.Rules[0].BackendRefs[0].Weight = ptr(int32(1))
	if !reflect.DeepEqual(route.Spec, expected.Spec) {
		conds.set(assaydv1alpha1.CondToolPolicyApplied, metav1.ConditionFalse, ReasonToolPolicyPending,
			"the published tool route differs from its recorded forwarding spec; withdrawing before repair")
		_, err := r.holdToolPolicyUntilWithdrawn(ctx, tp)
		return err
	}
	callerChecked := callerKeys != (ToolCallerKeySet{})
	// A key the cluster no longer trusts must not outlive its re-read behind a
	// candidate that cannot be resolved (design 32 A1).
	if callerChecked && r.ToolCallerKeys != nil {
		if keys, _ := r.ToolCallerKeys.Current(); keys != (ToolCallerKeySet{}) && keys != callerKeys {
			conds.set(assaydv1alpha1.CondToolPolicyApplied, metav1.ConditionFalse, ReasonToolPolicyPending,
				"the cluster's token issuer or keys changed; the tool route is withdrawn until its policy has the new ones")
			_, err := r.holdToolPolicyUntilWithdrawn(ctx, tp)
			return err
		}
	}
	gw, err := r.getGateway(ctx)
	if err != nil {
		return fmt.Errorf("read Gateway for recorded tool route: %w", err)
	}
	policies, listed := r.listToolPolicies(ctx)
	conflicts := CheckToolConflicts(gw, r.Gateway, policies, listed, tp.PolicyName, uid, route.Name, route.Labels)
	if conflicts.Unverifiable {
		return fmt.Errorf("cannot verify conflicts for recorded tool route %s", key)
	}
	if conflicts.HasOverride() {
		conds.set(assaydv1alpha1.CondToolPolicyApplied, metav1.ConditionFalse, ReasonToolPolicyOverridden,
			fmt.Sprintf("foreign policy overrides tool rate limit: %v", conflicts.OverridingPolicies))
		_, err := r.holdToolPolicyUntilWithdrawn(ctx, tp)
		return err
	}
	if callerChecked {
		if overriding, _ := toolCallerConflicts(gw, r.Gateway, policies, tp.PolicyName, uid, route.Name, route.Labels); len(overriding) > 0 {
			conds.set(assaydv1alpha1.CondToolPolicyApplied, metav1.ConditionFalse, ReasonToolPolicyOverridden,
				callerOverrideMessage(overriding))
			_, err := r.holdToolPolicyUntilWithdrawn(ctx, tp)
			return err
		}
	}
	return nil
}

// holdToolPolicyUntilWithdrawn strips the recorded forwarding route and
// leaves both the policy and its coordinates untouched. A spec write starts
// withdrawal; only a subsequent live absence or current report finishes it.
func (r *AgentReconciler) holdToolPolicyUntilWithdrawn(ctx context.Context, tp *assaydv1alpha1.ToolPolicyStatus) (bool, error) {
	if tp == nil {
		return true, nil
	}
	key := client.ObjectKey{Namespace: tp.RouteNamespace, Name: tp.RouteName}
	var route gatewayv1.HTTPRoute
	if err := r.reader().Get(ctx, key, &route); err != nil {
		if apierrors.IsNotFound(err) {
			return true, nil
		}
		return false, fmt.Errorf("read recorded tool route %s: %w", key, err)
	}
	if route.UID != tp.RouteUID {
		return false, fmt.Errorf("recorded tool route %s now has a different UID", key)
	}
	if !routePublished(&route) {
		return toolWithdrawalConfirmed(&route), nil
	}
	for i := range route.Spec.Rules {
		route.Spec.Rules[i].BackendRefs = nil
	}
	if err := r.Update(ctx, &route); err != nil {
		return false, fmt.Errorf("withdraw recorded tool route %s: %w", key, err)
	}
	return false, nil
}

// publishToolForwarding uses the live, status-checked route object as the
// Update base. An intervening change to that route causes an RV conflict, not
// a forwarding update against an unverified generation.
func (r *AgentReconciler) publishToolForwarding(ctx context.Context, agent *assaydv1alpha1.Agent,
	tp *assaydv1alpha1.ToolPolicyStatus, binding *assaydv1alpha1.ToolBinding, check *ToolCallerCheck, token string,
) (published bool, err error) {
	if r.ToolAttestation == nil || tp.IntentFormat == "" || tp.BackendUID == "" || tp.BackendSpecChecksum == "" {
		return false, nil
	}
	allowed, err := r.ToolAttestation.PublishIfCurrent(ctx, token, func() error {
		backend := VerifyToolBackend(ctx, r.reader(), r.Gateway, tp.BackendName, token)
		if !backend.Approved || backend.UID != tp.BackendUID || backend.SpecChecksum != tp.BackendSpecChecksum {
			return nil
		}
		var route gatewayv1.HTTPRoute
		if err := r.reader().Get(ctx, client.ObjectKey{Namespace: tp.RouteNamespace, Name: tp.RouteName}, &route); err != nil {
			return err
		}
		uid := string(agent.UID)
		prepared := renderToolBindingRoute(agent, binding.HostPrefix, r.Gateway, ToolRoutePrepared, "")
		if route.UID != tp.RouteUID || !route.DeletionTimestamp.IsZero() || route.Labels[LabelAgentUID] != uid ||
			!reflect.DeepEqual(route.Spec, prepared.Spec) || CheckToolRouteStatus(&route, r.Gateway) != ToolRouteConverged {
			return nil
		}
		policy := NewAgentgatewayPolicy()
		if err := r.reader().Get(ctx, client.ObjectKey{Namespace: tp.RouteNamespace, Name: tp.PolicyName}, policy); err != nil {
			return err
		}
		expected := r.renderToolPolicy(agent, binding, check, tp.RouteName)
		if policy.GetUID() != tp.PolicyUID || policy.GetDeletionTimestamp() != nil || policy.GetLabels()[LabelAgentUID] != uid ||
			!reflect.DeepEqual(policy.Object["spec"], expected.Object["spec"]) || CheckToolPolicyStatus(policy, r.Gateway) != ToolPolicyConverged {
			return nil
		}
		desired := renderToolBindingRoute(agent, binding.HostPrefix, r.Gateway, ToolRoutePublished, tp.BackendName)
		route.Spec = desired.Spec
		if err := r.Update(ctx, &route); err != nil {
			return err
		}
		published = true
		return nil
	})
	return allowed && published, err
}
