// SPDX-FileCopyrightText: 2026 Quinyte
// SPDX-License-Identifier: Apache-2.0

package envtest

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"strings"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/util/wait"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	ctrlconfig "sigs.k8s.io/controller-runtime/pkg/config"
	metricsserver "sigs.k8s.io/controller-runtime/pkg/metrics/server"
	gatewayv1 "sigs.k8s.io/gateway-api/apis/v1"

	assaydv1alpha1 "github.com/Quinyte/assayd/api/v1alpha1"
	"github.com/Quinyte/assayd/internal/compiler"
	"github.com/Quinyte/assayd/internal/controller"
)

// Design 37: which Agents may call this one. The Gateway here is a fixture that
// only reports; test/e2e shows what a real one admits.

func callers(names ...string) []assaydv1alpha1.AgentCaller {
	var out []assaydv1alpha1.AgentCaller
	for _, n := range names {
		out = append(out, assaydv1alpha1.AgentCaller{Name: n})
	}
	return out
}

func agentsKey(t *testing.T, a *assaydv1alpha1.Agent) client.ObjectKey {
	t.Helper()
	name, err := compiler.AgentsRouteName(a.Name)
	if err != nil {
		t.Fatal(err)
	}
	return client.ObjectKey{Namespace: runNS(a.Namespace), Name: name}
}

func agentsRouteOf(t *testing.T, a *assaydv1alpha1.Agent) *gatewayv1.HTTPRoute {
	t.Helper()
	var rt gatewayv1.HTTPRoute
	if err := k8s.Get(context.Background(), agentsKey(t, a), &rt); apierrors.IsNotFound(err) {
		return nil
	} else if err != nil {
		t.Fatal(err)
	}
	return &rt
}

func agentsPolicyOf(t *testing.T, a *assaydv1alpha1.Agent) *unstructured.Unstructured {
	t.Helper()
	return policyExists(t, agentsKey(t, a).Namespace, agentsKey(t, a).Name)
}

// agentsForward reports whether the agents route sends calls anywhere.
func agentsForward(t *testing.T, a *assaydv1alpha1.Agent) bool {
	t.Helper()
	rt := agentsRouteOf(t, a)
	return rt != nil && len(rt.Spec.Rules) == 1 && len(rt.Spec.Rules[0].BackendRefs) == 1
}

// reportAgentsRoute and reportAgentsPolicy write what the Gateway writes for the
// objects as they now are.
func reportAgentsRoute(t *testing.T, a *assaydv1alpha1.Agent, accepted metav1.ConditionStatus) {
	t.Helper()
	rt := agentsRouteOf(t, a)
	if rt == nil {
		t.Fatal("there is no agents route to report on")
	}
	group, kind := gatewayv1.Group(gatewayv1.GroupName), gatewayv1.Kind("Gateway")
	ns, section := gatewayv1.Namespace(suiteGatewayNamespace), gatewayv1.SectionName("http")
	now, reason := metav1.Now(), "Accepted"
	if accepted == metav1.ConditionFalse {
		reason = "NotAllowedByListeners"
	}
	rt.Status.Parents = []gatewayv1.RouteParentStatus{{
		ParentRef: gatewayv1.ParentReference{Group: &group, Kind: &kind, Name: suiteGatewayName,
			Namespace: &ns, SectionName: &section},
		ControllerName: "agentgateway.dev/agentgateway",
		Conditions: []metav1.Condition{
			{Type: "Accepted", Status: accepted, Reason: reason, ObservedGeneration: rt.Generation, LastTransitionTime: now},
			{Type: "ResolvedRefs", Status: metav1.ConditionTrue, Reason: "ResolvedRefs", ObservedGeneration: rt.Generation, LastTransitionTime: now},
		},
	}}
	if err := k8s.Status().Update(context.Background(), rt); err != nil {
		t.Fatal(err)
	}
}

func reportAgentsPolicy(t *testing.T, a *assaydv1alpha1.Agent, accepted, reason, attached string) {
	t.Helper()
	p := agentsPolicyOf(t, a)
	if p == nil {
		t.Fatal("there is no agents policy to report on")
	}
	cond := func(typ, status, reason string) map[string]any {
		return map[string]any{"type": typ, "status": status, "reason": reason, "message": reason,
			"lastTransitionTime": metav1.Now().UTC().Format(time.RFC3339), "observedGeneration": p.GetGeneration()}
	}
	p.Object["status"] = map[string]any{"ancestors": []any{map[string]any{
		"ancestorRef": map[string]any{"group": gatewayv1.GroupName, "kind": "Gateway",
			"name": suiteGatewayName, "namespace": suiteGatewayNamespace},
		"controllerName": "agentgateway.dev/agentgateway",
		"conditions":     []any{cond("Accepted", accepted, reason), cond("Attached", attached, "Attached")},
	}}}
	if err := k8s.Status().Update(context.Background(), p); err != nil {
		t.Fatal(err)
	}
}

// acceptAgents plays the Gateway accepting whatever is there, one report a pass.
func acceptAgents(t *testing.T, r *controller.AgentReconciler, a *assaydv1alpha1.Agent) {
	t.Helper()
	for range 5 {
		reconcileOnce(t, r, a)
		if agentsRouteOf(t, a) != nil {
			reportAgentsRoute(t, a, metav1.ConditionTrue)
		}
		if agentsPolicyOf(t, a) != nil {
			reportAgentsPolicy(t, a, "True", "Valid", "True")
		}
	}
	reconcileOnce(t, r, a)
}

// listingAgent is an API-key Agent that lists callers, serving at its own
// address. Its agents route is not published yet.
func listingAgent(t *testing.T, name string, names ...string) (*assaydv1alpha1.Agent, *controller.AgentReconciler, *stubProber) {
	t.Helper()
	a := mustCreateAgent(t, newNamespace(t), name, func(a *assaydv1alpha1.Agent) {
		a.Spec.Expose = &assaydv1alpha1.ExposeSpec{A2A: &assaydv1alpha1.ExposeProtocol{
			Auth: "apikey", AgentCallers: callers(names...)}}
	})
	r, stub := createReconciler()
	r.ToolCallerKeys = callerKeys("one")
	promote(t, r, a)
	driveToServed(t, r, stub, a)
	return liveAgent(t, a), r, stub
}

// calledAgent is listingAgent with its agents route published.
func calledAgent(t *testing.T, name string, names ...string) (*assaydv1alpha1.Agent, *controller.AgentReconciler, *stubProber) {
	t.Helper()
	a, r, stub := listingAgent(t, name, names...)
	acceptAgents(t, r, a)
	if !agentsForward(t, a) {
		t.Fatalf("setup: the agents route was not published: %+v",
			condition(liveAgent(t, a), assaydv1alpha1.CondAgentCallersApplied))
	}
	callersAre(t, a, metav1.ConditionTrue, controller.ReasonAgentCallersApplied)
	return liveAgent(t, a), r, stub
}

func editAgent(t *testing.T, a *assaydv1alpha1.Agent, edit func(*assaydv1alpha1.Agent)) {
	t.Helper()
	live := liveAgent(t, a)
	edit(live)
	if err := k8s.Update(context.Background(), live); err != nil {
		t.Fatal(err)
	}
}

// callersAre reads AgentCallersApplied of an Agent that serves. Design 37 §3:
// whatever it says, Ready stays True.
func callersAre(t *testing.T, a *assaydv1alpha1.Agent, status metav1.ConditionStatus, reason string) *metav1.Condition {
	t.Helper()
	c := condIs(t, a, assaydv1alpha1.CondAgentCallersApplied, status, reason)
	if ready := condition(liveAgent(t, a), assaydv1alpha1.CondReady); ready == nil || ready.Status != metav1.ConditionTrue {
		t.Errorf("beside %s/%s, Ready is %+v", status, reason, ready)
	}
	return c
}

func TestListedAgentsGetARouteOfTheirOwnOnlyOnceItsCheckIsInForce(t *testing.T) {
	a, r, _ := listingAgent(t, "callee-first", "orders", "billing")
	own := servingRoute(t, a.Namespace, a.Name)
	authName, _ := compiler.AuthPolicyName(a.Name)
	auth := policyExists(t, runNS(a.Namespace), authName)

	rt, p := agentsRouteOf(t, a), agentsPolicyOf(t, a)
	if rt == nil || p == nil {
		t.Fatal("the route and its policy were not prepared")
	}
	host := a.Name + "." + a.Namespace + ".agents." + controller.DefaultGatewayHostnameSuffix
	if !reflect.DeepEqual(rt.Spec.Hostnames, []gatewayv1.Hostname{gatewayv1.Hostname(host)}) {
		t.Errorf("the route answers at %v, want %s", rt.Spec.Hostnames, host)
	}
	account := "system:serviceaccount:" + runNS(a.Namespace) + ":assayd-agent-"
	wantRule := fmt.Sprintf(`jwt.iss == "https://kubernetes.default.svc" && jwt.sub in ["%sbilling", "%sorders"] && "%s" in jwt.aud`,
		account, account, host)
	if rule, keys := callerCheckIn(t, p); rule != wantRule || keys != callerKeys("one").keys.JWKS {
		t.Errorf("the policy checks\n%s\nwith keys %s, want\n%s", rule, keys, wantRule)
	}
	wantTarget := []any{map[string]any{"group": gatewayv1.GroupName, "kind": "HTTPRoute", "name": rt.Name}}
	if got, _, _ := unstructured.NestedSlice(p.Object, "spec", "targetRefs"); !reflect.DeepEqual(got, wantTarget) {
		t.Errorf("the policy targets %v, want %v", got, wantTarget)
	}
	mode, _, _ := unstructured.NestedString(p.Object, "spec", "traffic", "jwtAuthentication", "mode")
	action, _, _ := unstructured.NestedString(p.Object, "spec", "traffic", "authorization", "action")
	if mode != "Strict" || action != "Require" {
		t.Errorf("the policy is %s/%s, want Strict/Require", mode, action)
	}

	// Neither report alone publishes it.
	unpublished := func(when string) {
		t.Helper()
		reconcileOnce(t, r, a)
		if agentsForward(t, a) {
			t.Fatalf("%s, the route already forwards", when)
		}
		callersAre(t, a, metav1.ConditionFalse, controller.ReasonAgentCallersPending)
	}
	unpublished("before any report")
	reportAgentsRoute(t, a, metav1.ConditionTrue)
	unpublished("with only the route accepted")
	reportAgentsPolicy(t, a, "True", "Valid", "True")
	reconcileOnce(t, r, a)
	if !agentsForward(t, a) {
		t.Fatal("the route was not published once the Gateway accepted it and its policy")
	}
	callersAre(t, a, metav1.ConditionFalse, controller.ReasonAgentCallersPending)
	reportAgentsRoute(t, a, metav1.ConditionTrue)
	reconcileOnce(t, r, a)
	c := callersAre(t, a, metav1.ConditionTrue, controller.ReasonAgentCallersApplied)
	if want := "these Agents of namespace " + a.Namespace + " may call this one, at host " + host + ": orders, billing"; c.Message != want {
		t.Errorf("message %q, want %q", c.Message, want)
	}

	rt, p = agentsRouteOf(t, a), agentsPolicyOf(t, a)
	if !reflect.DeepEqual(rt.Spec.Rules, own.Spec.Rules) || !reflect.DeepEqual(rt.Spec.ParentRefs, own.Spec.ParentRefs) {
		t.Errorf("the agents route sends calls to %+v, the Agent's own to %+v", rt.Spec, own.Spec)
	}
	rec := liveAgent(t, a).Status.AgentCallers
	if rec == nil || rec.RouteName != rt.Name || rec.RouteUID != rt.UID || rec.PolicyName != p.GetName() ||
		rec.PolicyUID != p.GetUID() || rec.PolicySpecChecksum == "" {
		t.Errorf("the record is %+v, want route %s/%s and policy %s/%s", rec, rt.Name, rt.UID, p.GetName(), p.GetUID())
	}

	// The Agent's own address is as it was, and a settled Agent writes nothing.
	if got := servingRoute(t, a.Namespace, a.Name); !reflect.DeepEqual(got.Spec, own.Spec) || got.Generation != own.Generation {
		t.Error("the Agent's own route changed")
	}
	if got := policyExists(t, runNS(a.Namespace), authName); got == nil || got.GetGeneration() != auth.GetGeneration() {
		t.Error("the Agent's API-key policy changed")
	}
	counter := &countingClient{Client: r.Client}
	r.Client = counter
	reconcileOnce(t, r, a)
	if n := counter.count(); n != 0 {
		t.Errorf("a pass over an unchanged Agent made %d writes", n)
	}
}

