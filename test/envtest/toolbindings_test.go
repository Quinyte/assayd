// SPDX-FileCopyrightText: 2026 Quinyte
// SPDX-License-Identifier: Apache-2.0

package envtest

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	gatewayv1 "sigs.k8s.io/gateway-api/apis/v1"

	assaydv1alpha1 "github.com/Quinyte/assayd/api/v1alpha1"
	"github.com/Quinyte/assayd/internal/controller"
)

// Design 35: several tool bindings per Agent, each with its own host, route,
// policy and record. A binding is named here by its hostPrefix, and the one
// without a hostPrefix by "". The gateway is played by gatewayReports; what a
// real one does with these objects is test/e2e's.

// getToolObject reads one of a binding's two objects; false when it is absent.
func getToolObject(t *testing.T, ns string, a *assaydv1alpha1.Agent, hostPrefix string, into client.Object) bool {
	t.Helper()
	key := client.ObjectKey{Namespace: ns, Name: controller.ToolBindingObjectName(a.Name, a.Namespace, hostPrefix)}
	if err := k8s.Get(context.Background(), key, into); err != nil {
		if apierrors.IsNotFound(err) {
			return false
		}
		t.Fatalf("read %T %s: %v", into, key, err)
	}
	return true
}

func bindingRoute(t *testing.T, a *assaydv1alpha1.Agent, hostPrefix string) *gatewayv1.HTTPRoute {
	t.Helper()
	route := &gatewayv1.HTTPRoute{}
	if !getToolObject(t, suiteGatewayNamespace, a, hostPrefix, route) {
		return nil
	}
	return route
}

func bindingPolicy(t *testing.T, a *assaydv1alpha1.Agent, hostPrefix string) *unstructured.Unstructured {
	t.Helper()
	policy := controller.NewAgentgatewayPolicy()
	if !getToolObject(t, suiteGatewayNamespace, a, hostPrefix, policy) {
		return nil
	}
	return policy
}

// gatewayReports accepts a binding's route and policy at their current
// generation, as agentgateway 1.8.1 does. Objects that are absent are skipped.
func gatewayReports(t *testing.T, a *assaydv1alpha1.Agent, hostPrefixes ...string) {
	t.Helper()
	ctx := context.Background()
	now := metav1.Now()
	for _, hostPrefix := range hostPrefixes {
		if route := bindingRoute(t, a, hostPrefix); route != nil {
			group, kind, ns := gatewayv1.Group(gatewayv1.GroupName), gatewayv1.Kind("Gateway"), gatewayv1.Namespace(suiteGatewayNamespace)
			accepted := func(typ string) metav1.Condition {
				return metav1.Condition{Type: typ, Status: metav1.ConditionTrue, Reason: typ, Message: typ,
					ObservedGeneration: route.Generation, LastTransitionTime: now}
			}
			route.Status.Parents = []gatewayv1.RouteParentStatus{{
				ParentRef:      gatewayv1.ParentReference{Group: &group, Kind: &kind, Name: suiteGatewayName, Namespace: &ns},
				ControllerName: "agentgateway.dev/agentgateway",
				Conditions:     []metav1.Condition{accepted("Accepted"), accepted("ResolvedRefs")},
			}}
			if err := k8s.Status().Update(ctx, route); err != nil {
				t.Fatalf("report on tool route %s: %v", route.Name, err)
			}
		}
		if policy := bindingPolicy(t, a, hostPrefix); policy != nil {
			attached := func(typ, reason string) map[string]any {
				return map[string]any{"type": typ, "status": "True", "reason": reason, "message": reason,
					"lastTransitionTime": now.Format(metav1.RFC3339Micro), "observedGeneration": policy.GetGeneration()}
			}
			policy.Object["status"] = map[string]any{"ancestors": []any{map[string]any{
				"ancestorRef": map[string]any{"group": gatewayv1.GroupName, "kind": "Gateway",
					"namespace": suiteGatewayNamespace, "name": suiteGatewayName},
				"controllerName": "agentgateway.dev/agentgateway",
				"conditions":     []any{attached("Accepted", "Valid"), attached("Attached", "Attached")},
			}}}
			if err := k8s.Status().Update(ctx, policy); err != nil {
				t.Fatalf("report on tool policy %s: %v", policy.GetName(), err)
			}
		}
	}
}

// Two of the three things serves can say of a binding's host.
const (
	noRoute = "no route"
	nothing = "nothing"
)

// serves says what a binding's host does: noRoute, nothing (a route without a
// backend), or "<backend>: <allowed tools>".
func serves(t *testing.T, a *assaydv1alpha1.Agent, hostPrefix string) string {
	t.Helper()
	route := bindingRoute(t, a, hostPrefix)
	if route == nil {
		return noRoute
	}
	host := controller.ToolBindingHostname(a.Name, a.Namespace, hostPrefix, controller.DefaultGatewayHostnameSuffix)
	if len(route.Spec.Hostnames) != 1 || string(route.Spec.Hostnames[0]) != host || len(route.Spec.Rules) != 1 {
		t.Fatalf("the route of binding %q is not one rule at %s: %+v", hostPrefix, host, route.Spec)
	}
	if len(route.Spec.Rules[0].BackendRefs) == 0 {
		return nothing
	}
	policy := bindingPolicy(t, a, hostPrefix)
	if policy == nil {
		t.Fatalf("binding %q forwards with no policy", hostPrefix)
	}
	refs, _, _ := unstructured.NestedSlice(policy.Object, "spec", "targetRefs")
	if len(refs) != 1 || refs[0].(map[string]any)["name"] != route.Name {
		t.Fatalf("the policy of binding %q targets %v, not its own route %s", hostPrefix, refs, route.Name)
	}
	return string(route.Spec.Rules[0].BackendRefs[0].Name) + ": " + strings.Join(controller.ExtractPolicyAllowedTools(policy), " ")
}

