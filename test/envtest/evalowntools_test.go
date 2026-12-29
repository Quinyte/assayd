// SPDX-FileCopyrightText: 2026 Quinyte
// SPDX-License-Identifier: Apache-2.0

package envtest

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	gatewayv1 "sigs.k8s.io/gateway-api/apis/v1"

	assaydv1alpha1 "github.com/Quinyte/assayd/api/v1alpha1"
	"github.com/Quinyte/assayd/internal/compiler"
	"github.com/Quinyte/assayd/internal/controller"
	"github.com/Quinyte/assayd/internal/revision"
)

// Design 39: a tool host that the serving revision does not use carries the
// gated candidate's policy, and its evals wait for that host. The gateway here
// is a fixture; test/e2e shows what a real one admits. E1 to E11 are the
// design's rows.

const (
	readOnly = "notice-backend: read"
	openOnly = "notice-backend: open"
)

// ownBinding is a second binding, at a host of its own.
func ownBinding(tools ...string) assaydv1alpha1.ToolBinding {
	return toolBindingOf("v2", "v2", "notice-backend", tools...)
}

func addOwnBinding(a *assaydv1alpha1.Agent) { a.Spec.Tools = append(a.Spec.Tools, ownBinding("open")) }

// bringUp mints the edited spec's revision and makes it available. It returns
// its name and digest.
func (g *evalRig) bringUp(t *testing.T) (string, string) {
	t.Helper()
	spec := liveAgent(t, g.a).Spec
	rev, digest := revision.MustHash(spec), revision.MustDigest(spec)
	g.agentPass(t)
	g.agentPass(t)
	markAvailable(t, g.ns, controller.WorkloadName(g.name, rev), 1)
	g.agentPass(t)
	return rev, digest
}

// edit changes the spec and brings the revision that it mints up, its hosts
// not yet reported by the Gateway.
func (g *evalRig) edit(t *testing.T, change func(*assaydv1alpha1.Agent)) (string, string) {
	t.Helper()
	mustEdit(t, g.a, change)
	return g.bringUp(t)
}

// pass drives the candidate through its evals and its promotion, the Gateway
// reporting along the way.
func (g *evalRig) pass(t *testing.T, digest string) {
	t.Helper()
	g.up(t, 4)
	driveUntil(t, g, "the promotion of "+digest[:10], activeIs(digest))
	g.up(t, 4)
}

// servedOwn is a gated Agent whose first revision passed with completeToolBinding
// and serves.
func servedOwn(t *testing.T, name string) *evalRig {
	t.Helper()
	g := firstGatedRig(t, name, completeToolBinding, echo("a", "one"))
	g.pass(t, g.dgst)
	g.active = g.dgst
	wantServes(t, "setup: after the first promotion", g.a, "", readOnly)
	return g
}

// servedThenGated is an Agent that serves with what tools sets, evaluated by
// nothing, and has the gate added afterwards.
func servedThenGated(t *testing.T, name string, tools func(*assaydv1alpha1.Agent),
	cases ...assaydv1alpha1.EvalCase) *evalRig {
	t.Helper()
	mustCreateApprovedBackend(t, "notice-backend", "mcp.example.com", 8080)
	a, r, _ := servedNoneAgent(t, name, tools)
	stub := newA2AStub()
	r.EvalSuiteInstalled = func() bool { return true }
	r.CardClient = stub
	putSuite(t, a.Namespace, "smoke", cases...)
	g := &evalRig{ns: a.Namespace, name: name, a: a, r: r, e: newEvalController(t, stub), stub: stub,
		active: a.Status.ActiveRevisionDigest}
	g.e.Gateway = r.Gateway
	g.up(t, 4)
	mustEdit(t, a, func(a *assaydv1alpha1.Agent) {
		a.Spec.Gates = []assaydv1alpha1.GateRef{{EvalSuiteRef: "smoke"}}
	})
	g.agentPass(t)
	return g
}

// loseIntent deletes the recorded tool intent of one revision.
func loseIntent(t *testing.T, a *assaydv1alpha1.Agent, digest string) {
	t.Helper()
	cm := &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Namespace: runNS(a.Namespace),
		Name: controller.ToolMaterialName(a.Name, a.Namespace, digest[:revision.HashLength])}}
	if err := k8s.Delete(context.Background(), cm); err != nil {
		t.Fatalf("setup: delete the recorded intent: %v", err)
	}
}

// intentRecord matches the recorded tool intent of one revision.
func intentRecord(a *assaydv1alpha1.Agent, digest string) func(client.ObjectKey, client.Object) bool {
	name := controller.ToolMaterialName(a.Name, a.Namespace, digest[:revision.HashLength])
	return func(k client.ObjectKey, o client.Object) bool {
		_, ok := o.(*corev1.ConfigMap)
		return ok && k.Name == name && k.Namespace == runNS(a.Namespace)
	}
}

func generationOf(t *testing.T, a *assaydv1alpha1.Agent, hostPrefix string) int64 {
	t.Helper()
	rt := bindingRoute(t, a, hostPrefix)
	if rt == nil {
		t.Fatalf("there is no route for binding %q", hostPrefix)
	}
	return rt.Generation
}

// waitsForTools fails unless the last eval pass sent nothing more than it had
// and the gate says EvalWaitingForTools, naming the binding, if any, and the
// fault.
func (g *evalRig) waitsForTools(t *testing.T, sent int, binding, fault string) {
	t.Helper()
	if got := g.stub.postsTo(g.name); got != sent {
		t.Errorf("%d cases were sent, want %d", got, sent)
	}
	e := g.eval(t)
	if e == nil || e.Blocked == nil {
		t.Fatalf("the hold is not recorded: %+v", e)
	}
	g.agentPass(t)
	c := condIs(t, g.a, assaydv1alpha1.CondGatesPassed, metav1.ConditionFalse, controller.ReasonEvalWaitingForTools)
	wants := []string{fault}
	if binding != "" {
		wants = append(wants, `tool binding "`+binding+`"`)
	}
	for _, want := range wants {
		if !strings.Contains(c.Message, want) {
			t.Errorf("GatesPassed does not say %q: %s", want, c.Message)
		}
	}
}

// E1. A first revision has its own policy during its evals, which wait for it,
// and the host does not change until the A2A address is open: with an API key
// that is some passes after the promotion.
func TestAFirstRevisionIsEvaluatedUnderItsOwnToolPolicy(t *testing.T) {
	check := func(t *testing.T, g *evalRig, open func()) {
		t.Helper()
		g.evalPass(t)
		g.waitsForTools(t, 0, "mcp", "its route does not forward")
		g.up(t, 3)
		wantServes(t, "before the evals", g.a, "", readOnly)
		c := condIs(t, g.a, assaydv1alpha1.CondToolPolicyApplied, metav1.ConditionTrue, controller.ReasonToolBindingComplete)
		if want := "it carries the policy of candidate revision " + g.rev; !strings.Contains(c.Message, want) {
			t.Errorf("ToolPolicyApplied does not say %q: %s", want, c.Message)
		}
		before := generationOf(t, g.a, "")
		driveUntil(t, g, "the promotion", activeIs(g.dgst))
		if g.stub.sent(g.name, g.rev, "one") != 1 {
			t.Fatal("the case was not sent once")
		}
		same := func(when string) {
			t.Helper()
			wantServes(t, when, g.a, "", readOnly)
			if got := generationOf(t, g.a, ""); got != before {
				t.Errorf("%s, the route is at generation %d, and was at %d during the evals", when, got, before)
			}
		}
		same("on the promoting pass")
		g.agentPass(t)
		same("a pass later")
		open()
		same("with the A2A address open")
		g.up(t, 3)
		same("settled")
		if c := condIs(t, g.a, assaydv1alpha1.CondToolPolicyApplied, metav1.ConditionTrue,
			controller.ReasonToolBindingComplete); strings.Contains(c.Message, "candidate") {
			t.Errorf("ToolPolicyApplied still speaks of a candidate: %s", c.Message)
		}
	}
	t.Run("none", func(t *testing.T) {
		g := firstGatedRig(t, "own-first", completeToolBinding, echo("a", "one"))
		check(t, g, func() { g.up(t, 1) })
	})
	t.Run("apikey", func(t *testing.T) {
		mustCreateApprovedBackend(t, "notice-backend", "mcp.example.com", 8080)
		const name = "own-key"
		ns := newNamespace(t)
		putSuite(t, ns, "smoke", echo("a", "one"))
		stub := newA2AStub()
		r, prober := createReconciler()
		r.EvalSuiteInstalled = func() bool { return true }
		r.CardClient = stub
		a := mustCreateAgent(t, ns, name, func(a *assaydv1alpha1.Agent) {
			a.Spec.Gates = []assaydv1alpha1.GateRef{{EvalSuiteRef: "smoke"}}
			completeToolBinding(a)
		})
		g := &evalRig{ns: ns, name: name, a: a, r: r, e: newEvalController(t, stub), stub: stub}
		g.e.Gateway = r.Gateway
		g.agentPass(t)
		g.agentPass(t)
		writeKeySet(t, ns)
		g.rev, g.dgst = g.bringUp(t)
		check(t, g, func() { driveToServed(t, r, prober, a) })
	})
}

