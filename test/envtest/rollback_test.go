// SPDX-FileCopyrightText: 2026 Quinyte
// SPDX-License-Identifier: Apache-2.0

package envtest

import (
	"context"
	"encoding/base64"
	"reflect"
	"slices"
	"strings"
	"testing"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/events"
	"sigs.k8s.io/controller-runtime/pkg/client"

	assaydv1alpha1 "github.com/Quinyte/assayd/api/v1alpha1"
	"github.com/Quinyte/assayd/internal/controller"
)

// Design 38: what a rollback is checked for before it is served, and what a
// refused one leaves working. The rows are the design's R1 to R7. pin_test.go
// holds the rest of the pin rule.

const (
	reasonPinUnresolvable = controller.ReasonReleasePinUnresolvable
	reasonSecretChanged   = controller.ReasonPinnedSecretChanged

	oldToken = "token-of-the-day-A-was-made"
	newToken = "token-after-the-rotation"
)

// readsBoth is an env that reads creds/token and cfg/MODE.
func readsBoth() []corev1.EnvVar {
	return append(modeFrom("cfg"), corev1.EnvVar{Name: "TOKEN", ValueFrom: &corev1.EnvVarSource{
		SecretKeyRef: &corev1.SecretKeySelector{
			LocalObjectReference: corev1.LocalObjectReference{Name: "creds"}, Key: "token"}}})
}

// rollbackTarget is an Agent with a revision to roll back to. A reads one key
// of Secret creds and one of ConfigMap cfg, and served first. B served after
// it and still does. C is the recorded candidate, which never becomes
// available. The spec, C's, reads neither object unless keepEnv is set. When
// gated, the gate arrives with C, so A and B served before it.
type rollbackTarget struct {
	ns   string
	a    *assaydv1alpha1.Agent
	r    *controller.AgentReconciler
	a1   assaydv1alpha1.AgentStatus // status while A served
	revB string
	dB   string
	sd   string
}

type targetOpts struct {
	gated, keepEnv, whole bool
}

func newRollbackTarget(t *testing.T, name string, o targetOpts) *rollbackTarget {
	t.Helper()
	g := &rollbackTarget{ns: newNamespace(t), r: newReconciler(true)}
	if o.gated {
		g.sd = mustCreateSuite(t, g.ns, "smoke")
	}
	putConfigMap(t, g.ns, "safe")
	if err := k8s.Create(context.Background(), &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Namespace: g.ns, Name: "creds"},
		Data:       map[string][]byte{"token": []byte(oldToken), "unread": []byte("x")}}); err != nil {
		t.Fatal(err)
	}
	env := func(rt *assaydv1alpha1.AgentRuntime) {
		rt.Env, rt.EnvFrom = readsBoth(), nil
		if o.whole {
			rt.Env, rt.EnvFrom = nil, []corev1.EnvFromSource{
				{SecretRef: &corev1.SecretEnvSource{LocalObjectReference: corev1.LocalObjectReference{Name: "creds"}}},
				{ConfigMapRef: &corev1.ConfigMapEnvSource{LocalObjectReference: corev1.LocalObjectReference{Name: "cfg"}}}}
		}
	}
	g.a = mustCreateAgent(t, g.ns, name, func(a *assaydv1alpha1.Agent) { env(a.Spec.Runtime) })
	bringUp := func(serve bool) assaydv1alpha1.AgentStatus {
		t.Helper()
		reconcileOnce(t, g.r, g.a)
		reconcileOnce(t, g.r, g.a)
		rev := liveAgent(t, g.a).Status.CandidateRevision
		if rev == "" {
			t.Fatalf("setup: no candidate recorded: %+v", liveAgent(t, g.a).Status)
		}
		if serve {
			markAvailable(t, g.ns, controller.WorkloadName(name, rev), 1)
			reconcileOnce(t, g.r, g.a)
			if got := liveAgent(t, g.a).Status.ActiveRevision; got != rev {
				t.Fatalf("setup: revision %s did not promote (active %s)", rev, got)
			}
		}
		return liveAgent(t, g.a).Status
	}
	g.a1 = bringUp(true)
	mustEdit(t, g.a, func(a *assaydv1alpha1.Agent) { a.Spec.Runtime.Image = imageB })
	b := bringUp(true)
	g.revB, g.dB = b.ActiveRevision, b.ActiveRevisionDigest
	mustEdit(t, g.a, func(a *assaydv1alpha1.Agent) {
		a.Spec.Runtime.Image = imageC
		if !o.keepEnv {
			a.Spec.Runtime.Env, a.Spec.Runtime.EnvFrom = nil, nil
		}
		if o.gated {
			a.Spec.Gates = []assaydv1alpha1.GateRef{{EvalSuiteRef: "smoke"}}
		}
	})
	if c := bringUp(false); c.CandidateRevisionDigest == g.dB || c.CandidateRevisionDigest == g.dA() {
		t.Fatalf("setup: C is not the candidate: %+v", c)
	}
	return g
}

func (g *rollbackTarget) revA() string { return g.a1.ActiveRevision }
func (g *rollbackTarget) dA() string   { return g.a1.ActiveRevisionDigest }

// pass runs one Agent pass with no write to the Agent before it.
func (g *rollbackTarget) pass(t *testing.T) { t.Helper(); reconcileOnce(t, g.r, g.a) }

func (g *rollbackTarget) secret(t *testing.T, edit func(map[string][]byte)) {
	t.Helper()
	var s corev1.Secret
	if err := k8s.Get(context.Background(), types.NamespacedName{Namespace: g.ns, Name: "creds"}, &s); err != nil {
		t.Fatal(err)
	}
	edit(s.Data)
	if err := k8s.Update(context.Background(), &s); err != nil {
		t.Fatal(err)
	}
}

