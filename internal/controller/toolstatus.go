// SPDX-FileCopyrightText: 2026 Quinyte
// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	gatewayv1 "sigs.k8s.io/gateway-api/apis/v1"
)

// Design 30 "Route and policy staging": status checks for the tool policy
// route and policy, with reasons matching the design's vocabulary exactly.
//
// Route status: Accepted=True reason Accepted AND ResolvedRefs=True, at the
// current generation, on the parent with group/kind/name/namespace of the
// assayd Gateway and controller agentgateway.dev/agentgateway.
//
// 1.8.1 STRIPS sectionName from route status (measured in gate test), so
// verify the sole "tools" parent from the route's live SPEC, then match
// STATUS by Gateway identity and controller only.
//
// Policy status: Accepted=True reason Valid AND Attached=True on the real
// Gateway ancestor at the current generation; refuse PartiallyValid; a
// CURRENT synthetic-only Attached=False is not-attached.
//
// Explicit False vs absent or stale evidence are distinguished:
// - ToolRouteNotAccepted: explicit refusal at current generation
// - ToolPolicyRejected: Accepted=False at current generation
// - ToolPolicyPartiallyValid: Accepted=True reason PartiallyValid (only this reason)
// - ToolPolicyNotAttached: Attached=False at current generation
// - ToolPolicyPending: no current status yet (absent or stale)

// ToolRouteResult is the outcome of checking a tool route's Gateway status.
type ToolRouteResult int

const (
	// ToolRouteConverged: both conditions hold at the current generation.
	ToolRouteConverged ToolRouteResult = iota
	// ToolRoutePending: no current status (absent entry, missing condition,
	// or observedGeneration behind).
	ToolRoutePending
	// ToolRouteNotAccepted: explicit Accepted=False or ResolvedRefs=False at
	// the current generation, or Accepted=True with wrong reason.
	ToolRouteNotAccepted
)

// ToolPolicyResult is the outcome of checking a tool policy's Gateway status.
type ToolPolicyResult int

const (
	// ToolPolicyConverged: Accepted=True/Valid and Attached=True at the
	// current generation.
	ToolPolicyConverged ToolPolicyResult = iota
	// ToolPolicyPending: no current status (absent entry, missing condition,
	// or observedGeneration behind).
	ToolPolicyPending
	// ToolPolicyRejected: Accepted=False at the current generation.
	ToolPolicyRejected
	// ToolPolicyPartiallyValid: Accepted=True with reason PartiallyValid.
	// Design 30 lists only this specific reason.
	ToolPolicyPartiallyValid
	// ToolPolicyNotAttached: Attached=False at the current generation.
	ToolPolicyNotAttached
)

// String returns the design's reason name for each result.
func (r ToolRouteResult) String() string {
	switch r {
	case ToolRouteConverged:
		return "Converged"
	case ToolRoutePending:
		return "ToolPolicyPending"
	case ToolRouteNotAccepted:
		return "ToolRouteNotAccepted"
	default:
		return "Unknown"
	}
}

// String returns the design's reason name for each result.
func (r ToolPolicyResult) String() string {
	switch r {
	case ToolPolicyConverged:
		return "Converged"
	case ToolPolicyPending:
		return "ToolPolicyPending"
	case ToolPolicyRejected:
		return "ToolPolicyRejected"
	case ToolPolicyPartiallyValid:
		return "ToolPolicyPartiallyValid"
	case ToolPolicyNotAttached:
		return "ToolPolicyNotAttached"
	default:
		return "Unknown"
	}
}

// CheckToolRouteStatus examines an HTTPRoute's status for the assayd Gateway.
// It requires Accepted=True reason "Accepted" AND ResolvedRefs=True, both at
// the route's current generation, from the agentgateway controller.
//
// 1.8.1 STRIPS sectionName from route status (gate test readRouteReportStrictTP
// does not check it in status), so this function:
// 1. Verifies the sole "tools" parent from the route's live SPEC
// 2. Matches STATUS by Gateway group/kind/name/namespace and controller only
func CheckToolRouteStatus(rt *gatewayv1.HTTPRoute, gw GatewayConfig) ToolRouteResult {
	return checkRouteStatus(rt, gw, ToolsListenerName)
}

