// SPDX-FileCopyrightText: 2026 Quinyte
// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"sort"
	"strings"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/log"
	gatewayv1 "sigs.k8s.io/gateway-api/apis/v1"

	assaydv1alpha1 "github.com/Quinyte/assayd/api/v1alpha1"
	"github.com/Quinyte/assayd/internal/compiler"
)

// Withdraw and drain (design 02 §3.7, A88). Teardown withdraws the serving
// route, waits for the Gateway to confirm it, deletes the revision Deployments
// with foreground propagation, and waits for the served ones to drain under one
// operator-wide deadline before revoking anything else.

const (
	// DefaultDrainDeadline is `--drain-deadline`'s default (design 02 §3.7).
	DefaultDrainDeadline = 5 * time.Minute
	// MaxDrainDeadline is the largest deadline the operator starts with.
	MaxDrainDeadline = time.Hour
	// drainGraceMargin is what the pod template's grace adds to the deadline,
	// so the kubelet does not kill a Pod before the operator judges it.
	drainGraceMargin = 30 * time.Second
	// FinalizationStallAfter is how long an Agent may be deleting with its
	// withdrawal unconfirmed before it reports FinalizationStalled.
	FinalizationStallAfter = 2 * time.Minute

	// ReasonDraining is Ready=False on an Agent whose served revisions are
	// draining after the Gateway confirmed its route withdrawn. The message
	// names the deadline.
	ReasonDraining = "Draining"
	// ReasonDrainDeadlineExceeded is Ready=False, and a Warning Event, when a
	// served revision's Pods were still present at the drain deadline. Teardown
	// continues without them. It is not Degraded: it is the deadline doing its
	// job (design 02 §3.7, D9).
	ReasonDrainDeadlineExceeded = "DrainDeadlineExceeded"
	// ReasonWithdrawalConfirmed is Degraded=False once a stalled withdrawal is
	// confirmed and teardown goes on.
	ReasonWithdrawalConfirmed = "WithdrawalConfirmed"
	// ReasonFinalizationStalled is Degraded=True, and a Warning Event, on an
	// Agent that has been deleting for FinalizationStallAfter with its route
	// withdrawal unconfirmed. The finalizer and the workload stay (D9).
	ReasonFinalizationStalled = "FinalizationStalled"
)

// ValidateDrainDeadline refuses a deadline outside 0 to MaxDrainDeadline.
func ValidateDrainDeadline(d time.Duration) error {
	if d < 0 || d > MaxDrainDeadline {
		return fmt.Errorf("--drain-deadline=%s is outside 0 to %s (design 02 §3.7)", d, MaxDrainDeadline)
	}
	return nil
}

// PodGraceSeconds is the pod template's terminationGracePeriodSeconds for a
// drain deadline: the deadline plus drainGraceMargin, in whole seconds rounded
// up, so the kubelet never ends a Pod before the operator's deadline.
func PodGraceSeconds(deadline time.Duration) int64 {
	g := deadline + drainGraceMargin
	s := int64(g / time.Second)
	if g%time.Second != 0 {
		s++
	}
	return s
}

// withdrawal is the outcome of step 2: confirmed, or why not.
type withdrawal struct {
	confirmed bool
	// waiting says what is unconfirmed, for TeardownWaiting's message. It
	// never carries an API server's error text (A87, design 03 A90).
	waiting string
}