func TestAnAgentWithoutAListHasNoAgentsRouteAndNoCondition(t *testing.T) {
	a, r, _ := servedAPIKeyAgent(t, "callee-none")
	r.ToolCallerKeys = callerKeys("one")
	reconcileOnce(t, r, a)
	if agentsRouteOf(t, a) != nil || agentsPolicyOf(t, a) != nil {
		t.Error("an agents route or policy was made for an Agent that lists nobody")
	}
	if live := liveAgent(t, a); live.Status.AgentCallers != nil || condition(live, assaydv1alpha1.CondAgentCallersApplied) != nil {
		t.Errorf("status speaks of a caller list: %+v", live.Status)
	}
}

func TestNoAgentsRouteIsMadeBeforeTheOperatorHasTheClustersKeys(t *testing.T) {
	a := mustCreateAgent(t, newNamespace(t), "callee-keyless", func(a *assaydv1alpha1.Agent) {
		a.Spec.Expose = &assaydv1alpha1.ExposeSpec{A2A: &assaydv1alpha1.ExposeProtocol{
			Auth: "apikey", AgentCallers: callers("orders")}}
	})
	r, stub := createReconciler()
	r.ToolCallerKeys = fixedCallerKeys{}
	promote(t, r, a)
	driveToServed(t, r, stub, a)
	if agentsRouteOf(t, a) != nil || agentsPolicyOf(t, a) != nil {
		t.Error("an agents route or policy was made with no keys to check a token with")
	}
	callersAre(t, a, metav1.ConditionFalse, controller.ReasonCallerKeysUnavailable)
	// It is not a reason to stop serving API-key callers.
	condIs(t, a, assaydv1alpha1.CondReady, metav1.ConditionTrue, condition(liveAgent(t, a), assaydv1alpha1.CondReady).Reason)

	r.ToolCallerKeys = callerKeys("one")
	acceptAgents(t, r, a)
	if !agentsForward(t, a) {
		t.Error("the route was not published once the keys were read")
	}
}

// An operator that restarts has no keys until its first read. A published route
// stays, checked by the policy it was published with.
func TestARestartWithoutKeysKeepsAPublishedAgentsRoute(t *testing.T) {
	a, r, _ := calledAgent(t, "callee-restart", "orders")
	before := agentsPolicyOf(t, a)
	r.ToolCallerKeys = fixedCallerKeys{}
	reconcileOnce(t, r, a)
	if !agentsForward(t, a) {
		t.Fatal("the route was withdrawn for want of a fresh read of the keys")
	}
	if got := agentsPolicyOf(t, a); got.GetGeneration() != before.GetGeneration() || got.GetUID() != before.GetUID() {
		t.Error("the policy changed")
	}
	c := callersAre(t, a, metav1.ConditionTrue, controller.ReasonAgentCallersApplied)
	if !strings.Contains(c.Message, "no fresh read of the cluster's token keys") {
		t.Errorf("message %q does not say that the keys are the last ones read", c.Message)
	}

	// The same restart with a caller removed still withdraws and republishes.
	editAgent(t, a, func(a *assaydv1alpha1.Agent) { a.Spec.Expose.A2A.AgentCallers = callers("billing") })
	reconcileOnce(t, r, a)
	if agentsForward(t, a) {
		t.Fatal("a route whose list changed still forwards")
	}
	acceptAgents(t, r, a)
	rule, keys := callerCheckIn(t, agentsPolicyOf(t, a))
	if !agentsForward(t, a) || strings.Contains(rule, "assayd-agent-orders") || keys != callerKeys("one").keys.JWKS {
		t.Errorf("forwards=%v with rule %s and keys %s", agentsForward(t, a), rule, keys)
	}
}

// With no keys of its own the operator takes them from the recorded policy, and
// from no other: a policy edited meanwhile may hold anybody's.
func TestARestartWithoutKeysTakesNoneFromAnEditedPolicy(t *testing.T) {
	a, r, _ := calledAgent(t, "callee-planted", "orders")
	p := agentsPolicyOf(t, a)
	providers, _, _ := unstructured.NestedSlice(p.Object, "spec", "traffic", "jwtAuthentication", "providers")
	providers[0].(map[string]any)["jwks"] = map[string]any{"inline": callerKeys("planted").keys.JWKS}
	if err := unstructured.SetNestedSlice(p.Object, providers, "spec", "traffic", "jwtAuthentication", "providers"); err != nil {
		t.Fatal(err)
	}
	if err := k8s.Update(context.Background(), p); err != nil {
		t.Fatal(err)
	}
	r.ToolCallerKeys = fixedCallerKeys{}
	reconcileOnce(t, r, a)
	if agentsForward(t, a) {
		t.Error("the route forwards behind keys the operator did not write")
	}
	callersAre(t, a, metav1.ConditionFalse, controller.ReasonCallerKeysUnavailable)
}

// Whatever the published policy no longer says, or no longer is, ends the
// route's forwarding in the same pass, before the new policy is written.
func TestAPublishedAgentsRouteIsWithdrawnBeforeItsPolicyChanges(t *testing.T) {
	ctx := context.Background()
	for name, change := range map[string]func(t *testing.T, a *assaydv1alpha1.Agent, r *controller.AgentReconciler){
		"a removed caller": func(t *testing.T, a *assaydv1alpha1.Agent, _ *controller.AgentReconciler) {
			editAgent(t, a, func(a *assaydv1alpha1.Agent) { a.Spec.Expose.A2A.AgentCallers = callers("billing") })
		},
		"an added caller": func(t *testing.T, a *assaydv1alpha1.Agent, _ *controller.AgentReconciler) {
			editAgent(t, a, func(a *assaydv1alpha1.Agent) {
				a.Spec.Expose.A2A.AgentCallers = callers("orders", "billing", "stock")
			})
		},
		"new keys": func(_ *testing.T, _ *assaydv1alpha1.Agent, r *controller.AgentReconciler) {
			r.ToolCallerKeys = callerKeys("two")
		},
		"an edited policy": func(t *testing.T, a *assaydv1alpha1.Agent, _ *controller.AgentReconciler) {
			p := agentsPolicyOf(t, a)
			if err := unstructured.SetNestedField(p.Object, "Permissive", "spec", "traffic", "jwtAuthentication", "mode"); err != nil {
				t.Fatal(err)
			}
			if err := k8s.Update(ctx, p); err != nil {
				t.Fatal(err)
			}
		},
		"a deleted policy": func(t *testing.T, a *assaydv1alpha1.Agent, _ *controller.AgentReconciler) {
			if err := k8s.Delete(ctx, agentsPolicyOf(t, a)); err != nil {
				t.Fatal(err)
			}
		},
		"a replaced policy": func(t *testing.T, a *assaydv1alpha1.Agent, _ *controller.AgentReconciler) {
			p := agentsPolicyOf(t, a)
			if err := k8s.Delete(ctx, p); err != nil {
				t.Fatal(err)
			}
			p.SetUID("")
			p.SetResourceVersion("")
			if err := k8s.Create(ctx, p); err != nil {
				t.Fatal(err)
			}
		},
		"a relabelled policy": func(t *testing.T, a *assaydv1alpha1.Agent, _ *controller.AgentReconciler) {
			p := agentsPolicyOf(t, a)
			p.SetLabels(map[string]string{controller.LabelAgentUID: "another"})
			if err := k8s.Update(ctx, p); err != nil {
				t.Fatal(err)
			}
		},
		"an edited route": func(t *testing.T, a *assaydv1alpha1.Agent, _ *controller.AgentReconciler) {
			rt := agentsRouteOf(t, a)
			rt.Spec.Hostnames = append(rt.Spec.Hostnames, "elsewhere.example.com")
			if err := k8s.Update(ctx, rt); err != nil {
				t.Fatal(err)
			}
		},
		"a replaced route": func(t *testing.T, a *assaydv1alpha1.Agent, _ *controller.AgentReconciler) {
			rt := agentsRouteOf(t, a)
			if err := k8s.Delete(ctx, rt); err != nil {
				t.Fatal(err)
			}
			rt.UID, rt.ResourceVersion = "", ""
			if err := k8s.Create(ctx, rt); err != nil {
				t.Fatal(err)
			}
		},
	} {
		t.Run(name, func(t *testing.T) {
			a, r, _ := calledAgent(t, "callee-change", "orders", "billing")
			revision := liveAgent(t, a).Status.ActiveRevision
			change(t, a, r)
			policy := agentsPolicyOf(t, a)
			reconcileOnce(t, r, a)
			if agentsForward(t, a) {
				t.Fatal("the route still forwards")
			}
			callersAre(t, a, metav1.ConditionFalse, controller.ReasonAgentCallersPending)
			// The Gateway has not reported the withdrawal, so callers may still
			// get through on the old policy: it stays.
			if got := agentsPolicyOf(t, a); policy != nil && got.GetGeneration() != policy.GetGeneration() {
				t.Error("the policy changed before the Gateway reported the withdrawal")
			}

			acceptAgents(t, r, a)
			if !agentsForward(t, a) {
				t.Fatalf("the route did not come back: %+v", condition(liveAgent(t, a), assaydv1alpha1.CondAgentCallersApplied))
			}
			rule, keys := callerCheckIn(t, agentsPolicyOf(t, a))
			current, _ := r.ToolCallerKeys.Current()
			for _, listed := range []string{"orders", "billing", "stock"} {
				want := false
				for _, c := range liveAgent(t, a).Spec.Expose.A2A.AgentCallers {
					want = want || c.Name == listed
				}
				if strings.Contains(rule, ":assayd-agent-"+listed+`"`) != want {
					t.Errorf("rule %s, want %s listed: %v", rule, listed, want)
				}
			}
			// Removing the list later finds the policy by this label.
			if got := agentsPolicyOf(t, a).GetLabels()[controller.LabelAgentUID]; got != string(a.UID) {
				t.Errorf("the policy is labelled for Agent %s, want %s", got, a.UID)
			}
			mode, _, _ := unstructured.NestedString(agentsPolicyOf(t, a).Object, "spec", "traffic", "jwtAuthentication", "mode")
			if keys != current.JWKS || mode != "Strict" || len(agentsRouteOf(t, a).Spec.Hostnames) != 1 {
				t.Errorf("republished with keys %s, mode %s and hosts %v", keys, mode, agentsRouteOf(t, a).Spec.Hostnames)
			}
			if live := liveAgent(t, a); live.Status.ActiveRevision != revision || live.Status.CandidateRevision != "" {
				t.Errorf("the change made a revision: active %s, candidate %q", live.Status.ActiveRevision, live.Status.CandidateRevision)
			}
		})
	}
}

// A policy that is going still checks callers. The route is withdrawn before it
// is gone, not after.
func TestAPolicyBeingDeletedWithdrawsTheAgentsRoute(t *testing.T) {
	ctx := context.Background()
	a, r, _ := calledAgent(t, "callee-going", "orders")
	hold := func(finalizers ...string) {
		t.Helper()
		p := agentsPolicyOf(t, a)
		p.SetFinalizers(finalizers)
		if err := k8s.Update(ctx, p); err != nil {
			t.Fatal(err)
		}
	}
	hold("assayd.test/hold")
	if err := k8s.Delete(ctx, agentsPolicyOf(t, a)); err != nil {
		t.Fatal(err)
	}
	reconcileOnce(t, r, a)
	if agentsForward(t, a) {
		t.Error("the route still forwards behind a policy that is being deleted")
	}
	hold()
	acceptAgents(t, r, a)
	if !agentsForward(t, a) {
		t.Error("the route did not come back with a new policy")
	}
}

// Order in the list means nothing, so changing it interrupts nobody.
func TestReorderingTheListKeepsTheAgentsRoute(t *testing.T) {
	a, r, _ := calledAgent(t, "callee-order", "orders", "billing")
	before := agentsRouteOf(t, a).Generation
	editAgent(t, a, func(a *assaydv1alpha1.Agent) { a.Spec.Expose.A2A.AgentCallers = callers("billing", "orders") })
	reconcileOnce(t, r, a)
	if !agentsForward(t, a) || agentsRouteOf(t, a).Generation != before {
		t.Error("reordering the list touched the route")
	}
	callersAre(t, a, metav1.ConditionTrue, controller.ReasonAgentCallersApplied)
}