// E2 and E7. A later revision's new host comes up with its own policy beside
// the serving revision's, which does not change, also where the candidate asks
// for another list on it. A failed candidate keeps its host, so an edited suite
// runs on it; the next one replaces it, and one without the binding takes it
// down.
func TestALaterRevisionIsEvaluatedAtTheHostsItAdds(t *testing.T) {
	g := servedOwn(t, "own-later")
	putSuite(t, g.ns, "smoke", evalCase("a", "one", "nope", ""))
	before := generationOf(t, g.a, "")
	serving := func(when string) {
		t.Helper()
		wantServes(t, when, g.a, "", readOnly)
		if got := generationOf(t, g.a, ""); got != before {
			t.Errorf("%s, the serving revision's route is at generation %d, and was at %d", when, got, before)
		}
	}
	rev, digest := g.edit(t, func(a *assaydv1alpha1.Agent) {
		addOwnBinding(a)
		a.Spec.Tools[0].AllowedTools = []string{"refund"}
	})
	sent := g.stub.postsTo(g.name)
	g.evalPass(t)
	g.waitsForTools(t, sent, "v2", "its route does not forward")
	g.up(t, 3)
	wantServes(t, "before the evals", g.a, "v2", openOnly)
	serving("before the evals")
	driveUntil(t, g, "the Failed verdict", verdictFor(digest, assaydv1alpha1.EvalVerdictFailed))
	g.up(t, 3)
	serving("after the failure")
	wantServes(t, "after the failure", g.a, "v2", openOnly)

	// The next candidate has another list on the same host.
	_, next := g.edit(t, func(a *assaydv1alpha1.Agent) { a.Spec.Tools[1].AllowedTools = []string{"close"} })
	if got := serves(t, g.a, "v2"); got == openOnly {
		t.Error("the host still carries the replaced candidate's policy")
	}
	sent = g.stub.postsTo(g.name)
	g.evalPass(t) // clears the replaced candidate's run
	g.evalPass(t)
	g.waitsForTools(t, sent, "v2", "does not carry this revision's policy yet")
	g.up(t, 4)
	wantServes(t, "for the next candidate", g.a, "v2", "notice-backend: close")
	driveUntil(t, g, "the next Failed verdict", verdictFor(next, assaydv1alpha1.EvalVerdictFailed))

	// One without the binding takes the host down.
	g.edit(t, func(a *assaydv1alpha1.Agent) { a.Spec.Tools = a.Spec.Tools[:1] })
	g.up(t, 4)
	wantServes(t, "for a candidate without the binding", g.a, "v2", noRoute)
	serving("for a candidate without the binding")

	// The first of them again: its pair failed, and an edited suite runs on it.
	if got, _ := g.edit(t, func(a *assaydv1alpha1.Agent) { addOwnBinding(a) }); got != rev {
		t.Fatalf("setup: the spec minted %s, want %s back", got, rev)
	}
	g.up(t, 4)
	g.both(t, 1)
	condIs(t, g.a, assaydv1alpha1.CondGatesPassed, metav1.ConditionFalse, controller.ReasonEvalPairAlreadyFailed)
	own := generationOf(t, g.a, "v2")
	putSuite(t, g.ns, "smoke", echo("a", "two"))
	driveUntil(t, g, "the promotion under the edited suite", activeIs(digest))
	if g.stub.sent(g.name, rev, "two") != 1 {
		t.Error("the edited suite's case was not sent once")
	}
	g.up(t, 4)
	wantServes(t, "after the promotion", g.a, "v2", openOnly)
	if got := generationOf(t, g.a, "v2"); got != own {
		t.Errorf("the promotion changed the new host's route, from generation %d to %d", own, got)
	}
	wantServes(t, "after the promotion", g.a, "", "notice-backend: refund")
}

// An edit adds a binding while a candidate without it is pending, and the first
// pass after it still has that candidate on record: it says what the host waits
// for.
func TestAHostThatThePendingCandidateLacksSaysWhyItServesNothing(t *testing.T) {
	g := servedOwn(t, "own-moved-on")
	g.edit(t, func(a *assaydv1alpha1.Agent) { a.Spec.Tools[0].AllowedTools = []string{"refund"} })
	mustEdit(t, g.a, addOwnBinding)
	g.agentPass(t)
	c := condition(liveAgent(t, g.a), assaydv1alpha1.CondToolPolicyApplied)
	if c == nil || c.Reason != controller.ReasonToolPolicyPending ||
		!strings.Contains(c.Message, "hostPrefix v2: the serving revision does not have this binding") {
		t.Errorf("ToolPolicyApplied is %+v", c)
	}
}

// E3. The candidate's policy holds the candidate's caller check.
func TestACandidatesOwnHostChecksItsCaller(t *testing.T) {
	g := firstGatedRig(t, "own-caller", func(a *assaydv1alpha1.Agent) {
		completeToolBinding(a)
		a.Spec.Tools[0].CallerAuth = assaydv1alpha1.ToolCallerServiceAccountToken
	}, echo("a", "one"))
	g.r.InjectedEnv.GatewayURL = "http://gateway.test"
	g.r.ToolCallerKeys = callerKeys("one")
	g.up(t, 4)
	wantServes(t, "before the evals", g.a, "", readOnly)
	rule, keys := callerCheckIn(t, bindingPolicy(t, g.a, ""))
	if !strings.Contains(rule, "assayd-agent-"+g.name) || !strings.Contains(keys, "one") {
		t.Errorf("the candidate's policy checks %q with %q, not the Agent's own account", rule, keys)
	}
}

// deletedAndMadeAgain replaces an object with one that has the same spec, as
// someone else's would.
func deletedAndMadeAgain(t *testing.T, o client.Object) {
	t.Helper()
	ctx := context.Background()
	again := o.DeepCopyObject().(client.Object)
	if err := k8s.Delete(ctx, o); err != nil {
		t.Fatal(err)
	}
	again.SetUID("")
	again.SetResourceVersion("")
	again.SetGeneration(0)
	again.SetCreationTimestamp(metav1.Time{})
	if err := k8s.Create(ctx, again); err != nil {
		t.Fatal(err)
	}
}

func update(t *testing.T, o client.Object) {
	t.Helper()
	if err := k8s.Update(context.Background(), o); err != nil {
		t.Fatal(err)
	}
}

func allowed(tools ...string) map[string]any {
	var match []any
	for _, tool := range tools {
		match = append(match, `mcp.tool.name == "`+tool+`"`)
	}
	return map[string]any{"matchExpressions": match}
}

