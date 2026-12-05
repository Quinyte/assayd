// SPDX-FileCopyrightText: 2026 Quinyte
// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"context"
	"strings"
	"testing"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	gatewayv1 "sigs.k8s.io/gateway-api/apis/v1"
)

// A gatewayPolicyReads with no uncached reader reads through its client, as
// (*AgentReconciler).reader did before the reads moved (design 16 §1.1 step
// 4): in envtest the client itself is uncached and Reader is nil. Without the
// fallback, the moved bodies would call a method on a nil reader and panic.
func TestGatewayPolicyReadsFallBackToTheClient(t *testing.T) {
	scheme := runtime.NewScheme()
	if err := gatewayv1.Install(scheme); err != nil {
		t.Fatal(err)
	}
	gw := &gatewayv1.Gateway{ObjectMeta: metav1.ObjectMeta{Name: "assayd", Namespace: "assayd-gateway"}}
	c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(gw).Build()

	reads := gatewayPolicyReads{Client: c,
		Gateway: GatewayConfig{Enabled: true, Name: "assayd", Namespace: "assayd-gateway"}}
	if got := reads.reader(); got != c {
		t.Fatalf("a nil uncached reader resolved to %v, not the client", got)
	}
	// The Gateway get goes through reader(): it finds the Gateway the client
	// holds, so the Gateway is not reported unreadable.
	out := reads.gatewayAuthPolicies(context.Background(), "agent.team.example")
	if strings.Contains(out.unreadable, "Gateway assayd-gateway/assayd") {
		t.Errorf("the Gateway was not read through the client: %s", out.unreadable)
	}

	r := &AgentReconciler{Client: c}
	if got := r.reader(); got != c {
		t.Errorf("(*AgentReconciler).reader with no Reader resolved to %v, not the client", got)
	}
	uncached := fake.NewClientBuilder().WithScheme(scheme).Build()
	r.Reader = uncached
	if got := r.reader(); got != uncached {
		t.Errorf("(*AgentReconciler).reader ignored its Reader")
	}
	if got := r.policyReads().reader(); got != uncached {
		t.Errorf("policyReads did not carry the reconciler's Reader")
	}
}

// policyReadScript is a mock uncached reader for gatewayAuthPolicies that
// returns a Gateway and a list of policies on the first call.
type policyReadScript struct {
	client.Reader
	gw       *gatewayv1.Gateway
	policies []unstructured.Unstructured
}

func (s *policyReadScript) Get(_ context.Context, _ client.ObjectKey, obj client.Object, _ ...client.GetOption) error {
	if g, ok := obj.(*gatewayv1.Gateway); ok && s.gw != nil {
		*g = *s.gw
		return nil
	}
	return nil
}

func (s *policyReadScript) List(_ context.Context, list client.ObjectList, _ ...client.ListOption) error {
	if ul, ok := list.(*unstructured.UnstructuredList); ok {
		ul.Items = s.policies
		return nil
	}
	return nil
}