func wantServes(t *testing.T, when string, a *assaydv1alpha1.Agent, hostPrefix, want string) {
	t.Helper()
	if got := serves(t, a, hostPrefix); got != want {
		t.Errorf("%s, the host of binding %q serves %q, want %q (%s)", when, hostPrefix, got, want, toolReport(t, a))
	}
}

func toolReport(t *testing.T, a *assaydv1alpha1.Agent) string {
	t.Helper()
	c := condition(liveAgent(t, a), assaydv1alpha1.CondToolPolicyApplied)
	if c == nil {
		return "ToolPolicyApplied is absent"
	}
	return string(c.Status) + "/" + c.Reason + ": " + c.Message
}

func toolBindingOf(name, hostPrefix, backend string, tools ...string) assaydv1alpha1.ToolBinding {
	return assaydv1alpha1.ToolBinding{Name: name, HostPrefix: hostPrefix,
		BackendRef: &assaydv1alpha1.ToolBackendRef{Name: backend}, AllowedTools: tools}
}

// passesWithReports runs n passes with a gateway report after each, then one.
// An error a pass returns is not a failure: some rows inject one.
func passesWithReports(t *testing.T, r *controller.AgentReconciler, a *assaydv1alpha1.Agent, n int, hostPrefixes ...string) {
	t.Helper()
	pass := func() {
		_, _ = r.Reconcile(context.Background(), ctrl.Request{NamespacedName: client.ObjectKeyFromObject(a)})
	}
	for range n {
		pass()
		gatewayReports(t, a, hostPrefixes...)
	}
	pass()
}

// bindingsAgent is a serving Agent whose bindings are all published. The
// Backends <name>-one, <name>-two and <name>-three are approved.
func bindingsAgent(t *testing.T, name string, bindings ...assaydv1alpha1.ToolBinding) (*assaydv1alpha1.Agent, *controller.AgentReconciler) {
	t.Helper()
	for _, n := range []string{"one", "two", "three"} {
		mustCreateApprovedBackend(t, name+"-"+n, n+".example.com", 8080)
	}
	a, r, _ := servedNoneAgent(t, name, func(a *assaydv1alpha1.Agent) { a.Spec.Tools = bindings })
	var hostPrefixes []string
	for _, b := range bindings {
		hostPrefixes = append(hostPrefixes, b.HostPrefix)
	}
	passesWithReports(t, r, a, 3, hostPrefixes...)
	for _, b := range bindings {
		tools := slices.Sorted(slices.Values(b.AllowedTools))
		if got, want := serves(t, a, b.HostPrefix), b.BackendRef.Name+": "+strings.Join(tools, " "); got != want {
			t.Fatalf("setup: binding %q serves %q, want %q (%s)", b.HostPrefix, got, want, toolReport(t, a))
		}
	}
	condIs(t, a, assaydv1alpha1.CondToolPolicyApplied, metav1.ConditionTrue, controller.ReasonToolBindingComplete)
	return liveAgent(t, a), r
}

// promoteCandidate makes the Agent's candidate available and promotes it.
func promoteCandidate(t *testing.T, r *controller.AgentReconciler, a *assaydv1alpha1.Agent) {
	t.Helper()
	settled := settle(t, r, a)
	if settled.Status.CandidateRevision == "" {
		t.Fatal("setup: the edit made no candidate")
	}
	markAvailable(t, a.Namespace, controller.WorkloadName(a.Name, settled.Status.CandidateRevision), 1)
	reconcileOnce(t, r, a)
	if got := liveAgent(t, a).Status.ActiveRevisionDigest; got != settled.Status.CandidateRevisionDigest {
		t.Fatalf("setup: the candidate was not promoted: %s is active", got)
	}
}

func withdrawApproval(t *testing.T, backend string) {
	t.Helper()
	b := controller.NewAgentgatewayBackend()
	if err := k8s.Get(context.Background(), client.ObjectKey{Namespace: suiteGatewayNamespace, Name: backend}, b); err != nil {
		t.Fatal(err)
	}
	b.SetLabels(nil)
	if err := k8s.Update(context.Background(), b); err != nil {
		t.Fatal(err)
	}
}

// setHold adds the test's finalizer to an object, or takes it off.
func setHold(t *testing.T, obj client.Object, held bool) {
	t.Helper()
	obj.SetFinalizers(nil)
	if held {
		obj.SetFinalizers([]string{"test.assayd.dev/hold"})
	}
	if err := k8s.Update(context.Background(), obj); err != nil {
		t.Fatal(err)
	}
}

// failingToolRead fails every read of one binding's object of one kind.
type failingToolRead struct {
	client.Client
	name   string
	policy bool
}

func (f failingToolRead) Get(ctx context.Context, key client.ObjectKey, o client.Object, opts ...client.GetOption) error {
	_, isRoute := o.(*gatewayv1.HTTPRoute)
	_, isPolicy := o.(*unstructured.Unstructured)
	if key.Name == f.name && (f.policy && isPolicy || !f.policy && isRoute) {
		return errors.New("injected read error")
	}
	return f.Client.Get(ctx, key, o, opts...)
}

