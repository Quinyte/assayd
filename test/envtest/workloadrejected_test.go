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

// TestAGenuineTerminatingNamespaceReportsNamespaceUnavailable tests that
// a genuinely terminating namespace is handled by the runNamespaceHandler
// (check 12), not the WorkloadRejected path. The NamespaceLifecycle admission
// never reaches the Deployment create because ensureRunNamespace catches it.
// This test verifies the runNamespaceHandler path, not phaseWorkload.
func TestAGenuineTerminatingNamespaceReportsNamespaceUnavailable(t *testing.T) {
	ns := newNamespace(t)
	a := noneAgent(t, ns, "wlgenuineterm")
	r := newGatewayReconciler("assayd-gateway", "assayd")

	// Let the first reconcile create the run namespace.
	for i := 0; i < 3; i++ {
		if _, err := r.Reconcile(context.Background(),
			ctrl.Request{NamespacedName: client.ObjectKeyFromObject(a)}); err != nil {
			t.Fatalf("setup pass %d: %v", i, err)
		}
	}

	// Now delete the run namespace to make it terminating.
	var runNamespace corev1.Namespace
	runNSName := runNS(ns)
	if err := k8s.Get(context.Background(), types.NamespacedName{Name: runNSName}, &runNamespace); err != nil {
		t.Fatalf("get run namespace: %v", err)
	}
	if err := k8s.Delete(context.Background(), &runNamespace); err != nil {
		t.Fatalf("delete run namespace: %v", err)
	}

	// Wait for the namespace to be terminating.
	eventually(t, "namespace terminating", func() bool {
		var ns corev1.Namespace
		if err := k8s.Get(context.Background(), types.NamespacedName{Name: runNSName}, &ns); err != nil {
			return apierrors.IsNotFound(err) // gone is also acceptable
		}
		return !ns.DeletionTimestamp.IsZero() || ns.Status.Phase == corev1.NamespaceTerminating
	})

	// Reconcile again - ensureRunNamespace should catch the termination.
	var res ctrl.Result
	for i := 0; i < 4; i++ {
		var err error
		res, err = r.Reconcile(context.Background(),
			ctrl.Request{NamespacedName: client.ObjectKeyFromObject(a)})
		if err != nil {
			t.Fatalf("pass %d returned an error: %v", i, err)
		}
	}

	got := liveAgentPtr(t, a)
	ready := condition(got, assaydv1alpha1.CondReady)
	if ready == nil {
		t.Fatalf("no Ready condition: %+v", got.Status.Conditions)
	}
	// The runNamespaceHandler catches this, so it's RunNamespaceUnavailable.
	if ready.Reason != "RunNamespaceUnavailable" {
		t.Errorf("Ready.Reason is %q, want RunNamespaceUnavailable (from runNamespaceHandler, not phaseWorkload)", ready.Reason)
	}
	runNSCond := condition(got, assaydv1alpha1.CondRunNamespaceUnavailable)
	if runNSCond == nil || runNSCond.Reason != "Terminating" {
		t.Errorf("RunNamespaceUnavailable is %+v, want True/Terminating", runNSCond)
	}
	// Phase should be Pending while waiting for namespace deletion.
	if got.Status.Phase != assaydv1alpha1.PhasePending {
		t.Errorf("phase is %q, want %q", got.Status.Phase, assaydv1alpha1.PhasePending)
	}
	// Should requeue to watch for namespace deletion.
	if res.RequeueAfter == 0 {
		t.Errorf("requeue is 0, want nonzero for a terminating namespace")
	}
}

