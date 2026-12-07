// SPDX-FileCopyrightText: 2026 Quinyte
// SPDX-License-Identifier: Apache-2.0

package conformance

import "github.com/Quinyte/assayd/internal/controller"

// The identity predicates the tool-policy gate's strict status readers apply
// (tool_policy_cluster_test.go). They live in an untagged file so the offline
// unit tests (strict_readers_test.go) exercise the same functions the
// cluster-tagged gate calls: a mutation here fails `make conformance`.

// policyAncestorData is a parsed policy ancestor for the strict reader.
type policyAncestorData struct {
	Group, Kind, Name, Namespace string
	ControllerName               string
	Conditions                   []conditionData
}

type conditionData struct {
	Type, Status, Reason, Message string
	ObservedGeneration            int64
}

// routeParentData is a parsed route parent for the strict reader. Group and
// Kind are pointers because Gateway API defaults only an OMITTED field: an
// explicit empty group is the core API group, not gateway.networking.k8s.io.
type routeParentData struct {
	ControllerName  string
	Group, Kind     *string
	Name, Namespace string
	Conditions      []conditionData
}

// strictPolicyIdentityOK checks that the policy ancestor has the expected
// controller name. Returns false if the identity is wrong.
func strictPolicyIdentityOK(a policyAncestorData, gwNS, gw string) bool {
	// The synthetic ancestor is internal; controllerName is not checked.
	if a.Group == "agentgateway.dev" && a.Name == "StatusSummary" {
		return true
	}
	// The real Gateway ancestor must match the agentgateway controller name.
	if a.Group == "gateway.networking.k8s.io" && a.Kind == "Gateway" &&
		a.Name == gw && a.Namespace == gwNS &&
		a.ControllerName == controller.AgentgatewayControllerName {
		return true
	}
	return false
}

// strictRouteIdentityOK checks that the route parent has the expected
// group, kind, and controller name. Returns false if the identity is wrong.
func strictRouteIdentityOK(p routeParentData, gwNS, gw string) bool {
	// Gateway API defaults: group defaults to gateway.networking.k8s.io, kind to Gateway.
	pGroup := "gateway.networking.k8s.io"
	if p.Group != nil {
		pGroup = *p.Group
	}
	pKind := "Gateway"
	if p.Kind != nil {
		pKind = *p.Kind
	}
	pns := p.Namespace
	// An absent namespace means the route's namespace (not relevant here, we pass explicitly)

	if p.ControllerName != controller.AgentgatewayControllerName ||
		pGroup != "gateway.networking.k8s.io" || pKind != "Gateway" ||
		p.Name != gw || pns != gwNS {
		return false
	}
	return true
}
