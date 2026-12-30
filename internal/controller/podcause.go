// SPDX-FileCopyrightText: 2026 Quinyte
// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"context"
	"fmt"
	"strings"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/selection"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/cache"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/event"
	"sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/predicate"

	assaydv1alpha1 "github.com/Quinyte/assayd/api/v1alpha1"
)

// Why a revision's Pods do not start (design 02 A94). The operator reads the
// Pods its own Deployments make, names the cause in one sentence of a
// condition's message, and changes nothing about them.

// agentContainer is the name of the one container deploymentFor renders.
const agentContainer = "agent"

// minReadySeconds is how long a Pod has to run before the Deployment counts it
// as available, and so before its revision can take over. Without it one ready
// instant was enough: a version that exits after a second replaced the healthy
// one. The Deployment controller works in whole seconds, so the window it
// really holds is between 9 and 10 seconds.
const minReadySeconds = 10

// startWindow is the same length, for judging a container's run here.
const startWindow = minReadySeconds * time.Second

// startCauseSep opens the added sentence. seedStartCause cuts a stored message
// at it, so no other message may hold it.
const startCauseSep = ". A Pod of revision "

// PodCache narrows the manager's Pod informer to the Pods this operator's
// Deployments make, and drops what faultOf does not read before a Pod is
// stored. RBAC cannot select by label, so the grant covers every Pod in the
// cluster and this narrowing is the operator's own. It is also what keeps a
// raw error text, or a value from a Pod's environment, out of every status:
// the code that writes one never holds it.
func PodCache() cache.ByObject {
	byUID, err := labels.NewRequirement(LabelAgentUID, selection.Exists, nil)
	if err != nil {
		panic(fmt.Sprintf("the Pod selector on %s is malformed: %v", LabelAgentUID, err))
	}
	return cache.ByObject{Label: labels.NewSelector().Add(*byUID), Transform: stripPod}
}

// stripPod keeps the metadata without annotations, the phase, and the agent
// container's restart count, states, reasons and times.
func stripPod(obj any) (any, error) {
	pod, ok := obj.(*corev1.Pod)
	if !ok {
		return obj, nil
	}
	pod.Annotations, pod.ManagedFields, pod.OwnerReferences = nil, nil, nil
	pod.Spec = corev1.PodSpec{}
	kept := corev1.PodStatus{Phase: pod.Status.Phase}
	for _, c := range pod.Status.ContainerStatuses {
		if c.Name == agentContainer {
			kept.ContainerStatuses = append(kept.ContainerStatuses, corev1.ContainerStatus{
				Name: c.Name, RestartCount: c.RestartCount,
				State:                stripState(c.State),
				LastTerminationState: stripState(c.LastTerminationState),
			})
		}
	}
	pod.Status = kept
	return pod, nil
}

func stripState(s corev1.ContainerState) corev1.ContainerState {
	var kept corev1.ContainerState
	if s.Waiting != nil {
		kept.Waiting = &corev1.ContainerStateWaiting{Reason: s.Waiting.Reason}
	}
	if s.Running != nil {
		kept.Running = &corev1.ContainerStateRunning{StartedAt: s.Running.StartedAt}
	}
	if s.Terminated != nil {
		kept.Terminated = &corev1.ContainerStateTerminated{Reason: s.Terminated.Reason,
			StartedAt: s.Terminated.StartedAt, FinishedAt: s.Terminated.FinishedAt}
	}
	return kept
}

// faultKind orders the causes: of several Pods at fault, the lowest is named.
type faultKind int

const (
	noFault faultKind = iota
	pullFault
	createFault
	stopFault
)

// podFault is what one Pod says about why it does not start. It is compared
// with ==, so every field is one the kubelet's retries do not move.
type podFault struct {
	kind faultKind
	// reason is one of the words faultOf lists, or "" for a stop with any
	// other reason. It is never copied from a Pod unlisted.
	reason string
	// longRun: the container's last run lasted for the window, so its replica
	// counts as available between the stops.
	longRun bool
}

