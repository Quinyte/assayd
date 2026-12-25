// SPDX-FileCopyrightText: 2026 Quinyte
// SPDX-License-Identifier: Apache-2.0

package e2e

import (
	"bytes"
	"context"
	"fmt"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/tools/remotecommand"
	"k8s.io/client-go/util/retry"
	"sigs.k8s.io/controller-runtime/pkg/client"

	assaydv1alpha1 "github.com/Quinyte/assayd/api/v1alpha1"
	"github.com/Quinyte/assayd/internal/controller"
	"github.com/Quinyte/assayd/internal/evalsuite"
	"github.com/Quinyte/assayd/internal/revision"
)

// Design 16 §1.1's two e2e rows and design 33's one, on k3d against a real
// agentgateway. Every other row of the two designs runs on envtest, where no
// kubelet runs, no card is served by a container and no request crosses a
// gateway; these are the only place the gate is measured with a real candidate
// answering a real A2A task and a real proxy deciding which revision a caller
// reaches.
//
// The eval's own requests do not cross the gateway: the operator sends each
// case to the candidate's revision Service (§1.1, "What the slice is"). What
// crosses the gateway here is the caller's traffic, which is what the gate
// protects.

// gateSuiteCase is the suite every row here gates on: one case that sends
// `hello` and expects `echo: hello`, which test/responder answers with its
// default ANSWER_PREFIX and no other prefix does.
var gateSuiteCase = assaydv1alpha1.EvalCase{ID: "hello", Message: "hello",
	Expect: assaydv1alpha1.EvalExpect{Contains: "echo: hello"}}

// probePod is a long-lived pod used to exec curl commands into, avoiding the
// per-request pod creation overhead that dominated the hold-release latency.
type probePod struct {
	name string
	ns   string
}

// startProbePod creates a long-lived curl pod that runs `sleep 3600` and waits
// for it to be Running. Register cleanup BEFORE calling this.
func startProbePod(t *testing.T, ctx context.Context, name string) *probePod {
	t.Helper()
	probe, err := newProbePod(ctx, name)
	if err != nil {
		t.Fatal(err)
	}
	return probe
}

// newProbePod is startProbePod for a caller that can try again.
func newProbePod(ctx context.Context, name string) (*probePod, error) {
	p := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "assayd-e2e"},
		Spec: corev1.PodSpec{
			RestartPolicy: corev1.RestartPolicyNever,
			Containers: []corev1.Container{{
				Name:    "curl",
				Image:   "curlimages/curl:8.11.1",
				Command: []string{"sleep", "3600"},
			}},
		},
	}
	// Delete any stale pod from previous runs
	_ = k8s.Delete(ctx, p)
	gone := time.Now().Add(time.Minute)
	for time.Now().Before(gone) {
		var scratch corev1.Pod
		if err := k8s.Get(ctx, types.NamespacedName{Namespace: p.Namespace, Name: p.Name}, &scratch); apierrors.IsNotFound(err) {
			break
		}
		time.Sleep(time.Second)
	}
	if err := k8s.Create(ctx, p); err != nil {
		return nil, fmt.Errorf("create probe pod %q: %w", name, err)
	}
	// Wait for Running
	deadline := time.Now().Add(2 * time.Minute)
	for time.Now().Before(deadline) {
		var got corev1.Pod
		if err := k8s.Get(ctx, types.NamespacedName{Namespace: p.Namespace, Name: p.Name}, &got); err == nil {
			if got.Status.Phase == corev1.PodRunning {
				return &probePod{name: p.Name, ns: p.Namespace}, nil
			}
		}
		time.Sleep(500 * time.Millisecond)
	}
	return nil, fmt.Errorf("probe pod %q never reached Running", name)
}

// exec runs a command in the probe pod and returns stdout. Latency is one
// SPDY round-trip plus command execution; bound it with the context deadline.
func (p *probePod) exec(ctx context.Context, cmd string) (string, error) {
	return p.execWithInput(ctx, cmd, "")
}

// execWithInput is exec with input on the command's stdin. A credential goes
// there and never in cmd, which is part of the request's URL.
func (p *probePod) execWithInput(ctx context.Context, cmd, input string) (string, error) {
	clientset, err := kubernetes.NewForConfig(restCfg)
	if err != nil {
		return "", fmt.Errorf("create clientset: %w", err)
	}
	req := clientset.CoreV1().RESTClient().Post().
		Resource("pods").
		Name(p.name).
		Namespace(p.ns).
		SubResource("exec").
		Param("container", "curl").
		Param("command", "sh").
		Param("command", "-c").
		Param("command", cmd).
		Param("stdout", "true").
		Param("stderr", "true")
	options := remotecommand.StreamOptions{}
	if input != "" {
		req.Param("stdin", "true")
		options.Stdin = strings.NewReader(input)
	}

	exec, err := remotecommand.NewSPDYExecutor(restCfg, "POST", req.URL())
	if err != nil {
		return "", fmt.Errorf("create executor: %w", err)
	}
	var stdout, stderr bytes.Buffer
	options.Stdout, options.Stderr = &stdout, &stderr
	if err := exec.StreamWithContext(ctx, options); err != nil {
		// On cancellation the executor can return before its stream copiers
		// finish, so the buffers are not read here.
		return "", fmt.Errorf("exec: %w", err)
	}
	return strings.TrimSpace(stdout.String()), nil
}

