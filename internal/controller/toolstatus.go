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
// Policy status: Accepted=True reason Valid AND Attached=True on the real
// Gateway ancestor at the current generation; refuse PartiallyValid; a
// CURRENT synthetic-only Attached=False is not-attached.
//
// Explicit False vs absent or stale evidence are distinguished:
// - ToolRouteNotAccepted: explicit refusal
// - ToolPolicyRejected: Accepted=False
// - ToolPolicyPartiallyValid: Accepted=True but not reason Valid
// - ToolPolicyNotAttached: Attached=False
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
	// the current generation.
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
	// ToolPolicyPartiallyValid: Accepted=True with a reason other than Valid
	// (e.g., PartiallyValid).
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
// The parent must match the Gateway (group, kind, name, namespace) and the
// sole "tools" section. Use gwNamespace when the route's parentRef namespace
// is unset.
func CheckToolRouteStatus(rt *gatewayv1.HTTPRoute, gw GatewayConfig) ToolRouteResult {
	if rt == nil {
		return ToolRoutePending
	}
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
		// Match the section (must be "tools")
		if p.ParentRef.SectionName == nil || string(*p.ParentRef.SectionName) != ToolsListenerName {
			continue
		}
		// Match group/kind
		if p.ParentRef.Group != nil && string(*p.ParentRef.Group) != gatewayv1.GroupName {
			continue
		}
		if p.ParentRef.Kind != nil && string(*p.ParentRef.Kind) != "Gateway" {
			continue
		}

		// Check conditions at the current generation
		accepted := meta.FindStatusCondition(p.Conditions, "Accepted")
		resolved := meta.FindStatusCondition(p.Conditions, "ResolvedRefs")

		// Stale or absent conditions → pending
		if accepted == nil || accepted.ObservedGeneration != rt.Generation {
			return ToolRoutePending
		}
		if resolved == nil || resolved.ObservedGeneration != rt.Generation {
			return ToolRoutePending
		}

		// Check for explicit failures
		if accepted.Status == metav1.ConditionFalse {
			return ToolRouteNotAccepted
		}
		if resolved.Status == metav1.ConditionFalse {
			return ToolRouteNotAccepted
		}

		// Check for the required shape: Accepted=True reason Accepted
		if accepted.Status != metav1.ConditionTrue || accepted.Reason != "Accepted" {
			return ToolRouteNotAccepted
		}
		if resolved.Status != metav1.ConditionTrue {
			return ToolRouteNotAccepted
		}

		return ToolRouteConverged
	}
	// No matching parent entry
	return ToolRoutePending
}

// CheckToolPolicyStatus examines an AgentgatewayPolicy's status for the
// assayd Gateway. It requires Accepted=True reason "Valid" AND Attached=True,
// both at the policy's current generation, on the real Gateway ancestor.
//
// The policy is passed as unstructured because AgentgatewayPolicy is not in
// the typed API.
func CheckToolPolicyStatus(policy *unstructured.Unstructured, gw GatewayConfig) ToolPolicyResult {
	if policy == nil {
		return ToolPolicyPending
	}

	generation := policy.GetGeneration()
	if generation == 0 {
		// Generation is always set by the API server
		return ToolPolicyPending
	}

	ancestors, _, _ := unstructured.NestedSlice(policy.Object, "status", "ancestors")
	if len(ancestors) == 0 {
		return ToolPolicyPending
	}

	// Look for the real Gateway ancestor, not the synthetic StatusSummary
	for _, a := range ancestors {
		anc, ok := a.(map[string]any)
		if !ok {
			continue
		}
		ref, _ := anc["ancestorRef"].(map[string]any)
		if ref == nil {
			continue
		}

		// Skip synthetic ancestors (group: agentgateway.dev, name: StatusSummary)
		ancGroup, _ := ref["group"].(string)
		ancKind, _ := ref["kind"].(string)
		ancName, _ := ref["name"].(string)
		ancNS, _ := ref["namespace"].(string)

		if ancGroup == "agentgateway.dev" && ancName == "StatusSummary" {
			// Synthetic ancestor - check for Attached=False as a secondary signal
			// A CURRENT synthetic-only Attached=False is not-attached
			conds, _ := anc["conditions"].([]any)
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
			continue
		}

		// Check if this is the real Gateway ancestor
		if ancGroup != gatewayv1.GroupName && ancGroup != "" {
			continue
		}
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

		// Stale or absent conditions → pending
		if acceptedCond == nil {
			return ToolPolicyPending
		}
		if getObservedGeneration(acceptedCond) != generation {
			return ToolPolicyPending
		}

		if attachedCond == nil {
			return ToolPolicyPending
		}
		if getObservedGeneration(attachedCond) != generation {
			return ToolPolicyPending
		}

		// Check for explicit failures
		acceptedStatus, _ := acceptedCond["status"].(string)
		acceptedReason, _ := acceptedCond["reason"].(string)
		attachedStatus, _ := attachedCond["status"].(string)

		if acceptedStatus == "False" {
			return ToolPolicyRejected
		}
		if acceptedStatus == "True" && acceptedReason != "Valid" {
			// PartiallyValid or any other non-Valid reason
			return ToolPolicyPartiallyValid
		}
		if attachedStatus == "False" {
			return ToolPolicyNotAttached
		}

		// All conditions must be explicitly True with correct reasons
		if acceptedStatus != "True" || acceptedReason != "Valid" {
			return ToolPolicyPending
		}
		if attachedStatus != "True" {
			return ToolPolicyPending
		}

		return ToolPolicyConverged
	}

	// No real Gateway ancestor found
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
