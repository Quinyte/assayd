// SPDX-FileCopyrightText: 2026 Quinyte
// SPDX-License-Identifier: Apache-2.0

package e2e

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"sigs.k8s.io/controller-runtime/pkg/client"

	assaydv1alpha1 "github.com/Quinyte/assayd/api/v1alpha1"
	"github.com/Quinyte/assayd/internal/compiler"
	"github.com/Quinyte/assayd/internal/controller"
	"github.com/Quinyte/assayd/internal/revision"
)

const (
	calledAgent    = "a2acalled"
	listedOne      = "a2aone"
	listedTwo      = "a2atwo"
	unlistedAgent  = "a2athree"
	agentAnswerMax = 2 * time.Minute
)

// Design 37, the called side: an Agent with `expose.a2a.agentCallers` takes
// calls from the Agents on that list, at a host of its own, and from no other.
//
// The rows are design 37 §5's D2 to D6 and D9. As in the tool rows, each
// refusal is falsified on the same route with the operator stopped. Tokens are
// minted by the cluster's TokenRequest for the callers' own ServiceAccounts;
// the callers exist only for those, so nothing waits for their Pods.
func TestAnAgentIsCalledOnlyByTheAgentsItLists(t *testing.T) {
	ctx := context.Background()
	f, img, _ := newToolCallers(t, ctx, "probe-agents")
	ensureRunNamespace(t, ctx)
	ensureAPIKeys(t, ctx)

	called := calledAgentWith(calledAgent, img, listedOne, listedTwo)
	callers := []string{listedOne, listedTwo, unlistedAgent}
	_ = k8s.Delete(ctx, called.DeepCopy())
	for _, name := range callers {
		_ = k8s.Delete(ctx, callerAgent(name, img))
	}
	for _, name := range callers {
		waitAgentGone(t, ctx, callerNS, name)
		a := callerAgent(name, img)
		if err := k8s.Create(ctx, a); err != nil {
			t.Fatalf("create agent %s: %v", name, err)
		}
		t.Cleanup(func() { _ = k8s.Delete(context.Background(), a) })
	}
	waitAgentGone(t, ctx, callerNS, calledAgent)
	if err := k8s.Create(ctx, called); err != nil {
		t.Fatalf("create agent %s: %v", calledAgent, err)
	}
	t.Cleanup(func() { _ = k8s.Delete(context.Background(), called) })
	first := revision.MustHash(called.Spec)
	waitAvailable(t, ctx, controller.WorkloadName(calledAgent, first), 4*time.Minute)
	applied := f.waitCallersInForce(t, ctx, calledAgent)
	if !strings.Contains(applied.Message, listedOne) || !strings.Contains(applied.Message, listedTwo) ||
		strings.Contains(applied.Message, unlistedAgent) {
		t.Errorf("AgentCallersApplied does not say which Agents may call: %q", applied.Message)
	}

	host := f.agentsHost(calledAgent)
	token := func(caller string) string { return f.agentToken(t, ctx, caller, host) }
	f.agentSettles(t, ctx, host, token(listedOne), 200, "a listed Agent")

	t.Run("a listed Agent is answered, and its token goes no further", func(t *testing.T) {
		for _, caller := range []string{listedOne, listedTwo} {
			got := f.callAgent(t, ctx, host, token(caller))
			if got.code != 200 || got.metadata["agent"] != calledAgent || got.metadata["authorization"] != "false" {
				t.Errorf("%s: want an answer of %s that saw no credential, got %s", caller, calledAgent, got)
			}
		}
	})

	namesake := &corev1.ServiceAccount{ObjectMeta: metav1.ObjectMeta{Namespace: callerNS, Name: controller.ToolCallerAccountName(listedOne)}}
	_ = k8s.Delete(ctx, namesake.DeepCopy())
	if err := k8s.Create(ctx, namesake.DeepCopy()); err != nil {
		t.Fatalf("create the ServiceAccount of the same name in %s: %v", callerNS, err)
	}
	t.Cleanup(func() { _ = k8s.Delete(context.Background(), namesake.DeepCopy()) })
	sameName := func() string { return f.token(t, ctx, callerNS, namesake.Name, host, 3600) }
	forAPIServer := func() string {
		return f.token(t, ctx, f.runNS, controller.ToolCallerAccountName(listedOne), "", 3600)
	}

	t.Run("another Agent is refused", func(t *testing.T) {
		f.agentAnswers(t, ctx, host, token(unlistedAgent), 403, "an Agent that is not on the list, with a token for this one")
		f.agentAnswers(t, ctx, host, sameName(), 403, "a ServiceAccount of a listed Agent's name in another namespace")
	})

	t.Run("a missing or misdirected token is refused", func(t *testing.T) {
		f.agentAnswers(t, ctx, host, "", 401, "no token")
		f.agentAnswers(t, ctx, host, f.agentToken(t, ctx, listedOne, f.agentsHost(unlistedAgent)), 401, "a listed Agent's token for another Agent")
		f.agentAnswers(t, ctx, host, f.agentToken(t, ctx, listedOne, f.host(listedOne)), 401, "a listed Agent's token for its tools")
		f.agentAnswers(t, ctx, host, forAPIServer(), 401, "a listed Agent's token for the API server")
	})

	t.Run("an Agent that lists none has no such host", func(t *testing.T) {
		other := f.agentsHost(unlistedAgent)
		f.agentAnswers(t, ctx, other, f.agentToken(t, ctx, listedOne, other), 404, "an Agent with no list")
	})

	t.Run("the address for API keys is as it was", func(t *testing.T) {
		waitForPublishedRoute(t, ctx, calledAgent, 3*time.Minute)
		own := emittedHostname(t, calledAgent, callerNS)
		f.agentSettles(t, ctx, own, permittedKey, 200, "an API key at the Agent's own address")
		f.agentAnswers(t, ctx, own, "", 401, "no key at the Agent's own address")
		f.agentAnswers(t, ctx, own, token(listedOne), 401, "a listed Agent's token at the Agent's own address")
		f.agentAnswers(t, ctx, host, permittedKey, 401, "an API key at the address for Agents")
	})

	allowAll := map[string]any{"authorization": map[string]any{
		"action": "Allow", "policy": map[string]any{"matchExpressions": []any{"true"}}}}
	onGateway := func(name, inheritance string, traffic map[string]any) *unstructured.Unstructured { // its serving listener
		return f.foreignPolicy(name, inheritance, map[string]any{"group": "gateway.networking.k8s.io", "kind": "Gateway",
			"name": f.gwName, "sectionName": "http"}, traffic)
	}
	onAllOfGateway := func(name, inheritance string, traffic map[string]any) *unstructured.Unstructured {
		return f.foreignPolicy(name, inheritance, map[string]any{"group": "gateway.networking.k8s.io", "kind": "Gateway",
			"name": f.gwName}, traffic)
	}
	routeName, err := compiler.AgentsRouteName(calledAgent)
	if err != nil {
		t.Fatal(err)
	}
	onRoute := func(name, inheritance string, traffic map[string]any) *unstructured.Unstructured {
		p := f.foreignPolicy(name, inheritance, map[string]any{"group": "gateway.networking.k8s.io", "kind": "HTTPRoute",
			"name": routeName}, traffic)
		p.SetNamespace(f.runNS)
		return p
	}

	t.Run("a policy that can remove the rule withdraws the route", func(t *testing.T) {
		for _, p := range []*unstructured.Unstructured{
			onGateway("agents-gw-override", "Override", allowAll),
			onAllOfGateway("agents-allgw-override", "Override", allowAll),
			onRoute("agents-route-override", "Override", allowAll),
		} {
			remove := f.applyAsOperator(t, ctx, p)
			c := waitForReason(t, ctx, calledAgent, assaydv1alpha1.CondAgentCallersApplied, controller.ReasonAgentCallersOverridden, 3*time.Minute)
			if c.Status != metav1.ConditionFalse || !strings.Contains(c.Message, p.GetNamespace()+"/"+p.GetName()) {
				t.Errorf("AgentCallersApplied does not name %s: %s %q", p.GetName(), c.Status, c.Message)
			}
			f.agentSettles(t, ctx, host, token(listedOne), 500, "with "+p.GetName()+", the route is withdrawn from everyone")
			remove()
			f.waitCallersInForce(t, ctx, calledAgent)
			f.agentSettles(t, ctx, host, token(listedOne), 200, "with "+p.GetName()+" gone, the route is back")
			f.agentAnswers(t, ctx, host, token(unlistedAgent), 403, "and it is checked")
		}
	})

	t.Run("a policy that adds a check of its own is reported", func(t *testing.T) {
		keys := map[string]any{"apiKeyAuthentication": map[string]any{"mode": "Optional", "configMapSelector": map[string]any{
			"matchLabels": map[string]any{compiler.APIKeySourceLabel: compiler.APIKeySourceValue}}}}
		remove := f.applyAsOperator(t, ctx, onGateway("agents-gw-check", "", keys))
		c := f.waitCallersMention(t, ctx, calledAgent, f.gwNS+"/agents-gw-check")
		if c.Status != metav1.ConditionTrue || c.Reason != controller.ReasonAgentCallersApplied {
			t.Errorf("another credential check changed more than the message: %s/%s %q", c.Status, c.Reason, c.Message)
		}
		// Reported and not withdrawn: a withdrawn route answers 500. What a listed
		// Agent gets is that policy's affair, so it is only logged.
		time.Sleep(5 * time.Second)
		for _, caller := range []string{listedOne, unlistedAgent} {
			got := f.callAgent(t, ctx, host, token(caller))
			if got.err != nil || got.code == 500 || (caller == unlistedAgent && got.code == 200) {
				t.Errorf("beside another credential check, %s got %s", caller, got)
			}
			t.Logf("beside another credential check, %s: %d", caller, got.code)
		}
		remove()
		f.agentSettles(t, ctx, host, token(listedOne), 200, "with that check gone, a listed Agent")
	})

	t.Run("each refusal is the policy's own", func(t *testing.T) {
		start := f.stopOperator(t, ctx)
		defer start()
		managed := gatewayPolicyObject(f.runNS, routeName)
		if err := k8s.Get(ctx, client.ObjectKeyFromObject(managed), managed); err != nil {
			t.Fatalf("read the agents policy: %v", err)
		}
		edit := func(what string, change func(traffic map[string]any)) (restore func()) {
			return f.editPolicy(t, ctx, managed, what, change)
		}

		restore := edit("no authorization rule", func(tr map[string]any) { delete(tr, "authorization") })
		f.agentSettles(t, ctx, host, token(unlistedAgent), 200, "without the rule, an Agent that is not on the list is answered")
		f.agentAnswers(t, ctx, host, sameName(), 200, "without the rule, so is the namesake")
		restore()

		restore = edit("no audience on the token check", func(tr map[string]any) {
			delete(tr["jwtAuthentication"].(map[string]any)["providers"].([]any)[0].(map[string]any), "audiences")
		})
		// 403: the token passes the check, and the rule repeats the audience.
		f.agentSettles(t, ctx, host, forAPIServer(), 403, "without the audience, a token for the API server passes the token check")
		restore()

		restore = edit("a token is optional, and no rule", func(tr map[string]any) {
			tr["jwtAuthentication"].(map[string]any)["mode"] = "Permissive"
			delete(tr, "authorization")
		})
		f.agentSettles(t, ctx, host, "", 200, "with an optional token and no rule, anyone is answered")
		restore()

		restore = edit("the token is passed on", func(tr map[string]any) {
			tr["jwtAuthentication"].(map[string]any)["preserveToken"] = true
		})
		f.agentSees(t, ctx, host, token(listedOne), "authorization", "true", "with preserveToken, the called Agent is sent the token")
		restore()
		f.agentSees(t, ctx, host, token(listedOne), "authorization", "false", "without it, the called Agent is not")

		// Why an Override withdraws the route: left published, it admits anyone.
		for _, p := range []*unstructured.Unstructured{
			onGateway("agents-gw-override", "Override", allowAll),
			onAllOfGateway("agents-allgw-override", "Override", allowAll),
			onRoute("agents-route-override", "Override", allowAll),
		} {
			remove := f.applyAsOperator(t, ctx, p)
			f.agentSettles(t, ctx, host, token(unlistedAgent), 200, "with the operator stopped, "+p.GetName()+" admits an unlisted Agent")
			remove()
			f.agentSettles(t, ctx, host, token(unlistedAgent), 403, "with "+p.GetName()+" gone, the rule is back")
		}

		// Why the two checks are on two routes: with the API-key check here
		// instead, a key is answered and a listed Agent is not.
		var own unstructured.Unstructured
		own.SetGroupVersionKind(managed.GroupVersionKind())
		authName, err := compiler.AuthPolicyName(calledAgent)
		if err != nil {
			t.Fatal(err)
		}
		if err := k8s.Get(ctx, client.ObjectKey{Namespace: f.runNS, Name: authName}, &own); err != nil {
			t.Fatalf("read the Agent's own policy: %v", err)
		}
		traffic := own.Object["spec"].(map[string]any)["traffic"].(map[string]any)
		restore = edit("the API-key check in place of the token check", func(tr map[string]any) {
			for k := range tr {
				delete(tr, k)
			}
			for k, v := range traffic {
				tr[k] = v
			}
		})
		f.agentSettles(t, ctx, host, permittedKey, 200, "with the API-key check here, an API key is answered")
		f.agentAnswers(t, ctx, host, token(listedOne), 401, "and a listed Agent is not")
		restore()

		// Left for the operator to find when it starts.
		_ = edit("an edit left behind", func(tr map[string]any) { delete(tr, "authorization") })
		f.agentSettles(t, ctx, host, token(unlistedAgent), 200, "control: the edit left behind admits an unlisted Agent")
	})

	t.Run("the operator repairs an edited check", func(t *testing.T) {
		f.agentSettles(t, ctx, host, token(unlistedAgent), 403, "with the operator back, an unlisted Agent is refused again")
		f.waitCallersInForce(t, ctx, calledAgent)
		f.agentSettles(t, ctx, host, token(listedOne), 200, "and a listed one is answered")
	})

	t.Run("a removed caller is refused and the other is not", func(t *testing.T) {
		before := f.podUIDs(t, ctx, calledAgent)
		watch := f.watchCaller(t, ctx, host, token(listedOne))
		watchKey := f.watchCaller(t, ctx, emittedHostname(t, calledAgent, callerNS), permittedKey)
		spec := editAgent(t, ctx, calledAgent, func(s *assaydv1alpha1.AgentSpec) {
			s.Expose.A2A.AgentCallers = s.Expose.A2A.AgentCallers[:1]
		})
		f.agentSettles(t, ctx, host, token(listedTwo), 403, "the caller that was removed")
		f.waitCallersInForce(t, ctx, calledAgent)
		f.agentSettles(t, ctx, host, token(listedOne), 200, "the caller that was kept")
		// The route is withdrawn from every Agent for a moment, and answers 500
		// then; the kept caller is never refused. The keys' address is untouched.
		kept, key := watch(), watchKey()
		t.Logf("the kept caller, while the list changed: %s", kept)
		if other := kept.otherThan(200, 500); other != "" || kept.codes[200] == 0 {
			t.Errorf("while the list changed, the caller that was kept also got %s: %s", other, kept)
		}
		t.Logf("an API-key caller, while the list changed: %s", key)
		if refused := key.any(401, 403, 404, 500); refused || key.codes[200] == 0 {
			t.Errorf("a change of the list reached the API-key callers: %s", key)
		}
		if got := revision.MustHash(spec); got != first {
			t.Errorf("the list is in the revision: %s became %s", first, got)
		}
		if after := f.podUIDs(t, ctx, calledAgent); after != before {
			t.Errorf("a change of the list replaced the Agent's Pods: %s, then %s", before, after)
		}
	})

	t.Run("while the operator is stopped, the old list stays in force", func(t *testing.T) {
		list := func(names ...string) {
			editAgent(t, ctx, calledAgent, func(s *assaydv1alpha1.AgentSpec) {
				s.Expose.A2A.AgentCallers = nil
				for _, name := range names {
					s.Expose.A2A.AgentCallers = append(s.Expose.A2A.AgentCallers, assaydv1alpha1.AgentCaller{Name: name})
				}
			})
		}
		list(listedOne, listedTwo)
		f.agentSettles(t, ctx, host, token(listedTwo), 200, "a caller added again")
		f.waitCallersInForce(t, ctx, calledAgent)
		start := f.stopOperator(t, ctx)
		defer start()
		list(listedOne)
		time.Sleep(5 * time.Second) // for whatever else could apply the edit
		f.agentAnswers(t, ctx, host, token(listedTwo), 200, "a caller removed while the operator is stopped")
		start()
		f.agentSettles(t, ctx, host, token(listedTwo), 403, "that caller, with the operator back")
		f.waitCallersInForce(t, ctx, calledAgent)
		f.agentSettles(t, ctx, host, token(listedOne), 200, "and the one that was kept")
	})

	t.Run("the route follows the serving revision, and the list does not", func(t *testing.T) {
		mark := func(value string) assaydv1alpha1.AgentSpec {
			return editAgent(t, ctx, calledAgent, func(s *assaydv1alpha1.AgentSpec) {
				s.Runtime.Env = []corev1.EnvVar{{Name: "AGENT_NAME", Value: calledAgent}, {Name: "ANSWER_MARKER", Value: value}}
			})
		}
		f.agentSees(t, ctx, host, token(listedOne), "marker", "one", "before any change, the first revision")
		var before assaydv1alpha1.Agent
		if err := k8s.Get(ctx, client.ObjectKey{Namespace: callerNS, Name: calledAgent}, &before); err != nil {
			t.Fatal(err)
		}
		watch := f.watchCaller(t, ctx, host, token(listedOne))
		second := revision.MustHash(mark("two"))
		if second == first {
			t.Fatal("the edit made no revision, so nothing below is measured")
		}
		f.agentSees(t, ctx, host, token(listedOne), "marker", "two", "after a new revision, that revision")
		pin := func(digest string) {
			editAgent(t, ctx, calledAgent, func(s *assaydv1alpha1.AgentSpec) {
				s.Release = &assaydv1alpha1.ReleaseSpec{TargetRevisionDigest: digest}
			})
		}
		pin(before.Status.ActiveRevisionDigest)
		f.agentSees(t, ctx, host, token(listedOne), "marker", "one", "pinned back to the first revision, that revision")
		f.agentAnswers(t, ctx, host, token(listedTwo), 403, "pinned back, the caller removed before it")
		pin("")
		f.agentSees(t, ctx, host, token(listedOne), "marker", "two", "with the pin gone, the second revision")
		if back := revision.MustHash(mark("one")); back != first {
			t.Fatalf("the edit back is revision %s, not the first, %s", back, first)
		}
		f.agentSees(t, ctx, host, token(listedOne), "marker", "one", "after going back, the first revision")
		moved := watch()
		t.Logf("a listed caller, through every move: %s", moved)
		// A route that was withdrawn or lost its check answers one of these. Nothing
		// promises that a Pod being replaced never costs a 502 or 503.
		if refused := moved.any(401, 403, 404, 500); refused || moved.codes[200] == 0 {
			t.Errorf("moving between revisions withdrew the route from a listed caller: %s", moved)
		}
		f.agentAnswers(t, ctx, host, token(listedTwo), 403, "after going back, the caller removed before it")
	})

	t.Run("removing the list removes the address", func(t *testing.T) {
		editAgent(t, ctx, calledAgent, func(s *assaydv1alpha1.AgentSpec) { s.Expose.A2A.AgentCallers = nil })
		f.agentSettles(t, ctx, host, token(listedOne), 404, "with the list gone")
		waitForAgent(t, ctx, calledAgent, time.Minute, "no record of the agents route and no condition", func(a *assaydv1alpha1.Agent) bool {
			for _, c := range a.Status.Conditions {
				if c.Type == string(assaydv1alpha1.CondAgentCallersApplied) {
					return false
				}
			}
			return a.Status.AgentCallers == nil
		})
		f.agentAnswers(t, ctx, emittedHostname(t, calledAgent, callerNS), permittedKey, 200, "an API key at the Agent's own address, still")
	})
}

