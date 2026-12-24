// SPDX-FileCopyrightText: 2026 Quinyte
// SPDX-License-Identifier: Apache-2.0

package envtest

import (
	"context"
	"strings"
	"sync"
	"testing"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/events"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	gatewayv1 "sigs.k8s.io/gateway-api/apis/v1"

	assaydv1alpha1 "github.com/Quinyte/assayd/api/v1alpha1"
	"github.com/Quinyte/assayd/internal/compiler"
	"github.com/Quinyte/assayd/internal/controller"
	"github.com/Quinyte/assayd/internal/revision"
)

// Withdraw and drain (design 02 §3.7, A88; the rows are §8's). envtest runs
// no gateway, so the rows that need a confirmation write the route's status
// themselves with the agentgateway controllerName. envtest runs no garbage
// collector, so a foreground-deleted Deployment never goes: the rows that need
// it gone remove its foregroundDeletion finalizer themselves, standing in for
// the garbage collector, and claim no more than that.

const testDrainDeadline = 5 * time.Minute

// drainFixture is one served `auth: none` Agent on a gateway reconciler with a
// drain deadline, an Event recorder and a log of the Ready reasons it writes.
type drainFixture struct {
	a     *assaydv1alpha1.Agent
	r     *controller.AgentReconciler
	rec   *events.FakeRecorder
	ready *readyLog
	ns    string
	wl    string
}

func servedDrainAgent(t *testing.T, name string) *drainFixture {
	t.Helper()
	ns := newNamespace(t)
	a := noneAgent(t, ns, name)
	r := newGatewayReconciler(suiteGatewayNamespace, suiteGatewayName)
	r.DrainDeadline = testDrainDeadline
	rec := events.NewFakeRecorder(64)
	r.Recorder = rec
	ready := &readyLog{Client: r.Client}
	r.Client = ready
	wl := controller.WorkloadName(name, revision.MustHash(a.Spec))
	reconcileOnce(t, r, a)
	reconcileOnce(t, r, a)
	markAvailable(t, ns, wl, 1)
	settle(t, r, a)
	if rt := servingRoute(t, ns, name); rt == nil || !published(rt) {
		t.Fatal("setup: the Agent has no published serving route")
	}
	return &drainFixture{a: liveAgent(t, a), r: r, rec: rec, ready: ready, ns: ns, wl: wl}
}

func (f *drainFixture) delete(t *testing.T) {
	t.Helper()
	if err := k8s.Delete(context.Background(), f.a); err != nil {
		t.Fatalf("delete agent: %v", err)
	}
}

func published(rt *gatewayv1.HTTPRoute) bool {
	for _, rule := range rt.Spec.Rules {
		if len(rule.BackendRefs) > 0 {
			return true
		}
	}
	return false
}

// workload is the named Deployment in ns's run namespace, or nil.
func workload(t *testing.T, ns, name string) *appsv1.Deployment {
	t.Helper()
	var d appsv1.Deployment
	err := k8s.Get(context.Background(), types.NamespacedName{Namespace: runNS(ns), Name: name}, &d)
	if apierrors.IsNotFound(err) {
		return nil
	}
	if err != nil {
		t.Fatalf("get deployment %s: %v", name, err)
	}
	return &d
}

func deleting(t *testing.T, ns, name string) bool {
	t.Helper()
	d := workload(t, ns, name)
	return d != nil && !d.DeletionTimestamp.IsZero()
}

// releaseWorkload stands in for the garbage collector: it removes the
// foregroundDeletion finalizer, so the API server completes the delete.
func releaseWorkload(t *testing.T, ns, name string) {
	t.Helper()
	d := workload(t, ns, name)
	if d == nil {
		return
	}
	base := d.DeepCopy()
	d.Finalizers = nil
	if err := k8s.Patch(context.Background(), d, client.MergeFrom(base)); err != nil {
		t.Fatalf("release deployment %s: %v", name, err)
	}
}

