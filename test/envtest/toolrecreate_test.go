// SPDX-FileCopyrightText: 2026 Quinyte
// SPDX-License-Identifier: Apache-2.0

package envtest

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"

	assaydv1alpha1 "github.com/Quinyte/assayd/api/v1alpha1"
	"github.com/Quinyte/assayd/internal/controller"
)

// Design 30 A3: an Agent deleted and created again with the same spec has the
// same revision, and so the same tool intent ConfigMap name.

// toolNeighbour is a second Agent with a tool in ns. Without it the last
// Agent's delete takes the run namespace, and every ConfigMap in it, along.
func toolNeighbour(t *testing.T, r *controller.AgentReconciler, ns string) {
	t.Helper()
	settle(t, r, mustCreateAgent(t, ns, "neighbour", func(a *assaydv1alpha1.Agent) {
		a.Spec.Tools = []assaydv1alpha1.ToolBinding{toolBindingOf("mcp", "", "not-created", "echo")}
	}))
}

// deleteToTheEnd deletes a and runs its teardown until it is gone.
func deleteToTheEnd(t *testing.T, r *controller.AgentReconciler, a *assaydv1alpha1.Agent) {
	t.Helper()
	ctx := context.Background()
	live := liveAgent(t, a)
	if err := k8s.Delete(ctx, live); err != nil {
		t.Fatal(err)
	}
	confirmWithdrawal(t, r, a)
	reconcileOnce(t, r, a)
	for _, rev := range []string{live.Status.ActiveRevision, live.Status.CandidateRevision} {
		releaseWorkload(t, a.Namespace, controller.WorkloadName(a.Name, rev))
	}
	if err := k8s.Get(ctx, client.ObjectKeyFromObject(a), &assaydv1alpha1.Agent{}); !apierrors.IsNotFound(err) {
		t.Fatalf("the Agent is still there: %v", err)
	}
	var run corev1.Namespace
	if err := k8s.Get(ctx, client.ObjectKey{Name: runNS(a.Namespace)}, &run); err != nil || run.DeletionTimestamp != nil {
		t.Fatalf("setup: the run namespace went with the Agent (%v)", err)
	}
}

// toolIntentsOf lists the tool intents in a's run namespace that carry a's UID.
func toolIntentsOf(t *testing.T, a *assaydv1alpha1.Agent) []corev1.ConfigMap {
	t.Helper()
	var cms corev1.ConfigMapList
	if err := k8s.List(context.Background(), &cms, client.InNamespace(runNS(a.Namespace)), client.MatchingLabels{
		controller.MaterialAgentUIDLabel: string(a.UID), controller.ToolMaterialLabel: "true"}); err != nil {
		t.Fatal(err)
	}
	return cms.Items
}

// putBack creates cm again as an operator that did not delete it left it.
func putBack(t *testing.T, cm corev1.ConfigMap) *corev1.ConfigMap {
	t.Helper()
	left := &corev1.ConfigMap{Immutable: cm.Immutable, Data: cm.Data, BinaryData: cm.BinaryData, ObjectMeta: metav1.ObjectMeta{
		Name: cm.Name, Namespace: cm.Namespace, Labels: cm.Labels, Annotations: cm.Annotations, Finalizers: cm.Finalizers}}
	if err := k8s.Create(context.Background(), left); err != nil {
		t.Fatalf("put back %s: %v", cm.Name, err)
	}
	return left
}

func createAgain(t *testing.T, a *assaydv1alpha1.Agent) *assaydv1alpha1.Agent {
	t.Helper()
	return mustCreateAgent(t, a.Namespace, a.Name, func(x *assaydv1alpha1.Agent) { x.Spec = *a.Spec.DeepCopy() })
}

