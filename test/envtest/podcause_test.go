// SPDX-FileCopyrightText: 2026 Quinyte
// SPDX-License-Identifier: Apache-2.0

package envtest

import (
	"context"
	"fmt"
	"reflect"
	"strings"
	"testing"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/cache"
	"sigs.k8s.io/controller-runtime/pkg/client"
	ctrlconfig "sigs.k8s.io/controller-runtime/pkg/config"
	"sigs.k8s.io/controller-runtime/pkg/manager"
	metricsserver "sigs.k8s.io/controller-runtime/pkg/metrics/server"

	assaydv1alpha1 "github.com/Quinyte/assayd/api/v1alpha1"
	"github.com/Quinyte/assayd/internal/controller"
	"github.com/Quinyte/assayd/internal/revision"
)

// Design 02 A94: the status says why a revision's Pods do not start, and a
// revision counts as available only after about ten seconds of running. There
// is no kubelet here, so each test writes the Pod status that one reports. The
// states are those recorded in docs/research/pod-start-failures-2026-12.md.

const (
	// podImage is what the test's Pods carry. It is never the Agent's image, so
	// a message that has it was read from the Pod.
	podImage = "registry.invalid/written-on-the-pod:latest"
	// rawError stands for the kubelet's own error text.
	rawError = "raw-error-text dial tcp 10.0.0.1:443"
	// windowSeconds is A94's 10 seconds, written out here so that a change of
	// the constant is a change of a test.
	windowSeconds = 10
)

// podState is one container status, by the state a kubelet reports.
type podState func(*corev1.ContainerStatus)

func pullFails(c *corev1.ContainerStatus) {
	c.State.Waiting = &corev1.ContainerStateWaiting{Reason: "ImagePullBackOff", Message: rawError}
}

// keepsStopping has stopped restarts+1 times, each run lasting for ran.
func keepsStopping(restarts int32, ran time.Duration) podState {
	return func(c *corev1.ContainerStatus) {
		end := time.Now().Add(-time.Second)
		c.RestartCount = restarts
		c.State.Waiting = &corev1.ContainerStateWaiting{Reason: "CrashLoopBackOff", Message: rawError}
		c.LastTerminationState.Terminated = &corev1.ContainerStateTerminated{
			Reason: "Error", ExitCode: 1, Message: rawError,
			StartedAt: metav1.NewTime(end.Add(-ran)), FinishedAt: metav1.NewTime(end)}
	}
}

// runningFor has run for d, after two older stops.
func runningFor(d time.Duration) podState {
	return func(c *corev1.ContainerStatus) {
		keepsStopping(1, time.Second)(c)
		c.RestartCount, c.State.Waiting = 2, nil
		c.State.Running = &corev1.ContainerStateRunning{StartedAt: metav1.NewTime(time.Now().Add(-d))}
	}
}

// podOf makes the Pod that rev's Deployment would make for a, in the given
// state, or not scheduled when state is nil. edit changes it before the create.
func podOf(t *testing.T, a *assaydv1alpha1.Agent, rev, name string, state podState, edit func(*corev1.Pod)) *corev1.Pod {
	t.Helper()
	ctx := context.Background()
	yes, no, uid := ptrTo(true), ptrTo(false), ptrTo(int64(65532))
	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: runNS(a.Namespace), Labels: map[string]string{
			controller.LabelAgent: a.Name, controller.LabelRevision: rev,
			controller.LabelAgentUID: string(a.UID), controller.LabelAgentNamespace: a.Namespace}},
		Spec: corev1.PodSpec{
			AutomountServiceAccountToken: no,
			SecurityContext: &corev1.PodSecurityContext{RunAsNonRoot: yes, RunAsUser: uid,
				SeccompProfile: &corev1.SeccompProfile{Type: corev1.SeccompProfileTypeRuntimeDefault}},
			Containers: []corev1.Container{{Name: "agent", Image: podImage,
				Env: []corev1.EnvVar{{Name: "INLINE", Value: "value-in-the-pod-spec"}},
				SecurityContext: &corev1.SecurityContext{AllowPrivilegeEscalation: no,
					Capabilities: &corev1.Capabilities{Drop: []corev1.Capability{"ALL"}}}}},
		},
	}
	if edit != nil {
		edit(pod)
	}
	if err := k8s.Create(ctx, pod); err != nil {
		t.Fatalf("create Pod %s: %v", name, err)
	}
	pod.Status.Phase = corev1.PodPending
	if state == nil {
		pod.Status.Conditions = []corev1.PodCondition{{Type: corev1.PodScheduled, Status: corev1.ConditionFalse,
			Reason: corev1.PodReasonUnschedulable, Message: rawError}}
	} else {
		setPod(t, pod, state)
		return pod
	}
	if err := k8s.Status().Update(ctx, pod); err != nil {
		t.Fatalf("write the status of Pod %s: %v", name, err)
	}
	return pod
}

// setPod writes the agent container's next state.
func setPod(t *testing.T, pod *corev1.Pod, state podState) {
	t.Helper()
	c := corev1.ContainerStatus{Name: "agent", Image: podImage}
	state(&c)
	pod.Status.Phase = corev1.PodRunning
	if c.State.Waiting != nil && c.LastTerminationState.Terminated == nil {
		pod.Status.Phase = corev1.PodPending
	}
	pod.Status.ContainerStatuses = []corev1.ContainerStatus{c}
	if err := k8s.Status().Update(context.Background(), pod); err != nil {
		t.Fatalf("write the status of Pod %s: %v", pod.Name, err)
	}
}

func removePod(t *testing.T, pod *corev1.Pod) {
	t.Helper()
	if err := k8s.Delete(context.Background(), pod, client.GracePeriodSeconds(0)); err != nil {
		t.Fatalf("delete Pod %s: %v", pod.Name, err)
	}
}

func deploymentOf(t *testing.T, a *assaydv1alpha1.Agent, rev string) *appsv1.Deployment {
	t.Helper()
	var d appsv1.Deployment
	if err := k8s.Get(context.Background(), types.NamespacedName{
		Namespace: runNS(a.Namespace), Name: controller.WorkloadName(a.Name, rev)}, &d); err != nil {
		t.Fatalf("get the Deployment of %s: %v", rev, err)
	}
	return &d
}

// setReplicas writes the counts the Deployment controller keeps.
func setReplicas(t *testing.T, a *assaydv1alpha1.Agent, rev string, available, unavailable int32) {
	t.Helper()
	d := deploymentOf(t, a, rev)
	d.Status = appsv1.DeploymentStatus{Replicas: available + unavailable, ReadyReplicas: available,
		AvailableReplicas: available, UnavailableReplicas: unavailable, ObservedGeneration: d.Generation}
	if err := k8s.Status().Update(context.Background(), d); err != nil {
		t.Fatalf("write the status of the Deployment of %s: %v", rev, err)
	}
}

