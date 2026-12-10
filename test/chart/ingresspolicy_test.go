// SPDX-FileCopyrightText: 2026 Quinyte
// SPDX-License-Identifier: Apache-2.0

package chart

import (
	"encoding/json"
	"reflect"
	"slices"
	"strings"
	"testing"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

func TestIngressPolicyRejectsInvalidOptIn(t *testing.T) {
	for _, tc := range []struct{ gateway, json, want string }{
		{"false", `{"enabled":true,"gatewayPodLabels":{"app":"proxy"}}`, "requires gateway.enabled=true"},
		{"true", `{"enabled":true}`, "gatewayPodLabels"},
		{"true", `{"enabled":true,"gatewayPodLabels":[]}`, "gatewayPodLabels"},
		{"true", `{"enabled":true,"gatewayPodLabels":{"app":true}}`, "must be a string"},
		{"true", `{"enabled":"false","gatewayPodLabels":{"app":"proxy"}}`, "enabled must be a boolean"},
		{"true", `{"enabled":true,"gatewayPodLabels":{"Upper/label":"proxy"}}`, "invalid Kubernetes label key"},
		{"true", `{"enabled":true,"gatewayPodLabels":{"app":"proxy,other=label"}}`, "invalid Kubernetes label value"},
		{"true", `{"enabled":true,"gatewayPodLabels":{"app":"` + strings.Repeat("x", 64) + `"}}`, "invalid Kubernetes label value"},
		{"true", `{"enabled":true,"gatewayPodLabels":{"` + strings.Repeat("x", 64) + `":"ok"}}`, "invalid Kubernetes label key"},
	} {
		_, err := helmTemplate(t, "--set", "gateway.enabled="+tc.gateway, "--set", "gateway.servingUrl=http://gw.example:8080",
			"--set-json", "gateway.ingressPolicy="+tc.json)
		if err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("ingressPolicy=%s: got %v, want refusal naming %q", tc.json, err, tc.want)
		}
	}
}

func TestIngressPolicyDisabledByDefault(t *testing.T) {
	if got := ingressRBAC(t, render(t)); len(got) != 0 {
		t.Errorf("default install grants NetworkPolicy permissions: %v", got)
	}
	for _, a := range operatorArgs(t) {
		if strings.HasPrefix(a, "--ingress-policy-enabled") || strings.HasPrefix(a, "--gateway-pod-labels") || strings.HasPrefix(a, "--operator-pod-labels") {
			t.Errorf("default install passes ingress policy argument %s", a)
		}
	}
}

func TestIngressPolicyOptInRendersExactRBACAndSelectors(t *testing.T) {
	args := []string{"--set", "gateway.enabled=true", "--set", "gateway.servingUrl=http://gw.example:8080", "--set", "gateway.ingressPolicy.enabled=true",
		"--set-json", `gateway.ingressPolicy.gatewayPodLabels={"empty":"","gateway.networking.k8s.io/gateway-name":"assayd"}`}
	docs := render(t, args...)
	want := []map[string]any{
		{"apiGroups": []any{"networking.k8s.io"}, "resources": []any{"networkpolicies"}, "verbs": []any{"create"}},
		{"apiGroups": []any{"networking.k8s.io"}, "resources": []any{"networkpolicies"}, "resourceNames": []any{"assayd-ingress"}, "verbs": []any{"get", "update"}},
	}
	if got := ingressRBAC(t, docs); !reflect.DeepEqual(got, want) {
		t.Fatalf("opt-in NetworkPolicy rules = %#v, want %#v", got, want)
	}
	var wantOperator map[string]string
	for _, d := range docs {
		if d["kind"] == "Deployment" && nameOf(d) == "assayd-agent-operator" {
			var err error
			wantOperator, _, err = unstructured.NestedStringMap(d, "spec", "selector", "matchLabels")
			if err != nil {
				t.Fatal(err)
			}
		}
	}
	if len(wantOperator) == 0 {
		t.Fatal("operator Deployment selector absent")
	}
	operator := operatorArgs(t, args...)
	if !slices.Contains(operator, "--ingress-policy-enabled=true") {
		t.Fatal("operator ingress policy flag absent")
	}
	for flag, want := range map[string]map[string]string{
		"--gateway-pod-labels=":  {"empty": "", "gateway.networking.k8s.io/gateway-name": "assayd"},
		"--operator-pod-labels=": wantOperator,
	} {
		var got map[string]string
		for _, arg := range operator {
			if raw, ok := strings.CutPrefix(arg, flag); ok {
				if err := json.Unmarshal([]byte(raw), &got); err != nil {
					t.Fatalf("%s: %v", flag, err)
				}
			}
		}
		if !reflect.DeepEqual(got, want) {
			t.Errorf("%s%v; want %v", flag, got, want)
		}
	}
}

func ingressRBAC(t *testing.T, docs []map[string]any) []map[string]any {
	t.Helper()
	var out []map[string]any
	for _, d := range docs {
		if d["kind"] != "ClusterRole" && d["kind"] != "Role" {
			continue
		}
		for _, raw := range d["rules"].([]any) {
			r := raw.(map[string]any)
			resources, _ := r["resources"].([]any)
			if !slices.Contains(resources, "networkpolicies") {
				continue
			}
			if d["kind"] != "ClusterRole" || nameOf(d) != "assayd-agent-operator" {
				t.Fatalf("unexpected NetworkPolicy grant in %s/%s", d["kind"], nameOf(d))
			}
			out = append(out, r)
		}
	}
	return out
}
