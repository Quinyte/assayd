// SPDX-FileCopyrightText: 2026 Quinyte
// SPDX-License-Identifier: Apache-2.0

package e2e

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	assaydv1alpha1 "github.com/Quinyte/assayd/api/v1alpha1"
	"github.com/Quinyte/assayd/internal/controller"
	"github.com/Quinyte/assayd/internal/revision"
)

// Design 02 A94, with a real kubelet: what its unit and envtest rows feed in by
// hand, the kubelet writes here, with its own words, retries and back-off.

// podCauseMark opens the sentence that names why a revision's Pods do not
// start. No message may hold it once the cause is gone.
const podCauseMark = "A Pod of revision "

func pullCause(rev, image string) string {
	return ". A Pod of revision " + rev + " reports: the image " + image + " cannot be pulled (ImagePullBackOff)"
}

func crashCause(rev, image string) string {
	return ". A Pod of revision " + rev + " reports: the container of the image " + image +
		" has stopped more than once, the last time with the reason Error"
}

// causeAgent is an Agent that runs the responder with env beside its name.
func causeAgent(name, image string, env ...corev1.EnvVar) *assaydv1alpha1.Agent {
	return &assaydv1alpha1.Agent{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "assayd-e2e"},
		Spec: assaydv1alpha1.AgentSpec{Runtime: &assaydv1alpha1.AgentRuntime{Image: image,
			Env: append([]corev1.EnvVar{{Name: "AGENT_NAME", Value: name}}, env...)}},
	}
}

// condIs reports whether condition c of a is exactly status, reason and message.
func condIs(a *assaydv1alpha1.Agent, c assaydv1alpha1.ConditionType, status metav1.ConditionStatus, reason, message string) bool {
	got := meta.FindStatusCondition(a.Status.Conditions, string(c))
	return got != nil && got.Status == status && got.Reason == reason && got.Message == message
}

// servesClean: rev is active, Ready says so and nothing else, and no message
// names a cause.
func servesClean(rev string) func(*assaydv1alpha1.Agent) bool {
	return func(a *assaydv1alpha1.Agent) bool {
		for _, c := range a.Status.Conditions {
			if strings.Contains(c.Message, podCauseMark) {
				return false
			}
		}
		return a.Status.ObservedGeneration == a.Generation && a.Status.ActiveRevision == rev &&
			condIs(a, assaydv1alpha1.CondReady, metav1.ConditionTrue, "Available", "revision "+rev+" is serving")
	}
}

// revisionPods are the live Pods of one revision.
func revisionPods(t *testing.T, ctx context.Context, name, rev string) []corev1.Pod {
	t.Helper()
	var pods corev1.PodList
	if err := k8s.List(ctx, &pods, client.InNamespace(runNS),
		client.MatchingLabels{controller.LabelAgent: name, controller.LabelRevision: rev}); err != nil {
		t.Fatalf("list the Pods of %s, revision %s: %v", name, rev, err)
	}
	var live []corev1.Pod
	for _, p := range pods.Items {
		if p.DeletionTimestamp == nil {
			live = append(live, p)
		}
	}
	return live
}

// tries counts what the kubelet has done again for the one Pod of a revision:
// how often it started its container anew, and how often it asked for its image.
func tries(t *testing.T, ctx context.Context, name, rev string) (restarts, pulls int32) {
	t.Helper()
	pods := revisionPods(t, ctx, name, rev)
	if len(pods) != 1 || len(pods[0].Status.ContainerStatuses) != 1 {
		t.Fatalf("want one Pod with one container for %s, revision %s, got %d Pods", name, rev, len(pods))
	}
	var events corev1.EventList
	if err := k8s.List(ctx, &events, client.InNamespace(runNS)); err != nil {
		t.Fatalf("list the events in %s: %v", runNS, err)
	}
	for _, e := range events.Items {
		if e.InvolvedObject.UID == pods[0].UID && e.Reason == "Pulling" {
			pulls += max(e.Count, 1)
		}
	}
	return pods[0].Status.ContainerStatuses[0].RestartCount, pulls
}

// quietVersion waits until nothing has written the Agent for ten seconds, and
// returns that resourceVersion.
func quietVersion(t *testing.T, ctx context.Context, name string) string {
	t.Helper()
	var version string
	since := time.Now()
	waitForAgent(t, ctx, name, 2*time.Minute, "its status is no longer written", func(a *assaydv1alpha1.Agent) bool {
		if a.ResourceVersion != version {
			version, since = a.ResourceVersion, time.Now()
		}
		return time.Since(since) >= 10*time.Second
	})
	return version
}

