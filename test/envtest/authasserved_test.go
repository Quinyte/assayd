// SPDX-FileCopyrightText: 2026 Quinyte
// SPDX-License-Identifier: Apache-2.0

package envtest

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"sigs.k8s.io/controller-runtime/pkg/client"
	gatewayv1 "sigs.k8s.io/gateway-api/apis/v1"

	assaydv1alpha1 "github.com/Quinyte/assayd/api/v1alpha1"
	"github.com/Quinyte/assayd/internal/compiler"
	"github.com/Quinyte/assayd/internal/controller"
	"github.com/Quinyte/assayd/internal/revision"
)

// Design 34's envtest rows (its §5, E1 to E7), and issue #365's.
//
// Each subject is an Agent driven to `Served` under `apikey` and read Ready
// before anything is changed, so a report below is caused by the change. The
// change is made with the suite's admin client: in a cluster with the chart,
// admission leaves it to the operator's own identity (design 34 §1).

const (
	notAsServed = "AuthPolicyNotAsServed"
	foreign     = "ForeignTrafficPolicy"

	// The two ways out of the new report, and the two of ForeignTrafficPolicy.
	saysDelete        = "Delete the object: the operator then writes its own"
	saysKeep          = "Do not delete the object on its own"
	foreignSaysDelete = "delete it: the operator then writes this Agent's own policy there"
	foreignSaysKeep   = "Do not delete it on its own"
	// Both say it of a delete: a pass that stops earlier writes nothing back.
	fixOthersFirst = "Only a pass that reaches the -auth step writes it, so fix any other failure " +
		"this Agent reports before deleting anything"
)

// notAsServedOn are the four conditions a report is on.
var notAsServedOn = []struct {
	typ    assaydv1alpha1.ConditionType
	status metav1.ConditionStatus
}{
	{assaydv1alpha1.CondPolicyApplyIncomplete, metav1.ConditionTrue},
	{assaydv1alpha1.CondGovernanceSkipped, metav1.ConditionTrue},
	{assaydv1alpha1.CondReady, metav1.ConditionFalse},
	{assaydv1alpha1.CondDegraded, metav1.ConditionTrue},
}

func unlabelled(_ *testing.T, p *unstructured.Unstructured) {
	l := p.GetLabels()
	delete(l, compiler.LabelAgentUID)
	p.SetLabels(l)
}

func repointed(t *testing.T, p *unstructured.Unstructured) {
	t.Helper()
	refs, _, err := unstructured.NestedSlice(p.Object, "spec", "targetRefs")
	if err != nil || len(refs) != 1 {
		t.Fatalf("the served policy's targetRefs are %v (%v), want one", refs, err)
	}
	refs[0].(map[string]any)["name"] = "nothing-here"
	if err := unstructured.SetNestedSlice(p.Object, refs, "spec", "targetRefs"); err != nil {
		t.Fatal(err)
	}
}

// withoutTraffic leaves a policy the API server accepts and that authenticates
// nobody: `spec.traffic` goes and an unrelated `backend` setting stands in.
func withoutTraffic(t *testing.T, p *unstructured.Unstructured) {
	t.Helper()
	unstructured.RemoveNestedField(p.Object, "spec", "traffic")
	if err := unstructured.SetNestedField(p.Object,
		map[string]any{"tcp": map[string]any{"connectTimeout": "5s"}}, "spec", "backend"); err != nil {
		t.Fatal(err)
	}
}

func changePolicy(t *testing.T, a *assaydv1alpha1.Agent, edits ...func(*testing.T, *unstructured.Unstructured)) {
	t.Helper()
	p := policyExists(t, runNS(a.Namespace), policyNameOf(a))
	if p == nil {
		t.Fatalf("%s has no -auth policy to change", a.Name)
	}
	for _, edit := range edits {
		edit(t, p)
	}
	if err := k8s.Update(context.Background(), p); err != nil {
		t.Fatalf("change the policy: %v", err)
	}
}

// servedByAnOlderRender makes a the Agent an operator upgrade leaves: its
// policy and the digest status.auth records agree with each other, and this
// build renders neither. The object is accepted at its new generation, so
// nothing but the render separates it from a healthy one.
func servedByAnOlderRender(t *testing.T, a *assaydv1alpha1.Agent) {
	t.Helper()
	changePolicy(t, a, func(t *testing.T, p *unstructured.Unstructured) {
		if err := unstructured.SetNestedStringSlice(p.Object, []string{`apiKey.group == "older-render"`},
			"spec", "traffic", "authorization", "policy", "matchExpressions"); err != nil {
			t.Fatal(err)
		}
	})
	acceptPolicy(t, a.Namespace, a.Name)
	digest, err := compiler.Digest(policyExists(t, runNS(a.Namespace), policyNameOf(a)))
	if err != nil {
		t.Fatal(err)
	}
	recordServedDigest(t, a, digest)
}

func recordServedDigest(t *testing.T, a *assaydv1alpha1.Agent, digest string) {
	t.Helper()
	live := liveAgent(t, a)
	live.Status.Auth.AppliedDigest = digest
	if err := k8s.Status().Update(context.Background(), live); err != nil {
		t.Fatalf("record the served digest: %v", err)
	}
}

// readsNotAsServed asserts the report on all four conditions, each naming the
// object, saying what it may mean, and giving wantAdvice and not the other way
// out.
func readsNotAsServed(t *testing.T, a *assaydv1alpha1.Agent, wantAdvice string) {
	t.Helper()
	other := saysDelete
	if wantAdvice == saysDelete {
		other = saysKeep
	}
	for _, on := range notAsServedOn {
		c := condIs(t, a, on.typ, on.status, notAsServed)
		mustContain(t, c, string(on.typ), runNS(a.Namespace)+"/"+policyNameOf(a),
			"may be open without authentication", "The route is not withdrawn", wantAdvice)
		mustNotContain(t, c, string(on.typ), other)
		if says := strings.Contains(c.Message, fixOthersFirst); says != (wantAdvice == saysDelete) {
			t.Errorf("%s says to fix other failures first: %v, beside %q", on.typ, says, wantAdvice)
		}
	}
	if !routePublished(t, a.Namespace, a.Name) {
		t.Error("the report withdrew the route; design 34 reports and withdraws nothing")
	}
}

// readsNothing asserts that no condition of a names the new reason, in its
// reason or beside another in its message.
func readsNothing(t *testing.T, a *assaydv1alpha1.Agent) {
	t.Helper()
	for _, c := range liveAgent(t, a).Status.Conditions {
		if c.Reason == notAsServed || strings.Contains(c.Message, notAsServed) ||
			strings.Contains(c.Message, "is not the policy status.auth records as served") {
			t.Errorf("%s reports %s: %+v", c.Type, notAsServed, c)
		}
	}
}