// withdrawAndDrain runs steps 1 to 4 of §3.7 on a live run namespace. It
// returns done once teardown may go on to revoke the routes and delete the
// rest; otherwise the result to return from Reconcile.
func (r *AgentReconciler) withdrawAndDrain(
	ctx context.Context, agent *assaydv1alpha1.Agent, runNS string,
) (ctrl.Result, bool, error) {
	// Design 37: first, and whatever becomes of it, the Agent's own route is
	// withdrawn on this pass too.
	agentsRoute := r.withdrawAgentCallers(ctx, agent, runNS)
	owned, err := r.liveOwnedWorkloads(ctx, agent, runNS)
	if err != nil {
		return ctrl.Result{}, false, err
	}
	if len(owned) == 0 {
		// Nothing to drain, and no Pod for the route to reach.
		return ctrl.Result{}, true, r.clearStall(ctx, agent)
	}
	// The operator's own deletes are foreground: a Deployment someone else
	// deleted in the background does not count as the drain having started.
	deletesIssued := false
	for i := range owned {
		if !owned[i].DeletionTimestamp.IsZero() &&
			slices.Contains(owned[i].Finalizers, metav1.FinalizerDeleteDependents) {
			deletesIssued = true
		}
	}

	w, err := r.withdraw(ctx, agent, runNS, deletesIssued)
	if err != nil {
		return ctrl.Result{}, false, err
	}
	if agentsRoute != "" && !deletesIssued {
		if !w.confirmed {
			agentsRoute = w.waiting + "; and for " + agentsRoute
		}
		w = withdrawal{waiting: agentsRoute}
	}
	if !w.confirmed {
		return r.reportUnconfirmed(ctx, agent, w.waiting)
	}
	if err := r.clearStall(ctx, agent); err != nil {
		return ctrl.Result{}, false, err
	}

	// Step 3: delete every revision Deployment, foreground, on this pass.
	for i := range owned {
		d := &owned[i]
		if !d.DeletionTimestamp.IsZero() {
			continue
		}
		uid := d.UID
		if err := r.Delete(ctx, d, client.PropagationPolicy(metav1.DeletePropagationForeground),
			client.Preconditions{UID: &uid}); err != nil && !apierrors.IsNotFound(err) {
			return ctrl.Result{}, false, fmt.Errorf("delete workload %s: %w", d.Name, err)
		}
	}
	remaining, err := r.liveOwnedWorkloads(ctx, agent, runNS)
	if err != nil {
		return ctrl.Result{}, false, err
	}
	return r.judgeDrain(ctx, agent, runNS, remaining)
}

// withdraw is steps 1 and 2: rewrite the serving route as prepared, and judge
// confirmation from live facts. Once the operator's deletes are issued and the
// route carries no backend, confirmation is not judged again.
func (r *AgentReconciler) withdraw(
	ctx context.Context, agent *assaydv1alpha1.Agent, runNS string, deletesIssued bool,
) (withdrawal, error) {
	if !r.Gateway.Enabled {
		return withdrawal{confirmed: true}, nil
	}
	routes, err := r.listOwnedRoutes(ctx, r.reader(), agent, runNS)
	if err != nil {
		return withdrawal{}, err
	}
	if len(routes) == 0 {
		return withdrawal{confirmed: true}, nil
	}
	rt := &routes[0]
	if deletesIssued {
		// Confirmation was judged before the first delete and is never judged
		// again. A route found published now is rewritten again, best effort,
		// and the drain goes on whatever it reports.
		if routePublished(rt) {
			if _, err := r.rewritePrepared(ctx, rt); err != nil {
				return withdrawal{}, err
			}
		}
		return withdrawal{confirmed: true}, nil
	}
	if routePublished(rt) {
		return r.rewritePrepared(ctx, rt)
	}
	if _, err := r.getGateway(ctx); err != nil {
		if apierrors.IsNotFound(err) {
			return withdrawal{confirmed: true}, nil
		}
		return withdrawal{}, fmt.Errorf("read Gateway %s/%s: %w", r.Gateway.Namespace, r.Gateway.Name, err)
	}
	return withdrawalReport(rt, r.Gateway), nil
}

// rewritePrepared removes every backendRef from the route and its auth marker,
// keeping its parentRefs, hostname and -auth policy. A write the API server
// refuses is unconfirmed, never an error that hides it.
func (r *AgentReconciler) rewritePrepared(ctx context.Context, rt *gatewayv1.HTTPRoute) (withdrawal, error) {
	updated := rt.DeepCopy()
	for i := range updated.Spec.Rules {
		updated.Spec.Rules[i].BackendRefs = nil
	}
	delete(updated.Labels, compiler.LabelAuth)
	where := fmt.Sprintf("the withdrawal of route %s/%s", rt.Namespace, rt.Name)
	if err := r.Update(ctx, updated); err != nil {
		if apierrors.IsNotFound(err) {
			// No route is one of the four facts that confirm.
			return withdrawal{confirmed: true}, nil
		}
		if apierrors.IsConflict(err) {
			// A conflict that persists is blocked finalization (step 5), so it
			// is reported and counts toward the stall, never hidden in backoff.
			return withdrawal{waiting: where + ", which conflicted with another write to it. Teardown " +
				"retries"}, nil
		}
		var status apierrors.APIStatus
		if errors.As(err, &status) {
			log.FromContext(ctx).Info("the API server refused the serving route's withdrawal",
				"route", client.ObjectKeyFromObject(rt), "reason", apierrors.ReasonForError(err),
				"code", status.Status().Code)
			return withdrawal{waiting: where + ", which the API server refused. Teardown keeps the " +
				"workload in place and retries; the operator's log has the refusal"}, nil
		}
		return withdrawal{}, fmt.Errorf("withdraw route %s/%s: %w", rt.Namespace, rt.Name, err)
	}
	return withdrawal{waiting: where + ": the Gateway has not yet reported the rewritten route " +
		fmt.Sprintf("at generation %d", updated.Generation)}, nil
}