func (f podFault) before(g podFault) bool {
	if f.kind != g.kind {
		return f.kind < g.kind
	}
	return f.reason < g.reason
}

func (f podFault) sentence(image string) string {
	switch f.kind {
	case pullFault:
		return fmt.Sprintf("the image %s cannot be pulled (%s)", image, f.reason)
	case createFault:
		return fmt.Sprintf("the container of the image %s cannot be created (%s)", image, f.reason)
	case stopFault:
		s := fmt.Sprintf("the container of the image %s has stopped more than once", image)
		if f.reason != "" {
			s += ", the last time with the reason " + f.reason
		}
		return s
	}
	return ""
}

// faultOf reads one Pod's cause, by A94's table. The answer must hold still
// while the kubelet retries, or every retry would write the Agent's status.
// Stops are judged first for that reason: each restart pulls the image again,
// so a container that keeps stopping passes through the other waits on its way
// back, while its count of stops never goes down.
func faultOf(pod *corev1.Pod, now time.Time) podFault {
	if pod.DeletionTimestamp != nil ||
		pod.Status.Phase == corev1.PodFailed || pod.Status.Phase == corev1.PodSucceeded {
		return podFault{}
	}
	for _, c := range pod.Status.ContainerStatuses {
		if c.Name != agentContainer {
			continue
		}
		// A container that has run for the window is not failing to start,
		// however often it once restarted.
		if run := c.State.Running; run != nil && now.Sub(run.StartedAt.Time) >= startWindow {
			return podFault{}
		}
		last := c.State.Terminated
		if last == nil {
			last = c.LastTerminationState.Terminated
		}
		// The restart count goes up when the next container starts, so while
		// none runs the latest stop is not in it yet.
		stops := c.RestartCount
		if c.State.Running == nil && last != nil {
			stops++
		}
		if stops >= 2 {
			return stopFaultOf(last)
		}
		if wait := c.State.Waiting; wait != nil {
			return waitFaultOf(wait.Reason)
		}
	}
	return podFault{}
}

func stopFaultOf(last *corev1.ContainerStateTerminated) podFault {
	f := podFault{kind: stopFault}
	if last == nil {
		return f
	}
	// A container that never ran carries no start time, or the epoch.
	f.longRun = last.StartedAt.Unix() > 0 && last.FinishedAt.Sub(last.StartedAt.Time) >= startWindow
	switch last.Reason {
	case "Error", "OOMKilled", "Completed", "StartError", "ContainerCannotRun":
		f.reason = last.Reason
	}
	return f
}

func waitFaultOf(reason string) podFault {
	switch reason {
	case "ErrImagePull", "ImagePullBackOff", "RegistryUnavailable", "SignatureValidationFailed":
		// The kubelet turns each of these into ImagePullBackOff between tries.
		return podFault{kind: pullFault, reason: "ImagePullBackOff"}
	case "InvalidImageName", "ImageInspectError":
		return podFault{kind: pullFault, reason: reason}
	case "CreateContainerConfigError", "CreateContainerError":
		return podFault{kind: createFault, reason: reason}
	}
	return podFault{}
}

// podFaultChanged passes a Pod event only when the Pod's cause moved, or the
// Pod went away. A restart, a retry and the kubelet's other writes pass
// nothing on.
func podFaultChanged() predicate.Predicate {
	fault := func(o client.Object, now time.Time) podFault {
		pod, ok := o.(*corev1.Pod)
		if !ok {
			return podFault{}
		}
		return faultOf(pod, now)
	}
	return predicate.Funcs{
		CreateFunc:  func(e event.CreateEvent) bool { return fault(e.Object, time.Now()) != podFault{} },
		DeleteFunc:  func(event.DeleteEvent) bool { return true },
		GenericFunc: func(event.GenericEvent) bool { return false },
		UpdateFunc: func(e event.UpdateEvent) bool {
			now := time.Now()
			return fault(e.ObjectOld, now) != fault(e.ObjectNew, now)
		},
	}
}