// T68. A gated API-key Agent's first revision is evaluated and passes before
// it is published; a revision whose answer prefix fails the suite holds with
// EvalFailed while the first one keeps answering every request through the
// gateway for 60 s; and a revision that restores the prefix and changes the
// metadata marker passes, is promoted, and answers 20 requests in a row once
// the route names it.
func TestARevisionIsEvaluatedBeforeItTakesTraffic(t *testing.T) {
	requireCluster(t)
	requireOperator(t)
	img := responderImage(t)
	gwNS, gwName := requireGateway(t)
	ctx := context.Background()
	ensureRunNamespace(t, ctx)
	ensureAPIKeys(t, ctx)

	const name = "gated"

	// PRESTART the probe pod BEFORE the Agent is created. This pod runs
	// `sleep 3600` and we exec curl into it, avoiding pod creation latency
	// on the hold-release path.
	probeName := "probe-" + name
	t.Cleanup(func() {
		// Best-effort cleanup: delete probe pod and release hold if still held.
		// Registered BEFORE anything that could fail, so it always runs.
		pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: probeName, Namespace: "assayd-e2e"}}
		_ = k8s.Delete(context.Background(), pod)
	})
	probe := startProbePod(t, ctx, probeName)

	// Resolve the HTTPRoute mapping now, before the eval can start, so the
	// read under the hold does not pay cold API discovery. NotFound is expected.
	if _, err := getEmittedRoute(ctx, t, name); err != nil && !apierrors.IsNotFound(err) {
		t.Fatalf("warm the HTTPRoute mapping: %v", err)
	}

	applyGateSuite(t, ctx, name+"-suite")
	// Start with a passing answer and RESPONDER_HOLD=true: the responder
	// will block at the first SendMessage until we POST /release, or until its
	// own 5s hold limit, which leaves headroom inside the operator's 10s case timeout. This holds
	// the eval case in flight so we can prove the route is not published yet.
	a := gatedAgent(name, img, name+"-suite",
		corev1.EnvVar{Name: "ANSWER_MARKER", Value: "first"},
		corev1.EnvVar{Name: "RESPONDER_HOLD", Value: "true"})
	createAgent(t, ctx, a)

	r1 := a.Spec
	wl := controller.WorkloadName(name, revision.MustHash(r1))
	waitAvailable(t, ctx, wl, 4*time.Minute)

	// Wait for the responder's /held to return 200, proving the eval case has
	// reached the responder and is blocked. The case timeout is 10s (default),
	// so we must release within that window.
	revisionSvcURL := fmt.Sprintf("http://%s.%s.svc.cluster.local:8080", wl, runNS)

	// Best-effort cleanup: release the hold if the test fails before the main
	// release. Uses its own deadline since t.Context() is cancelled by then.
	// Registered BEFORE waitHeld so a fatal in waitHeld or the route assertion
	// still attempts release. Idempotent: runs at most once via sync.OnceFunc.
	var released bool
	releaseOnce := sync.OnceFunc(func() {
		if !released {
			releaseHeldBestEffort(probe, revisionSvcURL)
		}
	})
	t.Cleanup(releaseOnce)

	waitHeldViaExec(t, ctx, probe, revisionSvcURL, 30*time.Second)

	// The route read and the release share one deadline, well inside the
	// eval case's 10s timeout that started before the hold was observed.
	heldCtx, heldCancel := context.WithTimeout(ctx, 6*time.Second)
	defer heldCancel()

	// While the case is held, the route must not be published: either NotFound
	// (operator creates no route until the first promotion) or no backendRefs.
	assertRouteNotPublishedOrMissing(t, heldCtx, name)

	// Release the held request so the eval can complete. Main path: check
	// exec success AND HTTP 200. Set released only on success so the cleanup
	// retry still runs if this fails.
	// /release answers 200 only if it ended a hold whose deadline had not
	// passed; with the matching Passed verdict checked below (a cancelled or
	// timed-out case cannot produce one), that proves the route read above
	// happened while the case was in flight. A 409 means the hold expired
	// first, so that proof is missing.
	if !releaseHeldChecked(heldCtx, probe, revisionSvcURL) {
		t.Fatalf("release did not end an active hold (exec error, or the hold expired before the " +
			"route read finished), so the route was not proven unpublished while the case was in flight")
	}
	released = true

	// Wait for the verdict to pass.
	waitForVerdict(t, ctx, name, r1, assaydv1alpha1.EvalVerdictPassed, 4*time.Minute)
	waitForAgent(t, ctx, name, 3*time.Minute, "the first revision promoted with EvalPassed", func(a *assaydv1alpha1.Agent) bool {
		return a.Status.ActiveRevision == revision.MustHash(r1) && gatesPassed(a, metav1.ConditionTrue, "EvalPassed")
	})
	waitForPublishedRoute(t, ctx, name, 3*time.Minute)
	assertServedUnderAPIKey(t, ctx, name)
	assertRouteNames(t, ctx, name, r1)

	gwSvc := gatewayService(t, ctx, gwNS, gwName)
	url := fmt.Sprintf("http://%s.%s.svc.cluster.local:8080", gwSvc, gwNS) + a2aSendMessage
	host := emittedHostname(t, name, "assayd-e2e")
	waitForMarker(t, ctx, "gated-first", url, host, "first")

	// The second revision changes only the prefix, so its answer to the case
	// is `held: hello` and the suite fails it. R2 must NOT have HOLD=true,
	// because each container starts fresh: R2 would block its eval case
	// indefinitely since we already released R1 and no one will release R2.
	r2 := editAgent(t, ctx, name, func(s *assaydv1alpha1.AgentSpec) {
		// Keep only AGENT_NAME, ANSWER_MARKER; add ANSWER_PREFIX; drop HOLD.
		var kept []corev1.EnvVar
		for _, e := range s.Runtime.Env {
			if e.Name != "RESPONDER_HOLD" {
				kept = append(kept, e)
			}
		}
		s.Runtime.Env = append(kept, corev1.EnvVar{Name: "ANSWER_PREFIX", Value: "held: "})
	})
	waitAvailable(t, ctx, controller.WorkloadName(name, revision.MustHash(r2)), 4*time.Minute)
	held := waitForVerdict(t, ctx, name, r2, assaydv1alpha1.EvalVerdictFailed, 4*time.Minute)
	if c := caseOutcome(held.Status.Eval, gateSuiteCase.ID); c != assaydv1alpha1.EvalCaseFailed {
		t.Errorf("the failed run records case %s as %q, not Failed: %+v", gateSuiteCase.ID, c, held.Status.Eval.Cases)
	}
	held = waitForAgent(t, ctx, name, 2*time.Minute, "the failed candidate held with EvalFailed", func(a *assaydv1alpha1.Agent) bool {
		return gatesPassed(a, metav1.ConditionFalse, "EvalFailed")
	})
	if held.Status.ActiveRevision != revision.MustHash(r1) || held.Status.CandidateRevision != revision.MustHash(r2) ||
		held.Status.Phase != assaydv1alpha1.PhaseHeld {
		t.Errorf("a failed candidate must hold, phase Held, with the first revision active: active=%s candidate=%s "+
			"phase=%s, want active=%s candidate=%s phase=Held", held.Status.ActiveRevision,
			held.Status.CandidateRevision, held.Status.Phase, revision.MustHash(r1), revision.MustHash(r2))
	}

	// For 60 s, every answer through the gateway is the first revision's.
	for i, ans := range answersThroughGateway(t, ctx, "gated-hold", url, host, 31, 2*time.Second) {
		if ans.code != "200" || ans.state != "TASK_STATE_COMPLETED" || ans.text != "echo: probe" || ans.marker != "first" {
			t.Errorf("answer %d through the gateway while the failed candidate held is not the first "+
				"revision's (HTTP 200, a completed task, `echo: probe`, marker first): %+v", i, ans)
		}
	}
	assertRouteNames(t, ctx, name, r1)

	// The third revision restores the prefix and changes the marker: it passes,
	// is promoted, and takes the traffic.
	r3 := editAgent(t, ctx, name, func(s *assaydv1alpha1.AgentSpec) {
		s.Runtime.Env = []corev1.EnvVar{{Name: "AGENT_NAME", Value: name}, {Name: "ANSWER_MARKER", Value: "third"}}
	})
	waitAvailable(t, ctx, controller.WorkloadName(name, revision.MustHash(r3)), 4*time.Minute)
	waitForVerdict(t, ctx, name, r3, assaydv1alpha1.EvalVerdictPassed, 4*time.Minute)
	waitForAgent(t, ctx, name, 3*time.Minute, "the third revision promoted with EvalPassed", func(a *assaydv1alpha1.Agent) bool {
		return a.Status.ActiveRevision == revision.MustHash(r3) && gatesPassed(a, metav1.ConditionTrue, "EvalPassed")
	})
	waitForRouteNames(t, ctx, name, r3, 2*time.Minute)
	waitForMarker(t, ctx, "gated-third", url, host, "third")
	for i, ans := range answersThroughGateway(t, ctx, "gated-third-run", url, host, 20, 0) {
		if ans.code != "200" || ans.state != "TASK_STATE_COMPLETED" || ans.text != "echo: probe" || ans.marker != "third" {
			t.Errorf("answer %d of 20 after the route named the third revision is not the third "+
				"revision's (HTTP 200, a completed task, `echo: probe`, marker third): %+v", i, ans)
		}
	}
}