// A new revision that cannot be built ends the pass early. A caller removed in
// the same edit is refused all the same, and so is a token whose key the cluster
// dropped meanwhile.
func TestARemovedCallerIsRefusedWhileTheSpecCannotBeResolved(t *testing.T) {
	for name, change := range map[string]func(*assaydv1alpha1.Agent, *controller.AgentReconciler){
		"a removed caller": func(a *assaydv1alpha1.Agent, _ *controller.AgentReconciler) {
			a.Spec.Expose.A2A.AgentCallers = callers("billing")
		},
		"new keys": func(_ *assaydv1alpha1.Agent, r *controller.AgentReconciler) { r.ToolCallerKeys = callerKeys("two") },
	} {
		t.Run(name, func(t *testing.T) {
			a, r, _ := calledAgent(t, "callee-unresolved", "orders", "billing")
			unresolved := func() {
				_, _ = r.Reconcile(context.Background(), ctrl.Request{NamespacedName: client.ObjectKeyFromObject(a)})
			}
			editAgent(t, a, func(a *assaydv1alpha1.Agent) { a.Spec.Runtime.Env = append(a.Spec.Runtime.Env, absentSecret()) })
			unresolved()
			if !agentsForward(t, a) {
				t.Fatal("the route was withdrawn although only the rest of the spec changed")
			}
			editAgent(t, a, func(live *assaydv1alpha1.Agent) { change(live, r) })
			unresolved()
			if agentsForward(t, a) {
				t.Fatal("the route still forwards, because the rest of the spec does not resolve")
			}
			condIs(t, a, assaydv1alpha1.CondAgentCallersApplied, metav1.ConditionFalse, controller.ReasonAgentCallersPending)
		})
	}
}

// Section 4: an edit to the list, or new keys, interrupts the calling Agents and
// nobody else. The API-key route and policy are not even written.
func TestAnEditToTheListLeavesTheAPIKeyCallersAlone(t *testing.T) {
	a, r, _ := calledAgent(t, "callee-ownkeys", "orders", "billing")
	name, err := compiler.AuthPolicyName(a.Name)
	if err != nil {
		t.Fatal(err)
	}
	own, auth := servingRoute(t, a.Namespace, a.Name), policyExists(t, runNS(a.Namespace), name)
	for _, change := range []func(){
		func() {
			editAgent(t, a, func(a *assaydv1alpha1.Agent) { a.Spec.Expose.A2A.AgentCallers = callers("billing") })
		},
		func() { r.ToolCallerKeys = callerKeys("two") },
	} {
		change()
		reconcileOnce(t, r, a)
		if agentsForward(t, a) {
			t.Fatal("setup: the agents route was not withdrawn")
		}
		acceptAgents(t, r, a)
		if !agentsForward(t, a) {
			t.Fatal("setup: the agents route did not come back")
		}
		if got := servingRoute(t, a.Namespace, a.Name); got.UID != own.UID || got.Generation != own.Generation {
			t.Error("the Agent's own route was written")
		}
		if got := policyExists(t, runNS(a.Namespace), name); got == nil || got.GetUID() != auth.GetUID() || got.GetGeneration() != auth.GetGeneration() {
			t.Error("the Agent's API-key policy was written")
		}
	}
}

// A1: a Gateway that has not reported yet has refused nothing.
func TestAPublishedAgentsRouteStaysWhileTheGatewayHasNotReported(t *testing.T) {
	for name, silence := range map[string]func(*testing.T, *assaydv1alpha1.Agent){
		"on the policy": func(t *testing.T, a *assaydv1alpha1.Agent) {
			p := agentsPolicyOf(t, a)
			unstructured.RemoveNestedField(p.Object, "status")
			if err := k8s.Status().Update(context.Background(), p); err != nil {
				t.Fatal(err)
			}
			if _, found, _ := unstructured.NestedSlice(agentsPolicyOf(t, a).Object, "status", "ancestors"); found {
				t.Fatal("setup: the policy still has a report")
			}
		},
		"on the route": func(t *testing.T, a *assaydv1alpha1.Agent) {
			rt := agentsRouteOf(t, a)
			rt.Status.Parents = []gatewayv1.RouteParentStatus{}
			if err := k8s.Status().Update(context.Background(), rt); err != nil {
				t.Fatal(err)
			}
		},
	} {
		t.Run(name, func(t *testing.T) {
			a, r, _ := calledAgent(t, "callee-unreported", "orders")
			silence(t, a)
			for range 2 {
				reconcileOnce(t, r, a)
			}
			if !agentsForward(t, a) {
				t.Error("the route was withdrawn although the Gateway refused nothing")
			}
			callersAre(t, a, metav1.ConditionFalse, controller.ReasonAgentCallersPending)
		})
	}
}

// The same pass says so when it could not check the route, without the raw error.
func TestAPassThatEndsEarlyReportsAnUncheckedAgentsRoute(t *testing.T) {
	a, r, _ := calledAgent(t, "callee-unread", "orders")
	editAgent(t, a, func(a *assaydv1alpha1.Agent) {
		a.Spec.Runtime.Env = append(a.Spec.Runtime.Env, absentSecret())
	})
	r.Reader = gatewayUnreadable{Reader: k8s, err: errors.New("refused by the test")}
	_, _ = r.Reconcile(context.Background(), ctrl.Request{NamespacedName: client.ObjectKeyFromObject(a)})
	if !agentsForward(t, a) {
		t.Error("the route was withdrawn because the Gateway could not be read")
	}
	c := condIs(t, a, assaydv1alpha1.CondAgentCallersApplied, metav1.ConditionFalse, controller.ReasonAgentCallersUnverifiable)
	if !strings.Contains(c.Message, "could not be checked") || strings.Contains(c.Message, "refused by the test") {
		t.Errorf("message %q does not say that the route was not checked, or repeats the raw error", c.Message)
	}
}

// The names are recorded before either object exists, so that an operator that
// stops in between leaves nothing it does not know of.
func TestTheAgentsRouteIsRecordedBeforeItIsMade(t *testing.T) {
	a := mustCreateAgent(t, newNamespace(t), "callee-recorded", func(a *assaydv1alpha1.Agent) {
		a.Spec.Expose = &assaydv1alpha1.ExposeSpec{A2A: &assaydv1alpha1.ExposeProtocol{
			Auth: "apikey", AgentCallers: callers("orders")}}
	})
	r, stub := createReconciler()
	r.ToolCallerKeys = fixedCallerKeys{}
	promote(t, r, a)
	driveToServed(t, r, stub, a)
	name := agentsKey(t, a).Name
	r.ToolCallerKeys = callerKeys("one")
	watched := &beforeRouteCreate{Client: r.Client, name: name, look: func() {
		if rec := liveAgent(t, a).Status.AgentCallers; rec == nil || rec.RouteName != name || rec.PolicyName != name {
			t.Errorf("the route is created with the record %+v", rec)
		}
	}}
	r.Client = watched
	reconcileOnce(t, r, a)
	if !watched.looked {
		t.Error("setup: the route was not created")
	}
}

type beforeRouteCreate struct {
	client.Client
	name   string
	look   func()
	looked bool
}

func (b *beforeRouteCreate) Create(ctx context.Context, o client.Object, opts ...client.CreateOption) error {
	if _, ok := o.(*gatewayv1.HTTPRoute); ok && o.GetName() == b.name {
		b.looked = true
		b.look()
	}
	return b.Client.Create(ctx, o, opts...)
}

func TestRemovingTheListRemovesTheRouteThenItsPolicy(t *testing.T) {
	ctx := context.Background()
	a, r, _ := calledAgent(t, "callee-remove", "orders")
	editAgent(t, a, func(a *assaydv1alpha1.Agent) { a.Spec.Expose.A2A.AgentCallers = nil })
	reconcileOnce(t, r, a)
	if agentsForward(t, a) {
		t.Fatal("the route still forwards")
	}
	if agentsRouteOf(t, a) == nil || agentsPolicyOf(t, a) == nil {
		t.Fatal("the route or its policy went before the Gateway reported the withdrawal")
	}
	c := callersAre(t, a, metav1.ConditionFalse, controller.ReasonAgentCallersPending)
	if !strings.Contains(c.Message, "lists no callers") {
		t.Errorf("message %q", c.Message)
	}

	// A route that something else holds keeps its policy.
	setHold(t, agentsRouteOf(t, a), true)
	reportAgentsRoute(t, a, metav1.ConditionTrue)
	reconcileOnce(t, r, a)
	if rt := agentsRouteOf(t, a); rt == nil || rt.DeletionTimestamp.IsZero() || agentsPolicyOf(t, a) == nil {
		t.Fatal("want a route being deleted and a policy still on it")
	}
	held := agentsRouteOf(t, a)
	held.Finalizers = nil
	if err := k8s.Update(ctx, held); err != nil {
		t.Fatal(err)
	}
	// A policy that something else holds is waited for and named.
	setHold(t, agentsPolicyOf(t, a), true)
	reconcileOnce(t, r, a)
	c = callersAre(t, a, metav1.ConditionFalse, controller.ReasonAgentCallersPending)
	if policy := agentsPolicyOf(t, a); agentsRouteOf(t, a) != nil || policy == nil || !strings.Contains(c.Message, "AgentgatewayPolicy "+policy.GetNamespace()+"/"+policy.GetName()) {
		t.Fatalf("message %q, want the route gone and the held policy named", c.Message)
	}
	setHold(t, agentsPolicyOf(t, a), false)
	reconcileOnce(t, r, a)
	if agentsRouteOf(t, a) != nil || agentsPolicyOf(t, a) != nil {
		t.Error("the route or its policy is still there")
	}
	if live := liveAgent(t, a); live.Status.AgentCallers != nil || condition(live, assaydv1alpha1.CondAgentCallersApplied) != nil {
		t.Errorf("status still speaks of the list: %+v", live.Status.AgentCallers)
	}
	if !routePublished(t, a.Namespace, a.Name) {
		t.Error("the Agent's own route was withdrawn too")
	}
}

func TestDisablingTheGatewayRemovesTheAgentsRoute(t *testing.T) {
	a, r, _ := calledAgent(t, "callee-gwoff", "orders")
	r.Gateway = controller.GatewayConfig{}
	reconcileOnce(t, r, a)
	if agentsForward(t, a) {
		t.Fatal("the route still forwards")
	}
	callersAre(t, a, metav1.ConditionFalse, controller.ReasonGatewayDisabled)
	if agentsRouteOf(t, a) != nil {
		reportAgentsRoute(t, a, metav1.ConditionTrue)
	}
	reconcileOnce(t, r, a)
	if agentsRouteOf(t, a) != nil || agentsPolicyOf(t, a) != nil || liveAgent(t, a).Status.AgentCallers != nil {
		t.Error("the route, its policy or their record is still there")
	}
	reconcileOnce(t, r, a)
	callersAre(t, a, metav1.ConditionFalse, controller.ReasonGatewayDisabled)
}

// While the route could not be withdrawn, no message says that nobody can call.
func TestARouteThatCannotBeRemovedIsNotReportedAsClosed(t *testing.T) {
	for name, change := range map[string]func(*testing.T, *assaydv1alpha1.Agent, *controller.AgentReconciler){
		"the gateway is disabled": func(_ *testing.T, _ *assaydv1alpha1.Agent, r *controller.AgentReconciler) { r.Gateway.Enabled = false },
		"lists no callers": func(t *testing.T, a *assaydv1alpha1.Agent, _ *controller.AgentReconciler) {
			editAgent(t, a, func(a *assaydv1alpha1.Agent) { a.Spec.Expose.A2A.AgentCallers = nil })
		},
	} {
		t.Run(name, func(t *testing.T) {
			a, r, _ := calledAgent(t, "callee-unremoved", "orders")
			change(t, a, r)
			r.Client = &failRouteUpdate{Client: r.Client, name: agentsKey(t, a).Name, err: errors.New("refused by the test")}
			_, _ = r.Reconcile(context.Background(), ctrl.Request{NamespacedName: client.ObjectKeyFromObject(a)})
			if !agentsForward(t, a) {
				t.Fatal("setup: the route was withdrawn")
			}
			c := callersAre(t, a, metav1.ConditionFalse, controller.ReasonAgentCallersUnverifiable)
			if !strings.Contains(c.Message, name) || !strings.Contains(c.Message, "may still take calls") ||
				strings.Contains(c.Message, "no Agent can call") || strings.Contains(c.Message, "refused by the test") {
				t.Errorf("message %q", c.Message)
			}
		})
	}
}

