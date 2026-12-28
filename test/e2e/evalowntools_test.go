// SPDX-FileCopyrightText: 2026 Quinyte
// SPDX-License-Identifier: Apache-2.0

package e2e

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	assaydv1alpha1 "github.com/Quinyte/assayd/api/v1alpha1"
	"github.com/Quinyte/assayd/internal/controller"
	"github.com/Quinyte/assayd/internal/revision"
)

// Design 39, rows E1 to E3 and E12: a revision that waits at the gate is evaluated
// under its own tool policy, on the pinned gateway with the installed operator.
//
// The case needs a tool, because the Agent answers it by calling echo_text
// (ANSWER_TOOL). Both MCP servers offer echo_text and delete_everything, so an
// Agent whose list has only the other one is refused by the gateway and by
// nothing else.

// ownTools is one Agent under a suite whose one case carries text of its own,
// so that a server's log says whether the case reached it.
type ownTools struct {
	*toolBindingsFixture
	name, asked string
}

func newOwnTools(t *testing.T, ctx context.Context, f *toolBindingsFixture, name string) *ownTools {
	t.Helper()
	o := &ownTools{toolBindingsFixture: f, name: name, asked: fmt.Sprintf("case-%d", time.Now().UnixNano())}
	s := &assaydv1alpha1.EvalSuite{ObjectMeta: metav1.ObjectMeta{Namespace: callerNS, Name: name + "-suite"},
		Spec: assaydv1alpha1.EvalSuiteSpec{Dataset: assaydv1alpha1.EvalDataset{Cases: []assaydv1alpha1.EvalCase{{
			ID: "needs-a-tool", Message: o.asked,
			Expect: assaydv1alpha1.EvalExpect{Equals: "tool echo_text: echo: " + o.asked}}}}}}
	_ = k8s.Delete(ctx, s.DeepCopy())
	if r := waitGone(t, ctx, client.ObjectKeyFromObject(s), time.Minute, func() client.Object { return &assaydv1alpha1.EvalSuite{} }); !r.gone {
		t.Fatalf("EvalSuite %s still exists after 1m: %v %v", s.Name, r.lastErr, r.finalizers)
	}
	if err := k8s.Create(ctx, s); err != nil {
		t.Fatalf("create EvalSuite %s: %v", s.Name, err)
	}
	t.Cleanup(func() { _ = k8s.Delete(context.Background(), s) })
	return o
}

// agentWith is the gated Agent, exposed under auth, that answers with echo_text.
func (o *ownTools) agentWith(auth, marker string, bindings ...assaydv1alpha1.ToolBinding) *assaydv1alpha1.Agent {
	a := gatedAgent(o.name, o.img, o.name+"-suite", corev1.EnvVar{Name: "ANSWER_TOOL", Value: "echo_text"},
		corev1.EnvVar{Name: "ANSWER_MARKER", Value: marker})
	a.Spec.Expose = &assaydv1alpha1.ExposeSpec{A2A: &assaydv1alpha1.ExposeProtocol{Auth: auth}}
	a.Spec.Tools = bindings
	return a
}

func setEnv(s *assaydv1alpha1.AgentSpec, name, value string) {
	s.Runtime.Env = slices.DeleteFunc(s.Runtime.Env, func(e corev1.EnvVar) bool { return e.Name == name })
	s.Runtime.Env = append(s.Runtime.Env, corev1.EnvVar{Name: name, Value: value})
}

func listing(b assaydv1alpha1.ToolBinding, tools ...string) assaydv1alpha1.ToolBinding {
	b.AllowedTools = tools
	return b
}

// evaluated waits for the verdict of the revision that spec mints.
func (o *ownTools) evaluated(t *testing.T, ctx context.Context, spec assaydv1alpha1.AgentSpec, verdict assaydv1alpha1.EvalVerdict) *assaydv1alpha1.Agent {
	t.Helper()
	digest := revision.MustDigest(spec)
	a := waitForAgent(t, ctx, o.name, 5*time.Minute, "a verdict on revision "+revision.MustHash(spec), func(a *assaydv1alpha1.Agent) bool {
		e := a.Status.Eval
		return e != nil && e.RevisionDigest == digest &&
			(e.Verdict == assaydv1alpha1.EvalVerdictPassed || e.Verdict == assaydv1alpha1.EvalVerdictFailed)
	})
	if got := a.Status.Eval; got.Verdict != verdict {
		t.Fatalf("revision %s of %s is %s, want %s: %+v", revision.MustHash(spec), o.name, got.Verdict, verdict, got.Cases)
	}
	return a
}

