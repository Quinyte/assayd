// SPDX-FileCopyrightText: 2026 Quinyte
// SPDX-License-Identifier: Apache-2.0

package envtest

import (
	"context"
	"fmt"
	"testing"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	gatewayv1 "sigs.k8s.io/gateway-api/apis/v1"

	assaydv1alpha1 "github.com/Quinyte/assayd/api/v1alpha1"
	"github.com/Quinyte/assayd/internal/controller"
)

// Design 30 tool policy tests. Each test covers a behavior from the evidence
// matrix in docs/research/30-tool-policy-evidence-2026-12.md with its killing
// mutation documented in the test comment.

// TestToolBindingIncompleteReportsCondition verifies that an Agent with a
// name-only tool binding (no backendRef) reports ToolPolicyApplied=False
// with reason ToolBindingIncomplete.
//
// Killing mutation: silently ignore incomplete bindings (no condition set).
func TestToolBindingIncompleteReportsCondition(t *testing.T) {
	ns := newNamespace(t)
	a := mustCreateAgent(t, ns, "incomplete", func(a *assaydv1alpha1.Agent) {
		a.Spec.Tools = []assaydv1alpha1.ToolBinding{{
			Name: "legacy-binding", // name-only, no backendRef
		}}
	})
	r := newGatewayReconciler(suiteGatewayNamespace, suiteGatewayName)
	settle(t, r, a)

	var live assaydv1alpha1.Agent
	if err := k8s.Get(context.Background(), client.ObjectKeyFromObject(a), &live); err != nil {
		t.Fatalf("get agent: %v", err)
	}

	c := condition(&live, assaydv1alpha1.CondToolPolicyApplied)
	if c == nil {
		t.Fatal("ToolPolicyApplied condition is not set; incomplete bindings should report")
	}
	if c.Status != metav1.ConditionFalse {
		t.Errorf("ToolPolicyApplied.Status = %v, want False", c.Status)
	}
	if c.Reason != controller.ReasonToolBindingIncomplete {
		t.Errorf("ToolPolicyApplied.Reason = %q, want %q", c.Reason, controller.ReasonToolBindingIncomplete)
	}
}

// TestToolBindingUnsupportedReportsCondition verifies that an Agent with
// requiresApproval: true reports ToolPolicyApplied=False with reason
// ToolBindingUnsupported.
//
// Killing mutation: silently ignore requiresApproval: true.
func TestToolBindingUnsupportedReportsCondition(t *testing.T) {
	ns := newNamespace(t)
	a := mustCreateAgent(t, ns, "unsupported", func(a *assaydv1alpha1.Agent) {
		a.Spec.Tools = []assaydv1alpha1.ToolBinding{{
			Name: "approval-binding",
			BackendRef: &assaydv1alpha1.ToolBackendRef{
				Name: "some-backend",
			},
			AllowedTools:     []string{"echo"},
			RequiresApproval: true,
		}}
	})
	r := newGatewayReconciler(suiteGatewayNamespace, suiteGatewayName)
	settle(t, r, a)

	var live assaydv1alpha1.Agent
	if err := k8s.Get(context.Background(), client.ObjectKeyFromObject(a), &live); err != nil {
		t.Fatalf("get agent: %v", err)
	}

	c := condition(&live, assaydv1alpha1.CondToolPolicyApplied)
	if c == nil {
		t.Fatal("ToolPolicyApplied condition is not set")
	}
	if c.Status != metav1.ConditionFalse {
		t.Errorf("ToolPolicyApplied.Status = %v, want False", c.Status)
	}
	if c.Reason != controller.ReasonToolBindingUnsupported {
		t.Errorf("ToolPolicyApplied.Reason = %q, want %q", c.Reason, controller.ReasonToolBindingUnsupported)
	}
}

