// SPDX-FileCopyrightText: 2026 Quinyte
// SPDX-License-Identifier: Apache-2.0

package envtest

import (
	"context"
	"strings"
	"testing"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	gatewayv1 "sigs.k8s.io/gateway-api/apis/v1"

	assaydv1alpha1 "github.com/Quinyte/assayd/api/v1alpha1"
	"github.com/Quinyte/assayd/internal/compiler"
	"github.com/Quinyte/assayd/internal/controller"
	"github.com/Quinyte/assayd/internal/revision"
)

// Design 36 §3. The two sentences are written out here, not read from the
// controller, so that a change to either is a change to a test.
const (
	evalToolNotice = "Evals do not use a revision's own tool policy; through the tool route they reach at " +
		"most the tools of the revision serving at the time, and none if none was"
	firstToolNotice = "No revision is serving, so this one has no tool route during its evals; if its suite " +
		"needs a tool, publish it once without the gate, which serves it unevaluated, then add the gate"
)

// noticeIs fails unless GatesPassed has the status and reason, ends as it
// should, and neither sentence is on Ready. first is whether the second
// sentence is due; nothing is due when due is false.
func noticeIs(t *testing.T, a *assaydv1alpha1.Agent, status metav1.ConditionStatus, reason string, due, first bool) {
	t.Helper()
	c := condIs(t, a, assaydv1alpha1.CondGatesPassed, status, reason)
	end := ""
	switch {
	case due && first:
		end = ". " + evalToolNotice + ". " + firstToolNotice
	case due:
		end = ". " + evalToolNotice
	}
	if !strings.HasSuffix(c.Message, end) {
		t.Errorf("GatesPassed=%s/%s does not end %q: %s", c.Status, c.Reason, end, c.Message)
	}
	want := map[string]int{evalToolNotice: 0, firstToolNotice: 0}
	if due {
		want[evalToolNotice] = 1
		if first {
			want[firstToolNotice] = 1
		}
	}
	for s, n := range want {
		if got := strings.Count(c.Message, s); got != n {
			t.Errorf("GatesPassed=%s/%s carries %q %d times, want %d: %s", c.Status, c.Reason, s, got, n, c.Message)
		}
	}
	r := condition(liveAgent(t, a), assaydv1alpha1.CondReady)
	if r == nil {
		t.Fatal("Ready is not set")
	}
	if strings.Contains(r.Message, "tool policy") || strings.Contains(r.Message, "tool route") {
		t.Errorf("Ready carries the notice: %s", r.Message)
	}
}

func completeToolBinding(a *assaydv1alpha1.Agent) {
	a.Spec.Tools = []assaydv1alpha1.ToolBinding{{Name: "mcp",
		BackendRef: &assaydv1alpha1.ToolBackendRef{Name: "notice-backend"}, AllowedTools: []string{"read"}}}
}

func gatewayReconcilerWithSuites(stub *a2aStub) *controller.AgentReconciler {
	r, _ := createReconciler()
	r.EvalSuiteInstalled = func() bool { return true }
	r.CardClient = stub
	return r
}

// firstGatedRig is a gated Agent that has never served, its first revision
// available and carded: the state in which that revision's run starts.
func firstGatedRig(t *testing.T, name string, tools func(*assaydv1alpha1.Agent),
	cases ...assaydv1alpha1.EvalCase) *evalRig {
	t.Helper()
	ns := newNamespace(t)
	sd := putSuite(t, ns, "smoke", cases...)
	stub := newA2AStub()
	a := mustCreateAgent(t, ns, name, func(a *assaydv1alpha1.Agent) {
		a.Spec.Expose = &assaydv1alpha1.ExposeSpec{A2A: &assaydv1alpha1.ExposeProtocol{Auth: "none"}}
		a.Spec.Gates = []assaydv1alpha1.GateRef{{EvalSuiteRef: "smoke"}}
		tools(a)
	})
	g := &evalRig{ns: ns, name: name, a: a, r: gatewayReconcilerWithSuites(stub),
		e: newEvalController(t, stub), stub: stub, suiteDgst: sd,
		rev: revision.MustHash(a.Spec), dgst: revision.MustDigest(a.Spec)}
	g.agentPass(t)
	g.agentPass(t)
	markAvailable(t, ns, controller.WorkloadName(name, g.rev), 1)
	g.agentPass(t)
	if !cardRecorded(&liveAgent(t, a).Status, g.dgst) {
		t.Fatal("setup: the first revision's card was not recorded")
	}
	return g
}