// Once the route is gone nothing can be called there, so a policy that cannot be
// deleted is not reported as a route that may take calls.
func TestAPolicyThatCannotBeDeletedIsNotReportedAsAnOpenRoute(t *testing.T) {
	a, r, _ := calledAgent(t, "callee-policyleft", "orders")
	editAgent(t, a, func(a *assaydv1alpha1.Agent) { a.Spec.Expose.A2A.AgentCallers = nil })
	reconcileOnce(t, r, a)
	reportAgentsRoute(t, a, metav1.ConditionTrue)
	refusing := &failPolicyDelete{Client: r.Client}
	r.Client = refusing
	reconcileOnce(t, r, a)
	if !refusing.failed || agentsRouteOf(t, a) != nil || agentsPolicyOf(t, a) == nil {
		t.Fatalf("setup: delete refused %v, route %v, policy %v", refusing.failed, agentsRouteOf(t, a), agentsPolicyOf(t, a))
	}
	c := callersAre(t, a, metav1.ConditionFalse, controller.ReasonAgentCallersPending)
	if !strings.Contains(c.Message, "route for other Agents is gone") || !strings.Contains(c.Message, "policy could not be deleted (an error of another class)") {
		t.Errorf("message %q", c.Message)
	}
	reconcileOnce(t, r, a)
	if agentsPolicyOf(t, a) != nil {
		t.Error("the policy was not deleted on the next pass")
	}
	if c := meta.FindStatusCondition(liveAgent(t, a).Status.Conditions, string(assaydv1alpha1.CondAgentCallersApplied)); c != nil {
		t.Errorf("the condition is still there: %+v", c)
	}
}

func TestDeletingAnAgentRemovesItsAgentsRouteAndPolicy(t *testing.T) {
	ctx := context.Background()
	a, r, _ := calledAgent(t, "callee-delete", "orders")
	if err := k8s.Delete(ctx, liveAgent(t, a)); err != nil {
		t.Fatal(err)
	}
	reconcileOnce(t, r, a)
	if agentsForward(t, a) {
		t.Error("the deleted Agent still takes calls from other Agents")
	}
	eventually(t, "the Agent to be gone", func() bool {
		if rt := servingRoute(t, a.Namespace, a.Name); rt != nil {
			acceptRoute(t, a.Namespace, a.Name)
		}
		if agentsRouteOf(t, a) != nil {
			if agentsPolicyOf(t, a) == nil {
				t.Error("the policy went before its route")
			}
			reportAgentsRoute(t, a, metav1.ConditionTrue)
		}
		_, _ = r.Reconcile(ctx, ctrl.Request{NamespacedName: client.ObjectKeyFromObject(a)})
		return apierrors.IsNotFound(k8s.Get(ctx, client.ObjectKeyFromObject(a), &assaydv1alpha1.Agent{}))
	})
	if agentsRouteOf(t, a) != nil || agentsPolicyOf(t, a) != nil {
		t.Error("the agents route or its policy outlived the Agent")
	}
}

// A route something else holds still forwards after it is deleted, so it loses
// its backend first.
func TestAHeldAgentsRouteThatIsBeingDeletedIsWithdrawn(t *testing.T) {
	for name, list := range map[string][]assaydv1alpha1.AgentCaller{
		"the list is removed": nil,
		"a caller is removed": callers("billing"),
	} {
		t.Run(name, func(t *testing.T) {
			a, r, _ := calledAgent(t, "callee-held", "orders", "billing")
			setHold(t, agentsRouteOf(t, a), true)
			if err := k8s.Delete(context.Background(), agentsRouteOf(t, a)); err != nil {
				t.Fatal(err)
			}
			editAgent(t, a, func(a *assaydv1alpha1.Agent) { a.Spec.Expose.A2A.AgentCallers = list })
			reconcileOnce(t, r, a)
			if agentsForward(t, a) {
				t.Error("the held route still forwards")
			}
			setHold(t, agentsRouteOf(t, a), false)
			acceptAgents(t, r, a)
			if list == nil && (agentsRouteOf(t, a) != nil || agentsPolicyOf(t, a) != nil) {
				t.Error("the route or its policy is still there")
			}
			if list != nil && !agentsForward(t, a) {
				t.Error("a new route was not published")
			}
		})
	}
}

// Only a Gateway that will still report holds up the removal of a list.
func TestARemovedListDoesNotWaitForAGatewayThatWillNotReport(t *testing.T) {
	gone := schema.GroupResource{Group: gatewayv1.GroupName, Resource: "gateways"}
	reads := func(err error) func(*testing.T, *assaydv1alpha1.Agent, *controller.AgentReconciler) {
		return func(_ *testing.T, _ *assaydv1alpha1.Agent, r *controller.AgentReconciler) {
			r.Reader = gatewayUnreadable{Reader: k8s, err: err}
		}
	}
	for _, tc := range []struct {
		name    string
		answer  func(*testing.T, *assaydv1alpha1.Agent, *controller.AgentReconciler)
		removed bool
	}{
		{"it refuses the route", func(t *testing.T, a *assaydv1alpha1.Agent, _ *controller.AgentReconciler) {
			reportAgentsRoute(t, a, metav1.ConditionFalse)
		}, true},
		{"it is gone", reads(apierrors.NewNotFound(gone, "g")), true},
		{"it may not be read", reads(apierrors.NewForbidden(gone, "g", errors.New("refused by the test"))), true},
		{"its kind is gone", reads(&meta.NoKindMatchError{GroupKind: schema.GroupKind{Group: gatewayv1.GroupName, Kind: "Gateway"}}), true},
		{"it is being deleted", func(_ *testing.T, _ *assaydv1alpha1.Agent, r *controller.AgentReconciler) {
			r.Reader = gatewayGoing{Reader: k8s}
		}, true},
		{"an edit took it off the route", func(t *testing.T, a *assaydv1alpha1.Agent, _ *controller.AgentReconciler) {
			rt := agentsRouteOf(t, a)
			rt.Spec.ParentRefs = nil
			if err := k8s.Update(context.Background(), rt); err != nil {
				t.Fatal(err)
			}
		}, true},
		{"an edit moved the route to another listener", func(t *testing.T, a *assaydv1alpha1.Agent, _ *controller.AgentReconciler) {
			rt := agentsRouteOf(t, a)
			other := gatewayv1.SectionName("tools")
			rt.Spec.ParentRefs[0].SectionName = &other
			if err := k8s.Update(context.Background(), rt); err != nil {
				t.Fatal(err)
			}
		}, true},
		{"it is there", func(*testing.T, *assaydv1alpha1.Agent, *controller.AgentReconciler) {}, false},
		{"it cannot be read now", reads(errors.New("refused by the test")), false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a, r, _ := calledAgent(t, "callee-silent", "orders")
			editAgent(t, a, func(a *assaydv1alpha1.Agent) { a.Spec.Expose.A2A.AgentCallers = nil })
			reconcileOnce(t, r, a)
			if agentsRouteOf(t, a) == nil || agentsForward(t, a) {
				t.Fatal("setup: want a withdrawn route that waits for the Gateway")
			}
			tc.answer(t, a, r)
			_, _ = r.Reconcile(context.Background(), ctrl.Request{NamespacedName: client.ObjectKeyFromObject(a)})
			if removed := agentsRouteOf(t, a) == nil && agentsPolicyOf(t, a) == nil; removed != tc.removed {
				t.Errorf("the route and policy are removed: %v, want %v", removed, tc.removed)
			}
		})
	}
}

// gatewayGoing answers every read of a Gateway with one that is being deleted.
type gatewayGoing struct{ client.Reader }

func (g gatewayGoing) Get(ctx context.Context, key client.ObjectKey, o client.Object, opts ...client.GetOption) error {
	err := g.Reader.Get(ctx, key, o, opts...)
	if gw, ok := o.(*gatewayv1.Gateway); ok && err == nil {
		now := metav1.Now()
		gw.DeletionTimestamp = &now
	}
	return err
}

// A Gateway that refuses the agents route, or never reports on it, does not keep
// a deleted Agent: only the Agent's own route is waited for.
func TestADeletedAgentDoesNotWaitForAReportOnItsAgentsRoute(t *testing.T) {
	for name, report := range map[string]metav1.ConditionStatus{"it is refused": metav1.ConditionFalse, "it is not reported on": ""} {
		t.Run(name, func(t *testing.T) {
			a, r, _ := calledAgent(t, "callee-gone", "orders")
			if err := k8s.Delete(context.Background(), liveAgent(t, a)); err != nil {
				t.Fatal(err)
			}
			reconcileOnce(t, r, a)
			if agentsForward(t, a) {
				t.Error("the deleted Agent still takes calls from other Agents")
			}
			c := condIs(t, a, assaydv1alpha1.CondAgentCallersApplied, metav1.ConditionFalse, controller.ReasonAgentCallersPending)
			if !strings.Contains(c.Message, "being deleted") {
				t.Errorf("message %q", c.Message)
			}
			if report != "" {
				reportAgentsRoute(t, a, report)
			}
			acceptRoute(t, a.Namespace, a.Name)
			reconcileOnce(t, r, a)
			releaseWorkload(t, a.Namespace, controller.WorkloadName(a.Name, a.Status.ActiveRevision))
			passUntilGone(t, r, a)
			if agentsRouteOf(t, a) != nil || agentsPolicyOf(t, a) != nil {
				t.Error("the agents route or its policy outlived the Agent")
			}
		})
	}
}

// When the agents route cannot be withdrawn, the Agent's own route is all the
// same, no Pod goes, and the Agent says what holds it.
func TestADeletedAgentWhoseAgentsRouteCannotBeWithdrawnKeepsItsPodsAndSaysSo(t *testing.T) {
	for _, tc := range []struct {
		name string
		fail func(r *controller.AgentReconciler, route string)
		says string
	}{
		{"it cannot be written", func(r *controller.AgentReconciler, route string) {
			r.Client = &failRouteUpdate{Client: r.Client, name: route, err: errors.New("refused by the test")}
		}, "an error of another class"},
		{"it conflicts", func(r *controller.AgentReconciler, route string) {
			r.Client = &failRouteUpdate{Client: r.Client, name: route, err: conflict()}
		}, "a conflict with another write"},
		{"it cannot be read", func(r *controller.AgentReconciler, route string) {
			r.Reader = routeUnreadable{Reader: k8s, name: route}
		}, "an error of another class"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a, r, _ := calledAgent(t, "callee-kept", "orders")
			r.DrainDeadline = testDrainDeadline
			reconcileOnce(t, r, a)
			workloadName := controller.WorkloadName(a.Name, a.Status.ActiveRevision)
			client0, reader0 := r.Client, r.Reader
			tc.fail(r, agentsKey(t, a).Name)
			if err := k8s.Delete(context.Background(), liveAgent(t, a)); err != nil {
				t.Fatal(err)
			}
			reconcileOnce(t, r, a)
			if routePublished(t, a.Namespace, a.Name) {
				t.Error("the Agent's own route still forwards")
			}
			// Neither withdrawal is confirmed yet, and the message names both.
			waits := condition(liveAgent(t, a), assaydv1alpha1.CondReady)
			if waits == nil || !strings.Contains(waits.Message, "/"+a.Name+"-serving") || !strings.Contains(waits.Message, agentsKey(t, a).Name) {
				t.Errorf("Ready = %+v, want both routes named", waits)
			}
			acceptRoute(t, a.Namespace, a.Name)
			reconcileOnce(t, r, a)
			if deleting(t, a.Namespace, workloadName) {
				t.Error("the Pods were deleted while other Agents can still call")
			}
			ready := condition(liveAgent(t, a), assaydv1alpha1.CondReady)
			if ready == nil || ready.Reason != controller.ReasonTeardownWaiting || !strings.Contains(ready.Message, agentsKey(t, a).Name) ||
				!strings.Contains(ready.Message, tc.says) || strings.Contains(ready.Message, "refused by the test") {
				t.Errorf("Ready = %s, want TeardownWaiting naming the route and no raw error", cond(ready))
			}
			condIs(t, a, assaydv1alpha1.CondAgentCallersApplied, metav1.ConditionTrue, controller.ReasonAgentCallersApplied)
			deleted := liveAgent(t, a).DeletionTimestamp.Time
			r.DrainClock = func() time.Time { return deleted.Add(controller.FinalizationStallAfter + time.Second) }
			reconcileOnce(t, r, a)
			// The Gateway has confirmed all it was asked: the write is what is missing.
			stalled := condIs(t, a, assaydv1alpha1.CondDegraded, metav1.ConditionTrue, controller.ReasonFinalizationStalled)
			if !strings.Contains(stalled.Message, "clears once the operator has written the withdrawal") {
				t.Errorf("Degraded says %q, not what clears it", stalled.Message)
			}

			r.Client, r.Reader, r.DrainClock = client0, reader0, nil
			reconcileOnce(t, r, a)
			if agentsForward(t, a) || !deleting(t, a.Namespace, workloadName) {
				t.Errorf("once it can be written the route forwards: %v, and the Pods go: %v; want false and true",
					agentsForward(t, a), deleting(t, a.Namespace, workloadName))
			}

			// Once the Pods are going, the withdrawals are not judged again.
			r.Reader = routeUnreadable{Reader: k8s, name: agentsKey(t, a).Name}
			reconcileOnce(t, r, a)
			if ready := condition(liveAgent(t, a), assaydv1alpha1.CondReady); ready == nil || strings.Contains(ready.Message, agentsKey(t, a).Name) {
				t.Errorf("Ready = %s, want the drain and not the route", cond(ready))
			}
		})
	}
}

