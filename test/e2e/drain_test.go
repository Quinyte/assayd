// SPDX-FileCopyrightText: 2026 Quinyte
// SPDX-License-Identifier: Apache-2.0

package e2e

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	admissionregistrationv1 "k8s.io/api/admissionregistration/v1"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	assaydv1alpha1 "github.com/Quinyte/assayd/api/v1alpha1"
	"github.com/Quinyte/assayd/internal/controller"
	"github.com/Quinyte/assayd/internal/revision"
)

// Design 02 §3.7 and §8 (A88): deleting an Agent withdraws its serving route,
// waits for the Gateway to confirm, and only then deletes its Deployments and
// drains them under the operator's deadline. hack/e2e.sh installs the
// operator with --drain-deadline=60s, which these rows read as drainDeadline.
//
// Each row deletes its own Agent, so none shares a responder with another.
const drainDeadline = 60 * time.Second

// drainAgent is a served, API-key Agent whose responder carries env, with its
// published route accepted and a keyed request answered through the Gateway.
// It returns the Agent, the Gateway URL and Host to reach it by, and its
// workload's name.
func drainAgent(t *testing.T, ctx context.Context, name string, env ...corev1.EnvVar) (
	a *assaydv1alpha1.Agent, url, host, wl string) {
	t.Helper()
	img := responderImage(t)
	gwNS, gwName := requireGateway(t)
	// The run namespace, not just the source one: the previous drain row
	// deleted the last Agent, so its run namespace may still be terminating,
	// and the key set can only be written once the operator has made a new one.
	ensureRunNamespace(t, ctx)
	ensureAPIKeys(t, ctx)

	a = &assaydv1alpha1.Agent{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "assayd-e2e"},
		Spec: assaydv1alpha1.AgentSpec{Runtime: &assaydv1alpha1.AgentRuntime{
			Image: img,
			Env:   append([]corev1.EnvVar{{Name: "AGENT_NAME", Value: name}}, env...),
		}},
	}
	createAgent(t, ctx, a)
	wl = controller.WorkloadName(name, revision.MustHash(a.Spec))
	waitAvailable(t, ctx, wl, 4*time.Minute)
	route := waitForPublishedRoute(t, ctx, name, 3*time.Minute)
	assertRouteAccepted(t, ctx, route, wl)
	assertServedUnderAPIKey(t, ctx, name)
	host = emittedHostname(t, name, "assayd-e2e")
	url = fmt.Sprintf("http://%s.%s.svc.cluster.local:8080", gatewayService(t, ctx, gwNS, gwName), gwNS) + a2aSendMessage
	return a, url, host, wl
}

// agentPodIP is the IP of the one Pod of workload wl. A terminating Pod leaves
// its Service's endpoints, so the drain rows reach the responder by its IP.
func agentPodIP(t *testing.T, ctx context.Context, wl string) string {
	t.Helper()
	var d appsv1.Deployment
	if err := k8s.Get(ctx, types.NamespacedName{Namespace: runNS, Name: wl}, &d); err != nil {
		t.Fatalf("read Deployment %s: %v", wl, err)
	}
	var pods corev1.PodList
	if err := k8s.List(ctx, &pods, client.InNamespace(runNS), client.MatchingLabels(d.Spec.Selector.MatchLabels)); err != nil {
		t.Fatalf("list %s's Pods: %v", wl, err)
	}
	var ips []string
	for _, p := range pods.Items {
		if p.Status.PodIP != "" && p.DeletionTimestamp == nil {
			ips = append(ips, p.Status.PodIP)
		}
	}
	if len(ips) != 1 {
		t.Fatalf("want one running Pod of %s, got IPs %v", wl, ips)
	}
	return ips[0]
}