// calledAgentWith is an API-key Agent that lists callers.
func calledAgentWith(name, img string, callers ...string) *assaydv1alpha1.Agent {
	a := &assaydv1alpha1.Agent{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: callerNS},
		Spec: assaydv1alpha1.AgentSpec{
			Runtime: &assaydv1alpha1.AgentRuntime{Image: img, Env: []corev1.EnvVar{
				{Name: "AGENT_NAME", Value: name}, {Name: "ANSWER_MARKER", Value: "one"}}},
			Expose: &assaydv1alpha1.ExposeSpec{A2A: &assaydv1alpha1.ExposeProtocol{Auth: "apikey"}},
		},
	}
	for _, c := range callers {
		a.Spec.Expose.A2A.AgentCallers = append(a.Spec.Expose.A2A.AgentCallers, assaydv1alpha1.AgentCaller{Name: c})
	}
	return a
}

// agentsHost is the host at which other Agents call agent.
func (f *toolCallers) agentsHost(agent string) string {
	return controller.GatewayConfig{HostnameSuffix: f.suffix}.AgentsHostname(agent, callerNS)
}

// agentToken is a token of caller's own ServiceAccount for one host.
func (f *toolCallers) agentToken(t *testing.T, ctx context.Context, caller, host string) string {
	t.Helper()
	return f.token(t, ctx, f.runNS, controller.ToolCallerAccountName(caller), host, 3600)
}