// E1. Each of design 34 §1's unreported rows. The object is left exactly as it
// was found: its resourceVersion does not move over three passes.
//
// Mutations: return early when the UID label is missing; compare only
// spec.targetRefs; empty the route's backendRefs; write over the object. Each
// must fail here.
func TestAServedPolicyThatIsNotTheOneServedIsReported(t *testing.T) {
	for _, tc := range []struct {
		name, agent, advice string
		change              func(*testing.T, *assaydv1alpha1.Agent)
	}{
		{"the label removed and the target moved", "nasrepoint", saysDelete,
			func(t *testing.T, a *assaydv1alpha1.Agent) { changePolicy(t, a, unlabelled, repointed) }},
		{"the label removed and traffic removed", "nastraffic", saysDelete,
			func(t *testing.T, a *assaydv1alpha1.Agent) { changePolicy(t, a, unlabelled, withoutTraffic) }},
		{"changed with its label kept, after an upgrade", "nasupgrade", saysKeep,
			func(t *testing.T, a *assaydv1alpha1.Agent) {
				servedByAnOlderRender(t, a)
				changePolicy(t, a, withoutTraffic)
			}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a, r, _ := healthyServedAPIKeyAgent(t, tc.agent)
			before := servingRoute(t, a.Namespace, a.Name)
			tc.change(t, a)
			rv := policyResourceVersion(t, a)
			for i := 0; i < 3; i++ {
				reconcileOnce(t, r, a)
				readsNotAsServed(t, a, tc.advice)
			}
			if got := policyResourceVersion(t, a); got != rv {
				t.Errorf("the object was written: resourceVersion %s, was %s", got, rv)
			}
			after := servingRoute(t, a.Namespace, a.Name)
			if got, want := after.Spec.Rules[0].BackendRefs[0].Name, before.Spec.Rules[0].BackendRefs[0].Name; got != want {
				t.Errorf("the route's backend moved from %s to %s", want, got)
			}
			if got := phaseOf(t, a); got != assaydv1alpha1.PhaseDegraded {
				t.Errorf("status.phase is %s, want Degraded", got)
			}
		})
	}
}

// E2. ForeignTrafficPolicy already names an unlabelled object that still
// targets the route, so that object is not reported a second time. One that
// has stopped targeting it leads a different policy that does.
//
// Mutations: drop the "already named" test; put the new reason after
// ForeignTrafficPolicy in incompleteOrder.
func TestAPolicyAlreadyNamedForeignIsNotReportedTwice(t *testing.T) {
	t.Run("the object itself still targets the route", func(t *testing.T) {
		a, r, _ := healthyServedAPIKeyAgent(t, "nasforeign")
		changePolicy(t, a, unlabelled)
		reconcileOnce(t, r, a)
		for _, on := range notAsServedOn {
			condIs(t, a, on.typ, on.status, foreign)
		}
		readsNothing(t, a)
	})
	t.Run("another policy targets the route", func(t *testing.T) {
		a, r, _ := healthyServedAPIKeyAgent(t, "nasbeside")
		plantForeign(t, a)
		changePolicy(t, a, unlabelled, repointed)
		for i := 0; i < 2; i++ {
			reconcileOnce(t, r, a)
			readsNotAsServed(t, a, saysDelete)
		}
		for _, typ := range []assaydv1alpha1.ConditionType{assaydv1alpha1.CondPolicyApplyIncomplete,
			assaydv1alpha1.CondGovernanceSkipped} {
			c := condition(liveAgent(t, a), typ)
			mustContain(t, c, string(typ), foreign, runNS(a.Namespace)+"/intruder")
			if n := strings.Count(c.Message, foreign+":"); n != 1 {
				t.Errorf("%s names %s %d times, want once: %s", typ, foreign, n, c.Message)
			}
		}
	})
	// A Gateway-level policy is named beside the report, which it does not
	// displace from GovernanceSkipped.
	t.Run("a Gateway-level policy widens it", func(t *testing.T) {
		a, r, _ := healthyServedAPIKeyAgent(t, "nasabove")
		key := gatewayPolicy(t, "gw-"+a.Name, map[string]any{
			"targetRefs": onGateway(suiteGatewayName, ""), "traffic": apiKeyTraffic(t, a)})
		changePolicy(t, a, unlabelled, repointed)
		reconcileOnce(t, r, a)
		readsNotAsServed(t, a, saysDelete)
		for _, typ := range []assaydv1alpha1.ConditionType{assaydv1alpha1.CondPolicyApplyIncomplete,
			assaydv1alpha1.CondGovernanceSkipped} {
			mustContain(t, condition(liveAgent(t, a), typ), string(typ), "GatewayAuthPolicy", key.String())
		}
	})
	t.Run("the Gateway-level policies cannot be listed", func(t *testing.T) {
		a, r, _ := healthyServedAPIKeyAgent(t, "nasunlisted")
		changePolicy(t, a, unlabelled, repointed)
		r.Reader = policiesUnlistable{Reader: k8s}
		reconcileOnce(t, r, a)
		readsNotAsServed(t, a, saysDelete)
		mustContain(t, condition(liveAgent(t, a), assaydv1alpha1.CondGovernanceSkipped), "GovernanceSkipped",
			"GatewayAuthPolicy", "could not be listed")
	})
}

// E3. A changed object that keeps its label, under a digest this build
// renders, is put back in the same pass, and the pass says nothing.
//
// Mutation: compare before re-asserting.
func TestAChangeThatIsPutBackIsNotReported(t *testing.T) {
	a, r, _ := healthyServedAPIKeyAgent(t, "nasputback")
	changePolicy(t, a, repointed)
	reconcileOnce(t, r, a)
	assertGolden(t, a)
	readsNothing(t, a)
}

// E4. Where this build renders the recorded digest, the message says to delete
// the object, and doing so works: AuthPolicyMissing, then Ready again, only
// after the 401 the Lock attributes.
//
// Mutation: skip the Lock of a missing policy while the report stands.
func TestDeletingTheObjectIsTheWayOutWhereItsDigestIsRendered(t *testing.T) {
	a, r, stub := healthyServedAPIKeyAgent(t, "nasdelete")
	// The attribution waits on a recorded card digest (design 03 §3.3.3).
	recordCard(t, a)
	changePolicy(t, a, unlabelled, repointed)
	reconcileOnce(t, r, a)
	readsNotAsServed(t, a, saysDelete)

	stub.hold(a.Name, true)
	deletePolicy(t, a)
	reconcileOnce(t, r, a)
	condIs(t, a, assaydv1alpha1.CondPolicyApplyIncomplete, metav1.ConditionTrue, "AuthPolicyMissing")
	condIs(t, a, assaydv1alpha1.CondGovernanceSkipped, metav1.ConditionTrue, "AuthPolicyMissing")
	readsNothing(t, a)
	acceptPolicy(t, a.Namespace, a.Name)
	reconcileOnce(t, r, a)
	reconcileOnce(t, r, a)
	if tx := txOf(t, a); tx == nil || tx.Kind != "Lock" {
		t.Fatalf("the Lock ended with no 401 to attribute: status.auth=%+v", authOf(t, a))
	}
	condIs(t, a, assaydv1alpha1.CondReady, metav1.ConditionFalse, "AuthPolicyMissing")

	stub.hold(a.Name, false)
	for i := 0; i < 3; i++ {
		reconcileOnce(t, r, a)
	}
	condIs(t, a, assaydv1alpha1.CondReady, metav1.ConditionTrue, "Available")
	assertGolden(t, a)
	readsNothing(t, a)
}