// checkRouteStatus is CheckToolRouteStatus for a route on any one listener.
func checkRouteStatus(rt *gatewayv1.HTTPRoute, gw GatewayConfig, listener string) ToolRouteResult {
	if rt == nil {
		return ToolRoutePending
	}

	// Step 1: Verify the route's SPEC has the listener as its sole parent
	if !hasSoleParentInSpec(rt, gw, listener) {
		return ToolRoutePending
	}

	// Step 2: Find the matching status entry by Gateway identity and controller
	// (NOT by sectionName - 1.8.1 strips it from status)
	for _, p := range rt.Status.Parents {
		ns := rt.Namespace
		if p.ParentRef.Namespace != nil {
			ns = string(*p.ParentRef.Namespace)
		}

		// Match the assayd Gateway exactly
		if string(p.ParentRef.Name) != gw.Name || ns != gw.Namespace {
			continue
		}

		// Match the controller
		if string(p.ControllerName) != AgentgatewayControllerName {
			continue
		}

		// Match group/kind (default to Gateway API group)
		pGroup := gatewayv1.GroupName
		if p.ParentRef.Group != nil {
			pGroup = string(*p.ParentRef.Group)
		}
		if pGroup != gatewayv1.GroupName {
			continue
		}

		pKind := "Gateway"
		if p.ParentRef.Kind != nil {
			pKind = string(*p.ParentRef.Kind)
		}
		if pKind != "Gateway" {
			continue
		}

		// Found matching status entry - check conditions
		// Check freshness of EACH condition BEFORE classifying
		accepted := meta.FindStatusCondition(p.Conditions, "Accepted")
		resolved := meta.FindStatusCondition(p.Conditions, "ResolvedRefs")

		// A CURRENT Accepted=False is a refusal, even if ResolvedRefs is stale
		if accepted != nil && accepted.ObservedGeneration == rt.Generation {
			if accepted.Status == metav1.ConditionFalse {
				return ToolRouteNotAccepted
			}
			if accepted.Status == metav1.ConditionTrue && accepted.Reason != "Accepted" {
				return ToolRouteNotAccepted
			}
		}

		// A CURRENT ResolvedRefs=False is a refusal
		if resolved != nil && resolved.ObservedGeneration == rt.Generation {
			if resolved.Status == metav1.ConditionFalse {
				return ToolRouteNotAccepted
			}
		}

		// For convergence, BOTH must be current and True
		if accepted == nil || accepted.ObservedGeneration != rt.Generation {
			return ToolRoutePending
		}
		if resolved == nil || resolved.ObservedGeneration != rt.Generation {
			return ToolRoutePending
		}

		// Both are current - check for convergence
		if accepted.Status == metav1.ConditionTrue && accepted.Reason == "Accepted" &&
			resolved.Status == metav1.ConditionTrue {
			return ToolRouteConverged
		}

		// If we get here, something unexpected
		return ToolRoutePending
	}

	// No matching parent entry
	return ToolRoutePending
}

// hasSoleParentInSpec verifies the route's SPEC has exactly one parentRef: the
// named listener of the assayd Gateway.
func hasSoleParentInSpec(rt *gatewayv1.HTTPRoute, gw GatewayConfig, listener string) bool {
	if len(rt.Spec.ParentRefs) != 1 {
		return false
	}
	p := rt.Spec.ParentRefs[0]

	// Match Gateway identity
	ns := rt.Namespace
	if p.Namespace != nil {
		ns = string(*p.Namespace)
	}
	if string(p.Name) != gw.Name || ns != gw.Namespace {
		return false
	}

	// Match group (default to Gateway API group)
	pGroup := gatewayv1.GroupName
	if p.Group != nil {
		pGroup = string(*p.Group)
	}
	if pGroup != gatewayv1.GroupName {
		return false
	}

	// Match kind (default to Gateway)
	pKind := "Gateway"
	if p.Kind != nil {
		pKind = string(*p.Kind)
	}
	if pKind != "Gateway" {
		return false
	}

	if p.SectionName == nil || string(*p.SectionName) != listener {
		return false
	}

	return true
}

