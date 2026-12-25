// SPDX-FileCopyrightText: 2026 Quinyte
// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"fmt"
	"regexp"
	"sort"
	"strings"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	gatewayv1 "sigs.k8s.io/gateway-api/apis/v1"

	assaydv1alpha1 "github.com/Quinyte/assayd/api/v1alpha1"
)

// Design 30 "Route and policy staging": render the managed HTTPRoute and
// AgentgatewayPolicy for tool policy enforcement.
//
// The route is PREPARED (no backendRefs) or PUBLISHED (one backendRef to an
// AgentgatewayBackend). It has a sole parent: the assayd Gateway, sectionName
// "tools", and hostname <agent>.<namespace>.tools.<suffix>.
//
// The policy targets the route with backend.mcp.authorization action Require
// and a membership predicate over mcp.tool.name. When the rate limit is set,
// traffic.rateLimit.conditional[] with condition mcp.methodName == "tools/call".

// ToolRouteMode indicates whether the route is prepared or published.
type ToolRouteMode int

const (
	// ToolRoutePrepared: no backendRefs, so a policy can attach before traffic.
	ToolRoutePrepared ToolRouteMode = iota
	// ToolRoutePublished: one backendRef to the AgentgatewayBackend.
	ToolRoutePublished
)

// toolNameRegexp validates tool names per amendment A1.2: [A-Za-z0-9_.-]{1,64}
var toolNameRegexp = regexp.MustCompile(`^[A-Za-z0-9_.-]{1,64}$`)

// ValidateToolName reports whether a tool name matches the allowed grammar.
// Amendment A1.2: [A-Za-z0-9_.-]{1,64}, at most 64 characters.
func ValidateToolName(name string) bool {
	return toolNameRegexp.MatchString(name)
}

// RenderToolRoute renders the HTTPRoute for tool policy.
//
// mode is ToolRoutePrepared (no backendRefs) or ToolRoutePublished (with backend).
// backendName is the AgentgatewayBackend name, used only when published.
// agentUID is the Agent's UID for provenance labels.
func RenderToolRoute(
	agentName, agentNamespace, agentUID string,
	gw GatewayConfig,
	mode ToolRouteMode,
	backendName string,
) *gatewayv1.HTTPRoute {
	group := gatewayv1.Group(gatewayv1.GroupName)
	gwKind := gatewayv1.Kind("Gateway")
	gwNS := gatewayv1.Namespace(gw.Namespace)
	section := gatewayv1.SectionName(ToolsListenerName)

	routeName := ToolManagedName(agentName, agentNamespace)
	hostname := ToolHostname(agentName, agentNamespace, gw.HostnameSuffix)

	route := &gatewayv1.HTTPRoute{
		ObjectMeta: metav1.ObjectMeta{
			Name:      routeName,
			Namespace: gw.Namespace,
			Labels: map[string]string{
				LabelAgent:          agentName,
				LabelAgentNamespace: agentNamespace,
				LabelAgentUID:       agentUID,
			},
		},
		Spec: gatewayv1.HTTPRouteSpec{
			CommonRouteSpec: gatewayv1.CommonRouteSpec{
				ParentRefs: []gatewayv1.ParentReference{{
					Group:       &group,
					Kind:        &gwKind,
					Name:        gatewayv1.ObjectName(gw.Name),
					Namespace:   &gwNS,
					SectionName: &section,
				}},
			},
			Hostnames: []gatewayv1.Hostname{
				gatewayv1.Hostname(hostname),
			},
			Rules: []gatewayv1.HTTPRouteRule{{
				Matches: []gatewayv1.HTTPRouteMatch{{
					Path: &gatewayv1.HTTPPathMatch{
						Type:  ptr(gatewayv1.PathMatchPathPrefix),
						Value: ptr("/"),
					},
				}},
			}},
		},
	}

	if mode == ToolRoutePublished && backendName != "" {
		backendGroup := gatewayv1.Group("agentgateway.dev")
		backendKind := gatewayv1.Kind("AgentgatewayBackend")
		route.Spec.Rules[0].BackendRefs = []gatewayv1.HTTPBackendRef{{
			BackendRef: gatewayv1.BackendRef{
				BackendObjectReference: gatewayv1.BackendObjectReference{
					Group: &backendGroup,
					Kind:  &backendKind,
					Name:  gatewayv1.ObjectName(backendName),
				},
			},
		}}
	}

	return route
}

// renderToolBindingRoute renders the route of one binding: RenderToolRoute
// under the binding's own object name and host (design 35).
func renderToolBindingRoute(agent *assaydv1alpha1.Agent, hostPrefix string, gw GatewayConfig, mode ToolRouteMode, backendName string) *gatewayv1.HTTPRoute {
	route := RenderToolRoute(agent.Name, agent.Namespace, string(agent.UID), gw, mode, backendName)
	route.Name = ToolBindingObjectName(agent.Name, agent.Namespace, hostPrefix)
	route.Spec.Hostnames = []gatewayv1.Hostname{
		gatewayv1.Hostname(ToolBindingHostname(agent.Name, agent.Namespace, hostPrefix, gw.HostnameSuffix)),
	}
	return route
}

