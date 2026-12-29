// SPDX-FileCopyrightText: 2026 Quinyte
// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"context"
	"encoding/json"
	"strconv"
	"strings"
	"testing"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/event"

	assaydv1alpha1 "github.com/Quinyte/assayd/api/v1alpha1"
)

// The causes of design 02 A94, one Pod at a time. test/envtest/podcause_test.go
// has the statuses they end up in, and test/e2e/podcause_test.go the kubelet
// that really reports them.

var podClock = time.Date(2026, 12, 28, 12, 0, 0, 0, time.UTC)

func ago(d time.Duration) metav1.Time { return metav1.NewTime(podClock.Add(-d)) }

// podAt reads one state in the short form of the research page's log:
// "state:reason|the last termination's reason|restart count". A run in it began
// 3 seconds ago, and a finished one lasted 3 seconds.
func podAt(t *testing.T, s string) *corev1.Pod {
	t.Helper()
	f := strings.Split(s, "|")
	if len(f) != 3 {
		t.Fatalf("state %q does not have three parts", s)
	}
	restarts, err := strconv.Atoi(f[2])
	if err != nil {
		t.Fatalf("state %q: %v", s, err)
	}
	ended := func(reason string) *corev1.ContainerStateTerminated {
		return &corev1.ContainerStateTerminated{Reason: reason, StartedAt: ago(8 * time.Second), FinishedAt: ago(5 * time.Second)}
	}
	c := corev1.ContainerStatus{Name: agentContainer, RestartCount: int32(restarts)}
	state, reason, _ := strings.Cut(f[0], ":")
	switch state {
	case "waiting":
		c.State.Waiting = &corev1.ContainerStateWaiting{Reason: reason}
	case "running":
		c.State.Running = &corev1.ContainerStateRunning{StartedAt: ago(3 * time.Second)}
	case "terminated":
		c.State.Terminated = ended(reason)
	default:
		t.Fatalf("state %q is not a container state", s)
	}
	if f[1] != "-" {
		c.LastTerminationState.Terminated = ended(f[1])
	}
	return &corev1.Pod{Status: corev1.PodStatus{Phase: corev1.PodRunning, ContainerStatuses: []corev1.ContainerStatus{c}}}
}

func TestEachPodStateGivesTheSentenceOfTheTable(t *testing.T) {
	const image = "registry.example/a@sha256:1"
	const pull, create = "the image " + image + " cannot be pulled ", "the container of the image " + image + " cannot be created "
	const stopped = "the container of the image " + image + " has stopped more than once"
	for _, c := range []struct{ state, want string }{
		{"waiting:ErrImagePull|-|0", pull + "(ImagePullBackOff)"},
		{"waiting:ImagePullBackOff|-|0", pull + "(ImagePullBackOff)"},
		{"waiting:RegistryUnavailable|-|0", pull + "(ImagePullBackOff)"},
		{"waiting:SignatureValidationFailed|-|0", pull + "(ImagePullBackOff)"},
		{"waiting:InvalidImageName|-|0", pull + "(InvalidImageName)"},
		{"waiting:ImageInspectError|-|0", pull + "(ImageInspectError)"},
		{"waiting:CreateContainerConfigError|-|0", create + "(CreateContainerConfigError)"},
		{"waiting:CreateContainerError|-|0", create + "(CreateContainerError)"},

		{"waiting:CrashLoopBackOff|Error|1", stopped + ", the last time with the reason Error"},
		{"waiting:CrashLoopBackOff|OOMKilled|1", stopped + ", the last time with the reason OOMKilled"},
		{"waiting:CrashLoopBackOff|Completed|1", stopped + ", the last time with the reason Completed"},
		{"waiting:RunContainerError|StartError|1", stopped + ", the last time with the reason StartError"},
		{"waiting:CrashLoopBackOff|ContainerCannotRun|1", stopped + ", the last time with the reason ContainerCannotRun"},
		// The end that is reported now is later than the one before it.
		{"terminated:OOMKilled|Error|1", stopped + ", the last time with the reason OOMKilled"},
		// Words from outside the table are not repeated.
		{"waiting:CrashLoopBackOff|DeadlineExceeded|1", stopped},
		{"running:|-|2", stopped},
		{"waiting:SomethingNew|-|0", ""},
		{"waiting:ContainerCreating|-|0", ""},
		{"waiting:PodInitializing|-|0", ""},

		// One stop is not a container that keeps stopping.
		{"running:|-|0", ""},
		{"terminated:Error|-|0", ""},
		{"waiting:CrashLoopBackOff|Error|0", ""},
		{"running:|Error|1", ""},
		{"running:|Error|2", stopped + ", the last time with the reason Error"},
	} {
		if got := faultOf(podAt(t, c.state), podClock).sentence(image); got != c.want {
			t.Errorf("%s gives %q, want %q", c.state, got, c.want)
		}
	}
	if got := faultOf(&corev1.Pod{}, podClock); got != (podFault{}) {
		t.Errorf("a Pod with no container status gives %+v", got)
	}
}