// reportRoute writes one parent entry on the Agent's serving route, as a
// gateway controller would, at the route's generation plus genOffset.
func reportServingRoute(t *testing.T, ns, agent, controllerName string, genOffset int64, accepted, resolved metav1.ConditionStatus) {
	t.Helper()
	rt := servingRoute(t, ns, agent)
	if rt == nil {
		t.Fatalf("no route to report on for %s", agent)
	}
	group, kind := gatewayv1.Group(gatewayv1.GroupName), gatewayv1.Kind("Gateway")
	gwNS := gatewayv1.Namespace(suiteGatewayNamespace)
	now := metav1.Now()
	gen := rt.Generation + genOffset
	rt.Status.Parents = []gatewayv1.RouteParentStatus{{
		ParentRef:      gatewayv1.ParentReference{Group: &group, Kind: &kind, Name: suiteGatewayName, Namespace: &gwNS},
		ControllerName: gatewayv1.GatewayController(controllerName),
		Conditions: []metav1.Condition{
			{Type: "Accepted", Status: accepted, Reason: "Test", Message: "test", ObservedGeneration: gen, LastTransitionTime: now},
			{Type: "ResolvedRefs", Status: resolved, Reason: "Test", Message: "test", ObservedGeneration: gen, LastTransitionTime: now},
		},
	}}
	if err := k8s.Status().Update(context.Background(), rt); err != nil {
		t.Fatalf("write the route's status: %v", err)
	}
}

// events drains the recorder and returns what it held.
func recorded(rec *events.FakeRecorder) []string {
	var out []string
	for {
		select {
		case e := <-rec.Events:
			out = append(out, e)
		default:
			return out
		}
	}
}

func countReason(evs []string, reason string) int {
	n := 0
	for _, e := range evs {
		if strings.HasPrefix(e, "Warning "+reason+" ") {
			n++
		}
	}
	return n
}

func readyReason(t *testing.T, a *assaydv1alpha1.Agent) string {
	t.Helper()
	c := condition(liveAgent(t, a), assaydv1alpha1.CondReady)
	if c == nil {
		return ""
	}
	return c.Reason
}

// readyLog records the Ready reason of every Agent status write, so a row can
// see a reason that a later step of the same pass overwrote.
type readyLog struct {
	client.Client
	mu      sync.Mutex
	reasons []string
}

func (l *readyLog) Status() client.SubResourceWriter {
	return readyLogWriter{SubResourceWriter: l.Client.Status(), log: l}
}

func (l *readyLog) saw(reason string) bool { return l.count(reason) > 0 }

func (l *readyLog) count(reason string) int {
	l.mu.Lock()
	defer l.mu.Unlock()
	n := 0
	for _, r := range l.reasons {
		if r == reason {
			n++
		}
	}
	return n
}

type readyLogWriter struct {
	client.SubResourceWriter
	log *readyLog
}

func (w readyLogWriter) Update(ctx context.Context, obj client.Object, opts ...client.SubResourceUpdateOption) error {
	if a, ok := obj.(*assaydv1alpha1.Agent); ok {
		if c := condition(a, assaydv1alpha1.CondReady); c != nil {
			w.log.mu.Lock()
			w.log.reasons = append(w.log.reasons, c.Reason)
			w.log.mu.Unlock()
		}
	}
	return w.SubResourceWriter.Update(ctx, obj, opts...)
}

func passUntilGone(t *testing.T, r *controller.AgentReconciler, a *assaydv1alpha1.Agent) {
	t.Helper()
	for i := 0; i < 10 && !agentGone(t, a); i++ {
		reconcileOnce(t, r, a)
	}
	if !agentGone(t, a) {
		t.Fatalf("the Agent was never released: Ready is %q", readyReason(t, a))
	}
}

// The withdrawal write: the first pass after deletion rewrites the serving
// route as prepared and deletes nothing. Mutation: skip the withdrawal, and
// the workload is deleted on this pass with the route still published.
func TestTeardownWithdrawsTheServingRouteBeforeAnyWorkload(t *testing.T) {
	f := servedDrainAgent(t, "withdraw")
	before := servingRoute(t, f.ns, f.a.Name)
	f.delete(t)
	reconcileOnce(t, f.r, f.a)

	after := servingRoute(t, f.ns, f.a.Name)
	if after == nil {
		t.Fatal("the route was deleted before the Gateway confirmed its withdrawal")
	}
	if published(after) {
		t.Fatal("the route still carries backends after the withdrawal pass")
	}
	if _, ok := after.Labels[compiler.LabelAuth]; ok {
		t.Error("the withdrawn route still carries its auth marker")
	}
	if len(after.Spec.ParentRefs) != len(before.Spec.ParentRefs) ||
		len(after.Spec.Hostnames) != len(before.Spec.Hostnames) {
		t.Error("the withdrawal changed the route's parents or hostnames; it removes backends only")
	}
	if after.Generation <= before.Generation {
		t.Error("the route's generation did not move: nothing was written")
	}
	if deleting(t, f.ns, f.wl) || workload(t, f.ns, f.wl) == nil {
		t.Fatal("the workload was deleted before the withdrawal was confirmed")
	}
	if got := readyReason(t, f.a); got != "TeardownWaiting" {
		t.Errorf("Ready reason = %q, want TeardownWaiting while the withdrawal is unconfirmed", got)
	}
	if agentGone(t, f.a) {
		t.Fatal("the finalizer was released with the withdrawal unconfirmed")
	}
}

