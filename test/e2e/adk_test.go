// SPDX-FileCopyrightText: 2026 Quinyte
// SPDX-License-Identifier: Apache-2.0

package e2e

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/yaml"

	assaydv1alpha1 "github.com/Quinyte/assayd/api/v1alpha1"
	"github.com/Quinyte/assayd/internal/controller"
	"github.com/Quinyte/assayd/internal/revision"
)

// The Google ADK example, from its own manifests (#338): an agent built with a
// framework assayd does not control, whose A2A server is ADK's with its default
// settings. Its first revision passes the suite and is published; the served
// agent then calls the tool it is allowed and is refused the one it is not; and
// the example's bad revision is held while the first keeps serving.
//
// The refusal has to be the gateway's. ADK refuses a tool that nothing declared
// with "not found" and sends nothing, so the example declares delete_everything
// and the answer must carry agentgateway's `unknown resource`.
func TestTheGoogleADKExampleIsGatedPublishedAndHeldToItsTools(t *testing.T) {
	requireCluster(t)
	requireOperator(t)
	responderImage(t) // skips where hack/e2e.sh has no registry to push images to
	adkImg, mcpImg := os.Getenv("ASSAYD_E2E_ADK_IMAGE"), os.Getenv("ASSAYD_E2E_MCP_IMAGE")
	if adkImg == "" || mcpImg == "" {
		t.Fatal("ASSAYD_E2E_ADK_IMAGE or ASSAYD_E2E_MCP_IMAGE is unset; `make e2e` builds both")
	}
	gwNS, gwName := requireGateway(t)
	ctx := context.Background()
	ensureRunNamespace(t, ctx)
	ensureAPIKeys(t, ctx)
	applyADKToolServer(t, ctx, gwNS, mcpImg)

	var suite assaydv1alpha1.EvalSuite
	adkManifest(t, "suite.yaml", "", "", &suite)
	suite.Namespace = "assayd-e2e"
	_ = k8s.Delete(ctx, suite.DeepCopy())
	if r := waitGone(t, ctx, client.ObjectKeyFromObject(&suite), time.Minute, func() client.Object { return &assaydv1alpha1.EvalSuite{} }); !r.gone {
		t.Fatalf("EvalSuite %s from an earlier run was not deleted: %v, finalizers=%v", suite.Name, r.lastErr, r.finalizers)
	}
	if err := k8s.Create(ctx, suite.DeepCopy()); err != nil {
		t.Fatalf("create EvalSuite %s: %v", suite.Name, err)
	}
	t.Cleanup(func() { _ = k8s.Delete(context.Background(), suite.DeepCopy()) })

	var a, bad assaydv1alpha1.Agent
	adkManifest(t, "agent.yaml", "AGENT_IMAGE", adkImg, &a)
	adkManifest(t, "bad-revision.yaml", "AGENT_IMAGE", adkImg, &bad)
	a.Namespace = "assayd-e2e"
	createAgent(t, ctx, &a)

	// The gate, on the first revision.
	r1 := a.Spec
	waitAvailable(t, ctx, controller.WorkloadName(a.Name, revision.MustHash(r1)), 4*time.Minute)
	waitForADKCase(t, ctx, a.Name, r1, assaydv1alpha1.EvalVerdictPassed, assaydv1alpha1.EvalCasePassed, "")
	waitForAgent(t, ctx, a.Name, 3*time.Minute, "the first revision promoted with EvalPassed", func(a *assaydv1alpha1.Agent) bool {
		return a.Status.ActiveRevision == revision.MustHash(r1) && gatesPassed(a, metav1.ConditionTrue, "EvalPassed")
	})
	waitForPublishedRoute(t, ctx, a.Name, 3*time.Minute)
	waitForAgent(t, ctx, a.Name, 3*time.Minute, "ToolPolicyApplied=True", func(a *assaydv1alpha1.Agent) bool {
		for _, c := range a.Status.Conditions {
			if c.Type == string(assaydv1alpha1.CondToolPolicyApplied) {
				return c.Status == metav1.ConditionTrue
			}
		}
		return false
	})

	// The gateway, with the first revision serving.
	const probeName = "probe-adk"
	t.Cleanup(func() {
		_ = k8s.Delete(context.Background(), &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Namespace: "assayd-e2e", Name: probeName}})
	})
	ask := adkCaller(startProbePod(t, ctx, probeName),
		fmt.Sprintf("http://%s.%s.svc.cluster.local:8080/", gatewayService(t, ctx, gwNS, gwName), gwNS),
		emittedHostname(t, a.Name, "assayd-e2e"))
	waitForADKAnswer(t, ctx, ask, "What is the capital of France?", "Paris")
	waitForADKAnswer(t, ctx, ask, "use echo_text: hello from ADK", "echo_text answered: echo: hello from ADK")
	refused, err := ask(ctx, "use delete_everything: x")
	if err != nil {
		t.Fatalf("ask the agent to call the tool it is not allowed: %v", err)
	}
	if !strings.HasPrefix(refused, "delete_everything failed: ") || !strings.Contains(refused, "unknown resource") {
		t.Errorf("under allowedTools %v the agent's delete_everything call came back as %q; "+
			"want the gateway's refusal, `unknown resource`", a.Spec.Tools[0].AllowedTools, refused)
	}

	// The gate, on the example's bad revision.
	r2 := editAgent(t, ctx, a.Name, func(s *assaydv1alpha1.AgentSpec) { *s = bad.Spec })
	waitAvailable(t, ctx, controller.WorkloadName(a.Name, revision.MustHash(r2)), 4*time.Minute)
	waitForADKCase(t, ctx, a.Name, r2, assaydv1alpha1.EvalVerdictFailed, assaydv1alpha1.EvalCaseFailed, "Mismatch")
	held := waitForAgent(t, ctx, a.Name, 2*time.Minute, "the bad revision held with EvalFailed", func(a *assaydv1alpha1.Agent) bool {
		return gatesPassed(a, metav1.ConditionFalse, "EvalFailed")
	})
	if held.Status.ActiveRevision != revision.MustHash(r1) || held.Status.Phase != assaydv1alpha1.PhaseHeld {
		t.Errorf("active=%s phase=%s after the failure, want %s, Held", held.Status.ActiveRevision,
			held.Status.Phase, revision.MustHash(r1))
	}
	assertRouteNames(t, ctx, a.Name, r1)
	if got, err := ask(ctx, "What is the capital of France?"); err != nil || got != "Paris" {
		t.Errorf("with the bad revision held, the agent answers %q (%v), want the first revision's Paris", got, err)
	}
}

