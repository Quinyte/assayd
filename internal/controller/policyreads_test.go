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