func TestAnotherPolicyThatRemovesTheCheckWithdrawsTheAgentsRoute(t *testing.T) {
	ctx := context.Background()
	for _, on := range []string{"Gateway", "route"} {
		t.Run(on, func(t *testing.T) {
			a, r, _ := calledAgent(t, "callee-override-"+strings.ToLower(on), "orders")
			foreign := foreignTraffic("test-"+a.Name, "", "Override", allowEveryone())
			if on == "route" {
				foreign = foreignTraffic("test-"+a.Name, agentsKey(t, a).Name, "Override", allowEveryone())
				foreign.SetNamespace(runNS(a.Namespace))
			}
			if err := k8s.Create(ctx, foreign); err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = k8s.Delete(context.Background(), foreign) })
			reconcileOnce(t, r, a)
			if agentsForward(t, a) {
				t.Error("the route still forwards beside a policy that removes its check")
			}
			c := condIs(t, a, assaydv1alpha1.CondAgentCallersApplied, metav1.ConditionFalse, controller.ReasonAgentCallersOverridden)
			if !strings.Contains(c.Message, foreign.GetNamespace()+"/"+foreign.GetName()) {
				t.Errorf("message %q does not name the policy", c.Message)
			}
			acceptAgents(t, r, a)
			if agentsForward(t, a) {
				t.Error("the route was republished beside that policy")
			}
			if err := k8s.Delete(ctx, foreign); err != nil {
				t.Fatal(err)
			}
			acceptAgents(t, r, a)
			if !agentsForward(t, a) {
				t.Error("the route did not come back once that policy was gone")
			}
		})
	}
}

// A policy with a credential check of its own can refuse a listed Agent but
// admits nobody else, so the route stays and the condition says so.
func TestAnotherCredentialCheckIsReportedAndTheAgentsRouteStays(t *testing.T) {
	ctx := context.Background()
	a, r, _ := calledAgent(t, "callee-checks", "orders")
	apiKey := map[string]any{"apiKeyAuthentication": map[string]any{
		"mode": "Strict", "secretSelector": map[string]any{"matchLabels": map[string]any{"k": "v"}}}}
	for _, tc := range []struct {
		name    string
		foreign *unstructured.Unstructured
		named   bool
	}{
		{"an API-key check on the Gateway", foreignTraffic("test-callee-checks-gw", "", "", apiKey), true},
		{"an API-key check on another route", foreignTraffic("test-callee-checks-other", "some-other-route", "", apiKey), false},
		{"an authorization below ours", foreignTraffic("test-callee-checks-authz", "", "", allowEveryone()), false},
	} {
		if err := k8s.Create(ctx, tc.foreign); err != nil {
			t.Fatal(err)
		}
		reconcileOnce(t, r, a)
		c := condIs(t, a, assaydv1alpha1.CondAgentCallersApplied, metav1.ConditionTrue, controller.ReasonAgentCallersApplied)
		if !agentsForward(t, a) || strings.Contains(c.Message, tc.foreign.GetName()) != tc.named {
			t.Errorf("%s: forwards=%v, message %q, want it named: %v", tc.name, agentsForward(t, a), c.Message, tc.named)
		}
		if err := k8s.Delete(ctx, tc.foreign); err != nil {
			t.Fatal(err)
		}
	}
}

// What cannot be judged is not published, and a route already published stays,
// except that a removed caller is refused whatever else cannot be read.
func TestAGatewayThatCannotBeJudgedChangesNothingButARemoval(t *testing.T) {
	a, r, _ := calledAgent(t, "callee-unjudged", "orders", "billing")
	never, neverR, _ := listingAgent(t, "callee-unpublished", "orders")
	setAllowedListeners(t, gatewayv1.NamespacesFromAll)
	t.Cleanup(func() { setAllowedListeners(t, "") })
	acceptAgents(t, r, a)
	acceptAgents(t, neverR, never)
	if !agentsForward(t, a) || agentsForward(t, never) {
		t.Errorf("beside ListenerSets a published route forwards: %v, a new one: %v; want true and false",
			agentsForward(t, a), agentsForward(t, never))
	}
	for _, agent := range []*assaydv1alpha1.Agent{a, never} {
		c := condIs(t, agent, assaydv1alpha1.CondAgentCallersApplied, metav1.ConditionFalse, controller.ReasonAgentCallersUnverifiable)
		if !strings.Contains(c.Message, "ListenerSets (All)") {
			t.Errorf("message %q does not say why", c.Message)
		}
	}
	setAllowedListeners(t, "")

	live := r.Reader
	r.Reader = gatewayUnreadable{Reader: k8s, err: errors.New("refused by the test")}
	pass := func() {
		_, _ = r.Reconcile(context.Background(), ctrl.Request{NamespacedName: client.ObjectKeyFromObject(a)})
	}
	pass()
	if !agentsForward(t, a) {
		t.Error("the route was withdrawn because the Gateway could not be read")
	}
	c := callersAre(t, a, metav1.ConditionFalse, controller.ReasonAgentCallersUnverifiable)
	if strings.Contains(c.Message, "refused by the test") {
		t.Errorf("message %q repeats the raw error", c.Message)
	}
	editAgent(t, a, func(a *assaydv1alpha1.Agent) { a.Spec.Expose.A2A.AgentCallers = callers("billing") })
	pass()
	if agentsForward(t, a) {
		t.Error("the removed caller can still call, because the Gateway cannot be read")
	}
	r.Reader = live
	acceptAgents(t, r, a)
	if !agentsForward(t, a) {
		t.Error("the route did not come back")
	}
}

// goneWithoutFinalizer is an Agent deleted without its finalizer, which leaves its
// published agents route behind.
func goneWithoutFinalizer(t *testing.T, name string) (*assaydv1alpha1.Agent, *controller.AgentReconciler, *stubProber) {
	t.Helper()
	a, r, stub := calledAgent(t, name, "orders")
	old := liveAgent(t, a)
	old.Finalizers = nil
	if err := k8s.Update(context.Background(), old); err != nil {
		t.Fatal(err)
	}
	if err := k8s.Delete(context.Background(), old); err != nil {
		t.Fatal(err)
	}
	return a, r, stub
}

// An Agent deleted without its finalizer leaves a published route. The next
// Agent of that name withdraws it instead of taking calls on that Agent's list.
func TestAnAgentsRouteLeftByAnEarlierAgentIsWithdrawnFirst(t *testing.T) {
	for name, list := range map[string]string{"another list": "billing", "the same list": "orders"} {
		t.Run(name, func(t *testing.T) {
			a, r, stub := goneWithoutFinalizer(t, "callee-again")
			left := agentsRouteOf(t, a)
			again := mustCreateAgent(t, a.Namespace, a.Name, func(a *assaydv1alpha1.Agent) {
				// Another revision: the operator refuses to adopt the left Deployment.
				a.Spec.Runtime.Env = append(a.Spec.Runtime.Env, corev1.EnvVar{Name: "V", Value: "2"})
				a.Spec.Expose = &assaydv1alpha1.ExposeSpec{A2A: &assaydv1alpha1.ExposeProtocol{
					Auth: "apikey", AgentCallers: callers(list)}}
			})
			stub.hold(a.Name, true)
			promote(t, r, again)
			if rt := agentsRouteOf(t, again); rt == nil || rt.UID != left.UID || agentsForward(t, again) {
				t.Fatal("want the earlier Agent's route kept, with no backend")
			}
			acceptAgents(t, r, again)
			if rule, _ := callerCheckIn(t, agentsPolicyOf(t, again)); !agentsForward(t, again) || !strings.Contains(rule, "assayd-agent-"+list) ||
				strings.Contains(rule, "assayd-agent-orders") != (list == "orders") {
				t.Errorf("forwards=%v with rule %s", agentsForward(t, again), rule)
			}
			for kind, labels := range map[string]map[string]string{
				"route": agentsRouteOf(t, again).Labels, "policy": agentsPolicyOf(t, again).GetLabels()} {
				if got := labels[controller.LabelAgentUID]; got != string(again.UID) {
					t.Errorf("the %s is labelled for Agent %s, want %s", kind, got, again.UID)
				}
			}
		})
	}
}

// The same, for an Agent that lists nobody: it must not take the earlier one's
// callers, and has no record of the route.
func TestAnAgentsRouteLeftByAnEarlierAgentIsRemovedWhenTheNewOneListsNobody(t *testing.T) {
	a, r, _ := goneWithoutFinalizer(t, "callee-empty")
	again := mustCreateAgent(t, a.Namespace, a.Name, func(a *assaydv1alpha1.Agent) {
		a.Spec.Runtime.Env = append(a.Spec.Runtime.Env, corev1.EnvVar{Name: "V", Value: "2"})
		a.Spec.Expose = &assaydv1alpha1.ExposeSpec{A2A: &assaydv1alpha1.ExposeProtocol{Auth: "apikey"}}
	})
	for range 3 {
		reconcileOnce(t, r, again)
	}
	if agentsForward(t, again) {
		t.Fatal("the earlier Agent's route still forwards")
	}
	acceptAgents(t, r, again)
	if agentsRouteOf(t, again) != nil || agentsPolicyOf(t, again) != nil {
		t.Error("the earlier Agent's route or policy is still there")
	}
	if live := liveAgent(t, again); live.Status.AgentCallers != nil || condition(live, assaydv1alpha1.CondAgentCallersApplied) != nil {
		t.Errorf("status still speaks of a list: %+v", live.Status.AgentCallers)
	}
}

// What keeps the new Agent from serving does not keep the earlier one's callers in.
func TestAnAgentsRouteLeftByAnEarlierAgentGoesAlthoughTheNewOneCannotServe(t *testing.T) {
	unresolved := func(a *assaydv1alpha1.Agent) { a.Spec.Runtime.Env = []corev1.EnvVar{absentSecret()} }
	for _, tc := range []struct {
		name    string
		list    []assaydv1alpha1.AgentCaller
		hold    func(*assaydv1alpha1.Agent)
		off     bool
		reason  string
		removed bool
	}{
		{"its spec cannot be resolved", callers("orders"), unresolved, false, controller.ReasonAgentCallersPending, false},
		{"its spec cannot be resolved and it lists nobody", nil, unresolved, false, controller.ReasonAgentCallersPending, false},
		{"the gateway is disabled", callers("orders"), nil, true, controller.ReasonGatewayDisabled, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a, r, _ := goneWithoutFinalizer(t, "callee-held-up")
			again := mustCreateAgent(t, a.Namespace, a.Name, func(a *assaydv1alpha1.Agent) {
				a.Spec.Expose = &assaydv1alpha1.ExposeSpec{A2A: &assaydv1alpha1.ExposeProtocol{Auth: "apikey", AgentCallers: tc.list}}
				if tc.hold != nil {
					tc.hold(a)
				}
			})
			r.Gateway.Enabled = !tc.off
			for range 2 {
				_, _ = r.Reconcile(context.Background(), ctrl.Request{NamespacedName: client.ObjectKeyFromObject(again)})
			}
			if live := liveAgent(t, again); live.Status.ActiveRevision != "" {
				t.Fatal("setup: the new Agent serves")
			}
			if agentsForward(t, again) {
				t.Error("the earlier Agent's callers can still call")
			}
			condIs(t, again, assaydv1alpha1.CondAgentCallersApplied, metav1.ConditionFalse, tc.reason)
			reportAgentsRoute(t, again, metav1.ConditionTrue)
			for range 2 {
				_, _ = r.Reconcile(context.Background(), ctrl.Request{NamespacedName: client.ObjectKeyFromObject(again)})
			}
			removed := tc.removed || tc.list == nil
			if got := agentsRouteOf(t, again) == nil && agentsPolicyOf(t, again) == nil; got != removed {
				t.Errorf("the route and policy are removed: %v, want %v", got, removed)
			}
		})
	}
}

