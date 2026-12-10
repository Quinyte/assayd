// SPDX-FileCopyrightText: 2026 Quinyte
// SPDX-License-Identifier: Apache-2.0

package envtest

import (
	"context"
	"fmt"
	"testing"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"

	assaydv1alpha1 "github.com/Quinyte/assayd/api/v1alpha1"
	"github.com/Quinyte/assayd/internal/controller"
)

// Design 07 A10: the operator writes an ingress-only NetworkPolicy named
// assayd-ingress into each run namespace before workload or route convergence.
// The policy allows ingress from the Gateway pods and the operator pods only.

const ingressPolicyName = "assayd-ingress"

func getIngressPolicy(t *testing.T, ns string) *networkingv1.NetworkPolicy {
	t.Helper()
	var pol networkingv1.NetworkPolicy
	if err := k8s.Get(context.Background(),
		types.NamespacedName{Namespace: ns, Name: ingressPolicyName}, &pol); err != nil {
		t.Fatalf("get ingress policy in %s: %v", ns, err)
	}
	return &pol
}

// newIngressPolicyReconciler returns a reconciler with ingress policy enabled.
func newIngressPolicyReconciler() *controller.AgentReconciler {
	r := newGatewayReconciler(suiteGatewayNamespace, suiteGatewayName)
	r.IngressPolicy = controller.IngressPolicyConfig{
		Enabled: true,
		GatewayPodLabels: map[string]string{
			"app": "agentgateway",
		},
		OperatorPodLabels: map[string]string{
			"app.kubernetes.io/name":      "assayd",
			"app.kubernetes.io/component": "agent-operator",
		},
	}
	return r
}

// TestIngressPolicyCreatedWithRunNamespace verifies the policy is created when
// the run namespace is first created, before any workload.
func TestIngressPolicyCreatedWithRunNamespace(t *testing.T) {
	ns := newNamespace(t)
	a := agentWithPrompt(t, ns, "netpol")
	r := newIngressPolicyReconciler()
	settle(t, r, a)

	run := runNS(ns)
	pol := getIngressPolicy(t, run)

	// Verify name
	if pol.Name != ingressPolicyName {
		t.Errorf("policy name=%s, want %s", pol.Name, ingressPolicyName)
	}

	// Verify it selects all pods in the namespace
	if len(pol.Spec.PodSelector.MatchLabels) != 0 || len(pol.Spec.PodSelector.MatchExpressions) != 0 {
		t.Errorf("policy selects specific pods; should select all in namespace")
	}

	// Verify ingress rules have two peers (OR semantics in From list)
	if len(pol.Spec.Ingress) != 1 {
		t.Fatalf("want one ingress rule, got %d", len(pol.Spec.Ingress))
	}
	if len(pol.Spec.Ingress[0].From) != 2 {
		t.Errorf("want two ingress peers (gateway + operator), got %d", len(pol.Spec.Ingress[0].From))
	}

	// Verify no egress rules
	if len(pol.Spec.Egress) != 0 {
		t.Errorf("policy has %d egress rules; A10 says none", len(pol.Spec.Egress))
	}

	// Verify no port restrictions
	for _, rule := range pol.Spec.Ingress {
		if len(rule.Ports) != 0 {
			t.Errorf("ingress rule has port restrictions; A10 says no port filter")
		}
	}

	// Verify the policy type is Ingress only
	if len(pol.Spec.PolicyTypes) != 1 || pol.Spec.PolicyTypes[0] != networkingv1.PolicyTypeIngress {
		t.Errorf("PolicyTypes=%v, want [Ingress]", pol.Spec.PolicyTypes)
	}
}

// TestIngressPolicyExactSpec pins the exact expected spec shape.
func TestIngressPolicyExactSpec(t *testing.T) {
	ns := newNamespace(t)
	a := agentWithPrompt(t, ns, "exact")
	r := newIngressPolicyReconciler()
	r.IngressPolicy.GatewayPodLabels = map[string]string{
		"app": "agentgateway",
	}
	r.IngressPolicy.OperatorPodLabels = map[string]string{
		"app.kubernetes.io/name":      "assayd",
		"app.kubernetes.io/component": "agent-operator",
	}
	settle(t, r, a)

	run := runNS(ns)
	pol := getIngressPolicy(t, run)

	// Pin the exact spec we expect.
	wantSpec := networkingv1.NetworkPolicySpec{
		PodSelector: metav1.LabelSelector{},
		Ingress: []networkingv1.NetworkPolicyIngressRule{{
			From: []networkingv1.NetworkPolicyPeer{
				{
					NamespaceSelector: &metav1.LabelSelector{
						MatchLabels: map[string]string{
							"kubernetes.io/metadata.name": suiteGatewayNamespace,
						},
					},
					PodSelector: &metav1.LabelSelector{
						MatchLabels: map[string]string{"app": "agentgateway"},
					},
				},
				{
					NamespaceSelector: &metav1.LabelSelector{
						MatchLabels: map[string]string{
							"kubernetes.io/metadata.name": r.OperatorNamespace,
						},
					},
					PodSelector: &metav1.LabelSelector{
						MatchLabels: map[string]string{
							"app.kubernetes.io/name":      "assayd",
							"app.kubernetes.io/component": "agent-operator",
						},
					},
				},
			},
		}},
		PolicyTypes: []networkingv1.PolicyType{networkingv1.PolicyTypeIngress},
	}

	if !equality.Semantic.DeepEqual(pol.Spec, wantSpec) {
		t.Errorf("policy spec mismatch:\ngot:  %#v\nwant: %#v", pol.Spec, wantSpec)
	}
}