// T69. A Gateway-level API-key policy stands while a new gated Agent's first
// revision passes its suite. The promotion is the gate's and does not wait for
// the route: the revision becomes active with EvalPassed. The route is
// design 03's, and its `Create` holds, unpublished, under
// PolicyApplyIncomplete=GatewayAuthPolicy, because an anonymous 401 the
// Gateway-level policy could have answered is not credited (design 03 A75).
// Once the policy goes, the route is published on the promoted revision.
//
// Clause 5 of §1.1's exemption is not what holds here: a `Create` is never
// exempt, and a new gated Agent has no transaction until its first revision
// is promoted, so the eval ran with nothing recorded beside it.
func TestAGatewayLevelPolicyHoldsTheCreateAfterTheGateHasPassed(t *testing.T) {
	requireCluster(t)
	requireOperator(t)
	img := responderImage(t)
	gwNS, gwName := requireGateway(t)
	ctx := context.Background()
	ensureRunNamespace(t, ctx)
	ensureAPIKeys(t, ctx)
	gp := applyGatewayLevelAuthPolicy(t, ctx, gwNS, gwName, "assayd-e2e-gated-gateway-auth")

	const name = "gwgated"
	applyGateSuite(t, ctx, name+"-suite")
	a := gatedAgent(name, img, name+"-suite", corev1.EnvVar{Name: "ANSWER_MARKER", Value: "gwgated"})
	createAgent(t, ctx, a)

	r1 := a.Spec
	waitAvailable(t, ctx, controller.WorkloadName(name, revision.MustHash(r1)), 4*time.Minute)
	waitForVerdict(t, ctx, name, r1, assaydv1alpha1.EvalVerdictPassed, 4*time.Minute)
	waitForAgent(t, ctx, name, 3*time.Minute, "the revision promoted with EvalPassed", func(a *assaydv1alpha1.Agent) bool {
		return a.Status.ActiveRevision == revision.MustHash(r1) && gatesPassed(a, metav1.ConditionTrue, "EvalPassed")
	})

	held := waitForReason(t, ctx, name, assaydv1alpha1.CondPolicyApplyIncomplete, "GatewayAuthPolicy", 3*time.Minute)
	if !strings.Contains(held.Message, gwNS+"/"+gp.GetName()) {
		t.Errorf("GatewayAuthPolicy does not name the policy: %s", held.Message)
	}
	var live assaydv1alpha1.Agent
	if err := k8s.Get(ctx, types.NamespacedName{Namespace: "assayd-e2e", Name: name}, &live); err != nil {
		t.Fatal(err)
	}
	if tx := live.Status.Auth.Transaction; tx == nil || tx.Kind != "Create" || tx.Stage != "ProbingAfter" ||
		tx.Probe == nil || tx.Probe.After == nil || *tx.Probe.After != 401 {
		t.Errorf("the Create is not held at ProbingAfter on the Gateway's 401: %+v", live.Status.Auth)
	}
	if live.Status.ActiveRevision != revision.MustHash(r1) || !gatesPassed(&live, metav1.ConditionTrue, "EvalPassed") {
		t.Errorf("the held Create took the promotion back: active=%q conditions=%+v",
			live.Status.ActiveRevision, live.Status.Conditions)
	}
	assertRouteUnpublished(t, ctx, name)

	if err := k8s.Delete(ctx, gp.DeepCopy()); err != nil {
		t.Fatalf("remove the Gateway-level policy: %v", err)
	}
	waitForPublishedRoute(t, ctx, name, 3*time.Minute)
	assertServedUnderAPIKey(t, ctx, name)
	assertRouteNames(t, ctx, name, r1)

	gwSvc := gatewayService(t, ctx, gwNS, gwName)
	url := fmt.Sprintf("http://%s.%s.svc.cluster.local:8080", gwSvc, gwNS) + a2aSendMessage
	host := emittedHostname(t, name, "assayd-e2e")
	waitForCode(t, ctx, "gwgated-anon", url, host, sendMessage("anonymous"), "401", 2*time.Minute,
		"an anonymous caller of the published route must be refused by <agent>-auth")
	waitForMarker(t, ctx, "gwgated", url, host, "gwgated")
}