func TestAnAgentCreatedAgainGetsItsToolsBack(t *testing.T) {
	for name, leftBehind := range map[string]bool{"again": false, "again-left": true} {
		t.Run(name, func(t *testing.T) {
			twoShapes(t, name, func(t *testing.T, a *assaydv1alpha1.Agent, r *controller.AgentReconciler, first, second string) {
				ctx := context.Background()
				toolNeighbour(t, r, a.Namespace)
				// A candidate, so that the Agent has the intent of two revisions.
				mustEdit(t, a, func(a *assaydv1alpha1.Agent) { a.Spec.Tools[0].AllowedTools = []string{"other"} })
				settle(t, r, a)
				intents := toolIntentsOf(t, a)
				if len(intents) != 2 {
					t.Fatalf("setup: %d tool intents, want one for each of two revisions", len(intents))
				}

				deleteToTheEnd(t, r, a)
				if left := toolIntentsOf(t, a); len(left) != 0 {
					t.Errorf("the delete left %d tool intents behind, %s first", len(left), left[0].Name)
				}
				var all corev1.ConfigMapList
				if err := k8s.List(ctx, &all, client.InNamespace(runNS(a.Namespace)), client.MatchingLabels{controller.ToolMaterialLabel: "true"}); err != nil {
					t.Fatal(err)
				}
				if len(all.Items) != 1 {
					t.Errorf("%d tool intents remain, want the neighbour's", len(all.Items))
				}
				if leftBehind {
					for _, cm := range intents {
						putBack(t, cm)
					}
				}

				again := createAgain(t, a)
				promote(t, r, again)
				acceptRoute(t, again.Namespace, again.Name)
				passesWithReports(t, r, again, 3, first, second)
				condIs(t, again, assaydv1alpha1.CondToolPolicyApplied, metav1.ConditionTrue, controller.ReasonToolBindingComplete)
				for _, b := range a.Spec.Tools {
					wantServes(t, "created again", again, b.HostPrefix, b.BackendRef.Name+": "+b.AllowedTools[0])
				}
				deleteToTheEnd(t, r, again)
				if left := toolIntentsOf(t, again); len(left) != 0 {
					t.Errorf("the second delete left %d tool intents behind", len(left))
				}
			})
		})
	}
}

// A leftover is taken over only where its labels, digest, checksum and data are
// the operator's own, but for the UID of an Agent that is gone.
func TestALeftoverToolIntentThatDiffersIsRefused(t *testing.T) {
	ns := newNamespace(t)
	r := newGatewayReconciler(suiteGatewayNamespace, suiteGatewayName)
	toolNeighbour(t, r, ns)
	a := mustCreateAgent(t, ns, "leftover", func(a *assaydv1alpha1.Agent) {
		a.Spec.Tools = []assaydv1alpha1.ToolBinding{toolBindingOf("mcp", "", "not-created", "echo")}
	})
	var neighbour assaydv1alpha1.Agent
	if err := k8s.Get(context.Background(), client.ObjectKey{Namespace: ns, Name: "neighbour"}, &neighbour); err != nil {
		t.Fatal(err)
	}
	digest := settle(t, r, a).Status.CandidateRevisionDigest
	rows := map[string]struct {
		change func(*corev1.ConfigMap)
		taken  bool
	}{
		"as it was left":       {func(*corev1.ConfigMap) {}, true},
		"no UID":               {func(cm *corev1.ConfigMap) { delete(cm.Labels, controller.MaterialAgentUIDLabel) }, false},
		"a living Agent's":     {func(cm *corev1.ConfigMap) { cm.Labels[controller.MaterialAgentUIDLabel] = string(neighbour.UID) }, false},
		"an empty UID":         {func(cm *corev1.ConfigMap) { cm.Labels[controller.MaterialAgentUIDLabel] = "" }, false},
		"another revision":     {func(cm *corev1.ConfigMap) { cm.Labels[controller.MaterialRevisionLabel] = "0123456789" }, false},
		"not a tool intent":    {func(cm *corev1.ConfigMap) { delete(cm.Labels, controller.ToolMaterialLabel) }, false},
		"a label of someone's": {func(cm *corev1.ConfigMap) { cm.Labels["example.com/owner"] = "someone" }, false},
		"another digest":       {func(cm *corev1.ConfigMap) { cm.Annotations[controller.MaterialDigestAnnotation] = "0" }, false},
		"another checksum":     {func(cm *corev1.ConfigMap) { cm.Annotations["assayd.dev/intent-checksum"] = "0" }, false},
		"another allowlist": {func(cm *corev1.ConfigMap) {
			cm.Data["intent.json"] = `{"name":"mcp","backendRef":"not-created","allowedTools":["echo","other"]}`
		}, false},
		"more data":   {func(cm *corev1.ConfigMap) { cm.Data["more"] = "x" }, false},
		"binary data": {func(cm *corev1.ConfigMap) { cm.BinaryData = map[string][]byte{"more": {1}} }, false},
		"mutable":     {func(cm *corev1.ConfigMap) { cm.Immutable = nil }, false},
		"terminating": {func(cm *corev1.ConfigMap) { cm.Finalizers = []string{"test.assayd.dev/hold"} }, false},
	}
	for name, row := range rows {
		t.Run(name, func(t *testing.T) {
			ctx := context.Background()
			intents := toolIntentsOf(t, a)
			if len(intents) != 1 || intents[0].Immutable == nil || !*intents[0].Immutable {
				t.Fatalf("setup: the Agent has the tool intents %+v", intents)
			}
			original := intents[0].DeepCopy()
			deleteToTheEnd(t, r, a)
			row.change(&intents[0])
			left := putBack(t, intents[0])
			if len(left.Finalizers) != 0 {
				if err := k8s.Delete(ctx, left); err != nil {
					t.Fatal(err)
				}
				if err := k8s.Get(ctx, client.ObjectKeyFromObject(left), left); err != nil {
					t.Fatal(err)
				}
			}

			a = createAgain(t, a)
			recorded := settle(t, r, a).Status.ToolIntentChecksums[digest] != ""
			var got corev1.ConfigMap
			if err := k8s.Get(ctx, client.ObjectKeyFromObject(left), &got); err != nil {
				t.Fatal(err)
			}
			unverifiable := condition(liveAgent(t, a), assaydv1alpha1.CondToolPolicyApplied).Reason == controller.ReasonToolPolicyUnverifiable
			switch {
			case recorded != row.taken || unverifiable == row.taken:
				t.Errorf("the intent is recorded: %v, want %v (%s)", recorded, row.taken, toolReport(t, a))
			case row.taken && (got.UID != left.UID || got.Labels[controller.MaterialAgentUIDLabel] != string(a.UID)):
				t.Errorf("the leftover was not taken over in place: %+v", got.ObjectMeta)
			case !row.taken && got.ResourceVersion != left.ResourceVersion:
				t.Errorf("the refused leftover was written: %+v", got.ObjectMeta)
			}

			// The next row starts from the Agent's own intent.
			setHold(t, &got, false)
			if err := k8s.Delete(ctx, &got); client.IgnoreNotFound(err) != nil {
				t.Fatal(err)
			}
			settle(t, r, a)
			if own := toolIntentsOf(t, a); len(own) != 1 || own[0].Data["intent.json"] != original.Data["intent.json"] {
				t.Fatalf("setup: the Agent did not get its own intent back: %+v", own)
			}
		})
	}
}