// TestIngressPolicyOwnerReference verifies the policy has a non-controller
// OwnerReference to the run Namespace with matching UID.
func TestIngressPolicyOwnerReference(t *testing.T) {
	ns := newNamespace(t)
	a := agentWithPrompt(t, ns, "owner")
	r := newIngressPolicyReconciler()
	settle(t, r, a)

	run := runNS(ns)
	var runNsObj corev1.Namespace
	if err := k8s.Get(context.Background(), types.NamespacedName{Name: run}, &runNsObj); err != nil {
		t.Fatalf("get run namespace: %v", err)
	}

	pol := getIngressPolicy(t, run)

	// Find the OwnerReference to the namespace.
	var found bool
	for _, ref := range pol.OwnerReferences {
		if ref.APIVersion == "v1" && ref.Kind == "Namespace" &&
			ref.Name == runNsObj.Name && ref.UID == runNsObj.UID {
			found = true
			// Verify non-controller, non-blocking.
			if ref.Controller != nil && *ref.Controller {
				t.Error("OwnerReference.Controller should be false")
			}
			if ref.BlockOwnerDeletion != nil && *ref.BlockOwnerDeletion {
				t.Error("OwnerReference.BlockOwnerDeletion should be false")
			}
		}
	}
	if !found {
		t.Errorf("policy has no OwnerReference to namespace %s (UID %s)", runNsObj.Name, runNsObj.UID)
	}
}

// TestIngressPolicyDriftCorrected verifies that if someone modifies the policy,
// the operator repairs it on the next reconcile using DeepEqual comparison.
func TestIngressPolicyDriftCorrected(t *testing.T) {
	ns := newNamespace(t)
	a := agentWithPrompt(t, ns, "drift")
	r := newIngressPolicyReconciler()
	settle(t, r, a)

	run := runNS(ns)
	pol := getIngressPolicy(t, run)
	origSpec := pol.Spec.DeepCopy()

	// Modify the policy: add an extra ingress peer (same-size change is still drift).
	pol.Spec.Ingress[0].From = append(pol.Spec.Ingress[0].From, networkingv1.NetworkPolicyPeer{
		PodSelector: &metav1.LabelSelector{MatchLabels: map[string]string{"evil": "pod"}},
	})
	if err := k8s.Update(context.Background(), pol); err != nil {
		t.Fatalf("plant drift: %v", err)
	}

	// Verify drift is in place
	pol2 := getIngressPolicy(t, run)
	if equality.Semantic.DeepEqual(pol2.Spec, *origSpec) {
		t.Fatal("drift did not persist")
	}

	// Reconcile and verify repair
	settle(t, r, a)
	pol3 := getIngressPolicy(t, run)
	if !equality.Semantic.DeepEqual(pol3.Spec, *origSpec) {
		t.Errorf("policy was not repaired:\ngot:  %#v\nwant: %#v", pol3.Spec, *origSpec)
	}
}

// TestIngressPolicyIdempotentNoUpdate measures API calls. An update that
// changes nothing can leave resourceVersion unchanged.
func TestIngressPolicyIdempotentNoUpdate(t *testing.T) {
	ns := newNamespace(t)
	a := agentWithPrompt(t, ns, "idempotent")
	r := newIngressPolicyReconciler()
	settle(t, r, a)

	run := runNS(ns)
	_ = getIngressPolicy(t, run)
	failure := &failingNetworkPolicyClient{Client: r.Client, failOn: "update", namespace: run}
	r.Client = failure
	settle(t, r, a)
	if failure.attempts != 0 {
		t.Errorf("policy update attempted despite no spec change (%d calls)", failure.attempts)
	}
}