// Confirmation by each of the four facts: a disabled gateway, no route, no
// Gateway, and the agentgateway controller's own Accepted and ResolvedRefs at
// the route's generation. Each lets the next pass delete the workload.
func TestAWithdrawalConfirmsOnEachOfItsFourFacts(t *testing.T) {
	t.Run("the gateway is disabled", func(t *testing.T) {
		ns := newNamespace(t)
		a := noneAgent(t, ns, "nogw")
		r := newReconciler(false)
		r.DrainDeadline = testDrainDeadline
		wl := controller.WorkloadName("nogw", revision.MustHash(a.Spec))
		reconcileOnce(t, r, a)
		reconcileOnce(t, r, a)
		markAvailable(t, ns, wl, 1)
		settle(t, r, a)
		if err := k8s.Delete(context.Background(), a); err != nil {
			t.Fatal(err)
		}
		reconcileOnce(t, r, a)
		if !deleting(t, ns, wl) {
			t.Fatal("with the gateway disabled, the first pass did not delete the workload")
		}
	})
	t.Run("the route is gone", func(t *testing.T) {
		f := servedDrainAgent(t, "noroute")
		f.delete(t)
		reconcileOnce(t, f.r, f.a)
		if err := k8s.Delete(context.Background(), servingRoute(t, f.ns, f.a.Name)); err != nil {
			t.Fatal(err)
		}
		reconcileOnce(t, f.r, f.a)
		if !deleting(t, f.ns, f.wl) {
			t.Fatal("with the route gone, the workload was not deleted")
		}
	})
	t.Run("the Gateway is gone", func(t *testing.T) {
		f := servedDrainAgent(t, "nogateway")
		f.delete(t)
		reconcileOnce(t, f.r, f.a)
		// The reconciler now names a Gateway that does not exist, which is
		// what a deleted Gateway reads as.
		f.r.Gateway.Name = "absent"
		reconcileOnce(t, f.r, f.a)
		if !deleting(t, f.ns, f.wl) {
			t.Fatal("with the Gateway gone, the workload was not deleted")
		}
	})
	t.Run("the Gateway reports the prepared route", func(t *testing.T) {
		f := servedDrainAgent(t, "reported")
		f.delete(t)
		reconcileOnce(t, f.r, f.a)
		reconcileOnce(t, f.r, f.a)
		if deleting(t, f.ns, f.wl) {
			t.Fatal("the workload was deleted with no report from the Gateway")
		}
		acceptRoute(t, f.ns, f.a.Name)
		reconcileOnce(t, f.r, f.a)
		if !deleting(t, f.ns, f.wl) {
			t.Fatal("the Gateway's report did not confirm the withdrawal")
		}
	})
}