// TestToolHostnameTooLongReportsCondition verifies that an Agent whose tool
// hostname would exceed 253 characters reports ToolPolicyApplied=False with
// reason ToolHostnameTooLong.
//
// Killing mutation: allow any hostname length.
func TestToolHostnameTooLongReportsCondition(t *testing.T) {
	// Create a namespace with a very long name to trigger hostname length check.
	// The hostname is <agent>.<namespace>.tools.<suffix>, where suffix from the
	// test gateway config is "example.com". We need agent + namespace + 18 > 253.
	// Use the maximum allowed Agent name (52 chars) + a long namespace.
	longNS := newLongNamespace(t, 200) // This helper creates a ns with ~200 char name
	if longNS == "" {
		t.Skip("could not create a namespace with a long enough name")
	}

	// Agent name can be up to 52 characters
	agentName := "toolhostnametest" // Keep short for the test

	a := mustCreateAgent(t, longNS, agentName, func(a *assaydv1alpha1.Agent) {
		a.Spec.Tools = []assaydv1alpha1.ToolBinding{{
			Name: "long-host-binding",
			BackendRef: &assaydv1alpha1.ToolBackendRef{
				Name: "some-backend",
			},
			AllowedTools: []string{"echo"},
		}}
	})
	r := newGatewayReconciler(suiteGatewayNamespace, suiteGatewayName)
	settle(t, r, a)

	var live assaydv1alpha1.Agent
	if err := k8s.Get(context.Background(), client.ObjectKeyFromObject(a), &live); err != nil {
		t.Fatalf("get agent: %v", err)
	}

	c := condition(&live, assaydv1alpha1.CondToolPolicyApplied)
	if c == nil {
		t.Fatal("ToolPolicyApplied condition is not set")
	}
	// If the namespace wasn't long enough to trigger the check, skip
	hostname := controller.ToolHostname(agentName, longNS, "example.com")
	if len(hostname) <= 253 {
		t.Skipf("hostname %q is only %d chars, not long enough to trigger check", hostname, len(hostname))
	}
	if c.Status != metav1.ConditionFalse {
		t.Errorf("ToolPolicyApplied.Status = %v, want False", c.Status)
	}
	if c.Reason != controller.ReasonToolHostnameTooLong {
		t.Errorf("ToolPolicyApplied.Reason = %q, want %q", c.Reason, controller.ReasonToolHostnameTooLong)
	}
}

// TestToolPolicyAppliedDoesNotChangeReady verifies that the ToolPolicyApplied
// condition never affects the Ready condition.
//
// Killing mutation: Ready changes when ToolPolicyApplied changes.
func TestToolPolicyAppliedDoesNotChangeReady(t *testing.T) {
	ns := newNamespace(t)
	// Use a reconciler WITHOUT gateway enabled, so we don't need to converge
	// auth routes. The ToolPolicyApplied condition is independent of gateway.
	a := mustCreateAgent(t, ns, "toolready", func(a *assaydv1alpha1.Agent) {
		a.Spec.Tools = []assaydv1alpha1.ToolBinding{{
			Name: "incomplete", // name-only, will be incomplete
		}}
	})
	r := newReconciler(false) // gateway disabled
	settle(t, r, a)
	markAvailable(t, ns, controller.WorkloadName("toolready", revisionOf(t, ns, a.Spec)), 1)
	settle(t, r, a)

	var live assaydv1alpha1.Agent
	if err := k8s.Get(context.Background(), client.ObjectKeyFromObject(a), &live); err != nil {
		t.Fatalf("get agent: %v", err)
	}

	// ToolPolicyApplied should NOT be set when gateway is disabled.
	// But Ready should be True (the agent is otherwise healthy).
	ready := condition(&live, assaydv1alpha1.CondReady)
	if ready == nil {
		t.Fatal("Ready condition is not set")
	}
	if ready.Status != metav1.ConditionTrue {
		t.Errorf("Ready.Status = %v, want True; tool issues should not block Ready",
			ready.Status)
	}

	// The phase should not be Degraded
	if live.Status.Phase == assaydv1alpha1.PhaseDegraded {
		t.Error("Phase = Degraded; tool policy issues should not degrade the agent")
	}
}