// TestIngressPolicyForeignCollisionStopsConvergence verifies that if a
// same-name policy exists that wasn't created by this operator (wrong
// OwnerReference), convergence stops and is reported.
func TestIngressPolicyForeignCollisionStopsConvergence(t *testing.T) {
	ns := newNamespace(t)
	a := agentWithPrompt(t, ns, "collision")
	r := newIngressPolicyReconciler()

	// Pre-create the run namespace (but not the policy) so we control the setup
	runName := provisionRunNamespace(t, ns)

	// Create a foreign policy with the same name but wrong OwnerReference (or none)
	foreign := &networkingv1.NetworkPolicy{
		ObjectMeta: metav1.ObjectMeta{
			Name:      ingressPolicyName,
			Namespace: runName,
			// No OwnerReference to this namespace - looks foreign
		},
		Spec: networkingv1.NetworkPolicySpec{
			PodSelector: metav1.LabelSelector{},
		},
	}
	if err := k8s.Create(context.Background(), foreign); err != nil {
		t.Fatalf("create foreign policy: %v", err)
	}

	// Reconcile - should detect collision and report via RunNamespaceUnavailable
	got := settle(t, r, a)

	// Verify the agent is degraded with RunNamespaceUnavailable=IngressPolicyCollision
	c := conditionByType(got, string(assaydv1alpha1.CondRunNamespaceUnavailable))
	if c == nil {
		t.Fatal("RunNamespaceUnavailable condition not found")
	}
	if c.Status != metav1.ConditionTrue {
		t.Errorf("RunNamespaceUnavailable.Status=%s, want True", c.Status)
	}
	if c.Reason != controller.ReasonIngressPolicyCollision {
		t.Errorf("Reason=%s, want %s", c.Reason, controller.ReasonIngressPolicyCollision)
	}
	if got.Status.Phase != assaydv1alpha1.PhaseDegraded {
		t.Errorf("phase=%s, want Degraded", got.Status.Phase)
	}

	// Verify no workload was created (convergence stopped)
	var dl appsv1.DeploymentList
	if err := k8s.List(context.Background(), &dl, client.InNamespace(runName)); err != nil {
		t.Fatalf("list deployments: %v", err)
	}
	for _, d := range dl.Items {
		if d.Labels[controller.LabelAgentUID] == string(a.UID) {
			t.Error("workload was created despite foreign policy collision")
		}
	}
}

// TestIngressPolicyDisabledNoWrite verifies that when ingress policy is disabled,
// no NetworkPolicy is created.
func TestIngressPolicyDisabledNoWrite(t *testing.T) {
	ns := newNamespace(t)
	a := agentWithPrompt(t, ns, "disabled")
	// Use regular reconciler with no ingress policy config
	r := newGatewayReconciler(suiteGatewayNamespace, suiteGatewayName)
	settle(t, r, a)

	run := runNS(ns)
	var pol networkingv1.NetworkPolicy
	err := k8s.Get(context.Background(),
		types.NamespacedName{Namespace: run, Name: ingressPolicyName}, &pol)
	if err == nil {
		t.Error("ingress policy disabled but policy was created")
	}
	if !apierrors.IsNotFound(err) {
		t.Errorf("unexpected error reading policy: %v", err)
	}
}

// TestIngressPolicyDisabledRetainsExistingPolicy verifies that disabling ingress
// policy does not delete an existing policy (and issues no NetworkPolicy requests).
func TestIngressPolicyDisabledRetainsExistingPolicy(t *testing.T) {
	ns := newNamespace(t)
	a := agentWithPrompt(t, ns, "retain")

	// First, create with policy enabled
	r := newIngressPolicyReconciler()
	settle(t, r, a)
	run := runNS(ns)
	pol := getIngressPolicy(t, run)
	rv := pol.ResourceVersion

	// Now disable and reconcile
	r.IngressPolicy.Enabled = false
	settle(t, r, a)

	// Policy should still exist with same resource version (no delete, no update)
	pol2 := getIngressPolicy(t, run)
	if pol2.ResourceVersion != rv {
		t.Errorf("policy was modified when disabled: RV %s -> %s", rv, pol2.ResourceVersion)
	}
}

// TestIngressPolicyCreatedBeforeWorkload verifies the policy exists before
// any workload deployment is created.
func TestIngressPolicyCreatedBeforeWorkload(t *testing.T) {
	ns := newNamespace(t)
	a := agentWithPrompt(t, ns, "before")
	r := newIngressPolicyReconciler()

	run := runNS(ns)
	r.Client = &ingressBeforeWorkloadClient{Client: r.Client, namespace: run}
	settle(t, r, a)

	var dl appsv1.DeploymentList
	if err := k8s.List(context.Background(), &dl, client.InNamespace(run),
		client.MatchingLabels{controller.LabelAgentUID: string(a.UID)}); err != nil {
		t.Fatalf("list deployments: %v", err)
	}
	if len(dl.Items) == 0 {
		t.Error("workload was not created")
	}
}