// held waits for the failed candidate to be held, and requires its own host to
// list what its own spec says: the case met that list, and not a missing host.
func (o *ownTools) held(t *testing.T, ctx context.Context, hostPrefix, token, server string, spec assaydv1alpha1.AgentSpec, serving string, want ...string) {
	t.Helper()
	failed := o.evaluated(t, ctx, spec, assaydv1alpha1.EvalVerdictFailed)
	for _, c := range failed.Status.Eval.Cases {
		t.Logf("case %s: %s/%s", c.ID, c.Outcome, c.Reason)
	}
	a := waitForAgent(t, ctx, o.name, 2*time.Minute, "the failed candidate held with EvalFailed", func(a *assaydv1alpha1.Agent) bool {
		return gatesPassed(a, metav1.ConditionFalse, "EvalFailed")
	})
	if a.Status.ActiveRevision != serving {
		t.Errorf("%s serves %q after a failed eval, want %q", o.name, a.Status.ActiveRevision, serving)
	}
	host := o.bindingHost(o.name, hostPrefix)
	got := o.sendTo(t, ctx, host, token, "tools/list", nil)
	if names := got.tools(); got.err != nil || !slices.Equal(names, want) {
		t.Errorf("%s lists %v to the candidate, want its own %v: %s", host, names, want, got)
	}
	if line := o.serverLogged(t, ctx, server, o.asked); line != "" {
		t.Errorf("the refused case reached %s: %q", server, line)
	}
}

// promoted waits for the gated promotion of the revision that spec mints.
func (o *ownTools) promoted(t *testing.T, ctx context.Context, spec assaydv1alpha1.AgentSpec) {
	t.Helper()
	waitForAgent(t, ctx, o.name, 3*time.Minute, "the revision promoted with EvalPassed", func(a *assaydv1alpha1.Agent) bool {
		return a.Status.ActiveRevision == revision.MustHash(spec) && gatesPassed(a, metav1.ConditionTrue, "EvalPassed")
	})
}

// toolRoute reads the live route of one binding.
func (o *ownTools) toolRoute(t *testing.T, ctx context.Context, hostPrefix string) *unstructured.Unstructured {
	t.Helper()
	rt := &unstructured.Unstructured{}
	rt.SetGroupVersionKind(httpRouteGVK)
	key := types.NamespacedName{Namespace: o.gwNS, Name: controller.ToolBindingObjectName(o.name, callerNS, hostPrefix)}
	if err := k8s.Get(ctx, key, rt); err != nil {
		t.Fatalf("read the tool route %s: %v", key, err)
	}
	return rt
}

func (o *ownTools) routeUnchanged(t *testing.T, ctx context.Context, hostPrefix string, since *unstructured.Unstructured, until string) {
	t.Helper()
	now := o.toolRoute(t, ctx, hostPrefix)
	if now.GetUID() != since.GetUID() || now.GetGeneration() != since.GetGeneration() {
		t.Errorf("the tool route %s went from %s/%d to %s/%d by the time %s", now.GetName(),
			since.GetUID(), since.GetGeneration(), now.GetUID(), now.GetGeneration(), until)
	}
}

// ownAnswer is what the Agent answered one A2A message with.
type ownAnswer struct {
	agentAnswer
	state, text, marker string
}

func (o *ownTools) ask(t *testing.T, ctx context.Context, credential string) ownAnswer {
	t.Helper()
	got := ownAnswer{agentAnswer: o.callAgent(t, ctx, emittedHostname(t, o.name, callerNS), credential)}
	var res struct {
		Task struct {
			Status    struct{ State string }
			Artifacts []struct{ Parts []struct{ Text string } }
			Metadata  map[string]string
		}
	}
	if got.err == nil && got.code == 200 {
		got.err = json.Unmarshal([]byte(got.body), &res)
		got.state, got.marker = res.Task.Status.State, res.Task.Metadata["marker"]
		if len(res.Task.Artifacts) > 0 && len(res.Task.Artifacts[0].Parts) > 0 {
			got.text = res.Task.Artifacts[0].Parts[0].Text
		}
	}
	return got
}

// completed says whether the tool answered the call.
func (a ownAnswer) completed() bool {
	return a.err == nil && a.code == 200 && a.state == "TASK_STATE_COMPLETED" && a.text == "tool echo_text: echo: hello"
}

