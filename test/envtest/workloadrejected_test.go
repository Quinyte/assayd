// SPDX-FileCopyrightText: 2026 Quinyte
// SPDX-License-Identifier: Apache-2.0

package envtest

import (
	"context"
	"fmt"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"

	assaydv1alpha1 "github.com/Quinyte/assayd/api/v1alpha1"
	"github.com/Quinyte/assayd/internal/controller"
	"github.com/Quinyte/assayd/internal/revision"
)

// Design 03 A90, #155: the message names the error's class, not its varying
// text, so a failure that persists writes status on no pass after the first.
// The control case — a stable text — passes; the varying text fails under a
// mutation that restores `%v` in the message.

// varyingDeploymentCreate refuses the Deployment create with a Forbidden whose
// text varies on every call when vary is true, as an admission webhook might.
type varyingDeploymentCreate struct {
	client.Client
	at    types.NamespacedName
	vary  bool
	calls atomic.Int64
}

func (c *varyingDeploymentCreate) Create(ctx context.Context, obj client.Object, opts ...client.CreateOption) error {
	if dep, ok := obj.(*appsv1.Deployment); ok && dep.Name == c.at.Name && dep.Namespace == c.at.Namespace {
		n := c.calls.Add(1)
		msg := "every Deployment must carry a cost-centre label"
		if c.vary {
			msg = fmt.Sprintf("request %d: every Deployment must carry a cost-centre label", n)
		}
		return apierrors.NewForbidden(schema.GroupResource{Group: "apps", Resource: "deployments"}, dep.Name,
			fmt.Errorf("%s", msg))
	}
	return c.Client.Create(ctx, obj, opts...)
}

// TestAVaryingWorkloadRefusalDoesNotLoopThroughTheManager pins #155 for the
// workload path: the message names the error's class, not its text, so a
// varying text does not drive a status-write loop.
func TestAVaryingWorkloadRefusalDoesNotLoopThroughTheManager(t *testing.T) {
	for _, c := range varyingCases {
		t.Run(c.name, func(t *testing.T) {
			ns := newNamespace(t)
			a := noneAgent(t, ns, "varywl"+c.suffix)
			rev := revision.MustHash(a.Spec)
			key := types.NamespacedName{Namespace: runNS(ns), Name: controller.WorkloadName("varywl"+c.suffix, rev)}

			mgr := newTestManager(t)
			refusing := &varyingDeploymentCreate{Client: mgr.GetClient(), at: key, vary: c.vary}
			writes := &agentStatusWrites{Client: refusing, from: func(live *assaydv1alpha1.Agent) bool {
				ready := condition(live, assaydv1alpha1.CondReady)
				return ready != nil && ready.Reason == "WorkloadRejected"
			}}
			r, err := controller.NewAgentReconciler(writes, mgr.GetAPIReader(), mgr.GetScheme(), operatorNamespace,
				func() bool { return false }, labelAuthorityPresent, controller.InjectedEnvConfig{}, controller.GatewayConfig{})
			if err != nil {
				t.Fatal(err)
			}
			if err := r.SetupWithManager(mgr); err != nil {
				t.Fatal(err)
			}
			stop := startStoppable(t, mgr)
			w0 := writes.baseline(t, "WorkloadRejected naming the refusal")
			time.Sleep(5 * time.Second)
			w := writes.n.Load() - w0
			stop()
			t.Logf("Agent workload refusal through the manager, %s: %d Agent status writes since the first "+
				"write naming the refusal, %d Deployment create attempts", c.name, w, refusing.calls.Load())
			if w != 0 {
				t.Errorf("%d status writes since the first write naming the refusal, with a %s; a failure "+
					"that persists writes on none (design 03 A90, #155)", w, c.name)
			}
			ready := condition(liveAgent(t, a), assaydv1alpha1.CondReady)
			// The message names the class, not the text.
			if !strings.Contains(ready.Message, "(Forbidden)") {
				t.Errorf("the message does not name the error class: %s", ready.Message)
			}
			if strings.Contains(ready.Message, "cost-centre") {
				t.Errorf("the message carries the raw error text, which can vary: %s", ready.Message)
			}
		})
	}
}

// refuseDeploymentUpdate refuses the Update of one Deployment, as an admission
// policy over `deployments` would.
type refuseDeploymentUpdate struct {
	client.Client
	at      types.NamespacedName
	refused bool
	err     error
}

func (c *refuseDeploymentUpdate) Update(ctx context.Context, obj client.Object, opts ...client.UpdateOption) error {
	if dep, ok := obj.(*appsv1.Deployment); ok && dep.Name == c.at.Name && dep.Namespace == c.at.Namespace {
		c.refused = true
		if c.err != nil {
			return c.err
		}
		return apierrors.NewForbidden(schema.GroupResource{Group: "apps", Resource: "deployments"}, dep.Name,
			fmt.Errorf("every Deployment must carry a cost-centre label"))
	}
	return c.Client.Update(ctx, obj, opts...)
}