// The states a kubelet went through, in order, from section A of
// docs/research/pod-start-failures-2026-12.log. Each fault is one change of the
// answer, however long it lasts, because each change can write a status.
func TestARecordedFailureChangesTheAnswerOnce(t *testing.T) {
	loop := func(reason string) []string {
		return []string{"waiting:ContainerCreating|-|0", "running:|-|0", "terminated:" + reason + "|-|0",
			"running:|" + reason + "|1", "terminated:" + reason + "|" + reason + "|1", "waiting:CrashLoopBackOff|" + reason + "|1",
			"running:|" + reason + "|2", "terminated:" + reason + "|" + reason + "|2", "waiting:CrashLoopBackOff|" + reason + "|2",
			"running:|" + reason + "|3", "terminated:" + reason + "|" + reason + "|3", "waiting:CrashLoopBackOff|" + reason + "|3"}
	}
	for name, c := range map[string]struct {
		states []string
		want   podFault
	}{
		"image does not exist": {[]string{"waiting:ContainerCreating|-|0", "waiting:ErrImagePull|-|0", "waiting:ImagePullBackOff|-|0",
			"waiting:ErrImagePull|-|0", "waiting:ImagePullBackOff|-|0", "waiting:ErrImagePull|-|0"},
			podFault{kind: pullFault, reason: "ImagePullBackOff"}},
		"exit code 3":       {loop("Error"), podFault{kind: stopFault, reason: "Error"}},
		"exit code 0":       {loop("Completed"), podFault{kind: stopFault, reason: "Completed"}},
		"over memory limit": {loop("OOMKilled"), podFault{kind: stopFault, reason: "OOMKilled"}},
		"command not in the image": {[]string{"waiting:ContainerCreating|-|0", "waiting:RunContainerError|StartError|0",
			"waiting:RunContainerError|StartError|1", "waiting:CrashLoopBackOff|StartError|1", "waiting:RunContainerError|StartError|2",
			"waiting:CrashLoopBackOff|StartError|2", "waiting:RunContainerError|StartError|3"},
			podFault{kind: stopFault, reason: "StartError"}},
		"image runs as root": {[]string{"waiting:ContainerCreating|-|0", "waiting:CreateContainerConfigError|-|0"},
			podFault{kind: createFault, reason: "CreateContainerConfigError"}},
		// Not recorded: each restart pulls the image and makes the container
		// again, and either can fail between two stops.
		"stops while the registry fails too": {append(loop("Error"), "waiting:ErrImagePull|Error|3", "waiting:ImagePullBackOff|Error|3",
			"waiting:CreateContainerError|Error|3", "running:|Error|4", "terminated:Error|Error|4", "waiting:CrashLoopBackOff|Error|4"),
			podFault{kind: stopFault, reason: "Error"}},
	} {
		t.Run(name, func(t *testing.T) {
			var cur podFault
			changes := 0
			wakes := podFaultChanged()
			var before *corev1.Pod
			woken := 0
			for _, s := range c.states {
				if got := faultOf(podAt(t, s), podClock); got != cur {
					cur = got
					changes++
				}
				// The filter reads the real clock, so its Pods run from now.
				after := podAt(t, s)
				if run := after.Status.ContainerStatuses[0].State.Running; run != nil {
					run.StartedAt = metav1.Now()
				}
				if before != nil && wakes.Update(event.UpdateEvent{ObjectOld: before, ObjectNew: after}) {
					woken++
				}
				before = after
			}
			if changes != 1 || cur != c.want {
				t.Errorf("the answer changed %d times and ended as %+v; want one change, to %+v", changes, cur, c.want)
			}
			if woken != 1 {
				t.Errorf("the watch woke the Agent %d times over %d Pod events; want once", woken, len(c.states))
			}
		})
	}
}

func TestAContainerThatHasRunForTheWindowHasNoFault(t *testing.T) {
	pod := podAt(t, "running:|Error|2")
	run := pod.Status.ContainerStatuses[0].State.Running
	run.StartedAt = ago(startWindow)
	if got := faultOf(pod, podClock); got != (podFault{}) {
		t.Errorf("a container that restarted long ago and has run for %s gives %+v, so a healthy Pod "+
			"would be blamed for another one", startWindow, got)
	}
	run.StartedAt = ago(startWindow - time.Second)
	if got := faultOf(pod, podClock); got.kind != stopFault {
		t.Errorf("a container that is still inside the window gives %+v, want the stop", got)
	}
}