// The guard above is for a promotion. A revision that already serves keeps
// Ready while the count catches up, or an upgrade would take Ready from every
// healthy Agent.
func TestAServingRevisionKeepsReadyWhileTheWindowIsWritten(t *testing.T) {
	a, r, rev := servingAgent(t, "windowserving", nil)
	dropWindow(t, a, rev)
	reconcileOnce(t, r, a)
	d := deploymentOf(t, a, rev)
	if d.Spec.MinReadySeconds != windowSeconds || d.Status.ObservedGeneration >= d.Generation {
		t.Fatalf("setup: want the window set and the old count still there: %+v", d.Status)
	}
	saysNoCause(t, a, assaydv1alpha1.CondReady, metav1.ConditionTrue, "Available")
}

// A rollback is held to the window too, and to a count that is about it.
func TestARollbackWaitsForACountAboutTheWindow(t *testing.T) {
	g := newRollbackTarget(t, "pinsettles", targetOpts{})
	dropWindow(t, g.a, g.revA())
	pinTo(t, g.a, g.dA())
	for i := 1; i <= 2; i++ {
		g.pass(t)
		if live := liveAgent(t, g.a); live.Status.ActiveRevisionDigest == g.dA() {
			t.Fatalf("pass %d rolled back on a count from before the window", i)
		}
	}
	setReplicas(t, g.a, g.revA(), 1, 0)
	g.pass(t)
	g.serving(t, g.dA())
}

// A repaired Deployment gets the window back in the same write, even when its
// labels no longer say whose it is.
func TestARepairedDeploymentGetsTheWindowBack(t *testing.T) {
	a, r, rev := servingAgent(t, "repaired", nil)
	d := dropWindow(t, a, rev)
	delete(d.Labels, controller.LabelAgent)
	d.Spec.Template.Spec.Containers[0].Image = imageB
	if err := k8s.Update(context.Background(), d); err != nil {
		t.Fatal(err)
	}
	reconcileOnce(t, r, a)
	d = deploymentOf(t, a, rev)
	if got := d.Spec.Template.Spec.Containers[0].Image; got != a.Spec.Runtime.Image {
		t.Fatalf("setup: the image was not repaired: %s", got)
	}
	if d.Spec.MinReadySeconds != windowSeconds {
		t.Errorf("the repaired Deployment has minReadySeconds %d, want %d", d.Spec.MinReadySeconds, windowSeconds)
	}
}

// liveDeployment answers for one Deployment in place of the API server.
type liveDeployment struct {
	client.Client
	at     client.ObjectKey
	answer func(*appsv1.Deployment) error
	asked  bool
}

func (c *liveDeployment) Get(ctx context.Context, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
	err := c.Client.Get(ctx, key, obj, opts...)
	if d, ok := obj.(*appsv1.Deployment); ok && key == c.at && err == nil {
		c.asked = true
		return c.answer(d)
	}
	return err
}

// The operator's cache can be behind its own write. What decides a promotion
// is the Deployment that the API server holds.
func TestAPromotionIsDecidedOnTheLiveDeployment(t *testing.T) {
	for _, tc := range []struct {
		name    string
		answer  func(*appsv1.Deployment) error
		fails   bool
		promote bool
	}{
		{name: "same", answer: func(*appsv1.Deployment) error { return nil }, promote: true},
		{name: "written-since", answer: func(d *appsv1.Deployment) error { d.Generation++; return nil }},
		{name: "none-available", answer: func(d *appsv1.Deployment) error { d.Status.AvailableReplicas = 0; return nil }},
		{name: "window-gone", answer: func(d *appsv1.Deployment) error {
			d.Spec.MinReadySeconds = 0
			d.Generation++
			d.Status.ObservedGeneration = d.Generation
			return nil
		}},
		{name: "wrong-uid", answer: func(d *appsv1.Deployment) error {
			d.Labels[controller.LabelAgentUID] = "another-agent"
			return nil
		}},
		{name: "wrong-digest", answer: func(d *appsv1.Deployment) error {
			d.Annotations[controller.RevisionDigestAnnotation] = strings.Repeat("e", 64)
			return nil
		}},
		{name: "gone", answer: func(d *appsv1.Deployment) error {
			return apierrors.NewNotFound(schema.GroupResource{Group: "apps", Resource: "deployments"}, d.Name)
		}},
		{name: "unreadable", fails: true, answer: func(*appsv1.Deployment) error {
			return apierrors.NewServiceUnavailable("the API server is restarting")
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a, r, first := servingAgent(t, "live-"+tc.name, nil)
			mustEdit(t, a, func(a *assaydv1alpha1.Agent) { a.Spec.Runtime.Image = imageB })
			second := revision.MustHash(liveAgent(t, a).Spec)
			reconcileOnce(t, r, a)
			setReplicas(t, a, second, 1, 0)
			live := &liveDeployment{Client: k8s, answer: tc.answer,
				at: client.ObjectKeyFromObject(deploymentOf(t, a, second))}
			r.Reader = live
			_, err := r.Reconcile(context.Background(), ctrl.Request{NamespacedName: client.ObjectKeyFromObject(a)})
			if (err != nil) != tc.fails {
				t.Fatalf("the pass ended with %v, want an error: %t", err, tc.fails)
			}
			if !live.asked {
				t.Fatal("the pass did not read the Deployment from the API server")
			}
			want := first
			if tc.promote {
				want = second
			}
			if got := liveAgent(t, a).Status.ActiveRevision; got != want {
				t.Errorf("active is %s, want %s", got, want)
			}
		})
	}
}

// A window write that fails for a reason that can pass is tried again. A
// Deployment that is gone by the time of the write has nothing to set.
func TestAWindowWriteThatFails(t *testing.T) {
	for _, tc := range []struct {
		name  string
		err   error
		fails bool
	}{
		{"unavailable", apierrors.NewServiceUnavailable("the API server is restarting"), true},
		{"gone", apierrors.NewNotFound(schema.GroupResource{Group: "apps", Resource: "deployments"}, "gone"), false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a, r, rev := servingAgent(t, "write-"+tc.name, nil)
			d := dropWindow(t, a, rev)
			failing := &refuseDeploymentUpdate{Client: k8s, at: client.ObjectKeyFromObject(d), err: tc.err}
			r.Client = failing
			_, err := r.Reconcile(context.Background(), ctrl.Request{NamespacedName: client.ObjectKeyFromObject(a)})
			if !failing.refused {
				t.Fatal("setup: the window was never written")
			}
			if (err != nil) != tc.fails {
				t.Errorf("the pass ended with %v, want an error: %t", err, tc.fails)
			}
		})
	}
}

// servingAgent is an Agent whose first revision serves.
func servingAgent(t *testing.T, name string, edit func(*assaydv1alpha1.Agent)) (*assaydv1alpha1.Agent, *controller.AgentReconciler, string) {
	t.Helper()
	ns := newNamespace(t)
	a := mustCreateAgent(t, ns, name, edit)
	r := newReconciler(true)
	settle(t, r, a)
	rev := revisionOf(t, ns, a.Spec)
	markAvailable(t, ns, controller.WorkloadName(name, rev), 1)
	settle(t, r, a)
	if got := liveAgent(t, a).Status.ActiveRevision; got != rev {
		t.Fatalf("setup: the first revision did not promote (active %q)", got)
	}
	return a, r, rev
}