// restart replaces the Agent reconciler, as an operator restart does.
func (g *evalRig) restart(t *testing.T) {
	t.Helper()
	g.r = gatewayReconcilerWithSuites(g.stub)
	g.agentPass(t)
}

// steady checks the notice now, after a further pass and after a restart.
func (g *evalRig) steady(t *testing.T, status metav1.ConditionStatus, reason string, first bool) {
	t.Helper()
	noticeIs(t, g.a, status, reason, true, first)
	g.agentPass(t)
	noticeIs(t, g.a, status, reason, true, first)
	g.restart(t)
	noticeIs(t, g.a, status, reason, true, first)
}

func verdictFor(d string, v assaydv1alpha1.EvalVerdict) func(*assaydv1alpha1.Agent) bool {
	return func(a *assaydv1alpha1.Agent) bool {
		e := a.Status.Eval
		return e != nil && e.RevisionDigest == d && e.Verdict == v
	}
}

// S1 and S2: both sentences while a first revision runs, the fixed one alone
// once it has passed and serves, and again for a later candidate while an
// earlier revision serves. Then EvalPassed from passed[], after a revert.
func TestTheEvalToolNoticeIsOnAPassAndOnTheRun(t *testing.T) {
	g := firstGatedRig(t, "notice-pass", completeToolBinding, echo("a", "one"))
	g.steady(t, metav1.ConditionFalse, controller.ReasonEvalRunning, true)
	driveUntil(t, g, "the first revision promoted", activeIs(g.dgst))
	g.steady(t, metav1.ConditionTrue, controller.ReasonEvalPassed, false)
	if c := gatesPassed(t, g.a); !strings.Contains(c.Message, "score 1/1") {
		t.Fatalf("setup: this row is not the recorded pair's: %s", c.Message)
	}

	putSuite(t, g.ns, "smoke", evalCase("a", "one", "nope", ""))
	first := liveAgent(t, g.a).Spec.Runtime.Image
	_, dC := toImage(t, g, imageC)
	// The first promotion's route is not accepted yet, so nothing can run. That
	// reason is not one of the four, and it does not carry the notice.
	noticeIs(t, g.a, metav1.ConditionFalse, controller.ReasonEvalWaitingForAuth, false, false)
	acceptRoute(t, g.ns, g.name)
	g.agentPass(t)
	g.agentPass(t)
	g.steady(t, metav1.ConditionFalse, controller.ReasonEvalRunning, false)
	driveUntil(t, g, "C's Failed verdict", verdictFor(dC, assaydv1alpha1.EvalVerdictFailed))
	g.steady(t, metav1.ConditionFalse, controller.ReasonEvalFailed, false)

	toImage(t, g, first)
	g.both(t, 2)
	if got := liveAgent(t, g.a).Status.ActiveRevisionDigest; got != g.dgst {
		t.Fatalf("setup: the first revision is not active after the revert (%s)", got)
	}
	if c := gatesPassed(t, g.a); !strings.Contains(c.Message, "keeps no score") {
		t.Fatalf("setup: this row is not passed[]'s: %s", c.Message)
	}
	g.steady(t, metav1.ConditionTrue, controller.ReasonEvalPassed, false)

	// The failed candidate again: the pair is in failed[], so nothing runs.
	toImage(t, g, imageC)
	g.both(t, 2)
	g.steady(t, metav1.ConditionFalse, controller.ReasonEvalPairAlreadyFailed, false)
}