func (g *rollbackTarget) rotate(t *testing.T, to string) {
	t.Helper()
	g.secret(t, func(d map[string][]byte) { d["token"] = []byte(to) })
}

// serving asserts the revision that serves, and that nothing refuses a pin.
func (g *rollbackTarget) serving(t *testing.T, digest string) {
	t.Helper()
	got := liveAgent(t, g.a)
	if got.Status.ActiveRevisionDigest != digest {
		t.Fatalf("revision %s serves, want %s; Degraded is %+v", got.Status.ActiveRevisionDigest, digest,
			condition(got, assaydv1alpha1.CondDegraded))
	}
	if c := condition(got, assaydv1alpha1.CondDegraded); c != nil && c.Status == metav1.ConditionTrue {
		t.Fatalf("Degraded is %s: %s", c.Reason, c.Message)
	}
}

// refused asserts that the pin to A is refused for reason and that B still
// serves, and returns Degraded.
func (g *rollbackTarget) refused(t *testing.T, reason string, want ...string) *metav1.Condition {
	t.Helper()
	c := condIs(t, g.a, assaydv1alpha1.CondDegraded, metav1.ConditionTrue, reason)
	mustContain(t, c, "Degraded", append(want, "the current release is untouched")...)
	condIs(t, g.a, assaydv1alpha1.CondProgressing, metav1.ConditionFalse, reason)
	if got := liveAgent(t, g.a).Status.ActiveRevisionDigest; got != g.dB {
		t.Errorf("the refused pin moved the active revision to %s", got)
	}
	return c
}

// copiesOf is every copy that a revision's Pods read.
func (g *rollbackTarget) copiesOf(t *testing.T, rev string) (secrets []corev1.Secret, maps []corev1.ConfigMap) {
	t.Helper()
	in := []client.ListOption{client.InNamespace(runNS(g.ns)), client.MatchingLabels{
		controller.MaterialRevisionLabel: rev}}
	var sl corev1.SecretList
	var ml corev1.ConfigMapList
	if err := k8s.List(context.Background(), &sl, in...); err != nil {
		t.Fatal(err)
	}
	if err := k8s.List(context.Background(), &ml, in...); err != nil {
		t.Fatal(err)
	}
	if len(sl.Items) != 1 || len(ml.Items) != 1 {
		t.Fatalf("setup: revision %s has %d Secret copies and %d ConfigMap copies, want one of each",
			rev, len(sl.Items), len(ml.Items))
	}
	return sl.Items, ml.Items
}

func mustDelete(t *testing.T, o client.Object) {
	t.Helper()
	if err := k8s.Delete(context.Background(), o); err != nil {
		t.Fatal(err)
	}
}

// R1. A pass on record is what admits a pin on a gated Agent, wherever the
// record keeps it.
//
// Mutations: drop the rule; read only status.eval's pair, or only passed[];
// ignore the pin once the Agent is ungated.
func TestAGatedRollbackNeedsARecordedPass(t *testing.T) {
	t.Run("in status.eval's pair", func(t *testing.T) {
		g := newRollbackTarget(t, "rbpair", targetOpts{gated: true})
		writeAgentStatus(t, g.a, func(st *assaydv1alpha1.AgentStatus) {
			st.Eval = &assaydv1alpha1.EvalStatus{Suite: "smoke", Revision: g.revA(), RevisionDigest: g.dA(),
				SuiteDigest: g.sd, Verdict: assaydv1alpha1.EvalVerdictPassed, Score: "1/1"}
		})
		pinTo(t, g.a, g.dA())
		g.pass(t)
		g.serving(t, g.dA())
		if e := liveAgent(t, g.a).Status.Eval; len(e.Passed) != 0 {
			t.Fatalf("setup: passed[] holds %+v, so the pair was not what admitted it", e.Passed)
		}
	})
	t.Run("only in passed[]", func(t *testing.T) {
		g := newRollbackTarget(t, "rblist", targetOpts{gated: true})
		passOnRecord(t, g.a, g.dA())
		pinTo(t, g.a, g.dA())
		g.pass(t)
		g.serving(t, g.dA())
	})
	t.Run("a run that never finished is none", func(t *testing.T) {
		g := newRollbackTarget(t, "rbunfinished", targetOpts{gated: true})
		writeAgentStatus(t, g.a, func(st *assaydv1alpha1.AgentStatus) {
			st.Eval = &assaydv1alpha1.EvalStatus{Suite: "smoke", Revision: g.revA(), RevisionDigest: g.dA(),
				SuiteDigest: g.sd, Verdict: assaydv1alpha1.EvalVerdictRunning}
		})
		pinTo(t, g.a, g.dA())
		g.pass(t)
		g.refused(t, reasonPinnedRevisionNotEligible, g.dA(), "no Passed verdict is recorded")
	})
	t.Run("a revision from before the gate has none, and removing the gate serves it", func(t *testing.T) {
		g := newRollbackTarget(t, "rbbefore", targetOpts{gated: true})
		held := liveAgent(t, g.a).Status.CandidateRevisionDigest
		pinTo(t, g.a, g.dA())
		g.pass(t)
		g.refused(t, reasonPinnedRevisionNotEligible, g.dA(), "no Passed verdict is recorded", "remove spec.gates")

		// The way out the message names, with C able to serve too.
		markAvailable(t, g.ns, controller.WorkloadName(g.a.Name, liveAgent(t, g.a).Status.CandidateRevision), 1)
		mustEdit(t, g.a, func(a *assaydv1alpha1.Agent) { a.Spec.Gates = nil })
		for range 3 {
			g.pass(t)
			if got := liveAgent(t, g.a).Status.ActiveRevisionDigest; got == held {
				t.Fatal("removing the gate served the held candidate and not the pinned revision")
			}
		}
		g.serving(t, g.dA())
	})
}