// startCause is the sentence a message gains when the revision has no
// available replica, or "" when no Pod of it gives a cause.
func (r *AgentReconciler) startCause(ctx context.Context, agent *assaydv1alpha1.Agent, runNS, rev string) string {
	return r.podCause(ctx, agent, runNS, rev, false)
}

// partCause is startCause for a revision that serves. It speaks only while the
// Deployment counts another replica as unavailable, and leaves out a container
// whose last run lasted for the window: that replica counts as available
// between the stops, so its sentence would come and go on every restart.
func (r *AgentReconciler) partCause(ctx context.Context, agent *assaydv1alpha1.Agent, runNS, rev string) string {
	return r.podCause(ctx, agent, runNS, rev, true)
}

// servingMessage is Ready's message for a revision that serves.
func (r *AgentReconciler) servingMessage(ctx context.Context, agent *assaydv1alpha1.Agent, runNS, rev string) string {
	return fmt.Sprintf("revision %s is serving", rev) + r.partCause(ctx, agent, runNS, rev)
}

// podCause does not fail a pass. The sentence is an explanation beside a
// condition that already holds, so a read that fails costs only the sentence,
// and is logged.
func (r *AgentReconciler) podCause(ctx context.Context, agent *assaydv1alpha1.Agent, runNS, rev string, serving bool) string {
	// The image is named from the revision's own Deployment. A Pod's image
	// field is free text to whoever can create a Pod in the run namespace.
	var dep appsv1.Deployment
	key := client.ObjectKey{Namespace: runNS, Name: WorkloadName(agent.Name, rev)}
	if err := r.Get(ctx, key, &dep); err != nil {
		if !apierrors.IsNotFound(err) {
			log.FromContext(ctx).Error(err, "cannot read the Deployment, so the status does not say why its Pods do not start",
				"deployment", key.Name)
		}
		return ""
	}
	if !isRevisionWorkload(agent, &dep) || (serving && dep.Status.UnavailableReplicas == 0) {
		return ""
	}
	var image string
	for _, c := range dep.Spec.Template.Spec.Containers {
		if c.Name == agentContainer {
			image = c.Image
		}
	}

	var pods corev1.PodList
	if err := r.List(ctx, &pods, client.InNamespace(runNS), client.MatchingLabels{
		LabelAgent: agent.Name, LabelRevision: rev, LabelAgentUID: string(agent.UID)}); err != nil {
		log.FromContext(ctx).Error(err, "cannot list Pods, so the status does not say why they do not start",
			"deployment", key.Name)
		return ""
	}
	// The list comes in a random order, so the one named is chosen by the
	// fault and not by its place.
	var named podFault
	now := time.Now()
	for i := range pods.Items {
		f := faultOf(&pods.Items[i], now)
		if f.kind == noFault || (serving && f.longRun) {
			continue
		}
		if named.kind == noFault || f.before(named) {
			named = f
		}
	}
	if named.kind == noFault {
		return ""
	}
	return startCauseSep + rev + " reports: " + named.sentence(image)
}

// seedStartCause takes an earlier pass's sentence off Ready and Progressing.
// Both are sticky, so a pass that stops before the rollout step and does not
// set one keeps its last message, and the cause may be gone by then. Every
// such stop sets Ready today, and most leave Progressing as it was.
func seedStartCause(agent *assaydv1alpha1.Agent, conds *conditionSet) {
	for _, t := range []assaydv1alpha1.ConditionType{assaydv1alpha1.CondReady, assaydv1alpha1.CondProgressing} {
		c := meta.FindStatusCondition(agent.Status.Conditions, string(t))
		if c == nil {
			continue
		}
		if head, _, found := strings.Cut(c.Message, startCauseSep); found {
			kept := *c
			kept.Message = head
			conds.carry(kept)
		}
	}
}