// pullSentence and stopSentence are A94's words, whole.
func pullSentence(rev, image string) string {
	return fmt.Sprintf(". A Pod of revision %s reports: the image %s cannot be pulled (ImagePullBackOff)", rev, image)
}

func stopSentence(rev, image string) string {
	return fmt.Sprintf(". A Pod of revision %s reports: the container of the image %s has stopped more than once, "+
		"the last time with the reason Error", rev, image)
}

const anySentence = "A Pod of revision"

// says asserts that a condition holds status and reason and ends with the
// sentence, once, and carries nothing from the Pod but A94's words.
func says(t *testing.T, a *assaydv1alpha1.Agent, typ assaydv1alpha1.ConditionType,
	status metav1.ConditionStatus, reason, sentence string) {
	t.Helper()
	c := condIs(t, a, typ, status, reason)
	if c == nil {
		return
	}
	if !strings.HasSuffix(c.Message, sentence) || strings.Count(c.Message, anySentence) != 1 {
		t.Errorf("%s says %q\nwant it to end once with %q", typ, c.Message, sentence)
	}
	for _, not := range []string{podImage, "raw-error-text", "exit", "restart"} {
		if strings.Contains(c.Message, not) {
			t.Errorf("%s carries %q, which A94 keeps out of a status: %s", typ, not, c.Message)
		}
	}
}

// saysNoCause asserts the condition as says does, with no sentence on it.
func saysNoCause(t *testing.T, a *assaydv1alpha1.Agent, typ assaydv1alpha1.ConditionType,
	status metav1.ConditionStatus, reason string) {
	t.Helper()
	if c := condIs(t, a, typ, status, reason); c != nil && strings.Contains(c.Message, anySentence) {
		t.Errorf("%s still names a cause: %s", typ, c.Message)
	}
}

// writesNoStatus runs three more passes, each over a Pod that a kubelet moved
// on through its retries, and asserts that none wrote the Agent.
func writesNoStatus(t *testing.T, r *controller.AgentReconciler, a *assaydv1alpha1.Agent, pod *corev1.Pod, states ...podState) {
	t.Helper()
	before := liveAgent(t, a).ResourceVersion
	for i, s := range states {
		setPod(t, pod, s)
		reconcileOnce(t, r, a)
		if got := liveAgent(t, a); got.ResourceVersion != before {
			t.Fatalf("retry %d wrote the Agent's status: Ready is %+v", i, condition(got, assaydv1alpha1.CondReady))
		}
	}
}

func TestAFirstRevisionSaysWhyItsPodsDoNotStart(t *testing.T) {
	ns := newNamespace(t)
	a := mustCreateAgent(t, ns, "whyfirst", nil)
	r := newReconciler(true)
	settle(t, r, a)
	rev, image := revision.MustHash(a.Spec), a.Spec.Runtime.Image
	saysNoCause(t, a, assaydv1alpha1.CondReady, metav1.ConditionFalse, "WorkloadNotAvailable")

	pod := podOf(t, a, rev, "first", pullFails, nil)
	reconcileOnce(t, r, a)
	says(t, a, assaydv1alpha1.CondReady, metav1.ConditionFalse, "WorkloadNotAvailable", pullSentence(rev, image))
	writesNoStatus(t, r, a, pod, pullFails, func(c *corev1.ContainerStatus) {
		c.State.Waiting = &corev1.ContainerStateWaiting{Reason: "ErrImagePull", Message: "another " + rawError}
	}, pullFails)

	setPod(t, pod, keepsStopping(1, time.Second))
	reconcileOnce(t, r, a)
	says(t, a, assaydv1alpha1.CondReady, metav1.ConditionFalse, "WorkloadNotAvailable", stopSentence(rev, image))
	writesNoStatus(t, r, a, pod, runningFor(0), keepsStopping(2, time.Second), runningFor(time.Second),
		keepsStopping(3, 5*time.Second))

	// The cause is gone and the revision is still coming up.
	removePod(t, pod)
	reconcileOnce(t, r, a)
	saysNoCause(t, a, assaydv1alpha1.CondReady, metav1.ConditionFalse, "WorkloadNotAvailable")
}

func TestACandidateSaysWhyItsPodsDoNotStartAndTheOldRevisionServes(t *testing.T) {
	a, r, first := servingAgent(t, "whycandidate", nil)
	mustEdit(t, a, func(a *assaydv1alpha1.Agent) { a.Spec.Runtime.Image = imageB })
	second := revision.MustHash(liveAgent(t, a).Spec)
	reconcileOnce(t, r, a)
	pod := podOf(t, a, second, "candidate", keepsStopping(1, time.Second), nil)
	reconcileOnce(t, r, a)
	says(t, a, assaydv1alpha1.CondProgressing, metav1.ConditionTrue, "CandidateNotAvailable",
		stopSentence(second, imageB))
	// The cause is the candidate's, so nothing about the serving one changes.
	saysNoCause(t, a, assaydv1alpha1.CondReady, metav1.ConditionTrue, "Available")
	if got := liveAgent(t, a).Status; got.ActiveRevision != first || got.Phase != assaydv1alpha1.PhaseReady {
		t.Errorf("a candidate that does not start moved the Agent: active %s, phase %s", got.ActiveRevision, got.Phase)
	}

	// And beside it, the serving one names its own replica that does not come
	// up, from its own Deployment.
	setReplicas(t, a, first, 1, 1)
	other := podOf(t, a, first, "serving", pullFails, nil)
	reconcileOnce(t, r, a)
	says(t, a, assaydv1alpha1.CondReady, metav1.ConditionTrue, "Available", pullSentence(first, a.Spec.Runtime.Image))
	says(t, a, assaydv1alpha1.CondProgressing, metav1.ConditionTrue, "CandidateNotAvailable",
		stopSentence(second, imageB))

	removePod(t, other)
	removePod(t, pod)
	reconcileOnce(t, r, a)
	saysNoCause(t, a, assaydv1alpha1.CondReady, metav1.ConditionTrue, "Available")
	saysNoCause(t, a, assaydv1alpha1.CondProgressing, metav1.ConditionTrue, "CandidateNotAvailable")
}

func TestAServingRevisionThatLosesItsReplicasSaysWhy(t *testing.T) {
	a, r, rev := servingAgent(t, "whylost", nil)
	setReplicas(t, a, rev, 0, 1)
	pod := podOf(t, a, rev, "lost", pullFails, nil)
	want := pullSentence(rev, a.Spec.Runtime.Image)
	reconcileOnce(t, r, a)
	says(t, a, assaydv1alpha1.CondReady, metav1.ConditionFalse, "WorkloadUnavailable", want)
	says(t, a, assaydv1alpha1.CondDegraded, metav1.ConditionTrue, "WorkloadUnavailable", want)
	writesNoStatus(t, r, a, pod, pullFails)

	setPod(t, pod, runningFor(time.Minute))
	setReplicas(t, a, rev, 1, 0)
	reconcileOnce(t, r, a)
	saysNoCause(t, a, assaydv1alpha1.CondReady, metav1.ConditionTrue, "Available")
}