// An image that cannot be pulled and a container that keeps stopping, each as
// an Agent's first revision and as a new revision of one that serves. The
// status names the cause and the image and nothing more, the kubelet's retries
// do not write it again, the serving revision answers every call, and the
// sentence goes once the cause does.
func TestTheStatusSaysWhyPodsDoNotStart(t *testing.T) {
	requireCluster(t)
	requireOperator(t)
	img := responderImage(t)
	gwNS, gwName := requireGateway(t)
	ctx := context.Background()
	ensureRunNamespace(t, ctx)
	ensureAPIKeys(t, ctx)

	repo, _, _ := strings.Cut(img, "@")
	missing := repo + "@sha256:" + strings.Repeat("0", 64)
	// It answers for five seconds on every start, so without the ten seconds a
	// version has to run it would count as available and take over.
	stops := corev1.EnvVar{Name: "RESPONDER_EXIT_AFTER", Value: "5s"}
	marker := func(v string) corev1.EnvVar { return corev1.EnvVar{Name: "ANSWER_MARKER", Value: v} }

	const calledProbe = "probe-podcause"
	t.Cleanup(func() {
		_ = k8s.Delete(context.Background(), &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: calledProbe, Namespace: "assayd-e2e"}})
	})
	probe := startProbePod(t, ctx, calledProbe)

	type row struct {
		name     string
		first    *assaydv1alpha1.Agent
		breakIt  func(*assaydv1alpha1.AgentSpec) // nil when the first revision is the broken one
		fix      func(*assaydv1alpha1.AgentSpec)
		cause    func(rev, image string) string
		image    string
		old, bad string // revisions; old is "" when nothing serves
	}
	rows := []*row{
		{name: "nopull-first", first: causeAgent("nopull-first", missing), cause: pullCause, image: missing,
			fix: func(s *assaydv1alpha1.AgentSpec) { s.Runtime.Image = img }},
		{name: "stops-first", first: causeAgent("stops-first", img, stops), cause: crashCause, image: img,
			fix: func(s *assaydv1alpha1.AgentSpec) { s.Runtime.Env = s.Runtime.Env[:1] }},
		{name: "nopull-next", first: causeAgent("nopull-next", img), cause: pullCause, image: missing,
			breakIt: func(s *assaydv1alpha1.AgentSpec) { s.Runtime.Image = missing },
			fix: func(s *assaydv1alpha1.AgentSpec) {
				s.Runtime.Image = img
				s.Runtime.Env = append(s.Runtime.Env, marker("fixed"))
			}},
		{name: "stops-next", first: causeAgent("stops-next", img, marker("first")), cause: crashCause, image: img,
			breakIt: func(s *assaydv1alpha1.AgentSpec) {
				s.Runtime.Env = append(s.Runtime.Env[:1:1], marker("broken"), stops)
			},
			fix: func(s *assaydv1alpha1.AgentSpec) {
				s.Runtime.Env = append(s.Runtime.Env[:1:1], marker("fixed"))
			}},
	}
	for _, r := range rows {
		createAgent(t, ctx, r.first)
		r.bad = revision.MustHash(r.first.Spec)
	}

	// The two that serve first, and one of them is called without a break.
	var calls *serialCalls
	for _, r := range rows {
		if r.breakIt == nil {
			continue
		}
		r.old = r.bad
		waitForAgent(t, ctx, r.name, 3*time.Minute, "its first revision serves", servesClean(r.old))
		if r.name == "stops-next" {
			waitForPublishedRoute(t, ctx, r.name, 3*time.Minute)
			url := fmt.Sprintf("http://%s.%s.svc.cluster.local:8080", gatewayService(t, ctx, gwNS, gwName), gwNS) + a2aSendMessage
			host := emittedHostname(t, r.name, "assayd-e2e")
			waitForMarker(t, ctx, "podcause-first", url, host, "first")
			calls = callWithoutBreak(t, ctx, probe, url, host)
		}
		r.bad = revision.MustHash(editAgent(t, ctx, r.name, r.breakIt))
	}

	// says reports whether r's status is what it must be while the cause holds.
	says := func(r *row) func(*assaydv1alpha1.Agent) bool {
		want := r.cause(r.bad, r.image)
		return func(a *assaydv1alpha1.Agent) bool {
			if r.old == "" {
				return a.Status.ActiveRevision == "" && condIs(a, assaydv1alpha1.CondReady, metav1.ConditionFalse,
					"WorkloadNotAvailable", "revision "+r.bad+" has no available replicas yet"+want)
			}
			return a.Status.ActiveRevision == r.old && condIs(a, assaydv1alpha1.CondReady, metav1.ConditionTrue,
				"Available", "revision "+r.old+" is serving") &&
				condIs(a, assaydv1alpha1.CondProgressing, metav1.ConditionTrue, "CandidateNotAvailable",
					"revision "+r.bad+" is rolling out; "+r.old+" continues to serve"+want)
		}
	}
	type seen struct {
		version         string
		restarts, pulls int32
	}
	before := map[string]seen{}
	for _, r := range rows {
		waitForAgent(t, ctx, r.name, 3*time.Minute, "its status names the cause", says(r))
		s := seen{version: quietVersion(t, ctx, r.name)}
		s.restarts, s.pulls = tries(t, ctx, r.name, r.bad)
		before[r.name] = s
	}

	// The kubelet tries twice more, and the status is not written for it.
	for _, r := range rows {
		b := before[r.name]
		var restarts, pulls int32
		for deadline := time.Now().Add(8 * time.Minute); ; time.Sleep(3 * time.Second) {
			restarts, pulls = tries(t, ctx, r.name, r.bad)
			if (r.image == missing && pulls >= b.pulls+2) || (r.image != missing && restarts >= b.restarts+2) {
				break
			}
			if time.Now().After(deadline) {
				t.Fatalf("%s: the kubelet did not try twice more: %d restarts and %d pulls, from %d and %d",
					r.name, restarts, pulls, b.restarts, b.pulls)
			}
		}
		// Long enough for a pass that the last try set off.
		time.Sleep(3 * time.Second)
		a := waitForAgent(t, ctx, r.name, 5*time.Second, "its status still names the cause", says(r))
		if a.ResourceVersion != b.version {
			t.Errorf("%s was written while the kubelet went from %d to %d restarts and from %d to %d pulls: resourceVersion %s, then %s",
				r.name, b.restarts, restarts, b.pulls, pulls, b.version, a.ResourceVersion)
		}
	}
	unbroken := calls.len()

	for _, r := range rows {
		fixed := revision.MustHash(editAgent(t, ctx, r.name, r.fix))
		waitForAgent(t, ctx, r.name, 3*time.Minute, "the fixed revision serves and nothing names the old cause", servesClean(fixed))
	}
	calls.until(t, "fixed", 2*time.Minute)
	all := calls.stop()
	t.Logf("%d calls, %d of them before the broken revision was replaced", len(all), unbroken)
	if unbroken == 0 {
		t.Error("no call was made while the new revision kept stopping")
	}
	for i, c := range all {
		if c.marker == "broken" {
			t.Errorf("call %d, at %s, reached the revision that keeps stopping", i, c.at.Format(time.TimeOnly))
		}
		if i < unbroken && (c.code != "200" || c.marker != "first") {
			t.Errorf("call %d, at %s, was answered %q by %q while the new revision kept stopping, want 200 by \"first\"",
				i, c.at.Format(time.TimeOnly), c.code, c.marker)
		}
	}
}