// drainClock waits for the operator to delete workload wl and returns the
// Deployment's deletionTimestamp, which design 02 §3.7 makes the drain's clock.
func drainClock(t *testing.T, ctx context.Context, wl string, d time.Duration) time.Time {
	t.Helper()
	deadline := time.Now().Add(d)
	for time.Now().Before(deadline) {
		var dep appsv1.Deployment
		err := k8s.Get(ctx, types.NamespacedName{Namespace: runNS, Name: wl}, &dep)
		if err == nil && dep.DeletionTimestamp != nil {
			return dep.DeletionTimestamp.Time
		}
		if apierrors.IsNotFound(err) {
			t.Fatalf("Deployment %s was gone before its deletionTimestamp was read", wl)
		}
		time.Sleep(250 * time.Millisecond)
	}
	t.Fatalf("the operator did not delete Deployment %s within %s", wl, d)
	return time.Time{}
}

// warningEvent reports whether a Warning Event with reason was recorded on the
// Agent, and its message.
func warningEvent(ctx context.Context, name, reason string) (string, bool) {
	var evs corev1.EventList
	if err := k8s.List(ctx, &evs, client.InNamespace("assayd-e2e")); err != nil {
		return "", false
	}
	for _, e := range evs.Items {
		if e.InvolvedObject.Kind == "Agent" && e.InvolvedObject.Name == name &&
			e.Type == corev1.EventTypeWarning && e.Reason == reason {
			return e.Message, true
		}
	}
	return "", false
}

// waitWarningEvent polls for warningEvent's Event for up to 30 seconds: a
// recorder sends Events asynchronously, after the write that caused them.
func waitWarningEvent(ctx context.Context, name, reason string) (string, bool) {
	deadline := time.Now().Add(30 * time.Second)
	for {
		if msg, ok := warningEvent(ctx, name, reason); ok || time.Now().After(deadline) {
			return msg, ok
		}
		time.Sleep(time.Second)
	}
}

// waitAgentDeleted waits for the Agent to be deleted and returns when it was seen
// gone.
func waitAgentDeleted(t *testing.T, ctx context.Context, name string, d time.Duration) time.Time {
	t.Helper()
	deadline := time.Now().Add(d)
	for time.Now().Before(deadline) {
		var a assaydv1alpha1.Agent
		if err := k8s.Get(ctx, types.NamespacedName{Namespace: "assayd-e2e", Name: name}, &a); apierrors.IsNotFound(err) {
			return time.Now()
		}
		time.Sleep(500 * time.Millisecond)
	}
	t.Fatalf("Agent %s was not gone within %s", name, d)
	return time.Time{}
}

// keyedCurl is the curl command that sends body through the Gateway with the
// permitted key and prints the status code, a newline, and the body.
func keyedCurl(url, host, body string, maxTime int) string {
	return fmt.Sprintf(
		"curl -sS --max-time %d -X POST -H 'Host: %s' -H 'Authorization: Bearer %s' "+
			"-H 'Content-Type: application/json' -H 'A2A-Version: 1.0' -d '%s' -w '\\n%%{http_code}' %s",
		maxTime, host, permittedKey, body, url)
}

// splitCurl separates keyedCurl's output into its body and status code.
func splitCurl(out string) (body, code string) {
	out = strings.TrimRight(out, "\n")
	i := strings.LastIndex(out, "\n")
	if i < 0 {
		return "", strings.TrimSpace(out)
	}
	return out[:i], strings.TrimSpace(out[i+1:])
}

// received reads the responder's own count of SendMessage requests, by Pod IP.
func received(t *testing.T, ctx context.Context, probe *probePod, ip string) string {
	t.Helper()
	execCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	out, err := probe.exec(execCtx, fmt.Sprintf("curl -sS --max-time 5 http://%s:8080/received", ip))
	if err != nil {
		t.Fatalf("read /received from %s: %v", ip, err)
	}
	return strings.TrimSpace(out)
}

