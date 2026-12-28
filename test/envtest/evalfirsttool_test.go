// SPDX-FileCopyrightText: 2026 Quinyte
// SPDX-License-Identifier: Apache-2.0

package envtest

import (
	"context"
	"testing"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"

	assaydv1alpha1 "github.com/Quinyte/assayd/api/v1alpha1"
	"github.com/Quinyte/assayd/internal/controller"
	"github.com/Quinyte/assayd/internal/revision"
)

// Design 39 A1, decision 1: a revision whose spec lists no tools is recorded as
// having none, so the first tool of an Agent that already serves is evaluated
// under its own policy. E12 to E17 are the amendment's rows. E12 and E13 need a
// real gateway and are in test/e2e and hack/upgrade-test.sh; E16 is in
// evalowntools_test.go and the rest of E17 in evaltoolnotice_test.go.

func noToolsAtAll(*assaydv1alpha1.Agent) {}

// recordedTools is what status holds for one revision's tools.
func recordedTools(t *testing.T, a *assaydv1alpha1.Agent, digest string) string {
	t.Helper()
	return liveAgent(t, a).Status.ToolIntentChecksums[digest]
}

// forget removes the record of one revision's tools, as if no operator had ever
// written it.
func forget(t *testing.T, a *assaydv1alpha1.Agent, digest string) {
	t.Helper()
	writeAgentStatus(t, a, func(st *assaydv1alpha1.AgentStatus) { delete(st.ToolIntentChecksums, digest) })
}

// E12, without a gateway. The first tool, with a hostPrefix and without, waits
// for its host, is evaluated behind its own list, and keeps its route through
// the promotion. One status word says that the serving revision had none, and
// no ConfigMap goes with it.
func TestTheFirstToolOfAServingAgentIsEvaluatedUnderItsOwnPolicy(t *testing.T) {
	for hostPrefix, row := range map[string]struct {
		add  func(*assaydv1alpha1.Agent)
		name string
		want string
	}{
		"":   {completeToolBinding, "mcp", readOnly},
		"v2": {addOwnBinding, "v2", openOnly},
	} {
		t.Run("prefix-"+hostPrefix, func(t *testing.T) {
			g := servedThenGated(t, "first-tool"+hostPrefix, noToolsAtAll, echo("a", "one"))
			if got := recordedTools(t, g.a, g.active); got != "none" {
				t.Fatalf("the serving revision without tools is recorded as %q, want none", got)
			}
			var cm corev1.ConfigMap
			key := types.NamespacedName{Namespace: runNS(g.ns),
				Name: controller.ToolMaterialName(g.name, g.ns, g.active[:revision.HashLength])}
			if err := k8s.Get(context.Background(), key, &cm); !apierrors.IsNotFound(err) {
				t.Errorf("a revision without tools has a tool intent ConfigMap: %v", err)
			}

			rev, digest := g.edit(t, row.add)
			g.evalPass(t)
			g.waitsForTools(t, 0, row.name, "its route does not forward")
			g.up(t, 3)
			wantServes(t, "before the evals", g.a, hostPrefix, row.want)
			before := generationOf(t, g.a, hostPrefix)
			driveUntil(t, g, "the promotion of the first tool", activeIs(digest))
			if g.stub.sent(g.name, rev, "one") != 1 {
				t.Error("the case was not sent once")
			}
			g.up(t, 4)
			wantServes(t, "after the promotion", g.a, hostPrefix, row.want)
			if got := generationOf(t, g.a, hostPrefix); got != before {
				t.Errorf("the promotion changed the tool's route, from generation %d to %d", before, got)
			}
		})
	}
}