// TestUnclassifiedWideningPopulatedThroughReader tests that a policy with
// unclassified fields that widens has those fields tracked in
// unclassifiedWidening when read through the full gatewayAuthPolicies path.
// This is a mutation test: deleting the unclassifiedWidening assignment in
// gatewayAuthPolicies (~line 387) must cause this test to fail.
func TestUnclassifiedWideningPopulatedThroughReader(t *testing.T) {
	// A Gateway with a listener the policy can target.
	gw := &gatewayv1.Gateway{
		ObjectMeta: metav1.ObjectMeta{Name: "assayd", Namespace: "gw"},
		Spec: gatewayv1.GatewaySpec{Listeners: []gatewayv1.Listener{
			{Name: GatewayListenerName, Port: 80},
		}},
	}

	// A policy with traffic.compression (unclassified in design 03) targeting
	// the Gateway.
	unstructuredPolicy := policySpec(map[string]any{
		"targetRefs": []any{
			map[string]any{"kind": "Gateway", "name": "assayd", "group": string(gatewayv1.GroupName)},
		},
		"traffic": map[string]any{
			"compression": map[string]any{"enabled": true},
		},
	})
	unstructuredPolicy.SetName("compression-only")
	unstructuredPolicy.SetNamespace("gw")
	unstructuredPolicy.SetAPIVersion("agentgateway.dev/v1")
	unstructuredPolicy.SetKind("AgentgatewayPolicy")

	// Use the mock reader to inject the Gateway and policy.
	reads := gatewayPolicyReads{
		uncached: &policyReadScript{gw: gw, policies: []unstructured.Unstructured{*unstructuredPolicy}},
		Gateway:  GatewayConfig{Enabled: true, Name: "assayd", Namespace: "gw"},
	}
	out := reads.gatewayAuthPolicies(context.Background(), "agent.team.example")

	// The policy should be in policies and widening.
	if len(out.policies) != 1 || out.policies[0] != "gw/compression-only" {
		t.Errorf("policies=%v, want [gw/compression-only]", out.policies)
	}
	if len(out.widening) != 1 || out.widening[0] != "gw/compression-only" {
		t.Errorf("widening=%v, want [gw/compression-only]", out.widening)
	}

	// MUTATION TEST: unclassifiedWidening must be populated.
	// Deleting the assignment at ~authabove.go:387 makes this fail.
	if out.unclassifiedWidening == nil {
		t.Fatalf("unclassifiedWidening is nil; deleting the assignment in gatewayAuthPolicies " +
			"would cause this. It must be populated for policies that widen due to unclassified fields.")
	}
	fields, ok := out.unclassifiedWidening["gw/compression-only"]
	if !ok {
		t.Errorf("unclassifiedWidening has no entry for gw/compression-only; got %v", out.unclassifiedWidening)
	}
	if len(fields) != 1 || fields[0] != "traffic.compression" {
		t.Errorf("unclassifiedWidening[gw/compression-only]=%v, want [traffic.compression]", fields)
	}

	// Since this is unclassified-only (no classified counting field),
	// unclassifiedOnly should also be populated.
	if out.unclassifiedOnly == nil {
		t.Fatalf("unclassifiedOnly is nil")
	}
	fields, ok = out.unclassifiedOnly["gw/compression-only"]
	if !ok {
		t.Errorf("unclassifiedOnly has no entry for gw/compression-only; got %v", out.unclassifiedOnly)
	}
	if len(fields) != 1 || fields[0] != "traffic.compression" {
		t.Errorf("unclassifiedOnly[gw/compression-only]=%v, want [traffic.compression]", fields)
	}

	// And the message should be hedged.
	gwConfig := GatewayConfig{Namespace: "gw", Name: "assayd"}
	wMsg := out.wideningMessage(gwConfig)
	if !strings.Contains(wMsg, "CANNOT BE ESTABLISHED") {
		t.Errorf("wideningMessage should say CANNOT BE ESTABLISHED; got %q", wMsg)
	}
}