// S1 and S2 on the reasons a first revision is held under after a failure.
func TestTheEvalToolNoticeTellsAHeldFirstRevisionTheWayOut(t *testing.T) {
	g := firstGatedRig(t, "notice-held", completeToolBinding, evalCase("a", "one", "nope", ""))
	driveUntil(t, g, "the Failed verdict", verdictFor(g.dgst, assaydv1alpha1.EvalVerdictFailed))
	g.steady(t, metav1.ConditionFalse, controller.ReasonEvalFailed, true)

	// Another image and back: the run record is cleared and failed[] stays.
	first := liveAgent(t, g.a).Spec.Runtime.Image
	toImage(t, g, imageC)
	g.both(t, 2)
	toImage(t, g, first)
	g.both(t, 2)
	if got := liveAgent(t, g.a).Status.ActiveRevision; got != "" {
		t.Fatalf("setup: revision %s serves, and none should", got)
	}
	g.steady(t, metav1.ConditionFalse, controller.ReasonEvalPairAlreadyFailed, true)

	// The candidate is not available: the not-ready branch reports the same.
	markAvailable(t, g.ns, controller.WorkloadName(g.name, g.rev), 0)
	g.agentPass(t)
	condIs(t, g.a, assaydv1alpha1.CondReady, metav1.ConditionFalse, "WorkloadNotAvailable")
	noticeIs(t, g.a, metav1.ConditionFalse, controller.ReasonEvalPairAlreadyFailed, true, true)
}

// S6: the way out needs a serving route, and an Agent whose A2A auth does not
// compile gets none, gate or no gate. Following the advice would skip the
// evaluation and publish no tools, so only the first sentence is there.
func TestTheEvalToolNoticeOffersNoWayOutThatCannotWork(t *testing.T) {
	g := firstGatedRig(t, "notice-oauth", func(a *assaydv1alpha1.Agent) {
		completeToolBinding(a)
		a.Spec.Expose = &assaydv1alpha1.ExposeSpec{A2A: &assaydv1alpha1.ExposeProtocol{Auth: "oauth"}}
	}, evalCase("a", "one", "nope", ""))
	condIs(t, g.a, assaydv1alpha1.CondPolicyCompileFailed, metav1.ConditionTrue, controller.ReasonAuthInputAbsent)
	noticeIs(t, g.a, metav1.ConditionFalse, controller.ReasonEvalRunning, true, false)
}

// S5, the route that cannot be read: here the name is taken by another
// Agent's route, which currentServingRoute answers with an error.
func TestTheEvalToolNoticeIsWithheldWhereTheServingRouteCannotBeRead(t *testing.T) {
	g := firstGatedRig(t, "notice-taken", completeToolBinding, echo("a", "one"))
	noticeIs(t, g.a, metav1.ConditionFalse, controller.ReasonEvalRunning, true, true)
	name, err := compiler.ServingRouteName(g.name)
	if err != nil {
		t.Fatal(err)
	}
	if err := k8s.Create(context.Background(), &gatewayv1.HTTPRoute{ObjectMeta: metav1.ObjectMeta{
		Name: name, Namespace: runNS(g.ns), Labels: map[string]string{
			controller.LabelAgent: "other", controller.LabelAgentNamespace: "other-ns",
			controller.LabelAgentUID: "uid-of-another-agent",
		}}}); err != nil {
		t.Fatal(err)
	}
	if _, err := g.r.Reconcile(context.Background(),
		ctrl.Request{NamespacedName: client.ObjectKeyFromObject(g.a)}); err == nil {
		t.Fatal("setup: the colliding route was not refused")
	}
	noticeIs(t, g.a, metav1.ConditionFalse, controller.ReasonEvalRunning, false, false)
}