// E14, and E17 where no record was found. A serving revision whose tools are not
// known gives the candidate no host, for each case that the amendment lists, and
// the evals run as they did before: nothing is held.
func TestAFirstToolGetsNoHostWhereTheServingToolsAreNotRecorded(t *testing.T) {
	fails := evalCase("a", "one", "nope", "")
	for name, row := range map[string]struct {
		// serving returns an Agent whose serving revision has no record, its
		// next edit about to add the first tool.
		serving func(t *testing.T, name string) *evalRig
		notice  string
	}{
		// Made by the release before, and the spec has moved on: the operator
		// records what the spec describes, and that is another revision.
		"the-spec-has-moved-on": {func(t *testing.T, name string) *evalRig {
			g := servedThenGated(t, name, noToolsAtAll, fails)
			toImage(t, g, imageB)
			forget(t, g.a, g.active)
			g.agentPass(t)
			return g
		}, evalToolNotice},
		"a-pin-brought-it-back": {func(t *testing.T, name string) *evalRig {
			g := firstGatedRig(t, name, noToolsAtAll, echo("a", "one"))
			g.pass(t, g.dgst)
			_, second := toImage(t, g, imageB)
			g.pass(t, second)
			mustEdit(t, g.a, func(a *assaydv1alpha1.Agent) {
				a.Spec.Release = &assaydv1alpha1.ReleaseSpec{TargetRevisionDigest: g.dgst}
			})
			g.up(t, 6)
			if got := liveAgent(t, g.a).Status.ActiveRevisionDigest; got != g.dgst {
				t.Fatalf("setup: the pin did not take: %s serves", got)
			}
			forget(t, g.a, g.dgst)
			g.agentPass(t)
			g.active = g.dgst
			putSuite(t, g.ns, "smoke", fails)
			mustEdit(t, g.a, func(a *assaydv1alpha1.Agent) { a.Spec.Release = nil })
			return g
		}, evalToolNotice},
		"something-it-reads-is-missing": {func(t *testing.T, name string) *evalRig {
			g := servedThenGated(t, name, noToolsAtAll, echo("a", "one"))
			mustCreateSource(t, g.ns, "ConfigMap", "prompt", map[string]string{"P": "one"})
			mustEdit(t, g.a, func(a *assaydv1alpha1.Agent) {
				a.Spec.Runtime.EnvFrom = []corev1.EnvFromSource{{ConfigMapRef: &corev1.ConfigMapEnvSource{
					LocalObjectReference: corev1.LocalObjectReference{Name: "prompt"}}}}
			})
			rev := revisionOf(t, g.ns, liveAgent(t, g.a).Spec)
			g.agentPass(t)
			g.agentPass(t)
			markAvailable(t, g.ns, controller.WorkloadName(g.name, rev), 1)
			g.up(t, 2)
			driveUntil(t, g, "the promotion of the revision that reads a source", func(a *assaydv1alpha1.Agent) bool {
				return a.Status.ActiveRevision == rev
			})
			g.up(t, 4)
			g.active = liveAgent(t, g.a).Status.ActiveRevisionDigest
			putSuite(t, g.ns, "smoke", fails)
			if err := k8s.Delete(context.Background(), &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{
				Namespace: g.ns, Name: "prompt"}}); err != nil {
				t.Fatal(err)
			}
			forget(t, g.a, g.active)
			settle(t, g.r, g.a)
			mustEdit(t, g.a, func(a *assaydv1alpha1.Agent) { a.Spec.Runtime.EnvFrom = nil })
			return g
		}, evalToolNotice},
		"the-status-was-lost": {func(t *testing.T, name string) *evalRig {
			g := servedThenGated(t, name, noToolsAtAll, fails)
			writeAgentStatus(t, g.a, func(st *assaydv1alpha1.AgentStatus) { *st = assaydv1alpha1.AgentStatus{} })
			return g
		}, noToolNotice},
		"a-binding-that-does-not-compile": {func(t *testing.T, name string) *evalRig {
			return servedThenGated(t, name, func(a *assaydv1alpha1.Agent) {
				completeToolBinding(a)
				a.Spec.Tools[0].BackendRef = nil
			}, fails)
		}, evalToolNotice},
		// Not a first tool: the revision has one, and its record is gone.
		"a-revision-with-tools-lost-its-record": {func(t *testing.T, name string) *evalRig {
			g := servedThenGated(t, name, completeToolBinding, fails)
			forget(t, g.a, g.active)
			return g
		}, evalToolNotice},
	} {
		t.Run(name, func(t *testing.T) {
			g := row.serving(t, "unrecorded")
			if got := recordedTools(t, g.a, g.active); got != "" {
				t.Fatalf("setup: the serving revision's tools are recorded as %q", got)
			}
			rev, digest := g.edit(t, func(a *assaydv1alpha1.Agent) {
				completeToolBinding(a)
				a.Spec.Tools[0].AllowedTools = []string{"refund"}
				addOwnBinding(a)
			})
			check := func(when string) {
				t.Helper()
				for _, hostPrefix := range []string{"", "v2"} {
					if got := serves(t, g.a, hostPrefix); got == "notice-backend: refund" || got == openOnly {
						t.Errorf("%s, the candidate's list is on host %q, and the serving revision's tools are not known: %s",
							when, hostPrefix, got)
					}
				}
			}
			check("after the edit")
			for range 5 {
				g.up(t, 1)
				g.evalPass(t)
				check("during the evals")
			}
			if !verdictFor(digest, assaydv1alpha1.EvalVerdictFailed)(liveAgent(t, g.a)) || g.stub.sent(g.name, rev, "one") != 1 {
				t.Errorf("the evals did not run as they did before: %+v", g.eval(t))
			}
			g.agentPass(t)
			noticeIs(t, g.a, metav1.ConditionFalse, controller.ReasonEvalFailed, row.notice)
		})
	}
}

