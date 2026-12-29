// SPDX-FileCopyrightText: 2026 Quinyte
// SPDX-License-Identifier: Apache-2.0

package e2e

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	utilexec "k8s.io/client-go/util/exec"
	"k8s.io/client-go/util/retry"
	"sigs.k8s.io/controller-runtime/pkg/client"

	assaydv1alpha1 "github.com/Quinyte/assayd/api/v1alpha1"
	"github.com/Quinyte/assayd/internal/controller"
)

// Design 38 R8. A gated API-key Agent is called through the gateway without a
// break while its operator rolls it back twice: to a revision whose pass is on
// record, which takes the calls, and then to one whose Secret has changed,
// which no call may reach. The first of them reads a ConfigMap that the spec no
// longer names and that is gone, and the spec reads a Secret that it does not
// (design 02 §5). The rows the two rules decide are envtest's; here
// the pinned revision is a container that would answer, behind a real proxy.
func TestARollbackIsCheckedBeforeItTakesCalls(t *testing.T) {
	requireCluster(t)
	requireOperator(t)
	img := responderImage(t)
	gwNS, gwName := requireGateway(t)
	ctx := context.Background()
	ensureRunNamespace(t, ctx)
	ensureAPIKeys(t, ctx)

	const name, secretName = "rollback", "rollback-creds"
	const markerName, addedName = "rollback-marker", "rollback-later"
	probeName := "probe-" + name
	t.Cleanup(func() {
		_ = k8s.Delete(context.Background(), &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: probeName, Namespace: "assayd-e2e"}})
	})
	probe := startProbePod(t, ctx, probeName)
	writeSecret(t, ctx, secretName, "before")
	writeSecret(t, ctx, addedName, "added")
	marker := &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: markerName, Namespace: "assayd-e2e"},
		Data: map[string]string{"marker": "first"}}
	if err := k8s.Create(ctx, marker); err != nil {
		t.Fatalf("create ConfigMap %s: %v", markerName, err)
	}
	t.Cleanup(func() { _ = k8s.Delete(context.Background(), marker) })
	applyGateSuite(t, ctx, name+"-suite")

	// Every revision reads the Secret. The first rollback is made before the
	// Secret changes, and a pin that already serves is not judged again.
	token := func(env, secret string) corev1.EnvVar {
		return corev1.EnvVar{Name: env, ValueFrom: &corev1.EnvVarSource{SecretKeyRef: &corev1.SecretKeySelector{
			LocalObjectReference: corev1.LocalObjectReference{Name: secret}, Key: "token"}}}
	}
	env := func(marker corev1.EnvVar, more ...corev1.EnvVar) []corev1.EnvVar {
		marker.Name = "ANSWER_MARKER"
		return append([]corev1.EnvVar{{Name: "AGENT_NAME", Value: name}, marker, token("UPSTREAM_TOKEN", secretName)}, more...)
	}
	a := gatedAgent(name, img, name+"-suite")
	a.Spec.Runtime.Env = env(corev1.EnvVar{ValueFrom: &corev1.EnvVarSource{ConfigMapKeyRef: &corev1.ConfigMapKeySelector{
		LocalObjectReference: corev1.LocalObjectReference{Name: markerName}, Key: "marker"}}})
	createAgent(t, ctx, a)
	first, _ := waitPassedAndActive(t, ctx, name, "")
	waitForPublishedRoute(t, ctx, name, 3*time.Minute)

	url := fmt.Sprintf("http://%s.%s.svc.cluster.local:8080", gatewayService(t, ctx, gwNS, gwName), gwNS) + a2aSendMessage
	host := emittedHostname(t, name, "assayd-e2e")
	waitForMarker(t, ctx, "rollback-first", url, host, "first")

	editAgent(t, ctx, name, func(s *assaydv1alpha1.AgentSpec) {
		s.Runtime.Env = env(corev1.EnvVar{Value: "second"}, token("ADDED_TOKEN", addedName))
	})
	second, secondRevision := waitPassedAndActive(t, ctx, name, first)
	waitForMarker(t, ctx, "rollback-second", url, host, "second")

	calls := callWithoutBreak(t, ctx, probe, url, host)

	// The first rollback: the pin names a revision whose pass is on record, so
	// it takes the calls. It answers with what its own copy of the ConfigMap holds.
	if err := k8s.Delete(ctx, marker); err != nil {
		t.Fatalf("delete ConfigMap %s: %v", markerName, err)
	}
	pinRelease(t, ctx, name, first)
	waitForAgent(t, ctx, name, 2*time.Minute, "the pinned revision with a recorded pass is active", func(a *assaydv1alpha1.Agent) bool {
		return a.Status.ActiveRevisionDigest == first
	})
	calls.until(t, "first", 2*time.Minute)
	settled := calls.len()

	// The second: the Secret the pinned revision was tested with has changed.
	writeSecret(t, ctx, secretName, "after")
	pinRelease(t, ctx, name, second)
	refused := func(a *assaydv1alpha1.Agent) bool {
		if a.Status.ObservedGeneration != a.Generation {
			return false
		}
		for _, c := range a.Status.Conditions {
			if c.Type == string(assaydv1alpha1.CondDegraded) {
				return c.Reason == controller.ReasonPinnedSecretChanged
			}
		}
		return false
	}
	at := waitForAgent(t, ctx, name, 2*time.Minute, "the pin to the revision whose Secret changed is refused", refused)
	if at.Status.ActiveRevisionDigest != first {
		t.Errorf("a refused pin made %s active, want the first revision's %s", at.Status.ActiveRevisionDigest, first)
	}
	for _, c := range at.Status.Conditions {
		if c.Type == string(assaydv1alpha1.CondReady) && (c.Status != metav1.ConditionTrue || c.Reason != "Available") {
			t.Errorf("Ready is %s/%s under a refused pin with the active revision serving, want True/Available: %s",
				c.Status, c.Reason, c.Message)
		}
	}
	// The refused revision could have answered: its workload is retained and
	// runs. Without that, "no call reached it" would hold for any operator.
	waitAvailable(t, ctx, controller.WorkloadName(name, secondRevision), 2*time.Minute)
	underRefusal := calls.len()
	calls.moreBy(t, "first", 60, 3*time.Minute)
	if at := waitForAgent(t, ctx, name, time.Minute, "the pin is still refused", refused); at.Status.ActiveRevisionDigest != first {
		t.Errorf("the refused pin was served in the end: active %s, want %s", at.Status.ActiveRevisionDigest, first)
	}

	// The way out the condition names: without the pin, the spec's revision
	// carries the new Secret, passes, and takes the calls.
	editAgent(t, ctx, name, func(s *assaydv1alpha1.AgentSpec) {
		s.Release = nil
		s.Runtime.Env = env(corev1.EnvVar{Value: "third"})
	})
	waitPassedAndActive(t, ctx, name, first)
	calls.until(t, "third", 2*time.Minute)

	all := calls.stop()
	t.Logf("%d calls: %d up to the first rollback, %d more until the second was refused, %d after that",
		len(all), settled, underRefusal-settled, len(all)-underRefusal)
	if n := len(calls.notSent); n > 0 {
		t.Logf("%d more were never sent, the first because %v", n, calls.notSent[0])
	}
	for i, c := range all {
		if c.code != "200" {
			t.Logf("call %d was answered %q", i, c.code)
		}
		if i >= settled && c.marker == "second" {
			t.Errorf("call %d, at %s, reached the revision whose pin was refused", i, c.at.Format(time.TimeOnly))
		}
	}
}