// Each message that says a revision serves gains the sentence, and only while
// the Deployment counts a replica as unavailable.
func TestEveryServingMessageSaysWhyAReplicaDoesNotComeUp(t *testing.T) {
	check := func(t *testing.T, r *controller.AgentReconciler, a *assaydv1alpha1.Agent, serving, image string, status metav1.ConditionStatus, reason string) {
		t.Helper()
		pod := podOf(t, a, serving, "second-replica", pullFails, nil)
		setReplicas(t, a, serving, 1, 0)
		reconcileOnce(t, r, a)
		saysNoCause(t, a, assaydv1alpha1.CondReady, status, reason)
		before := condIs(t, a, assaydv1alpha1.CondReady, status, reason).Message
		setReplicas(t, a, serving, 1, 1)
		reconcileOnce(t, r, a)
		want := before + pullSentence(serving, image)
		says(t, a, assaydv1alpha1.CondReady, status, reason, pullSentence(serving, image))
		if got := condIs(t, a, assaydv1alpha1.CondReady, status, reason).Message; got != want {
			t.Errorf("adding the Pod cause changed the underlying Ready message: got %q, want %q", got, want)
		}
		writesNoStatus(t, r, a, pod, pullFails)
		// It counts as available between its stops, so its sentence would come
		// and go.
		setPod(t, pod, keepsStopping(3, 25*time.Second))
		reconcileOnce(t, r, a)
		saysNoCause(t, a, assaydv1alpha1.CondReady, status, reason)
	}

	t.Run("nothing else going on", func(t *testing.T) {
		a, r, rev := servingAgent(t, "servingplain", nil)
		check(t, r, a, rev, a.Spec.Runtime.Image, metav1.ConditionTrue, "Available")
		// The same container is named once nothing serves.
		setReplicas(t, a, rev, 0, 2)
		reconcileOnce(t, r, a)
		says(t, a, assaydv1alpha1.CondReady, metav1.ConditionFalse, "WorkloadUnavailable",
			stopSentence(rev, a.Spec.Runtime.Image))
	})
	t.Run("a candidate held by its gate", func(t *testing.T) {
		a, r, first := servingAgent(t, "servinggate", nil)
		mustCreateSuite(t, a.Namespace, "smoke")
		mustEdit(t, a, func(a *assaydv1alpha1.Agent) {
			a.Spec.Runtime.Image = imageB
			a.Spec.Gates = []assaydv1alpha1.GateRef{{EvalSuiteRef: "smoke"}}
		})
		second := revision.MustHash(liveAgent(t, a).Spec)
		reconcileOnce(t, r, a)
		markAvailable(t, a.Namespace, controller.WorkloadName(a.Name, second), 1)
		reconcileOnce(t, r, a)
		condIs(t, a, assaydv1alpha1.CondGatesPassed, metav1.ConditionFalse, "EvalAwaitingCard")
		check(t, r, a, first, a.Spec.Runtime.Image, metav1.ConditionTrue, "Available")
	})
	t.Run("a candidate held by auth", func(t *testing.T) {
		a, r, _ := servedAPIKeyAgent(t, "servingauth")
		r.EvalSuiteInstalled = func() bool { return true }
		mustCreateSuite(t, a.Namespace, "smoke")
		first := a.Status.ActiveRevision
		mustEdit(t, a, func(a *assaydv1alpha1.Agent) {
			a.Spec.Expose = &assaydv1alpha1.ExposeSpec{A2A: &assaydv1alpha1.ExposeProtocol{Auth: "oauth"}}
			a.Spec.Gates = []assaydv1alpha1.GateRef{{EvalSuiteRef: "smoke"}}
		})
		second := revision.MustHash(liveAgent(t, a).Spec)
		reconcileOnce(t, r, a)
		markAvailable(t, a.Namespace, controller.WorkloadName(a.Name, second), 1)
		reconcileOnce(t, r, a)
		reconcileOnce(t, r, a)
		assertHeld := func() {
			t.Helper()
			if got := liveAgent(t, a).Status; got.ActiveRevision != first ||
				got.CandidateRevision != second {
				t.Fatalf("want the first revision serving and the candidate held; got active %s, candidate %s",
					got.ActiveRevision, got.CandidateRevision)
			}
			condIs(t, a, assaydv1alpha1.CondProgressing, metav1.ConditionTrue, "AuthInputUncompilable")
			condIs(t, a, assaydv1alpha1.CondGatesPassed, metav1.ConditionFalse, "EvalHeldForAuth")
		}
		assertHeld()
		// Design 03's gateway aggregation keeps Ready=False for the
		// uncompilable input even though the first revision serves.
		before := condIs(t, a, assaydv1alpha1.CondReady, metav1.ConditionFalse, "AuthInputAbsent").Message
		check(t, r, a, first, a.Spec.Runtime.Image, metav1.ConditionFalse, "AuthInputAbsent")
		if got := condIs(t, a, assaydv1alpha1.CondReady, metav1.ConditionFalse, "AuthInputAbsent").Message; got != before {
			t.Errorf("recovering the replica changed the auth error: got %q, want %q", got, before)
		}
		assertHeld()
	})
	t.Run("a pin that does not resolve", func(t *testing.T) {
		a, r, rev := servingAgent(t, "servingpin", nil)
		pinTo(t, a, strings.Repeat("e", 64))
		reconcileOnce(t, r, a)
		condIs(t, a, assaydv1alpha1.CondDegraded, metav1.ConditionTrue, reasonPinUnresolvable)
		check(t, r, a, rev, a.Spec.Runtime.Image, metav1.ConditionTrue, "Available")
		setReplicas(t, a, rev, 0, 2)
		reconcileOnce(t, r, a)
		says(t, a, assaydv1alpha1.CondReady, metav1.ConditionFalse, "WorkloadUnavailable",
			stopSentence(rev, a.Spec.Runtime.Image))
	})
	t.Run("a candidate whose material is held", func(t *testing.T) {
		ns := newNamespace(t)
		mustCreateSource(t, ns, "ConfigMap", "prompt", map[string]string{"SYSTEM_PROMPT": "v1"})
		a := mustCreateAgent(t, ns, "servinghold", withPromptRef)
		r := newReconciler(false)
		first := revisionOf(t, ns, a.Spec)
		settle(t, r, a)
		markAvailable(t, ns, controller.WorkloadName(a.Name, first), 1)
		settle(t, r, a)
		var src corev1.ConfigMap
		if err := k8s.Get(context.Background(), types.NamespacedName{Namespace: ns, Name: "prompt"}, &src); err != nil {
			t.Fatal(err)
		}
		src.Data["SYSTEM_PROMPT"] = "v2"
		if err := k8s.Update(context.Background(), &src); err != nil {
			t.Fatal(err)
		}
		second := revisionOf(t, ns, a.Spec)
		if err := k8s.Create(context.Background(), &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{
			Name: controller.MaterialName(a.Name, second, 0), Namespace: runNS(ns)},
			Data: map[string]string{"SYSTEM_PROMPT": "wrong"}}); err != nil {
			t.Fatal(err)
		}
		reconcileOnce(t, r, a)
		if got := liveAgent(t, a).Status.Phase; got != assaydv1alpha1.PhaseHeld {
			t.Fatalf("setup: phase is %s, want Held", got)
		}
		podOf(t, a, first, "second-replica", pullFails, nil)
		setReplicas(t, a, first, 1, 1)
		reconcileOnce(t, r, a)
		says(t, a, assaydv1alpha1.CondReady, metav1.ConditionTrue, "Available", pullSentence(first, a.Spec.Runtime.Image))
	})
}