// R2. The pass may be against any suite, and does not outrank the two
// refusals of design 16 Q5 (a).
//
// Mutations: require the suite in force; refuse when no suite can be read; let
// a recorded pass override either refusal.
func TestAPassAgainstAnySuiteCountsForARollback(t *testing.T) {
	t.Run("the suite was deleted", func(t *testing.T) {
		g := newRollbackTarget(t, "rbnosuite", targetOpts{gated: true})
		passOnRecord(t, g.a, g.dA())
		mustDelete(t, suite(g.ns, "smoke"))
		pinTo(t, g.a, g.dA())
		g.pass(t)
		g.serving(t, g.dA())
	})
	t.Run("the spec mints it", func(t *testing.T) {
		g := newRollbackTarget(t, "rbminted", targetOpts{gated: true})
		c := liveAgent(t, g.a).Status.CandidateRevisionDigest
		passOnRecord(t, g.a, c)
		pinTo(t, g.a, c)
		g.pass(t)
		g.refused(t, reasonPinnedRevisionNotEligible, c, "current candidate")
	})
	t.Run("it also failed the suite in force", func(t *testing.T) {
		g := newRollbackTarget(t, "rbfailedtoo", targetOpts{gated: true})
		writeAgentStatus(t, g.a, func(st *assaydv1alpha1.AgentStatus) { st.Eval = failedRecord(g.revA(), g.dA(), g.sd) })
		passOnRecord(t, g.a, g.dA())
		pinTo(t, g.a, g.dA())
		g.pass(t)
		g.refused(t, reasonPinnedRevisionNotEligible, g.dA(), "status.eval.failed[]")
	})
}

// R3. A rollback never brings back a Secret value that is no longer the live
// one, gated or not, whatever the current spec reads. No condition, event or
// log line carries either value.
//
// Mutations: drop the rule; apply it only to a gated Agent; walk the current
// spec's sources; print the value.
func TestARollbackToAChangedSecretIsRefused(t *testing.T) {
	for _, tc := range []struct {
		name   string
		o      targetOpts
		change func(*testing.T, *rollbackTarget)
	}{
		{"rotated", targetOpts{}, func(t *testing.T, g *rollbackTarget) { g.rotate(t, newToken) }},
		{"rotatedread", targetOpts{keepEnv: true}, func(t *testing.T, g *rollbackTarget) { g.rotate(t, newToken) }},
		{"wholerotated", targetOpts{whole: true}, func(t *testing.T, g *rollbackTarget) { g.rotate(t, newToken) }},
		{"wholekeygone", targetOpts{whole: true}, func(t *testing.T, g *rollbackTarget) {
			g.secret(t, func(d map[string][]byte) { delete(d, "unread") })
		}},
		{"keygone", targetOpts{}, func(t *testing.T, g *rollbackTarget) {
			g.secret(t, func(d map[string][]byte) { delete(d, "token") })
		}},
		{"secretgone", targetOpts{}, func(t *testing.T, g *rollbackTarget) {
			mustDelete(t, &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Namespace: g.ns, Name: "creds"}})
		}},
	} {
		for _, gated := range []bool{false, true} {
			name := tc.name
			tc.o.gated = gated
			if gated {
				name += "gated"
			}
			t.Run(name, func(t *testing.T) {
				g := newRollbackTarget(t, "rb"+name, tc.o)
				if gated {
					passOnRecord(t, g.a, g.dA())
				}
				tc.change(t, g)
				pinTo(t, g.a, g.dA())
				rec, logs := events.NewFakeRecorder(64), &logCapture{}
				g.r.Recorder = rec
				logs.reconcile(t, g.r, g.a)
				g.refused(t, reasonSecretChanged, g.dA(), `Secret "creds"`, "clear the pin")

				said := append(recorded(rec), logs.lines...)
				for _, c := range liveAgent(t, g.a).Status.Conditions {
					said = append(said, c.Reason+" "+c.Message)
				}
				for _, line := range said {
					for _, v := range []string{oldToken, newToken} {
						if strings.Contains(line, v) ||
							strings.Contains(line, base64.StdEncoding.EncodeToString([]byte(v))) {
							t.Errorf("a Secret's value is shown: %s", line)
						}
					}
				}
			})
		}
	}
}

// R3, the copies. The revision's Pods read them and nothing else, so one that
// is gone is a rollback that cannot serve, also when the spec has dropped the
// object it was made from.
func TestARollbackWhoseCopyIsGoneIsRefused(t *testing.T) {
	for _, gated := range []bool{false, true} {
		for _, kind := range []string{"Secret", "ConfigMap"} {
			name := "rblost" + strings.ToLower(kind)
			if gated {
				name += "gated"
			}
			t.Run(name, func(t *testing.T) {
				g := newRollbackTarget(t, name, targetOpts{gated: gated})
				if gated {
					passOnRecord(t, g.a, g.dA())
				}
				secrets, maps := g.copiesOf(t, g.revA())
				if kind == "Secret" {
					mustDelete(t, &secrets[0])
				} else {
					mustDelete(t, &maps[0])
				}
				pinTo(t, g.a, g.dA())
				g.pass(t)
				g.refused(t, reasonPinUnresolvable, g.dA(), "immutable copy", "of a "+kind)
			})
		}
	}
}