// waitPassedAndActive waits for a revision other than before to have passed
// the suite and taken over, and returns its digest and its short name.
func waitPassedAndActive(t *testing.T, ctx context.Context, name, before string) (digest, rev string) {
	t.Helper()
	a := waitForAgent(t, ctx, name, 6*time.Minute, "a new revision passes the suite and becomes active", func(a *assaydv1alpha1.Agent) bool {
		e := a.Status.Eval
		return a.Status.ObservedGeneration == a.Generation && a.Status.ActiveRevisionDigest != "" &&
			a.Status.ActiveRevisionDigest != before && e != nil && e.Verdict == assaydv1alpha1.EvalVerdictPassed &&
			e.RevisionDigest == a.Status.ActiveRevisionDigest && gatesPassed(a, metav1.ConditionTrue, "EvalPassed")
	})
	return a.Status.ActiveRevisionDigest, a.Status.ActiveRevision
}

func pinRelease(t *testing.T, ctx context.Context, name, digest string) {
	t.Helper()
	editAgent(t, ctx, name, func(s *assaydv1alpha1.AgentSpec) {
		s.Release = &assaydv1alpha1.ReleaseSpec{TargetRevisionDigest: digest}
	})
}

// writeSecret sets the Secret's one key, token, in the Agent's namespace.
func writeSecret(t *testing.T, ctx context.Context, name, token string) {
	t.Helper()
	s := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "assayd-e2e"},
		Data: map[string][]byte{"token": []byte(token)}}
	if err := retry.RetryOnConflict(retry.DefaultRetry, func() error {
		var live corev1.Secret
		err := k8s.Get(ctx, types.NamespacedName{Namespace: s.Namespace, Name: name}, &live)
		if client.IgnoreNotFound(err) != nil {
			return err
		}
		if err != nil {
			t.Cleanup(func() { _ = k8s.Delete(context.Background(), s.DeepCopy()) })
			return k8s.Create(ctx, s.DeepCopy())
		}
		live.Data = s.Data
		return k8s.Update(ctx, &live)
	}); err != nil {
		t.Fatalf("write Secret %s: %v", name, err)
	}
}