// A replica whose container stops after long runs counts as available between
// the stops, so a serving revision says nothing of it.
func TestALongRunIsTheOneThatLastedForTheWindow(t *testing.T) {
	for _, c := range []struct {
		name  string
		start metav1.Time
		want  bool
	}{
		{"9 seconds", ago(5*time.Second + startWindow - time.Second), false},
		{"10 seconds", ago(5*time.Second + startWindow), true},
		{"never ran, no start time", metav1.Time{}, false},
		{"never ran, the epoch", metav1.Unix(0, 0), false},
	} {
		pod := podAt(t, "waiting:CrashLoopBackOff|StartError|2")
		pod.Status.ContainerStatuses[0].LastTerminationState.Terminated.StartedAt = c.start
		if got := faultOf(pod, podClock); got.kind != stopFault || got.longRun != c.want {
			t.Errorf("%s: %+v, want longRun=%v", c.name, got, c.want)
		}
	}
}

func TestAPodThatIsOverGivesNoCause(t *testing.T) {
	for name, over := range map[string]func(*corev1.Pod){
		"deleted":   func(p *corev1.Pod) { n := metav1.Now(); p.DeletionTimestamp = &n },
		"failed":    func(p *corev1.Pod) { p.Status.Phase = corev1.PodFailed },
		"succeeded": func(p *corev1.Pod) { p.Status.Phase = corev1.PodSucceeded },
	} {
		pod := podAt(t, "waiting:ImagePullBackOff|-|0")
		over(pod)
		if got := faultOf(pod, podClock); got != (podFault{}) {
			t.Errorf("a %s Pod gives %+v", name, got)
		}
	}
}

func TestOnlyTheAgentContainerIsRead(t *testing.T) {
	pod := podAt(t, "waiting:ImagePullBackOff|-|0")
	pod.Status.ContainerStatuses[0].Name = "injected-sidecar"
	if got := faultOf(pod, podClock); got != (podFault{}) {
		t.Errorf("a container that is not the agent's gives %+v, and the sentence would blame the agent's image", got)
	}
}

func TestTheWatchPassesOnlyAChangedCauseOrAGonePod(t *testing.T) {
	wakes := podFaultChanged()
	waiting := podAt(t, "waiting:ImagePullBackOff|-|0")
	creating := podAt(t, "waiting:ContainerCreating|-|0")
	for _, c := range []struct {
		name      string
		got, want bool
	}{
		{"a new Pod with no fault", wakes.Create(event.CreateEvent{Object: creating}), false},
		{"a Pod already at fault when the operator starts", wakes.Create(event.CreateEvent{Object: waiting}), true},
		{"a fault that begins", wakes.Update(event.UpdateEvent{ObjectOld: creating, ObjectNew: waiting}), true},
		{"a fault that ends", wakes.Update(event.UpdateEvent{ObjectOld: waiting, ObjectNew: creating}), true},
		{"the same fault", wakes.Update(event.UpdateEvent{ObjectOld: waiting, ObjectNew: waiting}), false},
		{"another restart", wakes.Update(event.UpdateEvent{ObjectOld: podAt(t, "waiting:CrashLoopBackOff|Error|4"),
			ObjectNew: podAt(t, "waiting:CrashLoopBackOff|Error|5")}), false},
		{"a Pod that went away", wakes.Delete(event.DeleteEvent{Object: creating}), true},
	} {
		if c.got != c.want {
			t.Errorf("%s: passed on = %v, want %v", c.name, c.got, c.want)
		}
	}
}

