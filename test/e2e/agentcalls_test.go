// SPDX-FileCopyrightText: 2026 Quinyte
// SPDX-License-Identifier: Apache-2.0

package e2e

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	assaydv1alpha1 "github.com/Quinyte/assayd/api/v1alpha1"
	"github.com/Quinyte/assayd/internal/controller"
	"github.com/Quinyte/assayd/internal/revision"
)

// Design 37, both sides together: D1, and D10 for an Agent that also proves who
// it is to its tools. The Pods make the calls, with nothing but the variables
// and the tokens the operator gave them; agentcallers_test.go mints its own.
//
// Neither calling Agent has another way in: the called Agent's other address
// wants an API key, and no Pod here is given one.
func TestAnAgentCallsAnotherWithOnlyWhatIsInjected(t *testing.T) {
	const (
		called   = "a2aserves"
		listed   = "a2acalls"
		unlisted = "a2ashut"
		held     = "a2aheld"
	)
	ctx := context.Background()
	f, img, _ := newToolCallers(t, ctx, "probe-agent-calls")
	ensureRunNamespace(t, ctx)
	ensureAPIKeys(t, ctx)

	calls := func(name string) *assaydv1alpha1.Agent {
		a := callerAgent(name, img)
		a.Spec.Agents = []assaydv1alpha1.CalledAgent{{Name: called}}
		return a
	}
	noTools := calls(unlisted)
	noTools.Spec.Tools = nil
	agents := []*assaydv1alpha1.Agent{calledAgentWith(called, img, listed, held), calls(listed), noTools}
	for _, a := range agents {
		_ = k8s.Delete(ctx, a.DeepCopy())
	}
	for _, a := range agents {
		waitAgentGone(t, ctx, callerNS, a.Name)
		if err := k8s.Create(ctx, a); err != nil {
			t.Fatalf("create agent %s: %v", a.Name, err)
		}
		t.Cleanup(func() { _ = k8s.Delete(context.Background(), a) })
	}
	f.waitCallersInForce(t, ctx, called)
	f.waitApplied(t, ctx, listed)
	agentsHost, toolHost := f.agentsHost(called), f.host(listed)
	f.agentSettles(t, ctx, agentsHost, f.agentToken(t, ctx, listed, agentsHost), 200, "the address for Agents is up")

	// asker has a calling Agent call the other one, as part of its own task.
	n := 0
	asker := func(caller string) func() toolTask {
		assertRouteAccepted(t, ctx, waitForPublishedRoute(t, ctx, caller, 3*time.Minute), "")
		own := emittedHostname(t, caller, callerNS)
		askThroughGateway(t, ctx, caller+"-key", f.a2aURL, own, sendMessage("key check"))
		return func() toolTask {
			n++
			body := fmt.Sprintf(`{"message":{"messageId":"e2e-%d","role":"ROLE_USER","parts":[{"text":"hello"}],"metadata":{"callAgent":%q}}}`,
				time.Now().UnixNano(), called)
			return parseToolTask(t, httpInClusterHostKey(t, ctx, fmt.Sprintf("%s-calls-%d", caller, n), f.a2aURL, own, permittedKey, body))
		}
	}

	t.Run("a listed Agent's Pod is answered, and its token goes no further", func(t *testing.T) {
		got := asker(listed)()
		if got.State != "TASK_STATE_COMPLETED" || got.Agent != listed {
			t.Fatalf("%s did not get its call to %s answered: %+v", listed, called, got)
		}
		var answer struct {
			Task struct {
				Metadata map[string]string `json:"metadata"`
			} `json:"task"`
		}
		if err := json.Unmarshal([]byte(got.Artifact), &answer); err != nil {
			t.Fatalf("the answer it passed on is not a task: %v\n%s", err, got.Artifact)
		}
		if m := answer.Task.Metadata; m["agent"] != called || m["authorization"] != "false" {
			t.Errorf("want an answer of %s that saw no credential, got %v", called, m)
		}
	})

	t.Run("an unlisted Agent's Pod is refused", func(t *testing.T) {
		// It holds a token for the right Agent, so the list is what stops it.
		got := asker(unlisted)()
		if got.State != "TASK_STATE_FAILED" || !strings.Contains(got.StatusText, "got 403 ") {
			t.Errorf("want its call to %s refused with a 403, got %+v", called, got)
		}
	})

	t.Run("a version that is still held by its gate calls with the same rights", func(t *testing.T) {
		// Its answers fail the suite, so it is never promoted. The test makes it
		// call, not an eval, and it gets a real answer (design 37 §7).
		applyGateSuite(t, ctx, held+"-suite")
		a := gatedAgent(held, img, held+"-suite", corev1.EnvVar{Name: "ANSWER_PREFIX", Value: "held: "})
		a.Spec.Agents = []assaydv1alpha1.CalledAgent{{Name: called}}
		createAgent(t, ctx, a)
		workload := controller.WorkloadName(held, revision.MustHash(a.Spec))
		waitAvailable(t, ctx, workload, 4*time.Minute)
		waitForVerdict(t, ctx, held, a.Spec, assaydv1alpha1.EvalVerdictFailed, 4*time.Minute)
		pod := fmt.Sprintf("%s.%s.svc.cluster.local:8080", workload, f.runNS)
		body := fmt.Sprintf(`{"message":{"messageId":"e2e-held","role":"ROLE_USER","parts":[{"text":"hello"}],"metadata":{"callAgent":%q}}}`, called)
		got := parseToolTask(t, httpInClusterHostKey(t, ctx, held+"-calls", "http://"+pod+a2aSendMessage, pod, permittedKey, body))
		if got.State != "TASK_STATE_COMPLETED" || !strings.Contains(got.Artifact, called) {
			t.Errorf("%s's version under its gate did not get its call to %s answered: %+v", held, called, got)
		}
		var live assaydv1alpha1.Agent
		if err := k8s.Get(ctx, client.ObjectKeyFromObject(a), &live); err != nil || live.Status.ActiveRevision != "" {
			t.Errorf("want no version of %s promoted: %q, %v", held, live.Status.ActiveRevision, err)
		}
	})

	t.Run("tokens for tools and for Agents are apart", func(t *testing.T) {
		f.assertRunsAsItself(t, ctx, listed)
		var pods corev1.PodList
		if err := k8s.List(ctx, &pods, client.InNamespace(f.runNS), client.MatchingLabels{controller.LabelAgent: listed}); err != nil || len(pods.Items) == 0 {
			t.Fatalf("list %s's Pods: %v (%d)", listed, err, len(pods.Items))
		}
		audiences := map[string]int{}
		for _, v := range pods.Items[0].Spec.Volumes {
			if v.Projected == nil {
				continue
			}
			for _, s := range v.Projected.Sources {
				if s.ServiceAccountToken != nil {
					audiences[s.ServiceAccountToken.Audience]++
				}
			}
		}
		if len(audiences) != 2 || audiences[toolHost] != 1 || audiences[agentsHost] != 1 {
			t.Errorf("want one token for %s and one for %s, got %v", toolHost, agentsHost, audiences)
		}

		marker := fmt.Sprintf("agent-%d", time.Now().UnixNano())
		if got := f.bindingAsker(t, ctx, listed)("", "echo_text", marker); got.State != "TASK_STATE_COMPLETED" {
			t.Errorf("the Agent could not use its tool: %+v", got)
		} else {
			f.waitServerLogged(t, ctx, "mcpserver", marker)
		}
		f.agentAnswers(t, ctx, agentsHost, f.agentToken(t, ctx, listed, toolHost), 401, "its tool token at the other Agent's address")
		f.hostAnswers(t, ctx, toolHost, f.agentToken(t, ctx, listed, agentsHost), 401, "its token for the other Agent at its tools")
	})
}