// T7. List order is not in the revision digest and nothing written depends on
// it, two bindings with one name included; a hostPrefix is in the digest.
func TestReorderingToolBindingsWritesNothing(t *testing.T) {
	const name = "bindings-reorder"
	a, r := bindingsAgent(t, name,
		toolBindingOf("same", "", name+"-one", "echo"), toolBindingOf("same", "tickets", name+"-two", "make"))
	reconcileOnce(t, r, a)
	if got := liveAgent(t, a); got.ResourceVersion != a.ResourceVersion {
		t.Error("a pass with nothing to do wrote the Agent")
	}
	versions := func() (v []string) {
		for _, p := range []string{"", "tickets"} {
			v = append(v, bindingRoute(t, a, p).ResourceVersion, bindingPolicy(t, a, p).GetResourceVersion())
		}
		return v
	}
	before := versions()

	mustEdit(t, a, func(a *assaydv1alpha1.Agent) { slices.Reverse(a.Spec.Tools) })
	settle(t, r, a)
	live := liveAgent(t, a)
	if live.Status.CandidateRevision != "" || live.Status.ActiveRevisionDigest != a.Status.ActiveRevisionDigest {
		t.Errorf("reordering the bindings made a revision: candidate %q", live.Status.CandidateRevision)
	}
	if after := versions(); !slices.Equal(before, after) {
		t.Errorf("reordering the bindings wrote their objects: %v, then %v", before, after)
	}
	if got, want := *live.Status.ToolPolicy, *a.Status.ToolPolicy; got != want {
		t.Errorf("reordering the bindings changed a record: %+v, then %+v", want, got)
	}
	if !slices.Equal(live.Status.ToolPolicies, a.Status.ToolPolicies) {
		t.Errorf("reordering the bindings changed a record: %+v, then %+v", a.Status.ToolPolicies, live.Status.ToolPolicies)
	}

	mustEdit(t, a, func(a *assaydv1alpha1.Agent) {
		for i := range a.Spec.Tools {
			if a.Spec.Tools[i].HostPrefix == "" {
				a.Spec.Tools[i].HostPrefix = "claims"
			}
		}
	})
	if settled := settle(t, r, a); settled.Status.CandidateRevision == "" {
		t.Error("giving a binding a hostPrefix made no revision")
	}
}

// Only the binding with a hostPrefix opts in: the Agent still gets its own
// account and a token for that host, and only that host's policy checks one.
func TestAPrefixedBindingOptsInAlone(t *testing.T) {
	const name = "bindings-caller"
	for _, n := range []string{"one", "two"} {
		mustCreateApprovedBackend(t, name+"-"+n, n+".example.com", 8080)
	}
	checked := toolBindingOf("mcp", "docs", name+"-two", "make")
	checked.CallerAuth = assaydv1alpha1.ToolCallerServiceAccountToken
	a := mustCreateAgent(t, newNamespace(t), name, func(a *assaydv1alpha1.Agent) {
		a.Spec.Expose = &assaydv1alpha1.ExposeSpec{A2A: &assaydv1alpha1.ExposeProtocol{Auth: "none"}}
		a.Spec.Tools = []assaydv1alpha1.ToolBinding{toolBindingOf("mcp", "", name+"-one", "echo"), checked}
	})
	r, _ := createReconciler()
	r.InjectedEnv.GatewayURL = "http://gateway.test"
	r.ToolCallerKeys = callerKeys("one")
	promote(t, r, a)
	acceptRoute(t, a.Namespace, name)
	passesWithReports(t, r, a, 4, "", "docs")
	wantServes(t, "opted in", a, "", name+"-one: echo")
	wantServes(t, "opted in", a, "docs", name+"-two: make")

	sa := callerAccount(t, a)
	if sa == nil {
		t.Fatal("no ServiceAccount was created")
	}
	pod := workloadOf(t, a).Spec.Template.Spec
	if pod.ServiceAccountName != sa.Name || len(pod.Volumes) != 1 || len(pod.Volumes[0].Projected.Sources) != 1 {
		t.Fatalf("the Pods run as %q with the volumes %+v; want %q and one token", pod.ServiceAccountName, pod.Volumes, sa.Name)
	}
	host := controller.ToolBindingHostname(a.Name, a.Namespace, "docs", controller.DefaultGatewayHostnameSuffix)
	if got := pod.Volumes[0].Projected.Sources[0].ServiceAccountToken.Audience; got != host {
		t.Errorf("the token is for %q, want %q", got, host)
	}
	if rule, keys := callerCheckIn(t, bindingPolicy(t, a, "docs")); !strings.HasSuffix(rule, `&& "`+host+`" in jwt.aud`) || keys == "" {
		t.Errorf("the policy of the opted-in binding asks for %q with keys %q; want a token for %s", rule, keys, host)
	}
	if rule, _ := callerCheckIn(t, bindingPolicy(t, a, "")); rule != "" {
		t.Errorf("the policy of the other binding asks for %q", rule)
	}
}