// CheckToolPolicyStatus examines an AgentgatewayPolicy's status for the
// assayd Gateway. It requires Accepted=True reason "Valid" AND Attached=True,
// both at the policy's current generation, on the real Gateway ancestor.
//
// The policy is passed as unstructured because AgentgatewayPolicy is not in
// the typed API.
//
// Order of ancestors MUST NOT affect the result: the synthetic StatusSummary
// fallback is consulted ONLY when no matching real ancestor exists.
func CheckToolPolicyStatus(policy *unstructured.Unstructured, gw GatewayConfig) ToolPolicyResult {
	if policy == nil {
		return ToolPolicyPending
	}

	generation := policy.GetGeneration()
	if generation == 0 {
		return ToolPolicyPending
	}

	ancestors, _, _ := unstructured.NestedSlice(policy.Object, "status", "ancestors")
	if len(ancestors) == 0 {
		return ToolPolicyPending
	}

	// First pass: look for the real Gateway ancestor
	var syntheticAncestor map[string]any
	for _, a := range ancestors {
		anc, ok := a.(map[string]any)
		if !ok {
			continue
		}
		ref, _ := anc["ancestorRef"].(map[string]any)
		if ref == nil {
			continue
		}

		ancGroup, _ := ref["group"].(string)
		ancKind, _ := ref["kind"].(string)
		ancName, _ := ref["name"].(string)
		ancNS, _ := ref["namespace"].(string)

		// Check for synthetic StatusSummary - save for fallback
		if ancGroup == "agentgateway.dev" && ancName == "StatusSummary" {
			syntheticAncestor = anc
			continue
		}

		// Check if this is the real Gateway ancestor
		// An explicit empty group "" means core API group, NOT Gateway API
		// (cf. test/conformance/strict_identity.go)
		if ancGroup != gatewayv1.GroupName {
			continue
		}
		// Kind defaults to Gateway if unset, but explicit non-Gateway is rejected
		if ancKind != "Gateway" && ancKind != "" {
			continue
		}
		if ancName != gw.Name || ancNS != gw.Namespace {
			continue
		}

		// Check controller name
		controller, _ := anc["controllerName"].(string)
		if controller != AgentgatewayControllerName {
			continue
		}

		// Found the real Gateway ancestor - check conditions
		return checkPolicyAncestorConditions(anc, generation)
	}

	// No real Gateway ancestor found - use synthetic fallback
	if syntheticAncestor != nil {
		conds, _ := syntheticAncestor["conditions"].([]any)
		for _, c := range conds {
			cond, _ := c.(map[string]any)
			if cond == nil {
				continue
			}
			if cond["type"] == "Attached" {
				if getObservedGeneration(cond) == generation && cond["status"] == "False" {
					return ToolPolicyNotAttached
				}
			}
		}
	}

	return ToolPolicyPending
}

// checkPolicyAncestorConditions checks conditions on a real Gateway ancestor.
// Check freshness of each condition BEFORE classifying.
func checkPolicyAncestorConditions(anc map[string]any, generation int64) ToolPolicyResult {
	conds, _ := anc["conditions"].([]any)

	var acceptedCond, attachedCond map[string]any
	for _, c := range conds {
		cond, _ := c.(map[string]any)
		if cond == nil {
			continue
		}
		switch cond["type"] {
		case "Accepted":
			acceptedCond = cond
		case "Attached":
			attachedCond = cond
		}
	}

	// Check freshness of each condition BEFORE classifying
	acceptedCurrent := acceptedCond != nil && getObservedGeneration(acceptedCond) == generation
	attachedCurrent := attachedCond != nil && getObservedGeneration(attachedCond) == generation

	// A CURRENT Accepted=False is a rejection, even if Attached is stale
	if acceptedCurrent {
		acceptedStatus, _ := acceptedCond["status"].(string)
		acceptedReason, _ := acceptedCond["reason"].(string)

		if acceptedStatus == "False" {
			return ToolPolicyRejected
		}
		// Design 30: only reason "PartiallyValid" maps to ToolPolicyPartiallyValid
		if acceptedStatus == "True" && acceptedReason == "PartiallyValid" {
			return ToolPolicyPartiallyValid
		}
		// Any other non-Valid reason with Accepted=True is pending
		// (design 30 does not enumerate other reasons, so we don't invent outcomes)
		if acceptedStatus == "True" && acceptedReason != "Valid" {
			return ToolPolicyPending
		}
	}

	// A CURRENT Attached=False is not-attached
	if attachedCurrent {
		attachedStatus, _ := attachedCond["status"].(string)
		if attachedStatus == "False" {
			return ToolPolicyNotAttached
		}
	}

	// For convergence, BOTH must be current and in the right state
	if !acceptedCurrent || !attachedCurrent {
		return ToolPolicyPending
	}

	acceptedStatus, _ := acceptedCond["status"].(string)
	acceptedReason, _ := acceptedCond["reason"].(string)
	attachedStatus, _ := attachedCond["status"].(string)

	if acceptedStatus == "True" && acceptedReason == "Valid" && attachedStatus == "True" {
		return ToolPolicyConverged
	}

	return ToolPolicyPending
}

// getObservedGeneration extracts observedGeneration from a condition map,
// handling both int64 and float64 (JSON unmarshalling produces float64).
func getObservedGeneration(cond map[string]any) int64 {
	switch g := cond["observedGeneration"].(type) {
	case int64:
		return g
	case float64:
		return int64(g)
	}
	return 0
}
