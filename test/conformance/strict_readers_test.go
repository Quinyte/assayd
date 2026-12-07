//go:build !cluster

// SPDX-FileCopyrightText: 2026 Quinyte
// SPDX-License-Identifier: Apache-2.0

// Unit tests for the strict status readers used by the tool policy gate.
// These readers check identity fields that the shared readers deliberately ignore
// for compatibility with legacy policyReport behavior.
package conformance

import (
	"testing"

	"github.com/Quinyte/assayd/internal/controller"
)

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

// routeParentData is a parsed route parent for the strict reader.
type routeParentData struct {
	ControllerName               string
	Group, Kind, Name, Namespace string
	Conditions                   []conditionData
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
	pGroup := p.Group
	if pGroup == "" {
		pGroup = "gateway.networking.k8s.io"
	}
	pKind := p.Kind
	if pKind == "" {
		pKind = "Gateway"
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

func TestStrictPolicyIdentity(t *testing.T) {
	for _, tc := range []struct {
		name   string
		data   policyAncestorData
		gwNS   string
		gw     string
		wantOK bool
	}{
		{
			name: "real Gateway with correct controller",
			data: policyAncestorData{
				Group: "gateway.networking.k8s.io", Kind: "Gateway",
				Name: "my-gw", Namespace: "my-ns",
				ControllerName: controller.AgentgatewayControllerName,
			},
			gwNS: "my-ns", gw: "my-gw",
			wantOK: true,
		},
		{
			name: "real Gateway with WRONG controller",
			data: policyAncestorData{
				Group: "gateway.networking.k8s.io", Kind: "Gateway",
				Name: "my-gw", Namespace: "my-ns",
				ControllerName: "some-other-controller",
			},
			gwNS: "my-ns", gw: "my-gw",
			wantOK: false, // MUTATION: drop strict check → this passes
		},
		{
			name: "synthetic ancestor (StatusSummary) is always OK",
			data: policyAncestorData{
				Group: "agentgateway.dev", Kind: "Gateway",
				Name: "StatusSummary", Namespace: "",
				ControllerName: "",
			},
			gwNS: "my-ns", gw: "my-gw",
			wantOK: true,
		},
		{
			name: "wrong Gateway name",
			data: policyAncestorData{
				Group: "gateway.networking.k8s.io", Kind: "Gateway",
				Name: "other-gw", Namespace: "my-ns",
				ControllerName: controller.AgentgatewayControllerName,
			},
			gwNS: "my-ns", gw: "my-gw",
			wantOK: false,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := strictPolicyIdentityOK(tc.data, tc.gwNS, tc.gw)
			if got != tc.wantOK {
				t.Errorf("strictPolicyIdentityOK() = %v, want %v", got, tc.wantOK)
			}
		})
	}
}

func TestStrictRouteIdentity(t *testing.T) {
	for _, tc := range []struct {
		name   string
		data   routeParentData
		gwNS   string
		gw     string
		wantOK bool
	}{
		{
			name: "correct identity",
			data: routeParentData{
				ControllerName: controller.AgentgatewayControllerName,
				Group: "gateway.networking.k8s.io", Kind: "Gateway",
				Name: "my-gw", Namespace: "my-ns",
			},
			gwNS: "my-ns", gw: "my-gw",
			wantOK: true,
		},
		{
			name: "WRONG controller",
			data: routeParentData{
				ControllerName: "some-other-controller",
				Group: "gateway.networking.k8s.io", Kind: "Gateway",
				Name: "my-gw", Namespace: "my-ns",
			},
			gwNS: "my-ns", gw: "my-gw",
			wantOK: false,
		},
		{
			name: "WRONG group",
			data: routeParentData{
				ControllerName: controller.AgentgatewayControllerName,
				Group: "some.other.group", Kind: "Gateway",
				Name: "my-gw", Namespace: "my-ns",
			},
			gwNS: "my-ns", gw: "my-gw",
			wantOK: false, // MUTATION: drop strict group check → this passes
		},
		{
			name: "WRONG kind",
			data: routeParentData{
				ControllerName: controller.AgentgatewayControllerName,
				Group: "gateway.networking.k8s.io", Kind: "HTTPRoute",
				Name: "my-gw", Namespace: "my-ns",
			},
			gwNS: "my-ns", gw: "my-gw",
			wantOK: false, // MUTATION: drop strict kind check → this passes
		},
		{
			name: "empty group defaults to gateway.networking.k8s.io",
			data: routeParentData{
				ControllerName: controller.AgentgatewayControllerName,
				Group: "", Kind: "Gateway",
				Name: "my-gw", Namespace: "my-ns",
			},
			gwNS: "my-ns", gw: "my-gw",
			wantOK: true,
		},
		{
			name: "empty kind defaults to Gateway",
			data: routeParentData{
				ControllerName: controller.AgentgatewayControllerName,
				Group: "gateway.networking.k8s.io", Kind: "",
				Name: "my-gw", Namespace: "my-ns",
			},
			gwNS: "my-ns", gw: "my-gw",
			wantOK: true,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := strictRouteIdentityOK(tc.data, tc.gwNS, tc.gw)
			if got != tc.wantOK {
				t.Errorf("strictRouteIdentityOK() = %v, want %v", got, tc.wantOK)
			}
		})
	}
}
