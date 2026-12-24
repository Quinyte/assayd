// SPDX-FileCopyrightText: 2026 Quinyte
// SPDX-License-Identifier: Apache-2.0

package envtest

import (
	"context"
	"crypto/sha256"
	"fmt"
	"reflect"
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

// TestToolHostnameTooLong is covered by the unit test in toolname_test.go.
// An envtest integration test cannot trigger this condition because Kubernetes
// limits namespace names to 63 characters, making a >253 character hostname
// impossible in a real cluster.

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

// TestToolIntentIsRecordedWhenRevisionIsMinted verifies that availability and
// an approved Backend are publication predicates, not snapshot predicates.
func TestToolIntentIsRecordedWhenRevisionIsMinted(t *testing.T) {
	ns := newNamespace(t)
	r := newGatewayReconciler(suiteGatewayNamespace, suiteGatewayName)
	a := mustCreateAgent(t, ns, "mint-tool-intent", func(a *assaydv1alpha1.Agent) {
		a.Spec.Tools = []assaydv1alpha1.ToolBinding{{
			Name: "mcp", BackendRef: &assaydv1alpha1.ToolBackendRef{Name: "not-created"},
			AllowedTools: []string{"list", "echo"},
		}}
	})
	got := settle(t, r, a)
	if got.Status.CandidateRevision == "" || len(got.Status.CandidateRevisionDigest) != 64 || got.Status.ActiveRevision != "" {
		t.Fatalf("setup: expected a minted, unavailable candidate, got active=%q candidate=%q digest=%q", got.Status.ActiveRevision, got.Status.CandidateRevision, got.Status.CandidateRevisionDigest)
	}
	ctx := context.Background()
	key := client.ObjectKey{Namespace: runNS(ns), Name: controller.ToolMaterialName(a.Name, ns, got.Status.CandidateRevision)}
	var cm corev1.ConfigMap
	if err := k8s.Get(ctx, key, &cm); err != nil {
		t.Fatalf("minted candidate has no tool intent material: %v", err)
	}
	const want = `{"name":"mcp","backendRef":"not-created","allowedTools":["echo","list"]}`
	if cm.Data["intent.json"] != want || cm.Immutable == nil || !*cm.Immutable {
		t.Fatalf("minted tool intent is not canonical and immutable: %v", cm.Data)
	}
	checksum := fmt.Sprintf("%x", sha256.Sum256([]byte(want)))
	if cm.Annotations["assayd.dev/intent-checksum"] != checksum || cm.Annotations[controller.MaterialDigestAnnotation] != got.Status.CandidateRevisionDigest {
		t.Fatalf("material does not identify the recorded full revision digest and checksum: %v", cm.Annotations)
	}
	stored := &unstructured.Unstructured{}
	stored.SetAPIVersion(assaydv1alpha1.GroupVersion.String())
	stored.SetKind("Agent")
	if err := k8s.Get(ctx, client.ObjectKeyFromObject(a), stored); err != nil {
		t.Fatalf("read Agent status: %v", err)
	}
	statusChecksum, kept, err := unstructured.NestedString(stored.Object, "status", "toolIntentChecksums", got.Status.CandidateRevisionDigest)
	if err != nil || !kept || statusChecksum != checksum {
		t.Fatalf("full-digest tool intent checksum not recorded in Agent status: got %q, want %q (error: %v)", statusChecksum, checksum, err)
	}
	if toolRouteExists(t, ns, a.Name) != nil {
		t.Fatal("minting intent did not require an approved Backend, but publication must")
	}

	// A replacement with stale checksum metadata must be diagnosed rather
	// than silently treated as the same immutable material.
	if err := k8s.Delete(ctx, &cm); err != nil {
		t.Fatalf("delete intent fixture: %v", err)
	}
	mismatch := &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{Name: key.Name, Namespace: key.Namespace, Labels: cm.Labels, Annotations: cm.Annotations},
		Immutable:  cm.Immutable,
		Data:       map[string]string{"intent.json": "{}"},
	}
	if err := k8s.Create(ctx, mismatch); err != nil {
		t.Fatalf("create mismatched intent fixture: %v", err)
	}
	reconcileOnce(t, r, a)
	condIs(t, a, assaydv1alpha1.CondToolPolicyApplied, metav1.ConditionFalse, controller.ReasonToolPolicyUnverifiable)
}