// What does not confirm: a report of the published route (the stale one),
// another controller's entry, Unknown, and Accepted=False. Mutations:
// confirming on any parent entry fails "another controller", and confirming on
// Unknown fails "Unknown".
func TestAWithdrawalIsNotConfirmedByAStaleForeignOrUnknownReport(t *testing.T) {
	for _, tc := range []struct {
		name               string
		controller         string
		genOffset          int64
		accepted, resolved metav1.ConditionStatus
	}{
		{"the published route's report", controller.AgentgatewayControllerName, -1, metav1.ConditionTrue, metav1.ConditionTrue},
		{"another controller", "example.com/other", 0, metav1.ConditionTrue, metav1.ConditionTrue},
		{"Unknown", controller.AgentgatewayControllerName, 0, metav1.ConditionTrue, metav1.ConditionUnknown},
		{"Accepted=False", controller.AgentgatewayControllerName, 0, metav1.ConditionFalse, metav1.ConditionTrue},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := servedDrainAgent(t, "unconfirmed")
			f.delete(t)
			reconcileOnce(t, f.r, f.a)
			reportServingRoute(t, f.ns, f.a.Name, tc.controller, tc.genOffset, tc.accepted, tc.resolved)
			reconcileOnce(t, f.r, f.a)
			reconcileOnce(t, f.r, f.a)
			if deleting(t, f.ns, f.wl) {
				t.Fatal("the workload was deleted on a report that does not confirm the withdrawal")
			}
			if got := readyReason(t, f.a); got != "TeardownWaiting" {
				t.Errorf("Ready reason = %q, want TeardownWaiting", got)
			}
		})
	}
}

// The stall and its clearing: unconfirmed past 2 minutes is Degraded=True
// FinalizationStalled with one Event, the workload and finalizer kept; a
// confirmation clears it and starts the drain.
func TestAStalledWithdrawalReportsAndClears(t *testing.T) {
	f := servedDrainAgent(t, "stall")
	f.delete(t)
	reconcileOnce(t, f.r, f.a)
	if c := condition(liveAgent(t, f.a), assaydv1alpha1.CondDegraded); c != nil && c.Reason == controller.ReasonFinalizationStalled {
		t.Fatal("FinalizationStalled was reported before 2 minutes")
	}
	deleted := liveAgent(t, f.a).DeletionTimestamp.Time
	f.r.DrainClock = func() time.Time { return deleted.Add(controller.FinalizationStallAfter + time.Second) }
	for i := 0; i < 3; i++ {
		reconcileOnce(t, f.r, f.a)
	}
	got := liveAgent(t, f.a)
	c := condition(got, assaydv1alpha1.CondDegraded)
	if c == nil || c.Status != metav1.ConditionTrue || c.Reason != controller.ReasonFinalizationStalled {
		t.Fatalf("Degraded = %s, want True/FinalizationStalled", cond(c))
	}
	route, _ := compiler.ServingRouteName(f.a.Name)
	if r := condition(got, assaydv1alpha1.CondReady); r == nil || !strings.Contains(r.Message, route) {
		t.Errorf("the stalled teardown's message does not name the route %s: %s", route, cond(r))
	}
	if n := countReason(recorded(f.rec), controller.ReasonFinalizationStalled); n != 1 {
		t.Errorf("FinalizationStalled Events = %d over three stalled passes, want 1", n)
	}
	if deleting(t, f.ns, f.wl) || agentGone(t, f.a) {
		t.Fatal("a stalled teardown deleted the workload or released the finalizer")
	}

	acceptRoute(t, f.ns, f.a.Name)
	reconcileOnce(t, f.r, f.a)
	got = liveAgent(t, f.a)
	if c := condition(got, assaydv1alpha1.CondDegraded); c == nil || c.Status != metav1.ConditionFalse {
		t.Errorf("Degraded = %s after confirmation, want False", cond(c))
	}
	if !deleting(t, f.ns, f.wl) {
		t.Fatal("the confirmed withdrawal did not start the drain")
	}
	if r := readyReason(t, f.a); r != controller.ReasonDraining {
		t.Errorf("Ready reason = %q after confirmation, want Draining", r)
	}
}