// What the cache stores. A raw error text or a value from the spec that is not
// stored cannot reach a status, whatever a later change here does.
func TestAStoredPodHoldsOnlyWhatACauseIsReadFrom(t *testing.T) {
	const secret = "do-not-store"
	ended := corev1.ContainerStateTerminated{Reason: "Error", Message: secret, ExitCode: 3, ContainerID: secret,
		StartedAt: ago(8 * time.Second), FinishedAt: ago(5 * time.Second)}
	in := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: "p", Namespace: "n", Labels: map[string]string{LabelAgentUID: "u"},
			Annotations:     map[string]string{"a": secret},
			OwnerReferences: []metav1.OwnerReference{{Name: secret}},
			ManagedFields:   []metav1.ManagedFieldsEntry{{Manager: secret}}},
		Spec: corev1.PodSpec{NodeName: secret, Containers: []corev1.Container{{Name: agentContainer, Image: secret,
			Env: []corev1.EnvVar{{Name: "TOKEN", Value: secret}}}}},
		Status: corev1.PodStatus{Phase: corev1.PodPending, Message: secret, Reason: secret, PodIP: secret, HostIP: secret,
			Conditions:            []corev1.PodCondition{{Message: secret}},
			InitContainerStatuses: []corev1.ContainerStatus{{Name: secret}},
			ContainerStatuses: []corev1.ContainerStatus{
				{Name: "injected-sidecar", Image: secret},
				{Name: agentContainer, Image: secret, ImageID: secret, RestartCount: 4,
					State:                corev1.ContainerState{Waiting: &corev1.ContainerStateWaiting{Reason: "ErrImagePull", Message: secret}},
					LastTerminationState: corev1.ContainerState{Terminated: &ended}},
			}},
	}
	out, err := PodCache().Transform(in.DeepCopy())
	if err != nil {
		t.Fatal(err)
	}
	raw, err := json.Marshal(out)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(raw), secret) || strings.Contains(string(raw), "injected-sidecar") {
		t.Errorf("the stored Pod holds more than a cause is read from: %s", raw)
	}
	pod := out.(*corev1.Pod)
	if pod.Labels[LabelAgentUID] != "u" || pod.Status.Phase != corev1.PodPending {
		t.Errorf("the stored Pod lost its labels or its phase: %s", raw)
	}
	if got, want := faultOf(pod, podClock), faultOf(in, podClock); got != want || got.kind != stopFault {
		t.Errorf("the stored Pod gives %+v and the whole one %+v; want the same stop", got, want)
	}
	for _, s := range []string{"running:|Error|3", "terminated:OOMKilled|-|1"} {
		whole := podAt(t, s)
		want := faultOf(whole, podClock)
		out, err := PodCache().Transform(whole)
		if err != nil {
			t.Fatal(err)
		}
		if got := faultOf(out.(*corev1.Pod), podClock); got != want || got.kind != stopFault {
			t.Errorf("%s: the stored Pod gives %+v and the whole one %+v; want the same stop", s, got, want)
		}
	}
	// The informer hands a deletion's tombstone to the same function.
	if out, err := PodCache().Transform("not a Pod"); err != nil || out != "not a Pod" {
		t.Errorf("something that is not a Pod came back as %v, %v", out, err)
	}
}

func TestOnlyAnAgentsPodsAreAskedFor(t *testing.T) {
	sel := PodCache().Label
	if sel == nil || !sel.Matches(labels.Set{LabelAgentUID: "any"}) || sel.Matches(labels.Set{"app": "database"}) {
		t.Errorf("the Pod informer's selector is %v; it must hold it to Pods that carry %s", sel, LabelAgentUID)
	}
}

// The order in which Pods are listed is random. The sentence must not follow it.
func TestTheSameCauseIsNamedWhateverTheOrder(t *testing.T) {
	const image = "registry.example/a@sha256:1"
	agent := &assaydv1alpha1.Agent{ObjectMeta: metav1.ObjectMeta{Name: "a", Namespace: "src", UID: "u"}}
	marks := map[string]string{LabelAgent: "a", LabelRevision: "r1", LabelAgentUID: "u"}
	sch := runtime.NewScheme()
	for _, add := range []func(*runtime.Scheme) error{corev1.AddToScheme, appsv1.AddToScheme} {
		if err := add(sch); err != nil {
			t.Fatal(err)
		}
	}
	for _, c := range []struct{ name, first, second, want string }{
		{"pull before create", "waiting:ErrImagePull|-|0", "waiting:CreateContainerError|-|0", "cannot be pulled (ImagePullBackOff)"},
		{"pull before stop", "waiting:ErrImagePull|-|0", "waiting:CrashLoopBackOff|Error|3", "cannot be pulled (ImagePullBackOff)"},
		{"create before stop", "waiting:CreateContainerError|-|0", "waiting:CrashLoopBackOff|Error|3", "cannot be created (CreateContainerError)"},
		{"by the reason's name", "waiting:CrashLoopBackOff|Error|3", "waiting:CrashLoopBackOff|OOMKilled|3", "with the reason Error"},
		{"a Pod with no cause is passed over", "waiting:ContainerCreating|-|0", "waiting:CrashLoopBackOff|Error|3", "with the reason Error"},
	} {
		for _, states := range [][2]string{{c.first, c.second}, {c.second, c.first}} {
			// The fake client lists by name, so the names set the order.
			objs := []client.Object{&appsv1.Deployment{
				ObjectMeta: metav1.ObjectMeta{Name: WorkloadName("a", "r1"), Namespace: "run", Labels: marks},
				Spec: appsv1.DeploymentSpec{Template: corev1.PodTemplateSpec{Spec: corev1.PodSpec{
					Containers: []corev1.Container{{Name: "injected", Image: "other"}, {Name: agentContainer, Image: image}}}}}}}
			for i, s := range states {
				pod := podAt(t, s)
				pod.Name, pod.Namespace, pod.Labels = "p"+strconv.Itoa(i), "run", marks
				objs = append(objs, pod)
			}
			r := &AgentReconciler{Client: fake.NewClientBuilder().WithScheme(sch).WithObjects(objs...).WithStatusSubresource().Build()}
			got := r.startCause(context.Background(), agent, "run", "r1")
			if !strings.HasPrefix(got, ". A Pod of revision r1 reports: the ") || !strings.Contains(got, image) || !strings.HasSuffix(got, c.want) {
				t.Errorf("%s, listed as %v: %q, want it to end in %q", c.name, states, got, c.want)
			}
		}
	}
}