// Any holder of `update` can put the labels on an object; only the name says
// that the operator made it. Neither path may delete on the labels alone.
func TestLabelsAloneDoNotMakeAToolIntentToDelete(t *testing.T) {
	ns := newNamespace(t)
	r := newGatewayReconciler(suiteGatewayNamespace, suiteGatewayName)
	toolNeighbour(t, r, ns)
	a := mustCreateAgent(t, ns, "forged", func(a *assaydv1alpha1.Agent) {
		a.Spec.Tools = []assaydv1alpha1.ToolBinding{toolBindingOf("mcp", "", "not-created", "echo")}
	})
	settle(t, r, a)
	var victims []*corev1.ConfigMap
	for name, rev := range map[string]string{
		"victim":            "0123456789",
		"victim-unlabelled": "",
		controller.ToolMaterialName("someone", ns, "0123456789"): "0123456789",
		controller.ToolMaterialName(a.Name, ns, "9876543210"):    "0123456789",
		controller.ToolMaterialName(a.Name, ns, ""):              "",
	} {
		labels := map[string]string{controller.MaterialAgentUIDLabel: string(a.UID), controller.ToolMaterialLabel: "true"}
		if rev != "" {
			labels[controller.MaterialRevisionLabel] = rev
		}
		victims = append(victims, putBack(t, corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: runNS(ns), Labels: labels}}))
	}
	own := controller.ToolMaterialName(a.Name, ns, "0123456789")
	putBack(t, corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: own, Namespace: runNS(ns), Labels: map[string]string{
		controller.MaterialAgentUIDLabel: string(a.UID), controller.ToolMaterialLabel: "true", controller.MaterialRevisionLabel: "0123456789"}}})
	remaining := func() (names []string) {
		for _, cm := range toolIntentsOf(t, a) {
			names = append(names, cm.Name)
		}
		return names
	}
	check := func(when string) {
		t.Helper()
		names := remaining()
		for _, v := range victims {
			if !slices.Contains(names, v.Name) {
				t.Errorf("%s deleted %s, which the operator did not make", when, v.Name)
			}
		}
		if slices.Contains(names, own) {
			t.Errorf("%s kept %s, an intent of a revision that is gone", when, own)
		}
	}
	settle(t, r, a)
	markAvailable(t, ns, controller.WorkloadName(a.Name, revisionOf(t, ns, a.Spec)), 1)
	settle(t, r, a)
	check("collecting old revisions")
	deleteToTheEnd(t, r, a)
	check("the teardown")
}

