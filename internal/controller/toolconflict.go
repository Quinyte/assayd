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
	// Unverifiable is true when the Gateway or policies could not be read.
	// Reason: ToolPolicyUnverifiable
	Unverifiable bool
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
	return r.Unverifiable || len(r.OverridingPolicies) > 0 || len(r.NarrowingPolicies) > 0 || r.ListenerSetsAdmitted != ""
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
// gw is the Gateway object (or nil if not readable - returns Unverifiable).
// gwConfig is the assayd Gateway configuration.
// policies is the list of AgentgatewayPolicies in the Gateway namespace.
// policiesListed indicates whether the policy list succeeded. If false
// (list failed), returns Unverifiable. If true with empty policies, clean.
// managedPolicyName is the name of the managed policy to skip.
// managedAgentUID is the UID of the Agent that owns the managed policy.
// managedRouteName is the name of the managed tool route.
// managedRouteLabels are the labels on the managed route for selector matching.
func CheckToolConflicts(
	gw *gatewayv1.Gateway,
	gwConfig GatewayConfig,
	policies []unstructured.Unstructured,
	policiesListed bool,
	managedPolicyName, managedAgentUID, managedRouteName string,
	managedRouteLabels map[string]string,
) ToolConflictResult {
	result := ToolConflictResult{}

	// An unreadable Gateway is Unverifiable
	if gw == nil {
		result.Unverifiable = true
		return result
	}

	// A failed policy list is Unverifiable; an empty list is clean
	if !policiesListed {
		result.Unverifiable = true
		return result
	}

	// Check ListenerSets (as A75)
	result.ListenerSetsAdmitted = admitsListenerSets(gw)

	// Build capture set for the tools listener
	capture := toolsCapturingListeners(gw)
	gwLabels := gw.Labels

	for i := range policies {
		p := &policies[i]

		// Skip the managed policy by name AND UID label
		// A same-name/different-UID policy must NOT be skipped
		if p.GetName() == managedPolicyName {
			uid, _, _ := unstructured.NestedString(p.Object, "metadata", "labels", LabelAgentUID)
			if uid == managedAgentUID {
				continue
			}
		}

		// Check if policy targets the Gateway or tools listener
		targetsGW := targetsGatewayTools(p, gwConfig.Name, gwLabels, capture)
		// Check if policy targets the managed route (by name or matching labels)
		targetsRoute := targetsHTTPRouteByNameOrLabels(p, managedRouteName, managedRouteLabels)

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
// Gateway is known to be readable when this is called.
func targetsGatewayTools(p *unstructured.Unstructured, gwName string, gwLabels map[string]string,
	capture map[string]bool) bool {
	// Reuse targetsGateway, but first drop every targetSelector naming a key
	// the Gateway does not carry. targetsGateway's labelsMatch reads an absent
	// label as "", which the frozen -auth path keeps; a selector requiring
	// key: "" does not select a Gateway that lacks the key, so the tool path
	// must not report a conflict for it.
	return targetsGateway(withPresentSelectorKeys(p, gwLabels), gwName, gwLabels, capture, true)
}

// withPresentSelectorKeys returns p, or a copy of p whose spec.targetSelectors
// keeps only selectors whose matchLabels keys are all present in have.
func withPresentSelectorKeys(p *unstructured.Unstructured, have map[string]string) *unstructured.Unstructured {
	sels, found, _ := unstructured.NestedSlice(p.Object, "spec", "targetSelectors")
	if !found {
		return p
	}
	kept := make([]any, 0, len(sels))
	for _, x := range sels {
		m, _ := x.(map[string]any)
		want, _ := m["matchLabels"].(map[string]any)
		ok := true
		for k := range want {
			if _, present := have[k]; !present {
				ok = false
				break
			}
		}
		if ok {
			kept = append(kept, x)
		}
	}
	if len(kept) == len(sels) {
		return p
	}
	c := p.DeepCopy()
	_ = unstructured.SetNestedSlice(c.Object, kept, "spec", "targetSelectors")
	return c
}

// targetsHTTPRouteByNameOrLabels reports whether a policy targets a specific
// HTTPRoute by targetRefs (name match) or targetSelectors (label match).
func targetsHTTPRouteByNameOrLabels(p *unstructured.Unstructured, routeName string, routeLabels map[string]string) bool {
	// Check targetRefs - match by name
	refs, _, _ := unstructured.NestedSlice(p.Object, "spec", "targetRefs")
	for _, x := range refs {
		m, _ := x.(map[string]any)
		if isHTTPRouteRef(m) {
			if name, _ := m["name"].(string); name == routeName {
				return true
			}
		}
	}

	// Check targetSelectors - match against route labels
	sels, _, _ := unstructured.NestedSlice(p.Object, "spec", "targetSelectors")
	for _, x := range sels {
		m, _ := x.(map[string]any)
		if !isHTTPRouteRef(m) {
			continue
		}
		// Check if matchLabels select the managed route
		matchLabels, _ := m["matchLabels"].(map[string]any)
		if matchLabels == nil {
			// No matchLabels means matches everything
			return true
		}
		if labelsMatchRoute(matchLabels, routeLabels) {
			return true
		}
	}

	return false
}

// labelsMatchRoute checks if selector matchLabels select the route.
// Each key in want must be PRESENT in have with the same value.
// A selector key with empty value ("") matches only routes that have
// that key set to ""; it does NOT match routes that lack the key.
func labelsMatchRoute(want map[string]any, have map[string]string) bool {
	for k, v := range want {
		wantVal, _ := v.(string)
		haveVal, present := have[k]
		// Key must be present AND value must match
		if !present || haveVal != wantVal {
			return false
		}
	}
	return true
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