// firstAnswer waits for the Agent's first answer through the gateway and
// requires that one to have used the tool.
func (o *ownTools) firstAnswer(t *testing.T, ctx context.Context, credential string) {
	t.Helper()
	var got ownAnswer
	for deadline := time.Now().Add(4 * time.Minute); time.Now().Before(deadline); time.Sleep(200 * time.Millisecond) {
		if got = o.ask(t, ctx, credential); got.err != nil || got.code != 200 {
			continue
		}
		if !got.completed() {
			t.Fatalf("%s's first answer did not come from its tool: %s", o.name, got)
		}
		t.Logf("%s's first answer came from its tool", o.name)
		return
	}
	t.Fatalf("%s never answered through the gateway; the last answer was %s", o.name, got)
}

// underCalls calls the Agent until its A2A route names another revision than
// serving, which answers with marker. What it returns waits for that, and
// requires every answer to have been the serving revision's.
func (o *ownTools) underCalls(t *testing.T, ctx context.Context, serving assaydv1alpha1.AgentSpec, marker string) func() {
	t.Helper()
	calls := make(chan []ownAnswer, 1)
	calling, stop := context.WithCancel(ctx)
	t.Cleanup(stop)
	go func() {
		var got []ownAnswer
		for calling.Err() == nil {
			one := o.ask(t, calling, permittedKey)
			route, err := getEmittedRoute(calling, t, o.name)
			if err != nil {
				continue
			}
			if route.GetLabels()[controller.LabelRevision] != revision.MustHash(serving) {
				break
			}
			got = append(got, one)
		}
		calls <- got
	}()
	return func() {
		t.Helper()
		// A call with no answer at all is the probe's own trouble or the
		// machine's, and is logged.
		before, failed, unanswered := 0, 0, 0
		for _, got := range <-calls {
			if got.err != nil || got.code == 0 {
				unanswered++
				t.Logf("a call got no answer: %s", got)
				continue
			}
			before++
			if got.completed() && got.marker == marker {
				continue
			}
			if failed++; failed <= 3 {
				t.Errorf("call %d before the promotion was not answered by the serving revision: %s", before, got)
			}
		}
		if failed > 0 {
			t.Errorf("%d of %d calls before the promotion were not answered by the serving revision", failed, before)
		}
		t.Logf("%d calls answered by the serving revision before the promotion, %d with no answer", before-failed, unanswered)
		if before < 20 {
			t.Errorf("only %d calls before the promotion; the serving revision was not under calls", before)
		}
	}
}

// E1.
func TestAFirstRevisionIsEvaluatedUnderItsOwnTools(t *testing.T) {
	ctx := context.Background()
	f := newToolBindings(t, ctx, "probe-own-first")
	ensureRunNamespace(t, ctx)
	ensureAPIKeys(t, ctx)
	// oauth does not compile, so that Agent's A2A address stays closed after the
	// promotion: its tools must not go with it. The other two open theirs, too
	// soon for a pass in between to be certain.
	for _, row := range []struct {
		auth, credential string
		closed           bool
	}{{auth: "none"}, {auth: "apikey", credential: permittedKey}, {auth: "oauth", closed: true}} {
		t.Run(row.auth, func(t *testing.T) {
			o := newOwnTools(t, ctx, f, "own-first-"+row.auth)
			a := o.agentWith(row.auth, "one", listing(plainBinding(), "delete_everything"))
			createAgent(t, ctx, a)

			o.held(t, ctx, "", "", "mcpserver", a.Spec, "", "delete_everything")
			if rt, err := getEmittedRoute(ctx, t, o.name); !apierrors.IsNotFound(err) {
				t.Errorf("%s has an A2A route before any revision passed: %v %v", o.name, rt.GetName(), err)
			}

			r2 := editAgent(t, ctx, o.name, func(s *assaydv1alpha1.AgentSpec) {
				s.Tools[0].AllowedTools = []string{"echo_text"}
				setEnv(s, "ANSWER_MARKER", "two")
			})
			waitForAgent(t, ctx, o.name, 5*time.Minute, "the evals of the right list begun", func(a *assaydv1alpha1.Agent) bool {
				return a.Status.Eval != nil && a.Status.Eval.RevisionDigest == revision.MustDigest(r2)
			})
			evaluating := o.toolRoute(t, ctx, "")
			o.evaluated(t, ctx, r2, assaydv1alpha1.EvalVerdictPassed)
			o.waitServerLogged(t, ctx, "mcpserver", o.asked)
			o.promoted(t, ctx, r2)
			if row.closed {
				var said string
				waitForAgent(t, ctx, o.name, 2*time.Minute, "ToolPolicyApplied written after the promotion", func(a *assaydv1alpha1.Agent) bool {
					c := meta.FindStatusCondition(a.Status.Conditions, string(assaydv1alpha1.CondToolPolicyApplied))
					if c == nil || strings.Contains(c.Message, "candidate revision") {
						return false
					}
					said = fmt.Sprintf("%s/%s: %s", c.Status, c.Reason, c.Message)
					return true
				})
				o.routeUnchanged(t, ctx, "", evaluating, "the revision was promoted with its A2A address closed")
				host := o.bindingHost(o.name, "")
				if got := o.sendTo(t, ctx, host, "", "tools/list", nil); !slices.Equal(got.tools(), []string{"echo_text"}) {
					t.Errorf("%s lists %v after the promotion, want echo_text (%s): %s", host, got.tools(), said, got)
				}
				if rt, err := getEmittedRoute(ctx, t, o.name); !apierrors.IsNotFound(err) {
					t.Errorf("%s has an A2A route with auth %s: %v %v", o.name, row.auth, rt.GetName(), err)
				}
				return
			}
			o.firstAnswer(t, ctx, row.credential)
			o.routeUnchanged(t, ctx, "", evaluating, "the A2A address was open")
			assertRouteNames(t, ctx, o.name, r2)
		})
	}
}