// One of two replicas that stops now and then, each time after it has run for
// longer than the ten seconds. Its Deployment counts it as unavailable and then
// available again on every restart, and Ready must not follow it.
func TestReadyDoesNotFollowAReplicaThatRestarts(t *testing.T) {
	requireCluster(t)
	requireOperator(t)
	img := responderImage(t)
	ctx := context.Background()
	ensureRunNamespace(t, ctx)
	ensureAPIKeys(t, ctx)

	const name, probeName = "restarts", "probe-restarts"
	t.Cleanup(func() {
		_ = k8s.Delete(context.Background(), &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: probeName, Namespace: "assayd-e2e"}})
	})
	probe := startProbePod(t, ctx, probeName)
	a := causeAgent(name, img, corev1.EnvVar{Name: "RESPONDER_EXIT", Value: "true"})
	a.Spec.Runtime.Replicas = 2
	createAgent(t, ctx, a)
	rev := revision.MustHash(a.Spec)
	unavailable := func() (int32, int32) {
		var d appsv1.Deployment
		if err := k8s.Get(ctx, types.NamespacedName{Namespace: runNS, Name: controller.WorkloadName(name, rev)}, &d); err != nil {
			t.Fatalf("read the Deployment of %s: %v", name, err)
		}
		return d.Status.AvailableReplicas, d.Status.UnavailableReplicas
	}
	waitForAgent(t, ctx, name, 3*time.Minute, "both replicas serve", func(a *assaydv1alpha1.Agent) bool {
		if !servesClean(rev)(a) {
			return false // and before its first pass there is no Deployment to read
		}
		available, _ := unavailable()
		return available == 2
	})
	quietVersion(t, ctx, name)

	// Every value Ready takes from here on, read twice a second.
	watchCtx, stop := context.WithCancel(ctx)
	values := make(chan []metav1.Condition, 1)
	go func() {
		var took []metav1.Condition
		for watchCtx.Err() == nil {
			var live assaydv1alpha1.Agent
			if err := k8s.Get(watchCtx, types.NamespacedName{Namespace: "assayd-e2e", Name: name}, &live); err == nil {
				if c := meta.FindStatusCondition(live.Status.Conditions, string(assaydv1alpha1.CondReady)); c != nil &&
					(len(took) == 0 || *c != took[len(took)-1]) {
					took = append(took, *c)
				}
			}
			time.Sleep(500 * time.Millisecond)
		}
		values <- took
	}()
	defer stop()

	pod := revisionPods(t, ctx, name, rev)[0]
	for i := int32(1); i <= 3; i++ {
		waitContainer(t, ctx, pod.Name, 2*time.Minute, func(c corev1.ContainerStatus) bool {
			return c.RestartCount == i-1 && c.State.Running != nil && time.Since(c.State.Running.StartedAt.Time) > 13*time.Second
		})
		// The process goes without an answer, so curl's own failure is expected.
		_, _ = probe.exec(ctx, fmt.Sprintf("curl -sS --max-time 5 -X POST http://%s:8080/exit", pod.Status.PodIP))
		dipped := false
		waitContainer(t, ctx, pod.Name, 2*time.Minute, func(c corev1.ContainerStatus) bool {
			_, out := unavailable()
			dipped = dipped || out == 1
			return c.RestartCount == i && dipped
		})
	}
	// Until the last restart counts again too.
	waitForAgent(t, ctx, name, 2*time.Minute, "both replicas are available again", func(*assaydv1alpha1.Agent) bool {
		available, _ := unavailable()
		return available == 2
	})
	time.Sleep(3 * time.Second)
	stop()
	took := <-values
	if len(took) != 1 || took[0].Status != metav1.ConditionTrue || took[0].Reason != "Available" ||
		took[0].Message != "revision "+rev+" is serving" {
		t.Errorf("Ready took %d values while one of two replicas restarted three times, want only that the revision serves: %+v", len(took), took)
	}
}