// The template's grace, the drain wait, confirmation not re-judged after the
// deletes, and completion when the Deployments go.
func TestADrainWaitsForTheServedRevisionAndEndsWhenItGoes(t *testing.T) {
	f := servedDrainAgent(t, "drain")
	d := workload(t, f.ns, f.wl)
	if g := d.Spec.Template.Spec.TerminationGracePeriodSeconds; g == nil || *g != 330 {
		t.Fatalf("the pod template's grace = %v, want 330 (the 5m deadline plus 30s)", g)
	}
	f.delete(t)
	confirmWithdrawal(t, f.r, f.a)
	reconcileOnce(t, f.r, f.a)

	d = workload(t, f.ns, f.wl)
	if d == nil || d.DeletionTimestamp.IsZero() {
		t.Fatal("the confirming pass did not delete the workload")
	}
	foreground := false
	for _, fin := range d.Finalizers {
		foreground = foreground || fin == metav1.FinalizerDeleteDependents
	}
	if !foreground {
		t.Error("the workload was not deleted with foreground propagation")
	}
	got := liveAgent(t, f.a)
	r := condition(got, assaydv1alpha1.CondReady)
	if r == nil || r.Reason != controller.ReasonDraining {
		t.Fatalf("Ready = %s, want Draining", cond(r))
	}
	until := d.DeletionTimestamp.Add(testDrainDeadline).UTC().Format(time.RFC3339)
	if !strings.Contains(r.Message, until) {
		t.Errorf("the Draining message does not name the deadline %s: %s", until, r.Message)
	}

	// Confirmation is not judged again once the deletes are issued: a later
	// Accepted=False on the route does not put the Agent back to waiting.
	reportServingRoute(t, f.ns, f.a.Name, controller.AgentgatewayControllerName, 0, metav1.ConditionFalse, metav1.ConditionTrue)
	reconcileOnce(t, f.r, f.a)
	if got := readyReason(t, f.a); got != controller.ReasonDraining {
		t.Errorf("Ready reason = %q after a later report, want Draining: confirmation was judged again", got)
	}
	if agentGone(t, f.a) {
		t.Fatal("the finalizer was released while the served revision drained")
	}

	releaseWorkload(t, f.ns, f.wl)
	passUntilGone(t, f.r, f.a)
	if f.ready.saw(controller.ReasonDrainDeadlineExceeded) {
		t.Error("a drain that ended before its deadline reported DrainDeadlineExceeded")
	}
}

// Expiry at the deadline, with its Event once. The serving route's delete is
// held, so teardown passes the drain again and again. Mutation: emitting the
// Event on every pass fails the count.
func TestADrainExpiresAtItsDeadlineAndSaysSoOnce(t *testing.T) {
	f := servedDrainAgent(t, "expire")
	f.delete(t)
	confirmWithdrawal(t, f.r, f.a)
	reconcileOnce(t, f.r, f.a)
	clock := workload(t, f.ns, f.wl).DeletionTimestamp.Time

	f.r.DrainClock = func() time.Time { return clock.Add(testDrainDeadline - time.Second) }
	reconcileOnce(t, f.r, f.a)
	if got := readyReason(t, f.a); got != controller.ReasonDraining {
		t.Fatalf("Ready reason = %q a second before the deadline, want Draining", got)
	}

	hold := holdServingRoute(t, f.ns, f.a.Name)
	f.r.DrainClock = func() time.Time { return clock.Add(testDrainDeadline + time.Second) }
	for i := 0; i < 3; i++ {
		reconcileOnce(t, f.r, f.a)
	}
	if n := f.ready.count(controller.ReasonDrainDeadlineExceeded); n != 1 {
		t.Fatalf("Ready was written DrainDeadlineExceeded %d times over three passes, want 1: "+
			"rewriting it on every pass flaps Ready against the step that waits", n)
	}
	evs := recorded(f.rec)
	if n := countReason(evs, controller.ReasonDrainDeadlineExceeded); n != 1 {
		t.Errorf("DrainDeadlineExceeded Events = %d over three passes, want 1: %v", n, evs)
	}
	if c := condition(liveAgent(t, f.a), assaydv1alpha1.CondDegraded); c != nil && c.Status == metav1.ConditionTrue {
		t.Errorf("an expired drain set Degraded: %s", cond(c))
	}
	hold()
	passUntilGone(t, f.r, f.a)
	releaseWorkload(t, f.ns, f.wl)
}

// holdServingRoute puts a foreign finalizer on the serving route, so teardown
// waits on its delete; the returned func lets it go.
func holdServingRoute(t *testing.T, ns, agent string) func() {
	t.Helper()
	rt := servingRoute(t, ns, agent)
	base := rt.DeepCopy()
	rt.Finalizers = append(rt.Finalizers, "test.assayd.dev/hold")
	if err := k8s.Patch(context.Background(), rt, client.MergeFrom(base)); err != nil {
		t.Fatalf("hold route: %v", err)
	}
	return func() {
		t.Helper()
		rt := servingRoute(t, ns, agent)
		if rt == nil {
			return
		}
		base := rt.DeepCopy()
		rt.Finalizers = nil
		if err := k8s.Patch(context.Background(), rt, client.MergeFrom(base)); err != nil {
			t.Fatalf("release route: %v", err)
		}
	}
}