// E4. The host was up, and something changes before the Agent controller's next
// pass: no case is sent, at the start of a run and in the middle of one. Each
// row fails one check alone, and once the host is back the run goes on.
func TestNoCaseIsSentWhileACandidatesOwnHostIsNotInForce(t *testing.T) {
	ctx := context.Background()
	mustCreateApprovedBackend(t, "other-backend", "other.example.com", 8080)
	for name, row := range map[string]struct {
		change func(t *testing.T, a *assaydv1alpha1.Agent)
		// quiet leaves the Gateway's report as it was.
		quiet bool
		fault string
	}{
		"route-gone": {change: func(t *testing.T, a *assaydv1alpha1.Agent) {
			if err := k8s.Delete(ctx, bindingRoute(t, a, "")); err != nil {
				t.Fatal(err)
			}
		}, fault: "its route is gone"},
		"route-shut": {change: func(t *testing.T, a *assaydv1alpha1.Agent) {
			rt := bindingRoute(t, a, "")
			rt.Spec.Rules[0].BackendRefs = nil
			update(t, rt)
		}, fault: "its route does not forward"},
		"route-elsewhere": {change: func(t *testing.T, a *assaydv1alpha1.Agent) {
			rt := bindingRoute(t, a, "")
			rt.Spec.Rules[0].BackendRefs[0].Name = "other-backend"
			update(t, rt)
		}, fault: "its route is not the one"},
		"route-another": {change: func(t *testing.T, a *assaydv1alpha1.Agent) {
			deletedAndMadeAgain(t, bindingRoute(t, a, ""))
		}, fault: "its route is not the one"},
		"route-going": {change: func(t *testing.T, a *assaydv1alpha1.Agent) {
			rt := bindingRoute(t, a, "")
			setHold(t, rt, true)
			t.Cleanup(func() {
				if rt := bindingRoute(t, a, ""); rt != nil && !rt.DeletionTimestamp.IsZero() {
					setHold(t, rt, false)
				}
			})
			if err := k8s.Delete(ctx, rt); err != nil {
				t.Fatal(err)
			}
		}, fault: "its route is not the one"},
		"route-unreported": {change: func(t *testing.T, a *assaydv1alpha1.Agent) {
			rt := bindingRoute(t, a, "")
			rt.Status.Parents[0].Conditions[0].Status = metav1.ConditionFalse
			if err := k8s.Status().Update(ctx, rt); err != nil {
				t.Fatal(err)
			}
		}, quiet: true, fault: "the Gateway does not report its route current"},
		"policy-gone": {change: func(t *testing.T, a *assaydv1alpha1.Agent) {
			if err := k8s.Delete(ctx, bindingPolicy(t, a, "")); err != nil {
				t.Fatal(err)
			}
		}, fault: "its policy is gone"},
		"policy-widened": {change: func(t *testing.T, a *assaydv1alpha1.Agent) {
			p := bindingPolicy(t, a, "")
			mcp := p.Object["spec"].(map[string]any)["backend"].(map[string]any)["mcp"].(map[string]any)
			mcp["authorization"].(map[string]any)["policy"] = allowed("read", "refund")
			update(t, p)
		}, fault: "its policy is not the one"},
		"policy-another": {change: func(t *testing.T, a *assaydv1alpha1.Agent) {
			deletedAndMadeAgain(t, bindingPolicy(t, a, ""))
		}, fault: "its policy is not the one"},
		"policy-going": {change: func(t *testing.T, a *assaydv1alpha1.Agent) {
			p := bindingPolicy(t, a, "")
			setHold(t, p, true)
			t.Cleanup(func() {
				if p := bindingPolicy(t, a, ""); p != nil && p.GetDeletionTimestamp() != nil {
					setHold(t, p, false)
				}
			})
			if err := k8s.Delete(ctx, p); err != nil {
				t.Fatal(err)
			}
		}, fault: "its policy is not the one"},
		"policy-unreported": {change: func(t *testing.T, a *assaydv1alpha1.Agent) {
			p := bindingPolicy(t, a, "")
			p.Object["status"] = map[string]any{"ancestors": []any{}}
			if err := k8s.Status().Update(ctx, p); err != nil {
				t.Fatal(err)
			}
		}, quiet: true, fault: "the Gateway does not report its policy current"},
		"record-another": {change: func(t *testing.T, a *assaydv1alpha1.Agent) {
			writeAgentStatus(t, a, func(st *assaydv1alpha1.AgentStatus) {
				st.ToolPolicy.ServingDigest = strings.Repeat("a", 64)
			})
		}, fault: "its host does not carry this revision's policy yet"},
		"record-gone": {change: func(t *testing.T, a *assaydv1alpha1.Agent) {
			writeAgentStatus(t, a, func(st *assaydv1alpha1.AgentStatus) { st.ToolPolicy = nil })
		}, fault: "its host does not carry this revision's policy yet"},
	} {
		for when, ran := range map[string]int{"start": 0, "midrun": 1} {
			t.Run(name+"/"+when, func(t *testing.T) {
				g := firstGatedRig(t, "own-"+name+"-"+when, completeToolBinding, echo("a", "one"), echo("b", "two"))
				g.up(t, 3)
				wantServes(t, "setup", g.a, "", readOnly)
				if ran > 0 {
					g.both(t, 1)
				}
				if got := g.stub.postsTo(g.name); got != ran {
					t.Fatalf("setup: %d cases were sent, want %d", got, ran)
				}
				row.change(t, g.a)
				if !row.quiet {
					gatewayReports(t, g.a, "")
				}
				g.evalPass(t)
				g.evalPass(t)
				g.waitsForTools(t, ran, "mcp", row.fault)

				if strings.HasSuffix(name, "-going") {
					return
				}
				g.up(t, 4)
				driveUntil(t, g, "the promotion once the host is back", activeIs(g.dgst))
				if one, two := g.stub.sent(g.name, g.rev, "one"), g.stub.sent(g.name, g.rev, "two"); one != 1 || two != 1 {
					t.Errorf("the cases were sent %d and %d times, want once each", one, two)
				}
			})
		}
	}
}

// failingGet fails the reads that match.
type failingGet struct {
	client.Reader
	match func(client.ObjectKey, client.Object) bool
}

func (f failingGet) Get(ctx context.Context, key client.ObjectKey, o client.Object, opts ...client.GetOption) error {
	if f.match(key, o) {
		return apierrors.NewServiceUnavailable("injected")
	}
	return f.Reader.Get(ctx, key, o, opts...)
}

// editedMidPass edits the Agent just before its first live read, so that the
// pass goes on with the Agent that it read before the edit.
type editedMidPass struct {
	client.Reader
	edit func()
	done *bool
}

func (e editedMidPass) Get(ctx context.Context, key client.ObjectKey, o client.Object, opts ...client.GetOption) error {
	if _, ok := o.(*assaydv1alpha1.Agent); ok && !*e.done {
		*e.done = true
		e.edit()
	}
	return e.Reader.Get(ctx, key, o, opts...)
}

// E2, an edit that lands while a pass runs. The pass knows nothing of the
// edited Agent's tools, so it leaves the serving revision's host as it is.
func TestAnEditDuringAPassLeavesTheServingToolsUp(t *testing.T) {
	g := servedOwn(t, "own-midpass")
	before, edited := generationOf(t, g.a, ""), false
	g.r.Reader = editedMidPass{Reader: k8s, done: &edited, edit: func() {
		mustEdit(t, g.a, func(a *assaydv1alpha1.Agent) {
			a.Spec.Tools[0].AllowedTools = []string{"close"}
			addOwnBinding(a)
		})
	}}
	// The pass's status write may find the newer Agent, which is not a failure.
	if _, err := g.r.Reconcile(context.Background(),
		ctrl.Request{NamespacedName: client.ObjectKeyFromObject(g.a)}); err != nil && !apierrors.IsConflict(err) {
		t.Fatal(err)
	}
	if !edited {
		t.Fatal("setup: the pass did not read the Agent live")
	}
	wantServes(t, "after the pass that the edit landed in", g.a, "", readOnly)
	g.r.Reader = nil
	g.bringUp(t)
	g.up(t, 2)
	wantServes(t, "before the promotion", g.a, "", readOnly)
	wantServes(t, "before the promotion", g.a, "v2", openOnly)
	if got := generationOf(t, g.a, ""); got != before {
		t.Errorf("the serving revision's route went from generation %d to %d before the promotion", before, got)
	}
}

// heldAgent reads one Agent as it was, as a cache that is behind does.
type heldAgent struct {
	client.Client
	held *assaydv1alpha1.Agent
}

func (h heldAgent) Get(ctx context.Context, key client.ObjectKey, o client.Object, opts ...client.GetOption) error {
	if a, ok := o.(*assaydv1alpha1.Agent); ok && key == client.ObjectKeyFromObject(h.held) {
		h.held.DeepCopyInto(a)
		return nil
	}
	return h.Client.Get(ctx, key, o, opts...)
}

// E1, a cache that is behind. The first promotion writes the A2A route before
// the status, so the pass after it can hold an Agent with no active revision
// beside the route. That is not a lost status, and the host stays up.
func TestAPassWithTheAgentFromBeforeItsFirstPromotionLeavesItsToolsUp(t *testing.T) {
	mustCreateApprovedBackend(t, "notice-backend", "mcp.example.com", 8080)
	const name = "own-behind"
	ns := newNamespace(t)
	putSuite(t, ns, "smoke", echo("a", "one"))
	stub := newA2AStub()
	r, _ := createReconciler()
	r.EvalSuiteInstalled = func() bool { return true }
	r.CardClient, r.Reader = stub, k8s
	g := &evalRig{ns: ns, name: name, r: r, e: newEvalController(t, stub), stub: stub,
		a: mustCreateAgent(t, ns, name, func(a *assaydv1alpha1.Agent) {
			a.Spec.Gates = []assaydv1alpha1.GateRef{{EvalSuiteRef: "smoke"}}
			completeToolBinding(a)
		})}
	g.e.Gateway = r.Gateway
	g.agentPass(t)
	g.agentPass(t)
	writeKeySet(t, ns)
	_, digest := g.bringUp(t)
	g.up(t, 3)
	g.evalPass(t)
	g.evalPass(t)
	behind := liveAgent(t, g.a)
	if behind.Status.ActiveRevision != "" || !verdictFor(digest, assaydv1alpha1.EvalVerdictPassed)(behind) {
		t.Fatalf("setup: the first revision has not passed, or serves already: %+v", behind.Status)
	}
	g.agentPass(t)
	if got := liveAgent(t, g.a).Status.ActiveRevisionDigest; got != digest || servingRoute(t, ns, name) == nil {
		t.Fatalf("setup: the promoting pass left %q active, or made no A2A route", got)
	}
	before := generationOf(t, g.a, "")
	live := g.r.Client
	g.r.Client = heldAgent{live, behind}
	// The pass's status write finds the newer Agent.
	if _, err := g.r.Reconcile(context.Background(),
		ctrl.Request{NamespacedName: client.ObjectKeyFromObject(g.a)}); err != nil && !apierrors.IsConflict(err) {
		t.Fatal(err)
	}
	g.r.Client = live
	wantServes(t, "after the pass that was behind", g.a, "", readOnly)
	if got := generationOf(t, g.a, ""); got != before {
		t.Errorf("the pass that was behind took the route from generation %d to %d", before, got)
	}
}