// Design 33. An Agent whose container speaks only A2A's JSON-RPC binding is
// gated like any other: its first revision answers the suite and is promoted,
// and a revision whose answer is wrong is held, EvalFailed, with the first one
// still active. The responder in this mode answers 404 at /message:send, so
// neither verdict can come from an HTTP+JSON request, and the held case is
// recorded as Mismatch: the answer was read, and it was the wrong one.
func TestAJSONRPCAgentIsGatedOnItsAnswers(t *testing.T) {
	requireCluster(t)
	requireOperator(t)
	img := responderImage(t)
	requireGateway(t)
	ctx := context.Background()
	ensureRunNamespace(t, ctx)
	ensureAPIKeys(t, ctx)

	const name = "rpcgated"
	applyGateSuite(t, ctx, name+"-suite")
	a := gatedAgent(name, img, name+"-suite", corev1.EnvVar{Name: "A2A_BINDING", Value: "JSONRPC"})
	createAgent(t, ctx, a)

	r1 := a.Spec
	waitAvailable(t, ctx, controller.WorkloadName(name, revision.MustHash(r1)), 4*time.Minute)
	passed := waitForVerdict(t, ctx, name, r1, assaydv1alpha1.EvalVerdictPassed, 4*time.Minute)
	if got := passed.Status.Eval.EndpointPath; got != "/rpc" {
		t.Errorf("the eval sent to %q, want the JSON-RPC path the card declares, /rpc", got)
	}
	waitForAgent(t, ctx, name, 3*time.Minute, "the first revision promoted with EvalPassed", func(a *assaydv1alpha1.Agent) bool {
		return a.Status.ActiveRevision == revision.MustHash(r1) && gatesPassed(a, metav1.ConditionTrue, "EvalPassed")
	})
	waitForPublishedRoute(t, ctx, name, 3*time.Minute)

	r2 := editAgent(t, ctx, name, func(s *assaydv1alpha1.AgentSpec) {
		s.Runtime.Env = append(s.Runtime.Env, corev1.EnvVar{Name: "ANSWER_PREFIX", Value: "held: "})
	})
	waitAvailable(t, ctx, controller.WorkloadName(name, revision.MustHash(r2)), 4*time.Minute)
	failed := waitForVerdict(t, ctx, name, r2, assaydv1alpha1.EvalVerdictFailed, 4*time.Minute)
	for _, c := range failed.Status.Eval.Cases {
		if c.Outcome != assaydv1alpha1.EvalCaseFailed || c.Reason != "Mismatch" {
			t.Errorf("case %s is %s/%s, want Failed/Mismatch", c.ID, c.Outcome, c.Reason)
		}
	}
	held := waitForAgent(t, ctx, name, 2*time.Minute, "the failed candidate held with EvalFailed", func(a *assaydv1alpha1.Agent) bool {
		return gatesPassed(a, metav1.ConditionFalse, "EvalFailed")
	})
	if held.Status.ActiveRevision != revision.MustHash(r1) || held.Status.Phase != assaydv1alpha1.PhaseHeld {
		t.Errorf("active=%s phase=%s after the failure, want %s, Held", held.Status.ActiveRevision,
			held.Status.Phase, revision.MustHash(r1))
	}
	assertRouteNames(t, ctx, name, r1)
}