// TestCompressionPlusAuthThroughReader tests that a policy with API-key
// authentication (classified counting, but doesn't widen) plus compression
// (unclassified widening) correctly reports: unclassifiedWidening is populated,
// but classifiedWidening is NOT (auth doesn't widen). The served-Agent hedge
// must remain because compression's effect cannot be established.
//
// MUTATION TEST: restricting the unclassifiedWidening assignment to
// !hasClassified must fail this test, because even with auth (hasClassified=true),
// compression still contributes to unclassifiedWidening.
func TestCompressionPlusAuthThroughReader(t *testing.T) {
	gw := &gatewayv1.Gateway{
		ObjectMeta: metav1.ObjectMeta{Name: "assayd", Namespace: "gw"},
		Spec: gatewayv1.GatewaySpec{Listeners: []gatewayv1.Listener{
			{Name: GatewayListenerName, Port: 80},
		}},
	}

	// Policy with API-key auth (classified counting) + compression (unclassified).
	policy := policySpec(map[string]any{
		"targetRefs": []any{
			map[string]any{"kind": "Gateway", "name": "assayd", "group": string(gatewayv1.GroupName)},
		},
		"traffic": map[string]any{
			"apiKeyAuthentication": map[string]any{"enabled": true},
			"compression":          map[string]any{"enabled": true},
		},
	})
	policy.SetName("auth-plus-compression")
	policy.SetNamespace("gw")
	policy.SetAPIVersion("agentgateway.dev/v1")
	policy.SetKind("AgentgatewayPolicy")

	reads := gatewayPolicyReads{
		uncached: &policyReadScript{gw: gw, policies: []unstructured.Unstructured{*policy}},
		Gateway:  GatewayConfig{Enabled: true, Name: "assayd", Namespace: "gw"},
	}
	out := reads.gatewayAuthPolicies(context.Background(), "agent.team.example")

	// Policy counts (auth) and widens (compression), but auth doesn't widen.
	if len(out.policies) != 1 || out.policies[0] != "gw/auth-plus-compression" {
		t.Errorf("policies=%v, want [gw/auth-plus-compression]", out.policies)
	}
	if len(out.widening) != 1 || out.widening[0] != "gw/auth-plus-compression" {
		t.Errorf("widening=%v, want [gw/auth-plus-compression]", out.widening)
	}

	// MUTATION TEST: unclassifiedWidening must be populated even though
	// hasClassified is true (auth is classified). Restricting the assignment
	// to !hasClassified would break this.
	if out.unclassifiedWidening == nil {
		t.Fatalf("unclassifiedWidening is nil; restricting the assignment to !hasClassified " +
			"would cause this. Auth doesn't widen; compression does, and must be tracked.")
	}
	fields, ok := out.unclassifiedWidening["gw/auth-plus-compression"]
	if !ok {
		t.Errorf("unclassifiedWidening has no entry; got %v", out.unclassifiedWidening)
	}
	if len(fields) != 1 || fields[0] != "traffic.compression" {
		t.Errorf("unclassifiedWidening=%v, want [traffic.compression]", fields)
	}

	// Auth doesn't widen, so classifiedWidening should NOT contain this policy.
	if len(out.classifiedWidening["gw/auth-plus-compression"]) > 0 {
		t.Errorf("classifiedWidening should be empty for auth-only (auth doesn't widen); got %v",
			out.classifiedWidening)
	}

	// unclassifiedOnly should NOT be populated (auth is classified counting).
	if len(out.unclassifiedOnly["gw/auth-plus-compression"]) > 0 {
		t.Errorf("unclassifiedOnly should be empty (has classified counting: auth); got %v",
			out.unclassifiedOnly)
	}

	// The widening message must be hedged (compression is unclassified).
	gwConfig := GatewayConfig{Namespace: "gw", Name: "assayd"}
	wMsg := out.wideningMessage(gwConfig)
	if !strings.Contains(wMsg, "CANNOT BE ESTABLISHED") {
		t.Errorf("wideningMessage must say CANNOT BE ESTABLISHED; got %q", wMsg)
	}
}

