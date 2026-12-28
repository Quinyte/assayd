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

// What GatesPassed says about tools (design 36 §3, design 39 §2). The sentences
// are written out here, not read from the controller, so that a change to
// either is a change to a test.
const (
	// evalToolNotice is for a candidate whose evals reach at most the serving
	// revision's tools.
	evalToolNotice = "Evals do not use a revision's own tool policy; through the tool route they reach at " +
		"most the tools of the revision serving at the time, and none if none was"
	// ownToolNotice is for a candidate with a host of its own, and for a pass.
	ownToolNotice = "A pass covers a revision's own tool policy only on the tool hosts that no serving " +
		"revision used during its evals, and only if they started under a release that gives a candidate those " +
		"hosts; it covers the first tool of an Agent that had served without any only if the operator had " +
		"recorded that it had none before those evals started"
	noToolNotice = ""
)

// noticeIs fails unless GatesPassed has the status and reason and ends with
// want, which is one of the sentences above or noToolNotice, and says neither
// sentence otherwise, there or on Ready.
func noticeIs(t *testing.T, a *assaydv1alpha1.Agent, status metav1.ConditionStatus, reason, want string) {
	t.Helper()
	c := condIs(t, a, assaydv1alpha1.CondGatesPassed, status, reason)
	if want != noToolNotice && !strings.HasSuffix(c.Message, ". "+want) {
		t.Errorf("GatesPassed=%s/%s does not end %q: %s", c.Status, c.Reason, want, c.Message)
	}
	for _, s := range []string{evalToolNotice, ownToolNotice} {
		n := 0
		if s == want {
			n = 1
		}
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
	mustCreateApprovedBackend(t, "notice-backend", "mcp.example.com", 8080)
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
	g.e.Gateway = g.r.Gateway
	g.agentPass(t)
	g.agentPass(t)
	markAvailable(t, ns, controller.WorkloadName(name, g.rev), 1)
	g.agentPass(t)
	if !cardRecorded(&liveAgent(t, a).Status, g.dgst) {
		t.Fatal("setup: the first revision's card was not recorded")
	}
	return g
}

// up runs n Agent reconciler passes, before each of which the Gateway reports
// on every route and policy that is there.
func (g *evalRig) up(t *testing.T, n int) {
	t.Helper()
	for range n {
		gatewayReports(t, g.a, "", "v2")
		if servingRoute(t, g.ns, g.name) != nil {
			acceptRoute(t, g.ns, g.name)
		}
		g.agentPass(t)
	}
}

// restart replaces the Agent reconciler, as an operator restart does.
func (g *evalRig) restart(t *testing.T) {
	t.Helper()
	g.r = gatewayReconcilerWithSuites(g.stub)
	g.agentPass(t)
}

// steady checks the notice now, after a further pass and after a restart.
func (g *evalRig) steady(t *testing.T, status metav1.ConditionStatus, reason, want string) {
	t.Helper()
	noticeIs(t, g.a, status, reason, want)
	g.agentPass(t)
	noticeIs(t, g.a, status, reason, want)
	g.restart(t)
	noticeIs(t, g.a, status, reason, want)
}

func verdictFor(d string, v assaydv1alpha1.EvalVerdict) func(*assaydv1alpha1.Agent) bool {
	return func(a *assaydv1alpha1.Agent) bool {
		e := a.Status.Eval
		return e != nil && e.RevisionDigest == d && e.Verdict == v
	}
}

// Design 39 E10. A first revision has its hosts to itself, so what its pass
// covers is said from its run on. A later revision that uses only hosts that
// the serving one uses keeps design 36's sentence until it serves, and one that
// adds a host has the new one. EvalPassed is checked from the recorded pair and,
// after a revert, from passed[].
func TestTheEvalToolNoticeSaysWhichToolsAPassCovers(t *testing.T) {
	g := firstGatedRig(t, "notice-pass", completeToolBinding, echo("a", "one"))
	g.evalPass(t)
	g.agentPass(t)
	noticeIs(t, g.a, metav1.ConditionFalse, controller.ReasonEvalWaitingForTools, noToolNotice)
	g.up(t, 3)
	g.evalPass(t)
	g.agentPass(t)
	driveUntil(t, g, "the first revision promoted", activeIs(g.dgst))
	g.steady(t, metav1.ConditionTrue, controller.ReasonEvalPassed, ownToolNotice)
	if c := gatesPassed(t, g.a); !strings.Contains(c.Message, "score 1/1") {
		t.Fatalf("setup: this row is not the recorded pair's: %s", c.Message)
	}

	putSuite(t, g.ns, "smoke", evalCase("a", "one", "nope", ""))
	first := liveAgent(t, g.a).Spec.Runtime.Image
	_, dC := toImage(t, g, imageC)
	// The first promotion's route is not accepted yet, so nothing can run. That
	// reason is not one of the four, and it does not carry the notice.
	noticeIs(t, g.a, metav1.ConditionFalse, controller.ReasonEvalWaitingForAuth, noToolNotice)
	g.up(t, 3)
	g.steady(t, metav1.ConditionFalse, controller.ReasonEvalRunning, evalToolNotice)
	driveUntil(t, g, "C's Failed verdict", verdictFor(dC, assaydv1alpha1.EvalVerdictFailed))
	g.steady(t, metav1.ConditionFalse, controller.ReasonEvalFailed, evalToolNotice)

	toImage(t, g, first)
	g.both(t, 2)
	if got := liveAgent(t, g.a).Status.ActiveRevisionDigest; got != g.dgst {
		t.Fatalf("setup: the first revision is not active after the revert (%s)", got)
	}
	if c := gatesPassed(t, g.a); !strings.Contains(c.Message, "keeps no score") {
		t.Fatalf("setup: this row is not passed[]'s: %s", c.Message)
	}
	g.steady(t, metav1.ConditionTrue, controller.ReasonEvalPassed, ownToolNotice)

	// The failed candidate again: the pair is in failed[], so nothing runs.
	toImage(t, g, imageC)
	g.both(t, 2)
	g.steady(t, metav1.ConditionFalse, controller.ReasonEvalPairAlreadyFailed, evalToolNotice)

	// A later revision that adds a host of its own.
	mustEdit(t, g.a, func(a *assaydv1alpha1.Agent) { a.Spec.Tools = append(a.Spec.Tools, ownBinding("open")) })
	dD := revision.MustDigest(liveAgent(t, g.a).Spec)
	g.bringUp(t)
	g.up(t, 3)
	driveUntil(t, g, "D's Failed verdict", verdictFor(dD, assaydv1alpha1.EvalVerdictFailed))
	g.steady(t, metav1.ConditionFalse, controller.ReasonEvalFailed, ownToolNotice)
}

// The reasons a first revision is held under after a failure, and one that gets
// no A2A route: an auth mode that does not compile leaves its tools as they are.
func TestTheEvalToolNoticeOfAHeldFirstRevision(t *testing.T) {
	g := firstGatedRig(t, "notice-held", completeToolBinding, evalCase("a", "one", "nope", ""))
	g.up(t, 3)
	driveUntil(t, g, "the Failed verdict", verdictFor(g.dgst, assaydv1alpha1.EvalVerdictFailed))
	g.steady(t, metav1.ConditionFalse, controller.ReasonEvalFailed, ownToolNotice)

	// Another image and back: the run record is cleared and failed[] stays.
	first := liveAgent(t, g.a).Spec.Runtime.Image
	toImage(t, g, imageC)
	g.up(t, 3)
	g.both(t, 2)
	toImage(t, g, first)
	g.up(t, 3)
	g.both(t, 2)
	if got := liveAgent(t, g.a).Status.ActiveRevision; got != "" {
		t.Fatalf("setup: revision %s serves, and none should", got)
	}
	g.steady(t, metav1.ConditionFalse, controller.ReasonEvalPairAlreadyFailed, ownToolNotice)

	// The candidate is not available: the not-ready branch reports the same.
	markAvailable(t, g.ns, controller.WorkloadName(g.name, g.rev), 0)
	g.agentPass(t)
	condIs(t, g.a, assaydv1alpha1.CondReady, metav1.ConditionFalse, "WorkloadNotAvailable")
	noticeIs(t, g.a, metav1.ConditionFalse, controller.ReasonEvalPairAlreadyFailed, ownToolNotice)

	o := firstGatedRig(t, "notice-oauth", func(a *assaydv1alpha1.Agent) {
		completeToolBinding(a)
		a.Spec.Expose = &assaydv1alpha1.ExposeSpec{A2A: &assaydv1alpha1.ExposeProtocol{Auth: "oauth"}}
	}, evalCase("a", "one", "nope", ""))
	condIs(t, o.a, assaydv1alpha1.CondPolicyCompileFailed, metav1.ConditionTrue, controller.ReasonAuthInputAbsent)
	o.up(t, 3)
	driveUntil(t, o, "the Failed verdict", verdictFor(o.dgst, assaydv1alpha1.EvalVerdictFailed))
	noticeIs(t, o.a, metav1.ConditionFalse, controller.ReasonEvalFailed, ownToolNotice)
}

// The A2A route's name is taken by another Agent's object, and none of this
// Agent's revisions has served: whether one uses the host is not known, so
// neither sentence is.
func TestTheEvalToolNoticeIsWithheldWhereTheServingRouteCannotBeRead(t *testing.T) {
	g := firstGatedRig(t, "notice-taken", completeToolBinding, evalCase("a", "one", "nope", ""))
	g.up(t, 3)
	driveUntil(t, g, "the Failed verdict", verdictFor(g.dgst, assaydv1alpha1.EvalVerdictFailed))
	noticeIs(t, g.a, metav1.ConditionFalse, controller.ReasonEvalFailed, ownToolNotice)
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
	noticeIs(t, g.a, metav1.ConditionFalse, controller.ReasonEvalFailed, noToolNotice)
}

// S5: status was lost while a revision was published. status.activeRevision is
// empty, and yet that revision's A2A and tool routes are still published, so
// neither sentence is known to hold. Nothing is said.
func TestTheEvalToolNoticeIsWithheldWhereTheServingRecordWasLost(t *testing.T) {
	g := servedThenGated(t, "notice-lost", completeToolBinding, echo("a", "one"))
	a := g.a

	writeAgentStatus(t, a, func(st *assaydv1alpha1.AgentStatus) { *st = assaydv1alpha1.AgentStatus{} })
	_, dB := toImage(t, g, imageB)
	if got := liveAgent(t, a).Status; got.ActiveRevision != "" || got.CandidateRevisionDigest != dB {
		t.Fatalf("setup: B is not a candidate beside an empty active revision: %+v", got)
	}
	rt := servingRoute(t, a.Namespace, a.Name)
	if rt == nil || len(rt.Spec.Rules) != 1 || len(rt.Spec.Rules[0].BackendRefs) != 1 {
		t.Fatalf("setup: the earlier revision's route is not published: %+v", rt)
	}
	wantServes(t, "after the status was lost", a, "", "notice-backend: read")
	noticeIs(t, a, metav1.ConditionFalse, controller.ReasonEvalRunning, noToolNotice)
	g.agentPass(t)
	noticeIs(t, a, metav1.ConditionFalse, controller.ReasonEvalRunning, noToolNotice)
}

// Design 39 E17. An Agent that served without tools is recorded as having none,
// so its first tool has a host of its own, and the new sentence from its run on.
func TestTheEvalToolNoticeOfAFirstTool(t *testing.T) {
	g := servedThenGated(t, "notice-first-tool", noToolsAtAll, evalCase("a", "one", "nope", ""))
	mustEdit(t, g.a, completeToolBinding)
	dB := revision.MustDigest(liveAgent(t, g.a).Spec)
	g.bringUp(t)
	g.up(t, 3)
	g.steady(t, metav1.ConditionFalse, controller.ReasonEvalRunning, ownToolNotice)
	driveUntil(t, g, "the Failed verdict", verdictFor(dB, assaydv1alpha1.EvalVerdictFailed))
	g.steady(t, metav1.ConditionFalse, controller.ReasonEvalFailed, ownToolNotice)
}

// Design 39 E10, a serving revision whose tools are not known: its record is
// gone. It counts as using every host, so design 36's sentence stays, also on a
// candidate that adds a host. A first tool in that place is in
// evalfirsttool_test.go.
func TestTheEvalToolNoticeKeepsItsFirstFormWhereTheServingToolsAreNotKnown(t *testing.T) {
	u := servedThenGated(t, "notice-unread", completeToolBinding, evalCase("a", "one", "nope", ""))
	loseIntent(t, u.a, u.active)
	mustEdit(t, u.a, func(a *assaydv1alpha1.Agent) { a.Spec.Tools = append(a.Spec.Tools, ownBinding("open")) })
	dU := revision.MustDigest(liveAgent(t, u.a).Spec)
	u.bringUp(t)
	driveUntil(t, u, "the Failed verdict", verdictFor(dU, assaydv1alpha1.EvalVerdictFailed))
	u.steady(t, metav1.ConditionFalse, controller.ReasonEvalFailed, evalToolNotice)

	// A read that fails is not an answer.
	f := servedThenGated(t, "notice-read-fails", completeToolBinding, evalCase("a", "one", "nope", ""))
	_, dF := toImage(t, f, imageB)
	driveUntil(t, f, "the Failed verdict", verdictFor(dF, assaydv1alpha1.EvalVerdictFailed))
	noticeIs(t, f.a, metav1.ConditionFalse, controller.ReasonEvalFailed, evalToolNotice)
	f.r.Reader = failingGet{k8s, intentRecord(f.a, f.active)}
	f.agentPass(t)
	noticeIs(t, f.a, metav1.ConditionFalse, controller.ReasonEvalFailed, noToolNotice)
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
			g.e.Gateway.Enabled = row.gateway
			g.agentPass(t)
			noticeIs(t, g.a, metav1.ConditionFalse, controller.ReasonEvalRunning, noToolNotice)
			driveUntil(t, g, "the revision promoted", activeIs(g.dgst))
			g.agentPass(t)
			noticeIs(t, g.a, metav1.ConditionTrue, controller.ReasonEvalPassed, noToolNotice)
		})
	}
}

// The way out for an Agent whose candidate's tools the evals cannot reach: a
// revision published with no gate gets its tool route, and the gate added
// afterwards leaves it serving with its tools and holds the next revision.
func TestAGateAddedLaterLeavesTheServingToolsUp(t *testing.T) {
	g := servedThenGated(t, "notice-wayout", completeToolBinding, echo("a", "one"))
	if got := liveAgent(t, g.a).Status; got.ActiveRevisionDigest != g.active || got.CandidateRevision != "" {
		t.Fatalf("adding the gate moved the serving revision: %+v", got)
	}
	noticeIs(t, g.a, metav1.ConditionFalse, controller.ReasonActiveRevisionNotEvaluated, noToolNotice)
	wantServes(t, "with the gate added", g.a, "", "notice-backend: read")

	_, dB := toImage(t, g, imageB)
	if got := liveAgent(t, g.a).Status; got.ActiveRevisionDigest != g.active || got.CandidateRevisionDigest != dB {
		t.Fatalf("the next revision is not held for the gate: %+v", got)
	}
	noticeIs(t, g.a, metav1.ConditionFalse, controller.ReasonEvalRunning, evalToolNotice)
	wantServes(t, "while the next revision is held", g.a, "", "notice-backend: read")
}