// TestAForbiddenWorkloadUpdateIsReportedAsWorkloadRejected pins the update
// arm: a drift-repair update refused with Forbidden writes WorkloadRejected.
func TestAForbiddenWorkloadUpdateIsReportedAsWorkloadRejected(t *testing.T) {
	ns := newNamespace(t)
	a := noneAgent(t, ns, "wluprefused")
	r := newGatewayReconciler("assayd-gateway", "assayd")
	rev := revision.MustHash(a.Spec)
	depName := controller.WorkloadName("wluprefused", rev)
	key := types.NamespacedName{Namespace: runNS(ns), Name: depName}

	// Let the first reconcile create the Deployment.
	settle(t, r, a)

	// Drift the Deployment so the next reconcile tries to update it.
	var dep appsv1.Deployment
	if err := k8s.Get(context.Background(), key, &dep); err != nil {
		t.Fatalf("get: %v", err)
	}
	dep.Spec.Template.Spec.Containers[0].Image = "drifted:latest"
	if err := k8s.Update(context.Background(), &dep); err != nil {
		t.Fatalf("drift: %v", err)
	}

	// Now refuse the update.
	refusing := &refuseDeploymentUpdate{Client: k8s, at: key}
	r.Client = refusing
	var res ctrl.Result
	for i := 0; i < 4 && !refusing.refused; i++ {
		var err error
		if res, err = r.Reconcile(context.Background(),
			ctrl.Request{NamespacedName: client.ObjectKeyFromObject(a)}); err != nil {
			t.Fatalf("pass %d returned an error, so the refusal went to the queue's backoff "+
				"and not to the Agent's status: %v", i, err)
		}
	}
	if !refusing.refused {
		t.Fatal("setup: the Deployment update was never refused, so the exit was not exercised")
	}
	if res.RequeueAfter != controller.RefusedServiceRecheck {
		t.Errorf("the refused update requeues after %v, want %v: nothing this operator watches "+
			"changes when the policy that refused it does", res.RequeueAfter, controller.RefusedServiceRecheck)
	}

	got := liveAgentPtr(t, a)
	ready := condition(got, assaydv1alpha1.CondReady)
	if ready == nil || ready.Status != metav1.ConditionFalse || ready.Reason != "WorkloadRejected" {
		t.Fatalf("a Forbidden Deployment update left Ready at %+v, want False/WorkloadRejected: %+v",
			ready, got.Status.Conditions)
	}
	degraded := condition(got, assaydv1alpha1.CondDegraded)
	if degraded == nil || degraded.Status != metav1.ConditionTrue || degraded.Reason != "WorkloadRejected" {
		t.Errorf("Degraded is %+v, want True/WorkloadRejected", degraded)
	}
	// The message says "converge", not "create".
	if !strings.Contains(ready.Message, "converge") {
		t.Errorf("the message does not say the operation was a converge: %s", ready.Message)
	}
}

// TestATransientWorkloadUpdateErrorIsNotReportedAsWorkloadRejected pins the
// transient boundary: a Conflict update error returns to the queue's backoff
// and does NOT write WorkloadRejected.
func TestATransientWorkloadUpdateErrorIsNotReportedAsWorkloadRejected(t *testing.T) {
	ns := newNamespace(t)
	a := noneAgent(t, ns, "wlupconflict")
	r := newGatewayReconciler("assayd-gateway", "assayd")
	rev := revision.MustHash(a.Spec)
	depName := controller.WorkloadName("wlupconflict", rev)
	key := types.NamespacedName{Namespace: runNS(ns), Name: depName}

	// Let the first reconcile create the Deployment.
	settle(t, r, a)

	// Drift the Deployment so the next reconcile tries to update it.
	var dep appsv1.Deployment
	if err := k8s.Get(context.Background(), key, &dep); err != nil {
		t.Fatalf("get: %v", err)
	}
	dep.Spec.Template.Spec.Containers[0].Image = "drifted:latest"
	if err := k8s.Update(context.Background(), &dep); err != nil {
		t.Fatalf("drift: %v", err)
	}

	// Now return a Conflict on the update.
	conflictErr := apierrors.NewConflict(schema.GroupResource{Group: "apps", Resource: "deployments"}, depName,
		fmt.Errorf("the object has been modified; please apply your changes to the latest version"))
	refusing := &refuseDeploymentUpdate{Client: k8s, at: key, err: conflictErr}
	r.Client = refusing
	var last error
	for i := 0; i < 4 && !refusing.refused; i++ {
		_, last = r.Reconcile(context.Background(),
			ctrl.Request{NamespacedName: client.ObjectKeyFromObject(a)})
	}
	if !refusing.refused {
		t.Fatal("setup: the Deployment update was never refused, so the exit was not exercised")
	}
	if !apierrors.IsConflict(last) {
		t.Errorf("the Conflict update returned %v, want the error for the queue to retry", last)
	}

	got := liveAgentPtr(t, a)
	for _, typ := range []assaydv1alpha1.ConditionType{assaydv1alpha1.CondReady, assaydv1alpha1.CondDegraded} {
		if c := condition(got, typ); c != nil && c.Reason == "WorkloadRejected" {
			t.Errorf("a Conflict Deployment update is reported as WorkloadRejected: %+v", c)
		}
	}
}