// R4. Only a Secret value that the revision reads is compared.
//
// Mutations: compare whole objects; compare ConfigMaps.
func TestARollbackIsNotRefusedForWhatItDoesNotRead(t *testing.T) {
	for _, tc := range []struct {
		name   string
		whole  bool
		change func(*testing.T, *rollbackTarget)
	}{
		{"cfg", false, func(t *testing.T, g *rollbackTarget) {
			deleteConfigMap(t, g.ns)
			putConfigMap(t, g.ns, "changed")
		}},
		{"cfgwhole", true, func(t *testing.T, g *rollbackTarget) {
			deleteConfigMap(t, g.ns)
			putConfigMap(t, g.ns, "changed")
		}},
		{"cfggone", false, func(t *testing.T, g *rollbackTarget) { deleteConfigMap(t, g.ns) }},
		{"unread", false, func(t *testing.T, g *rollbackTarget) {
			g.secret(t, func(d map[string][]byte) { d["unread"] = []byte("y") })
		}},
		{"added", false, func(t *testing.T, g *rollbackTarget) {
			g.secret(t, func(d map[string][]byte) { d["more"] = []byte("z") })
		}},
		{"addedwhole", true, func(t *testing.T, g *rollbackTarget) {
			g.secret(t, func(d map[string][]byte) { d["more"] = []byte("z") })
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			g := newRollbackTarget(t, "rbok"+tc.name, targetOpts{whole: tc.whole})
			tc.change(t, g)
			pinTo(t, g.a, g.dA())
			g.pass(t)
			g.serving(t, g.dA())
		})
	}
}

// keyFrom is an env var that reads key k of a Secret or a ConfigMap, and
// putSource creates one that has it.
func keyFrom(kind, name string) corev1.EnvVar {
	ref, from := corev1.LocalObjectReference{Name: name}, &corev1.EnvVarSource{}
	if kind == "Secret" {
		from.SecretKeyRef = &corev1.SecretKeySelector{LocalObjectReference: ref, Key: "k"}
	} else {
		from.ConfigMapKeyRef = &corev1.ConfigMapKeySelector{LocalObjectReference: ref, Key: "k"}
	}
	return corev1.EnvVar{Name: "OTHER", ValueFrom: from}
}

func putSource(t *testing.T, ns, kind, name string) {
	t.Helper()
	om := metav1.ObjectMeta{Namespace: ns, Name: name}
	var o client.Object = &corev1.ConfigMap{ObjectMeta: om, Data: map[string]string{"k": "v"}}
	if kind == "Secret" {
		o = &corev1.Secret{ObjectMeta: om, Data: map[string][]byte{"k": []byte("v")}}
	}
	if err := k8s.Create(context.Background(), o); err != nil {
		t.Fatal(err)
	}
}

// specReads makes the current spec read env, and nothing else.
func (g *rollbackTarget) specReads(t *testing.T, env ...corev1.EnvVar) {
	t.Helper()
	mustEdit(t, g.a, func(a *assaydv1alpha1.Agent) { a.Spec.Runtime.Env = env })
}

// template is the Pod template of A's Deployment.
func (g *rollbackTarget) template(t *testing.T) corev1.PodTemplateSpec {
	t.Helper()
	var d appsv1.Deployment
	if err := k8s.Get(context.Background(), types.NamespacedName{Namespace: runNS(g.ns),
		Name: controller.WorkloadName(g.a.Name, g.revA())}, &d); err != nil {
		t.Fatal(err)
	}
	return d.Spec.Template
}

// otherSources are the ways the spec's Secrets and ConfigMaps can differ from
// those of A, which reads ConfigMap cfg and Secret creds. The operator numbers
// a revision's copies in the order of its spec's list, sorted by kind and then
// by name, so A's copies are cfg's and then creds'. Each row gives the current
// spec another object than cfg in the first place, or one more in the last.
var otherSources = []struct {
	name    string
	arrange func(*testing.T, *rollbackTarget)
}{
	{"cmadded", func(t *testing.T, g *rollbackTarget) {
		putSource(t, g.ns, "ConfigMap", "aaa")
		g.specReads(t, append(readsBoth(), keyFrom("ConfigMap", "aaa"))...)
	}},
	{"secretadded", func(t *testing.T, g *rollbackTarget) {
		putSource(t, g.ns, "Secret", "zzz")
		g.specReads(t, append(readsBoth(), keyFrom("Secret", "zzz"))...)
	}},
	{"firstremoved", func(t *testing.T, g *rollbackTarget) { g.specReads(t, readsBoth()[1:]...) }},
	{"replaced", func(t *testing.T, g *rollbackTarget) {
		putSource(t, g.ns, "ConfigMap", "cfg2")
		g.specReads(t, keyFrom("ConfigMap", "cfg2"), readsBoth()[1])
	}},
}