// E5. Where this build does not render the recorded digest.
//
// Mutations: compare the object with this build's render instead of the
// recorded digest (the untouched row); give both cases one message; never
// clear; keep the report over an absent object.
func TestAnOlderRenderIsReportedOnlyWhenItWasChanged(t *testing.T) {
	t.Run("untouched reads nothing", func(t *testing.T) {
		a, r, _ := healthyServedAPIKeyAgent(t, "nasolder")
		servedByAnOlderRender(t, a)
		for i := 0; i < 2; i++ {
			reconcileOnce(t, r, a)
			readsNothing(t, a)
			condIs(t, a, assaydv1alpha1.CondReady, metav1.ConditionTrue, "Available")
		}
	})
	t.Run("changed is reported, and put back clears", func(t *testing.T) {
		a, r, _ := healthyServedAPIKeyAgent(t, "nasolderback")
		servedByAnOlderRender(t, a)
		served := policyExists(t, runNS(a.Namespace), policyNameOf(a))
		changePolicy(t, a, unlabelled, repointed)
		reconcileOnce(t, r, a)
		readsNotAsServed(t, a, saysKeep)
		mustContain(t, condition(liveAgent(t, a), assaydv1alpha1.CondPolicyApplyIncomplete), "the way out",
			"Delete the Agent, then this object, then create the Agent again", "outage")

		changePolicy(t, a, func(_ *testing.T, p *unstructured.Unstructured) {
			p.SetLabels(served.GetLabels())
			p.Object["spec"] = served.Object["spec"]
		})
		acceptPolicy(t, a.Namespace, a.Name)
		reconcileOnce(t, r, a)
		readsNothing(t, a)
		condIs(t, a, assaydv1alpha1.CondReady, metav1.ConditionTrue, "Available")
	})
	t.Run("turning the gateway off clears it", func(t *testing.T) {
		a, r, _ := healthyServedAPIKeyAgent(t, "nasoff")
		changePolicy(t, a, unlabelled, repointed)
		reconcileOnce(t, r, a)
		readsNotAsServed(t, a, saysDelete)
		r.Gateway.Enabled = false
		reconcileOnce(t, r, a)
		readsNothing(t, a)
	})
	t.Run("deleting it anyway leaves the Lock's reasons alone", func(t *testing.T) {
		a, r, _ := healthyServedAPIKeyAgent(t, "nasoldergone")
		servedByAnOlderRender(t, a)
		changePolicy(t, a, unlabelled, repointed)
		reconcileOnce(t, r, a)
		readsNotAsServed(t, a, saysKeep)
		deletePolicy(t, a)
		for i := 0; i < 2; i++ {
			_ = reconcileErr(t, r, a)
			readsNothing(t, a)
			// AuthPolicyMissing leads from the second pass on, naming the other.
			c := condition(liveAgent(t, a), assaydv1alpha1.CondPolicyApplyIncomplete)
			if c == nil || c.Status != metav1.ConditionTrue ||
				(c.Reason != "AuthPolicyMissing" && c.Reason != "AuthTargetUnrenderable") ||
				!strings.Contains(c.Reason+c.Message, "AuthTargetUnrenderable") {
				t.Errorf("pass %d: PolicyApplyIncomplete is %+v, want the Lock's reasons", i, c)
			}
		}
		// What the message warns of: nothing is written back.
		if policyExists(t, runNS(a.Namespace), policyNameOf(a)) != nil {
			t.Error("a policy was written back under a digest this build does not render; the advice is wrong")
		}
	})
	t.Run("the way out it names works", func(t *testing.T) {
		a, r, stub := healthyServedAPIKeyAgent(t, "nasolderanew")
		// Another Agent keeps the run namespace, which goes with its last one,
		// taking the object with it.
		reconcileOnce(t, r, mustCreateAgent(t, a.Namespace, "nasneighbour", nil))
		servedByAnOlderRender(t, a)
		changePolicy(t, a, unlabelled, repointed)
		reconcileOnce(t, r, a)
		readsNotAsServed(t, a, saysKeep)

		if err := k8s.Delete(context.Background(), a); err != nil {
			t.Fatal(err)
		}
		confirmWithdrawal(t, r, a)
		reconcileOnce(t, r, a)
		if !agentGone(t, a) {
			t.Fatal("the Agent's finalizer did not release")
		}
		// envtest runs no garbage collector to finish the drain's foreground
		// delete of the old Agent's Deployment.
		var old appsv1.Deployment
		key := client.ObjectKey{Namespace: runNS(a.Namespace), Name: controller.WorkloadName(a.Name, revision.MustHash(a.Spec))}
		if err := k8s.Get(context.Background(), key, &old); err != nil || old.DeletionTimestamp.IsZero() {
			t.Fatalf("the old Agent's Deployment was not being deleted (%v)", err)
		}
		old.SetFinalizers(nil)
		if err := k8s.Update(context.Background(), &old); err != nil {
			t.Fatal(err)
		}
		deletePolicy(t, a)
		again := mustCreateAgent(t, a.Namespace, a.Name, nil)
		promote(t, r, again)
		driveToServed(t, r, stub, again)
		acceptPolicy(t, again.Namespace, again.Name)
		reconcileOnce(t, r, again)
		condIs(t, again, assaydv1alpha1.CondReady, metav1.ConditionTrue, "Available")
		readsNothing(t, again)
	})
}

// routeUpdateForbidden refuses every route update, a write error that lasts.
type routeUpdateForbidden struct{ client.Client }

func (c *routeUpdateForbidden) Update(ctx context.Context, obj client.Object, opts ...client.UpdateOption) error {
	if _, ok := obj.(*gatewayv1.HTTPRoute); ok {
		return apierrors.NewForbidden(schema.GroupResource{Group: gatewayv1.GroupName, Resource: "httproutes"},
			obj.GetName(), errors.New("no grant"))
	}
	return c.Client.Update(ctx, obj, opts...)
}

// policyDeletedOnRead deletes a policy just before its nth read of it.
type policyDeletedOnRead struct {
	client.Client
	name      string
	on, reads int
}