// withdrawalReport judges a prepared route: confirmed only when the
// agentgateway controller's own entry for the declared Gateway reports
// Accepted and ResolvedRefs both True at the route's current generation.
// Unknown and a foreign controller's entry do not confirm (design 02 §3.7).
func withdrawalReport(rt *gatewayv1.HTTPRoute, gw GatewayConfig) withdrawal {
	where := fmt.Sprintf("the withdrawal of route %s/%s at generation %d", rt.Namespace, rt.Name, rt.Generation)
	for _, p := range rt.Status.Parents {
		ns := rt.Namespace
		if p.ParentRef.Namespace != nil {
			ns = string(*p.ParentRef.Namespace)
		}
		if string(p.ParentRef.Name) != gw.Name || ns != gw.Namespace ||
			string(p.ControllerName) != AgentgatewayControllerName {
			continue
		}
		held := 0
		for _, t := range []string{"Accepted", "ResolvedRefs"} {
			c := meta.FindStatusCondition(p.Conditions, t)
			if c == nil || c.ObservedGeneration != rt.Generation {
				continue
			}
			if c.Status == metav1.ConditionFalse {
				return withdrawal{waiting: fmt.Sprintf("%s: Gateway %s/%s reports %s=False, reason %s",
					where, gw.Namespace, gw.Name, t, c.Reason)}
			}
			if c.Status == metav1.ConditionTrue {
				held++
			}
		}
		if held == 2 {
			return withdrawal{confirmed: true}
		}
	}
	return withdrawal{waiting: fmt.Sprintf("%s: the Gateway %s/%s has not reported Accepted and "+
		"ResolvedRefs True from %s at that generation", where, gw.Namespace, gw.Name, AgentgatewayControllerName)}
}

// judgeDrain is step 4: wait on the served revisions until their deadlines,
// and report expiry when one is still present after its deadline.
func (r *AgentReconciler) judgeDrain(
	ctx context.Context, agent *assaydv1alpha1.Agent, runNS string, remaining []appsv1.Deployment,
) (ctrl.Result, bool, error) {
	if len(remaining) == 0 {
		return ctrl.Result{}, true, nil
	}
	var clock time.Time
	for i := range remaining {
		if ts := remaining[i].DeletionTimestamp; ts != nil && ts.After(clock) {
			clock = ts.Time
		}
	}
	served := map[string]bool{}
	for _, rev := range []string{agent.Status.ActiveRevision, agent.Status.CandidateRevision} {
		if rev != "" {
			served[rev] = true
		}
	}
	now := r.drainNow()
	var pending []time.Time
	var expired []string
	for i := range remaining {
		d := &remaining[i]
		if !served[d.Labels[LabelRevision]] || d.DeletionTimestamp == nil {
			continue
		}
		grace, err := r.shortestLiveGrace(ctx, runNS, d)
		if err != nil {
			return ctrl.Result{}, false, err
		}
		allowance := min(r.DrainDeadline, grace-drainGraceMargin)
		if allowance <= 0 {
			continue
		}
		deadline := clock.Add(allowance)
		if now.Before(deadline) {
			pending = append(pending, deadline)
		} else {
			expired = append(expired, d.Name)
		}
	}
	sort.Strings(expired)
	expiredMsg := fmt.Sprintf("the drain deadline passed with Pods remaining in %v. The operator cannot "+
		"see whether a task was running, only that the Pods had not exited. Teardown continues, and "+
		"the kubelet ends them when their grace period ends (design 02 §3.7)", expired)
	if len(pending) > 0 {
		sort.Slice(pending, func(i, j int) bool { return pending[i].Before(pending[j]) })
		last := pending[len(pending)-1]
		msg := fmt.Sprintf("the Agent is being deleted: its route is withdrawn and its served revisions' "+
			"Pods are draining until %s, the drain deadline (design 02 §3.7). Teardown continues when "+
			"they exit or at that deadline", last.UTC().Format(time.RFC3339))
		if len(expired) > 0 {
			// One served Deployment's deadline can pass while another's has
			// not. Say so now: by the time the rest drain it may be gone.
			msg += fmt.Sprintf(". The deadline already passed with Pods remaining in %v", expired)
			r.emitOnce(agent, ReasonDrainDeadlineExceeded, expiredMsg)
		}
		if err := r.writeTeardownConditions(ctx, agent, metav1.Condition{
			Type: string(assaydv1alpha1.CondReady), Status: metav1.ConditionFalse,
			Reason: ReasonDraining, Message: msg,
		}); err != nil {
			return ctrl.Result{}, false, err
		}
		return ctrl.Result{RequeueAfter: pending[0].Sub(now) + time.Second}, false, nil
	}
	// Written on the pass the deadline is first seen to pass, and not again:
	// a later step that waits writes its own reason, and rewriting this one on
	// every pass would flap Ready and requeue the Agent on its own write.
	if len(expired) > 0 && !r.emitted(agent, ReasonDrainDeadlineExceeded) {
		if err := r.writeTeardownConditions(ctx, agent, metav1.Condition{
			Type: string(assaydv1alpha1.CondReady), Status: metav1.ConditionFalse,
			Reason: ReasonDrainDeadlineExceeded, Message: expiredMsg,
		}); err != nil {
			return ctrl.Result{}, false, err
		}
		r.emitOnce(agent, ReasonDrainDeadlineExceeded, expiredMsg)
	}
	return ctrl.Result{}, true, nil
}