// Rows 1 and 3, on one Agent whose responder ignores SIGTERM, so the Pod keeps
// accepting until the kubelet kills it at its grace.
//
// Row 1, new traffic stops: after the Deployment's deletionTimestamp, a keyed
// request through the Gateway is not answered by the agent, and the
// responder's own count does not grow. A Pod that still accepts cannot stand
// in for the route here. Mutation: skip the withdrawal, and the count grows.
//
// Row 3, expiry: the drain runs to the deadline, the Agent reports
// DrainDeadlineExceeded with its Warning Event, and is gone within the
// deadline plus 30 seconds of the clock, so a teardown that waits for the
// kubelet, which ends the Pods only at the deadline plus 30 seconds, fails it.
func TestDeletionStopsNewTrafficAndADrainExpiresAtItsDeadline(t *testing.T) {
	requireCluster(t)
	requireOperator(t)
	ctx := context.Background()
	const name = "drainstop"

	probeName := "probe-" + name
	t.Cleanup(func() {
		_ = k8s.Delete(context.Background(), &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: probeName, Namespace: "assayd-e2e"}})
	})
	// drainAgent first: it skips a lane with no responder and makes the
	// namespace the probe Pod lives in.
	a, url, host, wl := drainAgent(t, ctx, name, corev1.EnvVar{Name: "RESPONDER_IGNORE_SIGTERM", Value: "true"})
	probe := startProbePod(t, ctx, probeName)
	askThroughGateway(t, ctx, name, url, host, sendMessage("before"))
	ip := agentPodIP(t, ctx, wl)
	before := received(t, ctx, probe, ip)
	if before == "0" || before == "" {
		t.Fatalf("the responder counted %q requests after answering one through the Gateway", before)
	}

	if err := k8s.Delete(ctx, a.DeepCopy()); err != nil {
		t.Fatalf("delete the Agent: %v", err)
	}
	clock := drainClock(t, ctx, wl, 2*time.Minute)

	// Row 1. The request is sent after the clock, so withdrawal has been
	// confirmed: whatever the Gateway answers, it must not be the agent.
	execCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
	out, err := probe.exec(execCtx, keyedCurl(url, host, sendMessage("after"), 15))
	cancel()
	if err != nil && out == "" {
		t.Logf("the request after withdrawal failed at the client: %v", err)
	}
	if body, code := splitCurl(out); code == "200" {
		t.Errorf("a keyed request sent after the Deployment's deletionTimestamp was answered 200: %s", body)
	}
	if after := received(t, ctx, probe, ip); after != before {
		t.Errorf("the responder counted %s requests before deletion and %s after: a request "+
			"reached the Pod after its route was withdrawn", before, after)
	}

	// Row 3. Ready=False/DrainDeadlineExceeded is written on the pass that
	// releases the Agent, so it is gone moments later and a poll would miss
	// it; envtest holds that pass open and checks the condition there. The
	// Event is the record that lasts (design 02 §3.7), and it is checked here.
	gone := waitAgentDeleted(t, ctx, name, 3*time.Minute)
	if msg, ok := waitWarningEvent(ctx, name, controller.ReasonDrainDeadlineExceeded); !ok {
		t.Error("no Warning Event DrainDeadlineExceeded was recorded on the Agent")
	} else if !strings.Contains(msg, wl) {
		t.Errorf("the DrainDeadlineExceeded Event does not name the Deployment %s: %s", wl, msg)
	}
	if bound := clock.Add(drainDeadline + 30*time.Second); gone.After(bound) {
		t.Errorf("the Agent was gone %s after the clock, past the deadline plus 30 seconds: teardown "+
			"waited for the kubelet rather than for its own deadline", gone.Sub(clock).Round(time.Second))
	}
	if gone.Sub(clock) < drainDeadline {
		t.Errorf("the Agent was gone %s after the clock, before the %s deadline, though its Pod "+
			"ignored SIGTERM", gone.Sub(clock).Round(time.Second), drainDeadline)
	}
}