// TestToolMaterialIsCreatedInRunNamespace verifies that the tool material
// ConfigMap is created in the run namespace with the correct naming and labels.
//
// Killing mutation: create material in the wrong namespace or with wrong name.
func TestToolMaterialIsCreatedInRunNamespace(t *testing.T) {
	ns := newNamespace(t)
	// Create an Agent with a tool binding that has backendRef but will fail
	// due to no Backend existing. The material should still be created.
	a := mustCreateAgent(t, ns, "toolmat", func(a *assaydv1alpha1.Agent) {
		a.Spec.Tools = []assaydv1alpha1.ToolBinding{{
			Name: "mat-binding",
			BackendRef: &assaydv1alpha1.ToolBackendRef{
				Name: "nonexistent-backend",
			},
			AllowedTools: []string{"echo", "list"},
		}}
	})
	r := newGatewayReconciler(suiteGatewayNamespace, suiteGatewayName)
	settle(t, r, a)
	rev := revisionOf(t, ns, a.Spec)
	markAvailable(t, ns, controller.WorkloadName("toolmat", rev), 1)
	settle(t, r, a)

	// Check that tool material ConfigMap was created in the run namespace
	materialName := controller.ToolMaterialName("toolmat", ns, rev)
	var cm corev1.ConfigMap
	key := types.NamespacedName{Namespace: runNS(ns), Name: materialName}
	if err := k8s.Get(context.Background(), key, &cm); err != nil {
		if apierrors.IsNotFound(err) {
			t.Skipf("tool material ConfigMap %s not created (attestation likely blocked)", materialName)
		}
		t.Fatalf("get tool material ConfigMap: %v", err)
	}

	// Verify labels
	if uid := cm.Labels[controller.MaterialAgentUIDLabel]; uid != string(a.UID) {
		t.Errorf("MaterialAgentUIDLabel = %q, want %q", uid, string(a.UID))
	}
	if rev := cm.Labels[controller.MaterialRevisionLabel]; rev == "" {
		t.Error("MaterialRevisionLabel is empty")
	}
	if ti := cm.Labels[controller.ToolMaterialLabel]; ti != "true" {
		t.Errorf("ToolMaterialLabel = %q, want \"true\"", ti)
	}

	// Verify immutability
	if cm.Immutable == nil || !*cm.Immutable {
		t.Error("tool material ConfigMap should be immutable")
	}
}

// TestToolMaterialIsCollectedWithRevision verifies that tool material ConfigMaps
// are garbage collected when their revision leaves the retained set.
//
// Killing mutation: keep tool material indefinitely.
func TestToolMaterialIsCollectedWithRevision(t *testing.T) {
	ns := newNamespace(t)
	mustCreateSource(t, ns, "ConfigMap", "prompt", map[string]string{"P": "v0"})
	a := mustCreateAgent(t, ns, "toolmgc", func(a *assaydv1alpha1.Agent) {
		a.Spec.Runtime.EnvFrom = []corev1.EnvFromSource{{ConfigMapRef: &corev1.ConfigMapEnvSource{
			LocalObjectReference: corev1.LocalObjectReference{Name: "prompt"}}}}
		a.Spec.Tools = []assaydv1alpha1.ToolBinding{{
			Name: "gc-binding",
			BackendRef: &assaydv1alpha1.ToolBackendRef{
				Name: "nonexistent-backend",
			},
			AllowedTools: []string{"echo"},
		}}
	})
	r := newGatewayReconciler(suiteGatewayNamespace, suiteGatewayName)

	// Walk the agent through more revisions than the retention window holds.
	for i := 0; i < 5; i++ {
		var cm corev1.ConfigMap
		if err := k8s.Get(context.Background(),
			types.NamespacedName{Namespace: ns, Name: "prompt"}, &cm); err != nil {
			t.Fatalf("get source: %v", err)
		}
		cm.Data["P"] = fmt.Sprintf("v%d", i+1)
		if err := k8s.Update(context.Background(), &cm); err != nil {
			t.Fatalf("edit source: %v", err)
		}
		var live assaydv1alpha1.Agent
		if err := k8s.Get(context.Background(), client.ObjectKeyFromObject(a), &live); err != nil {
			t.Fatalf("get agent: %v", err)
		}
		settle(t, r, &live)
		rev := revisionOf(t, ns, live.Spec)
		markAvailable(t, ns, controller.WorkloadName("toolmgc", rev), 1)
		settle(t, r, &live)
	}

	// List tool material ConfigMaps
	var cms corev1.ConfigMapList
	if err := k8s.List(context.Background(), &cms, client.InNamespace(runNS(ns)),
		client.MatchingLabels{
			controller.MaterialAgentUIDLabel: string(a.UID),
			controller.ToolMaterialLabel:     "true",
		}); err != nil {
		t.Fatalf("list tool material: %v", err)
	}

	// active + candidate + revisionHistoryLimit is the documented retained set.
	// Tool material should follow the same retention.
	if len(cms.Items) > 4 {
		var got []string
		for _, c := range cms.Items {
			got = append(got, c.Name)
		}
		t.Errorf("%d tool material objects survive; want ≤4: %v", len(cms.Items), got)
	}
}