// T8. Only the record leads to the published Backend here: the spec and the
// held candidate name another.
func TestLosingOneBackendsApprovalWithdrawsThatBindingOnly(t *testing.T) {
	for _, lost := range []string{"", "tickets"} {
		t.Run("lost="+lost, func(t *testing.T) {
			name := "bindings-approval-" + map[string]string{"": "bare", "tickets": "prefixed"}[lost]
			backend := map[string]string{"": name + "-one", "tickets": name + "-two"}
			other := map[string]string{"": "tickets", "tickets": ""}[lost]
			a, r := bindingsAgent(t, name,
				toolBindingOf("a", "", name+"-one", "echo"), toolBindingOf("b", "tickets", name+"-two", "echo"))
			mustEdit(t, a, func(a *assaydv1alpha1.Agent) {
				for i := range a.Spec.Tools {
					if a.Spec.Tools[i].HostPrefix == lost {
						a.Spec.Tools[i].BackendRef.Name = name + "-three"
					}
				}
			})
			if settled := settle(t, r, a); settled.Status.CandidateRevision == "" {
				t.Fatal("setup: the edit made no candidate")
			}
			wantServes(t, "with the candidate held", a, lost, backend[lost]+": echo")
			wantServes(t, "with the candidate held", a, other, backend[other]+": echo")

			withdrawApproval(t, backend[lost])
			reconcileOnce(t, r, a)
			wantServes(t, "after its Backend lost its approval", a, lost, nothing)
			wantServes(t, "after the other one's Backend lost its approval", a, other, backend[other]+": echo")
			condIs(t, a, assaydv1alpha1.CondToolPolicyApplied, metav1.ConditionFalse, controller.ReasonToolBackendNotReattested)
		})
	}
}

// T8. What is published at a host is the serving revision's binding for that
// host. Matching by name would swap the two before promotion.
func TestExchangingHostPrefixesWaitsForPromotion(t *testing.T) {
	const name = "bindings-exchange"
	a, r := bindingsAgent(t, name, toolBindingOf("a", "p", name+"-one", "echo"), toolBindingOf("b", "q", name+"-two", "make"))
	generation := bindingRoute(t, a, "p").Generation + bindingRoute(t, a, "q").Generation
	mustEdit(t, a, func(a *assaydv1alpha1.Agent) {
		for i := range a.Spec.Tools {
			a.Spec.Tools[i].HostPrefix = map[string]string{"p": "q", "q": "p"}[a.Spec.Tools[i].HostPrefix]
		}
	})
	passesWithReports(t, r, a, 3, "p", "q")
	wantServes(t, "before promotion", a, "p", name+"-one: echo")
	wantServes(t, "before promotion", a, "q", name+"-two: make")
	if got := bindingRoute(t, a, "p").Generation + bindingRoute(t, a, "q").Generation; got != generation {
		t.Error("exchanging the prefixes withdrew a route before promotion")
	}
	promoteCandidate(t, r, a)
	passesWithReports(t, r, a, 5, "p", "q")
	wantServes(t, "after promotion", a, "p", name+"-two: make")
	wantServes(t, "after promotion", a, "q", name+"-one: echo")
	condIs(t, a, assaydv1alpha1.CondToolPolicyApplied, metav1.ConditionTrue, controller.ReasonToolBindingComplete)
}

type lostToolAuthority struct{ effectiveToolAttester }

func (lostToolAuthority) CheckAuthority(context.Context) controller.ToolAttestationOutcome {
	return controller.OutcomeLossPending
}
func (lostToolAuthority) Token() string { return "" }

// T8. The loss withdraws every binding, and no new token is made while any
// record's route still has a backend.
func TestLosingTheAdmissionAuthorityWithdrawsEveryBinding(t *testing.T) {
	const name = "bindings-authority"
	a, r := bindingsAgent(t, name, toolBindingOf("a", "", name+"-one", "echo"), toolBindingOf("b", "tickets", name+"-two", "make"))
	ctx := context.Background()

	att := managedAttestation(t, a.Namespace)
	if got := att.CheckAuthority(ctx); got != controller.OutcomeLossPending {
		t.Fatalf("setup: the first check is %v", got)
	}
	stillPending := func(when string) {
		t.Helper()
		if got := att.CheckAuthority(ctx); got != controller.OutcomeLossPending || att.Token() != "" {
			t.Errorf("a new token was made %s: %v", when, got)
		}
	}
	stillPending("while both routes forward")

	// One route at a time, by hand, so that each in turn is the only one left.
	for _, only := range []string{"", "tickets"} {
		other := map[string]string{"": "tickets", "tickets": ""}[only]
		route := bindingRoute(t, a, other)
		kept := route.DeepCopy().Spec.Rules[0].BackendRefs
		route.Spec.Rules[0].BackendRefs = nil
		if err := k8s.Update(ctx, route); err != nil {
			t.Fatal(err)
		}
		gatewayReports(t, a, "", "tickets")
		stillPending("while the route of binding \"" + only + "\" still forwards")
		route = bindingRoute(t, a, other)
		route.Spec.Rules[0].BackendRefs = kept
		if err := k8s.Update(ctx, route); err != nil {
			t.Fatal(err)
		}
		gatewayReports(t, a, "", "tickets")
	}

	r.ToolAttestation = lostToolAuthority{}
	reconcileOnce(t, r, a)
	wantServes(t, "after the authority was lost", a, "", noRoute)
	wantServes(t, "after the authority was lost", a, "tickets", noRoute)
	if got := att.CheckAuthority(ctx); got != controller.OutcomeEffective {
		t.Errorf("no new token after both routes withdrew: %v", got)
	}
}

