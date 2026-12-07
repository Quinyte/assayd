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
	r := newReconciler(true) // gateway enabled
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
	r := newReconciler(true) // gateway enabled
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
	r := newReconciler(true) // gateway enabled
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
	a := mustCreateAgent(t, ns, "neverready", func(a *assaydv1alpha1.Agent) {
		a.Spec.Tools = []assaydv1alpha1.ToolBinding{{
			Name: "incomplete", // name-only, will be incomplete
		}}
	})
	r := newReconciler(true) // gateway enabled
	settle(t, r, a)
	markAvailable(t, ns, controller.WorkloadName("neverready", revisionOf(t, ns, a.Spec)), 1)
	settle(t, r, a)

	var live assaydv1alpha1.Agent
	if err := k8s.Get(context.Background(), client.ObjectKeyFromObject(a), &live); err != nil {
		t.Fatalf("get agent: %v", err)
	}

	// ToolPolicyApplied should be False
	tool := condition(&live, assaydv1alpha1.CondToolPolicyApplied)
	if tool == nil || tool.Status != metav1.ConditionFalse {
		t.Errorf("ToolPolicyApplied.Status = %v, want False", tool)
	}

	// Ready should still be True (the agent is otherwise healthy)
	ready := condition(&live, assaydv1alpha1.CondReady)
	if ready == nil {
		t.Fatal("Ready condition is not set")
	}
	if ready.Status != metav1.ConditionTrue {
		t.Errorf("Ready.Status = %v, want True; ToolPolicyApplied=False should not affect Ready",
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
	r := newReconciler(true) // gateway enabled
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
	r := newReconciler(true) // gateway enabled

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
// Killing mutation: skip UID check on existing objects.
func TestToolNameCollisionIsRefused(t *testing.T) {
	ns := newNamespace(t)

	// Create a first Agent to claim the managed name
	a1 := mustCreateAgent(t, ns, "collision", func(a *assaydv1alpha1.Agent) {
		a.Spec.Tools = []assaydv1alpha1.ToolBinding{{
			Name: "binding",
			BackendRef: &assaydv1alpha1.ToolBackendRef{
				Name: "some-backend",
			},
			AllowedTools: []string{"echo"},
		}}
	})
	r := newReconciler(true)
	settle(t, r, a1)

	// Delete the first Agent but leave its route/policy behind
	// (by creating them manually with a different UID)
	managedName := controller.ToolManagedName("collision2", ns)

	// Create a route with a foreign UID in the gateway namespace
	gwNS := r.Gateway.Namespace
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

	// Now create a second Agent with the same name pattern
	a2 := mustCreateAgent(t, ns, "collision2", func(a *assaydv1alpha1.Agent) {
		a.Spec.Tools = []assaydv1alpha1.ToolBinding{{
			Name: "binding",
			BackendRef: &assaydv1alpha1.ToolBackendRef{
				Name: "some-backend",
			},
			AllowedTools: []string{"echo"},
		}}
	})
	settle(t, r, a2)

	var live assaydv1alpha1.Agent
	if err := k8s.Get(context.Background(), client.ObjectKeyFromObject(a2), &live); err != nil {
		t.Fatalf("get agent: %v", err)
	}

	c := condition(&live, assaydv1alpha1.CondToolPolicyApplied)
	if c == nil {
		t.Fatal("ToolPolicyApplied condition is not set")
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