// Row 2, an in-flight task finishes: a held request sent through the Gateway
// before deletion returns its complete answer to the client, after the
// Deployment's deletionTimestamp and inside the deadline. The responder drains
// on SIGTERM and its hold ends on its own after RESPONDER_HOLD_MAX.
func TestAnInFlightTaskFinishesThroughTheDrain(t *testing.T) {
	requireCluster(t)
	requireOperator(t)
	ctx := context.Background()
	const name = "drainhold"
	const holdMax = 40 * time.Second

	probeName := "probe-" + name
	t.Cleanup(func() {
		_ = k8s.Delete(context.Background(), &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: probeName, Namespace: "assayd-e2e"}})
	})
	// drainAgent first: it skips a lane with no responder and makes the
	// namespace the probe Pod lives in.
	a, url, host, wl := drainAgent(t, ctx, name,
		corev1.EnvVar{Name: "RESPONDER_HOLD", Value: "true"},
		corev1.EnvVar{Name: "RESPONDER_HOLD_MAX", Value: holdMax.String()})
	probe := startProbePod(t, ctx, probeName)
	// A request that reached the responder before the held one would take its
	// one-shot hold, so nothing keyed is sent first. An anonymous request is
	// refused at the Gateway and never reaches it.
	if code := probeCode(t, ctx, name+"-anon", url, host, "", sendMessage("anonymous")); code != "401" {
		t.Fatalf("an anonymous request got %s, want 401 from the Gateway", code)
	}
	revisionSvcURL := fmt.Sprintf("http://%s.%s.svc.cluster.local:8080", wl, runNS)

	type answer struct {
		out string
		err error
		at  time.Time
	}
	answered := make(chan answer, 1)
	// agentgateway reads the key set live, so a key written a moment ago can
	// still be refused. A 401 is the Gateway's answer and never reaches the
	// responder, so retrying it cannot spend the one-shot hold.
	go func() {
		stop := time.Now().Add(2 * time.Minute)
		for {
			execCtx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
			out, err := probe.exec(execCtx, keyedCurl(url, host, sendMessage("held through the drain"), 150))
			cancel()
			if _, code := splitCurl(out); err == nil && code == "401" && time.Now().Before(stop) {
				time.Sleep(5 * time.Second)
				continue
			}
			answered <- answer{out, err, time.Now()}
			return
		}
	}()
	waitHeldViaExec(t, ctx, probe, revisionSvcURL, 3*time.Minute)

	if err := k8s.Delete(ctx, a.DeepCopy()); err != nil {
		t.Fatalf("delete the Agent: %v", err)
	}
	clock := drainClock(t, ctx, wl, 2*time.Minute)

	var got answer
	select {
	case got = <-answered:
	case <-time.After(3 * time.Minute):
		t.Fatal("the held request never returned")
	}
	if got.err != nil {
		t.Fatalf("the held request failed: %v (%s)", got.err, got.out)
	}
	body, code := splitCurl(got.out)
	if code != "200" {
		t.Fatalf("the held request was answered %s, want 200 with its task: %s", code, body)
	}
	if _, text := completedTask(t, body); !strings.Contains(text, "held through the drain") {
		t.Errorf("the held request's answer is not its echo: %s", body)
	}
	if !got.at.After(clock) {
		t.Errorf("the held request returned at %s, before the drain started at %s, so it proves "+
			"nothing about the drain", got.at.Format(time.RFC3339), clock.Format(time.RFC3339))
	}
	if got.at.After(clock.Add(drainDeadline)) {
		t.Errorf("the held request returned %s after the clock, past the %s deadline",
			got.at.Sub(clock).Round(time.Second), drainDeadline)
	}

	waitAgentDeleted(t, ctx, name, drainDeadline+2*time.Minute)
	if _, ok := warningEvent(ctx, name, controller.ReasonDrainDeadlineExceeded); ok {
		t.Error("a drain whose Pod exited inside the deadline recorded DrainDeadlineExceeded")
	}
}