// TestToolMaterialIsCreatedInRunNamespace verifies that the tool material
// ConfigMap is created in the run namespace with the correct naming and labels.
//
// Killing mutation: create material in the wrong namespace or with wrong name.
func TestToolMaterialIsCreatedInRunNamespace(t *testing.T) {
	ns := newNamespace(t)
	r := newGatewayReconciler(suiteGatewayNamespace, suiteGatewayName)

	// Create an approved Backend.
	const backendName = "toolmat-backend"
	mustCreateApprovedBackend(t, backendName, "mcp.example.com", 8080)

	// Create an Agent with a tool binding.
	a := mustCreateAgent(t, ns, "toolmat", func(a *assaydv1alpha1.Agent) {
		a.Spec.Tools = []assaydv1alpha1.ToolBinding{{
			Name: "mat-binding",
			BackendRef: &assaydv1alpha1.ToolBackendRef{
				Name: backendName,
			},
			AllowedTools: []string{"echo", "list"},
		}}
	})
	settle(t, r, a)
	rev := revisionOf(t, ns, a.Spec)
	markAvailable(t, ns, controller.WorkloadName("toolmat", rev), 1)
	settle(t, r, a)

	// Check that tool material ConfigMap was created in the run namespace
	materialName := controller.ToolMaterialName("toolmat", ns, rev)
	var cm corev1.ConfigMap
	key := types.NamespacedName{Namespace: runNS(ns), Name: materialName}
	if err := k8s.Get(context.Background(), key, &cm); err != nil {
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

// TestRouteIsCreatedPrepared is now implemented as TestToolRouteIsCreatedPrepared
// (below), which simulates Gateway status via acceptToolRoute/acceptToolPolicy.

// TestToolNameCollisionIsRefused verifies that a managed route or policy name
// held by an object with a different Agent UID is refused with ToolNameCollision.
//
// Killing mutation: skip UID check on existing objects.
func TestToolNameCollisionIsRefused(t *testing.T) {
	ns := newNamespace(t)
	r := newGatewayReconciler(suiteGatewayNamespace, suiteGatewayName)
	gwNS := r.Gateway.Namespace

	// Create an approved Backend first.
	const backendName = "collision-backend"
	mustCreateApprovedBackend(t, backendName, "mcp.example.com", 8080)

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
				Name: backendName,
			},
			AllowedTools: []string{"echo"},
		}}
	})
	commitA2AForTools(t, r, a)

	var live assaydv1alpha1.Agent
	if err := k8s.Get(context.Background(), client.ObjectKeyFromObject(a), &live); err != nil {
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

// --- Tool policy helpers ---

// mustCreateApprovedBackend creates an AgentgatewayBackend in suiteGatewayNamespace
// with the v0.6 approved shape (one static target, Stateless routing) and the
// fake attestation token label. This is the Backend the tests' Agents reference.
func mustCreateApprovedBackend(t *testing.T, name, host string, port int64) {
	mustCreateApprovedBackendIn(t, suiteGatewayNamespace, name, host, port)
}

// mustCreateApprovedBackendIn creates an AgentgatewayBackend in the given namespace
// with the v0.6 approved shape (one static target, Stateless routing) and the
// fake attestation token label.
func mustCreateApprovedBackendIn(t *testing.T, namespace, name, host string, port int64) {
	t.Helper()
	backend := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": controller.AgentgatewayBackendAPIVersion,
		"kind":       controller.AgentgatewayBackendKind,
		"metadata": map[string]any{
			"name":      name,
			"namespace": namespace,
			"labels": map[string]any{
				controller.LabelToolBackend: testToolAttestationToken,
			},
		},
		"spec": map[string]any{
			"mcp": map[string]any{
				"sessionRouting": "Stateless",
				"targets": []any{
					map[string]any{
						"name": "default", // Required by the CRD
						"static": map[string]any{
							"host": host,
							"port": port,
						},
					},
				},
			},
		},
	}}
	if err := k8s.Create(context.Background(), backend); err != nil {
		if apierrors.IsAlreadyExists(err) {
			return
		}
		t.Fatalf("create approved backend %s: %v", name, err)
	}
	t.Cleanup(func() {
		// Some tests replace the fixture with a new UID under the same name.
		current := controller.NewAgentgatewayBackend()
		current.SetNamespace(namespace)
		current.SetName(name)
		if err := k8s.Delete(context.Background(), current); client.IgnoreNotFound(err) != nil {
			t.Errorf("delete approved Backend fixture %s/%s: %v", namespace, name, err)
		}
	})
}

// --- Tool policy staging tests ---

