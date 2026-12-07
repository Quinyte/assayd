// SPDX-FileCopyrightText: 2026 Quinyte
// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	gatewayv1 "sigs.k8s.io/gateway-api/apis/v1"
)

// Design 30 "Limiter override detection" and "MCP authorization semantics":
// detect conflicts that could override or narrow the managed tool policy.
//
// (i) Limiter conflicts: traffic policies with local rate limits, unconditional
// or conditional, at an unset or PostRouting phase, that target the Gateway,
// its `tools` listener, or the managed route/rule.
//
// (ii) Narrowing: Gateway- or listener-level backend.mcp.authorization policies.
//
// (iii) ListenerSets: refuse to publish when the Gateway admits them (as A75).
//
// Skip the managed policy itself by name AND UID label.

// ToolConflictResult holds the results of conflict detection.
type ToolConflictResult struct {
	// OverridingPolicies are policies that could override the managed limiter.
	// Reason: ToolPolicyOverridden
	OverridingPolicies []string
	// NarrowingPolicies are policies that could narrow the managed authorization.
	// Reason: ToolPolicyNarrowed
	NarrowingPolicies []string
	// ListenerSetsAdmitted is the Gateway's allowedListeners.namespaces.from
	// value when it admits ListenerSets. Empty if none admitted.
	ListenerSetsAdmitted string
}

// HasConflict reports whether any conflict was detected.
func (r ToolConflictResult) HasConflict() bool {
	return len(r.OverridingPolicies) > 0 || len(r.NarrowingPolicies) > 0 || r.ListenerSetsAdmitted != ""
}

// HasOverride reports whether a limiter override was detected.
func (r ToolConflictResult) HasOverride() bool {
	return len(r.OverridingPolicies) > 0
}

// HasNarrowing reports whether authorization narrowing was detected.
func (r ToolConflictResult) HasNarrowing() bool {
	return len(r.NarrowingPolicies) > 0
}

// CheckToolConflicts scans policies in the Gateway namespace for conflicts
// with the managed tool policy.
//
// gw is the Gateway object (or nil if not readable).
// gwConfig is the assayd Gateway configuration.
// policies is the list of AgentgatewayPolicies in the Gateway namespace.
// managedPolicyName is the name of the managed policy to skip.
// managedAgentUID is the UID of the Agent that owns the managed policy.
// managedRouteName is the name of the managed tool route.
//
// When gw is nil (Gateway unreadable), the conflict check conservatively
// assumes every policy could match.
func CheckToolConflicts(
	gw *gatewayv1.Gateway,
	gwConfig GatewayConfig,
	policies []unstructured.Unstructured,
	managedPolicyName, managedAgentUID, managedRouteName string,
) ToolConflictResult {
	result := ToolConflictResult{}

	// Check ListenerSets (as A75)
	if gw != nil {
		result.ListenerSetsAdmitted = admitsListenerSets(gw)
	}

	// Build capture set for the tools listener
	var capture map[string]bool
	var gwLabels map[string]string
	known := gw != nil
	if known {
		capture = toolsCapturingListeners(gw)
		gwLabels = gw.Labels
	}

	for i := range policies {
		p := &policies[i]

		// Skip the managed policy by name AND UID label
		if p.GetName() == managedPolicyName {
			uid, _, _ := unstructured.NestedString(p.Object, "metadata", "labels", LabelAgentUID)
			if uid == managedAgentUID {
				continue
			}
		}

		// Check if policy targets the Gateway or tools listener
		targetsGW := targetsGatewayTools(p, gwConfig.Name, gwLabels, capture, known)
		// Check if policy targets the managed route
		targetsRoute := targetsHTTPRoute(p, managedRouteName)

		// (i) Limiter override detection
		if hasLocalRateLimit(p) && phaseAllowsOverride(p) && (targetsGW || targetsRoute) {
			result.OverridingPolicies = append(result.OverridingPolicies, p.GetNamespace()+"/"+p.GetName())
		}

		// (ii) Narrowing: Gateway-level MCP authorization
		if hasMCPAuthorization(p) && targetsGW {
			result.NarrowingPolicies = append(result.NarrowingPolicies, p.GetNamespace()+"/"+p.GetName())
		}
	}

	return result
}