// E4, a read that fails. It is not an answer: nothing is claimed, the pass
// returns the error, and the gate names what could not be read.
func TestNoCaseIsSentWhereACandidatesOwnHostCannotBeRead(t *testing.T) {
	for name, row := range map[string]struct {
		match          func(g *evalRig) func(client.ObjectKey, client.Object) bool
		binding, fault string
	}{
		"a2a-route": {func(g *evalRig) func(client.ObjectKey, client.Object) bool {
			return func(k client.ObjectKey, o client.Object) bool {
				_, ok := o.(*gatewayv1.HTTPRoute)
				return ok && k.Namespace == runNS(g.ns)
			}
		}, "", "because its tools could not be read"},
		"tool-route": {func(*evalRig) func(client.ObjectKey, client.Object) bool {
			return func(k client.ObjectKey, o client.Object) bool {
				_, ok := o.(*gatewayv1.HTTPRoute)
				return ok && k.Namespace == suiteGatewayNamespace
			}
		}, "mcp", "its route could not be read"},
		"tool-policy": {func(g *evalRig) func(client.ObjectKey, client.Object) bool {
			return func(k client.ObjectKey, o client.Object) bool {
				return o.GetObjectKind().GroupVersionKind() == controller.NewAgentgatewayPolicy().GroupVersionKind() && k.Namespace == suiteGatewayNamespace
			}
		}, "mcp", "its policy could not be read"},
	} {
		t.Run(name, func(t *testing.T) {
			g := firstGatedRig(t, "own-read-"+name, completeToolBinding, echo("a", "one"))
			g.up(t, 3)
			e, err := controller.NewEvalReconciler(k8s, failingGet{k8s, row.match(g)}, func() bool { return true }, g.r.Gateway)
			if err != nil {
				t.Fatal(err)
			}
			e.A2A.HTTP = g.stub
			if _, err := e.Reconcile(context.Background(), ctrl.Request{NamespacedName: client.ObjectKeyFromObject(g.a)}); !apierrors.IsServiceUnavailable(err) {
				t.Errorf("the pass returned %v, not the failed read", err)
			}
			g.waitsForTools(t, 0, row.binding, row.fault)
			driveUntil(t, g, "the promotion once it can be read", activeIs(g.dgst))
		})
	}
}

// onCard calls before on each card fetch.
type onCard struct {
	*a2aStub
	before func()
}

func (c onCard) Do(req *http.Request) (*http.Response, error) {
	if req.Method == http.MethodGet {
		c.before()
	}
	return c.a2aStub.Do(req)
}

// E4, the pass that starts a run: it fetches the card after it has seen the
// hosts up and before it claims the first case, so it looks at them again.
func TestARunStartLooksAtTheHostsAgainBeforeItsClaim(t *testing.T) {
	g := firstGatedRig(t, "own-again", completeToolBinding, echo("a", "one"))
	g.up(t, 3)
	fetched := 0
	g.e.A2A.HTTP = onCard{g.stub, func() {
		if fetched++; fetched == 1 {
			if err := k8s.Delete(context.Background(), bindingRoute(t, g.a, "")); err != nil {
				t.Error(err)
			}
		}
	}}
	g.evalPass(t)
	if fetched != 1 {
		t.Fatalf("setup: the pass fetched the card %d times", fetched)
	}
	if got := g.stub.postsTo(g.name); got != 0 {
		t.Errorf("%d cases were sent after the route went away", got)
	}
	g.evalPass(t)
	g.waitsForTools(t, 0, "mcp", "its route is gone")
	g.up(t, 4)
	driveUntil(t, g, "the promotion", activeIs(g.dgst))
}

// E4, the same look, when it cannot be made: the pass returns the error and
// claims nothing.
func TestARunStartThatCannotLookAgainClaimsNothing(t *testing.T) {
	g := firstGatedRig(t, "own-again-unread", completeToolBinding, echo("a", "one"))
	g.up(t, 3)
	fetched := false
	e, err := controller.NewEvalReconciler(k8s, failingGet{k8s, func(k client.ObjectKey, o client.Object) bool {
		_, ok := o.(*gatewayv1.HTTPRoute)
		return ok && fetched && k.Namespace == suiteGatewayNamespace
	}}, func() bool { return true }, g.r.Gateway)
	if err != nil {
		t.Fatal(err)
	}
	e.A2A.HTTP = onCard{g.stub, func() { fetched = true }}
	if _, err := e.Reconcile(context.Background(), ctrl.Request{NamespacedName: client.ObjectKeyFromObject(g.a)}); !fetched || !apierrors.IsServiceUnavailable(err) {
		t.Errorf("the pass fetched the card: %t, and returned %v, not the failed read", fetched, err)
	}
	if got := g.stub.postsTo(g.name); got != 0 {
		t.Errorf("%d cases were sent", got)
	}
	driveUntil(t, g, "the promotion", activeIs(g.dgst))
}

// E4, two hosts of its own: each is waited for.
func TestEachOfACandidatesOwnHostsIsWaitedFor(t *testing.T) {
	g := firstGatedRig(t, "own-two", func(a *assaydv1alpha1.Agent) {
		completeToolBinding(a)
		addOwnBinding(a)
	}, echo("a", "one"))
	for range 4 {
		gatewayReports(t, g.a, "")
		g.agentPass(t)
	}
	wantServes(t, "setup: the first host", g.a, "", readOnly)
	g.evalPass(t)
	g.waitsForTools(t, 0, "v2", "its route does not forward")

	// The hold stays on the record while the candidate is away.
	markAvailable(t, g.ns, controller.WorkloadName(g.name, g.rev), 0)
	g.agentPass(t)
	c := condition(liveAgent(t, g.a), assaydv1alpha1.CondGatesPassed)
	if c == nil || !strings.Contains(c.Message, "only once it is available again and its own tool hosts are up") {
		t.Errorf("GatesPassed does not say what starts the evals: %+v", c)
	}
	markAvailable(t, g.ns, controller.WorkloadName(g.name, g.rev), 1)
	g.up(t, 4)
	driveUntil(t, g, "the promotion", activeIs(g.dgst))
}

// The first pass after an edit has no candidate of the new spec yet. What it
// says of a host that carries nothing is that nobody serves it, not that a
// record is unreadable.
func TestTheFirstPassAfterAnEditSaysWhyAHostServesNothing(t *testing.T) {
	g := servedOwn(t, "own-first-pass")
	mustEdit(t, g.a, addOwnBinding)
	g.agentPass(t)
	c := condIs(t, g.a, assaydv1alpha1.CondToolPolicyApplied, metav1.ConditionFalse, controller.ReasonToolPolicyPending)
	if !strings.Contains(c.Message, "hostPrefix v2: the serving revision does not have this binding") {
		t.Errorf("ToolPolicyApplied says %s", c.Message)
	}
	first := firstGatedRig(t, "own-gate-gone", completeToolBinding, echo("a", "one"))
	first.up(t, 4)
	mustEdit(t, first.a, func(a *assaydv1alpha1.Agent) { a.Spec.Gates = nil })
	first.agentPass(t)
	c = condIs(t, first.a, assaydv1alpha1.CondToolPolicyApplied, metav1.ConditionFalse, controller.ReasonToolPolicyPending)
	if !strings.HasPrefix(c.Message, "waiting for a committed A2A serving route") {
		t.Errorf("no revision served, and ToolPolicyApplied says %s", c.Message)
	}
}

// E4, a Backend that no administrator approved, or no longer does once the Agent
// controller has looked: the host never comes up or goes away, and the evals
// wait. ToolPolicyApplied names the cause.
func TestNoCaseIsSentWhileTheCandidatesBackendIsNotApproved(t *testing.T) {
	never := firstGatedRig(t, "own-unapproved", func(a *assaydv1alpha1.Agent) {
		completeToolBinding(a)
		a.Spec.Tools[0].BackendRef.Name = "no-such-backend"
	}, echo("a", "one"))
	never.up(t, 3)
	never.evalPass(t)
	never.waitsForTools(t, 0, "mcp", "does not carry this revision's policy yet")
	condIs(t, never.a, assaydv1alpha1.CondToolPolicyApplied, metav1.ConditionFalse, controller.ReasonToolBackendNotApproved)

	mustCreateApprovedBackend(t, "own-lost-backend", "mcp.example.com", 8080)
	lost := firstGatedRig(t, "own-approval-lost", func(a *assaydv1alpha1.Agent) {
		completeToolBinding(a)
		a.Spec.Tools[0].BackendRef.Name = "own-lost-backend"
	}, echo("a", "one"))
	lost.up(t, 3)
	wantServes(t, "setup", lost.a, "", "own-lost-backend: read")
	withdrawApproval(t, "own-lost-backend")
	lost.up(t, 1)
	lost.evalPass(t)
	lost.waitsForTools(t, 0, "mcp", "")
}

// refusedIntent refuses to write a revision's tool intent.
type refusedIntent struct {
	client.Client
	on *bool
}

func (c refusedIntent) Create(ctx context.Context, o client.Object, opts ...client.CreateOption) error {
	if *c.on && o.GetLabels()[controller.ToolMaterialLabel] == "true" {
		return apierrors.NewForbidden(schema.GroupResource{Resource: "configmaps"}, o.GetName(), errors.New("a webhook refuses it"))
	}
	return c.Client.Create(ctx, o, opts...)
}