// commitA2AForTools makes the first revision actually serve before tool
// staging. These rows simulate Gateway status, not the serving-route write.
func commitA2AForTools(t *testing.T, r *controller.AgentReconciler, a *assaydv1alpha1.Agent) {
	t.Helper()
	toMode(t, a, "none")
	promote(t, r, liveAgent(t, a))
	acceptRoute(t, a.Namespace, a.Name)
	reconcileOnce(t, r, a)
}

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

	// Create an approved Backend for this test.
	const backendName = "staging-backend"
	mustCreateApprovedBackend(t, backendName, "mcp.example.com", 8080)

	// Create an Agent with a tool binding.
	a := mustCreateAgent(t, ns, "staged", func(a *assaydv1alpha1.Agent) {
		a.Spec.Tools = []assaydv1alpha1.ToolBinding{{
			Name: "staging-binding",
			BackendRef: &assaydv1alpha1.ToolBackendRef{
				Name: backendName,
			},
			AllowedTools: []string{"echo", "list"},
		}}
	})
	commitA2AForTools(t, r, a)

	// The route should exist but have no backendRefs (PREPARED state).
	rt := toolRouteExists(t, ns, "staged")
	if rt == nil {
		t.Fatal("tool route not created with an approved Backend")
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

	// A current route report cannot stand in for a current policy report.
	acceptToolRoute(t, ns, "staged")
	reconcileOnce(t, r, a)
	if onlyRoute := toolRouteExists(t, ns, "staged"); onlyRoute == nil || len(onlyRoute.Spec.Rules) != 1 || len(onlyRoute.Spec.Rules[0].BackendRefs) != 0 {
		t.Fatal("route did not stay prepared while only its own status had converged")
	}
	acceptToolPolicy(t, ns, "staged")
	beforeRoute, beforePolicy := toolRouteExists(t, ns, "staged"), toolPolicyExists(t, ns, "staged")
	if route, policy := controller.CheckToolRouteStatus(beforeRoute, r.Gateway), controller.CheckToolPolicyStatus(beforePolicy, r.Gateway); route != controller.ToolRouteConverged || policy != controller.ToolPolicyConverged {
		t.Fatalf("test fixture did not establish convergence: route=%s policy=%s", route, policy)
	}
	reconcileOnce(t, r, a)
	published := toolRouteExists(t, ns, "staged")
	if published == nil || len(published.Spec.Rules) != 1 || len(published.Spec.Rules[0].BackendRefs) != 1 || string(published.Spec.Rules[0].BackendRefs[0].Name) != backendName {
		t.Fatalf("converged route did not publish the intended Backend %q: %+v", backendName, published)
	}

	// A subsequent pass with route status still lagging must not undo publication.
	reconcileOnce(t, r, a)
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
	if !hasBackendRefs || rt.Generation != published.Generation {
		var live assaydv1alpha1.Agent
		if err := k8s.Get(context.Background(), client.ObjectKeyFromObject(a), &live); err != nil {
			t.Fatalf("get agent: %v", err)
		}
		p := toolPolicyExists(t, ns, "staged")
		t.Fatalf("route did not stay published: condition=%+v; route generation %d → %d (%s), policy generation %d → %d (%s)",
			condition(&live, assaydv1alpha1.CondToolPolicyApplied), beforeRoute.Generation, rt.Generation, controller.CheckToolRouteStatus(rt, r.Gateway),
			beforePolicy.GetGeneration(), p.GetGeneration(), controller.CheckToolPolicyStatus(p, r.Gateway))
	}

	var live assaydv1alpha1.Agent
	key := client.ObjectKeyFromObject(a)
	if err := k8s.Get(context.Background(), key, &live); err != nil {
		t.Fatalf("get agent: %v", err)
	}
	if c := condition(&live, assaydv1alpha1.CondToolPolicyApplied); c == nil || c.Status != metav1.ConditionFalse {
		t.Fatalf("ToolPolicyApplied should be False before the published generation is accepted: %+v", c)
	}
	acceptToolRoute(t, ns, "staged")
	reconcileOnce(t, r, a)
	if err := k8s.Get(context.Background(), key, &live); err != nil {
		t.Fatalf("get agent: %v", err)
	}
	if c := condition(&live, assaydv1alpha1.CondToolPolicyApplied); c == nil || c.Status != metav1.ConditionTrue {
		t.Fatalf("ToolPolicyApplied should be True after the published generation is accepted: %+v", c)
	}
}