// An Agent that v0.9.0 left serving without its tools: they come back while the
// spec is the revision that was refused. An edited one gets them back with its
// new revision, not before (design 30 A3.3).
func TestAnAgentServingWithoutItsToolsRecovers(t *testing.T) {
	for name, edited := range map[string]bool{"stuck": false, "stuck-edited": true} {
		t.Run(name, func(t *testing.T) {
			twoShapes(t, name, func(t *testing.T, a *assaydv1alpha1.Agent, r *controller.AgentReconciler, first, second string) {
				ctx := context.Background()
				toolNeighbour(t, r, a.Namespace)
				intents := toolIntentsOf(t, a)
				if len(intents) != 1 {
					t.Fatalf("setup: %d tool intents, want 1", len(intents))
				}
				deleteToTheEnd(t, r, a)
				// The extra label stands in for an operator that takes nothing over.
				intents[0].Labels["example.com/refused"] = "yes"
				left := putBack(t, intents[0])
				a = createAgain(t, a)
				promote(t, r, a)
				acceptRoute(t, a.Namespace, a.Name)
				passesWithReports(t, r, a, 3, first, second)
				condIs(t, a, assaydv1alpha1.CondToolPolicyApplied, metav1.ConditionFalse, controller.ReasonToolPolicyUnverifiable)

				if edited {
					mustEdit(t, a, func(a *assaydv1alpha1.Agent) { a.Spec.Runtime.Image = otherImage(a.Spec.Runtime.Image) })
					settle(t, r, a)
				}
				delete(left.Labels, "example.com/refused")
				if err := k8s.Update(ctx, left); err != nil {
					t.Fatal(err)
				}
				passesWithReports(t, r, a, 4, first, second)
				if edited {
					condIs(t, a, assaydv1alpha1.CondToolPolicyApplied, metav1.ConditionFalse, controller.ReasonToolPolicyUnverifiable)
					promoteCandidate(t, r, a)
					passesWithReports(t, r, a, 4, first, second)
				}
				condIs(t, a, assaydv1alpha1.CondToolPolicyApplied, metav1.ConditionTrue, controller.ReasonToolBindingComplete)
				for _, b := range a.Spec.Tools {
					wantServes(t, "recovered", a, b.HostPrefix, b.BackendRef.Name+": "+b.AllowedTools[0])
				}
			})
		})
	}
}

func otherImage(image string) string {
	return image[:strings.Index(image, "@sha256:")] + "@sha256:" + strings.Repeat("e", 64)
}

// failIntentWrites fails, as chosen, every update and delete of a tool intent or
// every list of Agents. No two errors read the same, as with a webhook that puts
// a request ID in each.
type failIntentWrites struct {
	client.Client
	on, lists bool
	calls     int
}

func (f *failIntentWrites) refuse() error {
	f.calls++
	return fmt.Errorf("refused by the test, request %d", f.calls)
}

func (f *failIntentWrites) List(ctx context.Context, l client.ObjectList, opts ...client.ListOption) error {
	if _, ok := l.(*assaydv1alpha1.AgentList); ok && f.lists {
		return f.refuse()
	}
	return f.Client.List(ctx, l, opts...)
}

func (f *failIntentWrites) fails(o client.Object) bool {
	_, ok := o.(*corev1.ConfigMap)
	return ok && f.on && o.GetLabels()[controller.ToolMaterialLabel] == "true"
}

func (f *failIntentWrites) Update(ctx context.Context, o client.Object, opts ...client.UpdateOption) error {
	if f.fails(o) {
		return f.refuse()
	}
	return f.Client.Update(ctx, o, opts...)
}