type ingressBeforeWorkloadClient struct {
	client.Client
	namespace string
}

func (c *ingressBeforeWorkloadClient) Create(ctx context.Context, obj client.Object, opts ...client.CreateOption) error {
	if _, ok := obj.(*appsv1.Deployment); ok && obj.GetNamespace() == c.namespace {
		var policy networkingv1.NetworkPolicy
		key := client.ObjectKey{Namespace: c.namespace, Name: ingressPolicyName}
		if err := c.Get(ctx, key, &policy); err != nil {
			return fmt.Errorf("workload create preceded ingress policy: %w", err)
		}
	}
	return c.Client.Create(ctx, obj, opts...)
}

func TestIngressPolicyAPIFailureReportsCondition(t *testing.T) {
	for _, op := range []string{"create", "get", "update"} {
		t.Run(op, func(t *testing.T) { testIngressPolicyAPIFailure(t, op) })
	}
}

func testIngressPolicyAPIFailure(t *testing.T, op string) {
	t.Helper()
	ns := newNamespace(t)
	a := agentWithPrompt(t, ns, "apierr")

	// Use a reconciler with a failing client wrapper for NetworkPolicy operations
	r := newIngressPolicyReconciler()

	runName := runNS(ns)
	if op == "update" {
		// An established policy becomes drifted before a different Agent's first pass.
		settle(t, r, mustCreateAgent(t, ns, "policy-owner", nil))
		policy := getIngressPolicy(t, runName)
		policy.Spec.Ingress = nil
		if err := k8s.Update(context.Background(), policy); err != nil {
			t.Fatalf("plant drift: %v", err)
		}
	}
	origClient, origReader := r.Client, r.Reader
	failure := &failingNetworkPolicyClient{Client: origClient, failOn: op, namespace: runName}
	r.Client, r.Reader = failure, failure

	// Reconcile - should report IngressPolicyUnverifiable
	got := settle(t, r, a)

	c := conditionByType(got, string(assaydv1alpha1.CondRunNamespaceUnavailable))
	if c == nil {
		t.Fatal("RunNamespaceUnavailable condition not found")
	}
	if c.Status != metav1.ConditionTrue {
		t.Errorf("RunNamespaceUnavailable.Status=%s, want True", c.Status)
	}
	if c.Reason != controller.ReasonIngressPolicyUnverifiable {
		t.Errorf("Reason=%s, want %s", c.Reason, controller.ReasonIngressPolicyUnverifiable)
	}

	// Verify no workload was created
	var dl appsv1.DeploymentList
	if err := k8s.List(context.Background(), &dl, client.InNamespace(runName)); err != nil {
		t.Fatalf("list deployments: %v", err)
	}
	for _, d := range dl.Items {
		if d.Labels[controller.LabelAgentUID] == string(a.UID) {
			t.Error("workload was created despite API failure")
		}
	}

	// Restore normal client and verify recovery
	r.Client, r.Reader = origClient, origReader
	got2 := settle(t, r, a)

	c2 := conditionByType(got2, string(assaydv1alpha1.CondRunNamespaceUnavailable))
	if c2 != nil && c2.Status == metav1.ConditionTrue {
		t.Errorf("condition not cleared after recovery: %+v", c2)
	}
	// Policy should now exist
	_ = getIngressPolicy(t, runName)
}

// failingNetworkPolicyClient wraps a client to fail specific NetworkPolicy operations.
type failingNetworkPolicyClient struct {
	client.Client
	failOn    string // "create", "get", or "update"
	namespace string
	attempts  int
}

func (c *failingNetworkPolicyClient) Create(ctx context.Context, obj client.Object, opts ...client.CreateOption) error {
	if c.failOn == "create" {
		if np, ok := obj.(*networkingv1.NetworkPolicy); ok && np.Namespace == c.namespace {
			return apierrors.NewForbidden(networkingv1.Resource("networkpolicies"), np.Name, nil)
		}
	}
	return c.Client.Create(ctx, obj, opts...)
}

func (c *failingNetworkPolicyClient) Get(ctx context.Context, key types.NamespacedName, obj client.Object, opts ...client.GetOption) error {
	if c.failOn == "get" {
		if _, ok := obj.(*networkingv1.NetworkPolicy); ok && key.Namespace == c.namespace {
			return apierrors.NewForbidden(networkingv1.Resource("networkpolicies"), key.Name, nil)
		}
	}
	return c.Client.Get(ctx, key, obj, opts...)
}