// E2.
func TestAToolThatALaterRevisionAddsIsEvaluatedBeforeItServes(t *testing.T) {
	ctx := context.Background()
	f := newToolBindings(t, ctx, "probe-own-later")
	ensureRunNamespace(t, ctx)
	ensureAPIKeys(t, ctx)
	o := newOwnTools(t, ctx, f, "own-later")
	a := o.agentWith("apikey", "one", plainBinding())
	createAgent(t, ctx, a)
	r1 := a.Spec
	o.evaluated(t, ctx, r1, assaydv1alpha1.EvalVerdictPassed)
	o.promoted(t, ctx, r1)
	o.firstAnswer(t, ctx, permittedKey)
	serving := o.toolRoute(t, ctx, "")

	unfailing := o.underCalls(t, ctx, r1, "one")

	// The new revision asks at its new host, and no longer lists the tool on the
	// host that the serving revision uses. That host has to keep the old list.
	r2 := editAgent(t, ctx, o.name, func(s *assaydv1alpha1.AgentSpec) {
		s.Tools[0].AllowedTools = []string{"delete_everything"}
		s.Tools = append(s.Tools, filesBinding())
		setEnv(s, "ANSWER_TOOL_HOST_PREFIX", filesPrefix)
		setEnv(s, "ANSWER_MARKER", "two")
	})
	o.held(t, ctx, filesPrefix, "", filesServer, r2, revision.MustHash(r1), "delete_everything")
	assertRouteNames(t, ctx, o.name, r1)
	o.routeUnchanged(t, ctx, "", serving, "the new revision had failed")

	r3 := editAgent(t, ctx, o.name, func(s *assaydv1alpha1.AgentSpec) {
		s.Tools[1].AllowedTools = []string{"echo_text"}
		setEnv(s, "ANSWER_MARKER", "three")
	})
	waitForAgent(t, ctx, o.name, 5*time.Minute, "the evals of the right list begun", func(a *assaydv1alpha1.Agent) bool {
		return a.Status.Eval != nil && a.Status.Eval.RevisionDigest == revision.MustDigest(r3)
	})
	evaluating := o.toolRoute(t, ctx, filesPrefix)
	o.evaluated(t, ctx, r3, assaydv1alpha1.EvalVerdictPassed)
	o.waitServerLogged(t, ctx, filesServer, o.asked)
	o.promoted(t, ctx, r3)
	waitForRouteNames(t, ctx, o.name, r3, 2*time.Minute)
	for deadline := time.Now().Add(2 * time.Minute); ; time.Sleep(time.Second) {
		if got := o.ask(t, ctx, permittedKey); got.completed() && got.marker == "three" {
			break
		} else if time.Now().After(deadline) {
			t.Fatalf("the promoted revision never answered with its new tool; the last answer was %s", got)
		}
	}
	o.routeUnchanged(t, ctx, filesPrefix, evaluating, "the new revision served")

	unfailing()
}