// shortestLiveGrace is the smallest terminationGracePeriodSeconds among the
// ReplicaSets this Deployment owns that still have Pods, read live: a
// ReplicaSet's template is what its Pods were created from. With none, the
// Deployment's own template.
//
// "Still has Pods" is read from the ReplicaSet, not from a Pod list the
// operator has no grant for. Status.Replicas leaves terminating Pods out, and
// a foreground delete removes the Pods first, so it reads 0 exactly when the
// drain is under way. Nothing scales a ReplicaSet down on a foreground delete,
// so one whose spec still asks for Pods is the one they came from; a
// ReplicaSet a rollout already scaled to 0 counts only while it reports Pods,
// terminating ones included where the cluster reports them.
func (r *AgentReconciler) shortestLiveGrace(ctx context.Context, runNS string, d *appsv1.Deployment) (time.Duration, error) {
	grace := templateGrace(&d.Spec.Template)
	if d.Spec.Selector == nil {
		return grace, nil
	}
	var list appsv1.ReplicaSetList
	if err := r.reader().List(ctx, &list, client.InNamespace(runNS),
		client.MatchingLabels(d.Spec.Selector.MatchLabels)); err != nil {
		return 0, fmt.Errorf("list ReplicaSets of %s: %w", d.Name, err)
	}
	found := false
	for i := range list.Items {
		rs := &list.Items[i]
		if !metav1.IsControlledBy(rs, d) || !replicaSetHasPods(rs) {
			continue
		}
		g := templateGrace(&rs.Spec.Template)
		if !found || g < grace {
			grace, found = g, true
		}
	}
	return grace, nil
}

func replicaSetHasPods(rs *appsv1.ReplicaSet) bool {
	return (rs.Spec.Replicas != nil && *rs.Spec.Replicas > 0) || rs.Status.Replicas > 0 ||
		(rs.Status.TerminatingReplicas != nil && *rs.Status.TerminatingReplicas > 0)
}

func templateGrace(t *corev1.PodTemplateSpec) time.Duration {
	if t.Spec.TerminationGracePeriodSeconds == nil {
		return corev1.DefaultTerminationGracePeriodSeconds * time.Second
	}
	return time.Duration(*t.Spec.TerminationGracePeriodSeconds) * time.Second
}

// liveOwnedWorkloads is ownedWorkloads through the uncached reader.
func (r *AgentReconciler) liveOwnedWorkloads(ctx context.Context, agent *assaydv1alpha1.Agent, runNS string) ([]appsv1.Deployment, error) {
	var list appsv1.DeploymentList
	if err := r.reader().List(ctx, &list, client.InNamespace(runNS),
		client.MatchingLabels{LabelAgent: agent.Name}); err != nil {
		return nil, fmt.Errorf("list workloads for %s/%s live: %w", agent.Namespace, agent.Name, err)
	}
	owned := make([]appsv1.Deployment, 0, len(list.Items))
	for i := range list.Items {
		if isRevisionWorkload(agent, &list.Items[i]) {
			owned = append(owned, list.Items[i])
		}
	}
	return owned, nil
}