// serialCalls is one caller that sends a request, waits for its answer and
// sends the next, until it is stopped.
type serialCalls struct {
	mu  sync.Mutex
	all []serialCall
	// notSent holds the errors of the execs that reached no curl.
	notSent []error
	cancel  context.CancelFunc
	done    chan struct{}
}

type serialCall struct {
	at           time.Time
	code, marker string
}

func callWithoutBreak(t *testing.T, ctx context.Context, probe *probePod, url, host string) *serialCalls {
	t.Helper()
	ctx, cancel := context.WithCancel(ctx)
	s := &serialCalls{cancel: cancel, done: make(chan struct{})}
	cmd := keyedCurl(url, host, `{"message":{"messageId":"r","role":"ROLE_USER","parts":[{"text":"probe"}]}}`, 10)
	go func() {
		defer close(s.done)
		for ctx.Err() == nil {
			c := serialCall{at: time.Now()}
			out, err := probe.exec(ctx, cmd)
			if ctx.Err() != nil {
				return
			}
			// An exec that failed before curl gave an exit code sent no call that
			// can be judged. curl's own failure is an exit code, and is a call.
			var exit utilexec.ExitError
			if err != nil && !errors.As(err, &exit) {
				s.mu.Lock()
				s.notSent = append(s.notSent, err)
				s.mu.Unlock()
				time.Sleep(time.Second)
				continue
			}
			var body string
			if body, c.code = splitCurl(out); err != nil {
				c.code = err.Error()
			}
			if m := answerMarkerRe.FindStringSubmatch(body); m != nil {
				c.marker = m[1]
			}
			s.mu.Lock()
			s.all = append(s.all, c)
			s.mu.Unlock()
			time.Sleep(100 * time.Millisecond)
		}
	}()
	t.Cleanup(func() { s.stop() })
	return s
}

func (s *serialCalls) stop() []serialCall {
	s.cancel()
	<-s.done
	return s.all
}

func (s *serialCalls) len() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.all)
}

// until waits for a call to be answered by marker.
func (s *serialCalls) until(t *testing.T, marker string, d time.Duration) {
	t.Helper()
	var last serialCall
	for deadline := time.Now().Add(d); time.Now().Before(deadline); time.Sleep(200 * time.Millisecond) {
		s.mu.Lock()
		if n := len(s.all); n > 0 {
			last = s.all[n-1]
		}
		s.mu.Unlock()
		if last.code == "200" && last.marker == marker {
			return
		}
	}
	t.Fatalf("no call was answered by %q within %s; the last was %+v", marker, d, last)
}

// moreBy waits for n more calls, and requires marker to have answered each.
func (s *serialCalls) moreBy(t *testing.T, marker string, n int, d time.Duration) {
	t.Helper()
	from := s.len()
	for deadline := time.Now().Add(d); s.len() < from+n; time.Sleep(200 * time.Millisecond) {
		if time.Now().After(deadline) {
			s.mu.Lock()
			defer s.mu.Unlock()
			t.Fatalf("only %d of %d calls within %s; not sent: %v", len(s.all)-from, n, d, s.notSent)
		}
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, c := range s.all[from : from+n] {
		if c.code != "200" || c.marker != marker {
			t.Errorf("a call under the refused pin, at %s, was answered %q by %q, want 200 by %q",
				c.at.Format(time.TimeOnly), c.code, c.marker, marker)
		}
	}
}