// Design 02 §5: what the current spec reads refuses no pin. The revision's
// Deployment names its own copies, so it serves as it did, and is not rendered
// again. A pin that serves stays quiet when the spec changes under it.
//
// Mutations: compare the current spec's sources with the revision's copies, for
// a pin that does not serve yet, or for one that does.
func TestARollbackServesWhateverTheSpecReadsNow(t *testing.T) {
	for _, tc := range otherSources {
		for _, gated := range []bool{false, true} {
			name := "rbsrc" + tc.name
			if gated {
				name += "gated"
			}
			t.Run(name, func(t *testing.T) {
				g := newRollbackTarget(t, name, targetOpts{gated: gated, keepEnv: true})
				if gated {
					passOnRecord(t, g.a, g.dA())
				}
				was := g.template(t)
				tc.arrange(t, g)
				pinTo(t, g.a, g.dA())
				g.pass(t)
				g.serving(t, g.dA())
				if now := g.template(t); !reflect.DeepEqual(now, was) {
					t.Errorf("the rollback changed the revision's Pod template:\n%+v\nwant\n%+v", now, was)
				}
			})
		}
		t.Run("rblive"+tc.name, func(t *testing.T) {
			g := newRollbackTarget(t, "rblive"+tc.name, targetOpts{keepEnv: true})
			pinTo(t, g.a, g.dA())
			g.pass(t)
			g.serving(t, g.dA())
			tc.arrange(t, g)
			g.pass(t)
			g.serving(t, g.dA())
			condIs(t, g.a, assaydv1alpha1.CondReady, metav1.ConditionTrue, "Available")
		})
	}
}

// docs/compatibility.md: a pin that an older operator left refused, only for
// what the spec reads, takes effect with no edit to the Agent. Its revision has
// no Pod available at first, so B serves until it has one.
//
// Mutations: compare the current spec's sources with the revision's copies;
// keep a refusal that stands at this generation.
func TestAPinLeftRefusedForTheSpecsSourcesTakesEffect(t *testing.T) {
	g := newRollbackTarget(t, "rbupgrade", targetOpts{keepEnv: true})
	putSource(t, g.ns, "ConfigMap", "aaa")
	g.specReads(t, append(readsBoth(), keyFrom("ConfigMap", "aaa"))...)
	markAvailable(t, g.ns, controller.WorkloadName(g.a.Name, g.revA()), 0)
	pinTo(t, g.a, g.dA())
	gen := liveAgent(t, g.a).Generation
	writeAgentStatus(t, g.a, func(st *assaydv1alpha1.AgentStatus) {
		for typ, s := range map[assaydv1alpha1.ConditionType]metav1.ConditionStatus{
			assaydv1alpha1.CondDegraded: metav1.ConditionTrue, assaydv1alpha1.CondProgressing: metav1.ConditionFalse} {
			meta.SetStatusCondition(&st.Conditions, metav1.Condition{Type: string(typ), Status: s,
				Reason: reasonPinUnresolvable, Message: "left by v0.10.0", ObservedGeneration: gen})
		}
	})

	g.r = newReconciler(true)
	g.pass(t)
	g.pass(t)
	g.serving(t, g.dB)
	if got := liveAgent(t, g.a).Status.CandidateRevisionDigest; got != g.dA() {
		t.Fatalf("the pinned revision %s is not coming up: the candidate is %s", g.dA(), got)
	}
	markAvailable(t, g.ns, controller.WorkloadName(g.a.Name, g.revA()), 1)
	g.pass(t)
	g.serving(t, g.dA())
	if got := liveAgent(t, g.a).Generation; got != gen {
		t.Errorf("the Agent's spec was edited: generation %d, want %d", got, gen)
	}
}

// What still refuses a pin while the spec reads something else: a copy that is
// gone, and a Secret value that has changed. While the spec names an object
// that does not exist, no pin is judged at all, and once the object is there
// the pin serves.
//
// Mutations: read no copies; skip the Secret rule; resolve the spec's sources
// after the pin.
func TestARollbackIsStillRefusedWhateverTheSpecReadsNow(t *testing.T) {
	for _, tc := range otherSources {
		for _, lost := range []string{"Secret", "ConfigMap"} {
			name := "rbgone" + strings.ToLower(lost) + tc.name
			t.Run(name, func(t *testing.T) {
				g := newRollbackTarget(t, name, targetOpts{keepEnv: true})
				secrets, maps := g.copiesOf(t, g.revA())
				if lost == "Secret" {
					mustDelete(t, &secrets[0])
				} else {
					mustDelete(t, &maps[0])
				}
				tc.arrange(t, g)
				pinTo(t, g.a, g.dA())
				g.pass(t)
				g.refused(t, reasonPinUnresolvable, g.dA(), "immutable copy", "of a "+lost,
					"clear the pin and revert the spec")
			})
		}
		t.Run("rbrot"+tc.name, func(t *testing.T) {
			g := newRollbackTarget(t, "rbrot"+tc.name, targetOpts{keepEnv: true})
			g.rotate(t, newToken)
			tc.arrange(t, g)
			pinTo(t, g.a, g.dA())
			g.pass(t)
			g.refused(t, reasonSecretChanged, g.dA(), `Secret "creds"`)
		})
	}
	for _, kind := range []string{"Secret", "ConfigMap"} {
		name := "rbabsent" + strings.ToLower(kind)
		t.Run(name, func(t *testing.T) {
			g := newRollbackTarget(t, name, targetOpts{keepEnv: true})
			g.specReads(t, append(readsBoth(), keyFrom(kind, "absent"))...)
			pinTo(t, g.a, g.dA())
			g.pass(t)
			mustContain(t, condIs(t, g.a, assaydv1alpha1.CondReady, metav1.ConditionFalse, "EnvSourceUnresolved"),
				"Ready", "absent")
			if got := liveAgent(t, g.a).Status.ActiveRevisionDigest; got != g.dB {
				t.Fatalf("revision %s serves while the spec names an object that does not exist, want B's %s", got, g.dB)
			}
			putSource(t, g.ns, kind, "absent")
			g.pass(t)
			g.serving(t, g.dA())
		})
	}
}