// adkManifest decodes one of the example's manifests, strictly, with its image
// placeholder filled in as the guide fills it in.
func adkManifest(t *testing.T, file, placeholder, image string, into any) {
	t.Helper()
	if err := yaml.UnmarshalStrict(adkFile(t, file, placeholder, image), into); err != nil {
		t.Fatalf("decode %s: %v", file, err)
	}
}

func adkFile(t *testing.T, file, placeholder, image string) []byte {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join("..", "..", "examples", "google-adk", file))
	if err != nil {
		t.Fatal(err)
	}
	if placeholder == "" {
		return raw
	}
	line := []byte("image: " + placeholder + "\n")
	if n := bytes.Count(raw, line); n != 1 {
		t.Fatalf("%s has %d lines %q, want 1", file, n, line)
	}
	return bytes.Replace(raw, line, []byte("image: "+image+"\n"), 1)
}

// applyADKToolServer runs the example's tool server where the harness's Backend
// points, and waits for it.
func applyADKToolServer(t *testing.T, ctx context.Context, gwNS, image string) {
	t.Helper()
	docs := bytes.Split(adkFile(t, "tool-server.yaml", "TOOL_IMAGE", image), []byte("\n---\n"))
	if len(docs) != 2 {
		t.Fatalf("tool-server.yaml has %d documents, want a Deployment and a Service", len(docs))
	}
	var d appsv1.Deployment
	var svc corev1.Service
	for i, into := range []client.Object{&d, &svc} {
		if err := yaml.UnmarshalStrict(docs[i], into); err != nil {
			t.Fatalf("decode tool-server.yaml: %v", err)
		}
		into.SetNamespace(gwNS)
		_ = k8s.Delete(ctx, into.DeepCopyObject().(client.Object))
		if err := k8s.Create(ctx, into); err != nil {
			t.Fatalf("create the example's %T: %v", into, err)
		}
		t.Cleanup(func() { _ = k8s.Delete(context.Background(), into) })
	}
	deadline := time.Now().Add(3 * time.Minute)
	for time.Now().Before(deadline) {
		var got appsv1.Deployment
		if err := k8s.Get(ctx, types.NamespacedName{Namespace: gwNS, Name: d.Name}, &got); err == nil &&
			got.Status.AvailableReplicas >= 1 {
			return
		}
		time.Sleep(3 * time.Second)
	}
	t.Fatal("the example's tool server never became available")
}