// agentAnswer is one answer to an A2A call.
type agentAnswer struct {
	code     int
	metadata map[string]string // the task's, when the Agent answered
	body     string
	err      error
}

func (a agentAnswer) String() string {
	if a.err != nil {
		return "no answer: " + a.err.Error()
	}
	return fmt.Sprintf("%d %.200q", a.code, a.body)
}

// callAgent sends one A2A message to host with credential as its bearer, when
// there is one. The credential goes to curl on stdin and is never logged.
func (f *toolCallers) callAgent(t *testing.T, ctx context.Context, host, credential string) agentAnswer {
	t.Helper()
	return f.callAgentAt(t, ctx, f.a2aURL, host, credential, 10*time.Second)
}

// callAgentAt is callAgent at any URL, waiting up to limit for the answer.
func (f *toolCallers) callAgentAt(t *testing.T, ctx context.Context, url, host, credential string, limit time.Duration) agentAnswer {
	t.Helper()
	bearer, input := "", ""
	if credential != "" {
		bearer, input = "-H @- ", "Authorization: Bearer "+credential+"\n"
	}
	bounded, cancel := context.WithTimeout(ctx, limit+10*time.Second)
	defer cancel()
	out, err := f.probe.execWithInput(bounded, fmt.Sprintf(`curl -sS --max-time %d %s-H 'Host: %s' -H 'Content-Type: application/json' `+
		`-H 'A2A-Version: 1.0' --data '%s' -w '\n%%{http_code}' '%s'`, int(limit.Seconds()), bearer, host, sendMessage("hello"), url), input)
	if err != nil {
		return agentAnswer{err: err}
	}
	body, code := splitCurl(out)
	got := agentAnswer{body: body}
	if got.code, got.err = strconv.Atoi(code); got.code == 200 {
		var res struct {
			Task struct {
				Metadata map[string]string `json:"metadata"`
			} `json:"task"`
		}
		got.err = json.Unmarshal([]byte(body), &res)
		got.metadata = res.Task.Metadata
	}
	return got
}