func (c *failingNetworkPolicyClient) Update(ctx context.Context, obj client.Object, opts ...client.UpdateOption) error {
	if c.failOn == "update" {
		if np, ok := obj.(*networkingv1.NetworkPolicy); ok && np.Namespace == c.namespace {
			c.attempts++
			return apierrors.NewForbidden(networkingv1.Resource("networkpolicies"), np.Name, nil)
		}
	}
	return c.Client.Update(ctx, obj, opts...)
}

// conditionByType finds a condition by type name.
func conditionByType(a assaydv1alpha1.Agent, name string) *metav1.Condition {
	for i := range a.Status.Conditions {
		if a.Status.Conditions[i].Type == name {
			return &a.Status.Conditions[i]
		}
	}
	return nil
}

// ----------------------------------------------------------------------------
// Lifecycle tests: policy convergence on early exit (env unresolved)
// ----------------------------------------------------------------------------

// TestIngressPolicyConvergedOnEnvSourceUnresolved verifies that when an Agent
// with an existing workload has its env source deleted (becoming unresolved),
// the ingress policy is still converged for the already-bound namespace.
// This is the finding: env resolution returns before ensureRunNamespace, leaving
// existing serving workload without policy on opt-in.
func TestIngressPolicyConvergedOnEnvSourceUnresolved(t *testing.T) {
	ns := newNamespace(t)

	// Create the env source first.
	mustCreateSource(t, ns, "ConfigMap", "prompt", map[string]string{"SYSTEM_PROMPT": "helpful"})

	// Create agent with the env source.
	a := mustCreateAgent(t, ns, "lifecycle", func(a *assaydv1alpha1.Agent) {
		a.Spec.Runtime.EnvFrom = []corev1.EnvFromSource{{
			ConfigMapRef: &corev1.ConfigMapEnvSource{
				LocalObjectReference: corev1.LocalObjectReference{Name: "prompt"},
			},
		}}
	})

	// First, establish the workload WITH ingress policy enabled.
	r := newIngressPolicyReconciler()
	settle(t, r, a)

	// Verify namespace is bound and policy exists.
	run := runNS(ns)
	_ = getIngressPolicy(t, run)

	// Verify workload exists.
	var dl appsv1.DeploymentList
	if err := k8s.List(context.Background(), &dl, client.InNamespace(run),
		client.MatchingLabels{controller.LabelAgentUID: string(a.UID)}); err != nil {
		t.Fatalf("list deployments: %v", err)
	}
	if len(dl.Items) == 0 {
		t.Fatal("workload was not created")
	}
	workloadName := dl.Items[0].Name

	// Now delete the env source to make it unresolved.
	var cm corev1.ConfigMap
	if err := k8s.Get(context.Background(), types.NamespacedName{Namespace: ns, Name: "prompt"}, &cm); err != nil {
		t.Fatalf("get configmap: %v", err)
	}
	if err := k8s.Delete(context.Background(), &cm); err != nil {
		t.Fatalf("delete configmap: %v", err)
	}

	// Drift the policy to verify it gets repaired even on early exit.
	pol := getIngressPolicy(t, run)
	origSpec := pol.Spec.DeepCopy()
	pol.Spec.Ingress[0].From = append(pol.Spec.Ingress[0].From, networkingv1.NetworkPolicyPeer{
		PodSelector: &metav1.LabelSelector{MatchLabels: map[string]string{"evil": "pod"}},
	})
	if err := k8s.Update(context.Background(), pol); err != nil {
		t.Fatalf("drift policy: %v", err)
	}

	// Reconcile - should report EnvSourceUnresolved but STILL converge the policy.
	got := settle(t, r, a)

	// Verify EnvSourceUnresolved is reported.
	c := conditionByType(got, string(assaydv1alpha1.CondEnvSourceUnresolved))
	if c == nil || c.Status != metav1.ConditionTrue {
		t.Errorf("expected EnvSourceUnresolved=True, got %+v", c)
	}

	// Verify the policy was repaired despite the early exit.
	pol2 := getIngressPolicy(t, run)
	if !equality.Semantic.DeepEqual(pol2.Spec, *origSpec) {
		t.Errorf("policy was not repaired on early exit:\ngot:  %#v\nwant: %#v", pol2.Spec, *origSpec)
	}

	// Verify workload is preserved (not deleted).
	var d appsv1.Deployment
	if err := k8s.Get(context.Background(), types.NamespacedName{Namespace: run, Name: workloadName}, &d); err != nil {
		t.Errorf("workload was deleted despite unresolved source: %v", err)
	}
}