// twoShapes runs a row for an Agent with one binding of each kind, and for one
// whose bindings all have a hostPrefix, where status.toolPolicy is absent.
func twoShapes(t *testing.T, name string, row func(t *testing.T, a *assaydv1alpha1.Agent, r *controller.AgentReconciler, first, second string)) {
	t.Helper()
	for shape, first := range map[string]string{"mixed": "", "prefixed": "claims"} {
		t.Run(shape, func(t *testing.T) {
			n := name + "-" + shape
			a, r := bindingsAgent(t, n, toolBindingOf("a", first, n+"-one", "echo"), toolBindingOf("b", "tickets", n+"-two", "make"))
			row(t, a, r, first, "tickets")
		})
	}
}

func wantNoToolObjects(t *testing.T, when string, a *assaydv1alpha1.Agent, hostPrefixes ...string) {
	t.Helper()
	for _, p := range hostPrefixes {
		if bindingRoute(t, a, p) != nil || bindingPolicy(t, a, p) != nil {
			t.Errorf("%s, a route or policy of binding %q is still there", when, p)
		}
	}
}

// T9.
func TestDeletingAnAgentRemovesEveryBindingsObjects(t *testing.T) {
	twoShapes(t, "bindings-delete", func(t *testing.T, a *assaydv1alpha1.Agent, r *controller.AgentReconciler, first, second string) {
		if err := k8s.Delete(context.Background(), liveAgent(t, a)); err != nil {
			t.Fatal(err)
		}
		confirmWithdrawal(t, r, a)
		reconcileOnce(t, r, a)
		wantNoToolObjects(t, "after the delete", a, first, second)
		if err := k8s.Get(context.Background(), client.ObjectKeyFromObject(a), &assaydv1alpha1.Agent{}); !apierrors.IsNotFound(err) {
			t.Errorf("the Agent is still there: %v", err)
		}
	})
}

// T9. One route that waits, or whose read errors, does not keep the other.
func TestADeleteStopsEveryBindingThatItCan(t *testing.T) {
	for _, stuck := range []string{"p", "q"} {
		other := map[string]string{"p": "q", "q": "p"}[stuck]
		for _, how := range []string{"waits", "errors"} {
			t.Run(stuck+" "+how, func(t *testing.T) {
				name := "bindings-stuck-" + stuck + "-" + how
				a, r := bindingsAgent(t, name, toolBindingOf("a", "p", name+"-one", "echo"), toolBindingOf("b", "q", name+"-two", "make"))
				working := r.Client
				if how == "waits" {
					setHold(t, bindingRoute(t, a, stuck), true)
				} else {
					r.Client = failingToolRead{Client: working, name: controller.ToolBindingObjectName(a.Name, a.Namespace, stuck)}
				}
				if err := k8s.Delete(context.Background(), liveAgent(t, a)); err != nil {
					t.Fatal(err)
				}
				for range 3 {
					_, _ = r.Reconcile(context.Background(), ctrl.Request{NamespacedName: client.ObjectKeyFromObject(a)})
					if servingRoute(t, a.Namespace, a.Name) != nil {
						acceptRoute(t, a.Namespace, a.Name)
					}
				}
				wantNoToolObjects(t, "while the other one "+how, a, other)
				if bindingRoute(t, a, stuck) == nil || bindingPolicy(t, a, stuck) == nil {
					t.Errorf("binding %q lost an object while it %s", stuck, how)
				}
				if liveAgent(t, a).DeletionTimestamp.IsZero() {
					t.Fatal("setup: the Agent is not being deleted")
				}

				if how == "waits" {
					setHold(t, bindingRoute(t, a, stuck), false)
				}
				r.Client = working
				reconcileOnce(t, r, a)
				wantNoToolObjects(t, "once nothing was stuck", a, stuck, other)
			})
		}
	}
}

// T9.
func TestDisablingTheGatewayRemovesEveryBindingsObjects(t *testing.T) {
	twoShapes(t, "bindings-disable", func(t *testing.T, a *assaydv1alpha1.Agent, r *controller.AgentReconciler, first, second string) {
		r.Gateway = controller.GatewayConfig{}
		res, err := r.Reconcile(context.Background(), ctrl.Request{NamespacedName: client.ObjectKeyFromObject(a)})
		if err != nil {
			t.Fatal(err)
		}
		// Nothing watches the gateway's objects now, so the pass must repeat.
		if res.RequeueAfter == 0 || res.RequeueAfter > 5*time.Second {
			t.Errorf("the withdrawal is unfinished and the pass is repeated after %s", res.RequeueAfter)
		}
		wantServes(t, "with the gateway disabled", a, first, nothing)
		wantServes(t, "with the gateway disabled", a, second, nothing)
		gatewayReports(t, a, first, second)
		reconcileOnce(t, r, a)
		wantNoToolObjects(t, "after the withdrawal", a, first, second)
		if st := liveAgent(t, a).Status; st.ToolPolicy != nil || len(st.ToolPolicies) != 0 {
			t.Errorf("a finished withdrawal left a record: %+v, %+v", st.ToolPolicy, st.ToolPolicies)
		}
	})
}

