// SPDX-FileCopyrightText: 2026 Quinyte
// SPDX-License-Identifier: Apache-2.0

package e2e

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	assaydv1alpha1 "github.com/Quinyte/assayd/api/v1alpha1"
	"github.com/Quinyte/assayd/internal/compiler"
	"github.com/Quinyte/assayd/internal/controller"
	"github.com/Quinyte/assayd/internal/revision"
)

// What design 37 §3, §4 and §7 say of a called Agent beyond the rows of §5:
// which code a caller gets where there is nothing to call, what the gateway's
// log says of a refusal, and the limits a removal and a deletion have.
func TestWhatTheAgentsAddressAnswersAtItsEdges(t *testing.T) {
	const called, kept, removed = "a2aedge", "a2aedgeone", "a2aedgetwo"
	ctx := context.Background()
	f, img, _ := newToolCallers(t, ctx, "probe-agents-edge")
	ensureRunNamespace(t, ctx)
	ensureAPIKeys(t, ctx)

	for _, name := range []string{kept, removed} {
		createAgent(t, ctx, callerAgent(name, img))
	}
	// The first message it gets is held until the test releases it.
	a := calledAgentWith(called, img, kept, removed)
	a.Spec.Runtime.Env = append(a.Spec.Runtime.Env,
		corev1.EnvVar{Name: "RESPONDER_HOLD", Value: "true"}, corev1.EnvVar{Name: "RESPONDER_HOLD_MAX", Value: "2m"})
	createAgent(t, ctx, a)
	workload := controller.WorkloadName(called, revision.MustHash(a.Spec))
	waitAvailable(t, ctx, workload, 4*time.Minute)
	f.waitCallersInForce(t, ctx, called)
	host := f.agentsHost(called)
	token := func(caller string) string { return f.agentToken(t, ctx, caller, host) }

	t.Run("a call under way when its caller is removed is still answered", func(t *testing.T) {
		pod := fmt.Sprintf("http://%s.%s.svc.cluster.local:8080", workload, f.runNS)
		t.Cleanup(func() { releaseHeldBestEffort(f.probe, pod) })
		credential := token(removed)
		done := make(chan agentAnswer, 1)
		go func() {
			var got agentAnswer
			// Until the proxy has the route, an attempt ends without reaching the Agent.
			for deadline := time.Now().Add(time.Minute); got.code != 200 && time.Now().Before(deadline); {
				got = f.callAgentAt(t, ctx, f.a2aURL, host, credential, 110*time.Second)
			}
			done <- got
		}()
		waitHeldViaExec(t, ctx, f.probe, pod, time.Minute)
		editAgent(t, ctx, called, func(s *assaydv1alpha1.AgentSpec) {
			s.Expose.A2A.AgentCallers = s.Expose.A2A.AgentCallers[:1]
		})
		f.agentSettles(t, ctx, host, credential, 403, "a new call of the caller that was removed")
		f.waitCallersInForce(t, ctx, called)
		select {
		case got := <-done:
			t.Fatalf("the call under way ended before it was released: %s", got)
		default:
		}
		if !releaseHeldChecked(ctx, f.probe, pod) {
			t.Fatal("nothing was held any more, so no call was under way when the caller was removed")
		}
		if got := <-done; got.code != 200 || got.metadata["agent"] != called {
			t.Errorf("the call under way when its caller was removed was not answered: %s", got)
		}
	})

	t.Run("the gateway's log names a refused caller and carries no token", func(t *testing.T) {
		credential := token(removed)
		since := time.Now().Add(-2 * time.Second)
		f.agentAnswers(t, ctx, host, credential, 403, "a caller that is not on the list")
		account := controller.ToolCallerAccountName(removed)
		var log string
		for deadline := time.Now().Add(30 * time.Second); time.Now().Before(deadline); time.Sleep(time.Second) {
			log = f.gatewayLog(t, ctx, since)
			if refusalNaming(log, host, account) != "" {
				break
			}
		}
		line := refusalNaming(log, host, account)
		if line == "" {
			t.Errorf("no line of the gateway's log has the 403 at %s and names %s", host, account)
		}
		if parts := strings.Split(credential, "."); strings.Contains(log, parts[len(parts)-1]) || strings.Contains(log, parts[1]) {
			t.Fatal("the gateway's log carries the caller's token, so no line of it is printed here")
		}
		t.Logf("the gateway's log of the refusal: %s", line)
	})

	t.Run("there is nothing at the address of an Agent that is not up", func(t *testing.T) {
		nobody := f.agentsHost("a2anobody")
		f.agentAnswers(t, ctx, nobody, f.agentToken(t, ctx, kept, nobody), 404, "an Agent that does not exist")

		repository, _, _ := strings.Cut(img, "@")
		neverUp := calledAgentWith("a2anever", repository+"@sha256:"+strings.Repeat("0", 64), kept)
		createAgent(t, ctx, neverUp)
		// Every Agent starts out Pending and without a route, so first see it fail.
		waitImageRefused(t, ctx, f.runNS, neverUp.Name)
		waitForReason(t, ctx, neverUp.Name, assaydv1alpha1.CondAgentCallersApplied, controller.ReasonAgentCallersPending, time.Minute)
		never := f.agentsHost(neverUp.Name)
		noAgentsRoute(t, ctx, f.runNS, neverUp.Name)
		f.agentAnswers(t, ctx, never, f.agentToken(t, ctx, kept, never), 404, "an Agent whose first Pod never starts")

		tools := strings.TrimSuffix(f.mcpURL, "/mcp") + a2aSendMessage
		if got := f.callAgentAt(t, ctx, tools, host, token(kept), 10*time.Second); got.code != 404 {
			t.Errorf("the agents host answers on the tools listener: %s", got)
		}
		f.agentAnswers(t, ctx, host, token(kept), 200, "control: the same call on the serving listener")
	})

	t.Run("until its check is in force, an Agent answers no other Agent", func(t *testing.T) {
		remove := f.applyAsOperator(t, ctx, f.foreignPolicy("agents-edge-override", "Override",
			map[string]any{"group": "gateway.networking.k8s.io", "kind": "Gateway", "name": f.gwName, "sectionName": "http"},
			map[string]any{"authorization": map[string]any{"action": "Allow",
				"policy": map[string]any{"matchExpressions": []any{"true"}}}}))
		waiting := calledAgentWith("a2awaiting", img, kept)
		createAgent(t, ctx, waiting)
		waitForReason(t, ctx, waiting.Name, assaydv1alpha1.CondAgentCallersApplied, controller.ReasonAgentCallersOverridden, 4*time.Minute)
		at := f.agentsHost(waiting.Name)
		noAgentsRoute(t, ctx, f.runNS, waiting.Name)
		f.agentAnswers(t, ctx, at, f.agentToken(t, ctx, kept, at), 404, "an Agent held back from the start")
		// Not listed, so a 200 at any moment is a route that was open before its
		// check. 500 is the route before it has a backend.
		watch := f.watchCaller(t, ctx, at, f.agentToken(t, ctx, removed, at))
		remove()
		f.waitCallersInForce(t, ctx, waiting.Name)
		f.agentSettles(t, ctx, at, f.agentToken(t, ctx, kept, at), 200, "a listed Agent, with its check in force")
		seen := watch()
		t.Logf("an Agent that is not on the list, while the route was published: %s", seen)
		if other := seen.otherThan(403, 404, 500); other != "" || seen.codes[404] == 0 || seen.codes[403] == 0 {
			t.Errorf("while the route was published, an Agent that is not on the list got %s: %s", other, seen)
		}
	})

	t.Run("an Agent made again under its name is the same caller", func(t *testing.T) {
		account := func() types.UID {
			sa := &corev1.ServiceAccount{}
			err := k8s.Get(ctx, client.ObjectKey{Namespace: f.runNS, Name: controller.ToolCallerAccountName(kept)}, sa)
			if err != nil && !apierrors.IsNotFound(err) {
				t.Fatalf("read %s's ServiceAccount: %v", kept, err)
			}
			return sa.UID
		}
		// The policy of the case above withdrew this Agent's route as well.
		f.waitCallersInForce(t, ctx, called)
		first, copied := account(), token(kept)
		f.agentSettles(t, ctx, host, copied, 200, "control: that token before its Agent is deleted")
		if err := k8s.Delete(ctx, callerAgent(kept, img)); err != nil {
			t.Fatalf("delete %s: %v", kept, err)
		}
		waitAgentGone(t, ctx, callerNS, kept)
		for deadline := time.Now().Add(time.Minute); account() == first && time.Now().Before(deadline); {
			time.Sleep(time.Second)
		}
		if now := account(); now != "" {
			t.Fatalf("the deleted Agent's ServiceAccount is still there: %s, was %s", now, first)
		}
		f.agentAnswers(t, ctx, host, copied, 200, "a token copied before its Agent was deleted")
		createAgent(t, ctx, callerAgent(kept, img))
		for deadline := time.Now().Add(time.Minute); account() == "" && time.Now().Before(deadline); {
			time.Sleep(time.Second)
		}
		if again := account(); again == "" || again == first {
			t.Fatalf("no new ServiceAccount for the Agent made again: %q, was %q", again, first)
		}
		f.agentAnswers(t, ctx, host, token(kept), 200, "the Agent made again under the same name")
	})
}