// E4, a candidate whose own intent could not be recorded has tools all the same:
// the hosts to wait for come from its spec.
func TestACandidateWhoseToolIntentIsNotRecordedWaits(t *testing.T) {
	refuse := true
	mustCreateApprovedBackend(t, "notice-backend", "mcp.example.com", 8080)
	ns := newNamespace(t)
	putSuite(t, ns, "smoke", echo("a", "one"))
	stub := newA2AStub()
	r := gatewayReconcilerWithSuites(stub)
	r.Client = refusedIntent{r.Client, &refuse}
	const name = "own-unrecorded"
	a := mustCreateAgent(t, ns, name, func(a *assaydv1alpha1.Agent) {
		a.Spec.Expose = &assaydv1alpha1.ExposeSpec{A2A: &assaydv1alpha1.ExposeProtocol{Auth: "none"}}
		a.Spec.Gates = []assaydv1alpha1.GateRef{{EvalSuiteRef: "smoke"}}
		completeToolBinding(a)
	})
	g := &evalRig{ns: ns, name: name, a: a, r: r, e: newEvalController(t, stub), stub: stub}
	g.e.Gateway = r.Gateway
	g.agentPass(t)
	_, g.dgst = g.bringUp(t)
	g.up(t, 2)
	if got := liveAgent(t, a).Status; got.CandidateRevisionDigest != g.dgst || got.ToolIntentChecksums[g.dgst] != "" {
		t.Fatalf("setup: the candidate's intent was recorded: %+v", got)
	}
	g.evalPass(t)
	g.waitsForTools(t, 0, "mcp", "does not carry this revision's policy yet")
	refuse = false
	g.up(t, 5)
	driveUntil(t, g, "the promotion once it is recorded", activeIs(g.dgst))
}

// E5. A revision serves at the live A2A route, and the status was lost, or its
// recorded tools were. Nothing of the candidate is published at a host that it
// uses, and its evals run as they did before: nothing is held.
func TestALostRecordGivesTheCandidateNoHost(t *testing.T) {
	for name, lose := range map[string]func(*testing.T, *evalRig){
		"status": func(t *testing.T, g *evalRig) {
			writeAgentStatus(t, g.a, func(st *assaydv1alpha1.AgentStatus) { *st = assaydv1alpha1.AgentStatus{} })
		},
		// The route forwards nothing, and its object is still there.
		"status-with-the-route-going": func(t *testing.T, g *evalRig) {
			rt := servingRoute(t, g.ns, g.name)
			rt.Finalizers = append(rt.Finalizers, "assayd-test/hold")
			update(t, rt)
			t.Cleanup(func() {
				if rt := servingRoute(t, g.ns, g.name); rt != nil {
					rt.Finalizers = nil
					update(t, rt)
				}
			})
			if err := k8s.Delete(context.Background(), rt); err != nil {
				t.Fatal(err)
			}
			writeAgentStatus(t, g.a, func(st *assaydv1alpha1.AgentStatus) { *st = assaydv1alpha1.AgentStatus{} })
		},
		"intent": func(t *testing.T, g *evalRig) { loseIntent(t, g.a, g.active) },
	} {
		t.Run(name, func(t *testing.T) {
			g := servedOwn(t, "own-lost-"+name)
			putSuite(t, g.ns, "smoke", evalCase("a", "one", "nope", ""))
			lose(t, g)
			rev, digest := g.edit(t, func(a *assaydv1alpha1.Agent) {
				a.Spec.Tools[0].AllowedTools = []string{"refund"}
				addOwnBinding(a)
			})
			check := func(when string) {
				t.Helper()
				if got := serves(t, g.a, ""); got != readOnly && got != nothing {
					t.Errorf("%s, a host that the serving revision uses serves %q", when, got)
				}
				if got := serves(t, g.a, "v2"); got == openOnly {
					t.Errorf("%s, the candidate has a host, and the serving revision's tools are not known", when)
				}
			}
			check("after the edit")
			for range 4 {
				g.up(t, 1)
				g.evalPass(t)
				check("during the evals")
			}
			if !verdictFor(digest, assaydv1alpha1.EvalVerdictFailed)(liveAgent(t, g.a)) || g.stub.sent(g.name, rev, "one") != 1 {
				t.Errorf("the evals did not run as they did before: %+v", g.eval(t))
			}
		})
	}
}

// E6. An Agent whose A2A auth does not compile has no A2A route. Its active
// revision keeps the tools that it passed with, and the candidate gets the host
// that revision does not use and no other.
func TestAnAgentWithNoA2ARouteKeepsItsTools(t *testing.T) {
	g := firstGatedRig(t, "own-no-a2a", func(a *assaydv1alpha1.Agent) {
		completeToolBinding(a)
		a.Spec.Expose.A2A.Auth = "oauth"
	}, echo("a", "one"))
	g.pass(t, g.dgst)
	if rt := servingRoute(t, g.ns, g.name); rt != nil {
		t.Fatalf("setup: there is an A2A route: %+v", rt.Spec)
	}
	wantServes(t, "after the promotion", g.a, "", readOnly)
	before := generationOf(t, g.a, "")
	putSuite(t, g.ns, "smoke", evalCase("a", "one", "nope", ""))
	rev, digest := g.edit(t, func(a *assaydv1alpha1.Agent) {
		a.Spec.Tools[0].AllowedTools = []string{"refund"}
		addOwnBinding(a)
	})
	g.up(t, 4)
	wantServes(t, "beside a candidate", g.a, "", readOnly)
	wantServes(t, "beside a candidate", g.a, "v2", openOnly)
	driveUntil(t, g, "the Failed verdict", verdictFor(digest, assaydv1alpha1.EvalVerdictFailed))
	if g.stub.sent(g.name, rev, "one") != 1 {
		t.Error("the candidate's case was not sent once")
	}
	g.up(t, 2)
	wantServes(t, "after the failure", g.a, "", readOnly)
	if got := generationOf(t, g.a, ""); got != before {
		t.Errorf("the active revision's route went from generation %d to %d", before, got)
	}

	// Once promoted, it keeps the host that it passed with, and is given no
	// other while no A2A route is published.
	putSuite(t, g.ns, "smoke", echo("a", "two"))
	g.pass(t, digest)
	wantServes(t, "after the second promotion", g.a, "v2", openOnly)
	wantServes(t, "after the second promotion", g.a, "", nothing)
}

// An Agent like that with no gate gets no tool host: its active revision keeps
// what it has, and it never had one.
func TestAnUngatedAgentWithNoA2ARouteGetsNoToolHost(t *testing.T) {
	mustCreateApprovedBackend(t, "notice-backend", "mcp.example.com", 8080)
	a := mustCreateAgent(t, newNamespace(t), "own-no-gate", func(a *assaydv1alpha1.Agent) {
		completeToolBinding(a)
		a.Spec.Expose = &assaydv1alpha1.ExposeSpec{A2A: &assaydv1alpha1.ExposeProtocol{Auth: "oauth"}}
	})
	r, _ := createReconciler()
	promote(t, r, a)
	for range 3 {
		reconcileOnce(t, r, a)
	}
	if got := serves(t, a, ""); got != nothing && got != noRoute {
		t.Errorf("the host serves %q", got)
	}
}

// Nor does a new revision of an Agent that serves with no gate: the host that it
// adds is up once it serves.
func TestAnUngatedRevisionGetsTheHostItAddsAtItsPromotion(t *testing.T) {
	mustCreateApprovedBackend(t, "notice-backend", "mcp.example.com", 8080)
	a, r, _ := servedNoneAgent(t, "own-ungated", completeToolBinding)
	g := &evalRig{ns: a.Namespace, name: a.Name, a: a, r: r}
	g.up(t, 4)
	wantServes(t, "setup", a, "", readOnly)
	mustEdit(t, a, addOwnBinding)
	spec := liveAgent(t, a).Spec
	for range 4 {
		g.up(t, 1)
		if got := serves(t, a, "v2"); got == openOnly {
			t.Fatal("the host has the new revision's policy, and nothing evaluates that revision")
		}
	}
	if got := liveAgent(t, a).Status.CandidateRevisionDigest; got != revision.MustDigest(spec) {
		t.Fatalf("setup: the new revision is not the candidate: %q", got)
	}
	markAvailable(t, g.ns, controller.WorkloadName(g.name, revision.MustHash(spec)), 1)
	g.up(t, 5)
	wantServes(t, "once it serves", a, "v2", openOnly)
}

// refusedOnce refuses the first n updates of one object, or of one Agent's
// status.
type refusedOnce struct {
	client.Client
	name   string
	status bool
	n      *int
}

func (c refusedOnce) refuse(o client.Object) error {
	if o.GetName() != c.name || *c.n == 0 {
		return nil
	}
	*c.n--
	return apierrors.NewConflict(schema.GroupResource{Resource: "objects"}, o.GetName(), errors.New("injected"))
}

func (c refusedOnce) Update(ctx context.Context, o client.Object, opts ...client.UpdateOption) error {
	if _, ok := o.(*gatewayv1.HTTPRoute); ok && !c.status {
		if err := c.refuse(o); err != nil {
			return err
		}
	}
	return c.Client.Update(ctx, o, opts...)
}

func (c refusedOnce) Status() client.SubResourceWriter { return refusedStatus{c.Client.Status(), c} }

type refusedStatus struct {
	client.SubResourceWriter
	c refusedOnce
}

func (s refusedStatus) Update(ctx context.Context, o client.Object, opts ...client.SubResourceUpdateOption) error {
	if a, ok := o.(*assaydv1alpha1.Agent); ok && s.c.status && a.Status.CandidateRevision == "" {
		if err := s.c.refuse(o); err != nil {
			return err
		}
	}
	return s.SubResourceWriter.Update(ctx, o, opts...)
}