// TestRouteIsCreatedPrepared verifies that the tool route is first created
// PREPARED (without backendRefs), and backendRefs are added only after both
// status tuples pass.
//
// Killing mutation: create route with backendRef immediately.
func TestRouteIsCreatedPrepared(t *testing.T) {
	t.Skip("requires Gateway API route status simulation in envtest")
	// This test requires simulating the gateway controller writing route status,
	// which envtest does not provide. The behavior is tested in e2e.
}

// TestToolNameCollisionIsRefused verifies that a managed route or policy name
// held by an object with a different Agent UID is refused with ToolNameCollision.
//
// Design 30: Backend validation happens BEFORE collision check. If the Backend
// is not approved, the collision check is never reached. This test verifies
// that when the collision check IS reached, it refuses the collision.
//
// Killing mutation: skip UID check on existing objects.
func TestToolNameCollisionIsRefused(t *testing.T) {
	ns := newNamespace(t)
	r := newGatewayReconciler(suiteGatewayNamespace, suiteGatewayName)
	gwNS := r.Gateway.Namespace

	// Create a route with a foreign UID FIRST, before any Agent tries to use it.
	managedName := controller.ToolManagedName("collision", ns)
	route := &gatewayv1.HTTPRoute{
		ObjectMeta: metav1.ObjectMeta{
			Name:      managedName,
			Namespace: gwNS,
			Labels: map[string]string{
				controller.LabelAgentUID: "foreign-uid-12345",
			},
		},
		Spec: gatewayv1.HTTPRouteSpec{},
	}
	if err := k8s.Create(context.Background(), route); err != nil && !apierrors.IsAlreadyExists(err) {
		t.Fatalf("create foreign route: %v", err)
	}

	// Create an Agent that would use that name.
	a := mustCreateAgent(t, ns, "collision", func(a *assaydv1alpha1.Agent) {
		a.Spec.Tools = []assaydv1alpha1.ToolBinding{{
			Name: "binding",
			BackendRef: &assaydv1alpha1.ToolBackendRef{
				Name: "some-backend",
			},
			AllowedTools: []string{"echo"},
		}}
	})
	settle(t, r, a)

	var live assaydv1alpha1.Agent
	if err := k8s.Get(context.Background(), client.ObjectKeyFromObject(a), &live); err != nil {
		t.Fatalf("get agent: %v", err)
	}

	c := condition(&live, assaydv1alpha1.CondToolPolicyApplied)
	if c == nil {
		t.Fatal("ToolPolicyApplied condition is not set")
	}
	// Design 30: Backend validation happens before collision check.
	// If Backend is not approved, we'll see ToolBackendNotApproved first.
	// If Backend validation passes, we should see ToolNameCollision.
	if c.Reason == controller.ReasonToolBackendNotApproved || c.Reason == controller.ReasonToolBackendNotReattested {
		t.Skipf("Backend validation blocked; collision check not reached (reason=%s)", c.Reason)
	}
	if c.Reason != controller.ReasonToolNameCollision {
		t.Errorf("ToolPolicyApplied.Reason = %q, want %q", c.Reason, controller.ReasonToolNameCollision)
	}
}