// waitForADKCase waits for the verdict on the revision spec mints, reached on
// the example's one case ending in outcome, for reason.
func waitForADKCase(t *testing.T, ctx context.Context, name string, spec assaydv1alpha1.AgentSpec,
	verdict assaydv1alpha1.EvalVerdict, outcome assaydv1alpha1.EvalCaseOutcome, reason string) {
	t.Helper()
	waitForAgent(t, ctx, name, 4*time.Minute, fmt.Sprintf("status.eval records %s for revision %s on one case, %s/%s",
		verdict, revision.MustHash(spec), outcome, reason), func(a *assaydv1alpha1.Agent) bool {
		e := a.Status.Eval
		return e != nil && e.RevisionDigest == revision.MustDigest(spec) && e.Verdict == verdict &&
			len(e.Cases) == 1 && e.Cases[0].Outcome == outcome && e.Cases[0].Reason == reason
	})
}

// adkCaller returns a function that asks the agent one question through the
// gateway, as an A2A 1.0 JSON-RPC SendMessage with the permitted key, and
// returns the completed task's text.
func adkCaller(probe *probePod, url, host string) func(context.Context, string) (string, error) {
	return func(ctx context.Context, text string) (string, error) {
		body, err := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": "1", "method": "SendMessage",
			"params": map[string]any{"message": map[string]any{
				"messageId": fmt.Sprintf("e2e-%d", time.Now().UnixNano()), "role": "ROLE_USER",
				"parts": []map[string]any{{"text": text}}}}})
		if err != nil {
			return "", err
		}
		ctx, cancel := context.WithTimeout(ctx, 40*time.Second)
		defer cancel()
		reply, err := probe.exec(ctx, fmt.Sprintf(
			"curl -sS --max-time 30 -H 'Host: %s' -H 'Authorization: Bearer %s' -H 'Content-Type: application/json' "+
				"-H 'A2A-Version: 1.0' --data '%s' '%s'", host, permittedKey, body, url))
		if err != nil {
			return "", err
		}
		var out struct {
			Result struct {
				Task struct {
					Status    struct{ State string }
					Artifacts []struct{ Parts []struct{ Text string } }
				}
			}
		}
		if err := json.Unmarshal([]byte(reply), &out); err != nil {
			return "", fmt.Errorf("the reply is not JSON: %q", reply)
		}
		task := out.Result.Task
		if task.Status.State != "TASK_STATE_COMPLETED" || len(task.Artifacts) != 1 || len(task.Artifacts[0].Parts) != 1 {
			return "", fmt.Errorf("not a completed task with one text: %s", reply)
		}
		return task.Artifacts[0].Parts[0].Text, nil
	}
}

// waitForADKAnswer asks until the answer is want: the gateway takes a moment to
// read a new key set, and to resolve a new tool server.
func waitForADKAnswer(t *testing.T, ctx context.Context, ask func(context.Context, string) (string, error), question, want string) {
	t.Helper()
	var got string
	var err error
	for deadline := time.Now().Add(2 * time.Minute); time.Now().Before(deadline); time.Sleep(5 * time.Second) {
		if got, err = ask(ctx, question); err == nil && got == want {
			return
		}
	}
	t.Fatalf("asked %q through the gateway for two minutes, the agent last answered %q (%v), want %q", question, got, err, want)
}