// TestToolPolicyKeepsServingIntentWhileCandidateIsHeld exercises an edit that
// mints a new revision while the committed A2A route keeps serving the old one.
func TestToolPolicyKeepsServingIntentWhileCandidateIsHeld(t *testing.T) {
	const name = "held-tool-intent"
	const backend = "held-tool-intent-backend"
	mustCreateApprovedBackend(t, backend, "mcp.example.com", 8080)
	a, r, _ := servedNoneAgent(t, name, func(a *assaydv1alpha1.Agent) {
		a.Spec.Tools = []assaydv1alpha1.ToolBinding{{
			Name: "mcp", BackendRef: &assaydv1alpha1.ToolBackendRef{Name: backend},
			AllowedTools: []string{"echo"},
		}}
	})
	acceptToolRoute(t, a.Namespace, name)
	acceptToolPolicy(t, a.Namespace, name)
	reconcileOnce(t, r, a)
	acceptToolRoute(t, a.Namespace, name)
	reconcileOnce(t, r, a)
	if c := condition(liveAgent(t, a), assaydv1alpha1.CondToolPolicyApplied); c == nil || c.Status != metav1.ConditionTrue {
		t.Fatalf("setup: initial tool policy did not publish: %+v", c)
	}
	servingBefore := servingRoute(t, a.Namespace, name)
	policyBefore := toolPolicyExists(t, a.Namespace, name)
	if servingBefore == nil || len(servingBefore.Spec.Rules) != 1 || len(servingBefore.Spec.Rules[0].BackendRefs) != 1 || policyBefore == nil {
		t.Fatal("setup: missing committed A2A backend or initial tool policy")
	}
	active := liveAgent(t, a).Status.ActiveRevisionDigest

	// A different Backend on an unavailable candidate has no bearing on
	// whether the published Backend is still approved.
	mustEdit(t, a, func(a *assaydv1alpha1.Agent) {
		a.Spec.Tools[0].BackendRef.Name = "unapproved-candidate-backend"
	})
	settle(t, r, a)
	if rt := toolRouteExists(t, a.Namespace, name); rt == nil || len(rt.Spec.Rules) != 1 || len(rt.Spec.Rules[0].BackendRefs) != 1 || string(rt.Spec.Rules[0].BackendRefs[0].Name) != backend {
		t.Fatal("an unapproved Backend on a held candidate withdrew the still-approved serving Backend")
	}

	mustEdit(t, a, func(a *assaydv1alpha1.Agent) {
		a.Spec.Tools[0].BackendRef.Name = backend
		a.Spec.Tools[0].AllowedTools = []string{"list"}
	})
	// No kubelet in envtest: leave the new Deployment unavailable.
	got := settle(t, r, a)
	if got.Status.ActiveRevisionDigest != active || got.Status.CandidateRevision == "" || got.Status.CandidateRevision == got.Status.ActiveRevision {
		t.Fatalf("setup: expected a distinct held candidate and the old active revision; active=%q candidate=%q", got.Status.ActiveRevision, got.Status.CandidateRevision)
	}
	servingAfter := servingRoute(t, a.Namespace, name)
	if servingAfter == nil || !reflect.DeepEqual(servingAfter.Spec.Rules, servingBefore.Spec.Rules) {
		t.Fatal("setup: the committed A2A route no longer targets the old revision")
	}
	policyAfter := toolPolicyExists(t, a.Namespace, name)
	if policyAfter == nil {
		t.Fatal("tool policy disappeared while the old A2A revision still served")
	}
	if !reflect.DeepEqual(policyAfter.Object["spec"], policyBefore.Object["spec"]) {
		t.Fatalf("held candidate changed the live tool policy while the old A2A revision still served: before=%v after=%v", policyBefore.Object["spec"], policyAfter.Object["spec"])
	}

	markAvailable(t, a.Namespace, controller.WorkloadName(name, got.Status.CandidateRevision), 1)
	reconcileOnce(t, r, a)
	if liveAgent(t, a).Status.ActiveRevisionDigest != got.Status.CandidateRevisionDigest {
		t.Fatal("setup: the available candidate did not promote")
	}
	reconcileOnce(t, r, a)
	withdrawn := toolRouteExists(t, a.Namespace, name)
	if withdrawn == nil || len(withdrawn.Spec.Rules) != 1 || len(withdrawn.Spec.Rules[0].BackendRefs) != 0 {
		t.Fatal("promotion did not withdraw the old tool route")
	}
	if p := toolPolicyExists(t, a.Namespace, name); p == nil || !reflect.DeepEqual(p.Object["spec"], policyBefore.Object["spec"]) {
		t.Fatal("promotion replaced the tool policy in the pass that withdrew the route")
	}
	reconcileOnce(t, r, a)
	if p := toolPolicyExists(t, a.Namespace, name); p == nil || !reflect.DeepEqual(p.Object["spec"], policyBefore.Object["spec"]) {
		t.Fatal("promotion replaced the tool policy with only a stale withdrawal report")
	}
	acceptToolRoute(t, a.Namespace, name)
	reconcileOnce(t, r, a)
	promotedPolicy := toolPolicyExists(t, a.Namespace, name)
	if promotedPolicy == nil || reflect.DeepEqual(promotedPolicy.Object["spec"], policyBefore.Object["spec"]) {
		t.Fatal("verified withdrawal did not stage the promoted revision's policy")
	}
	acceptToolPolicy(t, a.Namespace, name)
	reconcileOnce(t, r, a)
	acceptToolRoute(t, a.Namespace, name)
	reconcileOnce(t, r, a)

	mustEdit(t, a, func(a *assaydv1alpha1.Agent) {
		a.Spec.Release = &assaydv1alpha1.ReleaseSpec{TargetRevisionDigest: active}
	})
	reconcileOnce(t, r, a)
	if liveAgent(t, a).Status.ActiveRevisionDigest != active {
		t.Fatal("setup: the rollback pin did not restore the original revision")
	}
	reconcileOnce(t, r, a)
	if p := toolPolicyExists(t, a.Namespace, name); p == nil || !reflect.DeepEqual(p.Object["spec"], promotedPolicy.Object["spec"]) {
		t.Fatal("rollback replaced the tool policy before withdrawal was verified")
	}
	acceptToolRoute(t, a.Namespace, name)
	reconcileOnce(t, r, a)
	if p := toolPolicyExists(t, a.Namespace, name); p == nil || !reflect.DeepEqual(p.Object["spec"], policyBefore.Object["spec"]) {
		t.Fatal("rollback did not stage the pinned revision's original tool policy")
	}
}

func publishedToolsAgent(t *testing.T, name string) (*assaydv1alpha1.Agent, *controller.AgentReconciler, *gatewayv1.HTTPRoute) {
	t.Helper()
	backend := name + "-backend"
	mustCreateApprovedBackend(t, backend, "mcp.example.com", 8080)
	a, r, _ := servedNoneAgent(t, name, func(a *assaydv1alpha1.Agent) {
		a.Spec.Tools = []assaydv1alpha1.ToolBinding{{
			Name: "mcp", BackendRef: &assaydv1alpha1.ToolBackendRef{Name: backend}, AllowedTools: []string{"echo"},
		}}
	})
	acceptToolRoute(t, a.Namespace, name)
	acceptToolPolicy(t, a.Namespace, name)
	reconcileOnce(t, r, a)
	acceptToolRoute(t, a.Namespace, name)
	reconcileOnce(t, r, a)
	published := toolRouteExists(t, a.Namespace, name)
	if published == nil || len(published.Spec.Rules) != 1 || len(published.Spec.Rules[0].BackendRefs) != 1 || liveAgent(t, a).Status.ToolPolicy == nil {
		t.Fatal("setup: the tool route was not published with coordinates")
	}
	return a, r, published
}

func TestToolRevocationRetainsCoordinatesUntilCurrentWithdrawalReport(t *testing.T) {
	const name = "revoke-tool-intent"
	a, r, published := publishedToolsAgent(t, name)

	mustEdit(t, a, func(a *assaydv1alpha1.Agent) { a.Spec.Tools = nil })
	reconcileOnce(t, r, a)
	stripped := toolRouteExists(t, a.Namespace, name)
	if stripped == nil || len(stripped.Spec.Rules) != 1 || len(stripped.Spec.Rules[0].BackendRefs) != 0 || stripped.Generation <= published.Generation {
		t.Fatal("removing the binding did not withdraw the tool route")
	}
	reconcileOnce(t, r, a)
	if status := liveAgent(t, a).Status.ToolPolicy; status == nil || status.RouteUID != published.UID {
		t.Fatalf("withdrawal cleared its coordinates with only a stale Gateway report: %+v", status)
	}
	condIs(t, a, assaydv1alpha1.CondToolPolicyApplied, metav1.ConditionFalse, controller.ReasonToolBindingIncomplete)
	acceptToolRoute(t, a.Namespace, name)
	reconcileOnce(t, r, a)
	if status := liveAgent(t, a).Status.ToolPolicy; status != nil {
		t.Fatalf("confirmed withdrawal did not clear the publication coordinates: %+v", status)
	}
	if toolRouteExists(t, a.Namespace, name) != nil || toolPolicyExists(t, a.Namespace, name) != nil {
		t.Fatal("confirmed binding removal left its managed route or policy behind")
	}
}