// TestIngressPolicyCreatedOnOptInWhileUnresolved verifies that enabling ingress
// policy while an env source is unresolved still creates the policy for an
// already-bound namespace, without provisioning a new namespace.
func TestIngressPolicyCreatedOnOptInWhileUnresolved(t *testing.T) {
	ns := newNamespace(t)

	// Create env source and establish the workload WITHOUT ingress policy.
	mustCreateSource(t, ns, "ConfigMap", "prompt", map[string]string{"SYSTEM_PROMPT": "helpful"})
	a := mustCreateAgent(t, ns, "optin", func(a *assaydv1alpha1.Agent) {
		a.Spec.Runtime.EnvFrom = []corev1.EnvFromSource{{
			ConfigMapRef: &corev1.ConfigMapEnvSource{
				LocalObjectReference: corev1.LocalObjectReference{Name: "prompt"},
			},
		}}
	})

	// Reconcile without ingress policy.
	rNoPolicy := newGatewayReconciler(suiteGatewayNamespace, suiteGatewayName)
	settle(t, rNoPolicy, a)

	run := runNS(ns)

	// Verify no policy exists yet.
	var pol networkingv1.NetworkPolicy
	err := k8s.Get(context.Background(), types.NamespacedName{Namespace: run, Name: ingressPolicyName}, &pol)
	if err == nil {
		t.Fatal("policy should not exist before opt-in")
	}
	if !apierrors.IsNotFound(err) {
		t.Fatalf("unexpected error: %v", err)
	}

	// Now delete the env source.
	var cm corev1.ConfigMap
	if err := k8s.Get(context.Background(), types.NamespacedName{Namespace: ns, Name: "prompt"}, &cm); err != nil {
		t.Fatalf("get configmap: %v", err)
	}
	if err := k8s.Delete(context.Background(), &cm); err != nil {
		t.Fatalf("delete configmap: %v", err)
	}

	// Now enable ingress policy and reconcile while source is unresolved.
	rWithPolicy := newIngressPolicyReconciler()
	got := settle(t, rWithPolicy, a)

	// Should report EnvSourceUnresolved.
	c := conditionByType(got, string(assaydv1alpha1.CondEnvSourceUnresolved))
	if c == nil || c.Status != metav1.ConditionTrue {
		t.Errorf("expected EnvSourceUnresolved=True, got %+v", c)
	}

	// Policy should now exist despite env being unresolved.
	_ = getIngressPolicy(t, run)
}

// TestUnresolvedNewAgentNoNamespaceProvisioned verifies that a NEW Agent with
// an unresolved env source does NOT provision a namespace. The early exit
// should not create a namespace just to converge policy.
func TestUnresolvedNewAgentNoNamespaceProvisioned(t *testing.T) {
	ns := newNamespace(t)

	// Create agent referencing a non-existent ConfigMap.
	a := mustCreateAgent(t, ns, "nons", func(a *assaydv1alpha1.Agent) {
		a.Spec.Runtime.EnvFrom = []corev1.EnvFromSource{{
			ConfigMapRef: &corev1.ConfigMapEnvSource{
				LocalObjectReference: corev1.LocalObjectReference{Name: "does-not-exist"},
			},
		}}
	})

	r := newIngressPolicyReconciler()
	got := settle(t, r, a)

	// Should report EnvSourceUnresolved.
	c := conditionByType(got, string(assaydv1alpha1.CondEnvSourceUnresolved))
	if c == nil || c.Status != metav1.ConditionTrue {
		t.Fatalf("expected EnvSourceUnresolved=True, got %+v", c)
	}

	// Run namespace should NOT exist.
	run := runNS(ns)
	var runNsObj corev1.Namespace
	err := k8s.Get(context.Background(), types.NamespacedName{Name: run}, &runNsObj)
	if err == nil {
		t.Error("run namespace was provisioned for new agent with unresolved source")
	}
	if !apierrors.IsNotFound(err) {
		t.Fatalf("unexpected error: %v", err)
	}

	// Binding record should NOT exist either.
	var binding corev1.ConfigMap
	err = k8s.Get(context.Background(), types.NamespacedName{
		Namespace: operatorNamespace,
		Name:      controller.BindingName(run),
	}, &binding)
	if err == nil {
		t.Error("binding record was created for new agent with unresolved source")
	}
	if !apierrors.IsNotFound(err) {
		t.Fatalf("unexpected error: %v", err)
	}
}