// waitImageRefused waits until the node has failed to pull the Agent's image.
func waitImageRefused(t *testing.T, ctx context.Context, ns, agent string) {
	t.Helper()
	var last string
	for deadline := time.Now().Add(2 * time.Minute); time.Now().Before(deadline); time.Sleep(time.Second) {
		var pods corev1.PodList
		if err := k8s.List(ctx, &pods, client.InNamespace(ns), client.MatchingLabels{controller.LabelAgent: agent}); err != nil {
			last = err.Error()
			continue
		}
		for _, p := range pods.Items {
			for _, c := range p.Status.ContainerStatuses {
				if w := c.State.Waiting; w != nil {
					if last = w.Reason; last == "ErrImagePull" || last == "ImagePullBackOff" {
						return
					}
				}
			}
		}
	}
	t.Fatalf("no Pod of %s failed to pull its image: %q", agent, last)
}

// noAgentsRoute fails when the Agent has a route for other Agents. A 404 alone
// could be a route that the proxy has not read yet.
func noAgentsRoute(t *testing.T, ctx context.Context, ns, agent string) {
	t.Helper()
	name, err := compiler.AgentsRouteName(agent)
	if err != nil {
		t.Fatal(err)
	}
	route := &unstructured.Unstructured{}
	route.SetGroupVersionKind(schema.GroupVersionKind{Group: "gateway.networking.k8s.io", Version: "v1", Kind: "HTTPRoute"})
	if err := k8s.Get(ctx, client.ObjectKey{Namespace: ns, Name: name}, route); !apierrors.IsNotFound(err) {
		t.Errorf("%s has a route for other Agents: %v", agent, err)
	}
}