// refusals are the three ways a pin is refused, each arranged on a gated
// target whose spec names no pin yet, with how the cause is repaired without a
// write to the Agent's spec.
var refusals = map[string]struct {
	reason  string
	digest  func(*rollbackTarget) string
	arrange func(*testing.T, *rollbackTarget)
	repair  func(*testing.T, *rollbackTarget)
}{
	"typo": {reason: reasonPinUnresolvable,
		digest:  func(*rollbackTarget) string { return strings.Repeat("c", 64) },
		arrange: func(*testing.T, *rollbackTarget) {}},
	"nopass": {reason: reasonPinnedRevisionNotEligible, digest: (*rollbackTarget).dA,
		arrange: func(*testing.T, *rollbackTarget) {},
		repair:  func(t *testing.T, g *rollbackTarget) { passOnRecord(t, g.a, g.dA()) }},
	"secret": {reason: reasonSecretChanged, digest: (*rollbackTarget).dA,
		arrange: func(t *testing.T, g *rollbackTarget) {
			passOnRecord(t, g.a, g.dA())
			g.rotate(t, newToken)
		},
		repair: func(t *testing.T, g *rollbackTarget) { g.rotate(t, oldToken) }},
}

// unresolvedSource names a ConfigMap that does not exist, and runs the pass
// that stores Ready=False/EnvSourceUnresolved.
func (g *rollbackTarget) unresolvedSource(t *testing.T) {
	t.Helper()
	mustEdit(t, g.a, func(a *assaydv1alpha1.Agent) { a.Spec.Runtime.Env = modeFrom("absent") })
	g.pass(t)
	condIs(t, g.a, assaydv1alpha1.CondReady, metav1.ConditionFalse, "EnvSourceUnresolved")
}

// R5, #161. Ready says whether the revision that serves is reachable, on every
// refusal and whatever an earlier pass stored. Progressing names the refusal
// for as long as it stands.
//
// Mutations: leave Ready, or Progressing, as stored; always set Ready True; use
// activeRevisionUnaddressable in place of the Service check; keep the refusal's
// Progressing past the pin.
func TestARefusedPinSaysWhetherTheActiveRevisionServes(t *testing.T) {
	for name, ref := range refusals {
		t.Run(name, func(t *testing.T) {
			g := newRollbackTarget(t, "rbready"+name, targetOpts{gated: true})
			ref.arrange(t, g)
			svc := types.NamespacedName{Namespace: runNS(g.ns), Name: controller.WorkloadName(g.a.Name, g.revB)}

			g.unresolvedSource(t)
			mustEdit(t, g.a, func(a *assaydv1alpha1.Agent) {
				a.Spec.Runtime.Env = nil
				a.Spec.Release = &assaydv1alpha1.ReleaseSpec{TargetRevisionDigest: ref.digest(g)}
			})
			g.pass(t)
			g.refused(t, ref.reason)
			condIs(t, g.a, assaydv1alpha1.CondReady, metav1.ConditionTrue, "Available")

			markAvailable(t, g.ns, svc.Name, 0)
			g.pass(t)
			condIs(t, g.a, assaydv1alpha1.CondReady, metav1.ConditionFalse, "WorkloadUnavailable")
			mustContain(t, condIs(t, g.a, assaydv1alpha1.CondDegraded, metav1.ConditionTrue, "WorkloadUnavailable"),
				"Degraded", ref.reason+": ")
			markAvailable(t, g.ns, svc.Name, 1)
			servicesAtFault(t, g.r, g.a, svc, ref.reason)

			// The pin is cleared and the source is missing again, so no pass
			// judges the pin. Nothing goes on naming it.
			mustEdit(t, g.a, func(a *assaydv1alpha1.Agent) { a.Spec.Release = nil })
			g.unresolvedSource(t)
			condIs(t, g.a, assaydv1alpha1.CondProgressing, metav1.ConditionFalse, controller.ReasonPinRefusalNotReasserted)
			for _, c := range liveAgent(t, g.a).Status.Conditions {
				if c.Reason == ref.reason {
					t.Errorf("%s still names the refusal of a pin that is gone: %s", c.Type, c.Message)
				}
			}
		})
	}
	// With no rollout, the spec mints the active revision, which is where the
	// check of design 02 A86 looks at nothing.
	t.Run("an Agent with no rollout", func(t *testing.T) {
		ns := newNamespace(t)
		a, r := servedUngated(t, ns, "rbnorollout")
		pinTo(t, a, strings.Repeat("c", 64))
		servicesAtFault(t, r, a, types.NamespacedName{Namespace: runNS(ns),
			Name: controller.WorkloadName(a.Name, a.Status.ActiveRevision)}, reasonPinUnresolvable)
	})
	t.Run("an Agent with no active revision", func(t *testing.T) {
		ns := newNamespace(t)
		a, r := mustCreateAgent(t, ns, "rbnoactive", nil), newReconciler(true)
		reconcileOnce(t, r, a)
		reconcileOnce(t, r, a)
		pinTo(t, a, strings.Repeat("c", 64))
		reconcileOnce(t, r, a)
		condIs(t, a, assaydv1alpha1.CondReady, metav1.ConditionFalse, reasonPinUnresolvable)
		condIs(t, a, assaydv1alpha1.CondProgressing, metav1.ConditionFalse, reasonPinUnresolvable)
		condIs(t, a, assaydv1alpha1.CondDegraded, metav1.ConditionTrue, reasonPinUnresolvable)
	})
}