// TestAnUnconfirmedTerminatingCauseIsReportedAsWorkloadRejected pins the
// unconfirmed case: a webhook returns NamespaceTerminatingCause but the
// namespace is NOT terminating. It must be reported as WorkloadRejected,
// and with a varying text must NOT loop.
func TestAnUnconfirmedTerminatingCauseIsReportedAsWorkloadRejected(t *testing.T) {
	for _, c := range varyingCases {
		t.Run(c.name, func(t *testing.T) {
			ns := newNamespace(t)
			a := noneAgent(t, ns, "wlunconfterm"+c.suffix)
			rev := revision.MustHash(a.Spec)
			key := types.NamespacedName{Namespace: runNS(ns), Name: controller.WorkloadName("wlunconfterm"+c.suffix, rev)}

			mgr := newTestManager(t)
			refusing := &varyingTerminatingCauseRefuser{Client: mgr.GetClient(), at: key, vary: c.vary}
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
			t.Logf("Unconfirmed terminating cause, %s: %d Agent status writes since the first "+
				"write, %d Deployment create attempts", c.name, w, refusing.calls.Load())
			if w != 0 {
				t.Errorf("%d status writes since the first write, with a %s; must not loop "+
					"(design 03 A90, #155)", w, c.name)
			}
			got := liveAgent(t, a)
			ready := condition(got, assaydv1alpha1.CondReady)
			// Must be WorkloadRejected, NOT RunNamespaceUnavailable.
			if ready.Reason != "WorkloadRejected" {
				t.Errorf("Ready.Reason is %q, want WorkloadRejected (not RunNamespaceUnavailable)", ready.Reason)
			}
			// The message must name the class, not the raw text.
			if !strings.Contains(ready.Message, "(Forbidden)") {
				t.Errorf("the message does not name the error class: %s", ready.Message)
			}
			if strings.Contains(ready.Message, "request") {
				t.Errorf("the message carries raw error text: %s", ready.Message)
			}
		})
	}
}

// varyingTerminatingCauseRefuser refuses the Deployment create with a Forbidden
// carrying NamespaceTerminatingCause but with VARYING text, on a namespace that
// is NOT actually terminating.
type varyingTerminatingCauseRefuser struct {
	client.Client
	at    types.NamespacedName
	vary  bool
	calls atomic.Int64
}

func (c *varyingTerminatingCauseRefuser) Create(ctx context.Context, obj client.Object, opts ...client.CreateOption) error {
	if dep, ok := obj.(*appsv1.Deployment); ok && dep.Name == c.at.Name && dep.Namespace == c.at.Namespace {
		n := c.calls.Add(1)
		msg := "namespace is being terminated"
		if c.vary {
			msg = fmt.Sprintf("request %d: namespace is being terminated", n)
		}
		return &apierrors.StatusError{
			ErrStatus: metav1.Status{
				Status:  metav1.StatusFailure,
				Code:    403,
				Reason:  metav1.StatusReasonForbidden,
				Message: fmt.Sprintf("unable to create new content in namespace %s: %s", c.at.Namespace, msg),
				Details: &metav1.StatusDetails{
					Name:  c.at.Namespace,
					Kind:  "Namespace",
					Group: "",
					Causes: []metav1.StatusCause{{
						Type:    corev1.NamespaceTerminatingCause,
						Message: msg,
					}},
				},
			},
		}
	}
	return c.Client.Create(ctx, obj, opts...)
}

// terminatingNamespaceRefuserWithConfirmation refuses the Deployment create
// with NamespaceTerminatingCause AND makes the namespace appear terminating
// when read (simulating the race where ensureRunNamespace passed but the
// namespace was deleted before the Deployment create).
type terminatingNamespaceRefuserWithConfirmation struct {
	client.Client
	depKey  types.NamespacedName
	runNS   string
	refused bool
}