func (c *policyDeletedOnRead) Get(ctx context.Context, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
	if u, ok := obj.(*unstructured.Unstructured); ok && u.GetKind() == "AgentgatewayPolicy" && key.Name == c.name {
		if c.reads++; c.reads == c.on {
			gone := u.DeepCopy()
			gone.SetName(key.Name)
			gone.SetNamespace(key.Namespace)
			if err := c.Delete(ctx, gone); err != nil {
				return err
			}
		}
	}
	return c.Client.Get(ctx, key, obj, opts...)
}

// policyUnreadable refuses every read of one policy by name.
type policyUnreadable struct{ client.Client }

func (c *policyUnreadable) Get(ctx context.Context, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
	if obj.GetObjectKind().GroupVersionKind().Kind == compiler.PolicyKind {
		return apierrors.NewForbidden(schema.GroupResource{Group: "agentgateway.dev",
			Resource: "agentgatewaypolicies"}, key.Name, errors.New("no read"))
	}
	return c.Client.Get(ctx, key, obj, opts...)
}

// driftRoute gives the next pass a route write to make.
func driftRoute(t *testing.T, a *assaydv1alpha1.Agent) {
	t.Helper()
	rt := servingRoute(t, a.Namespace, a.Name)
	rt.Spec.Hostnames = append(rt.Spec.Hostnames, "drifted.example.com")
	if err := k8s.Update(context.Background(), rt); err != nil {
		t.Fatalf("drift the route: %v", err)
	}
}

// keeps asserts the report on the two conditions a pass that compared nothing
// carries, with advice and not other, and Ready=False beside it.
func keeps(t *testing.T, a *assaydv1alpha1.Agent, advice, other string) {
	t.Helper()
	for _, typ := range []assaydv1alpha1.ConditionType{assaydv1alpha1.CondPolicyApplyIncomplete,
		assaydv1alpha1.CondGovernanceSkipped} {
		c := condIs(t, a, typ, metav1.ConditionTrue, notAsServed)
		mustContain(t, c, string(typ), runNS(a.Namespace)+"/"+policyNameOf(a), advice)
		mustNotContain(t, c, string(typ), other)
	}
	c := condition(liveAgent(t, a), assaydv1alpha1.CondReady)
	if c == nil || c.Status != metav1.ConditionFalse {
		t.Fatalf("Ready is %+v over a standing report, want False", c)
	}
	mustNotContain(t, c, "Ready", other)
}

// policyChangedOnWrite is an admission webhook, or a default in the installed
// CRD, that adds a field to every policy written.
type policyChangedOnWrite struct{ client.Client }

func (c *policyChangedOnWrite) change(obj client.Object) error {
	u, ok := obj.(*unstructured.Unstructured)
	if !ok || u.GetKind() != compiler.PolicyKind {
		return nil
	}
	return unstructured.SetNestedField(u.Object, "5s", "spec", "backend", "tcp", "connectTimeout")
}

func (c *policyChangedOnWrite) Create(ctx context.Context, obj client.Object, opts ...client.CreateOption) error {
	if err := c.change(obj); err != nil {
		return err
	}
	return c.Client.Create(ctx, obj, opts...)
}

func (c *policyChangedOnWrite) Update(ctx context.Context, obj client.Object, opts ...client.UpdateOption) error {
	if err := c.change(obj); err != nil {
		return err
	}
	return c.Client.Update(ctx, obj, opts...)
}

// An object that differs although the operator has just put its own back is
// changed as it is written, so the next one would be too. The report says to
// keep it, and a pass that compares nothing remembers that.
//
// Mutations: leave putBack unset; give a carried report the delete advice.
func TestAPolicyChangedAsItIsWrittenIsNotToBeDeleted(t *testing.T) {
	a, r, _ := healthyServedAPIKeyAgent(t, "nasonwrite")
	r.Client = &policyChangedOnWrite{Client: k8s}
	changePolicy(t, a, withoutTraffic)
	reconcileOnce(t, r, a)
	rv := policyResourceVersion(t, a)
	const cause = "something changes what it writes"
	for i := 0; i < 2; i++ {
		reconcileOnce(t, r, a)
		readsNotAsServed(t, a, saysKeep)
		mustContain(t, condIs(t, a, assaydv1alpha1.CondReady, metav1.ConditionFalse, notAsServed), "Ready",
			cause, "the next one would likely be changed too")
		mustNotContain(t, condIs(t, a, assaydv1alpha1.CondReady, metav1.ConditionFalse, notAsServed), "Ready",
			"neither changes nor deletes the object")
	}
	if got := policyResourceVersion(t, a); got != rv {
		t.Errorf("every pass writes the object: resourceVersion %s, was %s", got, rv)
	}

	// A pass that compares nothing keeps the report. A pass under a refused pin
	// compares again (design 38 §2), and says the same.
	r.Client = &policyUnreadable{Client: k8s}
	if err := reconcileErr(t, r, a); err == nil {
		t.Fatal("the injected refusal did not reach the caller")
	}
	keeps(t, a, saysKeep, saysDelete)
	mustEdit(t, a, func(x *assaydv1alpha1.Agent) {
		x.Spec.Release = &assaydv1alpha1.ReleaseSpec{TargetRevisionDigest: strings.Repeat("c", 64)}
	})
	r.Client = &policyChangedOnWrite{Client: k8s}
	for i := 0; i < 2; i++ {
		reconcileOnce(t, r, a)
		keeps(t, a, saysKeep, saysDelete)
		mustContain(t, condIs(t, a, assaydv1alpha1.CondPolicyApplyIncomplete, metav1.ConditionTrue, notAsServed),
			"PolicyApplyIncomplete", cause)
	}
	mustEdit(t, a, func(x *assaydv1alpha1.Agent) { x.Spec.Release = nil })

	// What it says is true: stopping the change clears it, and a delete while
	// the change goes on does not.
	r.Client = k8s
	acceptPolicy(t, a.Namespace, a.Name)
	reconcileOnce(t, r, a)
	acceptPolicy(t, a.Namespace, a.Name)
	reconcileOnce(t, r, a)
	readsNothing(t, a)
	// The recorded card lets the Lock credit an anonymous 401, so nothing but the
	// change stops it.
	recordCard(t, a)
	r.Client = &policyChangedOnWrite{Client: k8s}
	deletePolicy(t, a)
	for i := 0; i < 6; i++ {
		_ = reconcileErr(t, r, a)
		if policyExists(t, runNS(a.Namespace), policyNameOf(a)) != nil {
			acceptPolicy(t, a.Namespace, a.Name)
		}
	}
	if c := condition(liveAgent(t, a), assaydv1alpha1.CondReady); c == nil || c.Status != metav1.ConditionFalse ||
		!strings.Contains(c.Message, "a write it made did not keep") {
		t.Errorf("a delete was a way out after all; the message says it is not: %+v", c)
	}
}