// Row 4, blocked finalization: a test-only admission policy refuses every
// update of this one route, so the operator's withdrawal write is refused. The
// Agent reports FinalizationStalled with its Warning Event; the finalizer and
// the Deployment stay, undeleted; and once the policy goes, teardown
// completes. It refuses the write rather than stopping the shared Gateway's
// controller, which every other test depends on.
func TestARefusedWithdrawalStallsFinalizationUntilItIsAllowed(t *testing.T) {
	requireCluster(t)
	requireOperator(t)
	ctx := context.Background()
	const name = "drainstall"

	a, _, _, wl := drainAgent(t, ctx, name)
	route := emittedRouteKey(t, name)

	policyName := "assayd-e2e-refuse-" + name
	policy := &admissionregistrationv1.ValidatingAdmissionPolicy{
		ObjectMeta: metav1.ObjectMeta{Name: policyName},
		Spec: admissionregistrationv1.ValidatingAdmissionPolicySpec{
			FailurePolicy: ptr(admissionregistrationv1.Fail),
			MatchConstraints: &admissionregistrationv1.MatchResources{
				ResourceRules: []admissionregistrationv1.NamedRuleWithOperations{{
					RuleWithOperations: admissionregistrationv1.RuleWithOperations{
						Operations: []admissionregistrationv1.OperationType{admissionregistrationv1.Update},
						Rule: admissionregistrationv1.Rule{
							APIGroups: []string{"gateway.networking.k8s.io"}, APIVersions: []string{"*"},
							Resources: []string{"httproutes"},
						},
					},
				}},
			},
			Validations: []admissionregistrationv1.Validation{{
				Expression: fmt.Sprintf("!(object.metadata.namespace == %q && object.metadata.name == %q)",
					route.Namespace, route.Name),
				Message: "assayd e2e: this route's withdrawal is refused on purpose (design 02 §8, A88 row 4)",
			}},
		},
	}
	binding := &admissionregistrationv1.ValidatingAdmissionPolicyBinding{
		ObjectMeta: metav1.ObjectMeta{Name: policyName},
		Spec: admissionregistrationv1.ValidatingAdmissionPolicyBindingSpec{
			PolicyName:        policyName,
			ValidationActions: []admissionregistrationv1.ValidationAction{admissionregistrationv1.Deny},
		},
	}
	removePolicy := func() {
		_ = k8s.Delete(context.Background(), binding.DeepCopy())
		_ = k8s.Delete(context.Background(), policy.DeepCopy())
	}
	removePolicy()
	t.Cleanup(removePolicy)
	if err := k8s.Create(ctx, policy); err != nil {
		t.Fatalf("create the refusing policy: %v", err)
	}
	if err := k8s.Create(ctx, binding); err != nil {
		t.Fatalf("bind the refusing policy: %v", err)
	}
	// The policy is in force once a no-op update of the route is refused.
	deadline := time.Now().Add(time.Minute)
	for {
		rt, err := getEmittedRoute(ctx, t, name)
		if err != nil {
			t.Fatalf("read the route: %v", err)
		}
		err = k8s.Update(ctx, rt, client.DryRunAll)
		if err != nil && strings.Contains(err.Error(), policyName) {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("the refusing policy was not in force within a minute: %v", err)
		}
		time.Sleep(time.Second)
	}

	if err := k8s.Delete(ctx, a.DeepCopy()); err != nil {
		t.Fatalf("delete the Agent: %v", err)
	}
	c := waitForReason(t, ctx, name, assaydv1alpha1.CondDegraded, controller.ReasonFinalizationStalled, 4*time.Minute)
	if c.Status != metav1.ConditionTrue {
		t.Errorf("FinalizationStalled is reported on Degraded=%s, want True", c.Status)
	}
	if !strings.Contains(c.Message, route.Name) {
		t.Errorf("FinalizationStalled does not name the route %s: %s", route.Name, c.Message)
	}
	if _, ok := waitWarningEvent(ctx, name, controller.ReasonFinalizationStalled); !ok {
		t.Error("no Warning Event FinalizationStalled was recorded on the Agent")
	}
	var live assaydv1alpha1.Agent
	if err := k8s.Get(ctx, client.ObjectKeyFromObject(a), &live); err != nil {
		t.Fatalf("the stalled Agent is gone: %v", err)
	}
	if !slices.Contains(live.Finalizers, controller.Finalizer) {
		t.Errorf("the stalled Agent lost its finalizer: %v", live.Finalizers)
	}
	var dep appsv1.Deployment
	if err := k8s.Get(ctx, types.NamespacedName{Namespace: runNS, Name: wl}, &dep); err != nil {
		t.Fatalf("the stalled Agent's Deployment is gone: %v", err)
	}
	if dep.DeletionTimestamp != nil {
		t.Errorf("the stalled Agent's Deployment was deleted at %s, before its withdrawal confirmed", dep.DeletionTimestamp)
	}

	removePolicy()
	waitAgentDeleted(t, ctx, name, drainDeadline+3*time.Minute)
}