// applyGateSuite writes the one-case suite every row here gates on, as the
// cluster's administrator, who passes assayd-evalsuite-writers.
func applyGateSuite(t *testing.T, ctx context.Context, name string) {
	t.Helper()
	s := &assaydv1alpha1.EvalSuite{ObjectMeta: metav1.ObjectMeta{Namespace: "assayd-e2e", Name: name},
		Spec: assaydv1alpha1.EvalSuiteSpec{Dataset: assaydv1alpha1.EvalDataset{
			Cases: []assaydv1alpha1.EvalCase{gateSuiteCase}}}}
	_ = k8s.Delete(ctx, s.DeepCopy())
	if r := waitGone(t, ctx, client.ObjectKeyFromObject(s), time.Minute, func() client.Object { return &assaydv1alpha1.EvalSuite{} }); !r.gone {
		if r.lastErr != nil {
			t.Fatalf("could not confirm EvalSuite %s deletion: %v", name, r.lastErr)
		}
		t.Fatalf("EvalSuite %s still exists after 1m, finalizers=%v", name, r.finalizers)
	}
	if err := k8s.Create(ctx, s.DeepCopy()); err != nil {
		t.Fatalf("create EvalSuite %s: %v", name, err)
	}
	t.Cleanup(func() { _ = k8s.Delete(context.Background(), s.DeepCopy()) })
}

// gatedAgent is an API-key Agent (no expose block) running the responder and
// gating on suite.
func gatedAgent(name, img, suite string, env ...corev1.EnvVar) *assaydv1alpha1.Agent {
	return &assaydv1alpha1.Agent{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "assayd-e2e"},
		Spec: assaydv1alpha1.AgentSpec{
			Runtime: &assaydv1alpha1.AgentRuntime{Image: img,
				Env: append([]corev1.EnvVar{{Name: "AGENT_NAME", Value: name}}, env...)},
			Gates: []assaydv1alpha1.GateRef{{EvalSuiteRef: suite}},
		},
	}
}