// The operator reads Pods in the whole cluster, because RBAC cannot select by
// label, and may do nothing else to one in any namespace.
func TestTheOperatorOnlyReadsPods(t *testing.T) {
	requireCluster(t)
	requireOperator(t)
	ctx := context.Background()
	for _, ns := range []string{"", runNS, "assayd-system", "kube-system"} {
		for _, verb := range []string{"list", "watch"} {
			if ok, why := operatorMay(t, ctx, "", "pods", verb, ns); !ok {
				t.Errorf("the operator may not %s Pods in %q, so no status says why one does not start: %s", verb, ns, why)
			}
		}
		for _, no := range []struct{ resource, verb string }{
			{"pods", "create"}, {"pods", "update"}, {"pods", "patch"}, {"pods", "delete"}, {"pods", "deletecollection"},
			{"pods/status", "update"}, {"pods/status", "patch"}, {"pods/ephemeralcontainers", "patch"},
			{"pods/eviction", "create"}, {"pods/exec", "create"}, {"pods/exec", "get"}, {"pods/attach", "create"},
			{"pods/portforward", "create"}, {"pods/log", "get"},
		} {
			if ok, _ := operatorMay(t, ctx, "", no.resource, no.verb, ns); ok {
				t.Errorf("the operator may %s %s in %q, and it is to read Pods only", no.verb, no.resource, ns)
			}
		}
	}
}

// waitContainer waits until the one container of Pod name is as ok asks.
func waitContainer(t *testing.T, ctx context.Context, name string, d time.Duration, ok func(corev1.ContainerStatus) bool) {
	t.Helper()
	var p corev1.Pod
	for deadline := time.Now().Add(d); time.Now().Before(deadline); time.Sleep(500 * time.Millisecond) {
		if err := k8s.Get(ctx, types.NamespacedName{Namespace: runNS, Name: name}, &p); err == nil &&
			len(p.Status.ContainerStatuses) == 1 && ok(p.Status.ContainerStatuses[0]) {
			return
		}
	}
	t.Fatalf("the container of Pod %s did not get there within %s: %+v", name, d, p.Status.ContainerStatuses)
}