// retainedDrainAgent is a served Agent promoted to a second revision, so the
// first is kept for rollback.
func retainedDrainAgent(t *testing.T, name string) (f *drainFixture, retained string) {
	t.Helper()
	f = servedDrainAgent(t, name)
	retained = f.wl
	live := liveAgent(t, f.a)
	live.Spec.Runtime.Image = strings.TrimSuffix(live.Spec.Runtime.Image, "0") + "1"
	if err := k8s.Update(context.Background(), live); err != nil {
		t.Fatalf("change spec: %v", err)
	}
	reconcileOnce(t, f.r, live)
	reconcileOnce(t, f.r, live)
	f.wl = controller.WorkloadName(name, revision.MustHash(live.Spec))
	markAvailable(t, f.ns, f.wl, 1)
	settle(t, f.r, live)
	f.a = liveAgent(t, live)
	if f.a.Status.ActiveRevision != revision.MustHash(live.Spec) {
		t.Fatalf("setup: the second revision is not active: %q", f.a.Status.ActiveRevision)
	}
	if workload(t, f.ns, retained) == nil {
		t.Fatal("setup: the first revision's workload was not retained")
	}
	return f, retained
}

// A retained revision is deleted but neither waited on nor reported: once the
// served one goes, teardown continues with the retained one still present, and
// the expiry message names only the served one.
func TestARetainedRevisionIsNeitherWaitedOnNorReported(t *testing.T) {
	f, retained := retainedDrainAgent(t, "retain")
	f.delete(t)
	confirmWithdrawal(t, f.r, f.a)
	reconcileOnce(t, f.r, f.a)
	if !deleting(t, f.ns, retained) || !deleting(t, f.ns, f.wl) {
		t.Fatal("the confirming pass did not delete every revision's workload")
	}

	clock := workload(t, f.ns, f.wl).DeletionTimestamp.Time
	hold := holdServingRoute(t, f.ns, f.a.Name)
	f.r.DrainClock = func() time.Time { return clock.Add(testDrainDeadline + time.Second) }
	reconcileOnce(t, f.r, f.a)
	evs := recorded(f.rec)
	if len(evs) != 1 || !strings.Contains(evs[0], f.wl) || strings.Contains(evs[0], retained) {
		t.Errorf("the expiry Event must name the served workload %s and not the retained %s: %v", f.wl, retained, evs)
	}
	hold()
	f.r.DrainClock = nil

	// A fresh deletion of the same shape: the served revision goes, the
	// retained one stays, and teardown does not wait on it.
	g, kept := retainedDrainAgent(t, "retain2")
	g.delete(t)
	confirmWithdrawal(t, g.r, g.a)
	reconcileOnce(t, g.r, g.a)
	releaseWorkload(t, g.ns, g.wl)
	passUntilGone(t, g.r, g.a)
	if !deleting(t, g.ns, kept) {
		t.Error("the retained workload is not being deleted")
	}
	releaseWorkload(t, f.ns, f.wl)
	releaseWorkload(t, f.ns, retained)
	releaseWorkload(t, g.ns, kept)
}

// The grace bound is read from the ReplicaSets that still have Pods, not the
// template: a live ReplicaSet with 60 seconds of grace bounds the drain at 30
// seconds; an empty one with 10 seconds bounds nothing. Mutation: judging by
// the template keeps the Agent Draining past 30 seconds.
func TestTheDrainIsBoundedByTheShortestLiveReplicaSetGrace(t *testing.T) {
	f := servedDrainAgent(t, "rsgrace")
	d := workload(t, f.ns, f.wl)
	// The current ReplicaSet still asks for a Pod, but its status counts
	// none: a ReplicaSet leaves terminating Pods out of status.replicas, and
	// under a foreground delete every Pod is terminating.
	plantReplicaSet(t, d, "live", 60, 1, 0)
	// A ReplicaSet an earlier rollout scaled to 0 bounds nothing.
	plantReplicaSet(t, d, "empty", 10, 0, 0)

	f.delete(t)
	confirmWithdrawal(t, f.r, f.a)
	reconcileOnce(t, f.r, f.a)
	clock := workload(t, f.ns, f.wl).DeletionTimestamp.Time

	f.r.DrainClock = func() time.Time { return clock.Add(29 * time.Second) }
	reconcileOnce(t, f.r, f.a)
	if got := readyReason(t, f.a); got != controller.ReasonDraining {
		t.Fatalf("Ready reason = %q 29s in, want Draining under the 30s bound", got)
	}
	hold := holdServingRoute(t, f.ns, f.a.Name)
	f.r.DrainClock = func() time.Time { return clock.Add(31 * time.Second) }
	reconcileOnce(t, f.r, f.a)
	if !f.ready.saw(controller.ReasonDrainDeadlineExceeded) {
		t.Fatal("the drain did not expire at the live ReplicaSet's grace less 30s")
	}
	hold()
	releaseWorkload(t, f.ns, f.wl)
}