// T9.
func TestMovingTheGatewayNamespaceMovesEveryBinding(t *testing.T) {
	twoShapes(t, "bindings-move", func(t *testing.T, a *assaydv1alpha1.Agent, r *controller.AgentReconciler, first, second string) {
		ctx := context.Background()
		newNS := newNamespace(t)
		edge := gatewayv1.Hostname("*." + controller.DefaultGatewayHostnameSuffix)
		if err := k8s.Create(ctx, &gatewayv1.Gateway{
			ObjectMeta: metav1.ObjectMeta{Name: suiteGatewayName, Namespace: newNS},
			Spec: gatewayv1.GatewaySpec{GatewayClassName: "agentgateway", Listeners: []gatewayv1.Listener{
				{Name: gatewayv1.SectionName(controller.GatewayListenerName), Port: 8080, Protocol: gatewayv1.HTTPProtocolType},
				{Name: "tools", Port: 8081, Protocol: gatewayv1.HTTPProtocolType},
				{Name: "edge", Port: 8080, Protocol: gatewayv1.HTTPProtocolType, Hostname: &edge},
			}},
		}); err != nil {
			t.Fatal(err)
		}
		for _, b := range a.Spec.Tools {
			mustCreateApprovedBackendIn(t, newNS, b.BackendRef.Name, "mcp.example.com", 8080)
		}
		moved := newGatewayReconciler(newNS, suiteGatewayName)
		reconcileOnce(t, moved, a)
		wantServes(t, "after the move", a, first, nothing)
		wantServes(t, "after the move", a, second, nothing)
		for _, p := range []string{first, second} {
			if getToolObject(t, newNS, a, p, &gatewayv1.HTTPRoute{}) {
				t.Errorf("binding %q has a route in the new namespace before the old one is withdrawn", p)
			}
		}
		gatewayReports(t, a, first, second)
		reconcileOnce(t, moved, a)
		reconcileOnce(t, moved, a)
		wantNoToolObjects(t, "after the old routes withdrew", a, first, second)
		for _, p := range []string{first, second} {
			if !getToolObject(t, newNS, a, p, &gatewayv1.HTTPRoute{}) {
				t.Errorf("binding %q has no route in the new namespace (%s)", p, toolReport(t, a))
			}
		}
	})
}

// T9. A withdrawal that waits still needs the intent it was published with.
func TestARecordKeepsTheIntentItNames(t *testing.T) {
	const name = "bindings-intent-kept"
	for _, n := range []string{"one", "two", "three"} {
		mustCreateApprovedBackend(t, name+"-"+n, n+".example.com", 8080)
	}
	ns := newNamespace(t)
	mustCreateSource(t, ns, "ConfigMap", "prompt", map[string]string{"P": "0"})
	a := mustCreateAgent(t, ns, name, func(a *assaydv1alpha1.Agent) {
		a.Spec.Expose = &assaydv1alpha1.ExposeSpec{A2A: &assaydv1alpha1.ExposeProtocol{Auth: "none"}}
		a.Spec.Runtime.EnvFrom = []corev1.EnvFromSource{{ConfigMapRef: &corev1.ConfigMapEnvSource{
			LocalObjectReference: corev1.LocalObjectReference{Name: "prompt"}}}}
		a.Spec.Tools = []assaydv1alpha1.ToolBinding{toolBindingOf("a", "claims", name+"-one", "echo")}
	})
	r, _ := createReconciler()
	promoteCandidate(t, r, a)
	acceptRoute(t, ns, name)
	passesWithReports(t, r, a, 3, "claims")
	wantServes(t, "at first", a, "claims", name+"-one: echo")
	first := liveAgent(t, a).Status
	digest, material := first.ActiveRevisionDigest, first.ToolPolicies[0].MaterialName

	// The gateway says nothing from here on, so the withdrawal cannot finish.
	for i := range 6 {
		mustEdit(t, a, func(a *assaydv1alpha1.Agent) {
			a.Spec.Runtime.Env = []corev1.EnvVar{{Name: "N", Value: strings.Repeat("n", i+1)}}
		})
		promoteCandidate(t, r, a)
	}
	st := liveAgent(t, a).Status
	if len(st.ToolPolicies) != 1 || st.ToolPolicies[0].ServingDigest != digest {
		t.Fatalf("setup: the record no longer names the first revision: %+v", st.ToolPolicies)
	}
	if st.ToolIntentChecksums[digest] == "" {
		t.Error("the intent checksum of a revision that a record names was pruned")
	}
	key := client.ObjectKey{Namespace: runNS(ns), Name: material}
	if err := k8s.Get(context.Background(), key, &corev1.ConfigMap{}); err != nil {
		t.Errorf("the recorded intent of a revision that a record names is gone: %v", err)
	}
}

// prunedToolPolicies is an API server whose Agent CRD predates
// status.toolPolicies: it drops the field on every read.
type prunedToolPolicies struct{ client.Client }

func (p prunedToolPolicies) Get(ctx context.Context, key client.ObjectKey, o client.Object, opts ...client.GetOption) error {
	err := p.Client.Get(ctx, key, o, opts...)
	if agent, ok := o.(*assaydv1alpha1.Agent); ok {
		agent.Status.ToolPolicies = nil
	}
	return err
}