// createAgent creates a after removing any previous run's, and deletes it on
// cleanup, waiting for it to go so the next run starts clean.
func createAgent(t *testing.T, ctx context.Context, a *assaydv1alpha1.Agent) {
	t.Helper()
	_ = k8s.Delete(ctx, a.DeepCopy())
	if r := waitGone(t, ctx, client.ObjectKeyFromObject(a), 2*time.Minute, func() client.Object { return &assaydv1alpha1.Agent{} }); !r.gone {
		if r.lastErr != nil {
			t.Fatalf("could not confirm Agent %s deletion: %v", a.Name, r.lastErr)
		}
		t.Fatalf("Agent %s still exists after 2m, finalizers=%v", a.Name, r.finalizers)
	}
	if err := k8s.Create(ctx, a); err != nil {
		t.Fatalf("create agent %s: %v", a.Name, err)
	}
	t.Cleanup(func() { _ = k8s.Delete(context.Background(), a.DeepCopy()) })
}

// editAgent applies edit to the live Agent's spec and returns the spec it
// wrote, from which the test derives the revision the edit mints.
func editAgent(t *testing.T, ctx context.Context, name string, edit func(*assaydv1alpha1.AgentSpec)) assaydv1alpha1.AgentSpec {
	t.Helper()
	var spec assaydv1alpha1.AgentSpec
	if err := retry.RetryOnConflict(retry.DefaultRetry, func() error {
		var live assaydv1alpha1.Agent
		if err := k8s.Get(ctx, types.NamespacedName{Namespace: "assayd-e2e", Name: name}, &live); err != nil {
			return err
		}
		edit(&live.Spec)
		if err := k8s.Update(ctx, &live); err != nil {
			return err
		}
		spec = live.Spec
		return nil
	}); err != nil {
		t.Fatalf("edit agent %s: %v", name, err)
	}
	return spec
}

// waitForAgent polls the Agent until ok holds, and fails with its status
// otherwise.
func waitForAgent(t *testing.T, ctx context.Context, name string, d time.Duration, what string,
	ok func(*assaydv1alpha1.Agent) bool) *assaydv1alpha1.Agent {
	t.Helper()
	deadline := time.Now().Add(d)
	var a assaydv1alpha1.Agent
	for time.Now().Before(deadline) {
		if err := k8s.Get(ctx, types.NamespacedName{Namespace: "assayd-e2e", Name: name}, &a); err == nil && ok(&a) {
			return &a
		}
		time.Sleep(2 * time.Second)
	}
	var conds []string
	for _, c := range a.Status.Conditions {
		conds = append(conds, fmt.Sprintf("%s=%s/%s: %s", c.Type, c.Status, c.Reason, c.Message))
	}
	t.Fatalf("%s: not reached within %s. phase=%s active=%s candidate=%s eval=%+v auth=%+v conditions:\n%s",
		what, d, a.Status.Phase, a.Status.ActiveRevision, a.Status.CandidateRevision, a.Status.Eval,
		a.Status.Auth, strings.Join(conds, "\n"))
	return nil
}

// gateSuiteSpec is the spec of the suite every row here gates on, used to compute
// the expected digest.
var gateSuiteSpec = assaydv1alpha1.EvalSuiteSpec{Dataset: assaydv1alpha1.EvalDataset{
	Cases: []assaydv1alpha1.EvalCase{gateSuiteCase}}}

// waitForVerdict waits until status.eval records verdict for the revision
// spec mints, by its full digest and against the suite in force (with the
// exact suite digest, computed the same way the operator does), with every
// case of the suite recorded. A verdict is the eval controller's alone, so this
// is where a run that sent no case shows.
func waitForVerdict(t *testing.T, ctx context.Context, name string, spec assaydv1alpha1.AgentSpec,
	verdict assaydv1alpha1.EvalVerdict, d time.Duration) *assaydv1alpha1.Agent {
	t.Helper()
	revDigest := revision.MustDigest(spec)
	expectedSuiteDigest, err := evalsuite.Digest(gateSuiteSpec)
	if err != nil {
		t.Fatalf("compute expected suite digest: %v", err)
	}
	return waitForAgent(t, ctx, name, d, fmt.Sprintf("status.eval records %s for revision %s against suite digest %s",
		verdict, revision.MustHash(spec), expectedSuiteDigest[:12]), func(a *assaydv1alpha1.Agent) bool {
		e := a.Status.Eval
		return e != nil && e.RevisionDigest == revDigest && e.Verdict == verdict &&
			e.SuiteDigest == expectedSuiteDigest && caseOutcome(e, gateSuiteCase.ID) != ""
	})
}

// caseOutcome is the recorded outcome of case id, or empty.
func caseOutcome(e *assaydv1alpha1.EvalStatus, id string) assaydv1alpha1.EvalCaseOutcome {
	if e == nil {
		return ""
	}
	for _, c := range e.Cases {
		if c.ID == id && c.Outcome != assaydv1alpha1.EvalCaseSending {
			return c.Outcome
		}
	}
	return ""
}