// A pinned revision's Deployment is the one the operator does not otherwise
// write, and its image is not the spec's.
func TestAPinnedRevisionSaysWhyItsPodsDoNotStart(t *testing.T) {
	g := newRollbackTarget(t, "whypinned", targetOpts{})
	image := deploymentOf(t, g.a, g.revA()).Spec.Template.Spec.Containers[0].Image
	if image == liveAgent(t, g.a).Spec.Runtime.Image {
		t.Fatal("setup: A has the spec's image, so the image named would not say where it came from")
	}
	setReplicas(t, g.a, g.revA(), 0, 1)
	pod := podOf(t, g.a, g.revA(), "pinned", pullFails, nil)
	pinTo(t, g.a, g.dA())
	g.pass(t)
	says(t, g.a, assaydv1alpha1.CondProgressing, metav1.ConditionTrue, "CandidateNotAvailable",
		pullSentence(g.revA(), image))
	if got := liveAgent(t, g.a).Status.ActiveRevisionDigest; got != g.dB {
		t.Errorf("the pin moved the active revision to %s while its Pods do not start", got)
	}
	removePod(t, pod)
	setReplicas(t, g.a, g.revA(), 1, 0)
	g.pass(t)
	g.serving(t, g.dA())
	saysNoCause(t, g.a, assaydv1alpha1.CondReady, metav1.ConditionTrue, "Available")
}

// Progressing keeps its last message on a pass that stops before the rollout
// step, so the sentence has to come off it first.
func TestAPassThatStopsEarlyDropsAnOldCause(t *testing.T) {
	ns := newNamespace(t)
	putConfigMap(t, ns, "safe")
	a := mustCreateAgent(t, ns, "earlyprogress", func(a *assaydv1alpha1.Agent) { a.Spec.Runtime.Env = modeFrom("cfg") })
	r := newReconciler(true)
	settle(t, r, a)
	markAvailable(t, ns, controller.WorkloadName(a.Name, revisionOf(t, ns, a.Spec)), 1)
	settle(t, r, a)
	mustEdit(t, a, func(a *assaydv1alpha1.Agent) { a.Spec.Runtime.Image = imageB })
	second := revisionOf(t, ns, liveAgent(t, a).Spec)
	reconcileOnce(t, r, a)
	pod := podOf(t, a, second, "early", pullFails, nil)
	reconcileOnce(t, r, a)
	says(t, a, assaydv1alpha1.CondProgressing, metav1.ConditionTrue, "CandidateNotAvailable",
		pullSentence(second, imageB))
	head, _, _ := strings.Cut(condition(liveAgent(t, a), assaydv1alpha1.CondProgressing).Message, ". "+anySentence)
	removePod(t, pod)
	mustDelete(t, &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: "cfg"}})
	reconcileOnce(t, r, a)
	condIs(t, a, assaydv1alpha1.CondEnvSourceUnresolved, metav1.ConditionTrue, "Unresolved")
	c := condIs(t, a, assaydv1alpha1.CondProgressing, metav1.ConditionTrue, "CandidateNotAvailable")
	if c.Message != head {
		t.Errorf("Progressing says %q after a pass that stopped early, want %q", c.Message, head)
	}
}

// A healthy Pod that restarted twice last week is not why its sibling cannot
// be scheduled.
func TestAnUnschedulablePodIsNotBlamedOnAHealthyOne(t *testing.T) {
	a, r, rev := servingAgent(t, "whyunscheduled", func(a *assaydv1alpha1.Agent) { a.Spec.Runtime.Replicas = 2 })
	setReplicas(t, a, rev, 1, 1)
	healthy := podOf(t, a, rev, "healthy", runningFor(time.Hour), nil)
	podOf(t, a, rev, "unscheduled", nil, nil)
	reconcileOnce(t, r, a)
	saysNoCause(t, a, assaydv1alpha1.CondReady, metav1.ConditionTrue, "Available")
	// The same Pod, not yet through the window, is named.
	setPod(t, healthy, keepsStopping(2, time.Second))
	reconcileOnce(t, r, a)
	says(t, a, assaydv1alpha1.CondReady, metav1.ConditionTrue, "Available", stopSentence(rev, a.Spec.Runtime.Image))
}

func TestAnAgentDoesNotReadAnotherAgentsPods(t *testing.T) {
	ns := newNamespace(t)
	a := mustCreateAgent(t, ns, "whymine", nil)
	r := newReconciler(true)
	settle(t, r, a)
	rev := revision.MustHash(a.Spec)
	for name, edit := range map[string]func(*corev1.Pod){
		"other-name": func(p *corev1.Pod) { p.Labels[controller.LabelAgent] = "another" },
		"other-uid":  func(p *corev1.Pod) { p.Labels[controller.LabelAgentUID] = "an-earlier-agent-of-this-name" },
		"other-rev":  func(p *corev1.Pod) { p.Labels[controller.LabelRevision] = "0000000000000000" },
		"other-container": func(p *corev1.Pod) {
			p.Spec.Containers[0].Name = "sidecar"
		},
	} {
		state := pullFails
		if name == "other-container" {
			state = func(c *corev1.ContainerStatus) { pullFails(c); c.Name = "sidecar" }
		}
		podOf(t, a, rev, name, state, edit)
	}
	reconcileOnce(t, r, a)
	saysNoCause(t, a, assaydv1alpha1.CondReady, metav1.ConditionFalse, "WorkloadNotAvailable")
	podOf(t, a, rev, "mine", pullFails, nil)
	reconcileOnce(t, r, a)
	says(t, a, assaydv1alpha1.CondReady, metav1.ConditionFalse, "WorkloadNotAvailable",
		pullSentence(rev, a.Spec.Runtime.Image))
}

// podCauseManager runs the Agent controller with the Pod cache the binary
// builds, scoped to this test's namespaces.
func podCauseManager(t *testing.T) manager.Manager {
	t.Helper()
	opts := testCache(t)
	opts.ByObject = map[client.Object]cache.ByObject{&corev1.Pod{}: controller.PodCache()}
	mgr, err := ctrl.NewManager(cfg, ctrl.Options{
		Scheme: scheme, Metrics: metricsserver.Options{BindAddress: "0"}, HealthProbeBindAddress: "0",
		Controller: ctrlconfig.Controller{SkipNameValidation: ptrTo(true)}, Cache: opts,
	})
	if err != nil {
		t.Fatalf("build manager: %v", err)
	}
	r, err := controller.NewAgentReconciler(mgr.GetClient(), mgr.GetAPIReader(), mgr.GetScheme(),
		operatorNamespace, func() bool { return false }, labelAuthorityPresent,
		controller.InjectedEnvConfig{}, controller.GatewayConfig{})
	if err != nil {
		t.Fatalf("build reconciler: %v", err)
	}
	r.CardFetchTimeout = 100 * time.Millisecond
	if err := r.SetupWithManager(mgr); err != nil {
		t.Fatalf("SetupWithManager: %v", err)
	}
	t.Cleanup(startStoppable(t, mgr))
	return mgr
}