func plantReplicaSet(t *testing.T, d *appsv1.Deployment, suffix string, grace int64, replicas, reported int32) {
	t.Helper()
	tmpl := *d.Spec.Template.DeepCopy()
	tmpl.Spec.TerminationGracePeriodSeconds = &grace
	yes := true
	rs := &appsv1.ReplicaSet{
		ObjectMeta: metav1.ObjectMeta{
			Name: d.Name + "-" + suffix, Namespace: d.Namespace, Labels: d.Spec.Selector.MatchLabels,
			OwnerReferences: []metav1.OwnerReference{{
				APIVersion: "apps/v1", Kind: "Deployment", Name: d.Name, UID: d.UID, Controller: &yes,
			}},
		},
		Spec: appsv1.ReplicaSetSpec{Replicas: &replicas, Selector: d.Spec.Selector.DeepCopy(), Template: tmpl},
	}
	if err := k8s.Create(context.Background(), rs); err != nil {
		t.Fatalf("plant replicaset: %v", err)
	}
	rs.Status.Replicas = reported
	if err := k8s.Status().Update(context.Background(), rs); err != nil {
		t.Fatalf("set replicaset status: %v", err)
	}
}

// The clock is the LATEST deletionTimestamp among the revision Deployments.
// The retained one is deleted a second before the pass deletes the served one;
// a clock taken from the earliest would expire a deadline the latest has not
// reached. Mutation: starting the clock at the earliest timestamp.
func TestTheDrainClockIsTheLatestDeletion(t *testing.T) {
	f, retained := retainedDrainAgent(t, "clock")
	f.delete(t)
	confirmWithdrawal(t, f.r, f.a)
	early := workload(t, f.ns, retained)
	if err := k8s.Delete(context.Background(), early,
		client.PropagationPolicy(metav1.DeletePropagationForeground)); err != nil {
		t.Fatal(err)
	}
	t0 := workload(t, f.ns, retained).DeletionTimestamp.Time
	time.Sleep(1100 * time.Millisecond)
	f.r.DrainClock = func() time.Time { return t0.Add(testDrainDeadline + 500*time.Millisecond) }
	reconcileOnce(t, f.r, f.a)
	t1 := workload(t, f.ns, f.wl).DeletionTimestamp.Time
	if !t1.After(t0) {
		t.Fatalf("setup: the served workload's deletion %s is not after the retained one's %s", t1, t0)
	}
	if got := readyReason(t, f.a); got != controller.ReasonDraining {
		t.Errorf("Ready reason = %q, want Draining: the clock started before the last delete", got)
	}
	if f.ready.saw(controller.ReasonDrainDeadlineExceeded) {
		t.Error("the drain expired against the earliest deletion")
	}
	releaseWorkload(t, f.ns, f.wl)
	releaseWorkload(t, f.ns, retained)
}