// T10. Without the record a published route could never be withdrawn.
func TestAPrefixedBindingIsNotPublishedWithoutItsRecord(t *testing.T) {
	const name = "bindings-old-crd"
	mustCreateApprovedBackend(t, name+"-one", "one.example.com", 8080)
	mustCreateApprovedBackend(t, name+"-two", "two.example.com", 8080)
	a, r, _ := servedNoneAgent(t, name, func(a *assaydv1alpha1.Agent) {
		a.Spec.Tools = []assaydv1alpha1.ToolBinding{
			toolBindingOf("a", "", name+"-one", "echo"), toolBindingOf("b", "tickets", name+"-two", "make")}
	})
	r.Client = prunedToolPolicies{r.Client}
	for range 5 {
		_, _ = r.Reconcile(context.Background(), ctrl.Request{NamespacedName: client.ObjectKeyFromObject(a)})
		if got := serves(t, a, "tickets"); got != nothing && got != noRoute {
			t.Fatalf("a binding whose record is not kept serves %q", got)
		}
		gatewayReports(t, a, "", "tickets")
	}
	wantServes(t, "with a CRD that keeps its record", a, "", name+"-one: echo")
	c := condIs(t, a, assaydv1alpha1.CondToolPolicyApplied, metav1.ConditionFalse, controller.ReasonToolStatusNotKept)
	if !strings.Contains(c.Message, "hostPrefix tickets") {
		t.Errorf("the report does not name the binding: %s", c.Message)
	}
}

// T12. Each binding fails in turn, in two ways. Nothing about the failure is
// carried over to the other binding.
func TestAFailingBindingDoesNotKeepTheOthers(t *testing.T) {
	for _, failing := range []string{"", "tickets"} {
		other := map[string]string{"": "tickets", "tickets": ""}[failing]
		label := map[string]string{"": "without hostPrefix", "tickets": "hostPrefix tickets"}
		for how, reason := range map[string]string{
			"approval": controller.ReasonToolBackendNotReattested, "error": controller.ReasonToolPolicyUnverifiable,
		} {
			t.Run(label[failing]+" "+how, func(t *testing.T) {
				name := "bindings-" + how + "-" + map[string]string{"": "bare", "tickets": "prefixed"}[failing]
				backend := map[string]string{"": name + "-one", "tickets": name + "-two"}
				tools := map[string]string{"": "echo", "tickets": "make"}
				// The first revision has only the failing binding, the second
				// both, the other one with a tool the third takes away.
				a, r := bindingsAgent(t, name, toolBindingOf("a", failing, backend[failing], tools[failing]))
				alone := liveAgent(t, a).Status.ActiveRevisionDigest
				mustEdit(t, a, func(a *assaydv1alpha1.Agent) {
					a.Spec.Tools = append(a.Spec.Tools, toolBindingOf("b", other, backend[other], tools[other], "wide"))
				})
				promoteCandidate(t, r, a)
				passesWithReports(t, r, a, 5, "", "tickets")
				wantServes(t, "with both published", a, failing, backend[failing]+": "+tools[failing])
				wantServes(t, "with both published", a, other, backend[other]+": "+tools[other]+" wide")

				if how == "approval" {
					withdrawApproval(t, backend[failing])
				} else {
					r.Client = failingToolRead{Client: r.Client, policy: true,
						name: controller.ToolBindingObjectName(a.Name, a.Namespace, failing)}
				}
				reported := func(when, reason string) {
					t.Helper()
					c := condIs(t, a, assaydv1alpha1.CondToolPolicyApplied, metav1.ConditionFalse, reason)
					if !strings.Contains(c.Message, label[failing]+": cannot") && !strings.Contains(c.Message, label[failing]+": Backend") {
						t.Errorf("%s, the report does not say what is wrong with %s: %s", when, label[failing], c.Message)
					}
				}
				passesWithReports(t, r, a, 2, "", "tickets")
				reported("while one fails", reason)
				wantServes(t, "while the other one fails", a, other, backend[other]+": "+tools[other]+" wide")

				mustEdit(t, a, func(a *assaydv1alpha1.Agent) {
					i := slices.IndexFunc(a.Spec.Tools, func(b assaydv1alpha1.ToolBinding) bool { return b.HostPrefix == other })
					a.Spec.Tools[i].AllowedTools = []string{tools[other]}
				})
				promoteWithErrors(t, r, a)
				passesWithReports(t, r, a, 5, "", "tickets")
				wantServes(t, "after a promotion that narrows it", a, other, backend[other]+": "+tools[other])
				reported("after the promotion", reason)

				mustEdit(t, a, func(a *assaydv1alpha1.Agent) {
					a.Spec.Release = &assaydv1alpha1.ReleaseSpec{TargetRevisionDigest: alone}
				})
				for range 3 {
					passesWithReports(t, r, a, 0)
				}
				const gone = "the serving revision does not have this binding"
				if got := toolReport(t, a); !strings.Contains(got, label[other]+": "+gone+"; waiting for the Gateway to report withdrawal") {
					t.Errorf("the Gateway has not reported the withdrawal, and the report is %s", got)
				}
				passesWithReports(t, r, a, 5, "", "tickets")
				if got := toolReport(t, a); !strings.Contains(got, label[other]+": "+gone+", so its host serves nothing") {
					t.Errorf("the Gateway has reported the withdrawal, and the report is %s", got)
				}
				if got := liveAgent(t, a).Status.ActiveRevisionDigest; got != alone {
					t.Fatalf("setup: the pin did not take effect: %s", got)
				}
				if got := serves(t, a, other); got != nothing && got != noRoute {
					t.Errorf("pinned back to a revision without it, the host of binding %q still serves %q", other, got)
				}
				// The other one is no longer served, and the one without a
				// hostPrefix gives the condition its reason.
				if other == "" {
					reason = controller.ReasonToolPolicyPending
				}
				reported("after the pin", reason)
			})
		}
	}
}