// E6, the promotion of a revision with a host of its own, where the write to the
// A2A route or the one to the status is refused once. Hosts may go down for some
// passes, and every one comes back.
func TestARefusedWriteAtAPromotionEndsWithEveryHostUp(t *testing.T) {
	for name, status := range map[string]bool{"route": false, "status": true} {
		t.Run(name, func(t *testing.T) {
			g := servedOwn(t, "own-refused-"+name)
			_, digest := g.edit(t, addOwnBinding)
			g.up(t, 4)
			g.evalPass(t)
			g.evalPass(t)
			if !verdictFor(digest, assaydv1alpha1.EvalVerdictPassed)(liveAgent(t, g.a)) {
				t.Fatalf("setup: the candidate has not passed: %+v", g.eval(t))
			}
			n := 1
			c := refusedOnce{Client: g.r.Client, name: g.name, status: status, n: &n}
			if !status {
				c.name = servingRoute(t, g.ns, g.name).Name
			}
			g.r.Client = c
			_, err := g.r.Reconcile(context.Background(), ctrl.Request{NamespacedName: client.ObjectKeyFromObject(g.a)})
			if n != 0 {
				t.Fatalf("setup: the promoting pass made no such write (%v)", err)
			}
			wantServes(t, "after the refused write", g.a, "", readOnly)
			g.up(t, 8)
			if got := liveAgent(t, g.a).Status.ActiveRevisionDigest; got != digest {
				t.Fatalf("the candidate was not promoted: %s", got)
			}
			wantServes(t, "settled", g.a, "", readOnly)
			wantServes(t, "settled", g.a, "v2", openOnly)
		})
	}
}

// E16. The write to the A2A route is refused at a promotion, and the spec
// changes again before the route has moved. The active revision's own host never
// gets the next candidate's list, also where the active revision's record is
// gone, and it is up once the route has moved. That host is one that the second
// revision added to the first one's, or its first tool.
func TestAHostOfTheActiveRevisionIsNeverTheNextCandidates(t *testing.T) {
	for name, row := range map[string]struct{ first, lost bool }{
		"recorded":               {},
		"record-gone":            {lost: true},
		"first-tool":             {first: true},
		"first-tool-record-gone": {first: true, lost: true},
	} {
		t.Run(name, func(t *testing.T) {
			lost := row.lost
			var g *evalRig
			if row.first {
				g = servedThenGated(t, "own-lag-"+name, noToolsAtAll, echo("a", "one"))
			} else {
				g = servedOwn(t, "own-lag-"+name)
			}
			_, second := g.edit(t, addOwnBinding)
			g.up(t, 4)
			g.evalPass(t)
			g.evalPass(t)
			if !verdictFor(second, assaydv1alpha1.EvalVerdictPassed)(liveAgent(t, g.a)) {
				t.Fatalf("setup: the second revision has not passed: %+v", g.eval(t))
			}
			live, n := g.r.Client, 1000
			g.r.Client = refusedOnce{Client: live, name: servingRoute(t, g.ns, g.name).Name, n: &n}
			// lagging reconciles with the write refused, and looks at the new
			// host after each pass.
			lagging := func(passes int) {
				t.Helper()
				for range passes {
					gatewayReports(t, g.a, "", "v2")
					if _, err := g.r.Reconcile(context.Background(),
						ctrl.Request{NamespacedName: client.ObjectKeyFromObject(g.a)}); err == nil {
						t.Fatal("setup: the pass did not try the A2A route's write")
					}
					if got := serves(t, g.a, "v2"); got == "notice-backend: close" {
						t.Fatal("the active revision's host carries the next candidate's list")
					}
				}
			}
			lagging(2)
			if got := liveAgent(t, g.a).Status.ActiveRevisionDigest; got != second {
				t.Fatalf("setup: %s is active, want the second revision", got)
			}
			if lost {
				loseIntent(t, g.a, second)
			}
			mustEdit(t, g.a, func(a *assaydv1alpha1.Agent) {
				a.Spec.Tools[len(a.Spec.Tools)-1].AllowedTools = []string{"close"}
			})
			spec := liveAgent(t, g.a).Spec
			lagging(2)
			markAvailable(t, g.ns, controller.WorkloadName(g.name, revision.MustHash(spec)), 1)
			lagging(4)
			if got := liveAgent(t, g.a).Status.CandidateRevisionDigest; got != revision.MustDigest(spec) {
				t.Fatalf("setup: the third revision is not the candidate: %s", got)
			}
			said, why := "until one that has it serves", controller.ReasonToolPolicyPending
			if lost {
				said, why = "the recorded tool intent of the active revision is gone", controller.ReasonToolPolicyUnverifiable
			}
			if c := condIs(t, g.a, assaydv1alpha1.CondToolPolicyApplied, metav1.ConditionFalse, why); !strings.Contains(c.Message, said) {
				t.Errorf("ToolPolicyApplied does not say %q: %s", said, c.Message)
			}
			if lost {
				// A host that counts as used is never waited for: the evals run.
				for range 2 {
					g.evalPass(t)
				}
				if e := g.eval(t); e.RevisionDigest != revision.MustDigest(spec) || e.Blocked != nil {
					t.Errorf("the third revision's evals did not start: %+v, blocked by %+v", e, e.Blocked)
				}
				return
			}
			// While the record cannot be read, nothing is claimed or said.
			noticeIs(t, g.a, metav1.ConditionFalse, controller.ReasonEvalRunning, evalToolNotice)
			sent := g.stub.postsTo(g.name)
			failing := failingGet{k8s, intentRecord(g.a, second)}
			e, err := controller.NewEvalReconciler(k8s, failing, func() bool { return true }, g.r.Gateway)
			if err != nil {
				t.Fatal(err)
			}
			e.A2A.HTTP = g.stub
			g.r.Reader = failing
			lagging(1)
			noticeIs(t, g.a, metav1.ConditionFalse, controller.ReasonEvalRunning, noToolNotice)
			g.r.Reader = nil
			// The first pass may only clear the run of the revision before.
			for range 2 {
				_, err = e.Reconcile(context.Background(), ctrl.Request{NamespacedName: client.ObjectKeyFromObject(g.a)})
			}
			if !apierrors.IsServiceUnavailable(err) || g.stub.postsTo(g.name) != sent {
				t.Errorf("the eval pass returned %v, not the failed read, or sent a case", err)
			}
			g.r.Client = live
			g.up(t, 4)
			wantServes(t, "once the route has moved", g.a, "v2", openOnly)
			if !row.first {
				wantServes(t, "once the route has moved", g.a, "", readOnly)
			}
		})
	}
}

// atA2AWrite calls look before each write to one Agent's A2A route.
type atA2AWrite struct {
	client.Client
	name string
	look func()
}

func (c atA2AWrite) Update(ctx context.Context, o client.Object, opts ...client.UpdateOption) error {
	if _, ok := o.(*gatewayv1.HTTPRoute); ok && o.GetName() == c.name {
		c.look()
	}
	return c.Client.Update(ctx, o, opts...)
}

// A pin or a restored spec can promote another revision than the candidate that
// the host was given to, on the pass that finds it. The host stops forwarding
// before the A2A route names that revision, and where it can't be stopped
// nothing is promoted.
func TestAPromotionNeverServesWithAnotherCandidatesList(t *testing.T) {
	const closeOnly = "notice-backend: close"
	closes := func(a *assaydv1alpha1.Agent) { a.Spec.Tools[1].AllowedTools = []string{"close"} }
	for name, setup := range map[string]func(*testing.T, *evalRig) (string, func(*assaydv1alpha1.Agent)){
		// The first revision, which has the host, served; the second, without
		// it, serves; the third is the candidate, and the first is pinned.
		"pin": func(t *testing.T, g *evalRig) (string, func(*assaydv1alpha1.Agent)) {
			_, first := g.edit(t, addOwnBinding)
			g.pass(t, first)
			_, second := g.edit(t, func(a *assaydv1alpha1.Agent) { a.Spec.Tools = a.Spec.Tools[:1] })
			g.pass(t, second)
			g.edit(t, func(a *assaydv1alpha1.Agent) { addOwnBinding(a); closes(a) })
			return first, func(a *assaydv1alpha1.Agent) {
				a.Spec.Release = &assaydv1alpha1.ReleaseSpec{TargetRevisionDigest: first}
			}
		},
		// The second revision passed, and the spec changed before its promotion;
		// then it changes back.
		"put-back": func(t *testing.T, g *evalRig) (string, func(*assaydv1alpha1.Agent)) {
			_, second := g.edit(t, addOwnBinding)
			g.up(t, 4)
			g.evalPass(t)
			g.evalPass(t)
			if !verdictFor(second, assaydv1alpha1.EvalVerdictPassed)(liveAgent(t, g.a)) {
				t.Fatalf("setup: the second revision has not passed: %+v", g.eval(t))
			}
			g.edit(t, closes)
			return second, func(a *assaydv1alpha1.Agent) { a.Spec.Tools[1].AllowedTools = []string{"open"} }
		},
	} {
		t.Run(name, func(t *testing.T) {
			g := servedOwn(t, "own-superseded-"+name)
			want, change := setup(t, g)
			g.up(t, 4)
			wantServes(t, "setup: before the change", g.a, "v2", closeOnly)
			from := liveAgent(t, g.a).Status.ActiveRevisionDigest
			mustEdit(t, g.a, change)

			live, a2a := g.r.Client, servingRoute(t, g.ns, g.name).Name
			n := 1
			g.r.Client = refusedOnce{Client: live, name: bindingRoute(t, g.a, "v2").Name, n: &n}
			_, err := g.r.Reconcile(context.Background(), ctrl.Request{NamespacedName: client.ObjectKeyFromObject(g.a)})
			if n != 0 || !apierrors.IsConflict(err) {
				t.Errorf("the pass returned %v, not the withdrawal's failure (%d not made)", err, n)
			}
			if got := liveAgent(t, g.a).Status.ActiveRevisionDigest; got != from {
				t.Error("a revision was promoted while the host still had another candidate's list")
			}

			looked := false
			g.r.Client = atA2AWrite{live, a2a, func() {
				if !looked {
					wantServes(t, "as the A2A route is written", g.a, "v2", nothing)
				}
				looked = true
			}}
			g.up(t, 1)
			if got := liveAgent(t, g.a).Status.ActiveRevisionDigest; got != want || !looked {
				t.Fatalf("setup: the pass left %s active, and wrote the A2A route: %t", got, looked)
			}
			for range 5 {
				if got := serves(t, g.a, "v2"); got == closeOnly {
					t.Error("the revision that serves has another candidate's list")
				}
				g.up(t, 1)
			}
			wantServes(t, "settled", g.a, "v2", openOnly)
			wantServes(t, "settled", g.a, "", readOnly)
		})
	}
}

