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
				Group:          ptr("gateway.networking.k8s.io"), Kind: ptr("Gateway"),
				Name: "my-gw", Namespace: "my-ns",
			},
			gwNS: "my-ns", gw: "my-gw",
			wantOK: true,
		},
		{
			name: "WRONG controller",
			data: routeParentData{
				ControllerName: "some-other-controller",
				Group:          ptr("gateway.networking.k8s.io"), Kind: ptr("Gateway"),
				Name: "my-gw", Namespace: "my-ns",
			},
			gwNS: "my-ns", gw: "my-gw",
			wantOK: false,
		},
		{
			name: "WRONG group",
			data: routeParentData{
				ControllerName: controller.AgentgatewayControllerName,
				Group:          ptr("some.other.group"), Kind: ptr("Gateway"),
				Name: "my-gw", Namespace: "my-ns",
			},
			gwNS: "my-ns", gw: "my-gw",
			wantOK: false, // MUTATION: drop strict group check → this passes
		},
		{
			name: "WRONG kind",
			data: routeParentData{
				ControllerName: controller.AgentgatewayControllerName,
				Group:          ptr("gateway.networking.k8s.io"), Kind: ptr("HTTPRoute"),
				Name: "my-gw", Namespace: "my-ns",
			},
			gwNS: "my-ns", gw: "my-gw",
			wantOK: false, // MUTATION: drop strict kind check → this passes
		},
		{
			name: "OMITTED group defaults to gateway.networking.k8s.io",
			data: routeParentData{
				ControllerName: controller.AgentgatewayControllerName,
				Kind:           ptr("Gateway"),
				Name:           "my-gw", Namespace: "my-ns",
			},
			gwNS: "my-ns", gw: "my-gw",
			wantOK: true,
		},
		{
			name: "EXPLICIT empty group is the core group, not Gateway API",
			data: routeParentData{
				ControllerName: controller.AgentgatewayControllerName,
				Group:          ptr(""), Kind: ptr("Gateway"),
				Name: "my-gw", Namespace: "my-ns",
			},
			gwNS: "my-ns", gw: "my-gw",
			wantOK: false, // MUTATION: default an explicit "" like an omitted group → this passes
		},
		{
			name: "OMITTED kind defaults to Gateway",
			data: routeParentData{
				ControllerName: controller.AgentgatewayControllerName,
				Group:          ptr("gateway.networking.k8s.io"),
				Name:           "my-gw", Namespace: "my-ns",
			},
			gwNS: "my-ns", gw: "my-gw",
			wantOK: true,
		},
		{
			name: "EXPLICIT empty kind is not Gateway",
			data: routeParentData{
				ControllerName: controller.AgentgatewayControllerName,
				Group:          ptr("gateway.networking.k8s.io"), Kind: ptr(""),
				Name: "my-gw", Namespace: "my-ns",
			},
			gwNS: "my-ns", gw: "my-gw",
			wantOK: false,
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

func ptr(s string) *string { return &s }