// agentAnswers requires one request's status, where nothing changed since the
// route last settled.
func (f *toolCallers) agentAnswers(t *testing.T, ctx context.Context, host, credential string, want int, why string) {
	t.Helper()
	got := f.callAgent(t, ctx, host, credential)
	if got.err != nil || got.code != want {
		t.Errorf("%s: want %d, got %s", why, want, got)
		return
	}
	t.Logf("%s: %d", why, got.code)
}

// agentSettles waits until the gateway has read a change: five answers in a row.
func (f *toolCallers) agentSettles(t *testing.T, ctx context.Context, host, credential string, want int, why string) {
	t.Helper()
	f.agentUntil(t, ctx, host, credential, why, strconv.Itoa(want), func(a agentAnswer) string { return strconv.Itoa(a.code) })
}

// agentSees waits until the called Agent answers with want in its task's
// metadata, five times in a row.
func (f *toolCallers) agentSees(t *testing.T, ctx context.Context, host, credential, key, want, why string) {
	t.Helper()
	f.agentUntil(t, ctx, host, credential, why, key+"="+want, func(a agentAnswer) string { return key + "=" + a.metadata[key] })
}

func (f *toolCallers) agentUntil(t *testing.T, ctx context.Context, host, credential, why, want string, read func(agentAnswer) string) {
	t.Helper()
	var got agentAnswer
	run := 0
	for deadline := time.Now().Add(agentAnswerMax); time.Now().Before(deadline); {
		if got = f.callAgent(t, ctx, host, credential); got.err == nil && read(got) == want {
			if run++; run == 5 {
				t.Logf("%s: %s", why, want)
				return
			}
			continue
		}
		run = 0
		time.Sleep(time.Second)
	}
	t.Fatalf("%s: never settled on %s; last answer %s", why, want, got)
}