// One served revision can pass its deadline while another drains. The expiry
// is said at once, in Draining's message and the Event, because the expired
// Deployment may be gone before the other ends. Mutation: dropping the expired
// list while any deadline is pending.
func TestAnExpiryIsReportedWhileAnotherServedRevisionDrains(t *testing.T) {
	f := servedDrainAgent(t, "partial")
	live := liveAgent(t, f.a)
	live.Spec.Runtime.Image = strings.TrimSuffix(live.Spec.Runtime.Image, "0") + "1"
	if err := k8s.Update(context.Background(), live); err != nil {
		t.Fatalf("change spec: %v", err)
	}
	reconcileOnce(t, f.r, live)
	reconcileOnce(t, f.r, live)
	f.a = liveAgent(t, live)
	candidate := controller.WorkloadName(f.a.Name, revision.MustHash(live.Spec))
	if f.a.Status.CandidateRevision == "" || workload(t, f.ns, candidate) == nil {
		t.Fatal("setup: no candidate revision in flight")
	}
	plantReplicaSet(t, workload(t, f.ns, candidate), "short", 60, 1, 1)

	f.delete(t)
	confirmWithdrawal(t, f.r, f.a)
	reconcileOnce(t, f.r, f.a)
	clock := workload(t, f.ns, candidate).DeletionTimestamp.Time
	f.r.DrainClock = func() time.Time { return clock.Add(31 * time.Second) }
	reconcileOnce(t, f.r, f.a)
	reconcileOnce(t, f.r, f.a)

	r := condition(liveAgent(t, f.a), assaydv1alpha1.CondReady)
	if r == nil || r.Reason != controller.ReasonDraining {
		t.Fatalf("Ready = %s, want Draining while the active revision's deadline is pending", cond(r))
	}
	if !strings.Contains(r.Message, candidate) {
		t.Errorf("Draining does not name the candidate %s whose deadline passed: %s", candidate, r.Message)
	}
	evs := recorded(f.rec)
	if n := countReason(evs, controller.ReasonDrainDeadlineExceeded); n != 1 {
		t.Errorf("DrainDeadlineExceeded Events = %d, want 1: %v", n, evs)
	}
	releaseWorkload(t, f.ns, f.wl)
	releaseWorkload(t, f.ns, candidate)
}

// conflictingRoutes answers every HTTPRoute update with a conflict.
type conflictingRoutes struct{ client.Client }

func (c conflictingRoutes) Update(ctx context.Context, obj client.Object, opts ...client.UpdateOption) error {
	if rt, ok := obj.(*gatewayv1.HTTPRoute); ok {
		return apierrors.NewConflict(gatewayv1.Resource("httproutes"), rt.Name, nil)
	}
	return c.Client.Update(ctx, obj, opts...)
}

// A rewrite that keeps conflicting is blocked finalization (step 5): it is
// reported as TeardownWaiting and counts toward the stall, never retried in
// silence as an error.
func TestAConflictingWithdrawalIsReportedAsWaiting(t *testing.T) {
	f := servedDrainAgent(t, "conflict")
	f.r.Client = conflictingRoutes{Client: f.r.Client}
	f.delete(t)
	if _, err := f.r.Reconcile(context.Background(),
		ctrl.Request{NamespacedName: client.ObjectKeyFromObject(f.a)}); err != nil {
		t.Fatalf("a conflicting withdrawal returned an error rather than a report: %v", err)
	}
	r := condition(liveAgent(t, f.a), assaydv1alpha1.CondReady)
	if r == nil || r.Reason != "TeardownWaiting" || !strings.Contains(r.Message, "conflicted") {
		t.Fatalf("Ready = %s, want TeardownWaiting naming the conflict", cond(r))
	}
	if deleting(t, f.ns, f.wl) {
		t.Fatal("the workload was deleted with the route never withdrawn")
	}
}

// A Deployment someone else deleted, without the operator's foreground
// propagation, does not count as the drain having started, so confirmation is
// still judged. Mutation: counting any deletionTimestamp.
func TestAnotherDeleteDoesNotSkipConfirmation(t *testing.T) {
	f := servedDrainAgent(t, "otherdelete")
	f.delete(t)
	reconcileOnce(t, f.r, f.a)
	d := workload(t, f.ns, f.wl)
	base := d.DeepCopy()
	d.Finalizers = append(d.Finalizers, "test.assayd.dev/hold")
	if err := k8s.Patch(context.Background(), d, client.MergeFrom(base)); err != nil {
		t.Fatal(err)
	}
	if err := k8s.Delete(context.Background(), d,
		client.PropagationPolicy(metav1.DeletePropagationBackground)); err != nil {
		t.Fatal(err)
	}
	reconcileOnce(t, f.r, f.a)
	if got := readyReason(t, f.a); got != "TeardownWaiting" {
		t.Errorf("Ready reason = %q, want TeardownWaiting: another's delete skipped the Gateway's confirmation", got)
	}
	releaseWorkload(t, f.ns, f.wl)
}