func (f *failIntentWrites) Delete(ctx context.Context, o client.Object, opts ...client.DeleteOption) error {
	if f.fails(o) {
		return f.refuse()
	}
	return f.Client.Delete(ctx, o, opts...)
}

// Neither a takeover nor a teardown that failed may read as done: the first
// would hide why the tools stay away, the second is #394 again.
func TestAToolIntentWriteThatFailsIsTriedAgain(t *testing.T) {
	ns := newNamespace(t)
	r := newGatewayReconciler(suiteGatewayNamespace, suiteGatewayName)
	writes := &failIntentWrites{Client: r.Client}
	r.Client = writes
	toolNeighbour(t, r, ns)
	a := mustCreateAgent(t, ns, "retried", func(a *assaydv1alpha1.Agent) {
		a.Spec.Tools = []assaydv1alpha1.ToolBinding{toolBindingOf("mcp", "", "not-created", "echo")}
	})
	digest := settle(t, r, a).Status.CandidateRevisionDigest
	left := toolIntentsOf(t, a)[0]
	deleteToTheEnd(t, r, a)
	putBack(t, left)

	a = createAgain(t, a)
	for what, failing := range map[string]*bool{"the update": &writes.on, "the list of Agents": &writes.lists} {
		*failing = true
		if settle(t, r, a).Status.ToolIntentChecksums[digest] != "" {
			t.Fatalf("the intent is recorded although %s failed", what)
		}
		before := liveAgent(t, a)
		calls := writes.calls
		res, err := r.Reconcile(context.Background(), ctrl.Request{NamespacedName: client.ObjectKeyFromObject(a)})
		if err != nil || res.RequeueAfter <= 0 || res.RequeueAfter > controller.RefusedServiceRecheck {
			t.Errorf("nothing watches the ConfigMap, and after %s failed the pass is repeated after %s (%v)", what, res.RequeueAfter, err)
		}
		if writes.calls == calls {
			t.Fatalf("setup: %s was not tried again", what)
		}
		after := liveAgent(t, a)
		if after.ResourceVersion != before.ResourceVersion {
			t.Errorf("an error text that varies wrote the status again after %s failed, which starts another pass at once", what)
		}
		if msg := toolReport(t, after); !strings.Contains(msg, left.Name) || strings.Contains(msg, "refused by the test") {
			t.Errorf("after %s failed the condition should name %s and not quote the error: %s", what, left.Name, msg)
		}
		*failing = false
	}
	if settle(t, r, a).Status.ToolIntentChecksums[digest] == "" {
		t.Fatalf("the intent is not recorded once the write succeeds: %s", toolReport(t, a))
	}

	writes.on = true
	if err := k8s.Delete(context.Background(), liveAgent(t, a)); err != nil {
		t.Fatal(err)
	}
	failed := false
	for range 6 {
		failed = reconcileErr(t, r, a) != nil || failed
		releaseWorkload(t, ns, controller.WorkloadName(a.Name, digest[:10]))
	}
	if !failed {
		t.Error("the teardown did not report the delete that failed")
	}
	if got := liveAgent(t, a); len(got.Finalizers) == 0 {
		t.Error("the finalizer went although the tool intent is still there")
	}
	writes.on = false
	reconcileOnce(t, r, a)
	if n := len(toolIntentsOf(t, a)); n != 0 {
		t.Errorf("%d tool intents remain after the delete succeeds", n)
	}
}

// The recheck of a refused tool intent must not put off a sooner retry: here the
// withdrawal that a disabled Gateway asks for, whose objects nothing watches.
func TestARefusedToolIntentDoesNotDelayAWithdrawal(t *testing.T) {
	twoShapes(t, "refused-withdraw", func(t *testing.T, a *assaydv1alpha1.Agent, r *controller.AgentReconciler, _, _ string) {
		intent := toolIntentsOf(t, a)[0]
		intent.Labels["example.com/refused"] = "yes"
		if err := k8s.Update(context.Background(), &intent); err != nil {
			t.Fatal(err)
		}
		r.Gateway = controller.GatewayConfig{}
		res, err := r.Reconcile(context.Background(), ctrl.Request{NamespacedName: client.ObjectKeyFromObject(a)})
		if err != nil {
			t.Fatal(err)
		}
		if res.RequeueAfter == 0 || res.RequeueAfter > 5*time.Second {
			t.Errorf("the withdrawal is unfinished and the pass is repeated after %s", res.RequeueAfter)
		}
	})
}