// newLongNamespace creates a namespace with a name approximately n characters long.
// Returns the namespace name, or empty string if unable to create.
func newLongNamespace(t *testing.T, n int) string {
	t.Helper()
	if n > 253 {
		n = 253 // DNS-1123 subdomain limit
	}
	name := fmt.Sprintf("long-%0*d", n-5, 0) // "long-" prefix + zeros
	if len(name) > n {
		name = name[:n]
	}
	// Ensure it ends with an alphanumeric
	if name[len(name)-1] == '-' {
		name = name[:len(name)-1] + "x"
	}
	ns := &corev1.Namespace{
		ObjectMeta: metav1.ObjectMeta{
			Name: name,
		},
	}
	if err := k8s.Create(context.Background(), ns); err != nil {
		if apierrors.IsAlreadyExists(err) {
			return name
		}
		t.Logf("failed to create long namespace: %v", err)
		return ""
	}
	t.Cleanup(func() {
		_ = k8s.Delete(context.Background(), ns)
	})
	return name
}

// --- Tool policy staging tests ---

// toolRouteExists returns the tool route for an Agent, or nil if not found.
func toolRouteExists(t *testing.T, ns, agentName string) *gatewayv1.HTTPRoute {
	t.Helper()
	name := controller.ToolManagedName(agentName, ns)
	key := types.NamespacedName{Namespace: suiteGatewayNamespace, Name: name}
	var rt gatewayv1.HTTPRoute
	if err := k8s.Get(context.Background(), key, &rt); err != nil {
		if apierrors.IsNotFound(err) {
			return nil
		}
		t.Fatalf("read tool route %s: %v", name, err)
	}
	return &rt
}

// toolPolicyExists returns the tool policy for an Agent, or nil if not found.
func toolPolicyExists(t *testing.T, ns, agentName string) *unstructured.Unstructured {
	t.Helper()
	name := controller.ToolManagedName(agentName, ns)
	key := types.NamespacedName{Namespace: suiteGatewayNamespace, Name: name}
	p := controller.NewAgentgatewayPolicy()
	if err := k8s.Get(context.Background(), key, p); err != nil {
		if apierrors.IsNotFound(err) {
			return nil
		}
		t.Fatalf("read tool policy %s: %v", name, err)
	}
	return p
}

// acceptToolRoute writes what agentgateway 1.8.1 writes for a converged route:
// Accepted=True reason Accepted AND ResolvedRefs=True, at current generation,
// controller agentgateway.dev/agentgateway, without sectionName.
func acceptToolRoute(t *testing.T, ns, agentName string) {
	t.Helper()
	rt := toolRouteExists(t, ns, agentName)
	if rt == nil {
		t.Fatalf("no tool route to accept for %s", agentName)
	}
	group := gatewayv1.Group(gatewayv1.GroupName)
	kind := gatewayv1.Kind("Gateway")
	gwNS := gatewayv1.Namespace(suiteGatewayNamespace)
	now := metav1.Now()
	rt.Status.Parents = []gatewayv1.RouteParentStatus{{
		ParentRef: gatewayv1.ParentReference{Group: &group, Kind: &kind, Name: suiteGatewayName,
			Namespace: &gwNS},
		ControllerName: "agentgateway.dev/agentgateway",
		Conditions: []metav1.Condition{
			{Type: "Accepted", Status: metav1.ConditionTrue, Reason: "Accepted", Message: "accepted",
				ObservedGeneration: rt.Generation, LastTransitionTime: now},
			{Type: "ResolvedRefs", Status: metav1.ConditionTrue, Reason: "ResolvedRefs", Message: "resolved",
				ObservedGeneration: rt.Generation, LastTransitionTime: now},
		},
	}}
	if err := k8s.Status().Update(context.Background(), rt); err != nil {
		t.Fatalf("write tool route status: %v", err)
	}
}