// E15. The word stays for as long as its revision can be rolled back to, past
// the promotion of the revision that added the tool, and goes with it. A
// rollback to that revision takes the tool down and says why.
func TestARevisionWithoutToolsIsRememberedWhileItCanBeRolledBackTo(t *testing.T) {
	g := firstGatedRig(t, "first-rollback", noToolsAtAll, echo("a", "one"))
	g.pass(t, g.dgst)
	_, second := g.edit(t, completeToolBinding)
	g.pass(t, second)
	wantServes(t, "after the first tool's promotion", g.a, "", readOnly)
	if got := recordedTools(t, g.a, g.dgst); got != "none" {
		t.Fatalf("after the promotion of the next revision, the first is recorded as %q, want none", got)
	}

	pin := func(digest string) {
		t.Helper()
		mustEdit(t, g.a, func(a *assaydv1alpha1.Agent) {
			a.Spec.Release = nil
			if digest != "" {
				a.Spec.Release = &assaydv1alpha1.ReleaseSpec{TargetRevisionDigest: digest}
			}
		})
		g.up(t, 6)
	}
	pin(g.dgst)
	if got := liveAgent(t, g.a).Status.ActiveRevisionDigest; got != g.dgst {
		t.Fatalf("setup: the pin did not take: %s serves", got)
	}
	if got := serves(t, g.a, ""); got == readOnly {
		t.Error("the revision rolled back to has a tool that it never had")
	}
	c := condIs(t, g.a, assaydv1alpha1.CondToolPolicyApplied, metav1.ConditionFalse, controller.ReasonToolPolicyPending)
	if want := "the serving revision does not have this binding, so its host serves nothing until one that has it serves"; c.Message != want {
		t.Errorf("ToolPolicyApplied says %q, want %q", c.Message, want)
	}
	if got := recordedTools(t, g.a, g.dgst); got != "none" {
		t.Errorf("while its revision serves by a pin, it is recorded as %q, want none", got)
	}
	pin("")

	// Further revisions push it out of the retained ones.
	name := types.NamespacedName{Namespace: runNS(g.ns), Name: controller.WorkloadName(g.name, g.rev)}
	kept := func() bool {
		t.Helper()
		err := k8s.Get(context.Background(), name, &appsv1.Deployment{})
		if err != nil && !apierrors.IsNotFound(err) {
			t.Fatal(err)
		}
		return err == nil
	}
	if !kept() {
		t.Fatal("setup: the first revision's workload is gone before the others came")
	}
	for i := 0; kept(); i++ {
		if i == controller.DefaultRevisionHistoryLimit+3 {
			t.Fatalf("setup: the first revision is still kept after %d more", i)
		}
		_, digest := g.edit(t, func(a *assaydv1alpha1.Agent) {
			a.Spec.Runtime.Env = []corev1.EnvVar{{Name: "N", Value: string(rune('a' + i))}}
		})
		g.pass(t, digest)
		if got, there := recordedTools(t, g.a, g.dgst), kept(); (got == "none") != there {
			t.Errorf("after %d more revisions the first is recorded as %q, and it is kept: %t", i+1, got, there)
		}
	}
}