func gatesPassed(a *assaydv1alpha1.Agent, status metav1.ConditionStatus, reason string) bool {
	for _, c := range a.Status.Conditions {
		if c.Type == string(assaydv1alpha1.CondGatesPassed) {
			return c.Status == status && c.Reason == reason
		}
	}
	return false
}

// routeBackends returns the names of the serving route's backendRefs.
func routeBackends(t *testing.T, ctx context.Context, name string) []string {
	t.Helper()
	rt, err := getEmittedRoute(ctx, t, name)
	if err != nil {
		t.Fatalf("read %s's route: %v", name, err)
	}
	var names []string
	rules, _, _ := unstructured.NestedSlice(rt.Object, "spec", "rules")
	for _, rule := range rules {
		refs, _, _ := unstructured.NestedSlice(rule.(map[string]any), "backendRefs")
		for _, ref := range refs {
			n, _, _ := unstructured.NestedString(ref.(map[string]any), "name")
			names = append(names, n)
		}
	}
	return names
}

// assertRouteNames requires the route's one backendRef to name the revision
// spec mints.
func assertRouteNames(t *testing.T, ctx context.Context, name string, spec assaydv1alpha1.AgentSpec) {
	t.Helper()
	want := controller.WorkloadName(name, revision.MustHash(spec))
	if got := routeBackends(t, ctx, name); len(got) != 1 || got[0] != want {
		t.Errorf("%s's route names %v, want exactly [%s]", name, got, want)
	}
}

func waitForRouteNames(t *testing.T, ctx context.Context, name string, spec assaydv1alpha1.AgentSpec, d time.Duration) {
	t.Helper()
	want := controller.WorkloadName(name, revision.MustHash(spec))
	deadline := time.Now().Add(d)
	var got []string
	for time.Now().Before(deadline) {
		if got = routeBackends(t, ctx, name); len(got) == 1 && got[0] == want {
			return
		}
		time.Sleep(2 * time.Second)
	}
	t.Fatalf("%s's route never named %s within %s; it names %v", name, want, d, got)
}

// assertRouteUnpublished requires the route to exist and carry no backendRefs.
func assertRouteUnpublished(t *testing.T, ctx context.Context, name string) {
	t.Helper()
	if got := routeBackends(t, ctx, name); len(got) > 0 {
		t.Fatalf("%s's route was published on a 401 the Gateway-level policy could have answered: %v", name, got)
	}
}

// assertRouteNotPublishedOrMissing accepts NotFound (no route created yet) OR
// a route with no backendRefs (route exists but unpublished). This is weaker
// than assertRouteUnpublished and is used while the first eval is pending,
// before the first promotion - the operator deliberately creates no route
// until then (internal/controller/authtxn.go).
func assertRouteNotPublishedOrMissing(t *testing.T, ctx context.Context, name string) {
	t.Helper()
	rt, err := getEmittedRoute(ctx, t, name)
	if apierrors.IsNotFound(err) {
		// No route yet - this is acceptable while eval is pending
		return
	}
	if err != nil {
		t.Fatalf("read %s's route: %v", name, err)
	}
	// Route exists; it must have no backends
	var names []string
	rules, _, _ := unstructured.NestedSlice(rt.Object, "spec", "rules")
	for _, rule := range rules {
		refs, _, _ := unstructured.NestedSlice(rule.(map[string]any), "backendRefs")
		for _, ref := range refs {
			n, _, _ := unstructured.NestedString(ref.(map[string]any), "name")
			names = append(names, n)
		}
	}
	if len(names) > 0 {
		t.Fatalf("%s's route has backends before the first verdict: %v", name, names)
	}
}

// waitHeldViaExec polls the responder's /held endpoint via exec into a
// pre-started probe pod until it returns 200. This proves the eval case has
// reached the responder and is held in flight.
//
// Latency is bounded by: one exec round-trip per poll (5s deadline), 200ms
// poll interval, and the overall deadline d. The route read and release exec
// are separate steps outside this function.
func waitHeldViaExec(t *testing.T, ctx context.Context, probe *probePod, revisionSvcURL string, d time.Duration) {
	t.Helper()
	overallDeadline := time.Now().Add(d)
	var lastResult string
	for time.Now().Before(overallDeadline) {
		// Each exec is bounded by 5s and by the overall deadline; curl itself
		// has a 2s max-time.
		execCtx, cancel := context.WithDeadline(ctx, earliest(time.Now().Add(5*time.Second), overallDeadline))
		cmd := fmt.Sprintf("curl -sS --max-time 2 -o /dev/null -w '%%{http_code}' %s/held", revisionSvcURL)
		result, err := probe.exec(execCtx, cmd)
		cancel()
		if err == nil && strings.TrimSpace(result) == "200" {
			return
		}
		if err != nil {
			lastResult = fmt.Sprintf("exec error: %v", err)
		} else {
			lastResult = result
		}
		time.Sleep(200 * time.Millisecond)
	}
	t.Fatalf("/held never returned 200 within %s (last: %q)", d, lastResult)
}