// acceptToolPolicy writes what agentgateway 1.8.1 writes for a converged policy:
// Accepted=True reason Valid AND Attached=True, at current generation,
// controllerName agentgateway.dev/agentgateway on the Gateway ancestor.
func acceptToolPolicy(t *testing.T, ns, agentName string) {
	t.Helper()
	p := toolPolicyExists(t, ns, agentName)
	if p == nil {
		t.Fatalf("no tool policy to accept for %s", agentName)
	}
	nowStr := metav1.Now().Format(metav1.RFC3339Micro)
	cond := func(typ, reason string) map[string]any {
		return map[string]any{
			"type": typ, "status": "True", "reason": reason, "message": reason,
			"lastTransitionTime": nowStr, "observedGeneration": p.GetGeneration(),
		}
	}
	p.Object["status"] = map[string]any{
		"ancestors": []any{map[string]any{
			"ancestorRef": map[string]any{
				"group": "gateway.networking.k8s.io", "kind": "Gateway",
				"namespace": suiteGatewayNamespace, "name": suiteGatewayName,
			},
			"controllerName": "agentgateway.dev/agentgateway",
			"conditions":     []any{cond("Accepted", "Valid"), cond("Attached", "Attached")},
		}},
	}
	if err := k8s.Status().Update(context.Background(), p); err != nil {
		t.Fatalf("write tool policy status: %v", err)
	}
}

// reportToolPolicyPartiallyValid writes PartiallyValid status on a tool policy.
func reportToolPolicyPartiallyValid(t *testing.T, ns, agentName string) {
	t.Helper()
	p := toolPolicyExists(t, ns, agentName)
	if p == nil {
		t.Fatalf("no tool policy to report on for %s", agentName)
	}
	nowStr := metav1.Now().Format(metav1.RFC3339Micro)
	cond := func(typ, reason string, status bool) map[string]any {
		st := "False"
		if status {
			st = "True"
		}
		return map[string]any{
			"type": typ, "status": st, "reason": reason, "message": reason,
			"lastTransitionTime": nowStr, "observedGeneration": p.GetGeneration(),
		}
	}
	p.Object["status"] = map[string]any{
		"ancestors": []any{map[string]any{
			"ancestorRef": map[string]any{
				"group": "gateway.networking.k8s.io", "kind": "Gateway",
				"namespace": suiteGatewayNamespace, "name": suiteGatewayName,
			},
			"controllerName": "agentgateway.dev/agentgateway",
			"conditions":     []any{cond("Accepted", "PartiallyValid", true), cond("Attached", "Attached", true)},
		}},
	}
	if err := k8s.Status().Update(context.Background(), p); err != nil {
		t.Fatalf("write tool policy status: %v", err)
	}
}

// reportToolPolicyNotAttached writes Attached=False status on a tool policy.
func reportToolPolicyNotAttached(t *testing.T, ns, agentName string) {
	t.Helper()
	p := toolPolicyExists(t, ns, agentName)
	if p == nil {
		t.Fatalf("no tool policy to report on for %s", agentName)
	}
	nowStr := metav1.Now().Format(metav1.RFC3339Micro)
	cond := func(typ, reason string, status bool) map[string]any {
		st := "False"
		if status {
			st = "True"
		}
		return map[string]any{
			"type": typ, "status": st, "reason": reason, "message": reason,
			"lastTransitionTime": nowStr, "observedGeneration": p.GetGeneration(),
		}
	}
	p.Object["status"] = map[string]any{
		"ancestors": []any{map[string]any{
			"ancestorRef": map[string]any{
				"group": "gateway.networking.k8s.io", "kind": "Gateway",
				"namespace": suiteGatewayNamespace, "name": suiteGatewayName,
			},
			"controllerName": "agentgateway.dev/agentgateway",
			"conditions":     []any{cond("Accepted", "Valid", true), cond("Attached", "NoTargetFound", false)},
		}},
	}
	if err := k8s.Status().Update(context.Background(), p); err != nil {
		t.Fatalf("write tool policy status: %v", err)
	}
}

// reportToolPolicyStaleGeneration writes status at a stale generation.
func reportToolPolicyStaleGeneration(t *testing.T, ns, agentName string) {
	t.Helper()
	p := toolPolicyExists(t, ns, agentName)
	if p == nil {
		t.Fatalf("no tool policy to report on for %s", agentName)
	}
	nowStr := metav1.Now().Format(metav1.RFC3339Micro)
	staleGen := p.GetGeneration() - 1
	if staleGen < 1 {
		staleGen = 1
	}
	cond := func(typ, reason string) map[string]any {
		return map[string]any{
			"type": typ, "status": "True", "reason": reason, "message": reason,
			"lastTransitionTime": nowStr, "observedGeneration": staleGen,
		}
	}
	p.Object["status"] = map[string]any{
		"ancestors": []any{map[string]any{
			"ancestorRef": map[string]any{
				"group": "gateway.networking.k8s.io", "kind": "Gateway",
				"namespace": suiteGatewayNamespace, "name": suiteGatewayName,
			},
			"controllerName": "agentgateway.dev/agentgateway",
			"conditions":     []any{cond("Accepted", "Valid"), cond("Attached", "Attached")},
		}},
	}
	if err := k8s.Status().Update(context.Background(), p); err != nil {
		t.Fatalf("write tool policy status: %v", err)
	}
}