func (c *terminatingNamespaceRefuserWithConfirmation) Create(ctx context.Context, obj client.Object, opts ...client.CreateOption) error {
	if dep, ok := obj.(*appsv1.Deployment); ok && dep.Name == c.depKey.Name && dep.Namespace == c.depKey.Namespace {
		c.refused = true
		return &apierrors.StatusError{
			ErrStatus: metav1.Status{
				Status:  metav1.StatusFailure,
				Code:    403,
				Reason:  metav1.StatusReasonForbidden,
				Message: fmt.Sprintf("unable to create new content in namespace %s because it is being terminated", c.depKey.Namespace),
				Details: &metav1.StatusDetails{
					Name:  c.depKey.Namespace,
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

func (c *terminatingNamespaceRefuserWithConfirmation) Get(ctx context.Context, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
	// When the reconciler does the uncached read of the namespace to confirm
	// termination, return the namespace with DeletionTimestamp set.
	if ns, ok := obj.(*corev1.Namespace); ok && key.Name == c.runNS && c.refused {
		if err := c.Client.Get(ctx, key, obj, opts...); err != nil {
			return err
		}
		// Mark it as terminating.
		now := metav1.Now()
		ns.DeletionTimestamp = &now
		return nil
	}
	return c.Client.Get(ctx, key, obj, opts...)
}

// TestWorkloadRejectedCarriesGatewayReport pins the gateway-report carry:
// the WorkloadRejected path preserves standing PolicyApplyIncomplete and
// PolicyCompileFailed conditions from the agent's status.
func TestWorkloadRejectedCarriesGatewayReport(t *testing.T) {
	ns := newNamespace(t)
	a := noneAgent(t, ns, "wlrejcarry")
	rev := revision.MustHash(a.Spec)
	key := types.NamespacedName{Namespace: runNS(ns), Name: controller.WorkloadName("wlrejcarry", rev)}

	// Use a refuser from the start.
	refusing := &varyingDeploymentCreate{Client: k8s, at: key, vary: false}
	r := newGatewayReconciler("assayd-gateway", "assayd")
	r.Client = refusing

	// Let the first reconcile create the run namespace and hit the refuser.
	for i := 0; i < 3 && refusing.calls.Load() == 0; i++ {
		if _, err := r.Reconcile(context.Background(),
			ctrl.Request{NamespacedName: client.ObjectKeyFromObject(a)}); err != nil {
			t.Fatalf("setup pass %d: %v", i, err)
		}
	}
	if refusing.calls.Load() == 0 {
		t.Fatal("setup: the Deployment create was never refused (phase 1)")
	}

	// Now seed a standing gateway report into the Agent's status.
	seedGatewayReports(t, a)

	// Reconcile again - the refusal should carry the gateway reports.
	refusing.calls.Store(0) // reset for clean check
	for i := 0; i < 3 && refusing.calls.Load() == 0; i++ {
		if _, err := r.Reconcile(context.Background(),
			ctrl.Request{NamespacedName: client.ObjectKeyFromObject(a)}); err != nil {
			t.Fatalf("carry pass %d returned an error: %v", i, err)
		}
	}
	if refusing.calls.Load() == 0 {
		t.Fatal("setup: the Deployment create was never refused (phase 2)")
	}

	got := liveAgentPtr(t, a)
	// The gateway reports must be carried.
	pai := condition(got, assaydv1alpha1.CondPolicyApplyIncomplete)
	if pai == nil {
		t.Errorf("PolicyApplyIncomplete was not carried: %+v", got.Status.Conditions)
	}
	pcf := condition(got, assaydv1alpha1.CondPolicyCompileFailed)
	if pcf == nil {
		t.Errorf("PolicyCompileFailed was not carried: %+v", got.Status.Conditions)
	}
	// And the WorkloadRejected reason should be set.
	ready := condition(got, assaydv1alpha1.CondReady)
	if ready == nil || ready.Reason != "WorkloadRejected" {
		t.Errorf("Ready is %+v, want False/WorkloadRejected", ready)
	}
}

// TestAConfirmedTerminatingCauseReportsNamespaceUnavailable pins the
// confirmed termination path: when the error carries NamespaceTerminatingCause
// AND the uncached read confirms the namespace is terminating, we get
// Pending/RunNamespaceUnavailable, not WorkloadRejected.
func TestAConfirmedTerminatingCauseReportsNamespaceUnavailable(t *testing.T) {
	ns := newNamespace(t)
	a := noneAgent(t, ns, "wlconfterm")
	rev := revision.MustHash(a.Spec)
	depKey := types.NamespacedName{Namespace: runNS(ns), Name: controller.WorkloadName("wlconfterm", rev)}

	// Use a client that refuses the Deployment create with NamespaceTerminatingCause
	// AND confirms the namespace is terminating on the uncached read.
	refusing := &terminatingNamespaceRefuserWithConfirmation{Client: k8s, depKey: depKey, runNS: runNS(ns)}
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
		t.Fatal("setup: the Deployment create was never refused")
	}

	got := liveAgentPtr(t, a)
	ready := condition(got, assaydv1alpha1.CondReady)
	if ready == nil {
		t.Fatalf("no Ready condition: %+v", got.Status.Conditions)
	}
	// Must be RunNamespaceUnavailable, NOT WorkloadRejected.
	if ready.Reason != "RunNamespaceUnavailable" {
		t.Errorf("Ready.Reason is %q, want RunNamespaceUnavailable", ready.Reason)
	}
	runNSCond := condition(got, assaydv1alpha1.CondRunNamespaceUnavailable)
	if runNSCond == nil || runNSCond.Reason != "Terminating" {
		t.Errorf("RunNamespaceUnavailable is %+v, want True/Terminating", runNSCond)
	}
	if got.Status.Phase != assaydv1alpha1.PhasePending {
		t.Errorf("phase is %q, want %q", got.Status.Phase, assaydv1alpha1.PhasePending)
	}
	// The message must NOT carry raw error text.
	if strings.Contains(ready.Message, "content") {
		t.Errorf("the message carries raw error text: %s", ready.Message)
	}
	// The requeue should be short (5s).
	if res.RequeueAfter != 5*time.Second {
		t.Errorf("requeue is %v, want 5s for a confirmed terminating namespace", res.RequeueAfter)
	}
}

// The confirmed-termination exit also runs before the -auth step, so it must
// carry a standing Gateway report rather than drop it unchecked (the review
// of #91's second round, MAJOR 2).
func TestAConfirmedTerminatingExitCarriesGatewayReport(t *testing.T) {
	ns := newNamespace(t)
	a := noneAgent(t, ns, "wltermcarry")
	rev := revision.MustHash(a.Spec)
	depKey := types.NamespacedName{Namespace: runNS(ns), Name: controller.WorkloadName("wltermcarry", rev)}
	refusing := &terminatingNamespaceRefuserWithConfirmation{Client: k8s, depKey: depKey, runNS: runNS(ns)}
	r := newGatewayReconciler("assayd-gateway", "assayd")
	r.Client = refusing
	pass := func(phase string) {
		t.Helper()
		refusing.refused = false
		for i := 0; i < 4 && !refusing.refused; i++ {
			if _, err := r.Reconcile(context.Background(),
				ctrl.Request{NamespacedName: client.ObjectKeyFromObject(a)}); err != nil {
				t.Fatalf("%s pass %d returned an error: %v", phase, i, err)
			}
		}
		if !refusing.refused {
			t.Fatalf("setup: the Deployment create was never refused (%s)", phase)
		}
	}
	pass("first")
	seedGatewayReports(t, a)
	pass("carry")

	got := liveAgentPtr(t, a)
	if ready := condition(got, assaydv1alpha1.CondReady); ready == nil || ready.Reason != "RunNamespaceUnavailable" {
		t.Fatalf("Ready is %+v, want False/RunNamespaceUnavailable: the termination exit was not taken", ready)
	}
	if condition(got, assaydv1alpha1.CondPolicyApplyIncomplete) == nil {
		t.Errorf("PolicyApplyIncomplete was dropped by the termination exit: %+v", got.Status.Conditions)
	}
	if condition(got, assaydv1alpha1.CondPolicyCompileFailed) == nil {
		t.Errorf("PolicyCompileFailed was dropped by the termination exit: %+v", got.Status.Conditions)
	}
}

// seedGatewayReports seeds standing PolicyApplyIncomplete and PolicyCompileFailed
// conditions into the Agent's status.
func seedGatewayReports(t *testing.T, a *assaydv1alpha1.Agent) {
	t.Helper()
	live := liveAgentPtr(t, a)
	now := metav1.Now()
	live.Status.Conditions = append(live.Status.Conditions,
		metav1.Condition{
			Type:               string(assaydv1alpha1.CondPolicyApplyIncomplete),
			Status:             metav1.ConditionTrue,
			Reason:             "TestSeeded",
			Message:            "seeded for carry test",
			LastTransitionTime: now,
		},
		metav1.Condition{
			Type:               string(assaydv1alpha1.CondPolicyCompileFailed),
			Status:             metav1.ConditionTrue,
			Reason:             "TestSeeded",
			Message:            "seeded for carry test",
			LastTransitionTime: now,
		},
	)
	if err := k8s.Status().Update(context.Background(), live); err != nil {
		t.Fatalf("seed gateway reports: %v", err)
	}
}

// TestAnInvalidWorkloadRefusalRequestsNoRequeue pins finding 3: an Invalid
// refusal requests no delay (zero RequeueAfter) when no tool retry is pending.
func TestAnInvalidWorkloadRefusalRequestsNoRequeue(t *testing.T) {
	ns := newNamespace(t)
	a := noneAgent(t, ns, "wlinvalidnoreq")
	rev := revision.MustHash(a.Spec)
	key := types.NamespacedName{Namespace: runNS(ns), Name: controller.WorkloadName("wlinvalidnoreq", rev)}

	refusing := &invalidDeploymentRefuser{Client: k8s, at: key}
	r := newGatewayReconciler("assayd-gateway", "assayd")
	r.Client = refusing
	var res ctrl.Result
	for i := 0; i < 4 && !refusing.refused; i++ {
		var err error
		if res, err = r.Reconcile(context.Background(),
			ctrl.Request{NamespacedName: client.ObjectKeyFromObject(a)}); err != nil {
			t.Fatalf("pass %d returned an error: %v", i, err)
		}
	}
	if !refusing.refused {
		t.Fatal("setup: the Deployment create was never refused")
	}
	// Invalid must request no delay.
	if res.RequeueAfter != 0 {
		t.Errorf("Invalid requeues after %v, want 0: the workload exit requests no requeue for Invalid", res.RequeueAfter)
	}

	got := liveAgentPtr(t, a)
	ready := condition(got, assaydv1alpha1.CondReady)
	if ready == nil || ready.Reason != "WorkloadRejected" {
		t.Fatalf("Ready is %+v, want False/WorkloadRejected", ready)
	}
	if !strings.Contains(ready.Message, "(Invalid)") {
		t.Errorf("the message does not name the error class: %s", ready.Message)
	}
}

// invalidDeploymentRefuser refuses the Deployment create with an Invalid error.
type invalidDeploymentRefuser struct {
	client.Client
	at      types.NamespacedName
	refused bool
}

func (c *invalidDeploymentRefuser) Create(ctx context.Context, obj client.Object, opts ...client.CreateOption) error {
	if dep, ok := obj.(*appsv1.Deployment); ok && dep.Name == c.at.Name && dep.Namespace == c.at.Namespace {
		c.refused = true
		return apierrors.NewInvalid(schema.GroupKind{Group: "apps", Kind: "Deployment"}, dep.Name,
			nil)
	}
	return c.Client.Create(ctx, obj, opts...)
}

// TestAStatusConflictOnWorkloadRejectedReturnsTheError pins finding 3:
// a status-update conflict must return the error for queue backoff, not swallow
// it, on both report arms: Forbidden (requeue 1m) and Invalid (no requeue).
func TestAStatusConflictOnWorkloadRejectedReturnsTheError(t *testing.T) {
	for _, invalid := range []bool{false, true} {
		t.Run(fmt.Sprintf("invalid=%t", invalid), func(t *testing.T) {
			statusConflictReturned(t, invalid)
		})
	}
}

func statusConflictReturned(t *testing.T, invalid bool) {
	ns := newNamespace(t)
	name := "wlstatusconflict"
	if invalid {
		name = "wlstatusconflictinv"
	}
	a := noneAgent(t, ns, name)
	rev := revision.MustHash(a.Spec)
	depKey := types.NamespacedName{Namespace: runNS(ns), Name: controller.WorkloadName(name, rev)}

	// A client that refuses the Deployment create (Forbidden, or Invalid) and
	// then returns Conflict on the Agent status update.
	refusing := &deploymentRefuserWithStatusConflict{Client: k8s, depKey: depKey, agentKey: client.ObjectKeyFromObject(a), invalid: invalid}
	r := newGatewayReconciler("assayd-gateway", "assayd")
	r.Client = refusing
	var last error
	for i := 0; i < 4 && !refusing.depRefused; i++ {
		_, last = r.Reconcile(context.Background(),
			ctrl.Request{NamespacedName: client.ObjectKeyFromObject(a)})
	}
	if !refusing.depRefused {
		t.Fatal("setup: the Deployment create was never refused")
	}
	if !refusing.statusConflict {
		t.Fatal("setup: the status update conflict was never reached")
	}
	// The status conflict must be returned.
	if !apierrors.IsConflict(last) {
		t.Errorf("the status conflict returned %v, want the Conflict error for queue backoff", last)
	}
}

// deploymentRefuserWithStatusConflict refuses the Deployment create and then
// returns Conflict on the Agent status update.
type deploymentRefuserWithStatusConflict struct {
	client.Client
	depKey         types.NamespacedName
	agentKey       types.NamespacedName
	invalid        bool
	depRefused     bool
	statusConflict bool
}

func (c *deploymentRefuserWithStatusConflict) Create(ctx context.Context, obj client.Object, opts ...client.CreateOption) error {
	if dep, ok := obj.(*appsv1.Deployment); ok && dep.Name == c.depKey.Name && dep.Namespace == c.depKey.Namespace {
		c.depRefused = true
		if c.invalid {
			return apierrors.NewInvalid(schema.GroupKind{Group: "apps", Kind: "Deployment"}, dep.Name, nil)
		}
		return apierrors.NewForbidden(schema.GroupResource{Group: "apps", Resource: "deployments"}, dep.Name,
			fmt.Errorf("refused for test"))
	}
	return c.Client.Create(ctx, obj, opts...)
}

func (c *deploymentRefuserWithStatusConflict) Status() client.SubResourceWriter {
	return &statusConflictWriter{SubResourceWriter: c.Client.Status(), c: c}
}

type statusConflictWriter struct {
	client.SubResourceWriter
	c *deploymentRefuserWithStatusConflict
}

func (w *statusConflictWriter) Update(ctx context.Context, obj client.Object, opts ...client.SubResourceUpdateOption) error {
	if a, ok := obj.(*assaydv1alpha1.Agent); ok && a.Name == w.c.agentKey.Name && a.Namespace == w.c.agentKey.Namespace {
		if w.c.depRefused && !w.c.statusConflict {
			w.c.statusConflict = true
			return apierrors.NewConflict(schema.GroupResource{Group: "assayd.dev", Resource: "agents"}, a.Name,
				fmt.Errorf("the object has been modified"))
		}
	}
	return w.SubResourceWriter.Update(ctx, obj, opts...)
}