// Nothing changes but the Pod, so only the Pod watch can bring the pass that
// names the cause, and the one that takes it off when the Pod goes away.
func TestThePodWatchBringsTheCauseAndTakesItAway(t *testing.T) {
	ns := newNamespace(t)
	podCauseManager(t)
	a := mustCreateAgent(t, ns, "whywatch", nil)
	rev := revision.MustHash(a.Spec)
	ready := func() string {
		c := condition(liveAgent(t, a), assaydv1alpha1.CondReady)
		if c == nil {
			return ""
		}
		return c.Reason + ": " + c.Message
	}
	eventually(t, "the first revision to be reported as not available", func() bool {
		return strings.HasPrefix(ready(), "WorkloadNotAvailable")
	})
	a = liveAgent(t, a)
	pod := podOf(t, a, rev, "watched", pullFails, nil)
	eventually(t, "the cause", func() bool { return strings.HasSuffix(ready(), pullSentence(rev, a.Spec.Runtime.Image)) })
	setPod(t, pod, keepsStopping(1, time.Second))
	eventually(t, "the next cause", func() bool { return strings.HasSuffix(ready(), stopSentence(rev, a.Spec.Runtime.Image)) })
	removePod(t, pod)
	eventually(t, "the cause to go with the Pod", func() bool {
		return strings.HasPrefix(ready(), "WorkloadNotAvailable") && !strings.Contains(ready(), anySentence)
	})
}

// The API server sends the operator only Pods with the label, and what is kept
// of each holds no environment value and no error text.
func TestThePodCacheHoldsOnlyLabelledPodsAndNoErrorText(t *testing.T) {
	ns := newNamespace(t)
	provisionRunNamespace(t, ns)
	mgr := podCauseManager(t)
	a := &assaydv1alpha1.Agent{ObjectMeta: metav1.ObjectMeta{Name: "nobody", Namespace: ns, UID: "a-uid"}}
	podOf(t, a, "0123456789abcdef", "unlabelled", pullFails, func(p *corev1.Pod) { p.Labels = nil })
	podOf(t, a, "0123456789abcdef", "labelled", pullFails, func(p *corev1.Pod) {
		p.Annotations = map[string]string{"a": "value-in-an-annotation"}
	})
	var got corev1.Pod
	eventually(t, "the labelled Pod's state in the cache", func() bool {
		err := mgr.GetClient().Get(context.Background(), types.NamespacedName{Namespace: runNS(ns), Name: "labelled"}, &got)
		return err == nil && len(got.Status.ContainerStatuses) == 1
	})
	var all corev1.PodList
	if err := mgr.GetClient().List(context.Background(), &all, client.InNamespace(runNS(ns))); err != nil {
		t.Fatal(err)
	}
	if len(all.Items) != 1 || all.Items[0].Name != "labelled" {
		t.Errorf("the cache holds %d Pods, want only the labelled one", len(all.Items))
	}
	if w := got.Status.ContainerStatuses[0].State.Waiting; w == nil || w.Reason != "ImagePullBackOff" {
		t.Errorf("the cached Pod lost its reason: %+v", got.Status.ContainerStatuses[0])
	}
	stored := fmt.Sprintf("%+v", got)
	for _, not := range []string{"raw-error-text", "value-in-the-pod-spec", "value-in-an-annotation", podImage} {
		if strings.Contains(stored, not) {
			t.Errorf("the cached Pod holds %q", not)
		}
	}
}

// dropWindow makes a Deployment look as v0.10.0 left it, and returns it.
func dropWindow(t *testing.T, a *assaydv1alpha1.Agent, rev string) *appsv1.Deployment {
	t.Helper()
	d := deploymentOf(t, a, rev)
	if d.Spec.MinReadySeconds != windowSeconds {
		t.Fatalf("the Deployment of %s was made with minReadySeconds %d, want %d", rev, d.Spec.MinReadySeconds, windowSeconds)
	}
	d.Spec.MinReadySeconds = 0
	if err := k8s.Update(context.Background(), d); err != nil {
		t.Fatal(err)
	}
	d.Status.ObservedGeneration = d.Generation
	if err := k8s.Status().Update(context.Background(), d); err != nil {
		t.Fatal(err)
	}
	return d
}

func TestEveryRevisionDeploymentGainsTheWindowAndNoPodRestarts(t *testing.T) {
	for _, pinned := range []bool{false, true} {
		t.Run(fmt.Sprintf("pinned=%t", pinned), func(t *testing.T) {
			g := newRollbackTarget(t, fmt.Sprintf("window%t", pinned), targetOpts{})
			if pinned {
				pinTo(t, g.a, g.dA())
				g.pass(t)
				g.pass(t)
				g.serving(t, g.dA())
			}
			revs := []string{g.revA(), g.revB, revisionOf(t, g.ns, liveAgent(t, g.a).Spec)}
			before := map[string]*appsv1.Deployment{}
			for _, rev := range revs {
				before[rev] = dropWindow(t, g.a, rev)
			}
			g.pass(t)
			for _, rev := range revs {
				got := deploymentOf(t, g.a, rev)
				if got.Spec.MinReadySeconds != windowSeconds {
					t.Errorf("the Deployment of %s has minReadySeconds %d, want %d", rev, got.Spec.MinReadySeconds, windowSeconds)
				}
				if !reflect.DeepEqual(got.Spec.Template, before[rev].Spec.Template) {
					t.Errorf("the Pod template of %s changed with the window, so its Pods restart", rev)
				}
			}
			// A write that changes nothing leaves no trace on the object, so the
			// request itself is looked for.
			asked := &refuseDeploymentUpdate{Client: k8s, at: client.ObjectKeyFromObject(before[g.revA()])}
			g.r.Client = asked
			g.pass(t)
			if asked.refused {
				t.Error("a pass over a Deployment that has the window wrote it again")
			}
		})
	}
}

