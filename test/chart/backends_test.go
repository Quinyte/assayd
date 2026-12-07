// SPDX-FileCopyrightText: 2026 Quinyte
// SPDX-License-Identifier: Apache-2.0

package chart

import (
	"reflect"
	"sort"
	"strings"
	"testing"
)

// Design 07 A8: admission.backendWriters reaches assayd-gateway-backends, and
// only it. What the rule DOES for each identity is measured against a real API
// server in test/envtest (admission_backends_test.go); this pins what the chart
// says.

func backendPolicy(t *testing.T, args ...string) map[string]any {
	t.Helper()
	p := byName(render(t, args...), "ValidatingAdmissionPolicy")["assayd-gateway-backends"]
	if p == nil {
		t.Fatal("the chart renders no ValidatingAdmissionPolicy assayd-gateway-backends (design 07 A8)")
	}
	return p
}

func TestTheBackendWritersReachTheBackendReservation(t *testing.T) {
	// Default: system:masters in groups, no users, plus the operator.
	def := backendPolicy(t)
	writer := variable(t, def, "writer")
	if !strings.Contains(writer, `"`+operatorSA+`"`) {
		t.Errorf("the backend reservation does not admit the operator: %s", writer)
	}
	if !strings.Contains(writer, `"system:masters"`) {
		t.Errorf("the default backend reservation does not admit system:masters: %s", writer)
	}

	// Set: users into the username list and groups into the group list.
	docs := render(t,
		"--set", "admission.backendWriters.users={backend-author}",
		"--set", "admission.backendWriters.groups={backend-authors}")
	policies := byName(docs, "ValidatingAdmissionPolicy")
	want := `request.userInfo.username in ["` + operatorSA + `","backend-author"]`
	if got := variable(t, policies["assayd-gateway-backends"], "writer"); !strings.Contains(got, want) {
		t.Errorf("admission.backendWriters users renders %s, want it to contain %s", got, want)
	}
	if !strings.Contains(variable(t, policies["assayd-gateway-backends"], "writer"), `"backend-authors"`) {
		t.Errorf("admission.backendWriters groups not in writer: %s",
			variable(t, policies["assayd-gateway-backends"], "writer"))
	}

	// A backend writer is not an operator anywhere: not for namespace labels,
	// not for AgentgatewayPolicies, not a key writer, not a tool route writer.
	for policy, v := range map[string]string{
		"assayd-namespace-labels": "operator",
		"assayd-gateway-policies": "operator",
		"assayd-api-keys":         "writer",
		"assayd-gateway-routes":   "operator",
	} {
		if got := variable(t, policies[policy], v); strings.Contains(got, "backend-author") {
			t.Errorf("a backend writer reaches %s's %s: %s", policy, v, got)
		}
	}

	// The reservation is cluster-wide: a backend in any namespace can name a
	// cross-namespace static host.
	spec := dig(def, "spec")
	if sel := dig(dig(spec, "matchConstraints"), "namespaceSelector"); len(sel) != 0 {
		t.Errorf("assayd-gateway-backends matches namespaces by %v; it must match every namespace", sel)
	}

	// Matches agentgatewaybackends only.
	var resources []string
	for _, r := range toList(dig(spec, "matchConstraints")["resourceRules"]) {
		rm, _ := r.(map[string]any)
		resources = append(resources, toStrings(rm["resources"])...)
	}
	sort.Strings(resources)
	if !reflect.DeepEqual(resources, []string{"agentgatewaybackends"}) {
		t.Errorf("assayd-gateway-backends matches %v, want exactly agentgatewaybackends", resources)
	}

	// A no-op UPDATE is not a write.
	if touched := variable(t, def, "touched"); !strings.Contains(touched, "oldObject == null") {
		t.Errorf("touched does not treat a CREATE as a write: %s", touched)
	}

	// The refusal message names the reservation.
	for _, v := range toList(spec["validations"]) {
		vm, _ := v.(map[string]any)
		msg := toStr(vm["message"])
		if !strings.Contains(msg, "admission.backendWriters") {
			t.Errorf("validation message does not name admission.backendWriters: %s", msg)
		}
	}

	// Binding denies.
	if got := toStrings(dig(byName(docs, "ValidatingAdmissionPolicyBinding")["assayd-gateway-backends"],
		"spec")["validationActions"]); !reflect.DeepEqual(got, []string{"Deny"}) {
		t.Errorf("assayd-gateway-backends's binding has validationActions %v; want Deny", got)
	}
}

func TestTheRunNamespaceRoutesReservation(t *testing.T) {
	docs := render(t)
	pol := byName(docs, "ValidatingAdmissionPolicy")["assayd-run-namespace-routes"]
	if pol == nil {
		t.Fatal("the chart renders no ValidatingAdmissionPolicy assayd-run-namespace-routes (design 07 A8)")
	}

	// The operator is the only identity admitted.
	operator := variable(t, pol, "operator")
	if !strings.Contains(operator, `"`+operatorSA+`"`) {
		t.Errorf("the run-namespace-routes reservation does not admit the operator: %s", operator)
	}

	// It selects run namespaces.
	spec := dig(pol, "spec")
	sel := dig(dig(spec, "matchConstraints"), "namespaceSelector", "matchLabels")
	if sel["assayd.dev/run-namespace"] != "true" {
		t.Errorf("assayd-run-namespace-routes does not select run namespaces: %v", sel)
	}

	// Matches httproutes and grpcroutes.
	var resources []string
	for _, r := range toList(dig(spec, "matchConstraints")["resourceRules"]) {
		rm, _ := r.(map[string]any)
		resources = append(resources, toStrings(rm["resources"])...)
	}
	sort.Strings(resources)
	if !reflect.DeepEqual(resources, []string{"grpcroutes", "httproutes"}) {
		t.Errorf("assayd-run-namespace-routes matches %v, want httproutes and grpcroutes", resources)
	}

	// A no-op UPDATE is not a write.
	if touched := variable(t, pol, "touched"); !strings.Contains(touched, "oldObject == null") {
		t.Errorf("touched does not treat a CREATE as a write: %s", touched)
	}

	// The refusal message describes the issue.
	for _, v := range toList(spec["validations"]) {
		vm, _ := v.(map[string]any)
		msg := toStr(vm["message"])
		if !strings.Contains(msg, "run namespace") {
			t.Errorf("validation message does not mention run namespace: %s", msg)
		}
	}

	// Binding denies.
	if got := toStrings(dig(byName(docs, "ValidatingAdmissionPolicyBinding")["assayd-run-namespace-routes"],
		"spec")["validationActions"]); !reflect.DeepEqual(got, []string{"Deny"}) {
		t.Errorf("assayd-run-namespace-routes's binding has validationActions %v; want Deny", got)
	}
}