// A candidate's evals wait until the host that an earlier candidate left has
// stopped, where the new one has no list of its own there: that list would
// otherwise be the one it passes with. That is so where the binding lost its
// list and where it is gone.
func TestNoCaseIsSentWhileAnEarlierCandidatesHostForwards(t *testing.T) {
	for name, change := range map[string]func(*assaydv1alpha1.Agent){
		"no-list":    func(a *assaydv1alpha1.Agent) { a.Spec.Tools[0].AllowedTools = nil },
		"no-binding": func(a *assaydv1alpha1.Agent) { a.Spec.Tools = nil },
	} {
		t.Run(name, func(t *testing.T) {
			g := firstGatedRig(t, "own-left-"+name, completeToolBinding, echo("a", "one"))
			g.up(t, 4)
			wantServes(t, "setup: the first candidate", g.a, "", readOnly)

			live := g.r.Client
			g.r.Client = refusedAlways{live, bindingRoute(t, g.a, "").Name}
			_, digest := g.edit(t, change)
			g.up(t, 1)
			wantServes(t, "while the withdrawal is refused", g.a, "", readOnly)
			g.evalPass(t)
			g.waitsForTools(t, 0, "", "the tool host without a hostPrefix is not this revision's")
			g.waitsForTools(t, 0, "", "its route still forwards")

			e, err := controller.NewEvalReconciler(k8s, failingGet{k8s, func(k client.ObjectKey, o client.Object) bool {
				_, ok := o.(*gatewayv1.HTTPRoute)
				return ok && k.Namespace == suiteGatewayNamespace
			}}, func() bool { return true }, g.r.Gateway)
			if err != nil {
				t.Fatal(err)
			}
			e.A2A.HTTP = g.stub
			if _, err := e.Reconcile(context.Background(), ctrl.Request{NamespacedName: client.ObjectKeyFromObject(g.a)}); !apierrors.IsServiceUnavailable(err) {
				t.Errorf("the pass returned %v, not the failed read", err)
			}
			g.waitsForTools(t, 0, "", "its route could not be read")

			g.r.Client = live
			g.agentPass(t)
			wantServes(t, "withdrawn", g.a, "", nothing)
			g.evalPass(t)
			g.waitsForTools(t, 0, "", "the Gateway does not report its route withdrawn yet")

			g.up(t, 2)
			driveUntil(t, g, "the promotion", activeIs(digest))
			if got := g.stub.postsTo(g.name); got != 1 {
				t.Errorf("%d cases were sent, want 1", got)
			}
			if got := serves(t, g.a, ""); got == readOnly {
				t.Error("the promoted revision serves with an earlier candidate's list")
			}
		})
	}
}

// Such a host whose route is somebody else's object now is not waited for.
func TestAReplacedToolRouteHoldsNoEvals(t *testing.T) {
	g := firstGatedRig(t, "own-left-taken", completeToolBinding, echo("a", "one"))
	g.up(t, 4)
	taken := bindingRoute(t, g.a, "")
	taken.Labels = nil
	deletedAndMadeAgain(t, taken)
	_, digest := g.edit(t, func(a *assaydv1alpha1.Agent) { a.Spec.Tools[0].AllowedTools = nil })
	driveUntil(t, g, "the promotion", activeIs(digest))
}

// Nor is a report of the withdrawal, once the Gateway that would make it is gone.
func TestAGatewayThatIsGoneHoldsNoEvals(t *testing.T) {
	g := firstGatedRig(t, "own-left-nogw", completeToolBinding, echo("a", "one"))
	g.up(t, 4)
	g.edit(t, func(a *assaydv1alpha1.Agent) { a.Spec.Tools[0].AllowedTools = nil })
	g.r.Reader = noGateway{k8s}
	for range 3 {
		g.agentPass(t)
	}
	g.evalPass(t)
	g.evalPass(t)
	if got := g.stub.postsTo(g.name); got != 1 {
		t.Errorf("%d cases were sent, want 1: %+v", got, g.eval(t))
	}
}

type noGateway struct{ client.Reader }

func (n noGateway) Get(ctx context.Context, k client.ObjectKey, o client.Object, opts ...client.GetOption) error {
	if _, ok := o.(*gatewayv1.Gateway); ok {
		return apierrors.NewNotFound(schema.GroupResource{Resource: "gateways"}, k.Name)
	}
	return n.Reader.Get(ctx, k, o, opts...)
}

// An object of another Agent with the A2A route's name is an answer and not a
// failed read: a first revision is evaluated without its tools, as before
// design 39 (its §8). The Agent's own passes report the collision and fail.
func TestAnotherAgentsA2ARouteHoldsNoEvals(t *testing.T) {
	g := firstGatedRig(t, "own-a2a-taken", completeToolBinding, echo("a", "one"))
	g.up(t, 3)
	name, err := compiler.ServingRouteName(g.name)
	if err != nil {
		t.Fatal(err)
	}
	if err := k8s.Create(context.Background(), &gatewayv1.HTTPRoute{ObjectMeta: metav1.ObjectMeta{
		Namespace: runNS(g.ns), Name: name, Labels: map[string]string{controller.LabelAgentUID: "another",
			controller.LabelAgent: "another", controller.LabelAgentNamespace: g.ns}}}); err != nil {
		t.Fatal(err)
	}
	g.evalPass(t)
	g.evalPass(t)
	if got := g.stub.postsTo(g.name); got != 1 {
		t.Errorf("%d cases were sent, want 1: %+v", got, g.eval(t))
	}
}

// Nor is one whose route is gone, also before the operator has seen that.
func TestAToolRouteThatIsGoneHoldsNoEvals(t *testing.T) {
	g := firstGatedRig(t, "own-left-gone", completeToolBinding, echo("a", "one"))
	g.up(t, 4)
	g.edit(t, func(a *assaydv1alpha1.Agent) { a.Spec.Tools[0].AllowedTools = nil })
	g.agentPass(t)
	g.evalPass(t)
	g.waitsForTools(t, 0, "", "the Gateway does not report its route withdrawn yet")
	if err := k8s.Delete(context.Background(), bindingRoute(t, g.a, "")); err != nil {
		t.Fatal(err)
	}
	g.evalPass(t)
	g.evalPass(t)
	if got := g.stub.postsTo(g.name); got != 1 {
		t.Errorf("%d cases were sent, want 1: %+v", got, g.eval(t))
	}
}

// A candidate that drops the list of a host in use leaves the serving
// revision's there, and its evals run as they did.
func TestACandidateWithoutAListLeavesTheServingRevisionsHostUp(t *testing.T) {
	g := servedOwn(t, "own-left-serving")
	before := generationOf(t, g.a, "")
	_, digest := g.edit(t, func(a *assaydv1alpha1.Agent) { a.Spec.Tools[0].AllowedTools = nil })
	live := g.r.Reader
	g.r.Reader = failingGet{k8s, func(k client.ObjectKey, o client.Object) bool {
		_, ok := o.(*gatewayv1.HTTPRoute)
		return ok && k.Namespace == runNS(g.ns)
	}}
	res, err := g.r.Reconcile(context.Background(), ctrl.Request{NamespacedName: client.ObjectKeyFromObject(g.a)})
	if err != nil || res.RequeueAfter == 0 || res.RequeueAfter > 5*time.Second {
		t.Errorf("it is not known whose the host is, and the pass is repeated after %s (%v)", res.RequeueAfter, err)
	}
	g.r.Reader = live
	g.up(t, 2)
	if got := generationOf(t, g.a, ""); got != before {
		t.Errorf("the serving revision's route went from generation %d to %d", before, got)
	}
	wantServes(t, "before the promotion", g.a, "", readOnly)
	driveUntil(t, g, "the promotion", activeIs(digest))
}