// servicesAtFault asserts Ready under a pin refused for reason, with the active
// revision's Service in place, headless, missing, and in place again.
func servicesAtFault(t *testing.T, r *controller.AgentReconciler, a *assaydv1alpha1.Agent,
	key types.NamespacedName, reason string) {
	t.Helper()
	var svc corev1.Service
	if err := k8s.Get(context.Background(), key, &svc); err != nil {
		t.Fatal(err)
	}
	put := func(clusterIP string) {
		t.Helper()
		if err := k8s.Delete(context.Background(), &svc); err != nil && !apierrors.IsNotFound(err) {
			t.Fatal(err)
		}
		if err := k8s.Create(context.Background(), &corev1.Service{
			ObjectMeta: metav1.ObjectMeta{Name: svc.Name, Namespace: svc.Namespace, Labels: svc.Labels,
				Annotations: svc.Annotations, OwnerReferences: svc.OwnerReferences},
			Spec: corev1.ServiceSpec{Selector: svc.Spec.Selector, Ports: svc.Spec.Ports, ClusterIP: clusterIP},
		}); err != nil {
			t.Fatal(err)
		}
	}
	unaddressable := func(how string) {
		t.Helper()
		reconcileOnce(t, r, a)
		mustContain(t, condIs(t, a, assaydv1alpha1.CondReady, metav1.ConditionFalse,
			controller.CondReasonActiveServiceUnaddressable), "Ready", how, "clear the pin")
		mustContain(t, condIs(t, a, assaydv1alpha1.CondDegraded, metav1.ConditionTrue,
			controller.CondReasonActiveServiceUnaddressable), "Degraded", reason+": ")
	}
	reconcileOnce(t, r, a)
	condIs(t, a, assaydv1alpha1.CondReady, metav1.ConditionTrue, "Available")
	condIs(t, a, assaydv1alpha1.CondDegraded, metav1.ConditionTrue, reason)
	put(corev1.ClusterIPNone)
	unaddressable("has no ClusterIP")
	mustDelete(t, &svc)
	unaddressable("does not exist")
	put("")
	reconcileOnce(t, r, a)
	condIs(t, a, assaydv1alpha1.CondReady, metav1.ConditionTrue, "Available")
	condIs(t, a, assaydv1alpha1.CondDegraded, metav1.ConditionTrue, reason)
}

// R6, #161. The gateway goes on following the spec while a pin is refused.
//
// Mutations: return before the gateway step; let the refusal or the gateway's
// fault overwrite the other on Degraded.
func TestARefusedPinKeepsTheGatewayUpToDate(t *testing.T) {
	typo := func(a *assaydv1alpha1.Agent) {
		a.Spec.Release = &assaydv1alpha1.ReleaseSpec{TargetRevisionDigest: strings.Repeat("c", 64)}
	}
	refused := func(t *testing.T, a *assaydv1alpha1.Agent) {
		t.Helper()
		c := condition(liveAgent(t, a), assaydv1alpha1.CondDegraded)
		if c == nil || c.Status != metav1.ConditionTrue ||
			(c.Reason != reasonPinUnresolvable && !strings.Contains(c.Message, reasonPinUnresolvable+": ")) {
			t.Fatalf("Degraded does not name the refused pin: %+v", c)
		}
	}
	t.Run("a missing policy is written again", func(t *testing.T) {
		a, r, _ := healthyServedAPIKeyAgent(t, "rbgwmissing")
		mustEdit(t, a, typo)
		reconcileOnce(t, r, a)
		refused(t, a)
		condIs(t, a, assaydv1alpha1.CondReady, metav1.ConditionTrue, "Available")
		deletePolicy(t, a)
		for range 2 {
			reconcileOnce(t, r, a)
			refused(t, a)
		}
		if policyExists(t, runNS(a.Namespace), policyNameOf(a)) == nil {
			t.Fatal("the missing -auth policy was not written while the pin is refused")
		}
	})
	t.Run("none to apikey is enforced", func(t *testing.T) {
		a, r, _ := servedNoneAgent(t, "rbgwlock", nil)
		if policyExists(t, runNS(a.Namespace), policyNameOf(a)) != nil {
			t.Fatal("setup: an auth: none Agent has a policy")
		}
		mustEdit(t, a, func(a *assaydv1alpha1.Agent) {
			typo(a)
			a.Spec.Expose.A2A.Auth = "apikey"
		})
		for range 2 {
			reconcileOnce(t, r, a)
			refused(t, a)
		}
		if policyExists(t, runNS(a.Namespace), policyNameOf(a)) == nil {
			t.Fatal("the credential check was not written while the pin is refused")
		}
		if tx := txOf(t, a); tx == nil {
			t.Fatal("no Lock was recorded for the change to apikey")
		}
	})
	t.Run("a removed caller is refused", func(t *testing.T) {
		a, r, _ := calledAgent(t, "rbgwcallers", "orders", "billing")
		mustEdit(t, a, func(a *assaydv1alpha1.Agent) {
			typo(a)
			a.Spec.Expose.A2A.AgentCallers = callers("billing")
		})
		reconcileOnce(t, r, a)
		refused(t, a)
		if agentsForward(t, a) {
			if rule, _ := callerCheckIn(t, agentsPolicyOf(t, a)); strings.Contains(rule, "orders") {
				t.Fatal("the removed caller can still call while the pin is refused")
			}
		}
		acceptAgents(t, r, a)
		if rule, _ := callerCheckIn(t, agentsPolicyOf(t, a)); strings.Contains(rule, "orders") || !strings.Contains(rule, "billing") {
			t.Errorf("the callers' policy does not follow the list: %s", rule)
		}
		if !agentsForward(t, a) {
			t.Error("the agents route was not published again for the caller that stays")
		}
		refused(t, a)
	})
	t.Run("a route fault and the refusal are both named", func(t *testing.T) {
		a, r, _ := healthyServedAPIKeyAgent(t, "rbgwboth")
		rt := servingRoute(t, a.Namespace, a.Name)
		for i := range rt.Status.Parents[0].Conditions {
			if c := &rt.Status.Parents[0].Conditions[i]; c.Type == "Accepted" {
				c.Status, c.Reason = metav1.ConditionFalse, "NotAllowedByListeners"
			}
		}
		if err := k8s.Status().Update(context.Background(), rt); err != nil {
			t.Fatal(err)
		}
		mustEdit(t, a, typo)
		var last string
		for range 3 {
			reconcileOnce(t, r, a)
			c := condIs(t, a, assaydv1alpha1.CondDegraded, metav1.ConditionTrue, controller.ReasonServingRouteNotAccepted)
			if n := strings.Count(c.Message, reasonPinUnresolvable+": "); n != 1 {
				t.Errorf("Degraded names the refused pin %d times, want once: %s", n, c.Message)
			}
			condIs(t, a, assaydv1alpha1.CondReady, metav1.ConditionFalse, controller.ReasonServingRouteNotAccepted)
			if last != "" && c.Message != last {
				t.Errorf("the message changes from pass to pass:\n%s\n%s", last, c.Message)
			}
			last = c.Message
		}
	})
}