// TestATerminatingNamespaceWorkloadRefusalIsNotWorkloadRejected pins the
// terminating-namespace check: a Deployment create refused with Forbidden
// and NamespaceTerminatingCause keeps the existing namespace wait, not
// WorkloadRejected.
func TestATerminatingNamespaceWorkloadRefusalIsNotWorkloadRejected(t *testing.T) {
	ns := newNamespace(t)
	a := noneAgent(t, ns, "wlterminatingns")
	rev := revision.MustHash(a.Spec)
	key := types.NamespacedName{Namespace: runNS(ns), Name: controller.WorkloadName("wlterminatingns", rev)}

	refusing := &terminatingNamespaceRefuser{Client: k8s, at: key}
	r := newGatewayReconciler("assayd-gateway", "assayd")
	r.Client = refusing
	var res ctrl.Result
	for i := 0; i < 4 && !refusing.refused; i++ {
		var err error
		res, err = r.Reconcile(context.Background(),
			ctrl.Request{NamespacedName: client.ObjectKeyFromObject(a)})
		if err != nil {
			t.Fatalf("pass %d returned an error: %v", i, err)
		}
	}
	if !refusing.refused {
		t.Fatal("setup: the Deployment create was never refused, so the exit was not exercised")
	}

	got := liveAgentPtr(t, a)
	ready := condition(got, assaydv1alpha1.CondReady)
	if ready == nil {
		t.Fatalf("no Ready condition: %+v", got.Status.Conditions)
	}
	// It must NOT be WorkloadRejected; it should be RunNamespaceUnavailable.
	if ready.Reason == "WorkloadRejected" {
		t.Errorf("a terminating namespace is reported as WorkloadRejected: %+v", ready)
	}
	if ready.Reason != "RunNamespaceUnavailable" {
		t.Errorf("Ready.Reason is %q, want RunNamespaceUnavailable", ready.Reason)
	}
	runNS := condition(got, assaydv1alpha1.CondRunNamespaceUnavailable)
	if runNS == nil || runNS.Reason != "Terminating" {
		t.Errorf("RunNamespaceUnavailable is %+v, want True/Terminating", runNS)
	}
	if got.Status.Phase != assaydv1alpha1.PhasePending {
		t.Errorf("phase is %q, want %q", got.Status.Phase, assaydv1alpha1.PhasePending)
	}
	// The requeue should be short (5s), not RefusedServiceRecheck (1m).
	if res.RequeueAfter != 5*time.Second {
		t.Errorf("requeue is %v, want 5s for a terminating namespace", res.RequeueAfter)
	}
}

// terminatingNamespaceRefuser refuses the Deployment create with a Forbidden
// that carries NamespaceTerminatingCause, as the NamespaceLifecycle admission
// plugin does for a create into a terminating namespace.
type terminatingNamespaceRefuser struct {
	client.Client
	at      types.NamespacedName
	refused bool
}

func (c *terminatingNamespaceRefuser) Create(ctx context.Context, obj client.Object, opts ...client.CreateOption) error {
	if dep, ok := obj.(*appsv1.Deployment); ok && dep.Name == c.at.Name && dep.Namespace == c.at.Namespace {
		c.refused = true
		// This is the shape apierrors.HasStatusCause checks for.
		return &apierrors.StatusError{
			ErrStatus: metav1.Status{
				Status:  metav1.StatusFailure,
				Code:    403,
				Reason:  metav1.StatusReasonForbidden,
				Message: fmt.Sprintf("unable to create new content in namespace %s because it is being terminated", c.at.Namespace),
				Details: &metav1.StatusDetails{
					Name:  c.at.Namespace,
					Kind:  "Namespace",
					Group: "",
					Causes: []metav1.StatusCause{{
						Type:    corev1.NamespaceTerminatingCause,
						Message: "namespace is terminating",
					}},
				},
			},
		}
	}
	return c.Client.Create(ctx, obj, opts...)
}