// runElsewhere edits an Agent from runtime to external, which keeps the route it
// published.
func runElsewhere(t *testing.T, a *assaydv1alpha1.Agent) {
	t.Helper()
	mustEdit(t, a, func(x *assaydv1alpha1.Agent) {
		x.Spec.Runtime, x.Spec.Expose = nil, nil
		x.Spec.External = &assaydv1alpha1.ExternalAgent{Endpoint: "https://a.example.com"}
	})
}

// E6. A pass that cannot finish keeps the report, and Ready=False with it, and
// gives the advice that is true on that pass.
//
// Mutations: report only when the pass succeeds; leave the reason out of
// carriedReason's and seedStoredAbove's set, or out of the lost-race list in
// phaseGatewayStatus; carry the stored message instead of rebuilding it.
func TestAPassThatCannotFinishKeepsTheReport(t *testing.T) {
	base := func(r *controller.AgentReconciler) client.Reader {
		if r.Reader != nil {
			return r.Reader
		}
		return k8s
	}
	unfinished := map[string]struct {
		arrange func(*testing.T, *assaydv1alpha1.Agent, *controller.AgentReconciler)
		// check reads the error the pass returned, and proves the pass took
		// the path the row is named for.
		check func(*testing.T, *assaydv1alpha1.Agent, error)
	}{
		"a race lost before the object is read": {
			func(_ *testing.T, _ *assaydv1alpha1.Agent, r *controller.AgentReconciler) {
				r.Reader = staleAgentReader{Reader: base(r)}
			},
			func(t *testing.T, _ *assaydv1alpha1.Agent, err error) {
				if err == nil {
					t.Fatal("the injected race did not reach the caller")
				}
			}},
		"a race lost after it": {
			func(t *testing.T, a *assaydv1alpha1.Agent, r *controller.AgentReconciler) {
				driftRoute(t, a)
				r.Client = &routeUpdateConflict{Client: k8s}
			},
			func(t *testing.T, _ *assaydv1alpha1.Agent, err error) {
				if !apierrors.IsConflict(err) {
					t.Fatalf("the injected race did not reach the caller: %v", err)
				}
			}},
		"a route write that is refused": {
			func(t *testing.T, a *assaydv1alpha1.Agent, r *controller.AgentReconciler) {
				driftRoute(t, a)
				r.Client = &routeUpdateForbidden{Client: k8s}
			},
			func(t *testing.T, a *assaydv1alpha1.Agent, err error) {
				if !apierrors.IsForbidden(err) {
					t.Fatalf("the injected refusal did not reach the caller: %v", err)
				}
				mustContain(t, condition(liveAgent(t, a), assaydv1alpha1.CondPolicyApplyIncomplete),
					"PolicyApplyIncomplete", "no grant")
			}},
		"a policy that cannot be read": {
			func(_ *testing.T, _ *assaydv1alpha1.Agent, r *controller.AgentReconciler) {
				r.Client = &policyUnreadable{Client: k8s}
			},
			func(t *testing.T, a *assaydv1alpha1.Agent, err error) {
				if !apierrors.IsForbidden(err) {
					t.Fatalf("the injected refusal did not reach the caller: %v", err)
				}
				mustContain(t, condition(liveAgent(t, a), assaydv1alpha1.CondPolicyApplyIncomplete),
					"PolicyApplyIncomplete", "the latest pass could not", "no read")
			}},
		"an environment source that does not resolve": {
			func(t *testing.T, a *assaydv1alpha1.Agent, _ *controller.AgentReconciler) {
				mustEdit(t, a, func(x *assaydv1alpha1.Agent) {
					x.Spec.Runtime.EnvFrom = []corev1.EnvFromSource{{ConfigMapRef: &corev1.ConfigMapEnvSource{
						LocalObjectReference: corev1.LocalObjectReference{Name: "not-there"}}}}
				})
			},
			func(t *testing.T, a *assaydv1alpha1.Agent, err error) {
				if err != nil {
					t.Fatal(err)
				}
				if condition(liveAgent(t, a), assaydv1alpha1.CondEnvSourceUnresolved) == nil {
					t.Fatal("the pass did not take the early return this row is about")
				}
			}},
		// A refused pin finishes the gateway step (design 38 §2), so this pass
		// compares again. The report leads Degraded, with the refusal beside it.
		"a release pin that does not resolve": {
			func(t *testing.T, a *assaydv1alpha1.Agent, _ *controller.AgentReconciler) {
				mustEdit(t, a, func(x *assaydv1alpha1.Agent) {
					x.Spec.Release = &assaydv1alpha1.ReleaseSpec{TargetRevisionDigest: strings.Repeat("c", 64)}
				})
			},
			func(t *testing.T, a *assaydv1alpha1.Agent, err error) {
				if err != nil {
					t.Fatal(err)
				}
				mustContain(t, condIs(t, a, assaydv1alpha1.CondDegraded, metav1.ConditionTrue, notAsServed),
					"Degraded", "ReleasePinUnresolvable: ")
				condIs(t, a, assaydv1alpha1.CondReady, metav1.ConditionFalse, notAsServed)
			}},
		"an Agent edited to run elsewhere": {
			func(t *testing.T, a *assaydv1alpha1.Agent, _ *controller.AgentReconciler) {
				runElsewhere(t, a)
			},
			func(t *testing.T, a *assaydv1alpha1.Agent, err error) {
				if err != nil {
					t.Fatal(err)
				}
				condIs(t, a, assaydv1alpha1.CondReady, metav1.ConditionFalse, "ExternalRegistrationUnimplemented")
			}},
		"a race lost beside a compile failure": {
			func(t *testing.T, a *assaydv1alpha1.Agent, r *controller.AgentReconciler) {
				mustEdit(t, a, func(x *assaydv1alpha1.Agent) {
					x.Spec.Expose = &assaydv1alpha1.ExposeSpec{A2A: &assaydv1alpha1.ExposeProtocol{Auth: "none"}}
				})
				driftRoute(t, a)
				r.Client = &routeUpdateConflict{Client: k8s}
			},
			func(t *testing.T, a *assaydv1alpha1.Agent, err error) {
				if !apierrors.IsConflict(err) {
					t.Fatalf("the injected race did not reach the caller: %v", err)
				}
				condIs(t, a, assaydv1alpha1.CondPolicyCompileFailed, metav1.ConditionTrue, "AuthTransitionNotBuilt")
			}},
		"a run namespace it may not use": {
			func(_ *testing.T, _ *assaydv1alpha1.Agent, r *controller.AgentReconciler) {
				r.LabelAuthorityPresent = func(context.Context) (bool, error) { return false, nil }
			},
			func(t *testing.T, a *assaydv1alpha1.Agent, err error) {
				if err != nil {
					t.Fatal(err)
				}
				condIs(t, a, assaydv1alpha1.CondRunNamespaceUnavailable, metav1.ConditionTrue, "LabelAuthorityAbsent")
			}},
	}
	// keeps asserts the report on the two conditions that carry it, and Ready
	// withheld whatever leads it: an early return leads with its own cause.
	names := map[string]string{
		"a race lost before the object is read":       "nasraceone",
		"a race lost after it":                        "nasracetwo",
		"a route write that is refused":               "nasrefused",
		"a policy that cannot be read":                "nasunread",
		"an environment source that does not resolve": "nasenv",
		"a run namespace it may not use":              "nasrunns",
		"a release pin that does not resolve":         "naspin",
		"an Agent edited to run elsewhere":            "nasexternal",
		"a race lost beside a compile failure":        "nascompile",
	}
	for name, u := range unfinished {
		t.Run(name, func(t *testing.T) {
			a, r, _ := healthyServedAPIKeyAgent(t, names[name])
			changePolicy(t, a, unlabelled, repointed)
			reconcileOnce(t, r, a)
			readsNotAsServed(t, a, saysDelete)
			at := transitionedAt(t, a, assaydv1alpha1.CondPolicyApplyIncomplete)

			u.arrange(t, a, r)
			// No later pass writes a policy for an external Agent, whatever this
			// build renders.
			advice, other := saysDelete, saysKeep
			if liveAgent(t, a).Spec.External != nil {
				advice, other = saysKeep, saysDelete
			}
			var lens []int
			for i := 0; i < 3; i++ {
				u.check(t, a, reconcileErr(t, r, a))
				keeps(t, a, advice, other)
				sameTransition(t, a, assaydv1alpha1.CondPolicyApplyIncomplete, at)
				lens = append(lens, len(withoutDigits(
					condition(liveAgent(t, a), assaydv1alpha1.CondPolicyApplyIncomplete).Message)))
			}
			if lens[1] != lens[2] {
				t.Errorf("the kept message grew from %d to %d bytes between two passes", lens[1], lens[2])
			}

			// An operator upgrade between two passes: the digest on record is
			// no longer one this build renders, and the advice turns round.
			recordServedDigest(t, a, "sha256:"+strings.Repeat("0", 64))
			u.check(t, a, reconcileErr(t, r, a))
			keeps(t, a, saysKeep, saysDelete)
		})
	}

	t.Run("what an external Agent is told is true", func(t *testing.T) {
		a, r, _ := healthyServedAPIKeyAgent(t, "nasexternaldel")
		changePolicy(t, a, unlabelled, repointed)
		reconcileOnce(t, r, a)
		runElsewhere(t, a)
		reconcileOnce(t, r, a)
		mustContain(t, condIs(t, a, assaydv1alpha1.CondPolicyApplyIncomplete, metav1.ConditionTrue, notAsServed),
			"PolicyApplyIncomplete", "no policy for an external Agent",
			"Delete the Agent, then this object, then create the Agent again")
		deletePolicy(t, a)
		for i := 0; i < 3; i++ {
			reconcileOnce(t, r, a)
		}
		if policyExists(t, runNS(a.Namespace), policyNameOf(a)) != nil {
			t.Error("a policy was written back for an external Agent; the advice is wrong")
		}
	})
	t.Run("a pin, then the gateway turned off", func(t *testing.T) {
		a, r, _ := healthyServedAPIKeyAgent(t, "naspinoff")
		changePolicy(t, a, unlabelled, repointed)
		reconcileOnce(t, r, a)
		mustEdit(t, a, func(x *assaydv1alpha1.Agent) {
			x.Spec.Release = &assaydv1alpha1.ReleaseSpec{TargetRevisionDigest: strings.Repeat("c", 64)}
		})
		reconcileOnce(t, r, a)
		r.Gateway.Enabled = false
		for i := 0; i < 2; i++ {
			reconcileOnce(t, r, a)
			condIs(t, a, assaydv1alpha1.CondReady, metav1.ConditionTrue, "Available")
			condIs(t, a, assaydv1alpha1.CondDegraded, metav1.ConditionTrue, "ReleasePinUnresolvable")
			readsNothing(t, a)
		}
		// With the gateway on again the pass compares again, the pin still refused.
		r.Gateway.Enabled = true
		reconcileOnce(t, r, a)
		readsNotAsServed(t, a, saysDelete)
	})
	// With the gateway off nothing writes a policy back, so neither early return
	// may carry advice to delete one.
	//
	// Mutation: drop the gateway check of seedNotAsServed or of seedForeign.
	for name, stop := range map[string]func(*testing.T, *assaydv1alpha1.Agent){
		"offenv": func(t *testing.T, a *assaydv1alpha1.Agent) {
			mustEdit(t, a, func(x *assaydv1alpha1.Agent) {
				x.Spec.Runtime.EnvFrom = []corev1.EnvFromSource{{ConfigMapRef: &corev1.ConfigMapEnvSource{
					LocalObjectReference: corev1.LocalObjectReference{Name: "not-there"}}}}
			})
		},
		"offext": runElsewhere,
	} {
		for kind, edits := range map[string][]func(*testing.T, *unstructured.Unstructured){
			"nas": {unlabelled, repointed}, "foreign": {unlabelled},
		} {
			t.Run("the gateway turned off, "+kind+name, func(t *testing.T) {
				a, r, _ := healthyServedAPIKeyAgent(t, kind+name)
				changePolicy(t, a, edits...)
				reconcileOnce(t, r, a)
				stop(t, a)
				reconcileOnce(t, r, a)
				want := notAsServed
				if kind == "foreign" {
					want = controller.ReasonForeignTrafficPolicy
				}
				condIs(t, a, assaydv1alpha1.CondPolicyApplyIncomplete, metav1.ConditionTrue, want)
				r.Gateway.Enabled = false
				reconcileOnce(t, r, a)
				for _, c := range liveAgent(t, a).Status.Conditions {
					if c.Reason == want || strings.Contains(c.Message, "the operator then writes") {
						t.Errorf("with the gateway off %s still reads %s: %s", c.Type, c.Reason, c.Message)
					}
				}
			})
		}
	}

	// The first pass to see the change can be the one that cannot finish.
	t.Run("a refused route write on the first pass", func(t *testing.T) {
		a, r, _ := healthyServedAPIKeyAgent(t, "nasfirst")
		changePolicy(t, a, unlabelled, repointed)
		driftRoute(t, a)
		r.Client = &routeUpdateForbidden{Client: k8s}
		if err := reconcileErr(t, r, a); !apierrors.IsForbidden(err) {
			t.Fatalf("the injected refusal did not reach the caller: %v", err)
		}
		keeps(t, a, saysDelete, saysKeep)
		condIs(t, a, assaydv1alpha1.CondReady, metav1.ConditionFalse, notAsServed)
		condIs(t, a, assaydv1alpha1.CondDegraded, metav1.ConditionTrue, notAsServed)
	})
	// reportForeign does not run on a pass whose write failed, so the report
	// covers an object that still targets the route there too.
	t.Run("a refused route write over an object that still targets the route", func(t *testing.T) {
		a, r, _ := healthyServedAPIKeyAgent(t, "nasfirstforeign")
		changePolicy(t, a, unlabelled)
		driftRoute(t, a)
		r.Client = &routeUpdateForbidden{Client: k8s}
		if err := reconcileErr(t, r, a); !apierrors.IsForbidden(err) {
			t.Fatalf("the injected refusal did not reach the caller: %v", err)
		}
		keeps(t, a, saysDelete, saysKeep)
	})
	// What stood beside the report is carried with it, once.
	t.Run("another cause beside it, then early returns", func(t *testing.T) {
		a, r, _ := healthyServedAPIKeyAgent(t, "nascarrybeside")
		plantForeign(t, a)
		changePolicy(t, a, unlabelled, repointed)
		reconcileOnce(t, r, a)
		readsNotAsServed(t, a, saysDelete)
		r.LabelAuthorityPresent = func(context.Context) (bool, error) { return false, nil }
		for i := 0; i < 3; i++ {
			reconcileOnce(t, r, a)
			keeps(t, a, saysDelete, saysKeep)
			for _, typ := range []assaydv1alpha1.ConditionType{assaydv1alpha1.CondPolicyApplyIncomplete,
				assaydv1alpha1.CondGovernanceSkipped} {
				c := condition(liveAgent(t, a), typ)
				for _, once := range []string{foreign + ": " + runNS(a.Namespace) + "/intruder",
					"the latest pass returned before the -auth step"} {
					if n := strings.Count(c.Message, once); n != 1 {
						t.Errorf("pass %d: %s says %q %d times, want once: %s", i, typ, once, n, c.Message)
					}
				}
			}
		}
	})
	// Deleted between a pass's two reads, the object was compared with nothing.
	// The report stands until the next pass finds the name empty and Locks.
	t.Run("the object deleted under the pass", func(t *testing.T) {
		a, r, _ := healthyServedAPIKeyAgent(t, "nasgonerace")
		changePolicy(t, a, unlabelled, repointed)
		reconcileOnce(t, r, a)
		readsNotAsServed(t, a, saysDelete)
		c := &policyDeletedOnRead{Client: k8s, name: policyNameOf(a), on: 2}
		r.Client = c
		reconcileOnce(t, r, a)
		if c.reads < 2 || policyExists(t, runNS(a.Namespace), policyNameOf(a)) != nil {
			t.Fatalf("the object was read %d times and is still there; the race was not run", c.reads)
		}
		keeps(t, a, saysDelete, saysKeep)
		reconcileOnce(t, r, a)
		readsNothing(t, a)
		condIs(t, a, assaydv1alpha1.CondPolicyApplyIncomplete, metav1.ConditionTrue, "AuthPolicyMissing")
	})
	// The report does not outlive its cause on a pass that compared and then
	// failed.
	t.Run("put back, then a refused route write", func(t *testing.T) {
		a, r, _ := healthyServedAPIKeyAgent(t, "nascleared")
		served := policyExists(t, runNS(a.Namespace), policyNameOf(a))
		changePolicy(t, a, unlabelled, repointed)
		reconcileOnce(t, r, a)
		readsNotAsServed(t, a, saysDelete)
		changePolicy(t, a, func(_ *testing.T, p *unstructured.Unstructured) {
			p.SetLabels(served.GetLabels())
			p.Object["spec"] = served.Object["spec"]
		})
		driftRoute(t, a)
		r.Client = &routeUpdateForbidden{Client: k8s}
		if err := reconcileErr(t, r, a); !apierrors.IsForbidden(err) {
			t.Fatalf("the injected refusal did not reach the caller: %v", err)
		}
		readsNothing(t, a)
	})
}