func TestIngressPolicyConvergesBeforeAnUnrelatedMirrorFailure(t *testing.T) {
	ctx := context.Background()
	ns := newNamespace(t)
	a := mustCreateAgent(t, ns, "mirror-denied", nil)
	r := newIngressPolicyReconciler()
	r.IngressPolicy.Enabled = false
	settle(t, r, a)
	run := runNS(ns)
	var workloads appsv1.DeploymentList
	if err := k8s.List(ctx, &workloads, client.InNamespace(run)); err != nil || len(workloads.Items) != 1 {
		t.Fatalf("establish one running revision: got %d Deployments, err %v", len(workloads.Items), err)
	}
	uid := workloads.Items[0].UID
	quota := &corev1.ResourceQuota{ObjectMeta: metav1.ObjectMeta{Name: "quota", Namespace: ns},
		Spec: corev1.ResourceQuotaSpec{Hard: corev1.ResourceList{corev1.ResourcePods: resource.MustParse("5")}}}
	if err := k8s.Create(ctx, quota); err != nil {
		t.Fatal(err)
	}
	mustEdit(t, a, func(a *assaydv1alpha1.Agent) {
		a.Spec.Runtime.Env = []corev1.EnvVar{{Name: "NEXT_REVISION", Value: "true"}}
	})
	r.IngressPolicy.Enabled = true
	r.Client = &denyIngressTestQuotaMirror{Client: r.Client, namespace: run}
	_, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: client.ObjectKeyFromObject(a)})
	if !apierrors.IsForbidden(err) {
		t.Fatalf("expected mirror write failure, got %v", err)
	}
	_ = getIngressPolicy(t, run)
	if err := k8s.List(ctx, &workloads, client.InNamespace(run)); err != nil || len(workloads.Items) != 1 || workloads.Items[0].UID != uid {
		t.Fatalf("mirror failure must pause rollout and retain the old Deployment: got %d Deployments, err %v", len(workloads.Items), err)
	}
}

type denyIngressTestQuotaMirror struct {
	client.Client
	namespace string
}

func (c *denyIngressTestQuotaMirror) Create(ctx context.Context, obj client.Object, opts ...client.CreateOption) error {
	if quota, ok := obj.(*corev1.ResourceQuota); ok && quota.Namespace == c.namespace {
		return apierrors.NewForbidden(corev1.Resource("resourcequotas"), quota.Name, nil)
	}
	return c.Client.Create(ctx, obj, opts...)
}

func TestIngressPolicyRetriesIndependentlyOfAnUnresolvedSource(t *testing.T) {
	t.Run("missing-reference", func(t *testing.T) {
		testIngressRetryWithMaterialFailure(t, false, controller.CardDriftInterval)
	})
	t.Run("digest-error-without-missing-reference", func(t *testing.T) {
		testIngressRetryWithMaterialFailure(t, true, 0)
	})
}

func testIngressRetryWithMaterialFailure(t *testing.T, digestError bool, materialRetry time.Duration) {
	t.Helper()
	ctx := context.Background()
	ns := newNamespace(t)
	a := agentWithPrompt(t, ns, "retry-unresolved")
	r := newIngressPolicyReconciler()
	r.IngressPolicy.Enabled = false
	settle(t, r, a)
	if digestError {
		// Admission allows an empty valueFrom. The digest refuses an
		// unrecognized arm without reporting a missing source reference.
		mustEdit(t, a, func(a *assaydv1alpha1.Agent) {
			a.Spec.Runtime.Env = append(a.Spec.Runtime.Env, corev1.EnvVar{
				Name: "UNKNOWN_SOURCE", ValueFrom: &corev1.EnvVarSource{},
			})
		})
	} else if err := k8s.Delete(ctx, &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: "prompt"}}); err != nil {
		t.Fatal(err)
	}
	result, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: client.ObjectKeyFromObject(a)})
	if err != nil || result.RequeueAfter != materialRetry {
		t.Fatalf("want material-only retry %v, got %v, %v", materialRetry, result, err)
	}
	r.IngressPolicy.Enabled = true
	original := r.Client
	r.Client = &failingNetworkPolicyClient{Client: original, failOn: "create", namespace: runNS(ns)}
	result, err = r.Reconcile(ctx, ctrl.Request{NamespacedName: client.ObjectKeyFromObject(a)})
	if err != nil || result.RequeueAfter != 5*time.Second {
		t.Errorf("want a five-second policy retry despite unresolved inputs, got %v, %v", result, err)
	}
	live := liveAgent(t, a)
	if c := condition(live, assaydv1alpha1.CondRunNamespaceUnavailable); c == nil || c.Reason != controller.ReasonIngressPolicyUnverifiable {
		t.Errorf("expected policy failure condition, got %+v", c)
	}
	if c := condition(live, assaydv1alpha1.CondEnvSourceUnresolved); c == nil || c.Status != metav1.ConditionTrue {
		t.Errorf("expected material diagnosis to survive, got %+v", c)
	}
	// Drive the requested retry; no Agent edit and the input is still missing.
	r.Client = original
	reconcileOnce(t, r, a)
	_ = getIngressPolicy(t, runNS(ns))
	if c := condition(liveAgent(t, a), assaydv1alpha1.CondRunNamespaceUnavailable); c != nil && c.Status == metav1.ConditionTrue {
		t.Errorf("policy failure was not cleared after recovery: %+v", c)
	}
}