// TestOverridePlusCompressionThroughReader tests that a policy with Override
// (classified widening) plus compression (unclassified widening) correctly
// reports BOTH causes in the widening message.
//
// MUTATION TEST: Deleting the classifiedWidening assignment (or the combined
// case in wideningMessage) must fail this test.
func TestOverridePlusCompressionThroughReader(t *testing.T) {
	gw := &gatewayv1.Gateway{
		ObjectMeta: metav1.ObjectMeta{Name: "assayd", Namespace: "gw"},
		Spec: gatewayv1.GatewaySpec{Listeners: []gatewayv1.Listener{
			{Name: GatewayListenerName, Port: 80},
		}},
	}

	// Policy with Override (classified widening) + compression (unclassified).
	policy := policySpec(map[string]any{
		"targetRefs": []any{
			map[string]any{"kind": "Gateway", "name": "assayd", "group": string(gatewayv1.GroupName)},
		},
		"strategy": map[string]any{"inheritance": "Override"},
		"traffic": map[string]any{
			"compression": map[string]any{"enabled": true},
		},
	})
	policy.SetName("override-plus-compression")
	policy.SetNamespace("gw")
	policy.SetAPIVersion("agentgateway.dev/v1")
	policy.SetKind("AgentgatewayPolicy")

	reads := gatewayPolicyReads{
		uncached: &policyReadScript{gw: gw, policies: []unstructured.Unstructured{*policy}},
		Gateway:  GatewayConfig{Enabled: true, Name: "assayd", Namespace: "gw"},
	}
	out := reads.gatewayAuthPolicies(context.Background(), "agent.team.example")

	// Policy counts and widens due to both Override and compression.
	if len(out.policies) != 1 || out.policies[0] != "gw/override-plus-compression" {
		t.Errorf("policies=%v, want [gw/override-plus-compression]", out.policies)
	}
	if len(out.widening) != 1 || out.widening[0] != "gw/override-plus-compression" {
		t.Errorf("widening=%v, want [gw/override-plus-compression]", out.widening)
	}

	// MUTATION TEST: Both widening maps must be populated.
	if out.classifiedWidening == nil {
		t.Fatalf("classifiedWidening is nil")
	}
	cfields := out.classifiedWidening["gw/override-plus-compression"]
	if len(cfields) != 1 || cfields[0] != "Override" {
		t.Errorf("classifiedWidening=%v, want [Override]", cfields)
	}

	if out.unclassifiedWidening == nil {
		t.Fatalf("unclassifiedWidening is nil")
	}
	ufields := out.unclassifiedWidening["gw/override-plus-compression"]
	if len(ufields) != 1 || ufields[0] != "traffic.compression" {
		t.Errorf("unclassifiedWidening=%v, want [traffic.compression]", ufields)
	}

	// MUTATION TEST: The widening message must name BOTH causes.
	gwConfig := GatewayConfig{Namespace: "gw", Name: "assayd"}
	wMsg := out.wideningMessage(gwConfig)
	// Must name Override (the known cause)
	if !strings.Contains(wMsg, "Override") {
		t.Errorf("wideningMessage must name Override (classified cause); got %q", wMsg)
	}
	// Must hedge compression (the unclassified field)
	if !strings.Contains(wMsg, "CANNOT BE ESTABLISHED") {
		t.Errorf("wideningMessage must say CANNOT BE ESTABLISHED (compression); got %q", wMsg)
	}
	if !strings.Contains(wMsg, "traffic.compression") {
		t.Errorf("wideningMessage must name the unclassified field; got %q", wMsg)
	}
}

// TestPreRoutingCorsPlusSessionAffinityThroughReader tests that a policy with
// PreRouting phase + CORS (harmless) + sessionAffinity (unclassified) does NOT
// claim PreRouting as a classified widening cause. Per design 03 A75, phase
// changes WHEN a policy runs; it only widens when authentication runs at that
// phase. Without authentication, PreRouting is NOT a widening cause by itself.
//
// MUTATION TEST: Removing the hasAuth check from the PreRouting condition must
// fail this test (it would falsely claim PreRouting widens).
func TestPreRoutingCorsPlusSessionAffinityThroughReader(t *testing.T) {
	gw := &gatewayv1.Gateway{
		ObjectMeta: metav1.ObjectMeta{Name: "assayd", Namespace: "gw"},
		Spec: gatewayv1.GatewaySpec{Listeners: []gatewayv1.Listener{
			{Name: GatewayListenerName, Port: 80},
		}},
	}

	// Policy with PreRouting + CORS (harmless) + sessionAffinity (unclassified).
	// No authentication, so PreRouting should NOT be a classified widening cause.
	policy := policySpec(map[string]any{
		"targetRefs": []any{
			map[string]any{"kind": "Gateway", "name": "assayd", "group": string(gatewayv1.GroupName)},
		},
		"traffic": map[string]any{
			"phase": "PreRouting",
			"cors":  map[string]any{"enabled": true}, // harmless
		},
		"backend": map[string]any{
			"sessionAffinity": map[string]any{"enabled": true}, // unclassified
		},
	})
	policy.SetName("prerouting-cors-sessionaffinity")
	policy.SetNamespace("gw")
	policy.SetAPIVersion("agentgateway.dev/v1")
	policy.SetKind("AgentgatewayPolicy")

	reads := gatewayPolicyReads{
		uncached: &policyReadScript{gw: gw, policies: []unstructured.Unstructured{*policy}},
		Gateway:  GatewayConfig{Enabled: true, Name: "assayd", Namespace: "gw"},
	}
	out := reads.gatewayAuthPolicies(context.Background(), "agent.team.example")

	// Policy counts (sessionAffinity) and widens (PreRouting + unclassified).
	if len(out.policies) != 1 || out.policies[0] != "gw/prerouting-cors-sessionaffinity" {
		t.Errorf("policies=%v, want [gw/prerouting-cors-sessionaffinity]", out.policies)
	}
	if len(out.widening) != 1 || out.widening[0] != "gw/prerouting-cors-sessionaffinity" {
		t.Errorf("widening=%v, want [gw/prerouting-cors-sessionaffinity]", out.widening)
	}

	// MUTATION TEST: classifiedWidening must NOT contain PreRouting.
	// Without authentication, PreRouting is not a classified widening cause.
	if len(out.classifiedWidening["gw/prerouting-cors-sessionaffinity"]) > 0 {
		t.Errorf("classifiedWidening should be empty (no auth at PreRouting); got %v",
			out.classifiedWidening["gw/prerouting-cors-sessionaffinity"])
	}

	// unclassifiedWidening must contain sessionAffinity.
	if out.unclassifiedWidening == nil {
		t.Fatalf("unclassifiedWidening is nil")
	}
	ufields := out.unclassifiedWidening["gw/prerouting-cors-sessionaffinity"]
	if len(ufields) != 1 || ufields[0] != "backend.sessionAffinity" {
		t.Errorf("unclassifiedWidening=%v, want [backend.sessionAffinity]", ufields)
	}

	// The widening message must NOT claim PreRouting widens.
	gwConfig := GatewayConfig{Namespace: "gw", Name: "assayd"}
	wMsg := out.wideningMessage(gwConfig)
	if strings.Contains(wMsg, "PreRouting") {
		t.Errorf("wideningMessage must NOT claim PreRouting widens (no auth); got %q", wMsg)
	}
	// But must hedge the unclassified field.
	if !strings.Contains(wMsg, "CANNOT BE ESTABLISHED") {
		t.Errorf("wideningMessage must say CANNOT BE ESTABLISHED (sessionAffinity); got %q", wMsg)
	}
	if !strings.Contains(wMsg, "backend.sessionAffinity") {
		t.Errorf("wideningMessage must name the unclassified field; got %q", wMsg)
	}
}