// Until one read has succeeded the route is looked for on every pass, also once
// the new Agent serves.
func TestAnAgentsRouteLeftByAnEarlierAgentIsLookedForUntilItCanBeRead(t *testing.T) {
	for name, list := range map[string][]assaydv1alpha1.AgentCaller{"it lists the same Agent": callers("orders"), "it lists nobody": nil} {
		t.Run(name, func(t *testing.T) {
			a, r, stub := goneWithoutFinalizer(t, "callee-unread")
			live := r.Reader
			r.Reader = routeUnreadable{Reader: k8s, name: agentsKey(t, a).Name}
			again := mustCreateAgent(t, a.Namespace, a.Name, func(a *assaydv1alpha1.Agent) {
				a.Spec.Runtime.Env = append(a.Spec.Runtime.Env, corev1.EnvVar{Name: "V", Value: "2"})
				a.Spec.Expose = &assaydv1alpha1.ExposeSpec{A2A: &assaydv1alpha1.ExposeProtocol{Auth: "apikey", AgentCallers: list}}
			})
			for range 2 {
				reconcileOnce(t, r, again)
			}
			if list != nil {
				c := condIs(t, again, assaydv1alpha1.CondAgentCallersApplied, metav1.ConditionFalse, controller.ReasonAgentCallersUnverifiable)
				if !strings.Contains(c.Message, "still takes calls") || strings.Contains(c.Message, "refused by the test") {
					t.Errorf("message %q does not say that the earlier list may still apply, or repeats the raw error", c.Message)
				}
			}
			stub.hold(a.Name, true)
			promote(t, r, again)
			res, err := r.Reconcile(context.Background(), ctrl.Request{NamespacedName: client.ObjectKeyFromObject(again)})
			if err != nil || res.RequeueAfter <= 0 || res.RequeueAfter > 5*time.Second {
				t.Errorf("the pass returned %+v and %v, want another pass within 5 seconds and no error", res, err)
			}
			if liveAgent(t, again).Status.ActiveRevision == "" || !agentsForward(t, again) {
				t.Fatal("setup: want a serving Agent and the earlier one's route")
			}
			r.Reader = live
			reconcileOnce(t, r, again)
			if agentsForward(t, again) {
				t.Error("the earlier Agent's callers can still call")
			}
		})
	}
}

// The record of a route that was found is only in memory until the pass has
// written the status. When that write fails too, the route is looked for again.
func TestAnAgentsRouteLeftByAnEarlierAgentIsFoundAgainAfterAFailedPass(t *testing.T) {
	a, r, _ := goneWithoutFinalizer(t, "callee-unsaved")
	again := mustCreateAgent(t, a.Namespace, a.Name, func(a *assaydv1alpha1.Agent) {
		a.Spec.Runtime.Env = append(a.Spec.Runtime.Env, corev1.EnvVar{Name: "V", Value: "2"})
		a.Spec.Expose = &assaydv1alpha1.ExposeSpec{A2A: &assaydv1alpha1.ExposeProtocol{Auth: "apikey"}}
	})
	inner := r.Client
	r.Client = statusRefused{Client: &failRouteUpdate{Client: inner, name: agentsKey(t, a).Name, err: conflict()}}
	for range 3 {
		_, _ = r.Reconcile(context.Background(), ctrl.Request{NamespacedName: client.ObjectKeyFromObject(again)})
	}
	if !agentsForward(t, again) || liveAgent(t, again).Status.AgentCallers != nil {
		t.Fatal("setup: want a route that still forwards, and no record of it")
	}
	r.Client = inner
	reconcileOnce(t, r, again)
	if agentsForward(t, again) {
		t.Error("the earlier Agent's callers can still call")
	}
}

// statusRefused fails every status write.
type statusRefused struct{ client.Client }

func (s statusRefused) Status() client.SubResourceWriter { return refusedWriter{s.Client.Status()} }

type refusedWriter struct{ client.SubResourceWriter }

func (refusedWriter) Update(context.Context, client.Object, ...client.SubResourceUpdateOption) error {
	return errors.New("refused by the test")
}

func (refusedWriter) Patch(context.Context, client.Object, client.Patch, ...client.SubResourcePatchOption) error {
	return errors.New("refused by the test")
}

// Someone's own HTTPRoute can have the name an agents route would get. An Agent
// that lists nobody has no claim to it.
func TestARouteOfThatNameWhichNoAgentLeftIsNotRemoved(t *testing.T) {
	for name, labels := range map[string]map[string]string{
		"it has no labels":                   nil,
		"it is for an Agent of another name": {controller.LabelAgent: "other"},
		"it is for an Agent elsewhere":       {controller.LabelAgent: "callee-stranger", controller.LabelAgentNamespace: "elsewhere"},
	} {
		t.Run(name, func(t *testing.T) {
			a := mustCreateAgent(t, newNamespace(t), "callee-stranger", func(a *assaydv1alpha1.Agent) {
				a.Spec.Expose = &assaydv1alpha1.ExposeSpec{A2A: &assaydv1alpha1.ExposeProtocol{Auth: "apikey"}}
			})
			r, _ := createReconciler()
			if labels[controller.LabelAgentNamespace] == "" && labels != nil {
				labels[controller.LabelAgentNamespace] = a.Namespace
			}
			r.Reader = plantedRoute{Reader: k8s, key: agentsKey(t, a), labels: labels}
			for range 3 {
				reconcileOnce(t, r, a)
			}
			if live := liveAgent(t, a); live.Status.AgentCallers != nil || condition(live, assaydv1alpha1.CondAgentCallersApplied) != nil {
				t.Errorf("the Agent took it for a route of its own: %+v", live.Status.AgentCallers)
			}
		})
	}
}

// One read that finds no such route is enough: an Agent with no list does not
// read for one on every pass.
func TestAnEarlierAgentsRouteIsLookedForOnce(t *testing.T) {
	a := mustCreateAgent(t, newNamespace(t), "callee-once", nil)
	r, _ := createReconciler()
	count := &routeReads{Reader: k8s, name: agentsKey(t, a).Name}
	r.Reader = count
	for range 4 {
		reconcileOnce(t, r, a)
	}
	if count.seen != 1 {
		t.Errorf("4 passes read the route %d times, want 1", count.seen)
	}
}

// routeReads counts the reads of one HTTPRoute.
type routeReads struct {
	client.Reader
	name string
	seen int
}

func (c *routeReads) Get(ctx context.Context, key client.ObjectKey, o client.Object, opts ...client.GetOption) error {
	if _, ok := o.(*gatewayv1.HTTPRoute); ok && key.Name == c.name {
		c.seen++
	}
	return c.Reader.Get(ctx, key, o, opts...)
}

// plantedRoute answers reads of one HTTPRoute with one that has these labels.
type plantedRoute struct {
	client.Reader
	key    client.ObjectKey
	labels map[string]string
}

func (p plantedRoute) Get(ctx context.Context, key client.ObjectKey, o client.Object, opts ...client.GetOption) error {
	if rt, ok := o.(*gatewayv1.HTTPRoute); ok && key == p.key {
		*rt = gatewayv1.HTTPRoute{ObjectMeta: metav1.ObjectMeta{Name: key.Name, Namespace: key.Namespace, UID: "planted", Labels: p.labels}}
		return nil
	}
	return p.Reader.Get(ctx, key, o, opts...)
}

func TestTheAgentsRouteFollowsTheServingRevision(t *testing.T) {
	a, r, _ := calledAgent(t, "callee-follow", "orders")
	backend := func() string { return string(agentsRouteOf(t, a).Spec.Rules[0].BackendRefs[0].Name) }
	old, policy := backend(), agentsPolicyOf(t, a).GetGeneration()
	editAgent(t, a, func(a *assaydv1alpha1.Agent) {
		a.Spec.Runtime.Env = append(a.Spec.Runtime.Env, corev1.EnvVar{Name: "V", Value: "2"})
	})
	reconcileOnce(t, r, a)
	if backend() != old {
		t.Error("the route moved to a revision that does not serve yet")
	}
	promoteCandidate(t, r, a)
	if !agentsForward(t, a) {
		t.Fatal("promotion interrupted calls from other Agents")
	}
	if own := string(servingRoute(t, a.Namespace, a.Name).Spec.Rules[0].BackendRefs[0].Name); backend() == old || backend() != own {
		t.Errorf("other Agents reach %s, the Agent's own route %s", backend(), own)
	}
	if got := agentsPolicyOf(t, a).GetGeneration(); got != policy {
		t.Error("promotion changed the policy")
	}
}

// readyCandidate gives a called Agent a second revision that the next pass promotes.
func readyCandidate(t *testing.T, r *controller.AgentReconciler, a *assaydv1alpha1.Agent) string {
	t.Helper()
	editAgent(t, a, func(a *assaydv1alpha1.Agent) {
		a.Spec.Runtime.Env = append(a.Spec.Runtime.Env, corev1.EnvVar{Name: "V", Value: "2"})
	})
	for range 3 {
		reconcileOnce(t, r, a)
	}
	candidate := liveAgent(t, a).Status.CandidateRevision
	if candidate == "" || !agentsForward(t, a) {
		t.Fatal("setup: want a candidate and a published route")
	}
	markAvailable(t, a.Namespace, controller.WorkloadName(a.Name, candidate), 1)
	return candidate
}

// The pass that promotes a revision may be the one that should have withdrawn the
// route for a changed list. The old list must not come along to the new Pods.
func TestARouteThatShouldBeWithdrawnDoesNotMoveToTheNewRevision(t *testing.T) {
	a, r, _ := calledAgent(t, "callee-moved", "orders", "billing")
	candidate := readyCandidate(t, r, a)
	editAgent(t, a, func(a *assaydv1alpha1.Agent) { a.Spec.Expose.A2A.AgentCallers = callers("billing") })
	r.Client = &failRouteUpdate{Client: r.Client, name: agentsKey(t, a).Name, err: conflict(), times: 1}
	reconcileOnce(t, r, a)
	if got := liveAgent(t, a).Status.ActiveRevision; got != candidate {
		t.Fatalf("setup: %s serves, want %s", got, candidate)
	}
	if agentsForward(t, a) {
		t.Error("the removed caller reaches the new revision")
	}
}

// The route moves on what is known of its own list and policy. The Gateway's
// other policies change nothing about which revision it should name.
func TestTheAgentsRouteMovesOnlyWhileItsOwnPolicyCanBeRead(t *testing.T) {
	for _, tc := range []struct {
		name   string
		reader func(route string) client.Reader
		moves  bool
	}{
		{"the Gateway cannot be read", func(string) client.Reader {
			return gatewayUnreadable{Reader: k8s, err: errors.New("refused by the test")}
		}, true},
		{"its policy cannot be read", func(route string) client.Reader { return agentsPolicyUnreadable{Reader: k8s, name: route} }, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a, r, _ := calledAgent(t, "callee-unjudged", "orders")
			backend := func() string { return string(agentsRouteOf(t, a).Spec.Rules[0].BackendRefs[0].Name) }
			old, candidate := backend(), readyCandidate(t, r, a)
			r.Reader = tc.reader(agentsKey(t, a).Name)
			reconcileOnce(t, r, a)
			if got := liveAgent(t, a).Status.ActiveRevision; got != candidate {
				t.Fatalf("setup: %s serves, want %s", got, candidate)
			}
			if !agentsForward(t, a) {
				t.Fatal("the route was withdrawn although nothing says it should be")
			}
			if moved := backend() != old; moved != tc.moves {
				t.Errorf("the route moved: %v, want %v", moved, tc.moves)
			}
			r.Reader = nil
			reconcileOnce(t, r, a)
			if backend() == old {
				t.Error("the route did not move once everything could be read")
			}
		})
	}
}

// agentsPolicyUnreadable fails every read of one AgentgatewayPolicy.
type agentsPolicyUnreadable struct {
	client.Reader
	name string
}

func (u agentsPolicyUnreadable) Get(ctx context.Context, key client.ObjectKey, o client.Object, opts ...client.GetOption) error {
	if o.GetObjectKind().GroupVersionKind().Kind == "AgentgatewayPolicy" && key.Name == u.name {
		return errors.New("refused by the test")
	}
	return u.Reader.Get(ctx, key, o, opts...)
}