// windowRefusals holds current-pass evidence that the API rejected a
// window-only write. The Deployment UID and generation identify that same
// object and spec; a refusal cannot excuse a replacement or a later write.
// This never lives on the reconciler or in status.
type windowRefusals map[types.UID]int64

// ensureMinReady gives the window to every revision Deployment of this Agent
// that lacks it: those an earlier release made, and the ones kept for a
// rollback, which nothing else here writes. It is not in the Pod template, so
// no Pod restarts. A write the API server refuses is logged and passed over:
// stopping there would take Ready from a healthy Agent on upgrade, and refuse
// a rollback in the middle of an outage, for a field that only guards the
// next change.
func (r *AgentReconciler) ensureMinReady(ctx context.Context, agent *assaydv1alpha1.Agent, runNS string, windowRefused windowRefusals) error {
	owned, err := r.ownedWorkloads(ctx, agent, runNS)
	if err != nil {
		return err
	}
	for i := range owned {
		if err := r.ensureDeploymentMinReady(ctx, &owned[i], windowRefused); err != nil {
			return err
		}
	}
	return nil
}

// ensureDeploymentMinReady applies the window-only update to an already
// validated revision Deployment, without changing its template.
func (r *AgentReconciler) ensureDeploymentMinReady(ctx context.Context, d *appsv1.Deployment, windowRefused windowRefusals) error {
	if d.Spec.MinReadySeconds == minReadySeconds {
		return nil
	}
	uid, generation := d.UID, d.Generation
	delete(windowRefused, uid)
	d.Spec.MinReadySeconds = minReadySeconds
	err := r.Update(ctx, d)
	switch {
	case err == nil, apierrors.IsNotFound(err):
	case rejectedByAPIServer(err):
		windowRefused[uid] = generation
		log.FromContext(ctx).Info("the API server refused minReadySeconds on a Deployment; "+
			"its revision counts as available after one ready instant",
			"deployment", d.Name, "error", err.Error())
	default:
		return fmt.Errorf("set minReadySeconds on %s/%s: %w", d.Namespace, d.Name, err)
	}
	return nil
}

// workloadSettled answers whether an available count is about the Deployment
// as last written. The Deployment controller fills in the counts after it sees
// a write, so until then they can be from before the window was set. It reads
// the API server, because the cache may not hold that write either.
//
// A short gap is left, and §5 states it. The controller's first status after
// the write can carry the new generation with a count that the ReplicaSet
// still holds from before it.
func (r *AgentReconciler) workloadSettled(ctx context.Context, agent *assaydv1alpha1.Agent, runNS, rev, digest string, windowRefused windowRefusals) (bool, error) {
	var d appsv1.Deployment
	key := client.ObjectKey{Namespace: runNS, Name: WorkloadName(agent.Name, rev)}
	if err := r.reader().Get(ctx, key, &d); err != nil {
		if apierrors.IsNotFound(err) {
			return false, nil
		}
		return false, fmt.Errorf("get workload %s: %w", key, err)
	}
	// The cached availability check may have seen another object under this
	// name. Apply the UID and digest check to this same live count too.
	if d.Labels[LabelAgentUID] != string(agent.UID) || d.Annotations[RevisionDigestAnnotation] != digest {
		return false, nil
	}
	if d.Spec.MinReadySeconds != minReadySeconds {
		// A generation can be settled without the window. Only a rejected
		// window-only write in this pass for this object and generation is
		// A94's exception; a successful write may have been mutated.
		generation, refused := windowRefused[d.UID]
		if !refused || generation != d.Generation {
			log.FromContext(ctx).Info("revision is not promoted while its live Deployment lacks the readiness window",
				"deployment", d.Name, "minReadySeconds", d.Spec.MinReadySeconds)
			return false, nil
		}
	}
	return d.Status.ObservedGeneration >= d.Generation && d.Status.AvailableReplicas > 0, nil
}