// toolsCapturingListeners returns the set of listeners that can capture
// traffic on the tools listener's port. This is similar to capturingListeners
// but specifically for the tools listener.
func toolsCapturingListeners(gw *gatewayv1.Gateway) map[string]bool {
	out := map[string]bool{ToolsListenerName: true}
	var port gatewayv1.PortNumber
	for _, l := range gw.Spec.Listeners {
		if string(l.Name) == ToolsListenerName {
			port = l.Port
			break
		}
	}
	// Also include any listener on the same port
	for _, l := range gw.Spec.Listeners {
		if port != 0 && l.Port == port {
			out[string(l.Name)] = true
		}
	}
	return out
}

// targetsGatewayTools reports whether a policy targets the Gateway on the
// tools listener (or no specific listener, which includes tools).
// Reuses the targetsGateway helper from authabove.go.
func targetsGatewayTools(p *unstructured.Unstructured, gwName string, gwLabels map[string]string,
	capture map[string]bool, known bool) bool {
	// Use the existing targetsGateway helper, adapted for tools
	return targetsGateway(p, gwName, gwLabels, capture, known)
}

// targetsHTTPRoute reports whether a policy targets a specific HTTPRoute by
// targetRefs or targetSelectors.
func targetsHTTPRoute(p *unstructured.Unstructured, routeName string) bool {
	// Check targetRefs
	refs, _, _ := unstructured.NestedSlice(p.Object, "spec", "targetRefs")
	for _, x := range refs {
		m, _ := x.(map[string]any)
		if isHTTPRouteRef(m) {
			if name, _ := m["name"].(string); name == routeName {
				return true
			}
		}
	}

	// Check targetSelectors - cannot match by name, would need to check labels
	// For now, a selector that targets HTTPRoute could match the managed route
	sels, _, _ := unstructured.NestedSlice(p.Object, "spec", "targetSelectors")
	for _, x := range sels {
		m, _ := x.(map[string]any)
		if isHTTPRouteRef(m) {
			// A selector could match - conservative, report it
			return true
		}
	}

	return false
}

// hasLocalRateLimit reports whether a policy has any local rate limit
// (unconditional or conditional).
func hasLocalRateLimit(p *unstructured.Unstructured) bool {
	traffic, _, _ := unstructured.NestedMap(p.Object, "spec", "traffic")
	if traffic == nil {
		return false
	}
	rateLimit, _ := traffic["rateLimit"].(map[string]any)
	if rateLimit == nil {
		return false
	}

	// Check for local rate limit (unconditional)
	if _, ok := rateLimit["local"]; ok {
		return true
	}

	// Check for conditional rate limits with local policy
	conditional, _ := rateLimit["conditional"].([]any)
	for _, c := range conditional {
		cond, _ := c.(map[string]any)
		if cond == nil {
			continue
		}
		policy, _ := cond["policy"].(map[string]any)
		if policy == nil {
			continue
		}
		if _, ok := policy["local"]; ok {
			return true
		}
	}

	return false
}

// phaseAllowsOverride reports whether a policy's phase allows it to override
// a route-level policy. Unset phase or PostRouting can override.
func phaseAllowsOverride(p *unstructured.Unstructured) bool {
	phase, found, _ := unstructured.NestedString(p.Object, "spec", "traffic", "phase")
	if !found || phase == "" {
		// Unset phase - can override
		return true
	}
	return phase == "PostRouting"
}

// hasMCPAuthorization reports whether a policy has backend.mcp.authorization.
func hasMCPAuthorization(p *unstructured.Unstructured) bool {
	backend, _, _ := unstructured.NestedMap(p.Object, "spec", "backend")
	if backend == nil {
		return false
	}
	mcp, _ := backend["mcp"].(map[string]any)
	if mcp == nil {
		return false
	}
	_, hasAuth := mcp["authorization"]
	return hasAuth
}