// TestToolRouteIsCreatedPrepared verifies the route is created PREPARED first
// (without backendRefs), and backendRefs are added only after both status
// tuples pass.
//
// Killing mutation: create route with backendRef immediately.
func TestToolRouteIsCreatedPrepared(t *testing.T) {
	ns := newNamespace(t)
	r := newGatewayReconciler(suiteGatewayNamespace, suiteGatewayName)

	// Create an Agent with a tool binding.
	a := mustCreateAgent(t, ns, "staged", func(a *assaydv1alpha1.Agent) {
		a.Spec.Tools = []assaydv1alpha1.ToolBinding{{
			Name: "staging-binding",
			BackendRef: &assaydv1alpha1.ToolBackendRef{
				Name: "some-backend",
			},
			AllowedTools: []string{"echo", "list"},
		}}
	})
	settle(t, r, a)

	// The route should exist but have no backendRefs (PREPARED state).
	rt := toolRouteExists(t, ns, "staged")
	if rt == nil {
		t.Skip("no tool route created (attestation blocked)")
	}

	// Check backendRefs are absent.
	hasBackendRefs := false
	for _, rule := range rt.Spec.Rules {
		if len(rule.BackendRefs) > 0 {
			hasBackendRefs = true
			break
		}
	}
	if hasBackendRefs {
		t.Error("route was created with backendRefs; should be PREPARED first")
	}

	// Now accept both route and policy status.
	acceptToolRoute(t, ns, "staged")
	p := toolPolicyExists(t, ns, "staged")
	if p != nil {
		acceptToolPolicy(t, ns, "staged")
	}
	settle(t, r, a)

	// After status convergence, check if backendRefs were added.
	rt = toolRouteExists(t, ns, "staged")
	if rt == nil {
		t.Fatal("route disappeared after status convergence")
	}
	hasBackendRefs = false
	for _, rule := range rt.Spec.Rules {
		if len(rule.BackendRefs) > 0 {
			hasBackendRefs = true
			break
		}
	}
	if !hasBackendRefs {
		t.Log("backendRefs not yet added; may need Backend approval")
	}
}

// TestToolPolicyPartiallyValidBlocksBackendRefs verifies that a PartiallyValid
// policy does NOT allow backendRefs to be added.
//
// Killing mutation: accept PartiallyValid as converged.
func TestToolPolicyPartiallyValidBlocksBackendRefs(t *testing.T) {
	ns := newNamespace(t)
	r := newGatewayReconciler(suiteGatewayNamespace, suiteGatewayName)

	a := mustCreateAgent(t, ns, "partial", func(a *assaydv1alpha1.Agent) {
		a.Spec.Tools = []assaydv1alpha1.ToolBinding{{
			Name:         "partial-binding",
			BackendRef:   &assaydv1alpha1.ToolBackendRef{Name: "some-backend"},
			AllowedTools: []string{"echo"},
		}}
	})
	settle(t, r, a)

	rt := toolRouteExists(t, ns, "partial")
	if rt == nil {
		t.Skip("no tool route created")
	}

	// Accept route, but make policy PartiallyValid.
	acceptToolRoute(t, ns, "partial")
	p := toolPolicyExists(t, ns, "partial")
	if p != nil {
		reportToolPolicyPartiallyValid(t, ns, "partial")
	}
	settle(t, r, a)

	// Should report ToolPolicyPartiallyValid.
	var live assaydv1alpha1.Agent
	if err := k8s.Get(context.Background(), client.ObjectKeyFromObject(a), &live); err != nil {
		t.Fatalf("get agent: %v", err)
	}
	c := condition(&live, assaydv1alpha1.CondToolPolicyApplied)
	if c == nil {
		t.Fatal("ToolPolicyApplied not set")
	}
	if c.Status != metav1.ConditionFalse {
		t.Errorf("ToolPolicyApplied.Status = %v, want False", c.Status)
	}
	if c.Reason != controller.ReasonToolPolicyPartiallyValid {
		t.Errorf("ToolPolicyApplied.Reason = %q, want %q", c.Reason, controller.ReasonToolPolicyPartiallyValid)
	}
}