// RenderToolPolicy renders the AgentgatewayPolicy for tool authorization and
// optional rate limiting.
//
// allowedTools is the list of tool names allowed for this Agent.
// rateLimitPerMinute is 0 to disable, or 1-10000 for requests/minute.
// routeName is the HTTPRoute this policy targets.
// agentUID is the Agent's UID for provenance labels.
func RenderToolPolicy(
	agentName, agentNamespace, agentUID string,
	gw GatewayConfig,
	allowedTools []string,
	rateLimitPerMinute int32,
	routeName string,
) *unstructured.Unstructured {
	policyName := ToolManagedName(agentName, agentNamespace)

	// Build the membership expression for mcp.tool.name
	// Sort for determinism and quote defensively
	sorted := make([]string, len(allowedTools))
	copy(sorted, allowedTools)
	sort.Strings(sorted)

	var exprs []string
	for _, tool := range sorted {
		// Design 30: "Safe CEL quoting: A1.2's grammar has no quote or backslash,
		// but still escape defensively and test it."
		quoted := quoteCELString(tool)
		exprs = append(exprs, fmt.Sprintf(`mcp.tool.name == %s`, quoted))
	}
	// Join with || to form the OR membership predicate
	matchExpr := strings.Join(exprs, " || ")

	// Build the policy spec
	spec := map[string]any{
		"targetRefs": []any{
			map[string]any{
				"group": gatewayv1.GroupName,
				"kind":  "HTTPRoute",
				"name":  routeName,
			},
		},
		"backend": map[string]any{
			"mcp": map[string]any{
				"authorization": map[string]any{
					"action": "Require",
					"policy": map[string]any{
						"matchExpressions": []any{matchExpr},
					},
				},
			},
		},
	}

	// Add rate limit if set.
	// Design 30 §Route and policy staging: when rateLimitPerMinute is set,
	// traffic.rateLimit.conditional[].policy.local is an ARRAY (vendored CRD
	// 1.8.1 defines it with "items"), matching the gate test fixture.
	if rateLimitPerMinute > 0 {
		spec["traffic"] = map[string]any{
			"rateLimit": map[string]any{
				"conditional": []any{
					map[string]any{
						"condition": `mcp.methodName == "tools/call"`,
						"policy": map[string]any{
							// local is an ARRAY of rate limit rules per the CRD schema
							"local": []any{
								map[string]any{
									"requests": int64(rateLimitPerMinute),
									"unit":     "Minutes",
									"key":      "source.address",
								},
							},
						},
					},
				},
			},
		}
	}

	return &unstructured.Unstructured{
		Object: map[string]any{
			"apiVersion": "agentgateway.dev/v1alpha1",
			"kind":       "AgentgatewayPolicy",
			"metadata": map[string]any{
				"name":      policyName,
				"namespace": gw.Namespace,
				"labels": map[string]any{
					LabelAgent:          agentName,
					LabelAgentNamespace: agentNamespace,
					LabelAgentUID:       agentUID,
				},
			},
			"spec": spec,
		},
	}
}

// quoteCELString quotes a string for use in a CEL expression.
// Amendment A1.2's grammar [A-Za-z0-9_.-]{1,64} has no quote or backslash,
// but we escape defensively: \ -> \\, " -> \", ' -> \'
func quoteCELString(s string) string {
	var b strings.Builder
	b.WriteByte('"')
	for _, c := range s {
		switch c {
		case '\\':
			b.WriteString(`\\`)
		case '"':
			b.WriteString(`\"`)
		case '\'':
			b.WriteString(`\'`)
		default:
			b.WriteRune(c)
		}
	}
	b.WriteByte('"')
	return b.String()
}

// ExtractPolicyRateLimit extracts the rate limit from a rendered policy.
// Returns 0 if no rate limit is set.
func ExtractPolicyRateLimit(policy *unstructured.Unstructured) int32 {
	if policy == nil {
		return 0
	}
	traffic, _, _ := unstructured.NestedMap(policy.Object, "spec", "traffic")
	if traffic == nil {
		return 0
	}
	rateLimit, _, _ := unstructured.NestedMap(traffic, "rateLimit")
	if rateLimit == nil {
		return 0
	}
	conditional, _, _ := unstructured.NestedSlice(rateLimit, "conditional")
	if len(conditional) == 0 {
		return 0
	}
	first, _ := conditional[0].(map[string]any)
	if first == nil {
		return 0
	}
	policyMap, _ := first["policy"].(map[string]any)
	if policyMap == nil {
		return 0
	}
	// local is an array per the CRD schema
	localSlice, _ := policyMap["local"].([]any)
	if len(localSlice) == 0 {
		return 0
	}
	local, _ := localSlice[0].(map[string]any)
	if local == nil {
		return 0
	}
	requests, _ := local["requests"].(int64)
	return int32(requests)
}

// ExtractPolicyAllowedTools extracts the allowed tools from a rendered policy.
// Returns nil if no authorization is set.
func ExtractPolicyAllowedTools(policy *unstructured.Unstructured) []string {
	if policy == nil {
		return nil
	}
	backend, _, _ := unstructured.NestedMap(policy.Object, "spec", "backend")
	if backend == nil {
		return nil
	}
	mcp, _ := backend["mcp"].(map[string]any)
	if mcp == nil {
		return nil
	}
	auth, _ := mcp["authorization"].(map[string]any)
	if auth == nil {
		return nil
	}
	policyMap, _ := auth["policy"].(map[string]any)
	if policyMap == nil {
		return nil
	}
	exprs, _ := policyMap["matchExpressions"].([]any)
	if len(exprs) == 0 {
		return nil
	}

	// Parse the expression to extract tool names
	// Format: mcp.tool.name == "tool1" || mcp.tool.name == "tool2"
	expr, _ := exprs[0].(string)
	if expr == "" {
		return nil
	}

	// Extract quoted tool names
	var tools []string
	re := regexp.MustCompile(`mcp\.tool\.name == "([^"]*)"`)
	matches := re.FindAllStringSubmatch(expr, -1)
	for _, m := range matches {
		if len(m) > 1 {
			tools = append(tools, m[1])
		}
	}
	return tools
}