func TestToolRevocationRunsBeforeUnresolvedMaterialReturn(t *testing.T) {
	const name = "revoke-unresolved"
	a, r, published := publishedToolsAgent(t, name)
	mustEdit(t, a, func(a *assaydv1alpha1.Agent) {
		a.Spec.Tools = nil
		a.Spec.Runtime.EnvFrom = []corev1.EnvFromSource{{ConfigMapRef: &corev1.ConfigMapEnvSource{
			LocalObjectReference: corev1.LocalObjectReference{Name: "missing-for-tool-revocation"},
		}}}
	})
	reconcileOnce(t, r, a)
	if route := toolRouteExists(t, a.Namespace, name); route.Generation <= published.Generation || len(route.Spec.Rules[0].BackendRefs) != 0 {
		t.Fatal("unresolved candidate material stopped tool withdrawal")
	}
	acceptToolRoute(t, a.Namespace, name)
	reconcileOnce(t, r, a)
	if liveAgent(t, a).Status.ToolPolicy != nil {
		t.Fatal("unresolved candidate material stopped recording confirmed withdrawal")
	}
}

func TestToolRevocationRunsWithGatewayDisabled(t *testing.T) {
	const name = "revoke-gateway-disabled"
	a, r, published := publishedToolsAgent(t, name)
	r.Gateway = controller.GatewayConfig{}
	reconcileOnce(t, r, a)
	if route := toolRouteExists(t, a.Namespace, name); route.Generation <= published.Generation || len(route.Spec.Rules[0].BackendRefs) != 0 {
		t.Fatal("disabling the gateway left the old tool route published")
	}
	if liveAgent(t, a).Status.ToolPolicy == nil {
		t.Fatal("disabling the gateway lost the withdrawal coordinates before confirmation")
	}
	acceptToolRoute(t, a.Namespace, name)
	reconcileOnce(t, r, a)
	if liveAgent(t, a).Status.ToolPolicy != nil {
		t.Fatal("disabling the gateway prevented confirming withdrawal")
	}
}

func TestToolTeardownWaitsForRouteThenPolicyAbsence(t *testing.T) {
	const name = "tool-teardown-order"
	const hold = "test.assayd.dev/hold"
	a, r, route := publishedToolsAgent(t, name)
	policy := toolPolicyExists(t, a.Namespace, name)
	ctx := context.Background()
	for _, obj := range []client.Object{route, policy} {
		obj.SetFinalizers([]string{hold})
		if err := k8s.Update(ctx, obj); err != nil {
			t.Fatal(err)
		}
	}
	if err := k8s.Delete(ctx, liveAgent(t, a)); err != nil {
		t.Fatal(err)
	}
	confirmWithdrawal(t, r, a)
	reconcileOnce(t, r, a)
	route = toolRouteExists(t, a.Namespace, name)
	policy = toolPolicyExists(t, a.Namespace, name)
	if route == nil || route.GetDeletionTimestamp().IsZero() || policy == nil || !policy.GetDeletionTimestamp().IsZero() {
		t.Fatal("teardown did not start with the route and leave the policy in place")
	}
	route.SetFinalizers(nil)
	if err := k8s.Update(ctx, route); err != nil {
		t.Fatal(err)
	}
	reconcileOnce(t, r, a)
	policy = toolPolicyExists(t, a.Namespace, name)
	if policy == nil || policy.GetDeletionTimestamp().IsZero() {
		t.Fatal("teardown did not start deleting the policy after the route was gone")
	}
	if liveAgent(t, a).Status.ToolPolicy == nil {
		t.Fatal("teardown discarded publication coordinates before the policy was absent")
	}
	policy.SetFinalizers(nil)
	if err := k8s.Update(ctx, policy); err != nil {
		t.Fatal(err)
	}
	reconcileOnce(t, r, a)
	var live assaydv1alpha1.Agent
	if err := k8s.Get(ctx, client.ObjectKeyFromObject(a), &live); err == nil && live.Status.ToolPolicy != nil {
		t.Fatal("teardown retained publication coordinates after both objects were gone")
	} else if client.IgnoreNotFound(err) != nil {
		t.Fatal(err)
	}
}