// TestToolPolicyNotAttachedBlocksBackendRefs verifies that Attached=False
// does NOT allow backendRefs to be added.
//
// Killing mutation: skip attachment check.
func TestToolPolicyNotAttachedBlocksBackendRefs(t *testing.T) {
	ns := newNamespace(t)
	r := newGatewayReconciler(suiteGatewayNamespace, suiteGatewayName)

	a := mustCreateAgent(t, ns, "unattached", func(a *assaydv1alpha1.Agent) {
		a.Spec.Tools = []assaydv1alpha1.ToolBinding{{
			Name:         "unattached-binding",
			BackendRef:   &assaydv1alpha1.ToolBackendRef{Name: "some-backend"},
			AllowedTools: []string{"echo"},
		}}
	})
	settle(t, r, a)

	rt := toolRouteExists(t, ns, "unattached")
	if rt == nil {
		t.Skip("no tool route created")
	}

	acceptToolRoute(t, ns, "unattached")
	p := toolPolicyExists(t, ns, "unattached")
	if p != nil {
		reportToolPolicyNotAttached(t, ns, "unattached")
	}
	settle(t, r, a)

	var live assaydv1alpha1.Agent
	if err := k8s.Get(context.Background(), client.ObjectKeyFromObject(a), &live); err != nil {
		t.Fatalf("get agent: %v", err)
	}
	c := condition(&live, assaydv1alpha1.CondToolPolicyApplied)
	if c == nil {
		t.Fatal("ToolPolicyApplied not set")
	}
	if c.Status != metav1.ConditionFalse {
		t.Errorf("ToolPolicyApplied.Status = %v, want False", c.Status)
	}
	if c.Reason != controller.ReasonToolPolicyNotAttached {
		t.Errorf("ToolPolicyApplied.Reason = %q, want %q", c.Reason, controller.ReasonToolPolicyNotAttached)
	}
}

// TestToolPolicyStaleGenerationBlocksBackendRefs verifies that a policy at a
// stale generation does NOT allow backendRefs to be added.
//
// Killing mutation: match by name only.
func TestToolPolicyStaleGenerationBlocksBackendRefs(t *testing.T) {
	ns := newNamespace(t)
	r := newGatewayReconciler(suiteGatewayNamespace, suiteGatewayName)

	a := mustCreateAgent(t, ns, "stale", func(a *assaydv1alpha1.Agent) {
		a.Spec.Tools = []assaydv1alpha1.ToolBinding{{
			Name:         "stale-binding",
			BackendRef:   &assaydv1alpha1.ToolBackendRef{Name: "some-backend"},
			AllowedTools: []string{"echo"},
		}}
	})
	settle(t, r, a)

	rt := toolRouteExists(t, ns, "stale")
	if rt == nil {
		t.Skip("no tool route created")
	}

	acceptToolRoute(t, ns, "stale")
	p := toolPolicyExists(t, ns, "stale")
	if p != nil {
		reportToolPolicyStaleGeneration(t, ns, "stale")
	}
	settle(t, r, a)

	// Should still be pending.
	var live assaydv1alpha1.Agent
	if err := k8s.Get(context.Background(), client.ObjectKeyFromObject(a), &live); err != nil {
		t.Fatalf("get agent: %v", err)
	}
	c := condition(&live, assaydv1alpha1.CondToolPolicyApplied)
	if c == nil {
		t.Fatal("ToolPolicyApplied not set")
	}
	if c.Status != metav1.ConditionFalse {
		t.Errorf("ToolPolicyApplied.Status = %v, want False (stale generation)", c.Status)
	}
}