// A Deployment under the revision's name that is not this Agent's gives no
// image name, and so no sentence.
func TestAnotherOwnersDeploymentNamesNoImage(t *testing.T) {
	agent := &assaydv1alpha1.Agent{ObjectMeta: metav1.ObjectMeta{Name: "a", Namespace: "src", UID: "u"}}
	sch := runtime.NewScheme()
	for _, add := range []func(*runtime.Scheme) error{corev1.AddToScheme, appsv1.AddToScheme} {
		if err := add(sch); err != nil {
			t.Fatal(err)
		}
	}
	for owner, names := range map[string]bool{"u": true, "someone-else": false} {
		pod := podAt(t, "waiting:ErrImagePull|-|0")
		pod.Name, pod.Namespace = "p", "run"
		pod.Labels = map[string]string{LabelAgent: "a", LabelRevision: "r1", LabelAgentUID: "u"}
		dep := &appsv1.Deployment{
			ObjectMeta: metav1.ObjectMeta{Name: WorkloadName("a", "r1"), Namespace: "run",
				Labels: map[string]string{LabelAgent: "a", LabelRevision: "r1", LabelAgentUID: owner}},
			Spec: appsv1.DeploymentSpec{Template: corev1.PodTemplateSpec{Spec: corev1.PodSpec{
				Containers: []corev1.Container{{Name: agentContainer, Image: "registry.example/theirs"}}}}}}
		r := &AgentReconciler{Client: fake.NewClientBuilder().WithScheme(sch).WithObjects(pod, dep).WithStatusSubresource().Build()}
		if got := r.startCause(context.Background(), agent, "run", "r1"); (got != "") != names {
			t.Errorf("a Deployment of %q gives %q, want a sentence: %t", owner, got, names)
		}
	}
}

// Both conditions outlive a pass that does not set them. What is cut is only
// the sentence, and the rest of the record stays as an earlier pass left it.
func TestAStoredSentenceComesOffBothConditions(t *testing.T) {
	old := metav1.NewTime(time.Unix(1000, 0))
	stored := func(typ assaydv1alpha1.ConditionType, msg string) metav1.Condition {
		return metav1.Condition{Type: string(typ), Status: metav1.ConditionFalse, Reason: "AnyReason",
			Message: msg, ObservedGeneration: 3, LastTransitionTime: old}
	}
	for _, typ := range []assaydv1alpha1.ConditionType{assaydv1alpha1.CondReady, assaydv1alpha1.CondProgressing} {
		agent := &assaydv1alpha1.Agent{Status: assaydv1alpha1.AgentStatus{Conditions: []metav1.Condition{
			stored(typ, "revision abc has no available replicas yet"+startCauseSep+"abc reports: something")}}}
		conds := newConditionSet(4)
		seedStartCause(agent, conds)
		got := conds.merge(agent.Status.Conditions)
		if want := stored(typ, "revision abc has no available replicas yet"); len(got) != 1 || got[0] != want {
			t.Errorf("%s is %+v, want %+v", typ, got, want)
		}

		agent.Status.Conditions[0] = stored(typ, "revision abc has no available replicas yet")
		conds = newConditionSet(4)
		seedStartCause(agent, conds)
		if _, set := conds.get(typ); set {
			t.Errorf("%s holds no sentence and was asserted for the pass anyway", typ)
		}
	}
}