// S5: status was lost while a revision was published. status.activeRevision is
// empty, and yet that revision's A2A and tool routes are still published, so
// neither sentence is known to hold, and "publish it once without the gate"
// would replace a serving revision with an unevaluated one. Nothing is said.
func TestTheEvalToolNoticeIsWithheldWhereTheServingRecordWasLost(t *testing.T) {
	const name = "notice-lost"
	mustCreateApprovedBackend(t, "notice-backend", "mcp.example.com", 8080)
	a, r, _ := servedNoneAgent(t, name, completeToolBinding)
	for i := 0; i < 2; i++ {
		acceptToolRoute(t, a.Namespace, name)
		acceptToolPolicy(t, a.Namespace, name)
		reconcileOnce(t, r, a)
	}
	putSuite(t, a.Namespace, "smoke", echo("a", "one"))
	stub := newA2AStub()
	r.EvalSuiteInstalled = func() bool { return true }
	r.CardClient = stub
	g := &evalRig{ns: a.Namespace, name: name, a: a, r: r, e: newEvalController(t, stub), stub: stub}
	mustEdit(t, a, func(a *assaydv1alpha1.Agent) {
		a.Spec.Gates = []assaydv1alpha1.GateRef{{EvalSuiteRef: "smoke"}}
	})
	g.agentPass(t)

	writeAgentStatus(t, a, func(st *assaydv1alpha1.AgentStatus) { *st = assaydv1alpha1.AgentStatus{} })
	_, dB := toImage(t, g, imageB)
	if got := liveAgent(t, a).Status; got.ActiveRevision != "" || got.CandidateRevisionDigest != dB {
		t.Fatalf("setup: B is not a candidate beside an empty active revision: %+v", got)
	}
	rt := servingRoute(t, a.Namespace, name)
	if rt == nil || len(rt.Spec.Rules) != 1 || len(rt.Spec.Rules[0].BackendRefs) != 1 {
		t.Fatalf("setup: the earlier revision's route is not published: %+v", rt)
	}
	if tr := toolRouteExists(t, a.Namespace, name); tr == nil || len(tr.Spec.Rules) != 1 ||
		len(tr.Spec.Rules[0].BackendRefs) != 1 {
		t.Fatalf("setup: the earlier revision's tool route is not published: %+v", tr)
	}
	noticeIs(t, a, metav1.ConditionFalse, controller.ReasonEvalRunning, false, false)
	g.agentPass(t)
	noticeIs(t, a, metav1.ConditionFalse, controller.ReasonEvalRunning, false, false)
}

// S3: no notice where no tool policy will be compiled for the revision. Each
// row fails one condition alone.
func TestTheEvalToolNoticeIsAbsentWithNoToolPolicyToSpeakOf(t *testing.T) {
	none := func(*assaydv1alpha1.Agent) {}
	for name, row := range map[string]struct {
		tools   func(*assaydv1alpha1.Agent)
		gateway bool
	}{
		"no-binding": {none, true},
		"no-backend": {func(a *assaydv1alpha1.Agent) {
			completeToolBinding(a)
			a.Spec.Tools[0].BackendRef = nil
		}, true},
		"no-allowlist": {func(a *assaydv1alpha1.Agent) {
			completeToolBinding(a)
			a.Spec.Tools[0].AllowedTools = nil
		}, true},
		"approval": {func(a *assaydv1alpha1.Agent) {
			completeToolBinding(a)
			a.Spec.Tools[0].RequiresApproval = true
		}, true},
		"gateway-off": {completeToolBinding, false},
	} {
		t.Run(name, func(t *testing.T) {
			g := firstGatedRig(t, "notice-"+name, row.tools, echo("a", "one"))
			g.r.Gateway.Enabled = row.gateway
			g.agentPass(t)
			noticeIs(t, g.a, metav1.ConditionFalse, controller.ReasonEvalRunning, false, false)
			driveUntil(t, g, "the revision promoted", activeIs(g.dgst))
			g.agentPass(t)
			noticeIs(t, g.a, metav1.ConditionTrue, controller.ReasonEvalPassed, false, false)
		})
	}
}