// watched is what one caller was answered over a while. How long it was not
// answered 200 is a measurement for the log: the length is the gateway's and
// the machine's, and no row asserts one.
type watched struct {
	codes   map[int]int // 0 is a request that got no answer
	failing time.Duration
}

func (w watched) String() string {
	return fmt.Sprintf("answers %v; first to last failure %s", w.codes, w.failing.Round(10*time.Millisecond))
}

// any reports whether one of codes was answered.
func (w watched) any(codes ...int) bool {
	return slices.ContainsFunc(codes, func(code int) bool { return w.codes[code] > 0 })
}

// otherThan names the answers that are not one of codes. A request that got no
// answer is the probe's own trouble or the machine's, and is only logged.
func (w watched) otherThan(codes ...int) string {
	var other []string
	for code, n := range w.codes {
		if code != 0 && !slices.Contains(codes, code) {
			other = append(other, fmt.Sprintf("%d x %d", n, code))
		}
	}
	sort.Strings(other)
	return strings.Join(other, ", ")
}

// watchCaller calls host again and again until the returned function is called.
// It returns once the first call has ended.
func (f *toolCallers) watchCaller(t *testing.T, ctx context.Context, host, credential string) (stop func() watched) {
	t.Helper()
	ctx, cancel := context.WithCancel(ctx)
	done, begun := make(chan watched, 1), make(chan struct{})
	go func() {
		begin := sync.OnceFunc(func() { close(begun) })
		defer begin()
		w := watched{codes: map[int]int{}}
		var firstBad, lastBad time.Time
		for ctx.Err() == nil {
			at := time.Now()
			got := f.callAgent(t, ctx, host, credential)
			if ctx.Err() != nil {
				break
			}
			w.codes[got.code]++
			begin()
			if got.code != 200 {
				if firstBad.IsZero() {
					firstBad = at
				}
				lastBad = time.Now()
			}
		}
		w.failing = lastBad.Sub(firstBad)
		done <- w
	}()
	<-begun
	return func() watched { cancel(); return <-done }
}