// A route left on the old revision would answer nobody once that revision's
// Service is collected, so a failed move keeps the old revision. Nothing else
// waits for it: the pass succeeds, asks for another soon, and collects the rest.
func TestAFailedMoveOfTheAgentsRouteKeepsTheOldRevisionOnly(t *testing.T) {
	for _, tc := range []struct {
		name        string
		fail        func(r *controller.AgentReconciler, route string)
		keepsOthers bool
	}{
		{"it cannot be written", func(r *controller.AgentReconciler, route string) {
			r.Client = &failRouteUpdate{Client: r.Client, name: route, err: errors.New("refused by the test")}
		}, false},
		// Then nobody can tell which revision it names.
		{"it cannot be read", func(r *controller.AgentReconciler, route string) {
			r.Reader = routeUnreadable{Reader: k8s, name: route}
		}, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a, r, _ := calledAgent(t, "callee-stuck", "orders")
			old := string(agentsRouteOf(t, a).Spec.Rules[0].BackendRefs[0].Name)
			client0, reader0 := r.Client, r.Reader
			tc.fail(r, agentsKey(t, a).Name)
			exists := func(name string) bool {
				t.Helper()
				err := k8s.Get(context.Background(), client.ObjectKey{Namespace: runNS(a.Namespace), Name: name}, &corev1.Service{})
				if err != nil && !apierrors.IsNotFound(err) {
					t.Fatal(err)
				}
				return err == nil
			}
			// Enough promotions that the first two revisions are past the
			// retained history.
			var second string
			for i := range controller.DefaultRevisionHistoryLimit + 2 {
				editAgent(t, a, func(a *assaydv1alpha1.Agent) {
					a.Spec.Runtime.Env = []corev1.EnvVar{{Name: "V", Value: fmt.Sprint(i)}}
				})
				for range 3 {
					reconcileOnce(t, r, a)
				}
				candidate := liveAgent(t, a).Status.CandidateRevision
				if candidate == "" {
					t.Fatal("setup: the edit made no candidate")
				}
				if i == 0 {
					second = controller.WorkloadName(a.Name, candidate)
				}
				markAvailable(t, a.Namespace, controller.WorkloadName(a.Name, candidate), 1)
				res, err := r.Reconcile(context.Background(), ctrl.Request{NamespacedName: client.ObjectKeyFromObject(a)})
				if err != nil || res.RequeueAfter <= 0 || res.RequeueAfter > 5*time.Second {
					t.Errorf("the pass returned %+v and %v, want another pass within 5 seconds and no error", res, err)
				}
				if got := liveAgent(t, a).Status.ActiveRevision; got != candidate {
					t.Fatalf("setup: %s serves, want %s", got, candidate)
				}
			}
			reconcileOnce(t, r, a)
			if !exists(old) {
				t.Error("the revision the agents route still names was collected")
			}
			if exists(second) != tc.keepsOthers {
				t.Errorf("a revision nothing names still has its Service: %v, want %v", exists(second), tc.keepsOthers)
			}
			c := callersAre(t, a, metav1.ConditionFalse, controller.ReasonAgentCallersUnverifiable)
			if strings.Contains(c.Message, "refused by the test") {
				t.Errorf("message %q repeats the raw error", c.Message)
			}
			r.Client, r.Reader = client0, reader0
			reconcileOnce(t, r, a)
			if got := string(agentsRouteOf(t, a).Spec.Rules[0].BackendRefs[0].Name); got == old {
				t.Error("the route did not move once it could")
			}
			reconcileOnce(t, r, a)
			if exists(old) || exists(second) {
				t.Error("a revision past the history is still there once the route has moved")
			}
		})
	}
}

// Another writer in between is no fault to report as one: the next pass reads
// what it wrote.
func TestAConflictOnTheAgentsRouteIsTriedAgain(t *testing.T) {
	a, r, _ := listingAgent(t, "callee-conflict", "orders")
	reportAgentsRoute(t, a, metav1.ConditionTrue)
	reportAgentsPolicy(t, a, "True", "Valid", "True")
	inner := r.Client
	r.Client = &failRouteUpdate{Client: inner, name: agentsKey(t, a).Name, err: conflict()}
	reconcileOnce(t, r, a)
	c := callersAre(t, a, metav1.ConditionFalse, controller.ReasonAgentCallersPending)
	if !strings.Contains(c.Message, "retrying") {
		t.Errorf("message %q", c.Message)
	}
	r.Client = inner
	reconcileOnce(t, r, a)
	if !agentsForward(t, a) {
		t.Error("the route was not published on the next pass")
	}
}

func conflict() error {
	return apierrors.NewConflict(schema.GroupResource{Group: gatewayv1.GroupName, Resource: "httproutes"}, "r", errors.New("refused by the test"))
}

// createRace makes the first create of an agents route find one there.
type createRace struct {
	client.Client
	name string
}

func (c *createRace) Create(ctx context.Context, o client.Object, opts ...client.CreateOption) error {
	if _, ok := o.(*gatewayv1.HTTPRoute); ok && o.GetName() == c.name {
		return apierrors.NewAlreadyExists(schema.GroupResource{Group: gatewayv1.GroupName, Resource: "httproutes"}, c.name)
	}
	return c.Client.Create(ctx, o, opts...)
}

func TestAnAgentsRouteMadeInBetweenIsNoFault(t *testing.T) {
	a := mustCreateAgent(t, newNamespace(t), "callee-race", func(a *assaydv1alpha1.Agent) {
		a.Spec.Expose = &assaydv1alpha1.ExposeSpec{A2A: &assaydv1alpha1.ExposeProtocol{
			Auth: "apikey", AgentCallers: callers("orders")}}
	})
	r, stub := createReconciler()
	r.ToolCallerKeys = callerKeys("one")
	r.Client = &createRace{Client: r.Client, name: agentsKey(t, a).Name}
	promote(t, r, a)
	driveToServed(t, r, stub, a)
	c := callersAre(t, a, metav1.ConditionFalse, controller.ReasonAgentCallersPending)
	if !strings.Contains(c.Message, "retrying") {
		t.Errorf("message %q", c.Message)
	}
}

// A route deleted while it is being withdrawn takes no more calls, so nothing
// failed.
func TestAnAgentsRouteDeletedWhileItIsWithdrawnIsNoFailure(t *testing.T) {
	a, r, _ := calledAgent(t, "callee-vanished", "orders", "billing")
	r.Client = &failRouteUpdate{Client: r.Client, name: agentsKey(t, a).Name,
		err: apierrors.NewNotFound(schema.GroupResource{Group: gatewayv1.GroupName, Resource: "httproutes"}, "r")}
	editAgent(t, a, func(a *assaydv1alpha1.Agent) {
		a.Spec.Expose.A2A.AgentCallers = callers("billing")
		a.Spec.Runtime.Env = append(a.Spec.Runtime.Env, absentSecret())
	})
	_, _ = r.Reconcile(context.Background(), ctrl.Request{NamespacedName: client.ObjectKeyFromObject(a)})
	c := condIs(t, a, assaydv1alpha1.CondAgentCallersApplied, metav1.ConditionFalse, controller.ReasonAgentCallersPending)
	if strings.Contains(c.Message, "failed (") {
		t.Errorf("message %q reports a failure", c.Message)
	}
}

// absentSecret is an entry that keeps the spec from being resolved, so that a
// pass ends early.
func absentSecret() corev1.EnvVar {
	return corev1.EnvVar{Name: "TOKEN", ValueFrom: &corev1.EnvVarSource{SecretKeyRef: &corev1.SecretKeySelector{
		LocalObjectReference: corev1.LocalObjectReference{Name: "absent"}, Key: "k"}}}
}

// The pass that could not withdraw the route asks for another soon, also when it
// ends early.
func TestAFailedWithdrawalInAPassThatEndsEarlyIsTriedAgainSoon(t *testing.T) {
	a, r, _ := calledAgent(t, "callee-early-unwithdrawn", "orders", "billing")
	inner := r.Client
	r.Client = &failRouteUpdate{Client: inner, name: agentsKey(t, a).Name, err: errors.New("refused by the test")}
	editAgent(t, a, func(a *assaydv1alpha1.Agent) {
		a.Spec.Expose.A2A.AgentCallers = callers("billing")
		a.Spec.Runtime.Env = append(a.Spec.Runtime.Env, absentSecret())
	})
	req := ctrl.Request{NamespacedName: client.ObjectKeyFromObject(a)}
	failed, err := r.Reconcile(context.Background(), req)
	if err != nil || !agentsForward(t, a) {
		t.Fatalf("setup: the pass ended with %v, or withdrew the route", err)
	}
	r.Client = inner
	withdrawn, err := r.Reconcile(context.Background(), req)
	if err != nil || agentsForward(t, a) {
		t.Fatalf("setup: the pass ended with %v, or did not withdraw the route", err)
	}
	if failed.RequeueAfter <= 0 || (withdrawn.RequeueAfter > 0 && failed.RequeueAfter >= withdrawn.RequeueAfter) {
		t.Errorf("the next pass comes after %v, and after %v once nothing failed", failed.RequeueAfter, withdrawn.RequeueAfter)
	}
}

// A removed caller that can still call, because the withdrawal failed, is what
// the condition must say, whatever the rest of the pass finds.
func TestAFailedWithdrawalOfTheAgentsRouteSaysThatItStillTakesCalls(t *testing.T) {
	a, r, _ := calledAgent(t, "callee-unwithdrawn", "orders", "billing")
	inner := r.Client
	r.Client = &failRouteUpdate{Client: inner, name: agentsKey(t, a).Name, err: errors.New("refused by the test")}
	editAgent(t, a, func(a *assaydv1alpha1.Agent) { a.Spec.Expose.A2A.AgentCallers = callers("billing") })
	res, err := r.Reconcile(context.Background(), ctrl.Request{NamespacedName: client.ObjectKeyFromObject(a)})
	if err != nil || res.RequeueAfter <= 0 || res.RequeueAfter > 5*time.Second {
		t.Errorf("the pass returned %+v and %v, want another pass within 5 seconds and no error", res, err)
	}
	if !agentsForward(t, a) {
		t.Fatal("setup: the route was withdrawn")
	}
	c := callersAre(t, a, metav1.ConditionFalse, controller.ReasonAgentCallersPending)
	if !strings.Contains(c.Message, "withdrawing the route failed") || !strings.Contains(c.Message, "still takes calls") ||
		strings.Contains(c.Message, "refused by the test") {
		t.Errorf("message %q does not say that the old list still applies, or repeats the raw error", c.Message)
	}
	r.Client = inner
	reconcileOnce(t, r, a)
	if agentsForward(t, a) {
		t.Error("the route was not withdrawn once it could be")
	}
	c = callersAre(t, a, metav1.ConditionFalse, controller.ReasonAgentCallersPending)
	if strings.Contains(c.Message, "failed") {
		t.Errorf("message %q still speaks of the failure", c.Message)
	}
}

// The Gateway can refuse a policy it accepted before, with nothing edited. What
// the proxy then checks is unknown, so the route stops forwarding.
func TestAPolicyTheGatewayNoLongerAcceptsWithdrawsTheAgentsRoute(t *testing.T) {
	for name, report := range map[string][3]string{
		"rejected":        {"False", "Invalid", "True"},
		"partially valid": {"True", "PartiallyValid", "True"},
		"not attached":    {"True", "Valid", "False"},
	} {
		t.Run(name, func(t *testing.T) {
			a, r, _ := calledAgent(t, "callee-unaccepted", "orders")
			reportAgentsPolicy(t, a, report[0], report[1], report[2])
			reconcileOnce(t, r, a)
			if agentsForward(t, a) {
				t.Error("the route still forwards behind a policy the Gateway refuses")
			}
			callersAre(t, a, metav1.ConditionFalse, controller.ReasonAgentCallersPolicyRefused)
			reportAgentsRoute(t, a, metav1.ConditionTrue)
			reconcileOnce(t, r, a)
			if agentsForward(t, a) {
				t.Error("the route came back while the policy is refused")
			}
			acceptAgents(t, r, a)
			if !agentsForward(t, a) {
				t.Error("the route did not come back once the policy was accepted")
			}
		})
	}
}

// routeUnreadable fails every read of one HTTPRoute.
type routeUnreadable struct {
	client.Reader
	name string
}

func (u routeUnreadable) Get(ctx context.Context, key client.ObjectKey, o client.Object, opts ...client.GetOption) error {
	if _, ok := o.(*gatewayv1.HTTPRoute); ok && key.Name == u.name {
		return errors.New("refused by the test")
	}
	return u.Reader.Get(ctx, key, o, opts...)
}