// E7. The edit that removes the labels is what wakes the operator: the watch
// that selects on assayd.dev/agent sees the object leave as a delete. The
// Agent has a recorded card and has settled, so no requeue of its own is due.
//
// Mutation: drop the gateway policy watch.
func TestRemovingTheLabelsWakesTheOperator(t *testing.T) {
	a, r, _ := healthyServedAPIKeyAgent(t, "naswatch")
	recordCard(t, a)
	reads := startGatewayManager(t, r.Gateway.Namespace)
	key := client.ObjectKeyFromObject(a)
	before := waitQuiet(t, reads, key)
	assertNoReconcile(t, reads, key, before, "nothing at all")
	readsNothing(t, a)

	changePolicy(t, a, func(_ *testing.T, p *unstructured.Unstructured) { p.SetLabels(nil) }, repointed)
	start := time.Now()
	for {
		c := condition(liveAgent(t, a), assaydv1alpha1.CondPolicyApplyIncomplete)
		if c != nil && c.Reason == notAsServed {
			break
		}
		if time.Since(start) > 5*time.Second {
			t.Fatalf("no report 5s after the edit; PolicyApplyIncomplete is %+v (reads %d, then %d)",
				c, before, reads.count(key))
		}
		time.Sleep(50 * time.Millisecond)
	}
	readsNotAsServed(t, a, saysDelete)
}