// reportUnconfirmed is step 5: Ready=False TeardownWaiting, and after
// FinalizationStallAfter, Degraded=True FinalizationStalled with its Event.
func (r *AgentReconciler) reportUnconfirmed(
	ctx context.Context, agent *assaydv1alpha1.Agent, waiting string,
) (ctrl.Result, bool, error) {
	msg := "the Agent is being deleted, and teardown is waiting for " + waiting + ". The route is " +
		"withdrawn before any workload is deleted, so the workload stays until then (design 02 §3.7)"
	since := time.Duration(0)
	if agent.DeletionTimestamp != nil {
		since = r.drainNow().Sub(agent.DeletionTimestamp.Time)
	}
	conds := []metav1.Condition{{
		Type: string(assaydv1alpha1.CondReady), Status: metav1.ConditionFalse,
		Reason: ReasonTeardownWaiting, Message: msg,
	}}
	var degraded *metav1.Condition
	requeue := teardownPendingRequeue
	if since >= FinalizationStallAfter {
		degraded = &metav1.Condition{
			Type:   string(assaydv1alpha1.CondDegraded),
			Status: metav1.ConditionTrue,
			Reason: ReasonFinalizationStalled,
			Message: "finalization has been blocked for over 2 minutes by " + waiting + ". The finalizer " +
				"and the workload stay in place, and the drain has not started. This clears once the operator " +
				"has written the withdrawal and the Gateway has confirmed that of the Agent's own route " +
				"(design 02 §3.7)",
		}
	} else if left := FinalizationStallAfter - since; left < requeue {
		requeue = left + time.Second
	}
	if degraded != nil {
		conds = append(conds, *degraded)
	}
	if err := r.writeTeardownConditions(ctx, agent, conds...); err != nil {
		return ctrl.Result{}, false, err
	}
	if degraded != nil {
		r.emitOnce(agent, ReasonFinalizationStalled, degraded.Message)
	}
	return ctrl.Result{RequeueAfter: requeue}, false, nil
}

// clearStall reports Degraded=False once a stalled withdrawal confirms, and
// lets a later stall emit its Event again.
func (r *AgentReconciler) clearStall(ctx context.Context, agent *assaydv1alpha1.Agent) error {
	r.drainEvents.Delete(drainEventKey(agent, ReasonFinalizationStalled))
	c := meta.FindStatusCondition(agent.Status.Conditions, string(assaydv1alpha1.CondDegraded))
	if c == nil || c.Reason != ReasonFinalizationStalled || c.Status != metav1.ConditionTrue {
		return nil
	}
	status := agent.Status.DeepCopy()
	meta.SetStatusCondition(&status.Conditions, metav1.Condition{
		Type:               string(assaydv1alpha1.CondDegraded),
		Status:             metav1.ConditionFalse,
		Reason:             ReasonWithdrawalConfirmed,
		ObservedGeneration: agent.Generation,
		Message:            "the Gateway confirmed the route's withdrawal, and teardown goes on (design 02 §3.7)",
	})
	return r.writeStatus(ctx, agent, status)
}

// writeTeardownConditions writes the given conditions at the Agent's
// generation, leaving every other condition as it is.
func (r *AgentReconciler) writeTeardownConditions(
	ctx context.Context, agent *assaydv1alpha1.Agent, conds ...metav1.Condition,
) error {
	status := agent.Status.DeepCopy()
	for _, c := range conds {
		c.ObservedGeneration = agent.Generation
		meta.SetStatusCondition(&status.Conditions, c)
	}
	return r.writeStatus(ctx, agent, status)
}

// emitOnce emits a Warning Event for this Agent and reason once per process,
// until the reason clears (design 02 §3.7: once per change of reason). The
// memory is the process's: an operator that restarts or fails over emits it
// again.
func (r *AgentReconciler) emitOnce(agent *assaydv1alpha1.Agent, reason, msg string) {
	if r.Recorder == nil {
		return
	}
	if _, seen := r.drainEvents.LoadOrStore(drainEventKey(agent, reason), true); seen {
		return
	}
	r.Recorder.Eventf(agent, nil, corev1.EventTypeWarning, reason, "Teardown", "%s", msg)
}

// emitted reports whether this process has already emitted reason for agent.
func (r *AgentReconciler) emitted(agent *assaydv1alpha1.Agent, reason string) bool {
	_, seen := r.drainEvents.Load(drainEventKey(agent, reason))
	return seen
}

func (r *AgentReconciler) drainNow() time.Time {
	if r.DrainClock != nil {
		return r.DrainClock()
	}
	return time.Now()
}

func drainEventKey(agent *assaydv1alpha1.Agent, reason string) string {
	return string(agent.UID) + "/" + reason
}

// forgetDrainEvents drops what this process remembers of an Agent once it is gone.
func (r *AgentReconciler) forgetDrainEvents(uid types.UID) {
	r.noLeftAgentsRoute.Delete(uid)
	r.drainEvents.Range(func(key, _ any) bool {
		if strings.HasPrefix(key.(string), string(uid)+"/") {
			r.drainEvents.Delete(key)
		}
		return true
	})
}