// failRouteUpdate fails the updates of one HTTPRoute: the first few, or all when
// times is 0.
type failRouteUpdate struct {
	client.Client
	name  string
	err   error
	times int
	seen  int
}

func (f *failRouteUpdate) Update(ctx context.Context, o client.Object, opts ...client.UpdateOption) error {
	if _, ok := o.(*gatewayv1.HTTPRoute); ok && o.GetName() == f.name {
		if f.seen++; f.times == 0 || f.seen <= f.times {
			return f.err
		}
	}
	return f.Client.Update(ctx, o, opts...)
}

func TestWhatTheGatewayRefusesIsNamedAndNotPublished(t *testing.T) {
	a, r, _ := listingAgent(t, "callee-refused", "orders")
	for _, tc := range []struct {
		name                       string
		route                      metav1.ConditionStatus
		accepted, reason, attached string
		want                       string
	}{
		{"the route", metav1.ConditionFalse, "True", "Valid", "True", controller.ReasonAgentCallersRouteNotAccepted},
		{"the policy", metav1.ConditionTrue, "False", "Invalid", "True", controller.ReasonAgentCallersPolicyRefused},
		{"part of the policy", metav1.ConditionTrue, "True", "PartiallyValid", "True", controller.ReasonAgentCallersPolicyRefused},
		{"the attachment", metav1.ConditionTrue, "True", "Valid", "False", controller.ReasonAgentCallersPolicyRefused},
		// A policy has nothing to attach to then, so the route is the cause.
		{"the route, and so the attachment", metav1.ConditionFalse, "True", "Valid", "False", controller.ReasonAgentCallersRouteNotAccepted},
	} {
		reportAgentsRoute(t, a, tc.route)
		reportAgentsPolicy(t, a, tc.accepted, tc.reason, tc.attached)
		reconcileOnce(t, r, a)
		if agentsForward(t, a) {
			t.Fatalf("the route forwards although the Gateway refused %s", tc.name)
		}
		callersAre(t, a, metav1.ConditionFalse, tc.want)
	}

	// The refusal is still what holds the list up once that has changed.
	editAgent(t, a, func(a *assaydv1alpha1.Agent) { a.Spec.Expose.A2A.AgentCallers = callers("billing") })
	reconcileOnce(t, r, a)
	callersAre(t, a, metav1.ConditionFalse, controller.ReasonAgentCallersRouteNotAccepted)
}

func TestAnAgentsHostTooLongForDNSIsRefused(t *testing.T) {
	a, r, _ := calledAgent(t, "callee-longhost", "orders")
	// The Agent's own host still fits, which `.agents` alone does not.
	free := 253 - len(a.Name+"."+a.Namespace+".")
	label := strings.Repeat("a", 60) + "."
	suffix := strings.Repeat(label, free/len(label))
	suffix += strings.Repeat("b", free-len(suffix))
	r.Gateway.HostnameSuffix = strings.TrimSuffix(suffix, ".")
	_, _ = r.Reconcile(context.Background(), ctrl.Request{NamespacedName: client.ObjectKeyFromObject(a)})
	if agentsForward(t, a) {
		t.Error("the route for the old host still forwards")
	}
	callersAre(t, a, metav1.ConditionFalse, controller.ReasonAgentCallersHostnameTooLong)
}

func TestARouteOfAnotherAgentIsLeftAloneAndNamed(t *testing.T) {
	a := mustCreateAgent(t, newNamespace(t), "callee-taken", func(a *assaydv1alpha1.Agent) {
		a.Spec.Expose = &assaydv1alpha1.ExposeSpec{A2A: &assaydv1alpha1.ExposeProtocol{
			Auth: "apikey", AgentCallers: callers("orders")}}
	})
	r, stub := createReconciler()
	r.ToolCallerKeys = callerKeys("one")
	reconcileOnce(t, r, a)
	reconcileOnce(t, r, a)
	other := &gatewayv1.HTTPRoute{ObjectMeta: metav1.ObjectMeta{Name: agentsKey(t, a).Name, Namespace: runNS(a.Namespace),
		Labels: map[string]string{controller.LabelAgent: "someone", controller.LabelAgentNamespace: "else", controller.LabelAgentUID: "theirs"}}}
	if err := k8s.Create(context.Background(), other); err != nil {
		t.Fatal(err)
	}
	promote(t, r, a)
	driveToServed(t, r, stub, a)
	c := callersAre(t, a, metav1.ConditionFalse, controller.ReasonAgentCallersNameCollision)
	if !strings.Contains(c.Message, other.Name) || !strings.Contains(c.Message, "else/someone") || strings.Contains(c.Message, "serving route") {
		t.Errorf("message %q does not name the route and its Agent", c.Message)
	}
	if got := agentsRouteOf(t, a); got == nil || got.Generation != other.Generation || got.Labels[controller.LabelAgentUID] != "theirs" {
		t.Error("another Agent's route was changed")
	}
	if agentsPolicyOf(t, a) != nil {
		t.Error("a policy was attached to another Agent's route")
	}
}

// Also when it takes the place of this Agent's own published route.
func TestARouteOfAnotherAgentInPlaceOfAPublishedOneIsLeftAlone(t *testing.T) {
	ctx := context.Background()
	a, r, _ := calledAgent(t, "callee-replaced", "orders")
	own := agentsRouteOf(t, a)
	if err := k8s.Delete(ctx, own); err != nil {
		t.Fatal(err)
	}
	other := &gatewayv1.HTTPRoute{ObjectMeta: metav1.ObjectMeta{Name: own.Name, Namespace: own.Namespace,
		Labels: map[string]string{controller.LabelAgent: "someone", controller.LabelAgentNamespace: "else", controller.LabelAgentUID: "theirs"}},
		Spec: own.Spec}
	if err := k8s.Create(ctx, other); err != nil {
		t.Fatal(err)
	}
	reconcileOnce(t, r, a)
	callersAre(t, a, metav1.ConditionFalse, controller.ReasonAgentCallersNameCollision)
	editAgent(t, a, func(a *assaydv1alpha1.Agent) { a.Spec.Expose.A2A.AgentCallers = nil })
	reconcileOnce(t, r, a)
	if liveAgent(t, a).Status.AgentCallers != nil {
		t.Error("the removed list is still recorded")
	}
	untouched := func() {
		t.Helper()
		if got := agentsRouteOf(t, a); got == nil || got.UID != other.UID || got.Generation != other.Generation {
			t.Error("another Agent's route was changed")
		}
	}
	untouched()

	// Nor does a deleted Agent take the backend off it.
	b, r, _ := calledAgent(t, "callee-replaced2", "orders")
	a = b
	own = agentsRouteOf(t, a)
	if err := k8s.Delete(ctx, own); err != nil {
		t.Fatal(err)
	}
	other = &gatewayv1.HTTPRoute{ObjectMeta: metav1.ObjectMeta{Name: own.Name, Namespace: own.Namespace, Labels: other.Labels}, Spec: own.Spec}
	if err := k8s.Create(ctx, other); err != nil {
		t.Fatal(err)
	}
	if err := k8s.Delete(ctx, liveAgent(t, a)); err != nil {
		t.Fatal(err)
	}
	reconcileOnce(t, r, a)
	untouched()
}

// A policy of the agents policy's name that this operator did not write is
// nobody's to change: not when the route needs one, nor when the list goes.
func TestAPolicyOfThatNameWhichIsNotTheAgentsIsLeftAlone(t *testing.T) {
	ctx := context.Background()
	plant := func(t *testing.T, a *assaydv1alpha1.Agent) *unstructured.Unstructured {
		t.Helper()
		p := foreignTraffic(agentsKey(t, a).Name, "some-other-route", "", allowEveryone())
		p.SetNamespace(runNS(a.Namespace))
		if err := k8s.Create(ctx, p); err != nil {
			t.Fatal(err)
		}
		return p
	}
	untouched := func(t *testing.T, a *assaydv1alpha1.Agent, p *unstructured.Unstructured) {
		t.Helper()
		if got := agentsPolicyOf(t, a); got == nil || got.GetUID() != p.GetUID() || got.GetResourceVersion() != p.GetResourceVersion() {
			t.Error("the other policy was changed")
		}
	}
	a, r, _ := calledAgent(t, "callee-squatted", "orders")
	if err := k8s.Delete(ctx, agentsPolicyOf(t, a)); err != nil {
		t.Fatal(err)
	}
	other := plant(t, a)
	reconcileOnce(t, r, a)
	if agentsForward(t, a) {
		t.Error("the route forwards behind a policy the operator did not write")
	}
	reportAgentsRoute(t, a, metav1.ConditionTrue)
	reconcileOnce(t, r, a)
	c := callersAre(t, a, metav1.ConditionFalse, controller.ReasonAgentCallersNameCollision)
	if !strings.Contains(c.Message, other.GetName()) {
		t.Errorf("message %q does not name the policy", c.Message)
	}
	untouched(t, a, other)
	// Nor is one labelled for an Agent of this name in another namespace.
	other = agentsPolicyOf(t, a)
	other.SetLabels(map[string]string{controller.LabelAgent: a.Name, controller.LabelAgentNamespace: "else"})
	if err := k8s.Update(ctx, other); err != nil {
		t.Fatal(err)
	}
	reconcileOnce(t, r, a)
	callersAre(t, a, metav1.ConditionFalse, controller.ReasonAgentCallersNameCollision)
	untouched(t, a, other)
	editAgent(t, a, func(a *assaydv1alpha1.Agent) { a.Spec.Expose.A2A.AgentCallers = nil })
	reconcileOnce(t, r, a)
	if agentsRouteOf(t, a) != nil || liveAgent(t, a).Status.AgentCallers != nil {
		t.Error("the route or its record is still there")
	}
	untouched(t, a, other)
}

// A policy somebody applies in the run namespace, or an edit of the operator's
// own objects, must not wait for the periodic pass. This drives a real manager,
// lets it settle, and then waits 5 seconds: a settled Agent asks for no pass that
// soon.
func TestPolicyEventsReachTheAgentsRoute(t *testing.T) {
	ctx := context.Background()
	a, fixture, _ := calledAgent(t, "callee-watch", "orders")
	mgr, err := ctrl.NewManager(cfg, ctrl.Options{
		Scheme: scheme, Metrics: metricsserver.Options{BindAddress: "0"}, HealthProbeBindAddress: "0",
		Controller: ctrlconfig.Controller{SkipNameValidation: ptrTo(true)}, Cache: testCache(t),
	})
	if err != nil {
		t.Fatal(err)
	}
	r, err := controller.NewAgentReconciler(mgr.GetClient(), mgr.GetAPIReader(), mgr.GetScheme(),
		operatorNamespace, func() bool { return false }, labelAuthorityPresent, controller.InjectedEnvConfig{}, fixture.Gateway)
	if err != nil {
		t.Fatal(err)
	}
	r.ToolAttestation = effectiveToolAttester{}
	r.ToolCallerKeys = callerKeys("one")
	r.AuthProbe = fixture.AuthProbe
	r.CardFetchTimeout = 100 * time.Millisecond
	if err := r.SetupWithManager(mgr); err != nil {
		t.Fatal(err)
	}
	runManager(t, mgr)
	// Let the first passes end, so that only an event can start the next one.
	time.Sleep(3 * time.Second)
	if !agentsForward(t, a) {
		t.Fatal("setup: the route did not survive the manager's first passes")
	}
	foreign := foreignTraffic("test-callee-watch", agentsKey(t, a).Name, "Override", allowEveryone())
	foreign.SetNamespace(runNS(a.Namespace))
	if err := k8s.Create(ctx, foreign); err != nil {
		t.Fatal(err)
	}
	if err := wait.PollUntilContextTimeout(ctx, 50*time.Millisecond, 5*time.Second, true, func(context.Context) (bool, error) {
		return !agentsForward(t, a), nil
	}); err != nil {
		t.Fatalf("a policy applied to the agents route did not withdraw it: %v", err)
	}
	reportAgentsRoute(t, a, metav1.ConditionTrue)
	time.Sleep(2 * time.Second)
	if err := k8s.Delete(ctx, foreign); err != nil {
		t.Fatal(err)
	}
	if err := wait.PollUntilContextTimeout(ctx, 50*time.Millisecond, 5*time.Second, true, func(context.Context) (bool, error) {
		return agentsForward(t, a), nil
	}); err != nil {
		t.Fatalf("removing that policy did not bring the route back: %v", err)
	}
}