// A refused window write must not take Ready from a healthy Agent on upgrade,
// nor refuse a rollback.
func TestARefusedWindowWriteDoesNotStopThePass(t *testing.T) {
	t.Run("on the serving revision", func(t *testing.T) {
		a, r, rev := servingAgent(t, "refusedserving", nil)
		d := dropWindow(t, a, rev)
		refusing := &refuseDeploymentUpdate{Client: k8s, at: client.ObjectKeyFromObject(d)}
		r.Client = refusing
		// Something new to report, which only a pass that went on reports.
		setReplicas(t, a, rev, 1, 1)
		podOf(t, a, rev, "second-replica", pullFails, nil)
		reconcileOnce(t, r, a)
		if !refusing.refused {
			t.Fatal("setup: the window write was never refused")
		}
		says(t, a, assaydv1alpha1.CondReady, metav1.ConditionTrue, "Available",
			pullSentence(rev, a.Spec.Runtime.Image))
	})
	t.Run("on a retained revision that a rollback names", func(t *testing.T) {
		g := newRollbackTarget(t, "refusedretained", targetOpts{})
		d := dropWindow(t, g.a, g.revA())
		refusing := &refuseDeploymentUpdate{Client: k8s, at: client.ObjectKeyFromObject(d)}
		g.r.Client = refusing
		pinTo(t, g.a, g.dA())
		g.pass(t)
		if !refusing.refused {
			t.Fatal("setup: the window write was never refused")
		}
		g.serving(t, g.dA())
	})
}

// An operator that has just set the window reads a count the Deployment
// controller worked out before it. That count is one ready instant.
func TestACountFromBeforeTheWindowDoesNotPromote(t *testing.T) {
	a, r, first := servingAgent(t, "oldcount", nil)
	mustEdit(t, a, func(a *assaydv1alpha1.Agent) { a.Spec.Runtime.Image = imageB })
	second := revision.MustHash(liveAgent(t, a).Spec)
	reconcileOnce(t, r, a)
	dropWindow(t, a, second)
	setReplicas(t, a, second, 1, 0)
	reconcileOnce(t, r, a)
	d := deploymentOf(t, a, second)
	if d.Spec.MinReadySeconds != windowSeconds || d.Status.AvailableReplicas != 1 || d.Status.ObservedGeneration >= d.Generation {
		t.Fatalf("setup: want the window set and the old count still there: %+v", d.Status)
	}
	if got := liveAgent(t, a).Status.ActiveRevision; got != first {
		t.Fatalf("revision %s was promoted on a count from before its window", got)
	}
	reconcileOnce(t, r, a)
	if got := liveAgent(t, a).Status.ActiveRevision; got != first {
		t.Fatalf("revision %s was promoted on a count from before its window, one pass later", got)
	}
	setReplicas(t, a, second, 1, 0)
	reconcileOnce(t, r, a)
	if got := liveAgent(t, a).Status.ActiveRevision; got != second {
		t.Errorf("active is %s once the count is about the window, want %s", got, second)
	}
}

// The desired workload can be found by its name and validated by its UID and
// digest even when its metadata label no longer selects it in ownedWorkloads.
// No template or stamp drift is present to trigger an ordinary converge.
func TestACandidateFoundByNameAloneWaitsForTheWindow(t *testing.T) {
	for _, tc := range []struct {
		name, label string
		refused     bool
	}{
		{"without-agent", controller.LabelAgent, false},
		{"without-revision", controller.LabelRevision, false},
		{"refused", controller.LabelAgent, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a, r, first := servingAgent(t, "windowname-"+tc.name, nil)
			mustEdit(t, a, func(a *assaydv1alpha1.Agent) { a.Spec.Runtime.Image = imageB })
			second := revision.MustHash(liveAgent(t, a).Spec)
			reconcileOnce(t, r, a)
			d := dropWindow(t, a, second)
			delete(d.Labels, tc.label)
			if err := k8s.Update(context.Background(), d); err != nil {
				t.Fatal(err)
			}
			setReplicas(t, a, second, 1, 0)
			before := deploymentOf(t, a, second)
			var refusing *refuseDeploymentUpdate
			if tc.refused {
				refusing = &refuseDeploymentUpdate{Client: k8s, at: client.ObjectKeyFromObject(before)}
				r.Client = refusing
			}
			reconcileOnce(t, r, a)
			after := deploymentOf(t, a, second)
			if !reflect.DeepEqual(after.Spec.Template, before.Spec.Template) || after.Labels[tc.label] != "" {
				t.Error("the window-only write changed the Pod template or repaired the missing metadata label")
			}
			if tc.refused {
				if !refusing.refused {
					t.Fatal("the window write was never attempted")
				}
				if after.Spec.MinReadySeconds != 0 {
					t.Fatalf("setup: refused write unexpectedly set the window: %d", after.Spec.MinReadySeconds)
				}
				if got := liveAgent(t, a).Status.ActiveRevision; got != second {
					t.Fatalf("a refused window-only write held the candidate: active %s, want %s", got, second)
				}
				saysNoCause(t, a, assaydv1alpha1.CondReady, metav1.ConditionTrue, "Available")
				return
			}
			if got := liveAgent(t, a).Status.ActiveRevision; got != first {
				t.Fatalf("revision %s was promoted on a count from before its window", got)
			}
			if after.Spec.MinReadySeconds != windowSeconds || after.Status.AvailableReplicas != 1 ||
				after.Status.ObservedGeneration >= after.Generation {
				t.Fatalf("want the window set with the pre-window count still there: window %d, status %+v, generation %d",
					after.Spec.MinReadySeconds, after.Status, after.Generation)
			}
			reconcileOnce(t, r, a)
			if got := liveAgent(t, a).Status.ActiveRevision; got != first {
				t.Fatalf("revision %s was promoted on a count from before its window, one pass later", got)
			}
			setReplicas(t, a, second, 1, 0)
			reconcileOnce(t, r, a)
			if got := liveAgent(t, a).Status.ActiveRevision; got != second {
				t.Errorf("active is %s once the count is about the window, want %s", got, second)
			}
		})
	}
}

// A refused update is an exception only for that same Deployment in that
// generation, not another revision or a live object that changed since.
func TestARefusedWindowWriteIsEvidenceOnlyForItsOwnDeployment(t *testing.T) {
	for _, tc := range []struct {
		name                 string
		refuseOther, promote bool
		answer               func(*appsv1.Deployment)
	}{
		{name: "same", promote: true},
		{name: "different-object", answer: func(d *appsv1.Deployment) { d.UID = "another-deployment" }},
		{name: "different-generation", answer: func(d *appsv1.Deployment) {
			d.Generation++
			d.Status.ObservedGeneration = d.Generation
		}},
		{name: "another-revision", refuseOther: true, answer: func(d *appsv1.Deployment) {
			d.Spec.MinReadySeconds = 0
			d.Generation++
			d.Status.ObservedGeneration = d.Generation
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a, r, first := servingAgent(t, "windowrefusal-"+tc.name, nil)
			mustEdit(t, a, func(a *assaydv1alpha1.Agent) { a.Spec.Runtime.Image = imageB })
			second := revision.MustHash(liveAgent(t, a).Spec)
			reconcileOnce(t, r, a)
			refusedRev := second
			if tc.refuseOther {
				refusedRev = first
			}
			d := dropWindow(t, a, refusedRev)
			setReplicas(t, a, second, 1, 0)
			refusing := &refuseDeploymentUpdate{Client: k8s, at: client.ObjectKeyFromObject(d)}
			r.Client = refusing
			live := &liveDeployment{Client: k8s, at: client.ObjectKeyFromObject(deploymentOf(t, a, second)),
				answer: func(d *appsv1.Deployment) error {
					if tc.answer != nil {
						tc.answer(d)
					}
					return nil
				}}
			r.Reader = live
			res, err := r.Reconcile(context.Background(), ctrl.Request{NamespacedName: client.ObjectKeyFromObject(a)})
			if err != nil || !refusing.refused || !live.asked {
				t.Fatalf("setup: err=%v, refused=%t, asked=%t", err, refusing.refused, live.asked)
			}
			want := first
			if tc.promote {
				want = second
			} else if res.RequeueAfter <= 0 {
				t.Error("the held candidate has no retry to repair its missing window")
			}
			if got := liveAgent(t, a).Status.ActiveRevision; got != want {
				t.Errorf("active is %s, want %s", got, want)
			}
		})
	}
}