func (f *toolCallers) waitCallersInForce(t *testing.T, ctx context.Context, agent string) metav1.Condition {
	t.Helper()
	var at metav1.Condition
	waitForAgent(t, ctx, agent, 4*time.Minute, "AgentCallersApplied is True for the current spec", func(a *assaydv1alpha1.Agent) bool {
		for _, c := range a.Status.Conditions {
			if c.Type == string(assaydv1alpha1.CondAgentCallersApplied) {
				at = c
				return c.Status == metav1.ConditionTrue && c.Reason == controller.ReasonAgentCallersApplied && c.ObservedGeneration == a.Generation
			}
		}
		return false
	})
	return at
}

func (f *toolCallers) waitCallersMention(t *testing.T, ctx context.Context, agent, text string) metav1.Condition {
	t.Helper()
	var at metav1.Condition
	waitForAgent(t, ctx, agent, 2*time.Minute, "AgentCallersApplied mentions "+text, func(a *assaydv1alpha1.Agent) bool {
		for _, c := range a.Status.Conditions {
			if c.Type == string(assaydv1alpha1.CondAgentCallersApplied) && strings.Contains(c.Message, text) {
				at = c
				return true
			}
		}
		return false
	})
	return at
}

// podUIDs are the UIDs of agent's Pods, sorted.
func (f *toolCallers) podUIDs(t *testing.T, ctx context.Context, agent string) string {
	t.Helper()
	var pods corev1.PodList
	if err := k8s.List(ctx, &pods, client.InNamespace(f.runNS), client.MatchingLabels{controller.LabelAgent: agent}); err != nil || len(pods.Items) == 0 {
		t.Fatalf("list %s's Pods: %v (%d)", agent, err, len(pods.Items))
	}
	var uids []string
	for _, p := range pods.Items {
		uids = append(uids, string(p.UID))
	}
	sort.Strings(uids)
	return strings.Join(uids, " ")
}