// R7. A refused pin leaves the rollout as it found it, on an ungated Agent too,
// and is looked at again without a write to the Agent.
//
// Mutations: judge the pin after the candidate step; drop the requeue.
func TestARefusedPinLeavesTheRolloutAndIsLookedAtAgain(t *testing.T) {
	type rollout struct {
		Rev, Digest string
		Superseded  []string
		Eval        *assaydv1alpha1.EvalStatus
		Workloads   []string
	}
	of := func(t *testing.T, g *rollbackTarget) rollout {
		t.Helper()
		var l appsv1.DeploymentList
		if err := k8s.List(context.Background(), &l, client.InNamespace(runNS(g.ns))); err != nil {
			t.Fatal(err)
		}
		st := liveAgent(t, g.a).Status
		out := rollout{Rev: st.CandidateRevision, Digest: st.CandidateRevisionDigest,
			Superseded: st.SupersededCandidates, Eval: st.Eval}
		for i := range l.Items {
			out.Workloads = append(out.Workloads, l.Items[i].Name+"@"+l.Items[i].ResourceVersion)
		}
		slices.Sort(out.Workloads)
		return out
	}
	for name, ref := range refusals {
		for _, gated := range []bool{true, false} {
			if !gated && name == "nopass" {
				continue // An ungated Agent needs no pass.
			}
			row := name
			if !gated {
				row += "ungated"
			}
			t.Run(row, func(t *testing.T) {
				g := newRollbackTarget(t, "rbkeep"+row, targetOpts{gated: gated})
				ref.arrange(t, g)
				before := of(t, g)
				pinTo(t, g.a, ref.digest(g))
				for range 2 {
					res := reconcileResult(t, g.r, g.a)
					g.refused(t, ref.reason)
					if res.RequeueAfter <= 0 || res.RequeueAfter > controller.CardDriftInterval {
						t.Errorf("the refusal is looked at again after %s, want within %s",
							res.RequeueAfter, controller.CardDriftInterval)
					}
					if after := of(t, g); !reflect.DeepEqual(after, before) {
						t.Errorf("the refused pin changed the rollout:\nbefore %+v\nafter  %+v", before, after)
					}
				}
				if ref.repair == nil {
					return
				}
				gen := liveAgent(t, g.a).Generation
				ref.repair(t, g)
				g.pass(t)
				g.serving(t, g.dA())
				if got := liveAgent(t, g.a).Generation; got != gen {
					t.Fatalf("setup: the Agent's spec was written (generation %d, was %d)", got, gen)
				}
			})
		}
	}
}

// R7, the pin that serves. It is not judged again, because refusing it would
// roll nothing back. This is also what a pin made under v0.9.0 meets on
// upgrade. A copy that is gone is reported, since the Pods need it.
//
// Mutations: judge the pin that serves; skip every check for it.
func TestAPinThatServesIsNotJudgedAgain(t *testing.T) {
	g := newRollbackTarget(t, "rbserves", targetOpts{gated: true})
	passOnRecord(t, g.a, g.dA())
	pinTo(t, g.a, g.dA())
	g.pass(t)
	g.serving(t, g.dA())
	passForgotten(t, g.a)

	g.rotate(t, newToken)
	putSuite(t, g.ns, "smoke", echo("another", "case"))
	for range 2 {
		g.pass(t)
		g.serving(t, g.dA())
		condIs(t, g.a, assaydv1alpha1.CondReady, metav1.ConditionTrue, "Available")
	}

	secrets, _ := g.copiesOf(t, g.revA())
	mustDelete(t, &secrets[0])
	g.pass(t)
	mustContain(t, condIs(t, g.a, assaydv1alpha1.CondDegraded, metav1.ConditionTrue, reasonPinUnresolvable),
		"Degraded", "immutable copy", "of a Secret")
	condIs(t, g.a, assaydv1alpha1.CondReady, metav1.ConditionTrue, "Available")
	if got := liveAgent(t, g.a).Status.ActiveRevisionDigest; got != g.dA() {
		t.Errorf("the lost copy moved the active revision to %s", got)
	}
}