// S4 for the reader the notice speaks to: a first revision that failed its
// gate. The gate comes off, the revision serves with its tool route, and the
// gate put back leaves it serving, unevaluated, and holds the next one.
func TestTheWayOutWorksForAFirstRevisionThatFailed(t *testing.T) {
	mustCreateApprovedBackend(t, "notice-backend", "mcp.example.com", 8080)
	g := firstGatedRig(t, "notice-out", completeToolBinding, evalCase("a", "one", "nope", ""))
	driveUntil(t, g, "the Failed verdict", verdictFor(g.dgst, assaydv1alpha1.EvalVerdictFailed))
	g.agentPass(t)
	noticeIs(t, g.a, metav1.ConditionFalse, controller.ReasonEvalFailed, true, true)
	if rt := toolRouteExists(t, g.ns, g.name); rt != nil {
		t.Fatalf("a held first revision has a tool route: %+v", rt.Spec)
	}

	mustEdit(t, g.a, func(a *assaydv1alpha1.Agent) { a.Spec.Gates = nil })
	g.agentPass(t)
	acceptRoute(t, g.ns, g.name)
	g.agentPass(t)
	for i := 0; i < 2; i++ {
		acceptToolRoute(t, g.ns, g.name)
		acceptToolPolicy(t, g.ns, g.name)
		g.agentPass(t)
	}
	if !activeIs(g.dgst)(liveAgent(t, g.a)) {
		t.Fatalf("the revision does not serve without its gate: %+v", liveAgent(t, g.a).Status)
	}
	published := func(when string) {
		t.Helper()
		rt := toolRouteExists(t, g.ns, g.name)
		if rt == nil || len(rt.Spec.Rules) != 1 || len(rt.Spec.Rules[0].BackendRefs) != 1 {
			t.Fatalf("%s: the tool route is not published: %+v", when, rt)
		}
	}
	published("with the gate removed")

	mustEdit(t, g.a, func(a *assaydv1alpha1.Agent) {
		a.Spec.Gates = []assaydv1alpha1.GateRef{{EvalSuiteRef: "smoke"}}
	})
	g.agentPass(t)
	noticeIs(t, g.a, metav1.ConditionFalse, controller.ReasonActiveRevisionNotEvaluated, false, false)
	_, dB := toImage(t, g, imageB)
	if got := liveAgent(t, g.a).Status; got.ActiveRevisionDigest != g.dgst || got.CandidateRevisionDigest != dB {
		t.Fatalf("the next revision is not held for the gate: %+v", got)
	}
	noticeIs(t, g.a, metav1.ConditionFalse, controller.ReasonEvalRunning, true, false)
	published("while the next revision is held")
}

// S4, a control on the way out the notice names: a first revision published
// with no gate gets its tool route, and the gate added afterwards leaves it
// serving and holds the next revision.
func TestTheWayOutTheNoticeNamesPublishesTheToolRoute(t *testing.T) {
	const name = "notice-wayout"
	mustCreateApprovedBackend(t, "notice-backend", "mcp.example.com", 8080)
	a, r, _ := servedNoneAgent(t, name, completeToolBinding)
	for i := 0; i < 2; i++ {
		acceptToolRoute(t, a.Namespace, name)
		acceptToolPolicy(t, a.Namespace, name)
		reconcileOnce(t, r, a)
	}
	published := func(when string) {
		t.Helper()
		rt := toolRouteExists(t, a.Namespace, name)
		if rt == nil || len(rt.Spec.Rules) != 1 || len(rt.Spec.Rules[0].BackendRefs) != 1 ||
			string(rt.Spec.Rules[0].BackendRefs[0].Name) != "notice-backend" {
			t.Fatalf("%s: the tool route does not name the Backend: %+v", when, rt)
		}
	}
	published("with no gate")

	stub := newA2AStub()
	putSuite(t, a.Namespace, "smoke", echo("a", "one"))
	r.EvalSuiteInstalled = func() bool { return true }
	r.CardClient = stub
	g := &evalRig{ns: a.Namespace, name: name, a: a, r: r, e: newEvalController(t, stub), stub: stub,
		active: a.Status.ActiveRevisionDigest}
	mustEdit(t, a, func(a *assaydv1alpha1.Agent) {
		a.Spec.Gates = []assaydv1alpha1.GateRef{{EvalSuiteRef: "smoke"}}
	})
	g.agentPass(t)
	if got := liveAgent(t, a).Status; got.ActiveRevisionDigest != g.active || got.CandidateRevision != "" {
		t.Fatalf("adding the gate moved the serving revision: %+v", got)
	}
	noticeIs(t, a, metav1.ConditionFalse, controller.ReasonActiveRevisionNotEvaluated, false, false)
	published("with the gate added")

	_, dB := toImage(t, g, imageB)
	if got := liveAgent(t, a).Status; got.ActiveRevisionDigest != g.active || got.CandidateRevisionDigest != dB {
		t.Fatalf("the next revision is not held for the gate: %+v", got)
	}
	noticeIs(t, a, metav1.ConditionFalse, controller.ReasonEvalRunning, true, false)
	published("while the next revision is held")
}