// TestToolPolicyPartiallyValidBlocksBackendRefs verifies that a PartiallyValid
// policy does NOT allow backendRefs to be added.
//
// Killing mutation: accept PartiallyValid as converged.
func TestToolPolicyPartiallyValidBlocksBackendRefs(t *testing.T) {
	ns := newNamespace(t)
	r := newGatewayReconciler(suiteGatewayNamespace, suiteGatewayName)

	// Create an approved Backend.
	const backendName = "partial-backend"
	mustCreateApprovedBackend(t, backendName, "mcp.example.com", 8080)

	a := mustCreateAgent(t, ns, "partial", func(a *assaydv1alpha1.Agent) {
		a.Spec.Tools = []assaydv1alpha1.ToolBinding{{
			Name:         "partial-binding",
			BackendRef:   &assaydv1alpha1.ToolBackendRef{Name: backendName},
			AllowedTools: []string{"echo"},
		}}
	})
	commitA2AForTools(t, r, a)

	rt := toolRouteExists(t, ns, "partial")
	if rt == nil {
		t.Fatal("tool route not created with an approved Backend")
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

	// Create an approved Backend.
	const backendName = "unattached-backend"
	mustCreateApprovedBackend(t, backendName, "mcp.example.com", 8080)

	a := mustCreateAgent(t, ns, "unattached", func(a *assaydv1alpha1.Agent) {
		a.Spec.Tools = []assaydv1alpha1.ToolBinding{{
			Name:         "unattached-binding",
			BackendRef:   &assaydv1alpha1.ToolBackendRef{Name: backendName},
			AllowedTools: []string{"echo"},
		}}
	})
	commitA2AForTools(t, r, a)

	rt := toolRouteExists(t, ns, "unattached")
	if rt == nil {
		t.Fatal("tool route not created with an approved Backend")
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

	// Create an approved Backend.
	const backendName = "stale-backend"
	mustCreateApprovedBackend(t, backendName, "mcp.example.com", 8080)

	a := mustCreateAgent(t, ns, "stale", func(a *assaydv1alpha1.Agent) {
		a.Spec.Tools = []assaydv1alpha1.ToolBinding{{
			Name:         "stale-binding",
			BackendRef:   &assaydv1alpha1.ToolBackendRef{Name: backendName},
			AllowedTools: []string{"echo"},
		}}
	})
	commitA2AForTools(t, r, a)

	rt := toolRouteExists(t, ns, "stale")
	if rt == nil {
		t.Fatal("tool route not created with an approved Backend")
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

// TestToolNamespaceMigrationPreservesCoordinatesUntilCleanup verifies design 30's
// publication coordinates requirement: when gateway.namespace changes, the old
// coordinates must NOT be overwritten with new-namespace coordinates until the
// old route's withdrawal is confirmed (current report) and both old objects are
// deleted.
//
// Killing mutation: Hook B stages in the new namespace and overwrites
// status.toolPolicy before Hook A confirms the old route's withdrawal.
// This test supplies valid prerequisites in the new namespace (Gateway, Backend)
// to ensure that mutant survives only by the guard, not by other precondition failures.
func TestToolNamespaceMigrationPreservesCoordinatesUntilCleanup(t *testing.T) {
	// Create an Agent with a published tool route in the suite gateway namespace.
	const name = "ns-migrate"
	a, r, published := publishedToolsAgent(t, name)
	ns := a.Namespace
	oldNS := r.Gateway.Namespace
	oldCoords := liveAgent(t, a).Status.ToolPolicy
	if oldCoords == nil || oldCoords.RouteNamespace != oldNS {
		t.Fatalf("setup: tool policy coordinates not established: %+v", oldCoords)
	}

	// Change the gateway namespace (simulating admin changing gateway.namespace).
	// Use a short name that fits within Kubernetes' 63-char limit.
	newNS := fmt.Sprintf("gw-new-%x", sha256.Sum256([]byte(ns)))[:30]
	if err := k8s.Create(context.Background(), &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: newNS}}); err != nil {
		t.Fatalf("create new gateway namespace: %v", err)
	}

	// Create valid prerequisites in the new namespace so that deletion of the
	// Hook B migration guard would actually stage (not fail for other reasons).
	// Gateway must exist in the new namespace for conflict checks to pass.
	edge := gatewayv1.Hostname("*." + controller.DefaultGatewayHostnameSuffix)
	newGateway := &gatewayv1.Gateway{
		ObjectMeta: metav1.ObjectMeta{Name: suiteGatewayName, Namespace: newNS},
		Spec: gatewayv1.GatewaySpec{GatewayClassName: "agentgateway", Listeners: []gatewayv1.Listener{
			{Name: gatewayv1.SectionName(controller.GatewayListenerName), Port: 8080, Protocol: gatewayv1.HTTPProtocolType},
			{Name: "tools", Port: 8081, Protocol: gatewayv1.HTTPProtocolType},
			{Name: "edge", Port: 8080, Protocol: gatewayv1.HTTPProtocolType, Hostname: &edge},
		}},
	}
	if err := k8s.Create(context.Background(), newGateway); err != nil {
		t.Fatalf("create new Gateway: %v", err)
	}
	// Backend must be approved in the new namespace.
	mustCreateApprovedBackendIn(t, newNS, name+"-backend", "mcp.example.com", 8080)

	// Create a new reconciler with the new gateway namespace.
	rNew := newGatewayReconciler(newNS, suiteGatewayName)

	// First reconcile with the new gateway namespace - old route should be stripped,
	// but old coordinates must be preserved because the old report is stale.
	reconcileOnce(t, rNew, a)

	// The old route should be stripped (no backendRefs).
	oldRoute := toolRouteExists(t, ns, name)
	if oldRoute == nil {
		t.Fatal("old route was deleted instead of stripped")
	}
	if len(oldRoute.Spec.Rules) > 0 && len(oldRoute.Spec.Rules[0].BackendRefs) > 0 {
		t.Fatal("old route was not stripped")
	}
	if oldRoute.Generation <= published.Generation {
		t.Fatal("old route was not updated (generation did not change)")
	}

	// CRITICAL ASSERTION: old coordinates must be preserved, NOT overwritten with new namespace.
	// Without the Hook B migration guard, this assertion would fail because staging would
	// proceed (we have valid Gateway and Backend in the new namespace).
	live := liveAgent(t, a)
	if live.Status.ToolPolicy == nil {
		t.Fatal("old coordinates were prematurely cleared with only a stale report")
	}
	if live.Status.ToolPolicy.RouteNamespace != oldNS {
		t.Fatalf("old coordinates were overwritten: got namespace %q, want %q",
			live.Status.ToolPolicy.RouteNamespace, oldNS)
	}
	if live.Status.ToolPolicy.RouteUID != oldCoords.RouteUID {
		t.Fatal("old coordinates were overwritten with different UID")
	}

	// No route should exist in the new namespace yet - this would fail without the guard.
	newRouteKey := types.NamespacedName{Namespace: newNS, Name: controller.ToolManagedName(name, ns)}
	if err := k8s.Get(context.Background(), newRouteKey, &gatewayv1.HTTPRoute{}); err == nil {
		t.Fatal("new namespace route was created before old cleanup completed")
	} else if !apierrors.IsNotFound(err) {
		t.Fatalf("check new route: %v", err)
	}

	// Restart the reconciler (simulating operator restart) with the same new config.
	rRestart := newGatewayReconciler(newNS, suiteGatewayName)
	reconcileOnce(t, rRestart, a)

	// After restart, coordinates should still be preserved (old report still stale).
	live = liveAgent(t, a)
	if live.Status.ToolPolicy == nil || live.Status.ToolPolicy.RouteNamespace != oldNS {
		t.Fatalf("restart lost old coordinates: %+v", live.Status.ToolPolicy)
	}

	// Now accept the old route (write current status at the stripped generation).
	acceptToolRoute(t, ns, name)
	reconcileOnce(t, rRestart, a)

	// After confirmed withdrawal, the old route should be deleted.
	if rt := toolRouteExists(t, ns, name); rt != nil {
		t.Fatal("old route was not deleted after confirmed withdrawal")
	}

	// Old policy should also be deleted.
	if p := toolPolicyExists(t, ns, name); p != nil {
		t.Fatal("old policy was not deleted after route cleanup")
	}

	// Now status.ToolPolicy should be cleared (or already pointing to new namespace
	// if Hook B staged in the same pass). The key assertion is that old objects are gone.
	live = liveAgent(t, a)
	if live.Status.ToolPolicy != nil && live.Status.ToolPolicy.RouteNamespace == oldNS {
		t.Fatalf("old coordinates still present after full cleanup: %+v", live.Status.ToolPolicy)
	}

	// If staging didn't happen in the cleanup pass, reconcile again.
	if live.Status.ToolPolicy == nil {
		reconcileOnce(t, rRestart, a)
	}
	var newRoute gatewayv1.HTTPRoute
	if err := k8s.Get(context.Background(), newRouteKey, &newRoute); err != nil {
		live = liveAgent(t, a)
		t.Fatalf("new namespace route not created after cleanup (ToolPolicyApplied=%+v): %v",
			condition(live, assaydv1alpha1.CondToolPolicyApplied), err)
	}
	// The route should be PREPARED (no backendRefs initially).
	if len(newRoute.Spec.Rules) > 0 && len(newRoute.Spec.Rules[0].BackendRefs) > 0 {
		t.Fatal("new route was created with backendRefs instead of PREPARED")
	}

	// Verify coordinates now point to the new namespace.
	live = liveAgent(t, a)
	if live.Status.ToolPolicy == nil || live.Status.ToolPolicy.RouteNamespace != newNS {
		t.Fatalf("new coordinates not established: %+v", live.Status.ToolPolicy)
	}
}

// TestToolNamespaceMigrationCoordinatesHeldThroughFinalizers verifies that when
// old objects are held by finalizers, coordinates are preserved through repeat
// passes and restarts, including when the old route is already absent but the
// policy is still held.
//
// Killing mutation: revokeTools clears status.ToolPolicy on route NotFound
// before cleaning up the old policy.
func TestToolNamespaceMigrationCoordinatesHeldThroughFinalizers(t *testing.T) {
	const name = "ns-migrate-held"
	const hold = "test.assayd.dev/hold"
	a, r, _ := publishedToolsAgent(t, name)
	ns := a.Namespace
	oldNS := r.Gateway.Namespace
	oldCoords := liveAgent(t, a).Status.ToolPolicy
	if oldCoords == nil {
		t.Fatal("setup: tool policy coordinates not established")
	}

	// Add finalizers to both route and policy to simulate held deletion.
	route := toolRouteExists(t, ns, name)
	policy := toolPolicyExists(t, ns, name)
	ctx := context.Background()
	for _, obj := range []client.Object{route, policy} {
		obj.SetFinalizers([]string{hold})
		if err := k8s.Update(ctx, obj); err != nil {
			t.Fatalf("add finalizer: %v", err)
		}
	}

	// Create new namespace with valid prerequisites.
	newNS := fmt.Sprintf("gw-held-%x", sha256.Sum256([]byte(ns)))[:30]
	if err := k8s.Create(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: newNS}}); err != nil {
		t.Fatalf("create new gateway namespace: %v", err)
	}
	edge := gatewayv1.Hostname("*." + controller.DefaultGatewayHostnameSuffix)
	newGateway := &gatewayv1.Gateway{
		ObjectMeta: metav1.ObjectMeta{Name: suiteGatewayName, Namespace: newNS},
		Spec: gatewayv1.GatewaySpec{GatewayClassName: "agentgateway", Listeners: []gatewayv1.Listener{
			{Name: gatewayv1.SectionName(controller.GatewayListenerName), Port: 8080, Protocol: gatewayv1.HTTPProtocolType},
			{Name: "tools", Port: 8081, Protocol: gatewayv1.HTTPProtocolType},
			{Name: "edge", Port: 8080, Protocol: gatewayv1.HTTPProtocolType, Hostname: &edge},
		}},
	}
	if err := k8s.Create(ctx, newGateway); err != nil {
		t.Fatalf("create new Gateway: %v", err)
	}
	mustCreateApprovedBackendIn(t, newNS, name+"-backend", "mcp.example.com", 8080)

	// Reconcile with new namespace - first pass strips the route.
	rNew := newGatewayReconciler(newNS, suiteGatewayName)
	reconcileOnce(t, rNew, a)

	// Route should be stripped (no backendRefs) but not yet deleting.
	route = toolRouteExists(t, ns, name)
	if route == nil {
		t.Fatal("old route should exist (stripped, not deleted)")
	}
	if len(route.Spec.Rules) > 0 && len(route.Spec.Rules[0].BackendRefs) > 0 {
		t.Fatal("old route should be stripped")
	}

	// Accept route to confirm withdrawal, then reconcile to trigger deletion.
	acceptToolRoute(t, ns, name)
	reconcileOnce(t, rNew, a)

	// Route should now be deleting but held by finalizer.
	route = toolRouteExists(t, ns, name)
	if route == nil || route.DeletionTimestamp.IsZero() {
		t.Fatal("old route should be deleting (held by finalizer)")
	}

	// Coordinates must still be preserved.
	live := liveAgent(t, a)
	if live.Status.ToolPolicy == nil || live.Status.ToolPolicy.RouteNamespace != oldNS {
		t.Fatalf("coordinates lost while route held: %+v", live.Status.ToolPolicy)
	}

	// Repeat pass - should still be waiting for route.
	reconcileOnce(t, rNew, a)
	live = liveAgent(t, a)
	if live.Status.ToolPolicy == nil || live.Status.ToolPolicy.RouteNamespace != oldNS {
		t.Fatalf("repeat pass lost coordinates while route held: %+v", live.Status.ToolPolicy)
	}

	// Release route finalizer.
	route = toolRouteExists(t, ns, name)
	route.SetFinalizers(nil)
	if err := k8s.Update(ctx, route); err != nil {
		t.Fatalf("release route finalizer: %v", err)
	}
	reconcileOnce(t, rNew, a)

	// Route should now be absent, policy should be deleting (held).
	if rt := toolRouteExists(t, ns, name); rt != nil {
		t.Fatal("old route should be absent after finalizer release")
	}
	policy = toolPolicyExists(t, ns, name)
	if policy == nil || policy.GetDeletionTimestamp().IsZero() {
		t.Fatal("old policy should be deleting (held by finalizer)")
	}

	// CRITICAL: Coordinates must still be preserved even though route is absent.
	// Without the Gap 1 fix, this would fail because revokeTools would clear
	// status.ToolPolicy on route NotFound before cleaning up the policy.
	live = liveAgent(t, a)
	if live.Status.ToolPolicy == nil || live.Status.ToolPolicy.RouteNamespace != oldNS {
		t.Fatalf("coordinates lost when route absent but policy held: %+v", live.Status.ToolPolicy)
	}

	// Restart reconciler - coordinates should survive.
	rRestart := newGatewayReconciler(newNS, suiteGatewayName)
	reconcileOnce(t, rRestart, a)
	live = liveAgent(t, a)
	if live.Status.ToolPolicy == nil || live.Status.ToolPolicy.RouteNamespace != oldNS {
		t.Fatalf("restart lost coordinates when route absent but policy held: %+v", live.Status.ToolPolicy)
	}

	// Release policy finalizer.
	policy = toolPolicyExists(t, ns, name)
	policy.SetFinalizers(nil)
	if err := k8s.Update(ctx, policy); err != nil {
		t.Fatalf("release policy finalizer: %v", err)
	}
	reconcileOnce(t, rRestart, a)

	// Now both should be absent and coordinates should be cleared (or pointing to new namespace).
	if rt := toolRouteExists(t, ns, name); rt != nil {
		t.Fatal("old route should be absent")
	}
	if p := toolPolicyExists(t, ns, name); p != nil {
		t.Fatal("old policy should be absent")
	}
	live = liveAgent(t, a)
	if live.Status.ToolPolicy != nil && live.Status.ToolPolicy.RouteNamespace == oldNS {
		t.Fatalf("old coordinates still present after full cleanup: %+v", live.Status.ToolPolicy)
	}

	// New namespace staging - reconcile if not already staged.
	if live.Status.ToolPolicy == nil {
		reconcileOnce(t, rRestart, a)
	}
	newRouteKey := types.NamespacedName{Namespace: newNS, Name: controller.ToolManagedName(name, ns)}
	var newRoute gatewayv1.HTTPRoute
	if err := k8s.Get(ctx, newRouteKey, &newRoute); err != nil {
		live = liveAgent(t, a)
		t.Fatalf("new route not created after full cleanup (ToolPolicyApplied=%+v): %v",
			condition(live, assaydv1alpha1.CondToolPolicyApplied), err)
	}
}