// gatewayLog is the log since then of every Pod of the test Gateway. A cluster
// that ran this test before has the same names in older lines.
func (f *toolCallers) gatewayLog(t *testing.T, ctx context.Context, since time.Time) string {
	t.Helper()
	var pods corev1.PodList
	if err := k8s.List(ctx, &pods, client.InNamespace(f.gwNS), client.MatchingLabels{"gateway.networking.k8s.io/gateway-name": f.gwName}); err != nil || len(pods.Items) == 0 {
		t.Fatalf("list the Gateway's Pods: %v (%d)", err, len(pods.Items))
	}
	var all strings.Builder
	for _, p := range pods.Items {
		raw, err := f.clients.CoreV1().Pods(f.gwNS).GetLogs(p.Name, &corev1.PodLogOptions{SinceTime: &metav1.Time{Time: since}}).DoRaw(ctx)
		if err != nil {
			t.Fatalf("read the log of %s: %v", p.Name, err)
		}
		all.Write(raw)
	}
	return all.String()
}

// refusalNaming returns the log line of a 403 at host that names account.
func refusalNaming(log, host, account string) string {
	for _, line := range strings.Split(log, "\n") {
		if strings.Contains(line, host) && strings.Contains(line, "http.status=403") && strings.Contains(line, account) {
			return line
		}
	}
	return ""
}