// failingPolicyRead fails one read of one tool policy: the first is Hook A's
// check of the recorded publication, the second is Hook B's.
type failingPolicyRead struct {
	client.Client
	name        string
	fail, reads int
}

func (f *failingPolicyRead) Get(ctx context.Context, key client.ObjectKey, o client.Object, opts ...client.GetOption) error {
	if _, isPolicy := o.(*unstructured.Unstructured); isPolicy && key.Name == f.name {
		if f.reads++; f.reads == f.fail {
			return errors.New("injected read error")
		}
	}
	return f.Client.Get(ctx, key, o, opts...)
}

// One error in one pass. In the first step it ends the pass for that binding
// only, and what the other one needs is still done; in either step the pass is
// repeated soon, because no watch reports a failed read.
func TestOneFailedReadEndsOnlyThatBindingsPass(t *testing.T) {
	const name = "bindings-one-error"
	a, r := bindingsAgent(t, name, toolBindingOf("a", "", name+"-one", "echo"), toolBindingOf("b", "tickets", name+"-two", "make"))
	pass := func(fail int) *failingPolicyRead {
		t.Helper()
		working := r.Client
		defer func() { r.Client = working }()
		failing := &failingPolicyRead{Client: working, name: controller.ToolBindingObjectName(a.Name, a.Namespace, ""), fail: fail}
		r.Client = failing
		res, err := r.Reconcile(context.Background(), ctrl.Request{NamespacedName: client.ObjectKeyFromObject(a)})
		if err != nil {
			t.Fatal(err)
		}
		if res.RequeueAfter == 0 || res.RequeueAfter > 5*time.Second {
			t.Errorf("with read %d failing, the pass is repeated after %s", fail, res.RequeueAfter)
		}
		return failing
	}
	says := func(want string) {
		t.Helper()
		c := condIs(t, a, assaydv1alpha1.CondToolPolicyApplied, metav1.ConditionFalse, controller.ReasonToolPolicyUnverifiable)
		if !strings.HasPrefix(c.Message, "without hostPrefix: "+want) {
			t.Errorf("the report is %q; want it to begin with %q", c.Message, want)
		}
	}

	pass(2)
	says("cannot reconcile the tool publication")
	reconcileOnce(t, r, a)
	condIs(t, a, assaydv1alpha1.CondToolPolicyApplied, metav1.ConditionTrue, controller.ReasonToolBindingComplete)

	mustEdit(t, a, func(a *assaydv1alpha1.Agent) { a.Spec.Tools = a.Spec.Tools[:1] })
	if got := pass(1).reads; got != 1 {
		t.Errorf("after its check failed, the binding's policy was read %d more times in that pass", got-1)
	}
	says("cannot check or withdraw the recorded tool publication")
	wantServes(t, "removed while the other one's check fails", a, "tickets", nothing)
}

// promoteWithErrors is promoteCandidate for passes that return an error.
func promoteWithErrors(t *testing.T, r *controller.AgentReconciler, a *assaydv1alpha1.Agent) {
	t.Helper()
	passesWithReports(t, r, a, 2)
	candidate := liveAgent(t, a).Status
	if candidate.CandidateRevision == "" {
		t.Fatal("setup: the edit made no candidate")
	}
	markAvailable(t, a.Namespace, controller.WorkloadName(a.Name, candidate.CandidateRevision), 1)
	passesWithReports(t, r, a, 1)
	if got := liveAgent(t, a).Status.ActiveRevisionDigest; got != candidate.CandidateRevisionDigest {
		t.Fatalf("setup: the candidate was not promoted: %s is active", got)
	}
}

// T2's status half, with a withdrawal that cannot finish: the condition is
// judged by the records too, not by the spec alone.
func TestARemovedBindingIsReportedUntilItIsGone(t *testing.T) {
	const name = "bindings-removed"
	a, r := bindingsAgent(t, name, toolBindingOf("a", "", name+"-one", "echo"), toolBindingOf("b", "tickets", name+"-two", "make"))
	setHold(t, bindingRoute(t, a, "tickets"), true)
	mustEdit(t, a, func(a *assaydv1alpha1.Agent) { a.Spec.Tools = a.Spec.Tools[:1] })
	reconcileOnce(t, r, a)
	wantServes(t, "before the revision without it is promoted", a, "tickets", nothing)
	wantServes(t, "after the other was removed", a, "", name+"-one: echo")
	gatewayReports(t, a, "tickets")
	reconcileOnce(t, r, a)
	c := condIs(t, a, assaydv1alpha1.CondToolPolicyApplied, metav1.ConditionFalse, controller.ReasonToolBindingIncomplete)
	if !strings.Contains(c.Message, "hostPrefix tickets: ") || !strings.Contains(c.Message, "without hostPrefix: tool policy applied") {
		t.Errorf("the report does not give both bindings' states: %s", c.Message)
	}
	setHold(t, bindingRoute(t, a, "tickets"), false)
	reconcileOnce(t, r, a)
	reconcileOnce(t, r, a)
	wantNoToolObjects(t, "after the withdrawal", a, "tickets")
	c = condIs(t, a, assaydv1alpha1.CondToolPolicyApplied, metav1.ConditionTrue, controller.ReasonToolBindingComplete)
	if !strings.HasPrefix(c.Message, "tool policy applied for binding") {
		t.Errorf("a lone binding without hostPrefix is not reported in its own words: %s", c.Message)
	}
}