// Simulate an admission mutation that accepts a window-only update but
// rewrites the field back to its old value.
type eraseWindowUpdate struct {
	client.Client
	at     client.ObjectKey
	erased bool
}

func (c *eraseWindowUpdate) Update(ctx context.Context, obj client.Object, opts ...client.UpdateOption) error {
	if d, ok := obj.(*appsv1.Deployment); ok && client.ObjectKeyFromObject(d) == c.at && d.Spec.MinReadySeconds == windowSeconds {
		c.erased = true
		d.Spec.MinReadySeconds = 0
	}
	return c.Client.Update(ctx, obj, opts...)
}

func TestAnAcceptedWindowWriteThatAdmissionErasesDoesNotPromote(t *testing.T) {
	a, r, first := servingAgent(t, "erasedwindow", nil)
	mustEdit(t, a, func(a *assaydv1alpha1.Agent) { a.Spec.Runtime.Image = imageB })
	second := revision.MustHash(liveAgent(t, a).Spec)
	reconcileOnce(t, r, a)
	d := dropWindow(t, a, second)
	// A prior pass's refusal cannot justify this pass's accepted-but-erased
	// write. No replicas are available in the prior pass, so it cannot promote.
	refusing := &refuseDeploymentUpdate{Client: k8s, at: client.ObjectKeyFromObject(d)}
	r.Client = refusing
	reconcileOnce(t, r, a)
	if !refusing.refused || liveAgent(t, a).Status.ActiveRevision != first {
		t.Fatal("setup: the preceding refusal was not exercised while the candidate was unavailable")
	}
	setReplicas(t, a, second, 1, 0)
	erasing := &eraseWindowUpdate{Client: k8s, at: client.ObjectKeyFromObject(d)}
	r.Client = erasing
	res, err := r.Reconcile(context.Background(), ctrl.Request{NamespacedName: client.ObjectKeyFromObject(a)})
	if err != nil || !erasing.erased {
		t.Fatalf("setup: accepted but erased window write not exercised: err=%v, erased=%t", err, erasing.erased)
	}
	if got := liveAgent(t, a).Status.ActiveRevision; got != first {
		t.Fatalf("revision %s promoted after an accepted write erased its window", got)
	}
	if res.RequeueAfter <= 0 {
		t.Error("the held candidate has no retry to repair its missing window")
	}
	r.Client = k8s
	reconcileOnce(t, r, a)
	if got := liveAgent(t, a).Status.ActiveRevision; got != first {
		t.Fatalf("revision %s promoted before a count about its repaired window", got)
	}
	setReplicas(t, a, second, 1, 0)
	reconcileOnce(t, r, a)
	if got := liveAgent(t, a).Status.ActiveRevision; got != second {
		t.Errorf("active is %s after a count about its repaired window, want %s", got, second)
	}
}

// A stale discovery list may still name a Deployment that the desired
// convergence path reads by name, or the convergence path may repair its
// template. In either case an accepted later write supersedes the refusal.
type refuseThenEraseWindow struct {
	client.Client
	before     *appsv1.Deployment
	staleLabel string
	writes     int
}

func (c *refuseThenEraseWindow) List(ctx context.Context, list client.ObjectList, opts ...client.ListOption) error {
	if err := c.Client.List(ctx, list, opts...); err != nil {
		return err
	}
	if ds, ok := list.(*appsv1.DeploymentList); ok && c.staleLabel != "" {
		// A cached list that still has the old discovery label; Get sees
		// the current object without it.
		d := c.before.DeepCopy()
		d.Labels[controller.LabelAgent] = c.staleLabel
		ds.Items = append(ds.Items, *d)
	}
	return nil
}

func (c *refuseThenEraseWindow) Update(ctx context.Context, obj client.Object, opts ...client.UpdateOption) error {
	if d, ok := obj.(*appsv1.Deployment); ok && d.UID == c.before.UID && d.Spec.MinReadySeconds == windowSeconds {
		c.writes++
		if c.writes == 1 {
			return apierrors.NewForbidden(schema.GroupResource{Group: "apps", Resource: "deployments"}, d.Name, fmt.Errorf("window write refused"))
		}
		// Admission now accepts the request but leaves the old spec intact.
		d.Spec = *c.before.Spec.DeepCopy()
	}
	return c.Client.Update(ctx, obj, opts...)
}

func TestALaterWindowWriteSupersedesAnEarlierRefusal(t *testing.T) {
	for _, drift := range []string{"discovery-label", "template"} {
		t.Run(drift, func(t *testing.T) {
			a, r, first := servingAgent(t, "windowlater-"+drift, nil)
			mustEdit(t, a, func(a *assaydv1alpha1.Agent) { a.Spec.Runtime.Image = imageB })
			second := revision.MustHash(liveAgent(t, a).Spec)
			reconcileOnce(t, r, a)
			d := dropWindow(t, a, second)
			staleLabel := ""
			if drift == "discovery-label" {
				staleLabel = a.Name
				delete(d.Labels, controller.LabelAgent)
			} else {
				d.Spec.Template.Spec.Containers[0].Image = a.Spec.Runtime.Image
			}
			if err := k8s.Update(context.Background(), d); err != nil {
				t.Fatal(err)
			}
			setReplicas(t, a, second, 1, 0)
			before := deploymentOf(t, a, second)
			c := &refuseThenEraseWindow{Client: k8s, before: before, staleLabel: staleLabel}
			r.Client = c
			res, err := r.Reconcile(context.Background(), ctrl.Request{NamespacedName: client.ObjectKeyFromObject(a)})
			if err != nil || c.writes != 2 {
				t.Fatalf("setup: expected refusal then accepted write, err=%v, writes=%d", err, c.writes)
			}
			after := deploymentOf(t, a, second)
			if after.Spec.MinReadySeconds != 0 || after.Generation != before.Generation {
				t.Fatalf("setup: accepted write should leave the same windowless generation, got window=%d generation=%d want generation=%d",
					after.Spec.MinReadySeconds, after.Generation, before.Generation)
			}
			if got := liveAgent(t, a).Status.ActiveRevision; got != first {
				t.Fatalf("revision %s was promoted on a refusal superseded by a later accepted write", got)
			}
			if res.RequeueAfter <= 0 {
				t.Error("the held candidate has no retry")
			}
		})
	}
}