// releaseHeldChecked POSTs to the responder's /release endpoint via exec and
// returns true only if exec succeeds AND HTTP status is 200. For the main path.
func releaseHeldChecked(ctx context.Context, probe *probePod, revisionSvcURL string) bool {
	execCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	cmd := fmt.Sprintf("curl -sS --max-time 3 -X POST -o /dev/null -w '%%{http_code}' %s/release", revisionSvcURL)
	result, err := probe.exec(execCtx, cmd)
	return err == nil && strings.TrimSpace(result) == "200"
}

// releaseHeldBestEffort is for t.Cleanup: uses its own deadline (t.Context is
// cancelled by then) and ignores errors. Idempotent: calling after release is a no-op.
func releaseHeldBestEffort(probe *probePod, revisionSvcURL string) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	cmd := fmt.Sprintf("curl -sS --max-time 5 -X POST %s/release", revisionSvcURL)
	_, _ = probe.exec(ctx, cmd)
}

// gatewayAnswer is one answer through the gateway, reduced to what tells
// revisions apart.
type gatewayAnswer struct{ code, state, text, marker string }

var (
	answerCodeRe   = regexp.MustCompile(`HTTP([0-9]{3})`)
	answerStateRe  = regexp.MustCompile(`"state":"([A-Z_]*)"`)
	answerTextRe   = regexp.MustCompile(`"text":"([^"]*)"`)
	answerMarkerRe = regexp.MustCompile(`"marker":"([^"]*)"`)
)

// answersThroughGateway sends n SendMessage requests carrying `probe` through
// the gateway with the permitted key, from ONE pod, every interval, and
// returns each answer. Only the status, the task's state, the first text and
// the marker are kept, because the termination message is capped at 4 KiB.
func answersThroughGateway(t *testing.T, ctx context.Context, tag, url, host string, n int,
	every time.Duration) []gatewayAnswer {
	t.Helper()
	cmd := fmt.Sprintf(
		"for i in $(seq 1 %d); do "+
			"r=$(curl -sS --max-time 10 -X POST -H 'Host: %s' -H 'Authorization: Bearer %s' "+
			"-H 'Content-Type: application/json' -H 'A2A-Version: 1.0' "+
			"-d '{\"message\":{\"messageId\":\"g-'$i'\",\"role\":\"ROLE_USER\",\"parts\":[{\"text\":\"probe\"}]}}' "+
			"-w ' HTTP%%{http_code}' %s 2>&1); "+
			"echo \"$(echo \"$r\" | grep -o 'HTTP[0-9]*$') $(echo \"$r\" | grep -o '\"state\":\"[A-Z_]*\"') "+
			"$(echo \"$r\" | grep -o '\"text\":\"[^\"]*\"' | head -1) $(echo \"$r\" | grep -o '\"marker\":\"[^\"]*\"')\"; "+
			"sleep %d; done > /dev/termination-log; exit 0",
		n, host, permittedKey, url, int(every.Seconds()))
	body := runProbe(t, ctx, tag, cmd)
	var out []gatewayAnswer
	for _, line := range strings.Split(body, "\n") {
		if strings.TrimSpace(line) == "" {
			continue
		}
		var a gatewayAnswer
		if m := answerCodeRe.FindStringSubmatch(line); m != nil {
			a.code = m[1]
		}
		if m := answerStateRe.FindStringSubmatch(line); m != nil {
			a.state = m[1]
		}
		if m := answerTextRe.FindStringSubmatch(line); m != nil {
			a.text = m[1]
		}
		if m := answerMarkerRe.FindStringSubmatch(line); m != nil {
			a.marker = m[1]
		}
		out = append(out, a)
	}
	if len(out) != n {
		t.Fatalf("%s: %d of %d requests left an answer line; the probe returned %q", tag, len(out), n, body)
	}
	return out
}

// waitForMarker waits until an answer through the gateway with the permitted
// key carries marker. The proxy takes a moment to follow a route the operator
// has written, and the key set to be read.
func waitForMarker(t *testing.T, ctx context.Context, tag, url, host, marker string) {
	t.Helper()
	deadline := time.Now().Add(3 * time.Minute)
	var last []gatewayAnswer
	for i := 0; time.Now().Before(deadline); i++ {
		last = answersThroughGateway(t, ctx, fmt.Sprintf("%s-%d", tag, i), url, host, 1, 0)
		if a := last[0]; a.code == "200" && a.state == "TASK_STATE_COMPLETED" && a.marker == marker {
			return
		}
		time.Sleep(5 * time.Second)
	}
	t.Fatalf("no answer through the gateway carried marker %q within three minutes; the last was %+v", marker, last)
}

// earliest returns the earlier of two times.
func earliest(a, b time.Time) time.Time {
	if a.Before(b) {
		return a
	}
	return b
}