// E12: the same for the first tool of a revision that serves without any. The
// case and the callers get their answer from the serving revision with no tool,
// and from the later ones only with it.
func TestTheFirstToolOfAServingAgentIsEvaluatedBeforeItServes(t *testing.T) {
	ctx := context.Background()
	f := newToolBindings(t, ctx, "probe-own-first")
	ensureRunNamespace(t, ctx)
	ensureAPIKeys(t, ctx)
	o := newOwnTools(t, ctx, f, "own-first")
	a := o.agentWith("apikey", "one")
	setEnv(&a.Spec, "ANSWER_TOOL", "")
	setEnv(&a.Spec, "ANSWER_PREFIX", "tool echo_text: echo: ")
	createAgent(t, ctx, a)
	r1 := a.Spec
	o.evaluated(t, ctx, r1, assaydv1alpha1.EvalVerdictPassed)
	o.promoted(t, ctx, r1)
	o.firstAnswer(t, ctx, permittedKey)
	unfailing := o.underCalls(t, ctx, r1, "one")

	r2 := editAgent(t, ctx, o.name, func(s *assaydv1alpha1.AgentSpec) {
		s.Tools = []assaydv1alpha1.ToolBinding{listing(plainBinding(), "delete_everything")}
		setEnv(s, "ANSWER_TOOL", "echo_text")
		setEnv(s, "ANSWER_MARKER", "two")
	})
	o.held(t, ctx, "", "", "mcpserver", r2, revision.MustHash(r1), "delete_everything")
	assertRouteNames(t, ctx, o.name, r1)

	r3 := editAgent(t, ctx, o.name, func(s *assaydv1alpha1.AgentSpec) {
		s.Tools[0].AllowedTools = []string{"echo_text"}
		setEnv(s, "ANSWER_MARKER", "three")
	})
	waitForAgent(t, ctx, o.name, 5*time.Minute, "the evals of the right list begun", func(a *assaydv1alpha1.Agent) bool {
		return a.Status.Eval != nil && a.Status.Eval.RevisionDigest == revision.MustDigest(r3)
	})
	evaluating := o.toolRoute(t, ctx, "")
	o.evaluated(t, ctx, r3, assaydv1alpha1.EvalVerdictPassed)
	o.waitServerLogged(t, ctx, "mcpserver", o.asked)
	o.promoted(t, ctx, r3)
	for deadline := time.Now().Add(2 * time.Minute); ; time.Sleep(200 * time.Millisecond) {
		got := o.ask(t, ctx, permittedKey)
		if got.marker == "three" {
			if !got.completed() {
				t.Errorf("the promoted revision's first answer did not come from its tool: %s", got)
			}
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("the promoted revision never answered; the last answer was %s", got)
		}
	}
	o.routeUnchanged(t, ctx, "", evaluating, "the new revision served")
	unfailing()
}

// E3.
func TestAFirstRevisionIsEvaluatedUnderItsOwnCallerCheck(t *testing.T) {
	ctx := context.Background()
	f := newToolBindings(t, ctx, "probe-own-caller")
	ensureRunNamespace(t, ctx)
	ensureAPIKeys(t, ctx)
	o := newOwnTools(t, ctx, f, "own-caller")
	a := o.agentWith("none", "one", optedIn(plainBinding()))
	setEnv(&a.Spec, "ANSWER_TOOL_SENDS_TOKEN", "false")
	createAgent(t, ctx, a)
	// ownToken needs the Agent's ServiceAccount, which exists by this verdict.
	o.evaluated(t, ctx, a.Spec, assaydv1alpha1.EvalVerdictFailed)
	o.held(t, ctx, "", o.ownToken(t, ctx, o.name, ""), "mcpserver", a.Spec, "", "echo_text")
	o.hostAnswers(t, ctx, o.host(o.name), "", 401, "the candidate's host refuses a caller with no token")

	r2 := editAgent(t, ctx, o.name, func(s *assaydv1alpha1.AgentSpec) {
		setEnv(s, "ANSWER_TOOL_SENDS_TOKEN", "true")
	})
	o.evaluated(t, ctx, r2, assaydv1alpha1.EvalVerdictPassed)
	if line := o.waitServerLogged(t, ctx, "mcpserver", o.asked); strings.Contains(line, "authorization=true") {
		t.Errorf("the case's token reached the MCP server: %q", line)
	}
	o.promoted(t, ctx, r2)
	o.firstAnswer(t, ctx, "")
}