// TestPreRoutingAuthenticationThroughReader is the positive half of the phase
// rule (design 03 A75): a Gateway-level policy that runs API-key
// authentication at PreRouting, and sets nothing else, widens because of its
// phase, so its diagnosis must name PreRouting and must not be blank.
func TestPreRoutingAuthenticationThroughReader(t *testing.T) {
	gw := &gatewayv1.Gateway{
		ObjectMeta: metav1.ObjectMeta{Name: "assayd", Namespace: "gw"},
		Spec: gatewayv1.GatewaySpec{Listeners: []gatewayv1.Listener{
			{Name: GatewayListenerName, Port: 80},
		}},
	}
	policy := policySpec(map[string]any{
		"targetRefs": []any{
			map[string]any{"kind": "Gateway", "name": "assayd", "group": string(gatewayv1.GroupName)},
		},
		"traffic": map[string]any{
			"phase":                "PreRouting",
			"apiKeyAuthentication": map[string]any{"enabled": true},
		},
	})
	policy.SetName("prerouting-auth")
	policy.SetNamespace("gw")
	policy.SetAPIVersion("agentgateway.dev/v1")
	policy.SetKind("AgentgatewayPolicy")

	reads := gatewayPolicyReads{
		uncached: &policyReadScript{gw: gw, policies: []unstructured.Unstructured{*policy}},
		Gateway:  GatewayConfig{Enabled: true, Name: "assayd", Namespace: "gw"},
	}
	out := reads.gatewayAuthPolicies(context.Background(), "agent.team.example")
	if len(out.widening) != 1 || out.widening[0] != "gw/prerouting-auth" {
		t.Fatalf("widening=%v, want [gw/prerouting-auth]", out.widening)
	}
	wMsg := out.wideningMessage(GatewayConfig{Namespace: "gw", Name: "assayd"})
	if strings.TrimSpace(wMsg) == "" || !strings.Contains(wMsg, "PreRouting") {
		t.Errorf("wideningMessage for PreRouting authentication must name PreRouting; got %q", wMsg)
	}
	if strings.Contains(wMsg, "CANNOT BE ESTABLISHED") {
		t.Errorf("a fully classified policy must not be hedged; got %q", wMsg)
	}
}