// newAdmissionToken is an operator to which no earlier approval of a Backend
// counts.
type newAdmissionToken struct{ effectiveToolAttester }

func (newAdmissionToken) Token() string { return "11111111-0000-0000-0000-000000000000-new" }

// While it is not known whose a host is, a binding whose list was taken away
// does not keep the host up against the other reasons to cut it.
func TestABindingWithoutAListIsStillCutForTheOtherReasons(t *testing.T) {
	for name, lose := range map[string]func(t *testing.T, g *evalRig){
		"approval": func(_ *testing.T, g *evalRig) { g.r.ToolAttestation = newAdmissionToken{} },
		"policy":   func(t *testing.T, g *evalRig) { mustDelete(t, bindingPolicy(t, g.a, "")) },
	} {
		t.Run(name, func(t *testing.T) {
			g := servedOwn(t, "own-nolist-"+name)
			g.edit(t, func(a *assaydv1alpha1.Agent) { a.Spec.Tools[0].AllowedTools = nil })
			g.r.Reader = failingGet{k8s, func(k client.ObjectKey, o client.Object) bool {
				_, ok := o.(*gatewayv1.HTTPRoute)
				return ok && k.Namespace == runNS(g.ns)
			}}
			if !toolRouteForwards(bindingRoute(t, g.a, "")) {
				t.Fatal("setup: the serving revision's host is down already")
			}
			lose(t, g)
			_, _ = g.r.Reconcile(context.Background(), ctrl.Request{NamespacedName: client.ObjectKeyFromObject(g.a)})
			if toolRouteForwards(bindingRoute(t, g.a, "")) {
				t.Error("the host still forwards")
			}
		})
	}
}

// A promotion held by a withdrawal that is refused for good says so. The pass
// ends there, so nothing else of it reaches the status.
func TestAPromotionThatCannotWithdrawAHostSaysSo(t *testing.T) {
	for name, hostPrefix := range map[string]string{"bare": "", "prefixed": "v2"} {
		t.Run(name, func(t *testing.T) {
			g := servedThenGated(t, "own-held-"+name, func(a *assaydv1alpha1.Agent) {
				first := ownBinding("read")
				first.Name, first.HostPrefix = "first", "first"
				a.Spec.Tools = []assaydv1alpha1.ToolBinding{first}
			}, echo("a", "one"))
			from := liveAgent(t, g.a).Status.ActiveRevisionDigest
			add := func(tool string) func(*assaydv1alpha1.Agent) {
				return func(a *assaydv1alpha1.Agent) {
					// The host "aaa" is withdrawn before v2, and after the one
					// without a hostPrefix.
					b, other := ownBinding(tool), ownBinding(tool)
					b.Name, b.HostPrefix = "second", hostPrefix
					other.Name, other.HostPrefix = "aaa", "aaa"
					a.Spec.Tools = append(a.Spec.Tools[:1:1], b, other)
				}
			}
			up := func(n int) {
				for range n {
					gatewayReports(t, g.a, "first", "aaa")
					g.up(t, 1)
				}
			}
			up(4)
			rev, digest := g.edit(t, add("open"))
			up(4)
			g.evalPass(t)
			g.evalPass(t)
			if !verdictFor(digest, assaydv1alpha1.EvalVerdictPassed)(liveAgent(t, g.a)) {
				t.Fatalf("setup: the second revision has not passed: %+v", g.eval(t))
			}
			g.edit(t, add("close"))
			up(4)
			mustEdit(t, g.a, add("open"))
			live := g.r.Client
			route := bindingRoute(t, g.a, hostPrefix)
			g.r.Client = refusedAlways{live, route.Name}
			for range 3 {
				_, err := g.r.Reconcile(context.Background(), ctrl.Request{NamespacedName: client.ObjectKeyFromObject(g.a)})
				if !apierrors.IsForbidden(err) {
					t.Fatalf("the pass returned %v, not the refusal", err)
				}
			}
			a := liveAgent(t, g.a)
			if a.Status.ActiveRevisionDigest != from {
				t.Error("a revision was promoted while the host still had another candidate's list")
			}
			c := condIs(t, g.a, assaydv1alpha1.CondToolPolicyApplied, metav1.ConditionFalse, controller.ReasonToolPolicyUnverifiable)
			host := "the tool host without a hostPrefix"
			if hostPrefix != "" {
				host = "the tool host with hostPrefix " + hostPrefix
			}
			for _, want := range []string{"revision " + rev + " is not promoted yet", host, route.Name, "Forbidden"} {
				if !strings.Contains(c.Message, want) {
					t.Errorf("ToolPolicyApplied does not say %q: %s", want, c.Message)
				}
			}
			if c.ObservedGeneration != a.Generation {
				t.Errorf("ToolPolicyApplied is of generation %d, not %d", c.ObservedGeneration, a.Generation)
			}
			g.r.Client = live
			up(4)
			if got := liveAgent(t, g.a).Status.ActiveRevisionDigest; got != digest {
				t.Errorf("once it can be withdrawn, %s is active", got)
			}
			condIs(t, g.a, assaydv1alpha1.CondToolPolicyApplied, metav1.ConditionTrue, controller.ReasonToolBindingComplete)
		})
	}
}

// refusedAlways refuses every update of one route.
type refusedAlways struct {
	client.Client
	name string
}

func (c refusedAlways) Update(ctx context.Context, o client.Object, opts ...client.UpdateOption) error {
	if _, ok := o.(*gatewayv1.HTTPRoute); ok && o.GetName() == c.name {
		return apierrors.NewForbidden(schema.GroupResource{Resource: "httproutes"}, c.name, errors.New("injected"))
	}
	return c.Client.Update(ctx, o, opts...)
}

// Such a host whose route is somebody else's object now is nothing that the
// operator can stop, and it holds no promotion.
func TestAReplacedToolRouteHoldsNoPromotion(t *testing.T) {
	g := servedOwn(t, "own-superseded-taken")
	_, second := g.edit(t, addOwnBinding)
	g.up(t, 4)
	g.evalPass(t)
	g.evalPass(t)
	g.edit(t, func(a *assaydv1alpha1.Agent) { a.Spec.Tools[1].AllowedTools = []string{"close"} })
	g.up(t, 4)
	wantServes(t, "setup: before the change", g.a, "v2", "notice-backend: close")
	taken := bindingRoute(t, g.a, "v2")
	taken.Labels = nil
	deletedAndMadeAgain(t, taken)
	mustEdit(t, g.a, func(a *assaydv1alpha1.Agent) { a.Spec.Tools[1].AllowedTools = []string{"open"} })
	g.agentPass(t)
	if got := liveAgent(t, g.a).Status.ActiveRevisionDigest; got != second {
		t.Errorf("%s is active, want the revision that passed", got)
	}
}

// E11. The three steps that have a changed list evaluated, then a rollback to
// the revision before them: it has no tools until its binding is back in the
// spec beside the pin.
func TestAChangedToolListIsEvaluatedInThreeSteps(t *testing.T) {
	g := servedOwn(t, "own-steps")
	_, second := g.edit(t, addOwnBinding)
	g.pass(t, second)
	wantServes(t, "after step 2", g.a, "", readOnly)
	wantServes(t, "after step 2", g.a, "v2", openOnly)

	_, third := g.edit(t, func(a *assaydv1alpha1.Agent) { a.Spec.Tools = a.Spec.Tools[1:] })
	if got := liveAgent(t, g.a).Status.ActiveRevisionDigest; got != second {
		t.Fatalf("setup: %s serves during step 3", got)
	}
	if got := serves(t, g.a, ""); got == readOnly {
		t.Error("the old host still serves once its binding is gone")
	}
	wantServes(t, "during step 3", g.a, "v2", openOnly)
	g.pass(t, third)
	wantServes(t, "after step 3", g.a, "", noRoute)
	wantServes(t, "after step 3", g.a, "v2", openOnly)

	mustEdit(t, g.a, func(a *assaydv1alpha1.Agent) {
		a.Spec.Release = &assaydv1alpha1.ReleaseSpec{TargetRevisionDigest: g.dgst}
	})
	g.up(t, 6)
	if got := liveAgent(t, g.a).Status.ActiveRevisionDigest; got != g.dgst {
		t.Fatalf("setup: the pin did not take: %s serves", got)
	}
	wantServes(t, "rolled back without the old binding", g.a, "", noRoute)
	if got := serves(t, g.a, "v2"); got == openOnly {
		t.Error("the revision rolled back to has a host that it never had")
	}
	mustEdit(t, g.a, func(a *assaydv1alpha1.Agent) {
		completeToolBinding(a)
		addOwnBinding(a)
	})
	g.up(t, 6)
	wantServes(t, "with the old binding back beside the pin", g.a, "", readOnly)
	if tp := liveAgent(t, g.a).Status.ToolPolicy; tp == nil || tp.ServingDigest != g.dgst {
		t.Errorf("no publication is recorded for the revision rolled back to: %+v", tp)
	}
}