// Issue #365. ForeignTrafficPolicy says to delete an unlabelled policy at the
// Agent's own -auth name only where the operator would write its own there.
//
// Mutations: drop the digest case of foreignAdvice (the second row); carry the
// stored message as it is (the third); say the second row's advice always (the
// first).
func TestTheForeignReportSaysDeleteOnlyWhereThatWorks(t *testing.T) {
	bothSay := func(t *testing.T, a *assaydv1alpha1.Agent, want, not string) {
		t.Helper()
		for _, typ := range []assaydv1alpha1.ConditionType{assaydv1alpha1.CondPolicyApplyIncomplete,
			assaydv1alpha1.CondGovernanceSkipped} {
			c := condIs(t, a, typ, metav1.ConditionTrue, foreign)
			mustContain(t, c, string(typ), runNS(a.Namespace)+"/"+policyNameOf(a), want)
			if n := strings.Count(c.Message, fixOthersFirst); (n == 1) != (want == foreignSaysDelete) || n > 1 {
				t.Errorf("%s says to fix other failures first %d times beside %q", typ, n, want)
			}
			mustNotContain(t, c, string(typ), not)
		}
	}
	t.Run("the recorded digest is rendered", func(t *testing.T) {
		a, r, _ := healthyServedAPIKeyAgent(t, "foreigndelete")
		changePolicy(t, a, unlabelled)
		reconcileOnce(t, r, a)
		bothSay(t, a, foreignSaysDelete, foreignSaysKeep)
		mustContain(t, condition(liveAgent(t, a), assaydv1alpha1.CondPolicyApplyIncomplete), "the report",
			"Remove it (design 03 §3.2)")
	})
	t.Run("it is not", func(t *testing.T) {
		a, r, _ := healthyServedAPIKeyAgent(t, "foreignkeep")
		servedByAnOlderRender(t, a)
		changePolicy(t, a, unlabelled)
		reconcileOnce(t, r, a)
		bothSay(t, a, foreignSaysKeep, foreignSaysDelete)
		c := condition(liveAgent(t, a), assaydv1alpha1.CondPolicyApplyIncomplete)
		mustContain(t, c, "the report", "Delete the Agent, then that policy, then create the Agent again", "outage")
		mustNotContain(t, c, "the report", "Remove it (design 03 §3.2)")
	})
	t.Run("a carried report after an upgrade", func(t *testing.T) {
		a, r, _ := healthyServedAPIKeyAgent(t, "foreigncarried")
		changePolicy(t, a, unlabelled)
		reconcileOnce(t, r, a)
		bothSay(t, a, foreignSaysDelete, foreignSaysKeep)
		recordServedDigest(t, a, "sha256:"+strings.Repeat("0", 64))
		r.LabelAuthorityPresent = func(context.Context) (bool, error) { return false, nil }
		for i := 0; i < 2; i++ {
			reconcileOnce(t, r, a)
			condIs(t, a, assaydv1alpha1.CondRunNamespaceUnavailable, metav1.ConditionTrue, "LabelAuthorityAbsent")
			bothSay(t, a, foreignSaysKeep, foreignSaysDelete)
			mustNotContain(t, condition(liveAgent(t, a), assaydv1alpha1.CondPolicyApplyIncomplete), "the report",
				"Remove it (design 03 §3.2)")
		}
	})
	// A refused pin finishes the gateway step (design 38 §2), so the report is made
	// again and Ready takes it, with the refusal beside it on Degraded.
	t.Run("a report under a refused pin, after an upgrade", func(t *testing.T) {
		a, r, _ := healthyServedAPIKeyAgent(t, "foreignpin")
		changePolicy(t, a, unlabelled)
		reconcileOnce(t, r, a)
		bothSay(t, a, foreignSaysDelete, foreignSaysKeep)
		recordServedDigest(t, a, "sha256:"+strings.Repeat("0", 64))
		mustEdit(t, a, func(x *assaydv1alpha1.Agent) {
			x.Spec.Release = &assaydv1alpha1.ReleaseSpec{TargetRevisionDigest: strings.Repeat("c", 64)}
		})
		reconcileOnce(t, r, a)
		mustContain(t, condIs(t, a, assaydv1alpha1.CondDegraded, metav1.ConditionTrue, foreign), "Degraded",
			"ReleasePinUnresolvable: ")
		bothSay(t, a, foreignSaysKeep, foreignSaysDelete)
		c := condIs(t, a, assaydv1alpha1.CondReady, metav1.ConditionFalse, foreign)
		mustContain(t, c, "Ready", foreignSaysKeep)
		mustNotContain(t, c, "Ready", foreignSaysDelete)
	})
	// Two exits return before the -auth step and stand for as long as nobody acts.
	// Neither may read as if the object were this Agent's own policy again.
	t.Run("a carried report over an unresolved source", func(t *testing.T) {
		a, r, _ := healthyServedAPIKeyAgent(t, "foreignenv")
		changePolicy(t, a, unlabelled)
		reconcileOnce(t, r, a)
		mustEdit(t, a, func(x *assaydv1alpha1.Agent) {
			x.Spec.Runtime.EnvFrom = []corev1.EnvFromSource{{ConfigMapRef: &corev1.ConfigMapEnvSource{
				LocalObjectReference: corev1.LocalObjectReference{Name: "not-there"}}}}
		})
		for i := 0; i < 2; i++ {
			reconcileOnce(t, r, a)
			condIs(t, a, assaydv1alpha1.CondReady, metav1.ConditionFalse, "EnvSourceUnresolved")
			bothSay(t, a, foreignSaysDelete, foreignSaysKeep)
		}
	})
	t.Run("a carried report of an Agent edited to run elsewhere", func(t *testing.T) {
		a, r, _ := healthyServedAPIKeyAgent(t, "foreignexternal")
		changePolicy(t, a, unlabelled)
		reconcileOnce(t, r, a)
		runElsewhere(t, a)
		for i := 0; i < 2; i++ {
			reconcileOnce(t, r, a)
			condIs(t, a, assaydv1alpha1.CondReady, metav1.ConditionFalse, "ExternalRegistrationUnimplemented")
			bothSay(t, a, foreignSaysKeep, foreignSaysDelete)
		}
	})
	// A refused Adopt writes no policy, so a delete there leaves the published
	// route with none.
	t.Run("an Agent whose Adopt is refused", func(t *testing.T) {
		a, r := refusedAdoptAgent(t, "foreignadopt")
		p := authPolicyFor(t, a)
		p.SetLabels(nil)
		if err := k8s.Create(context.Background(), p); err != nil {
			t.Fatal(err)
		}
		reconcileOnce(t, r, a)
		for _, on := range []struct {
			typ    assaydv1alpha1.ConditionType
			status metav1.ConditionStatus
		}{{assaydv1alpha1.CondPolicyApplyIncomplete, metav1.ConditionTrue},
			{assaydv1alpha1.CondReady, metav1.ConditionFalse}} {
			c := condIs(t, a, on.typ, on.status, foreign)
			mustContain(t, c, string(on.typ), foreignSaysKeep, "Adopt is refused",
				"Delete the Agent, then that policy, then create the Agent again")
			mustNotContain(t, c, string(on.typ), foreignSaysDelete, "Remove it (design 03 §3.2)")
		}
		condIs(t, a, assaydv1alpha1.CondGovernanceSkipped, metav1.ConditionTrue, "CompilerUpgradeUnsupported")

		deletePolicy(t, a)
		for i := 0; i < 3; i++ {
			reconcileOnce(t, r, a)
		}
		if policyExists(t, runNS(a.Namespace), policyNameOf(a)) != nil {
			t.Error("a policy was written back under a refused Adopt; the advice is wrong")
		}
	})
	t.Run("an Agent with another policy on its route keeps the plain advice", func(t *testing.T) {
		a, r, _ := healthyServedAPIKeyAgent(t, "foreignother")
		servedByAnOlderRender(t, a)
		plantForeign(t, a)
		reconcileOnce(t, r, a)
		c := condIs(t, a, assaydv1alpha1.CondPolicyApplyIncomplete, metav1.ConditionTrue, foreign)
		mustContain(t, c, "the report", "intruder", "Remove it (design 03 §3.2)")
		mustNotContain(t, c, "the report", foreignSaysKeep, foreignSaysDelete)
	})
}