// The reader changes only the returned Namespace view. The API server never
// replaces a real namespace, so the test can distinguish a rejected create
// from a write followed by rejection before the Deployment.
func TestPolicyConvergenceRejectsNamespaceReplacement(t *testing.T) {
	for _, phase := range []string{"after-policy-lookup", "after-policy-create", "after-quota-mirror"} {
		t.Run(phase, func(t *testing.T) {
			ctx := context.Background()
			ns := newNamespace(t)
			a := mustCreateAgent(t, ns, "namespace-changed", nil)
			run := provisionRunNamespace(t, ns)
			quota := &corev1.ResourceQuota{ObjectMeta: metav1.ObjectMeta{Name: "quota", Namespace: ns},
				Spec: corev1.ResourceQuotaSpec{Hard: corev1.ResourceList{corev1.ResourcePods: resource.MustParse("5")}}}
			if err := k8s.Create(ctx, quota); err != nil {
				t.Fatal(err)
			}
			r := newIngressPolicyReconciler()
			reconcileOnce(t, r, a) // install the finalizer only

			interceptor := &replacedNamespaceClient{Client: k8s, namespace: run, phase: phase}
			r.Client, r.Reader = interceptor, interceptor
			reconcileOnce(t, r, a)
			if !interceptor.changed {
				t.Fatal("test did not reach the namespace replacement boundary")
			}
			var live assaydv1alpha1.Agent
			if err := k8s.Get(ctx, client.ObjectKeyFromObject(a), &live); err != nil {
				t.Fatal(err)
			}
			c := condition(&live, assaydv1alpha1.CondRunNamespaceUnavailable)
			if c == nil || c.Status != metav1.ConditionTrue || c.Reason != controller.ReasonNotCreatedByOperator {
				t.Errorf("expected namespace replacement report, got %+v", c)
			}
			var policy networkingv1.NetworkPolicy
			err := k8s.Get(ctx, client.ObjectKey{Namespace: run, Name: ingressPolicyName}, &policy)
			if phase == "after-policy-lookup" && !apierrors.IsNotFound(err) {
				t.Errorf("policy create proceeded after replacement: %v", err)
			}
			if phase != "after-policy-lookup" && err != nil {
				t.Errorf("expected a policy written before the replacement: %v", err)
			}
			var mirrored corev1.ResourceQuota
			err = k8s.Get(ctx, client.ObjectKey{Namespace: run, Name: controller.MirrorName(quota.Name)}, &mirrored)
			if phase == "after-policy-create" && !apierrors.IsNotFound(err) {
				t.Errorf("quota mirroring proceeded after replacement: %v", err)
			}
			if phase == "after-quota-mirror" && err != nil {
				t.Errorf("expected a quota mirrored before the replacement: %v", err)
			}
			var workloads appsv1.DeploymentList
			if err := k8s.List(ctx, &workloads, client.InNamespace(run)); err != nil {
				t.Fatal(err)
			}
			if len(workloads.Items) != 0 {
				t.Error("workload converged after namespace replacement")
			}
		})
	}
}

type replacedNamespaceClient struct {
	client.Client
	namespace, phase string
	changed          bool
}

func (c *replacedNamespaceClient) Get(ctx context.Context, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
	err := c.Client.Get(ctx, key, obj, opts...)
	switch o := obj.(type) {
	case *networkingv1.NetworkPolicy:
		if key.Namespace == c.namespace && c.phase == "after-policy-lookup" && apierrors.IsNotFound(err) {
			c.changed = true
		}
	case *corev1.Namespace:
		if err == nil && key.Name == c.namespace && c.changed {
			o.UID = "replaced-namespace-uid"
		}
	}
	return err
}

func (c *replacedNamespaceClient) Create(ctx context.Context, obj client.Object, opts ...client.CreateOption) error {
	err := c.Client.Create(ctx, obj, opts...)
	if err == nil && obj.GetNamespace() == c.namespace {
		switch obj.(type) {
		case *networkingv1.NetworkPolicy:
			c.changed = c.phase == "after-policy-create"
		case *corev1.ResourceQuota:
			c.changed = c.changed || c.phase == "after-quota-mirror"
		}
	}
	return err
}
